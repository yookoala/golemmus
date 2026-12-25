package transcript

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
)

type ItemID string
type TurnID string
type GenerationID string

type Kind string

const (
	KindUserMessage    Kind = "user_message"
	KindAssistantText  Kind = "assistant_text"
	KindReasoning      Kind = "reasoning"
	KindToolInvocation Kind = "tool_invocation"
	KindNotice         Kind = "notice"
	KindSubagentSetup  Kind = "subagent_setup"
)

type State string

const (
	StateRunning    State = "running"
	StateStreaming  State = "streaming"
	StateSucceeded  State = "succeeded"
	StateFailed     State = "failed"
	StateCanceled   State = "canceled"
	StateIncomplete State = "incomplete"
)

const SnapshotVersion = 1

type Item struct {
	ID            ItemID             `json:"id"`
	TurnID        TurnID             `json:"turn_id"`
	GenerationID  GenerationID       `json:"generation_id,omitempty"`
	Kind          Kind               `json:"kind"`
	State         State              `json:"state"`
	Stateful      bool               `json:"stateful,omitempty"`
	Text          string             `json:"text,omitempty"`
	TargetItemID  ItemID             `json:"target_item_id,omitempty"`
	Model         string             `json:"model,omitempty"`
	Provider      string             `json:"provider,omitempty"`
	AuthorID      string             `json:"author_id,omitempty"`
	AuthorName    string             `json:"author_name,omitempty"`
	Tool          *ToolInvocation    `json:"tool,omitempty"`
	SubagentSetup *SubagentSetupInfo `json:"subagent_setup,omitempty"`
	StartedAt     *time.Time         `json:"started_at,omitempty"`
	FinishedAt    *time.Time         `json:"finished_at,omitempty"`
}

type SubagentSetupInfo struct {
	SessionID          string   `json:"session_id,omitempty"`
	ProfileName        string   `json:"profile_name,omitempty"`
	ProfileDescription string   `json:"profile_description,omitempty"`
	TaskDescription    string   `json:"task_description,omitempty"`
	Prompt             string   `json:"prompt,omitempty"`
	ProviderKey        string   `json:"provider_key,omitempty"`
	ProviderName       string   `json:"provider_name,omitempty"`
	ModelID            string   `json:"model_id,omitempty"`
	ContextSize        int      `json:"context_size,omitempty"`
	AllowedTools       []string `json:"allowed_tools,omitempty"`
	Permissions        []string `json:"permissions,omitempty"`
	Background         bool     `json:"background,omitempty"`
	ExecutorID         string   `json:"executor_id,omitempty"`
}

type OutputStream string

const (
	OutputStreamStdout OutputStream = "stdout"
	OutputStreamStderr OutputStream = "stderr"
)

type OutputChunk struct {
	Stream OutputStream `json:"stream"`
	Data   string       `json:"data"`
}

const maxPersistedBashOutputBytes = 256 * 1024

type ToolDisplay struct {
	Kind      string           `json:"kind"`
	Diff      *ToolDiffDisplay `json:"diff,omitempty"`
	File      *ToolFileDisplay `json:"file,omitempty"`
	Truncated bool             `json:"truncated,omitempty"`
}

type ToolDiffDisplay struct {
	Path          string   `json:"path"`
	Operation     string   `json:"operation"`
	OldStartLine  int      `json:"old_start_line,omitempty"`
	NewStartLine  int      `json:"new_start_line,omitempty"`
	BeforeContext []string `json:"before_context,omitempty"`
	AfterContext  []string `json:"after_context,omitempty"`
	OldText       string   `json:"old_text,omitempty"`
	NewText       string   `json:"new_text,omitempty"`
	LinesAdded    int      `json:"lines_added,omitempty"`
	LinesRemoved  int      `json:"lines_removed,omitempty"`
}

