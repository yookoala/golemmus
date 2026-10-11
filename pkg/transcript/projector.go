package transcript

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/yookoala/golemmus/pkg/event"
)

// TranscriptProjector reduces transport-neutral agent events and typed input
// facts into a transcript domain model. It owns the semantic assembly that
// used to live in the TUI ConversationModel: active-turn tracking, generated
// IDs, open-turn and open-generation maps, text-run grouping, tool-call
// matching, legacy-generation mapping, and restore assembly. It imports no UI,
// Bubble Tea, agent runtime, or database package; rendered, sanitized,
// expanded, or anchored presentation state stays in the UI.
//
// Single-writer contract: exactly one serialized writer per projector
// instance feeds AppendInput, BeginTurn, and AppendEvent. The projector does
// not lock its maps against concurrent mutation; concurrent writers are a
// contract violation. Snapshot and Subscribe are the safe read path for every
// other consumer: Snapshot returns a defensive deep copy (fresh slices,
// cloned tool payloads), and Subscribe delivers a fresh copy per mutation.
// Snapshot is itself lock-free: call it from the writer's goroutine or
// otherwise serialize the call with the writer.
//
// Routing: one projector instance is the reducer for exactly one actor
// stream. The routing layer decides which stream enters which projector; a
// projector never merges two streams into one transcript. Without a filter
// the projector trusts its writer's routing, matching pre-extraction
// behavior: legacy events with an empty TurnID deliberately extend or finish
// the projector's active turn. To reserve
// attributed-stream isolation for future child agents, a projector may be
// constructed with WithStreamFilter: events the filter rejects are ignored
// (AppendEvent returns nil without mutating), so a foreign child agent's
// terminal event cannot finish the primary turn or attach child output to the
// parent's open text run even if routing misdelivers it. No attribution
// fields are persisted; the snapshot schema is unchanged.
//
// Input ownership: input facts are the projector's record of user input
// reaching this stream, independent of any UI. Today the TUI writer submits
// them at the same workflow boundaries it always has (a prompt becomes visible
// when submitted; an error notice appears where the writer reported the
// failure). A prompt is appended exactly once, by its submitted fact; accepted
// facts never re-append it. Application orchestration may become the writer
// later without changing this contract.
type TranscriptProjector struct {
	transcript        *Transcript
	accept            func(*event.Event) bool
	activeTurnID      string
	nextID            uint64
	turns             map[string]bool
	openTurns         map[string]bool
	generations       map[generationKey]bool
	textRuns          map[runKey]ItemID
	lastRunKind       map[runGroup]Kind
	toolItems         map[toolKey]ItemID
	legacyGenerations map[string]string
}

type generationKey struct {
	turnID       string
	generationID string
}

type runGroup struct {
	turnID       string
	generationID string
}

type runKey struct {
	group runGroup
	kind  Kind
}

type toolKey struct {
	turnID       string
	generationID string
	callID       string
}

// InputStatus classifies how an input fact reached the projector.
type InputStatus string

const (
	// InputSubmitted means user input reached the stream and becomes exactly
	// one visible user-message item, opening its turn.
	InputSubmitted InputStatus = "submitted"
	// InputAccepted means input was accepted for processing on this stream.
	// It opens the named turn if not already known and is otherwise a no-op;
	// it never appends a visible item.
	InputAccepted InputStatus = "accepted"
	// InputRejected means input was rejected; it appends one error notice and
	// fails the open turn it belongs to.
	InputRejected InputStatus = "rejected"
)

// InputFact is a UI-independent record of user input reaching the projector.
// TurnID and ItemID are optional: an empty TurnID derives a turn (submitted
// and rejected generate one; accepted is a no-op), and an empty ItemID
// generates one for the appended item. Text is the prompt text for submitted
// facts and the error message for rejected facts.
type InputFact struct {
	Status InputStatus
	TurnID string
	ItemID string
	Text   string
}

// ProjectorOption configures a TranscriptProjector at construction.
type ProjectorOption func(*TranscriptProjector)

// WithStreamFilter installs the routing seam for attributed streams: only
// events the accept predicate claims belong to this projector; every other
// event is ignored. Without a filter the projector accepts every event its
// writer feeds it, matching the pre-extraction routing where the caller only
// delivers one stream.
func WithStreamFilter(accept func(*event.Event) bool) ProjectorOption {
	return func(p *TranscriptProjector) { p.accept = accept }
}

