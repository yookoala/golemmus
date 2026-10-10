package agent

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/tmc/langchaingo/llms"
)

// seedHistory installs a prepared conversation through the history owner, the
// same way the session-restore commit does. Tests use it instead of reaching
// into Agent state.
func seedHistory(a *Agent, messages []llms.MessageContent, lastUserIndex int) {
	a.history.Install(messages, lastUserIndex)
}

func testHistoryDefinition() AgentDefinition {
	return AgentDefinition{SystemPrompt: "system prompt"}
}

// mutationRecorder collects mutation deliveries so tests can compare published
// snapshots with the owner's own encoding.
type mutationRecorder struct {
	mu        sync.Mutex
	mutations []HistoryMutation
}

func (r *mutationRecorder) record(mutation HistoryMutation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mutations = append(r.mutations, mutation)
}

func (r *mutationRecorder) all() []HistoryMutation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]HistoryMutation(nil), r.mutations...)
}

func (r *mutationRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.mutations)
}

func TestConversationHistoryInitializeIsIdempotent(t *testing.T) {
	history := newConversationHistory()
	if !history.Initialize(testHistoryDefinition()) {
		t.Fatal("the first initialization did not report a fresh history")
	}
	if history.Initialize(testHistoryDefinition()) {
		t.Fatal("a second initialization reported a fresh history")
	}
	messages, lastUserIndex, version := history.Snapshot()
	if len(messages) != 1 || lastUserIndex != -1 || version != 1 {
		t.Fatalf("initialize state = %d messages, index %d, version %d", len(messages), lastUserIndex, version)
	}
}

