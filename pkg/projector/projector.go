// Package projector holds the canonical agent.Event-to-transcript reducer
// extracted from component.ConversationModel. It is the single transcript
// builder shared by the TUI (through the ConversationModel wrapper) and the
// hub: fed the agent event stream plus the mirrored non-event inputs the
// caller contributes (user messages, command notices, projector errors).
package projector

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/transcript"
)

type Projector struct {
	transcript           *transcript.Transcript
	activeTurnID         string
	nextID               uint64
	turns                map[string]bool
	openTurns            map[string]bool
	generations          map[generationKey]bool
	textRuns             map[runKey]transcript.ItemID
	lastRunKind          map[runGroup]transcript.Kind
	toolItems            map[toolKey]transcript.ItemID
	toolItemsByCallID    map[string]transcript.ItemID
	bashChunks           map[string][]transcript.OutputChunk
	legacyGenerations    map[string]string
	statefulNoticeTurns  map[transcript.ItemID]string
	sandboxStatusNotices map[string]transcript.ItemID
	modelSwitchNotices   map[string]transcript.ItemID
	pendingUser          *pendingUserMessage
	// receiving and clientTurnID mirror the driving client's turn-receiving
	// state so command notices pick the same End flag the TUI applies today
	// (session_update.go handleCommandEvent).
	receiving             bool
	clientTurnID          string
	subagentSetupRecorded bool
}

type pendingUserMessage struct {
	text     string
	model    string
	provider string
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
	kind  transcript.Kind
}

type toolKey struct {
	turnID       string
	generationID string
	callID       string
}

func New() *Projector {
	return &Projector{
		transcript:           transcript.New(),
		turns:                make(map[string]bool),
		openTurns:            make(map[string]bool),
		generations:          make(map[generationKey]bool),
		textRuns:             make(map[runKey]transcript.ItemID),
		lastRunKind:          make(map[runGroup]transcript.Kind),
		toolItems:            make(map[toolKey]transcript.ItemID),
		toolItemsByCallID:    make(map[string]transcript.ItemID),
		bashChunks:           make(map[string][]transcript.OutputChunk),
		legacyGenerations:    make(map[string]string),
		statefulNoticeTurns:  make(map[transcript.ItemID]string),
		sandboxStatusNotices: make(map[string]transcript.ItemID),
		modelSwitchNotices:   make(map[string]transcript.ItemID),
	}
}

func Restore(snapshot transcript.Snapshot) (*Projector, error) {
	restored, err := transcript.Restore(snapshot)
	if err != nil {
		return nil, err
	}
	model := New()
	model.transcript = restored
	for _, turn := range snapshot.Turns {
		model.turns[string(turn.ID)] = true
		model.openTurns[string(turn.ID)] = turn.State == transcript.StateRunning
		model.advanceID(string(turn.ID))
	}
	for _, generation := range snapshot.Generations {
		key := generationKey{turnID: string(generation.TurnID), generationID: string(generation.ID)}
		model.generations[key] = generation.State == transcript.StateRunning
		model.advanceID(string(generation.ID))
	}
	for _, item := range snapshot.Items {
		model.advanceID(string(item.ID))
		if item.Kind == transcript.KindSubagentSetup {
			model.subagentSetupRecorded = true
		}
		if item.Kind == transcript.KindToolInvocation && item.Tool != nil {
			model.toolItems[toolKey{turnID: string(item.TurnID), generationID: string(item.GenerationID), callID: item.Tool.CallID}] = item.ID
			if item.Tool.CallID != "" {
				model.toolItemsByCallID[item.Tool.CallID] = item.ID
			}
		}
		if item.Kind == transcript.KindAssistantText || item.Kind == transcript.KindReasoning {
			group := runGroup{turnID: string(item.TurnID), generationID: string(item.GenerationID)}
			model.textRuns[runKey{group: group, kind: item.Kind}] = item.ID
			model.lastRunKind[group] = item.Kind
		}
	}
	return model, nil
}

// Transcript returns the projected transcript. The pointer never changes for
// the lifetime of the Projector.
func (p *Projector) Transcript() *transcript.Transcript {
	return p.transcript
}