// NewTranscriptProjector returns an empty projector owning a fresh transcript.
func NewTranscriptProjector(opts ...ProjectorOption) *TranscriptProjector {
	projector := &TranscriptProjector{
		transcript:        New(),
		turns:             make(map[string]bool),
		openTurns:         make(map[string]bool),
		generations:       make(map[generationKey]bool),
		textRuns:          make(map[runKey]ItemID),
		lastRunKind:       make(map[runGroup]Kind),
		toolItems:         make(map[toolKey]ItemID),
		legacyGenerations: make(map[string]string),
	}
	for _, opt := range opts {
		opt(projector)
	}
	return projector
}

// RestoreTranscriptProjector rebuilds a projector and its semantic maps from
// a saved snapshot, advancing the generated-ID sequence past every saved ID
// so restored work is never restarted or re-IDed.
func RestoreTranscriptProjector(snapshot Snapshot, opts ...ProjectorOption) (*TranscriptProjector, error) {
	transcriptModel, err := Restore(snapshot)
	if err != nil {
		return nil, err
	}
	projector := NewTranscriptProjector(opts...)
	projector.transcript = transcriptModel
	for _, turn := range snapshot.Turns {
		projector.turns[string(turn.ID)] = true
		projector.openTurns[string(turn.ID)] = turn.State == StateRunning
		projector.advanceID(string(turn.ID))
	}
	for _, generation := range snapshot.Generations {
		key := generationKey{turnID: string(generation.TurnID), generationID: string(generation.ID)}
		projector.generations[key] = generation.State == StateRunning
		projector.advanceID(string(generation.ID))
	}
	for _, item := range snapshot.Items {
		projector.advanceID(string(item.ID))
		if item.Kind == KindToolInvocation && item.Tool != nil {
			projector.toolItems[toolKey{turnID: string(item.TurnID), generationID: string(item.GenerationID), callID: item.Tool.CallID}] = item.ID
		}
		if item.Kind == KindAssistantText || item.Kind == KindReasoning {
			group := runGroup{turnID: string(item.TurnID), generationID: string(item.GenerationID)}
			projector.textRuns[runKey{group: group, kind: item.Kind}] = item.ID
			projector.lastRunKind[group] = item.Kind
		}
	}
	return projector, nil
}

// Transcript returns the projector's transcript as a read handle for existing
// compatibility consumers that call Snapshot and Subscribe directly. Under
// the single-writer contract only the projector's writer mutates it; new
// consumers should prefer Snapshot and Subscribe on the projector.
func (p *TranscriptProjector) Transcript() *Transcript {
	return p.transcript
}

// Snapshot returns a defensive deep copy of the current transcript state.
func (p *TranscriptProjector) Snapshot() Snapshot {
	return p.transcript.Snapshot()
}

// Subscribe registers a listener that receives a fresh snapshot copy on every
// mutation (and the current snapshot immediately), and returns its cancel
// function. Delivery happens on the writer's goroutine.
func (p *TranscriptProjector) Subscribe(listener func(Snapshot)) func() {
	return p.transcript.Subscribe(listener)
}

// BeginTurn opens an explicitly named turn and makes it active.
func (p *TranscriptProjector) BeginTurn(turnID string) error {
	if err := p.transcript.StartTurn(TurnID(turnID)); err != nil {
		return err
	}
	p.turns[turnID] = true
	p.openTurns[turnID] = true
	p.activeTurnID = turnID
	return nil
}

// AppendInput records a typed input fact on this stream. See InputFact for
// the per-status semantics.
func (p *TranscriptProjector) AppendInput(fact InputFact) error {
	switch fact.Status {
	case InputSubmitted:
		turnID := fact.TurnID
		if turnID == "" {
			turnID = p.newID("turn")
		}
		itemID := fact.ItemID
		if itemID == "" {
			itemID = p.newID("user")
		}
		if err := p.transcript.AddUserMessage(ItemID(itemID), TurnID(turnID), fact.Text); err != nil {
			return err
		}
		p.turns[turnID] = true
		p.openTurns[turnID] = true
		p.activeTurnID = turnID
		return nil
	case InputAccepted:
		if fact.TurnID == "" || p.turns[fact.TurnID] {
			return nil
		}
		return p.BeginTurn(fact.TurnID)
	case InputRejected:
		turnID := fact.TurnID
		if turnID == "" || !p.openTurns[turnID] {
			turnID = p.newID("turn")
			if err := p.BeginTurn(turnID); err != nil {
				return err
			}
		}
		_ = p.transcript.AddNoticeWithState(ItemID(p.newID("notice")), TurnID(turnID), fmt.Sprintf("[Error: %s]", fact.Text), StateFailed)
		if p.openTurns[turnID] {
			_ = p.transcript.FinishTurn(TurnID(turnID), StateFailed)
			p.openTurns[turnID] = false
		}
		if p.activeTurnID == turnID {
			p.activeTurnID = ""
		}
		return nil
	default:
		return fmt.Errorf("unknown input status %q", fact.Status)
	}
}