func TestConversationHistoryMutationsPublishMatchingSnapshots(t *testing.T) {
	history := newConversationHistory()
	recorder := &mutationRecorder{}
	defer history.Subscribe(recorder.record)()

	history.Initialize(testHistoryDefinition())
	history.AppendUserPrompt("use a tool")
	history.Append(llms.MessageContent{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
		llms.ToolCall{ID: "call", Type: "function", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{}`}},
	}})
	history.Append(llms.MessageContent{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
		llms.ToolCallResponse{ToolCallID: "call", Name: "lookup", Content: "tool result"},
	}})
	if _, err := history.Pop(); err != nil {
		t.Fatal(err)
	}

	encoded, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	mutations := recorder.all()
	// The initial delivery reports the empty history, then one delivery per mutation.
	if len(mutations) != 6 {
		t.Fatalf("mutation count = %d, want 6", len(mutations))
	}
	if mutations[0].Err == nil {
		t.Fatal("the initial delivery of an empty history did not report its encoding error")
	}
	for index, mutation := range mutations[1:] {
		if mutation.Err != nil {
			t.Fatalf("mutation %d reported an encoding error: %v", index+1, mutation.Err)
		}
		if mutation.Version != uint64(index+1) {
			t.Fatalf("mutation %d version = %d", index+1, mutation.Version)
		}
	}
	if string(mutations[len(mutations)-1].Data) != string(encoded) {
		t.Fatal("the last published snapshot does not match the owner encoding")
	}
}

func TestConversationHistoryReplaceOnMatchingVersionPublishesReplacement(t *testing.T) {
	history := newConversationHistory()
	history.Initialize(testHistoryDefinition())
	recorder := &mutationRecorder{}
	defer history.Subscribe(recorder.record)()
	_, _, version := history.Snapshot()

	replacement := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system prompt"),
		llms.TextParts(llms.ChatMessageTypeSystem, "summary"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}
	if err := history.Replace(version, replacement, 2); err != nil {
		t.Fatal(err)
	}
	messages, lastUserIndex, nextVersion := history.Snapshot()
	if len(messages) != 3 || lastUserIndex != 2 || nextVersion != version+1 {
		t.Fatalf("replacement state = %d messages, index %d, version %d", len(messages), lastUserIndex, nextVersion)
	}
	encoded, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	mutations := recorder.all()
	if len(mutations) != 2 || string(mutations[1].Data) != string(encoded) {
		t.Fatalf("replacement published %d mutations: %+v", len(mutations), mutations)
	}
}

func TestConversationHistoryReplaceRejectsStaleVersion(t *testing.T) {
	history := newConversationHistory()
	history.Initialize(testHistoryDefinition())
	recorder := &mutationRecorder{}
	defer history.Subscribe(recorder.record)()
	_, _, staleVersion := history.Snapshot()

	history.AppendUserPrompt("the conversation moved on")
	before, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	beforeVersion := history.Version()
	deliveries := recorder.count()

	err = history.Replace(staleVersion, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "stale replacement"),
	}, 0)
	if !errors.Is(err, ErrHistoryVersionConflict) {
		t.Fatalf("stale replacement error = %v, want %v", err, ErrHistoryVersionConflict)
	}

	after, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("a rejected replacement changed the stored history")
	}
	if history.Version() != beforeVersion {
		t.Fatalf("a rejected replacement moved the version from %d to %d", beforeVersion, history.Version())
	}
	if got := recorder.count(); got != deliveries {
		t.Fatalf("a rejected replacement published %d mutations, want none", got-deliveries)
	}
}

func TestConversationHistoryKeepsCallerHandlesOutOfTheStoredHistory(t *testing.T) {
	history := newConversationHistory()

	parts := []llms.ContentPart{llms.TextContent{Text: "original"}}
	history.Append(llms.MessageContent{Role: llms.ChatMessageTypeAI, Parts: parts})
	parts[0] = llms.TextContent{Text: "caller edit"}

	call := llms.ToolCall{ID: "call", Type: "function", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{"query":"original"}`}}
	history.Append(llms.MessageContent{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{call}})
	call.FunctionCall.Arguments = `{"query":"caller edit"}`

	messages, err := history.Messages()
	if err != nil {
		t.Fatal(err)
	}
	if got := messages[0].Parts[0].(llms.TextContent).Text; got != "original" {
		t.Fatalf("an appended message aliases the caller's parts: %q", got)
	}
	if got := messages[1].Parts[0].(llms.ToolCall).FunctionCall.Arguments; got != `{"query":"original"}` {
		t.Fatalf("an appended tool call aliases the caller's call: %q", got)
	}

	messages[0].Parts[0] = llms.TextContent{Text: "reader edit"}
	messages[1].Parts[0].(llms.ToolCall).FunctionCall.Arguments = `{"query":"reader edit"}`
	stored, err := history.Messages()
	if err != nil {
		t.Fatal(err)
	}
	if got := stored[0].Parts[0].(llms.TextContent).Text; got != "original" {
		t.Fatalf("a reader clone aliases the stored history: %q", got)
	}
	if got := stored[1].Parts[0].(llms.ToolCall).FunctionCall.Arguments; got != `{"query":"original"}` {
		t.Fatalf("a reader clone aliases the stored tool call: %q", got)
	}

	replacement := []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "replacement")}
	if err := history.Replace(history.Version(), replacement, 1); err != nil {
		t.Fatal(err)
	}
	replacement[0].Parts[0] = llms.TextContent{Text: "caller edit"}
	stored, err = history.Messages()
	if err != nil {
		t.Fatal(err)
	}
	if got := stored[0].Parts[0].(llms.TextContent).Text; got != "replacement" {
		t.Fatalf("a replaced history aliases the caller's slice: %q", got)
	}
}