// Snapshot returns the current transcript snapshot.
func (p *Projector) Snapshot() transcript.Snapshot {
	return p.transcript.Snapshot()
}

// HasTurn reports whether this projector has already begun the given turn
// id. Feeders that accumulate events whose turn lifecycle is owned by the
// events themselves (stamped subagent events on the hub) use it to begin a
// child's canonical turn once before applying its events.
func (p *Projector) HasTurn(turnID string) bool {
	return p.turns[turnID]
}

// EnsureSubagentSetup idempotently records a subagent's initial configuration
// block at the start of its transcript.
func (p *Projector) EnsureSubagentSetup(setup *agent.SubagentSetup) {
	if p == nil || setup == nil || p.subagentSetupRecorded {
		return
	}
	info := transcript.SubagentSetupInfo{
		SessionID:          setup.SessionID,
		ProfileName:        setup.ProfileName,
		ProfileDescription: setup.ProfileDescription,
		TaskDescription:    setup.TaskDescription,
		Prompt:             setup.Prompt,
		ProviderKey:        setup.ProviderKey,
		ProviderName:       setup.ProviderName,
		ModelID:            setup.ModelID,
		ContextSize:        setup.ContextSize,
		AllowedTools:       append([]string(nil), setup.AllowedTools...),
		Permissions:        append([]string(nil), setup.Permissions...),
		Background:         setup.Background,
		ExecutorID:         setup.ExecutorID,
	}
	if err := p.transcript.AddSubagentSetup(transcript.ItemID("subagent-setup"), transcript.TurnID("subagent-setup"), info); err != nil {
		return
	}
	p.subagentSetupRecorded = true
	p.turns["subagent-setup"] = true
}

func (p *Projector) advanceID(value string) {
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return
	}
	parsed, err := strconv.ParseUint(parts[1], 10, 64)
	if err == nil && parsed > p.nextID {
		p.nextID = parsed
	}
}

func (p *Projector) BeginTurn(turnID string) error {
	if err := p.transcript.StartTurn(transcript.TurnID(turnID)); err != nil {
		return err
	}
	p.turns[turnID] = true
	p.openTurns[turnID] = true
	p.activeTurnID = turnID
	return nil
}

func (p *Projector) AppendUserMessage(text, model, provider string) {
	turnID := p.newID("turn")
	if err := p.AppendUserMessageForTurn(p.newID("user"), turnID, text, model, provider); err != nil {
		p.AppendError(err)
	}
}

func (p *Projector) AppendUserMessageForTurn(itemID, turnID, text, model, provider string) error {
	return p.AppendUserMessageForTurnWithAuthor(itemID, turnID, text, model, provider, "", "")
}

func (p *Projector) AppendUserMessageForTurnWithAuthor(itemID, turnID, text, model, provider, authorID, authorName string) error {
	if err := p.transcript.AddUserMessageWithAuthor(transcript.ItemID(itemID), transcript.TurnID(turnID), text, model, provider, authorID, authorName); err != nil {
		return err
	}
	p.turns[turnID] = true
	p.openTurns[turnID] = true
	p.activeTurnID = turnID
	// Mirrors submitPrompt: a staged user turn marks the projector as
	// receiving on that turn (session_update.go).
	p.receiving = true
	p.clientTurnID = turnID
	return nil
}

// RemoveItem removes an item from the underlying transcript and cleans up
// turn tracking if the item's turn no longer exists.
func (p *Projector) RemoveItem(id transcript.ItemID) bool {
	if p == nil || p.transcript == nil {
		return false
	}
	var turnID string
	snap := p.transcript.Snapshot()
	for _, item := range snap.Items {
		if item.ID == id {
			turnID = string(item.TurnID)
			break
		}
	}
	if !p.transcript.RemoveItem(id) {
		return false
	}
	if turnID != "" {
		after := p.transcript.Snapshot()
		stillPresent := false
		for _, turn := range after.Turns {
			if string(turn.ID) == turnID {
				stillPresent = true
				break
			}
		}
		if !stillPresent {
			delete(p.turns, turnID)
			delete(p.openTurns, turnID)
			if p.activeTurnID == turnID {
				p.activeTurnID = ""
			}
			if p.clientTurnID == turnID {
				p.clientTurnID = ""
				p.receiving = false
			}
		}
	}
	return true
}