// AppendEvent reduces one agent event envelope from this projector's stream.
func (p *TranscriptProjector) AppendEvent(e *event.Event) error {
	if e == nil {
		return nil
	}
	if p.accept != nil && !p.accept(e) {
		return nil
	}
	turnID := e.TurnID
	if turnID == "" {
		turnID = p.activeTurnID
	}
	if turnID == "" || !p.turns[turnID] {
		turnID = p.newID("turn")
		if err := p.BeginTurn(turnID); err != nil {
			return err
		}
	}
	p.activeTurnID = turnID

	generationID := e.GenerationID
	if generationID == "" && isStreamingEvent(e) {
		generationID = p.legacyGenerations[turnID]
		if generationID == "" {
			generationID = p.newID("generation")
			p.legacyGenerations[turnID] = generationID
		}
	}
	if generationID != "" && e.GenerationState == event.GenerationStateStarted {
		if err := p.startGeneration(turnID, generationID); err != nil {
			return err
		}
	}
	if generationID != "" && isTerminalGenerationState(e.GenerationState) {
		key := generationKey{turnID: turnID, generationID: generationID}
		if !p.generations[key] {
			if err := p.startGeneration(turnID, generationID); err != nil {
				return err
			}
		}
		if err := p.transcript.FinishGeneration(TurnID(turnID), GenerationID(generationID), transcriptStateForGeneration(e.GenerationState)); err != nil {
			return err
		}
		p.generations[key] = false
	}

	if e.ToolCall != nil {
		if err := p.applyToolEvent(turnID, generationID, e.ToolCall); err != nil {
			return err
		}
	} else if e.Type != event.EventTypeToolCallRequest {
		if err := p.applyVisibleEvent(turnID, generationID, e); err != nil {
			return err
		}
	}

	if e.End {
		outcome := transcriptStateForTurn(e.Phase)
		if err := p.transcript.FinishTurn(TurnID(turnID), outcome); err != nil {
			return err
		}
		p.openTurns[turnID] = false
		for key := range p.generations {
			if key.turnID == turnID {
				p.generations[key] = false
			}
		}
		if p.activeTurnID == turnID {
			p.activeTurnID = ""
		}
	}
	return nil
}

func (p *TranscriptProjector) advanceID(value string) {
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return
	}
	parsed, err := strconv.ParseUint(parts[1], 10, 64)
	if err == nil && parsed > p.nextID {
		p.nextID = parsed
	}
}

func (p *TranscriptProjector) applyToolEvent(turnID, generationID string, call *event.ToolCallEvent) error {
	key := toolKey{turnID: turnID, generationID: generationID, callID: call.CallID}
	itemID, exists := p.toolItems[key]
	if call.State == event.ToolCallStateStarted {
		if !exists {
			itemID = ItemID(p.newID("tool"))
			if err := p.transcript.StartTool(itemID, TurnID(turnID), GenerationID(generationID), call.CallID, call.Name, call.Arguments, call.Intent); err != nil {
				return err
			}
			p.toolItems[key] = itemID
			return nil
		}
		return fmt.Errorf("duplicate tool start for call %q", call.CallID)
	}
	if !exists {
		return fmt.Errorf("tool outcome for unknown call %q", call.CallID)
	}
	return p.transcript.FinishTool(itemID, call.Result, call.Error, transcriptStateForTool(call.State))
}