// savedConversationMessages builds a saved-shaped conversation the caller keeps
// a live handle on: its own slice, its own parts, and its own tool-call pointer.
func savedConversationMessages() []llms.MessageContent {
	return []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "saved system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "saved prompt"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
			llms.ToolCall{ID: "saved-call", Type: "function", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{"query":"saved"}`}},
		}},
	}
}

// editCallerConversation changes the caller's own copy everywhere the owner must
// not be reachable through it: a slice element, a message's parts, and a field
// behind a pointer the caller still holds.
func editCallerConversation(messages []llms.MessageContent) {
	messages[0] = llms.TextParts(llms.ChatMessageTypeSystem, "caller edit")
	messages[1].Parts[0] = llms.TextContent{Text: "caller edit"}
	messages[2].Parts[0].(llms.ToolCall).FunctionCall.Arguments = `{"query":"caller edit"}`
}

func assertSavedConversationIntact(t *testing.T, messages []llms.MessageContent, source string) {
	t.Helper()
	if len(messages) != 3 {
		t.Fatalf("%s: installed history has %d messages, want 3", source, len(messages))
	}
	if got := messages[0].Parts[0].(llms.TextContent).Text; got != "saved system" {
		t.Fatalf("%s: the installed system message changed: %q", source, got)
	}
	if got := messages[1].Parts[0].(llms.TextContent).Text; got != "saved prompt" {
		t.Fatalf("%s: an installed message aliases the caller's parts: %q", source, got)
	}
	if got := messages[2].Parts[0].(llms.ToolCall).FunctionCall.Arguments; got != `{"query":"saved"}` {
		t.Fatalf("%s: an installed tool call aliases the caller's tool call: %q", source, got)
	}
}

// TestConversationHistoryInstallKeepsTheCallersSliceOutOfTheStoredHistory pins the
// clone an install makes. The session-restore handoff is the real hazard: it
// commits handoff.messages and keeps its own decoded copy until the caller
// releases it.
func TestConversationHistoryInstallKeepsTheCallersSliceOutOfTheStoredHistory(t *testing.T) {
	history := newConversationHistory()
	installed := savedConversationMessages()
	history.Install(installed, 1)
	editCallerConversation(installed)

	snapshot, lastUserIndex, _ := history.Snapshot()
	if lastUserIndex != 1 {
		t.Fatalf("Snapshot last user index = %d, want the installed index", lastUserIndex)
	}
	assertSavedConversationIntact(t, snapshot, "Snapshot")

	messages, err := history.Messages()
	if err != nil {
		t.Fatal(err)
	}
	assertSavedConversationIntact(t, messages, "Messages")

	encoded, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, lastUserIndex, err := DecodeHistory(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if lastUserIndex != 1 {
		t.Fatalf("published last user index = %d, want the installed index", lastUserIndex)
	}
	assertSavedConversationIntact(t, decoded, "Encode")

	// The agent-side install is the session-restore commit call itself.
	a := NewAgent()
	handoffMessages := savedConversationMessages()
	seedHistory(a, handoffMessages, 1)
	editCallerConversation(handoffMessages)
	stored, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	assertSavedConversationIntact(t, stored, "Agent.GetHistory")
}

func TestConversationHistoryReentrantListenersDoNotDeadlock(t *testing.T) {
	history := newConversationHistory()
	var (
		mu        sync.Mutex
		observed  []uint64
		reentered bool
	)
	unsubscribe := history.Subscribe(func(mutation HistoryMutation) {
		// A listener may read the owner while a delivery is in flight.
		if _, err := history.Messages(); err != nil && mutation.Err == nil {
			t.Errorf("reentrant read failed: %v", err)
		}
		if _, err := history.Encode(); err != nil && mutation.Err == nil {
			t.Errorf("reentrant encode failed: %v", err)
		}
		mu.Lock()
		observed = append(observed, mutation.Version)
		nested := !reentered
		reentered = true
		mu.Unlock()
		// A listener may mutate the owner from inside a delivery.
		if nested {
			history.Initialize(testHistoryDefinition())
		}
	})
	defer unsubscribe()

	history.AppendUserPrompt("prompt")
	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 3 {
		t.Fatalf("reentrant deliveries = %v, want the initial delivery, the nested initialize, and the append", observed)
	}
}

func TestConversationHistoryUnsubscribeDuringDeliveryStopsFurtherMutations(t *testing.T) {
	// Unsubscribing from a delivery after the initial one is supported; the
	// initial delivery has no unsubscribe handle yet, as Subscribe documents.
	history := newConversationHistory()
	history.Initialize(testHistoryDefinition())
	recorder := &mutationRecorder{}
	var unsubscribe func()
	unsubscribe = history.Subscribe(func(mutation HistoryMutation) {
		recorder.record(mutation)
		if recorder.count() == 2 {
			unsubscribe()
		}
	})
	defer unsubscribe()

	history.Append(llms.TextParts(llms.ChatMessageTypeHuman, "first"))
	history.Append(llms.TextParts(llms.ChatMessageTypeHuman, "second"))
	if got := recorder.count(); got != 2 {
		t.Fatalf("mutation count = %d, want the subscriber to stop after unsubscribing itself", got)
	}
}

func TestConversationHistoryListenerDeliveriesAreIndependent(t *testing.T) {
	history := newConversationHistory()
	history.Initialize(testHistoryDefinition())
	var (
		mu        sync.Mutex
		firstData []byte
		second    mutationRecorder
	)
	defer history.Subscribe(func(mutation HistoryMutation) {
		mu.Lock()
		defer mu.Unlock()
		firstData = mutation.Data
		if firstData != nil {
			firstData[0] = '!'
		}
	})()
	defer history.Subscribe(second.record)()

	history.AppendUserPrompt("prompt")
	encoded, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	mutations := second.all()
	if len(mutations) != 2 || string(mutations[1].Data) != string(encoded) {
		t.Fatalf("a listener edit changed another delivery: %+v", mutations)
	}
	if firstData == nil || firstData[0] != '!' {
		t.Fatal("the editing listener did not receive its own copy")
	}
}

func TestConversationHistoryMutationVersionsAreMonotonicForConsumers(t *testing.T) {
	history := newConversationHistory()
	history.Initialize(testHistoryDefinition())
	var (
		mu       sync.Mutex
		last     uint64
		accepted []uint64
		rejected int
	)
	defer history.Subscribe(func(mutation HistoryMutation) {
		mu.Lock()
		defer mu.Unlock()
		if mutation.Version <= last {
			rejected++
			return
		}
		last = mutation.Version
		accepted = append(accepted, mutation.Version)
	})()

	for index := range 5 {
		history.Append(llms.TextParts(llms.ChatMessageTypeAI, fmt.Sprintf("answer %d", index)))
	}
	mu.Lock()
	defer mu.Unlock()
	if rejected != 0 {
		t.Fatalf("a consumer rejected %d deliveries as stale or out of order", rejected)
	}
	for index, version := range accepted {
		if version != uint64(index+1) {
			t.Fatalf("delivery %d has version %d, want a monotonic sequence: %v", index, version, accepted)
		}
	}
}

func TestConversationHistoryRestoreKeepsSavedMessagesAndDoesNotRepairCalls(t *testing.T) {
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "saved prompt"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
			llms.ToolCall{ID: "pending", Type: "function", FunctionCall: &llms.FunctionCall{Name: "read", Arguments: `{}`}},
		}},
	}
	data, err := EncodeHistory(messages, 1)
	if err != nil {
		t.Fatal(err)
	}
	history := newConversationHistory()
	recorder := &mutationRecorder{}
	defer history.Subscribe(recorder.record)()
	if err := history.Restore(data); err != nil {
		t.Fatal(err)
	}
	current, err := history.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != string(data) {
		t.Fatal("restore rewrote or repaired the saved history")
	}
	if version := history.Version(); version != 1 {
		t.Fatalf("restore version = %d, want one mutation", version)
	}
	if got := recorder.count(); got != 2 {
		t.Fatalf("restore published %d mutations, want the initial delivery plus one", got)
	}

	history.AppendUserPrompt("fresh prompt")
	restored, lastUserIndex, _ := history.Snapshot()
	if len(restored) != 5 || lastUserIndex != 4 {
		t.Fatalf("fresh prompt state = %d messages, index %d", len(restored), lastUserIndex)
	}
	result := restored[3].Parts[0].(llms.ToolCallResponse)
	if result.ToolCallID != "pending" || !strings.Contains(result.Content, "interrupted") {
		t.Fatalf("the fresh prompt boundary did not close the saved call: %+v", result)
	}
	if restored[4].Parts[0].(llms.TextContent).Text != "fresh prompt" {
		t.Fatalf("the fresh prompt was not appended: %+v", restored[4])
	}
}

func TestAgentHistoryMethodsForwardToTheOwner(t *testing.T) {
	a := NewAgent()
	if a.history == nil {
		t.Fatal("the agent has no conversation history owner")
	}
	recorder := &mutationRecorder{}
	defer a.SubscribeHistory(recorder.record)()

	a.InitializeHistory()
	a.appendUserPrompt("question")
	a.appendHistory(llms.TextParts(llms.ChatMessageTypeAI, "answer"))
	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 {
		t.Fatalf("forwarded history has %d messages", len(history))
	}
	if version := a.history.Version(); version != 3 {
		t.Fatalf("owner version = %d, want one mutation per agent call", version)
	}
	if got := recorder.count(); got != 4 {
		t.Fatalf("forwarded mutations = %d, want the initial delivery plus three", got)
	}
	encoded, err := a.EncodeHistory()
	if err != nil {
		t.Fatal(err)
	}
	if owner, err := a.history.Encode(); err != nil || string(owner) != string(encoded) {
		t.Fatalf("agent and owner encodings differ: %v", err)
	}
	if _, err := a.Pop(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Peek(); err != nil {
		t.Fatal(err)
	}
}
