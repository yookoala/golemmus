package transcript

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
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
	ID           ItemID          `json:"id"`
	TurnID       TurnID          `json:"turn_id"`
	GenerationID GenerationID    `json:"generation_id,omitempty"`
	Kind         Kind            `json:"kind"`
	State        State           `json:"state"`
	Text         string          `json:"text,omitempty"`
	Model        string          `json:"model,omitempty"`
	Provider     string          `json:"provider,omitempty"`
	Tool         *ToolInvocation `json:"tool,omitempty"`
}

type ToolInvocation struct {
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Intent    string `json:"intent,omitempty"`
	Result    string `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
}

type Turn struct {
	ID    TurnID `json:"id"`
	State State  `json:"state"`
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

type Transcript struct {
	turns          map[TurnID]Turn
	generations    map[GenerationID]Generation
	items          []Item
	itemIndex      map[ItemID]int
	subscribers    map[uint64]func(Snapshot)
	nextSubscriber uint64
}

func New() *Transcript {
	return &Transcript{
		turns:       make(map[TurnID]Turn),
		generations: make(map[GenerationID]Generation),
		itemIndex:   make(map[ItemID]int),
	}
}

func (t *Transcript) Subscribe(listener func(Snapshot)) func() {
	if t.subscribers == nil {
		t.subscribers = make(map[uint64]func(Snapshot))
	}
	t.nextSubscriber++
	id := t.nextSubscriber
	t.subscribers[id] = listener
	listener(t.Snapshot())
	return func() { delete(t.subscribers, id) }
}

func (t *Transcript) publishMutation() {
	for _, listener := range t.subscribers {
		listener(t.Snapshot())
	}
}

func (t *Transcript) AddUserMessage(itemID ItemID, turnID TurnID, text, model, provider string) error {
	if err := t.validateNewIDs(itemID, turnID); err != nil {
		return err
	}
	if err := t.StartTurn(turnID); err != nil {
		return err
	}
	t.appendItem(Item{ID: itemID, TurnID: turnID, Kind: KindUserMessage, State: StateSucceeded, Text: text, Model: model, Provider: provider})
	t.publishMutation()
	return nil
}

func (t *Transcript) StartTurn(turnID TurnID) error {
	if turnID == "" {
		return errors.New("turn ID cannot be empty")
	}
	if _, exists := t.turns[turnID]; exists {
		return fmt.Errorf("turn ID %q already exists", turnID)
	}
	t.turns[turnID] = Turn{ID: turnID, State: StateRunning}
	t.publishMutation()
	return nil
}

func (t *Transcript) StartGeneration(turnID TurnID, generationID GenerationID) error {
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
	t.publishMutation()
	return nil
}

func (t *Transcript) StartTextRun(itemID ItemID, turnID TurnID, generationID GenerationID, kind Kind) error {
	if err := t.validateNewItem(itemID, turnID); err != nil {
		return err
	}
	if kind != KindAssistantText && kind != KindReasoning {
		return fmt.Errorf("kind %q is not a text run", kind)
	}
	if err := t.validateGeneration(turnID, generationID, true); err != nil {
		return err
	}
	t.appendItem(Item{ID: itemID, TurnID: turnID, GenerationID: generationID, Kind: kind, State: StateStreaming})
	t.publishMutation()
	return nil
}

func (t *Transcript) AppendText(itemID ItemID, chunk string) error {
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
	t.publishMutation()
	return nil
}

func (t *Transcript) StartTool(itemID ItemID, turnID TurnID, generationID GenerationID, callID, name, arguments string, intents ...string) error {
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
	t.publishMutation()
	return nil
}

func (t *Transcript) FinishTool(itemID ItemID, result, toolError string, outcome State) error {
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
	t.publishMutation()
	return nil
}

func (t *Transcript) AddNotice(itemID ItemID, turnID TurnID, text string) error {
	return t.AddNoticeWithState(itemID, turnID, text, StateSucceeded)
}

func (t *Transcript) AddNoticeWithState(itemID ItemID, turnID TurnID, text string, state State) error {
	if err := t.validateNewItem(itemID, turnID); err != nil {
		return err
	}
	if !isTerminalState(state) {
		return fmt.Errorf("state %q is not a terminal outcome", state)
	}
	t.appendItem(Item{ID: itemID, TurnID: turnID, Kind: KindNotice, State: state, Text: text})
	t.publishMutation()
	return nil
}

func (t *Transcript) FinishGeneration(turnID TurnID, generationID GenerationID, outcome State) error {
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
	for index := range t.items {
		item := &t.items[index]
		if item.TurnID == turnID && item.GenerationID == generationID && item.State == StateStreaming {
			item.State = outcome
		}
	}
	t.publishMutation()
	return nil
}

func (t *Transcript) FinishTurn(turnID TurnID, outcome State) error {
	turn, ok := t.turns[turnID]
	if !ok || turn.State != StateRunning {
		return fmt.Errorf("turn %q is not active", turnID)
	}
	if !isTerminalState(outcome) {
		return fmt.Errorf("state %q is not a terminal outcome", outcome)
	}
	turn.State = outcome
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
		} else if item.Kind == KindToolInvocation && item.State == StateRunning {
			item.State = outcome
			if outcome == StateSucceeded {
				item.State = StateIncomplete
			}
		}
	}
	t.publishMutation()
	return nil
}

func (t *Transcript) Snapshot() Snapshot {
	snapshot := Snapshot{
		Version:     SnapshotVersion,
		Turns:       make([]Turn, 0, len(t.turns)),
		Generations: make([]Generation, 0, len(t.generations)),
		Items:       make([]Item, len(t.items)),
	}
	for _, turn := range t.turns {
		snapshot.Turns = append(snapshot.Turns, turn)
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
			if item.GenerationID != "" || item.Tool != nil || item.State != StateSucceeded {
				return fmt.Errorf("invalid %q item %q", item.Kind, item.ID)
			}
		case KindNotice:
			if item.GenerationID != "" || item.Tool != nil || !isTerminalState(item.State) {
				return fmt.Errorf("invalid notice item %q", item.ID)
			}
		case KindAssistantText, KindReasoning:
			if item.GenerationID == "" || item.Tool != nil || item.State == StateRunning {
				return fmt.Errorf("invalid text item %q", item.ID)
			}
		case KindToolInvocation:
			if item.GenerationID == "" || item.Tool == nil || item.Tool.CallID == "" || item.Tool.Name == "" || item.State == StateStreaming {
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
		transcript.turns[turn.ID] = turn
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

func cloneItem(item Item) Item {
	if item.Tool != nil {
		tool := *item.Tool
		item.Tool = &tool
	}
	return item
}

func isTerminalState(state State) bool {
	return state == StateSucceeded || state == StateFailed || state == StateCanceled || state == StateIncomplete
}

func isValidState(state State) bool {
	return state == StateRunning || state == StateStreaming || isTerminalState(state)
}