type ToolFileDisplay struct {
	Path       string `json:"path"`
	StartLine  int    `json:"start_line,omitempty"`
	EndLine    int    `json:"end_line,omitempty"`
	TotalLines int    `json:"total_lines,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	IsDir      bool   `json:"is_dir,omitempty"`
	EntryCount int    `json:"entry_count,omitempty"`
}

type ToolInvocation struct {
	CallID       string        `json:"call_id"`
	Name         string        `json:"name"`
	Arguments    string        `json:"arguments"`
	Intent       string        `json:"intent,omitempty"`
	Result       string        `json:"result,omitempty"`
	Error        string        `json:"error,omitempty"`
	BashJobID    string        `json:"bash_job_id,omitempty"`
	BashState    string        `json:"bash_state,omitempty"`
	BashExitCode *int          `json:"bash_exit_code,omitempty"`
	OutputChunks []OutputChunk `json:"output_chunks,omitempty"`
	Display      *ToolDisplay  `json:"display,omitempty"`
}

type Turn struct {
	ID         TurnID     `json:"id"`
	State      State      `json:"state"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type Generation struct {
	ID     GenerationID `json:"id"`
	TurnID TurnID       `json:"turn_id"`
	State  State        `json:"state"`
}

type Snapshot struct {
	Version     int          `json:"version"`
	Turns       []Turn       `json:"turns"`
	Generations []Generation `json:"generations"`
	Items       []Item       `json:"items"`
}

// Transcript owns the canonical conversation record. stateMu serializes the
// record itself (mutators take it for their whole read-modify-write,
// Snapshot takes it for its copy); subscribersMu guards only the listener
// registry so Subscribe/cancel churn is safe independently of who mutates.
// Listeners are always invoked with neither lock held.
type Transcript struct {
	stateMu        sync.Mutex
	turns          map[TurnID]Turn
	generations    map[GenerationID]Generation
	items          []Item
	itemIndex      map[ItemID]int
	subscribersMu  sync.Mutex
	subscribers    map[uint64]func(Snapshot)
	notifySubs     map[uint64]func()
	nextSubscriber uint64
}

func New() *Transcript {
	return &Transcript{
		turns:       make(map[TurnID]Turn),
		generations: make(map[GenerationID]Generation),
		itemIndex:   make(map[ItemID]int),
		subscribers: make(map[uint64]func(Snapshot)),
		notifySubs:  make(map[uint64]func()),
	}
}

// ItemCount returns the number of items in the transcript without allocating
// or cloning a Snapshot.
func (t *Transcript) ItemCount() int {
	if t == nil {
		return 0
	}
	t.stateMu.Lock()
	n := len(t.items)
	t.stateMu.Unlock()
	return n
}

func (t *Transcript) Subscribe(listener func(Snapshot)) func() {
	t.subscribersMu.Lock()
	if t.subscribers == nil {
		t.subscribers = make(map[uint64]func(Snapshot))
	}
	t.nextSubscriber++
	id := t.nextSubscriber
	t.subscribers[id] = listener
	t.subscribersMu.Unlock()
	listener(t.Snapshot())
	var once sync.Once
	return func() {
		once.Do(func() {
			t.subscribersMu.Lock()
			delete(t.subscribers, id)
			t.subscribersMu.Unlock()
		})
	}
}

// SubscribeNotify registers a zero-clone change notification listener invoked
// after every mutation without building or cloning a Snapshot. Unlike
// Subscribe, listener is not called synchronously upon registration.
func (t *Transcript) SubscribeNotify(listener func()) func() {
	if listener == nil {
		return func() {}
	}
	t.subscribersMu.Lock()
	if t.notifySubs == nil {
		t.notifySubs = make(map[uint64]func())
	}
	t.nextSubscriber++
	id := t.nextSubscriber
	t.notifySubs[id] = listener
	t.subscribersMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.subscribersMu.Lock()
			delete(t.notifySubs, id)
			t.subscribersMu.Unlock()
		})
	}
}

// publishMutation fans the current record out to the listeners registered at
// publish time. Both locks are released before any listener runs, so a
// listener may read the transcript without deadlocking. The snapshot is built
// only when there is someone to receive it: a hub recorder with no attached
// snapshot listeners must stay cheap enough to drain the agent bus buffer (128
// events) under load, or the bus drops it.
func (t *Transcript) publishMutation() {
	var notifyStack [4]func()
	var notifyListeners []func()
	var listeners []func(Snapshot)

	t.subscribersMu.Lock()
	if n := len(t.notifySubs); n > 0 {
		if n <= len(notifyStack) {
			notifyListeners = notifyStack[:0]
		} else {
			notifyListeners = make([]func(), 0, n)
		}
		for _, listener := range t.notifySubs {
			notifyListeners = append(notifyListeners, listener)
		}
	}
	if len(t.subscribers) > 0 {
		listeners = make([]func(Snapshot), 0, len(t.subscribers))
		for _, listener := range t.subscribers {
			listeners = append(listeners, listener)
		}
	}
	t.subscribersMu.Unlock()

	for _, listener := range notifyListeners {
		listener()
	}
	if len(listeners) == 0 {
		return
	}
	t.stateMu.Lock()
	snapshot := t.snapshotLocked()
	t.stateMu.Unlock()
	for _, listener := range listeners {
		listener(cloneSnapshot(snapshot))
	}
}

// cloneSnapshot copies a snapshot deeply enough that a listener mutating its
// copy (text, tool results) cannot change what any other observer sees.
func cloneSnapshot(snapshot Snapshot) Snapshot {
	clone := Snapshot{
		Version:     snapshot.Version,
		Turns:       make([]Turn, len(snapshot.Turns)),
		Generations: make([]Generation, len(snapshot.Generations)),
		Items:       make([]Item, len(snapshot.Items)),
	}
	for index, turn := range snapshot.Turns {
		clone.Turns[index] = cloneTurn(turn)
	}
	copy(clone.Generations, snapshot.Generations)
	for index, item := range snapshot.Items {
		clone.Items[index] = cloneItem(item)
	}
	return clone
}

func (t *Transcript) AddUserMessage(itemID ItemID, turnID TurnID, text, model, provider string) error {
	return t.AddUserMessageWithAuthor(itemID, turnID, text, model, provider, "", "")
}