func (p *TranscriptProjector) applyVisibleEvent(turnID, generationID string, e *event.Event) error {
	if isStreamingEvent(e) {
		kind := KindAssistantText
		if e.Type == event.EventTypeReasoning || e.Phase == event.TurnPhaseStreamingReasoning {
			kind = KindReasoning
		}
		if e.Content == "" || (kind == KindReasoning && e.Content == "\n" && p.lastRunKind[runGroup{turnID, generationID}] != kind) {
			return nil
		}
		if generationID == "" {
			generationID = p.newID("generation")
		}
		if err := p.ensureGeneration(turnID, generationID); err != nil {
			return err
		}
		group := runGroup{turnID: turnID, generationID: generationID}
		run := runKey{group: group, kind: kind}
		itemID, exists := p.textRuns[run]
		if !exists || p.lastRunKind[group] != kind {
			itemID = ItemID(p.newID("text"))
			if err := p.transcript.StartTextRun(itemID, TurnID(turnID), GenerationID(generationID), kind); err != nil {
				return err
			}
			p.textRuns[run] = itemID
		}
		if err := p.transcript.AppendText(itemID, e.Content); err != nil {
			return err
		}
		p.lastRunKind[group] = kind
		return nil
	}

	content := e.Content
	if content == "" {
		content = phaseNotice(e)
	}
	if content == "" {
		return nil
	}
	state := StateSucceeded
	if e.Phase == event.TurnPhaseFailed || e.Type == event.EventTypeError {
		state = StateFailed
	} else if e.Phase == event.TurnPhaseCanceled {
		state = StateCanceled
	}
	return p.transcript.AddNoticeWithState(ItemID(p.newID("notice")), TurnID(turnID), content, state)
}

func isStreamingEvent(e *event.Event) bool {
	return e.Phase == event.TurnPhaseStreamingText || e.Phase == event.TurnPhaseStreamingReasoning || e.Type == event.EventTypeReasoning
}

func (p *TranscriptProjector) startGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if p.generations[key] {
		return fmt.Errorf("generation %q already started for turn %q", generationID, turnID)
	}
	if err := p.transcript.StartGeneration(TurnID(turnID), GenerationID(generationID)); err != nil {
		return err
	}
	p.generations[key] = true
	return nil
}

func (p *TranscriptProjector) ensureGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if p.generations[key] {
		return nil
	}
	return p.startGeneration(turnID, generationID)
}

// newID mints "prefix-N" IDs from the projector counter. advanceID only
// parses "prefix-N" IDs, so caller-supplied IDs (UUIDs, named turns) never
// advance the counter and a supplied ID could in principle collide with a
// later generated one; this is base-faithful today and deferred to child
// 016's ID-ownership work.
func (p *TranscriptProjector) newID(prefix string) string {
	p.nextID++
	return fmt.Sprintf("%s-%d", prefix, p.nextID)
}

func transcriptStateForGeneration(state event.GenerationState) State {
	switch state {
	case event.GenerationStateSucceeded:
		return StateSucceeded
	case event.GenerationStateCanceled:
		return StateCanceled
	case event.GenerationStateIncomplete:
		return StateIncomplete
	default:
		return StateFailed
	}
}

func transcriptStateForTool(state event.ToolCallState) State {
	switch state {
	case event.ToolCallStateSucceeded:
		return StateSucceeded
	case event.ToolCallStateCanceled:
		return StateCanceled
	case event.ToolCallStateIncomplete:
		return StateIncomplete
	default:
		return StateFailed
	}
}

func transcriptStateForTurn(phase event.TurnPhase) State {
	switch phase {
	case event.TurnPhaseFailed:
		return StateFailed
	case event.TurnPhaseCanceled:
		return StateCanceled
	default:
		return StateSucceeded
	}
}

func isTerminalGenerationState(state event.GenerationState) bool {
	return state == event.GenerationStateSucceeded || state == event.GenerationStateFailed || state == event.GenerationStateCanceled || state == event.GenerationStateIncomplete
}

func phaseNotice(e *event.Event) string {
	switch e.Phase {
	case event.TurnPhaseNoRecentActivity:
		return "[No activity for " + e.Detail + "]"
	case event.TurnPhaseCheckingProvider:
		return "[Checking provider reachability]"
	case event.TurnPhaseProviderReachable:
		return "[Provider reachable; active stream may still be stalled]"
	case event.TurnPhaseProviderUnavailable:
		return "[Provider unavailable: " + e.Detail + "]"
	case event.TurnPhaseCanceled:
		return "[Turn canceled]"
	case event.TurnPhaseFailed:
		if e.Detail != "" {
			return "[Turn failed: " + e.Detail + "]"
		}
		return "[Turn failed]"
	default:
		return ""
	}
}