// PendingUserMessage stages a user message that is committed under
// "user:"+turnID when the first event of that turn arrives, mirroring the
// timing of the TUI's Conversation.AppendUserMessageForTurn("user:"+turnID,
// ...) call at submit time.
func (p *Projector) PendingUserMessage(text, model, provider string) {
	p.pendingUser = &pendingUserMessage{text: text, model: model, provider: provider}
}

func (p *Projector) commitPendingUser(turnID string) {
	pending := p.pendingUser
	p.pendingUser = nil
	if err := p.AppendUserMessageForTurn("user:"+turnID, turnID, pending.text, pending.model, pending.provider); err != nil {
		p.AppendError(err)
	}
}

// Apply projects one agent event, mirroring ConversationModel.AppendEvent.
func (p *Projector) Apply(event *agent.Event) error {
	if event == nil {
		return nil
	}
	if event.Kind == agent.EventKindSandboxStatus {
		return p.applySandboxStatus(event.SandboxStatus)
	}
	if event.Kind == agent.EventKindBash {
		return p.applyBashEvent(event.Bash)
	}
	if event.Kind == agent.EventKindExecutorState {
		if event.Content == "" {
			return nil
		}
		return p.apply(&agent.Event{Type: agent.EventTypeOperation, Content: event.Content, End: !p.receiving})
	}
	p.trackActivity(event)
	if p.pendingUser != nil && event.SubagentID == "" && (event.Kind == "" || event.Kind == agent.EventKindTurn) && event.TurnID != "" && !p.turns[event.TurnID] {
		p.commitPendingUser(event.TurnID)
	}
	return p.apply(event)
}

// trackActivity mirrors the TUI's receiving/active-turn bookkeeping that
// precedes ConversationModel.AppendEvent (session_update.go agentEventMsg).
func (p *Projector) trackActivity(event *agent.Event) {
	if event.SubagentID != "" || (event.Kind != "" && event.Kind != agent.EventKindTurn) {
		return
	}
	if !event.End && !p.receiving {
		p.receiving = true
		p.clientTurnID = event.TurnID
	}
	activeTurn := p.clientTurnID == "" || event.TurnID == "" || event.TurnID == p.clientTurnID
	if event.End && activeTurn {
		p.receiving = false
		if p.clientTurnID != "" && (p.clientTurnID == event.TurnID || event.TurnID == "") {
			p.clientTurnID = ""
		}
	}
}

// AppendCommandNotice writes the transcript-visible part of the TUI's
// handleCommandEvent (session_update.go) for a command event: the compact
// turn bootstrap, rejection error notices, and accepted/pending/succeeded/
// canceled/superseded notices formatted verbatim as before.
func (p *Projector) AppendCommandNotice(event *agent.Event) error {
	if event == nil || event.Command == nil {
		return nil
	}
	command := event.Command
	if (command.Name == agent.CommandModel || command.Name == agent.CommandAgents) && command.Status == agent.CommandStatusAccepted && command.Code == "selection_required" {
		return nil
	}
	if command.Name == agent.CommandModel && p.ApplyModelCommandNotice(command) {
		return nil
	}
	if command.Name == agent.CommandCompact && command.Status == agent.CommandStatusAccepted {
		if err := p.BeginTurn(command.RequestID); err != nil {
			p.AppendError(err)
			return nil
		}
		p.receiving = true
	}
	switch command.Status {
	case agent.CommandStatusRejected, agent.CommandStatusFailed:
		p.AppendError(errors.New(command.Message))
	case agent.CommandStatusAccepted, agent.CommandStatusPending, agent.CommandStatusSucceeded, agent.CommandStatusCanceled, agent.CommandStatusSuperseded:
		// An abandoned selection leaves the transcript alone: the popup
		// closing (or the newer selection's own outcome) is the visible
		// result. Keep this in step with GlobalState.handleCommandEvent.
		if command.SelectionAbandoned() {
			return nil
		}
		if command.Message != "" {
			if err := p.apply(&agent.Event{Type: agent.EventTypeOperation, Content: command.Message, End: !p.receiving}); err != nil {
				p.AppendError(err)
			}
		}
	}
	return nil
}