func (t *Transcript) AddUserMessageWithAuthor(itemID ItemID, turnID TurnID, text, model, provider, authorID, authorName string) error {
	// The turn start and the user item publish separately (as they did before
	// the record was locked): observers see the opened turn and then the
	// message carried on it.
	if err := t.mutate(func() error {
		if err := t.validateNewIDs(itemID, turnID); err != nil {
			return err
		}
		return t.startTurnLocked(turnID)
	}); err != nil {
		return err
	}
	return t.mutate(func() error {
		started := time.Now().Round(0)
		t.appendItem(Item{
			ID:         itemID,
			TurnID:     turnID,
			Kind:       KindUserMessage,
			State:      StateSucceeded,
			Text:       text,
			Model:      model,
			Provider:   provider,
			AuthorID:   authorID,
			AuthorName: authorName,
			StartedAt:  &started,
		})
		return nil
	})
}

// RemoveItem removes an existing item by ID (used when rolling back an
// optimistic local user bubble whose send was diverted to the queue). If the
// item's turn has no remaining items or generations, the empty turn record is
// also removed.
func (t *Transcript) RemoveItem(id ItemID) bool {
	if t == nil || id == "" {
		return false
	}
	removed := false
	_ = t.mutate(func() error {
		idx, ok := t.itemIndex[id]
		if !ok {
			return errors.New("not found")
		}
		turnID := t.items[idx].TurnID
		delete(t.itemIndex, id)
		copy(t.items[idx:], t.items[idx+1:])
		t.items[len(t.items)-1] = Item{}
		t.items = t.items[:len(t.items)-1]
		for i := idx; i < len(t.items); i++ {
			t.itemIndex[t.items[i].ID] = i
		}
		if turnID != "" {
			hasTurnRef := false
			for _, item := range t.items {
				if item.TurnID == turnID {
					hasTurnRef = true
					break
				}
			}
			if !hasTurnRef {
				for _, gen := range t.generations {
					if gen.TurnID == turnID {
						hasTurnRef = true
						break
					}
				}
			}
			if !hasTurnRef {
				delete(t.turns, turnID)
			}
		}
		removed = true
		return nil
	})
	return removed
}

func (t *Transcript) AddSubagentSetup(itemID ItemID, turnID TurnID, setup SubagentSetupInfo) error {
	return t.mutate(func() error {
		if turnID == "" {
			return errors.New("turn ID cannot be empty")
		}
		if itemID == "" {
			return errors.New("item ID cannot be empty")
		}
		if _, exists := t.itemIndex[itemID]; exists {
			return fmt.Errorf("item ID %q already exists", itemID)
		}
		if _, exists := t.turns[turnID]; !exists {
			t.turns[turnID] = Turn{ID: turnID, State: StateSucceeded}
		}
		copied := cloneSubagentSetupInfo(&setup)
		t.appendItem(Item{
			ID:            itemID,
			TurnID:        turnID,
			Kind:          KindSubagentSetup,
			State:         StateSucceeded,
			SubagentSetup: copied,
		})
		return nil
	})
}

// mutate runs body under the record lock and, when it succeeded, publishes
// the resulting state. Listeners run with no lock held.
func (t *Transcript) mutate(body func() error) error {
	t.stateMu.Lock()
	err := body()
	t.stateMu.Unlock()
	if err == nil {
		t.publishMutation()
	}
	return err
}

func (t *Transcript) StartTurn(turnID TurnID) error {
	return t.mutate(func() error { return t.startTurnLocked(turnID) })
}

func (t *Transcript) startTurnLocked(turnID TurnID) error {
	if turnID == "" {
		return errors.New("turn ID cannot be empty")
	}
	if _, exists := t.turns[turnID]; exists {
		return fmt.Errorf("turn ID %q already exists", turnID)
	}
	t.turns[turnID] = Turn{ID: turnID, State: StateRunning}
	return nil
}

func (t *Transcript) StartGeneration(turnID TurnID, generationID GenerationID) error {
	return t.mutate(func() error { return t.startGenerationLocked(turnID, generationID) })
}

func (t *Transcript) startGenerationLocked(turnID TurnID, generationID GenerationID) error {
	turn, ok := t.turns[turnID]
	if !ok || turn.State != StateRunning {
		return fmt.Errorf("turn %q is not active", turnID)
	}
	for _, generation := range t.generations {
		if generation.TurnID == turnID && generation.State == StateRunning {
			return fmt.Errorf("turn %q already has an active generation", turnID)
		}
	}
	if generationID == "" {
		return errors.New("generation ID cannot be empty")
	}
	if _, exists := t.generations[generationID]; exists {
		return fmt.Errorf("generation ID %q already exists", generationID)
	}
	t.generations[generationID] = Generation{ID: generationID, TurnID: turnID, State: StateRunning}
	return nil
}

func (t *Transcript) StartTextRun(itemID ItemID, turnID TurnID, generationID GenerationID, kind Kind) error {
	return t.StartTextRunAt(itemID, turnID, generationID, kind, time.Now())
}

func (t *Transcript) StartTextRunAt(itemID ItemID, turnID TurnID, generationID GenerationID, kind Kind, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	return t.mutate(func() error { return t.startTextRunLocked(itemID, turnID, generationID, kind, at) })
}

func (t *Transcript) startTextRunLocked(itemID ItemID, turnID TurnID, generationID GenerationID, kind Kind, at time.Time) error {
	if err := t.validateNewItem(itemID, turnID); err != nil {
		return err
	}
	if kind != KindAssistantText && kind != KindReasoning {
		return fmt.Errorf("kind %q is not a text run", kind)
	}
	if err := t.validateGeneration(turnID, generationID, true); err != nil {
		return err
	}
	item := Item{ID: itemID, TurnID: turnID, GenerationID: generationID, Kind: kind, State: StateStreaming}
	if kind == KindReasoning || kind == KindAssistantText {
		started := at
		item.StartedAt = &started
	}
	t.appendItem(item)
	return nil
}

// FinishReasoningAt idempotently records when a reasoning item stopped streaming
// without altering its item state (preserving active-generation validation invariants).
func (t *Transcript) FinishReasoningAt(itemID ItemID, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	changed := false
	t.stateMu.Lock()
	index, ok := t.itemIndex[itemID]
	if !ok {
		t.stateMu.Unlock()
		return fmt.Errorf("item %q does not exist", itemID)
	}
	item := &t.items[index]
	if item.Kind != KindReasoning {
		t.stateMu.Unlock()
		return fmt.Errorf("item %q is not a reasoning item", itemID)
	}
	if item.FinishedAt == nil {
		finished := at
		item.FinishedAt = &finished
		changed = true
	}
	t.stateMu.Unlock()
	if changed {
		t.publishMutation()
	}
	return nil
}

func (t *Transcript) AppendText(itemID ItemID, chunk string) error {
	return t.mutate(func() error { return t.appendTextLocked(itemID, chunk) })
}

func (t *Transcript) appendTextLocked(itemID ItemID, chunk string) error {
	index, ok := t.itemIndex[itemID]
	if !ok {
		return fmt.Errorf("item %q does not exist", itemID)
	}
	item := &t.items[index]
	if item.Kind != KindAssistantText && item.Kind != KindReasoning {
		return fmt.Errorf("item %q is not a text run", itemID)
	}
	if item.State != StateStreaming {
		return fmt.Errorf("text item %q is not streaming", itemID)
	}
	item.Text += chunk
	return nil
}

func (t *Transcript) StartTool(itemID ItemID, turnID TurnID, generationID GenerationID, callID, name, arguments string, intents ...string) error {
	return t.mutate(func() error {
		return t.startToolLocked(itemID, turnID, generationID, callID, name, arguments, intents...)
	})
}

func (t *Transcript) startToolLocked(itemID ItemID, turnID TurnID, generationID GenerationID, callID, name, arguments string, intents ...string) error {
	if err := t.validateNewItem(itemID, turnID); err != nil {
		return err
	}
	if callID == "" || name == "" {
		return errors.New("tool call ID and name are required")
	}
	if err := t.validateGeneration(turnID, generationID, false); err != nil {
		return err
	}
	for _, item := range t.items {
		if item.Kind == KindToolInvocation && item.TurnID == turnID && item.GenerationID == generationID && item.Tool.CallID == callID {
			return fmt.Errorf("tool call ID %q already exists in generation %q", callID, generationID)
		}
	}
	intent := ""
	if len(intents) > 0 {
		intent = intents[0]
	}
	t.appendItem(Item{
		ID:           itemID,
		TurnID:       turnID,
		GenerationID: generationID,
		Kind:         KindToolInvocation,
		State:        StateRunning,
		Tool:         &ToolInvocation{CallID: callID, Name: name, Arguments: arguments, Intent: intent},
	})
	return nil
}

func (t *Transcript) FinishTool(itemID ItemID, result, toolError string, outcome State) error {
	return t.mutate(func() error { return t.finishToolLocked(itemID, result, toolError, outcome) })
}

func (t *Transcript) finishToolLocked(itemID ItemID, result, toolError string, outcome State) error {
	index, ok := t.itemIndex[itemID]
	if !ok {
		return fmt.Errorf("item %q does not exist", itemID)
	}
	item := &t.items[index]
	if item.Kind != KindToolInvocation || item.Tool == nil {
		return fmt.Errorf("item %q is not a tool invocation", itemID)
	}
	if item.State != StateRunning {
		return fmt.Errorf("tool item %q is not running", itemID)
	}
	if !isTerminalState(outcome) {
		return fmt.Errorf("state %q is not a terminal outcome", outcome)
	}
	item.Tool.Result = result
	item.Tool.Error = toolError
	item.State = outcome
	return nil
}