func (p *Projector) apply(event *agent.Event) error {
	turnID := event.TurnID
	if turnID == "" {
		turnID = p.activeTurnID
	}
	if turnID == "" {
		turnID = p.newID("turn")
	}
	if !p.turns[turnID] {
		if err := p.BeginTurn(turnID); err != nil {
			return err
		}
	}
	p.activeTurnID = turnID

	generationID := event.GenerationID
	if generationID == "" && isStreamingEvent(event) {
		generationID = p.legacyGenerations[turnID]
		if generationID == "" {
			generationID = p.newID("generation")
			p.legacyGenerations[turnID] = generationID
		}
	}
	if generationID != "" && event.GenerationState == agent.GenerationStateStarted {
		if err := p.startGeneration(turnID, generationID); err != nil {
			return err
		}
	}
	if generationID != "" && isTerminalGenerationState(event.GenerationState) {
		key := generationKey{turnID: turnID, generationID: generationID}
		if !p.generations[key] {
			if err := p.startGeneration(turnID, generationID); err != nil {
				return err
			}
		}
		if err := p.transcript.FinishGeneration(transcript.TurnID(turnID), transcript.GenerationID(generationID), transcriptStateForGeneration(event.GenerationState)); err != nil {
			return err
		}
		p.generations[key] = false
	}

	if event.ToolCall != nil {
		if event.ToolCall.State == agent.ToolCallStateStarted {
			p.finishOpenReasoning(turnID, generationID, eventTimestamp(event))
		}
		if err := p.applyToolEvent(turnID, generationID, event.ToolCall); err != nil {
			return err
		}
	} else if event.Type != agent.EventTypeToolCallRequest {
		if err := p.applyVisibleEvent(turnID, generationID, event); err != nil {
			return err
		}
	}

	if event.End {
		outcome := transcriptStateForTurn(event.Phase)
		if err := p.transcript.FinishTurn(transcript.TurnID(turnID), outcome); err != nil {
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

func (p *Projector) AppendError(err error) {
	p.AppendErrorForTurn("", err)
}

func (p *Projector) AppendErrorForTurn(turnID string, err error) {
	if err == nil {
		return
	}
	if turnID == "" || !p.openTurns[turnID] {
		turnID = p.newID("turn")
		if p.BeginTurn(turnID) != nil {
			return
		}
	}
	_ = p.transcript.AddNoticeWithState(transcript.ItemID(p.newID("notice")), transcript.TurnID(turnID), fmt.Sprintf("[Error: %s]", err), transcript.StateFailed)
	if p.openTurns[turnID] {
		_ = p.transcript.FinishTurn(transcript.TurnID(turnID), transcript.StateFailed)
		p.openTurns[turnID] = false
	}
	if p.activeTurnID == turnID {
		p.activeTurnID = ""
	}
}

func (p *Projector) StartStatefulNotice(text string) transcript.ItemID {
	if p.statefulNoticeTurns == nil {
		p.statefulNoticeTurns = make(map[transcript.ItemID]string)
	}
	turnID := p.activeTurnID
	ownedTurn := false
	if turnID == "" || !p.openTurns[turnID] {
		turnID = p.newID("turn")
		if err := p.transcript.StartTurn(transcript.TurnID(turnID)); err != nil {
			return ""
		}
		p.turns[turnID] = true
		p.openTurns[turnID] = true
		ownedTurn = true
	}
	itemID := transcript.ItemID(p.newID("notice"))
	if err := p.transcript.StartNotice(itemID, transcript.TurnID(turnID), text); err != nil {
		if ownedTurn {
			_ = p.transcript.FinishTurn(transcript.TurnID(turnID), transcript.StateFailed)
			p.openTurns[turnID] = false
		}
		return ""
	}
	if ownedTurn {
		p.statefulNoticeTurns[itemID] = turnID
	}
	return itemID
}

// AppendNoticeWithTarget appends a terminal notice item carrying TargetItemID
// (e.g. a background bash/subagent completion notice that jumps back to its
// originating tool widget in Focus Mode). If no turn is currently open, a
// synthetic turn is opened and immediately finished so no open turn leaks.
func (p *Projector) AppendNoticeWithTarget(text string, state transcript.State, targetItemID transcript.ItemID) transcript.ItemID {
	turnID := p.activeTurnID
	ownedTurn := false
	if turnID == "" || !p.openTurns[turnID] {
		turnID = p.newID("turn")
		if err := p.transcript.StartTurn(transcript.TurnID(turnID)); err != nil {
			return ""
		}
		p.turns[turnID] = true
		p.openTurns[turnID] = true
		ownedTurn = true
	}
	itemID := transcript.ItemID(p.newID("notice"))
	err := p.transcript.AddNoticeWithTarget(itemID, transcript.TurnID(turnID), text, state, targetItemID)
	if ownedTurn {
		finishState := state
		if err != nil {
			finishState = transcript.StateFailed
		}
		_ = p.transcript.FinishTurn(transcript.TurnID(turnID), finishState)
		p.openTurns[turnID] = false
	}
	if err != nil {
		return ""
	}
	return itemID
}

func (p *Projector) UpdateStatefulNotice(itemID transcript.ItemID, text string, state transcript.State) {
	if itemID == "" {
		return
	}
	_ = p.transcript.UpdateNotice(itemID, text, state)
	if state != transcript.StateRunning && p.statefulNoticeTurns != nil {
		if turnID, owned := p.statefulNoticeTurns[itemID]; owned {
			delete(p.statefulNoticeTurns, itemID)
			if p.openTurns[turnID] {
				_ = p.transcript.FinishTurn(transcript.TurnID(turnID), state)
				p.openTurns[turnID] = false
			}
		}
	}
}

// CloseStatefulNotice removes a stateful notice whose result lives outside the
// transcript — for instance a selection popup — so the record keeps no trace
// of it. When the notice had opened its own idle turn, that turn closes with
// it; a notice attached to an already-open turn leaves that turn untouched.
func (p *Projector) CloseStatefulNotice(itemID transcript.ItemID) {
	if itemID == "" {
		return
	}
	turnID, owned := p.statefulNoticeTurns[itemID]
	delete(p.statefulNoticeTurns, itemID)
	if err := p.transcript.RemoveNotice(itemID); err != nil {
		return
	}
	if owned && p.openTurns[turnID] {
		_ = p.transcript.FinishTurn(transcript.TurnID(turnID), transcript.StateSucceeded)
		p.openTurns[turnID] = false
	}
}

// ApplyModelCommandNotice projects /models switch lifecycle events into a
// single morphing stateful notice keyed by command.RequestID. User-initiated
// cancellations (CommandStatusCanceled with empty Code) close any pending
// switch notice without leaving a transcript record. Returns true when the
// command event was handled and the caller should not append a separate notice.
func (p *Projector) ApplyModelCommandNotice(command *agent.CommandEvent) bool {
	if command == nil || command.Name != agent.CommandModel {
		return false
	}
	if p.modelSwitchNotices == nil {
		p.modelSwitchNotices = make(map[string]transcript.ItemID)
	}
	key := strings.TrimSpace(command.RequestID)
	if key == "" {
		key = "model-switch"
	}
	switch command.Status {
	case agent.CommandStatusAccepted, agent.CommandStatusPending:
		if command.Code == "selection_required" || command.Message == "" {
			return false
		}
		if itemID, exists := p.modelSwitchNotices[key]; exists {
			p.UpdateStatefulNotice(itemID, command.Message, transcript.StateRunning)
			return true
		}
		if itemID := p.StartStatefulNotice(command.Message); itemID != "" {
			p.modelSwitchNotices[key] = itemID
		}
		return true
	case agent.CommandStatusSucceeded:
		text := command.Message
		if text == "" {
			text = "Model switched"
		}
		if itemID, exists := p.modelSwitchNotices[key]; exists {
			p.UpdateStatefulNotice(itemID, text, transcript.StateSucceeded)
			delete(p.modelSwitchNotices, key)
			return true
		}
		if itemID := p.StartStatefulNotice(text); itemID != "" {
			p.UpdateStatefulNotice(itemID, text, transcript.StateSucceeded)
		}
		return true
	case agent.CommandStatusCanceled:
		if command.Code == "" {
			if itemID, exists := p.modelSwitchNotices[key]; exists {
				p.CloseStatefulNotice(itemID)
				delete(p.modelSwitchNotices, key)
			}
			return true
		}
		if itemID, exists := p.modelSwitchNotices[key]; exists {
			p.UpdateStatefulNotice(itemID, command.Message, transcript.StateCanceled)
			delete(p.modelSwitchNotices, key)
			return true
		}
		return false
	case agent.CommandStatusSuperseded:
		if itemID, exists := p.modelSwitchNotices[key]; exists {
			p.UpdateStatefulNotice(itemID, command.Message, transcript.StateCanceled)
			delete(p.modelSwitchNotices, key)
			return true
		}
		return false
	case agent.CommandStatusFailed:
		if itemID, exists := p.modelSwitchNotices[key]; exists {
			p.UpdateStatefulNotice(itemID, command.Message, transcript.StateFailed)
			delete(p.modelSwitchNotices, key)
			return true
		}
		return false
	default:
		return false
	}
}

func (p *Projector) applySandboxStatus(status *agent.SandboxStatusEvent) error {
	if status == nil {
		return nil
	}
	if p.sandboxStatusNotices == nil {
		p.sandboxStatusNotices = make(map[string]transcript.ItemID)
	}
	key := strings.TrimSpace(status.ID)
	if key == "" {
		key = "sandbox-status"
	}
	state := transcriptStateForSandboxStatus(status.State)
	itemID, exists := p.sandboxStatusNotices[key]
	if !exists {
		itemID = p.StartStatefulNotice(status.Text)
		if itemID == "" {
			return nil
		}
		if state == transcript.StateRunning {
			p.sandboxStatusNotices[key] = itemID
		} else {
			p.UpdateStatefulNotice(itemID, status.Text, state)
		}
		return nil
	}
	p.UpdateStatefulNotice(itemID, status.Text, state)
	if state != transcript.StateRunning {
		delete(p.sandboxStatusNotices, key)
	}
	return nil
}

func transcriptStateForSandboxStatus(state agent.SandboxStatusState) transcript.State {
	switch state {
	case agent.SandboxStateRunning:
		return transcript.StateRunning
	case agent.SandboxStateSucceeded:
		return transcript.StateSucceeded
	case agent.SandboxStateCanceled:
		return transcript.StateCanceled
	default:
		return transcript.StateFailed
	}
}

func (p *Projector) applyToolEvent(turnID, generationID string, call *agent.ToolCallEvent) error {
	key := toolKey{turnID: turnID, generationID: generationID, callID: call.CallID}
	itemID, exists := p.toolItems[key]
	if call.State == agent.ToolCallStateStarted {
		if !exists {
			itemID = transcript.ItemID(p.newID("tool"))
			if err := p.transcript.StartTool(itemID, transcript.TurnID(turnID), transcript.GenerationID(generationID), call.CallID, call.Name, call.Arguments, call.Intent); err != nil {
				return err
			}
			p.toolItems[key] = itemID
			if call.CallID != "" {
				p.toolItemsByCallID[call.CallID] = itemID
			}
			return nil
		}
		return fmt.Errorf("duplicate tool start for call %q", call.CallID)
	}
	if !exists {
		return fmt.Errorf("tool outcome for unknown call %q", call.CallID)
	}
	if err := p.transcript.FinishTool(itemID, call.Result, call.Error, transcriptStateForTool(call.State)); err != nil {
		return err
	}
	if call.Display != nil {
		if err := p.transcript.UpdateToolDisplay(itemID, convertToolDisplay(call.Display)); err != nil {
			return err
		}
	}
	if call.BashJobID != "" || call.BashState != "" || call.BashExitCode != nil || len(call.OutputChunks) > 0 {
		return p.transcript.UpdateToolBashOutcome(itemID, call.BashJobID, call.BashState, call.BashExitCode, convertBashEventChunks(call.OutputChunks))
	}
	return nil
}

func convertToolDisplay(d *tool.DisplayData) *transcript.ToolDisplay {
	if d == nil {
		return nil
	}
	out := &transcript.ToolDisplay{
		Kind:      d.Kind,
		Truncated: d.Truncated,
	}
	if d.Diff != nil {
		diff := &transcript.ToolDiffDisplay{
			Path:         d.Diff.Path,
			Operation:    d.Diff.Operation,
			OldStartLine: d.Diff.OldStartLine,
			NewStartLine: d.Diff.NewStartLine,
			OldText:      d.Diff.OldText,
			NewText:      d.Diff.NewText,
			LinesAdded:   d.Diff.LinesAdded,
			LinesRemoved: d.Diff.LinesRemoved,
		}
		if len(d.Diff.BeforeContext) > 0 {
			diff.BeforeContext = append([]string(nil), d.Diff.BeforeContext...)
		}
		if len(d.Diff.AfterContext) > 0 {
			diff.AfterContext = append([]string(nil), d.Diff.AfterContext...)
		}
		out.Diff = diff
	}
	if d.File != nil {
		out.File = &transcript.ToolFileDisplay{
			Path:       d.File.Path,
			StartLine:  d.File.StartLine,
			EndLine:    d.File.EndLine,
			TotalLines: d.File.TotalLines,
			SizeBytes:  d.File.SizeBytes,
			IsDir:      d.File.IsDir,
			EntryCount: d.File.EntryCount,
		}
	}
	return out
}

func (p *Projector) applyBashEvent(ev *agent.BashEvent) error {
	if ev == nil || ev.JobID == "" {
		return nil
	}
	if p.bashChunks == nil {
		p.bashChunks = make(map[string][]transcript.OutputChunk)
	}
	if ev.Reset {
		p.bashChunks[ev.JobID] = nil
	}
	if len(ev.Chunks) > 0 {
		p.bashChunks[ev.JobID] = append(p.bashChunks[ev.JobID], convertBashEventChunks(ev.Chunks)...)
	}
	if ev.CallID == "" {
		return nil
	}
	itemID, exists := p.toolItemsByCallID[ev.CallID]
	if !exists {
		return nil
	}
	switch ev.State {
	case "succeeded", "failed", "terminated", "canceled":
		chunks := p.bashChunks[ev.JobID]
		delete(p.bashChunks, ev.JobID)
		return p.transcript.UpdateToolBashOutcome(itemID, ev.JobID, ev.State, ev.ExitCode, chunks)
	case "running":
		if ev.Reset {
			return p.transcript.UpdateToolBashOutcome(itemID, ev.JobID, ev.State, nil, nil)
		}
	}
	return nil
}

func convertBashEventChunks(chunks []agent.BashEventChunk) []transcript.OutputChunk {
	if len(chunks) == 0 {
		return nil
	}
	out := make([]transcript.OutputChunk, len(chunks))
	for i, c := range chunks {
		stream := transcript.OutputStreamStdout
		if c.Stream == string(transcript.OutputStreamStderr) {
			stream = transcript.OutputStreamStderr
		}
		out[i] = transcript.OutputChunk{Stream: stream, Data: c.Data}
	}
	return out
}

func (p *Projector) applyVisibleEvent(turnID, generationID string, event *agent.Event) error {
	if isStreamingEvent(event) {
		kind := transcript.KindAssistantText
		if event.Type == agent.EventTypeReasoning || event.Phase == agent.TurnPhaseStreamingReasoning {
			kind = transcript.KindReasoning
		}
		if event.Content == "" || (kind == transcript.KindReasoning && event.Content == "\n" && p.lastRunKind[runGroup{turnID, generationID}] != kind) {
			return nil
		}
		if generationID == "" {
			generationID = p.newID("generation")
		}
		if err := p.ensureGeneration(turnID, generationID); err != nil {
			return err
		}
		group := runGroup{turnID: turnID, generationID: generationID}
		if kind == transcript.KindAssistantText {
			p.finishOpenReasoning(turnID, generationID, eventTimestamp(event))
		}
		run := runKey{group: group, kind: kind}
		itemID, exists := p.textRuns[run]
		if !exists || p.lastRunKind[group] != kind {
			itemID = transcript.ItemID(p.newID("text"))
			if err := p.transcript.StartTextRunAt(itemID, transcript.TurnID(turnID), transcript.GenerationID(generationID), kind, eventTimestamp(event)); err != nil {
				return err
			}
			p.textRuns[run] = itemID
		}
		if err := p.transcript.AppendText(itemID, event.Content); err != nil {
			return err
		}
		p.lastRunKind[group] = kind
		return nil
	}

	content := event.Content
	if content == "" {
		content = phaseNotice(event)
	}
	if content == "" {
		return nil
	}
	state := transcript.StateSucceeded
	if event.Phase == agent.TurnPhaseFailed || event.Type == agent.EventTypeError {
		state = transcript.StateFailed
	} else if event.Phase == agent.TurnPhaseCanceled {
		state = transcript.StateCanceled
	}
	return p.transcript.AddNoticeWithState(transcript.ItemID(p.newID("notice")), transcript.TurnID(turnID), content, state)
}

func isStreamingEvent(event *agent.Event) bool {
	return event.Phase == agent.TurnPhaseStreamingText || event.Phase == agent.TurnPhaseStreamingReasoning || event.Type == agent.EventTypeReasoning
}

func eventTimestamp(event *agent.Event) time.Time {
	if event != nil && !event.OccurredAt.IsZero() {
		return event.OccurredAt
	}
	return time.Now()
}

func (p *Projector) finishOpenReasoning(turnID, generationID string, at time.Time) {
	group := runGroup{turnID: turnID, generationID: generationID}
	if p.lastRunKind[group] != transcript.KindReasoning {
		return
	}
	if itemID, ok := p.textRuns[runKey{group: group, kind: transcript.KindReasoning}]; ok {
		_ = p.transcript.FinishReasoningAt(itemID, at)
	}
}

func (p *Projector) startGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if p.generations[key] {
		return fmt.Errorf("generation %q already started for turn %q", generationID, turnID)
	}
	if err := p.transcript.StartGeneration(transcript.TurnID(turnID), transcript.GenerationID(generationID)); err != nil {
		return err
	}
	p.generations[key] = true
	return nil
}

func (p *Projector) ensureGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if p.generations[key] {
		return nil
	}
	return p.startGeneration(turnID, generationID)
}

func (p *Projector) newID(prefix string) string {
	p.nextID++
	return fmt.Sprintf("%s-%d", prefix, p.nextID)
}

func transcriptStateForGeneration(state agent.GenerationState) transcript.State {
	switch state {
	case agent.GenerationStateSucceeded:
		return transcript.StateSucceeded
	case agent.GenerationStateCanceled:
		return transcript.StateCanceled
	case agent.GenerationStateIncomplete:
		return transcript.StateIncomplete
	default:
		return transcript.StateFailed
	}
}

func transcriptStateForTool(state agent.ToolCallState) transcript.State {
	switch state {
	case agent.ToolCallStateSucceeded:
		return transcript.StateSucceeded
	case agent.ToolCallStateCanceled:
		return transcript.StateCanceled
	case agent.ToolCallStateIncomplete:
		return transcript.StateIncomplete
	default:
		return transcript.StateFailed
	}
}

func transcriptStateForTurn(phase agent.TurnPhase) transcript.State {
	switch phase {
	case agent.TurnPhaseFailed:
		return transcript.StateFailed
	case agent.TurnPhaseCanceled:
		return transcript.StateCanceled
	default:
		return transcript.StateSucceeded
	}
}

func isTerminalGenerationState(state agent.GenerationState) bool {
	return state == agent.GenerationStateSucceeded || state == agent.GenerationStateFailed || state == agent.GenerationStateCanceled || state == agent.GenerationStateIncomplete
}

func phaseNotice(event *agent.Event) string {
	switch event.Phase {
	case agent.TurnPhaseProviderUnavailable:
		return "[Provider unavailable: " + event.Detail + "]"
	case agent.TurnPhaseCanceled:
		return "[Turn canceled]"
	case agent.TurnPhaseFailed:
		if event.Detail != "" {
			return "[Turn failed: " + event.Detail + "]"
		}
		return "[Turn failed]"
	default:
		return ""
	}
}