// UpdateToolDisplay persists structured display metadata on an existing tool
// invocation item.
func (t *Transcript) UpdateToolDisplay(id ItemID, display *ToolDisplay) error {
	return t.mutate(func() error {
		index, ok := t.itemIndex[id]
		if !ok {
			return fmt.Errorf("item %q does not exist", id)
		}
		item := &t.items[index]
		if item.Kind != KindToolInvocation || item.Tool == nil {
			return fmt.Errorf("item %q is not a tool invocation", id)
		}
		item.Tool.Display = cloneToolDisplay(display)
		return nil
	})
}

// UpdateToolBashOutcome persists bash job metadata and chronologically ordered
// output chunks (capped at 256 KB) on an existing tool invocation item.
func (t *Transcript) UpdateToolBashOutcome(id ItemID, jobID, bashState string, exitCode *int, chunks []OutputChunk) error {
	return t.mutate(func() error {
		index, ok := t.itemIndex[id]
		if !ok {
			return fmt.Errorf("item %q does not exist", id)
		}
		item := &t.items[index]
		if item.Kind != KindToolInvocation || item.Tool == nil {
			return fmt.Errorf("item %q is not a tool invocation", id)
		}
		if jobID != "" {
			item.Tool.BashJobID = jobID
		}
		if bashState != "" {
			item.Tool.BashState = bashState
		}
		if exitCode != nil {
			code := *exitCode
			item.Tool.BashExitCode = &code
		}
		if chunks != nil {
			item.Tool.OutputChunks = capOutputChunks(chunks, maxPersistedBashOutputBytes)
		}
		return nil
	})
}

func capOutputChunks(chunks []OutputChunk, maxBytes int) []OutputChunk {
	if len(chunks) == 0 {
		return nil
	}
	out := make([]OutputChunk, 0, len(chunks))
	total := 0
	for _, c := range chunks {
		if c.Data == "" {
			continue
		}
		if maxBytes > 0 && total >= maxBytes {
			break
		}
		data := c.Data
		if maxBytes > 0 && total+len(data) > maxBytes {
			data = data[:maxBytes-total]
		}
		total += len(data)
		out = append(out, OutputChunk{Stream: c.Stream, Data: data})
	}
	return out
}

func (t *Transcript) AddNotice(itemID ItemID, turnID TurnID, text string) error {
	return t.AddNoticeWithState(itemID, turnID, text, StateSucceeded)
}

func (t *Transcript) AddNoticeWithState(itemID ItemID, turnID TurnID, text string, state State) error {
	return t.AddNoticeWithTarget(itemID, turnID, text, state, "")
}

func (t *Transcript) AddNoticeWithTarget(itemID ItemID, turnID TurnID, text string, state State, targetItemID ItemID) error {
	return t.mutate(func() error { return t.addNoticeLocked(itemID, turnID, text, state, targetItemID) })
}

func (t *Transcript) addNoticeLocked(itemID ItemID, turnID TurnID, text string, state State, targetItemID ItemID) error {
	if err := t.validateNewItem(itemID, turnID); err != nil {
		return err
	}
	if !isTerminalState(state) {
		return fmt.Errorf("state %q is not a terminal outcome", state)
	}
	t.appendItem(Item{ID: itemID, TurnID: turnID, Kind: KindNotice, State: state, Text: text, TargetItemID: targetItemID})
	return nil
}

func (t *Transcript) StartNotice(itemID ItemID, turnID TurnID, text string) error {
	return t.mutate(func() error { return t.startNoticeLocked(itemID, turnID, text) })
}

func (t *Transcript) startNoticeLocked(itemID ItemID, turnID TurnID, text string) error {
	if err := t.validateNewItem(itemID, turnID); err != nil {
		return err
	}
	t.appendItem(Item{ID: itemID, TurnID: turnID, Kind: KindNotice, State: StateRunning, Stateful: true, Text: text})
	return nil
}

func (t *Transcript) UpdateNotice(itemID ItemID, text string, state State) error {
	return t.mutate(func() error { return t.updateNoticeLocked(itemID, text, state) })
}

// RemoveNotice deletes a notice item from the record. Stateful notices that
// resolve without a durable result — for instance a selection popup — leave no
// trace behind. Items after the removed one are re-indexed.
func (t *Transcript) RemoveNotice(itemID ItemID) error {
	return t.mutate(func() error {
		index, ok := t.itemIndex[itemID]
		if !ok {
			return fmt.Errorf("item %q does not exist", itemID)
		}
		if t.items[index].Kind != KindNotice {
			return fmt.Errorf("item %q is not a notice", itemID)
		}
		t.items = append(t.items[:index], t.items[index+1:]...)
		for i := index; i < len(t.items); i++ {
			t.itemIndex[t.items[i].ID] = i
		}
		delete(t.itemIndex, itemID)
		return nil
	})
}

func (t *Transcript) updateNoticeLocked(itemID ItemID, text string, state State) error {
	index, ok := t.itemIndex[itemID]
	if !ok {
		return fmt.Errorf("item %q does not exist", itemID)
	}
	item := &t.items[index]
	if item.Kind != KindNotice {
		return fmt.Errorf("item %q is not a notice", itemID)
	}
	if !isValidState(state) || state == StateStreaming {
		return fmt.Errorf("invalid notice state %q", state)
	}
	if state == StateRunning {
		turn, exists := t.turns[item.TurnID]
		if !exists || turn.State != StateRunning {
			return fmt.Errorf("turn %q is not active", item.TurnID)
		}
	}
	item.Text = text
	item.State = state
	return nil
}

func (t *Transcript) FinishGeneration(turnID TurnID, generationID GenerationID, outcome State) error {
	return t.mutate(func() error { return t.finishGenerationLocked(turnID, generationID, outcome) })
}

func (t *Transcript) finishGenerationLocked(turnID TurnID, generationID GenerationID, outcome State) error {
	generation, ok := t.generations[generationID]
	if !ok || generation.TurnID != turnID {
		return fmt.Errorf("generation %q does not belong to turn %q", generationID, turnID)
	}
	if generation.State != StateRunning {
		return fmt.Errorf("generation %q is not active", generationID)
	}
	if !isTerminalState(outcome) {
		return fmt.Errorf("state %q is not a terminal outcome", outcome)
	}
	generation.State = outcome
	t.generations[generationID] = generation
	now := time.Now()
	for index := range t.items {
		item := &t.items[index]
		if item.TurnID == turnID && item.GenerationID == generationID {
			if item.State == StateStreaming {
				item.State = outcome
			}
			if (item.Kind == KindReasoning || item.Kind == KindAssistantText) && item.FinishedAt == nil {
				finished := now
				item.FinishedAt = &finished
			}
		}
	}
	return nil
}

func (t *Transcript) FinishTurn(turnID TurnID, outcome State) error {
	return t.mutate(func() error { return t.finishTurnLocked(turnID, outcome) })
}

func (t *Transcript) finishTurnLocked(turnID TurnID, outcome State) error {
	turn, ok := t.turns[turnID]
	if !ok || turn.State != StateRunning {
		return fmt.Errorf("turn %q is not active", turnID)
	}
	if !isTerminalState(outcome) {
		return fmt.Errorf("state %q is not a terminal outcome", outcome)
	}
	now := time.Now()
	turn.State = outcome
	if turn.FinishedAt == nil {
		finished := now
		turn.FinishedAt = &finished
	}
	t.turns[turnID] = turn
	for id, generation := range t.generations {
		if generation.TurnID == turnID && generation.State == StateRunning {
			generation.State = outcome
			t.generations[id] = generation
		}
	}
	for index := range t.items {
		item := &t.items[index]
		if item.TurnID != turnID {
			continue
		}
		if item.State == StateStreaming {
			item.State = outcome
		} else if (item.Kind == KindToolInvocation || item.Kind == KindNotice) && item.State == StateRunning {
			item.State = outcome
			if outcome == StateSucceeded {
				item.State = StateIncomplete
			}
		}
		if (item.Kind == KindReasoning || item.Kind == KindAssistantText) && item.FinishedAt == nil {
			finished := now
			item.FinishedAt = &finished
		}
	}
	return nil
}

func (t *Transcript) Snapshot() Snapshot {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.snapshotLocked()
}

func (t *Transcript) snapshotLocked() Snapshot {
	snapshot := Snapshot{
		Version:     SnapshotVersion,
		Turns:       make([]Turn, 0, len(t.turns)),
		Generations: make([]Generation, 0, len(t.generations)),
		Items:       make([]Item, len(t.items)),
	}
	for _, turn := range t.turns {
		snapshot.Turns = append(snapshot.Turns, cloneTurn(turn))
	}
	for _, generation := range t.generations {
		snapshot.Generations = append(snapshot.Generations, generation)
	}
	sort.Slice(snapshot.Turns, func(left, right int) bool {
		return snapshot.Turns[left].ID < snapshot.Turns[right].ID
	})
	sort.Slice(snapshot.Generations, func(left, right int) bool {
		return snapshot.Generations[left].ID < snapshot.Generations[right].ID
	})
	for index, item := range t.items {
		snapshot.Items[index] = cloneItem(item)
	}
	return snapshot
}

func (s Snapshot) Validate() error {
	if s.Version != SnapshotVersion {
		return fmt.Errorf("unsupported transcript snapshot version %d", s.Version)
	}
	turns := make(map[TurnID]Turn, len(s.Turns))
	for _, turn := range s.Turns {
		if turn.ID == "" || !isValidState(turn.State) || turn.State == StateStreaming {
			return fmt.Errorf("invalid turn %q", turn.ID)
		}
		if _, exists := turns[turn.ID]; exists {
			return fmt.Errorf("duplicate turn ID %q", turn.ID)
		}
		turns[turn.ID] = turn
	}
	generations := make(map[GenerationID]Generation, len(s.Generations))
	activeGenerations := make(map[TurnID]struct{})
	for _, generation := range s.Generations {
		turn, exists := turns[generation.TurnID]
		if generation.ID == "" || !exists || !isValidState(generation.State) || generation.State == StateStreaming {
			return fmt.Errorf("invalid generation %q", generation.ID)
		}
		if turn.State != StateRunning && generation.State == StateRunning {
			return fmt.Errorf("active generation %q belongs to terminal turn", generation.ID)
		}
		if generation.State == StateRunning {
			if _, exists := activeGenerations[generation.TurnID]; exists {
				return fmt.Errorf("turn %q has multiple active generations", generation.TurnID)
			}
			activeGenerations[generation.TurnID] = struct{}{}
		}
		if _, exists := generations[generation.ID]; exists {
			return fmt.Errorf("duplicate generation ID %q", generation.ID)
		}
		generations[generation.ID] = generation
	}
	itemIDs := make(map[ItemID]struct{}, len(s.Items))
	type toolCallKey struct {
		turnID       TurnID
		generationID GenerationID
		callID       string
	}
	toolCalls := make(map[toolCallKey]struct{})
	for _, item := range s.Items {
		turn, exists := turns[item.TurnID]
		if item.ID == "" || !exists || !isValidState(item.State) {
			return fmt.Errorf("invalid item %q", item.ID)
		}
		if _, exists := itemIDs[item.ID]; exists {
			return fmt.Errorf("duplicate item ID %q", item.ID)
		}
		itemIDs[item.ID] = struct{}{}
		if turn.State != StateRunning && (item.State == StateRunning || item.State == StateStreaming) {
			return fmt.Errorf("open item %q belongs to terminal turn", item.ID)
		}
		if item.GenerationID != "" {
			generation, exists := generations[item.GenerationID]
			if !exists || generation.TurnID != item.TurnID {
				return fmt.Errorf("item %q references an unknown generation", item.ID)
			}
			if item.State == StateStreaming && generation.State != StateRunning {
				return fmt.Errorf("streaming item %q belongs to terminal generation", item.ID)
			}
			if (item.Kind == KindAssistantText || item.Kind == KindReasoning) && item.State != StateStreaming && generation.State == StateRunning {
				return fmt.Errorf("terminal text item %q belongs to active generation", item.ID)
			}
		}
		switch item.Kind {
		case KindUserMessage:
			if item.GenerationID != "" || item.Tool != nil || item.SubagentSetup != nil || item.State != StateSucceeded {
				return fmt.Errorf("invalid %q item %q", item.Kind, item.ID)
			}
		case KindSubagentSetup:
			if item.GenerationID != "" || item.Tool != nil || item.SubagentSetup == nil || item.State != StateSucceeded {
				return fmt.Errorf("invalid %q item %q", item.Kind, item.ID)
			}
		case KindNotice:
			if item.GenerationID != "" || item.Tool != nil || item.SubagentSetup != nil || item.State == StateStreaming || (item.State == StateRunning && !item.Stateful) {
				return fmt.Errorf("invalid notice item %q", item.ID)
			}
		case KindAssistantText, KindReasoning:
			if item.GenerationID == "" || item.Tool != nil || item.SubagentSetup != nil || item.State == StateRunning {
				return fmt.Errorf("invalid text item %q", item.ID)
			}
		case KindToolInvocation:
			if item.GenerationID == "" || item.Tool == nil || item.SubagentSetup != nil || item.Tool.CallID == "" || item.Tool.Name == "" || item.State == StateStreaming {
				return fmt.Errorf("invalid tool item %q", item.ID)
			}
			key := toolCallKey{turnID: item.TurnID, generationID: item.GenerationID, callID: item.Tool.CallID}
			if _, exists := toolCalls[key]; exists {
				return fmt.Errorf("duplicate tool call ID %q in generation", item.Tool.CallID)
			}
			toolCalls[key] = struct{}{}
		default:
			return fmt.Errorf("unknown item kind %q", item.Kind)
		}
	}
	return nil
}

func Restore(snapshot Snapshot) (*Transcript, error) {
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}
	transcript := New()
	for _, turn := range snapshot.Turns {
		transcript.turns[turn.ID] = cloneTurn(turn)
	}
	for _, generation := range snapshot.Generations {
		transcript.generations[generation.ID] = generation
	}
	for _, item := range snapshot.Items {
		transcript.appendItem(cloneItem(item))
	}
	return transcript, nil
}

func NormalizeInterrupted(snapshot Snapshot) (Snapshot, error) {
	if err := snapshot.Validate(); err != nil {
		return Snapshot{}, err
	}
	interrupted := false
	var noticeTurnID TurnID
	for turnIndex := range snapshot.Turns {
		if snapshot.Turns[turnIndex].State == StateRunning {
			interrupted = true
			noticeTurnID = snapshot.Turns[turnIndex].ID
			snapshot.Turns[turnIndex].State = StateIncomplete
		}
	}
	for generationIndex := range snapshot.Generations {
		if snapshot.Generations[generationIndex].State == StateRunning {
			snapshot.Generations[generationIndex].State = StateIncomplete
		}
	}
	for itemIndex := range snapshot.Items {
		item := &snapshot.Items[itemIndex]
		if item.State == StateRunning || item.State == StateStreaming {
			item.State = StateIncomplete
		}
		if item.Tool != nil && item.Tool.BashState == "running" {
			item.Tool.BashState = "incomplete"
		}
	}
	if interrupted {
		itemID := ItemID("session-interrupted")
		for index := 1; containsItemID(snapshot.Items, itemID); index++ {
			itemID = ItemID("session-interrupted-" + strconv.Itoa(index))
		}
		snapshot.Items = append(snapshot.Items, Item{ID: itemID, TurnID: noticeTurnID, Kind: KindNotice, State: StateIncomplete, Text: "[Session interrupted]"})
	}
	return snapshot, snapshot.Validate()
}

func containsItemID(items []Item, itemID ItemID) bool {
	for _, item := range items {
		if item.ID == itemID {
			return true
		}
	}
	return false
}

// validateNewIDs, validateNewItem, validateGeneration, and appendItem all
// read or write the record directly: callers must hold stateMu (or, for
// Restore, own the transcript exclusively before it is shared).
func (t *Transcript) validateNewIDs(itemID ItemID, turnID TurnID) error {
	if turnID == "" {
		return errors.New("turn ID cannot be empty")
	}
	if _, exists := t.turns[turnID]; exists {
		return fmt.Errorf("turn ID %q already exists", turnID)
	}
	if itemID == "" {
		return errors.New("item ID cannot be empty")
	}
	if _, exists := t.itemIndex[itemID]; exists {
		return fmt.Errorf("item ID %q already exists", itemID)
	}
	return nil
}

func (t *Transcript) validateNewItem(itemID ItemID, turnID TurnID) error {
	if itemID == "" {
		return errors.New("item ID cannot be empty")
	}
	if _, exists := t.itemIndex[itemID]; exists {
		return fmt.Errorf("item ID %q already exists", itemID)
	}
	turn, exists := t.turns[turnID]
	if !exists || turn.State != StateRunning {
		return fmt.Errorf("turn %q is not active", turnID)
	}
	return nil
}

func (t *Transcript) validateGeneration(turnID TurnID, generationID GenerationID, requireActive bool) error {
	generation, exists := t.generations[generationID]
	if !exists || generation.TurnID != turnID {
		return fmt.Errorf("generation %q does not belong to turn %q", generationID, turnID)
	}
	if requireActive && generation.State != StateRunning {
		return fmt.Errorf("generation %q is not active", generationID)
	}
	return nil
}

func (t *Transcript) appendItem(item Item) {
	t.itemIndex[item.ID] = len(t.items)
	t.items = append(t.items, item)
}

func cloneTurn(turn Turn) Turn {
	if turn.FinishedAt != nil {
		finished := *turn.FinishedAt
		turn.FinishedAt = &finished
	}
	return turn
}

func cloneItem(item Item) Item {
	if item.Tool != nil {
		tool := *item.Tool
		if item.Tool.BashExitCode != nil {
			code := *item.Tool.BashExitCode
			tool.BashExitCode = &code
		}
		if len(item.Tool.OutputChunks) > 0 {
			tool.OutputChunks = make([]OutputChunk, len(item.Tool.OutputChunks))
			copy(tool.OutputChunks, item.Tool.OutputChunks)
		}
		if item.Tool.Display != nil {
			tool.Display = cloneToolDisplay(item.Tool.Display)
		}
		item.Tool = &tool
	}
	if item.SubagentSetup != nil {
		item.SubagentSetup = cloneSubagentSetupInfo(item.SubagentSetup)
	}
	if item.StartedAt != nil {
		started := *item.StartedAt
		item.StartedAt = &started
	}
	if item.FinishedAt != nil {
		finished := *item.FinishedAt
		item.FinishedAt = &finished
	}
	return item
}

func cloneToolDisplay(d *ToolDisplay) *ToolDisplay {
	if d == nil {
		return nil
	}
	copied := *d
	if d.Diff != nil {
		diffCopy := *d.Diff
		if len(d.Diff.BeforeContext) > 0 {
			diffCopy.BeforeContext = append([]string(nil), d.Diff.BeforeContext...)
		}
		if len(d.Diff.AfterContext) > 0 {
			diffCopy.AfterContext = append([]string(nil), d.Diff.AfterContext...)
		}
		copied.Diff = &diffCopy
	}
	if d.File != nil {
		fileCopy := *d.File
		copied.File = &fileCopy
	}
	return &copied
}

func cloneSubagentSetupInfo(info *SubagentSetupInfo) *SubagentSetupInfo {
	if info == nil {
		return nil
	}
	copied := *info
	if len(info.AllowedTools) > 0 {
		copied.AllowedTools = append([]string(nil), info.AllowedTools...)
	}
	if len(info.Permissions) > 0 {
		copied.Permissions = append([]string(nil), info.Permissions...)
	}
	return &copied
}

func isTerminalState(state State) bool {
	return state == StateSucceeded || state == StateFailed || state == StateCanceled || state == StateIncomplete
}

func isValidState(state State) bool {
	return state == StateRunning || state == StateStreaming || isTerminalState(state)
}
