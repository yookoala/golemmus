package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/tmc/langchaingo/llms"
)

// ConversationHistory is the single owner of the mutable model-history state:
// the message slice, the tracked last-user index, the monotonic mutation
// version, and the mutation subscribers. Every history mutation goes through
// it, and no caller ever receives the internal slice: readers get clones.
//
// It owns no persistence, provider, UI, or transcript work. The saved encoding
// it publishes is the one in history_snapshot.go, whose persisted format
// version (HistorySnapshotVersion) is distinct from the runtime mutation
// version this owner increments.
//
// Mutation versions are monotonic: each mutation that changes the history
// increments the version by exactly one, and each published mutation carries the
// version of the snapshot it encodes. A consumer that keeps the highest version
// it has seen can reject stale or out-of-order deliveries, as the session
// coordinator does.
type ConversationHistory struct {
	mu             sync.RWMutex
	messages       []llms.MessageContent
	lastUserIndex  int
	version        uint64
	subscribers    map[uint64]func(HistoryMutation)
	nextSubscriber uint64
}

// ErrHistoryVersionConflict reports a compare-and-replace whose expected
// mutation version no longer matches the history. The history is left exactly
// as it was and nothing is published.
var ErrHistoryVersionConflict = errors.New("conversation history changed before the replacement")

// newConversationHistory creates an owner with no history: the state before the
// first initialization or restore.
func newConversationHistory() *ConversationHistory {
	return &ConversationHistory{lastUserIndex: -1}
}

// Snapshot returns cloned messages, the tracked last-user index, and the
// mutation version, all captured under one lock so the three describe the same
// state. Callers may hand the version to Replace as the expected version.
func (h *ConversationHistory) Snapshot() ([]llms.MessageContent, int, uint64) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return cloneMessages(h.messages), h.lastUserIndex, h.version
}

// Messages returns a clone of the current messages. An uninitialized history
// reports the same error the agent's history reader reported for it.
func (h *ConversationHistory) Messages() ([]llms.MessageContent, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.messages == nil {
		return nil, fmt.Errorf("no history available")
	}
	return cloneMessages(h.messages), nil
}

// Version returns the current mutation version.
func (h *ConversationHistory) Version() uint64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.version
}

// Encode encodes the current history in the saved snapshot format.
func (h *ConversationHistory) Encode() ([]byte, error) {
	messages, lastUserIndex, _ := h.Snapshot()
	return EncodeHistory(messages, lastUserIndex)
}

// Initialize builds a fresh history from the definition policy. It is
// idempotent: an initialized or restored history keeps its own messages, so a
// restored conversation never gains a second system message and a saved system
// message is never rewritten. It reports whether a fresh history was installed.
func (h *ConversationHistory) Initialize(definition AgentDefinition) bool {
	h.mu.Lock()
	if len(h.messages) != 0 {
		h.mu.Unlock()
		return false
	}
	h.messages = []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, fmt.Sprintf("%s\n\n%s", definition.SystemPrompt, definition.Skills)),
	}
	h.lastUserIndex = -1
	publish := h.publishLocked()
	h.mu.Unlock()
	publish()
	return true
}

// Restore installs decoded history. The saved messages are kept exactly as they
// were saved: no system prompt is added, no saved message is rewritten, and no
// unresolved saved tool call is repaired.
func (h *ConversationHistory) Restore(data []byte) error {
	messages, lastUserIndex, err := DecodeHistory(data)
	if err != nil {
		return err
	}
	h.Install(messages, lastUserIndex)
	return nil
}

// Install replaces the whole history with already-decoded messages, as the
// session-restore commit does. The messages are cloned, so the caller keeps no
// writable handle on the installed slice.
func (h *ConversationHistory) Install(messages []llms.MessageContent, lastUserIndex int) {
	h.mu.Lock()
	h.messages = cloneMessages(messages)
	h.lastUserIndex = lastUserIndex
	publish := h.publishLocked()
	h.mu.Unlock()
	publish()
}

// Append adds one message. The message is cloned, so a caller that keeps using
// its own parts or tool-call pointers cannot change the stored history.
func (h *ConversationHistory) Append(message llms.MessageContent) {
	h.mu.Lock()
	h.messages = append(h.messages, cloneMessages([]llms.MessageContent{message})[0])
	publish := h.publishLocked()
	h.mu.Unlock()
	publish()
}

// AppendUserPrompt appends an explicit user prompt and tracks it as the last
// user message. This is the only boundary where unresolved tool calls are
// closed: a saved call that never got a result is answered with an
// interruption result, in call order, without restarting or inventing an
// outcome for it.
func (h *ConversationHistory) AppendUserPrompt(content string) {
	h.mu.Lock()
	h.appendInterruptedToolResultsLocked()
	h.messages = append(h.messages, llms.TextParts(llms.ChatMessageTypeHuman, content))
	h.lastUserIndex = len(h.messages) - 1
	publish := h.publishLocked()
	h.mu.Unlock()
	publish()
}

// Replace compares-and-replaces the whole history against an expected mutation
// version. A matching version installs the replacement and publishes it; a
// mismatched version reports ErrHistoryVersionConflict and leaves the messages,
// index, and version unchanged.
func (h *ConversationHistory) Replace(expectedVersion uint64, messages []llms.MessageContent, lastUserIndex int) error {
	h.mu.Lock()
	if h.version != expectedVersion {
		h.mu.Unlock()
		return ErrHistoryVersionConflict
	}
	h.messages = cloneMessages(messages)
	h.lastUserIndex = lastUserIndex
	publish := h.publishLocked()
	h.mu.Unlock()
	publish()
	return nil
}

// Peek returns a clone of the last message without changing the history.
func (h *ConversationHistory) Peek() (llms.MessageContent, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.messages) == 0 {
		return llms.MessageContent{}, fmt.Errorf("no messages to peek")
	}
	return cloneMessages(h.messages[len(h.messages)-1:])[0], nil
}

// Pop removes and returns a clone of the last message.
func (h *ConversationHistory) Pop() (llms.MessageContent, error) {
	h.mu.Lock()
	if len(h.messages) == 0 {
		h.mu.Unlock()
		return llms.MessageContent{}, fmt.Errorf("no messages to pop")
	}
	lastItem := cloneMessages(h.messages[len(h.messages)-1:])[0]
	h.messages = h.messages[:len(h.messages)-1]
	if h.lastUserIndex >= len(h.messages) {
		h.lastUserIndex = -1
	}
	publish := h.publishLocked()
	h.mu.Unlock()
	publish()
	return lastItem, nil
}

// Subscribe registers a mutation listener and returns its unsubscribe. The
// listener is delivered the current snapshot, then one delivery per mutation,
// each carrying the version of the snapshot it encodes. Deliveries run after the
// lock is released, so a listener may read or mutate the owner without
// deadlocking, and deliveries to one listener may arrive concurrently and out of
// order when mutations come from several goroutines: the initial snapshot can
// even arrive after a later mutation. A listener must therefore be thread-safe
// and must track the highest version it has accepted, ignoring every delivery at
// or below it, the way the session coordinator does. The returned unsubscribe is
// available once Subscribe returns and is idempotent; a listener cannot
// unsubscribe itself during its initial delivery, only from a later one.
func (h *ConversationHistory) Subscribe(listener func(HistoryMutation)) func() {
	h.mu.Lock()
	if h.subscribers == nil {
		h.subscribers = make(map[uint64]func(HistoryMutation))
	}
	h.nextSubscriber++
	id := h.nextSubscriber
	h.subscribers[id] = listener
	data, err := EncodeHistory(h.messages, h.lastUserIndex)
	mutation := HistoryMutation{Version: h.version, Data: data, Err: err}
	h.mu.Unlock()
	listener(mutation)
	return func() {
		h.mu.Lock()
		delete(h.subscribers, id)
		h.mu.Unlock()
	}
}

// publishLocked increments the mutation version and captures the encoded
// snapshot and the current listeners under the lock. The returned closure must
// be run after the lock is released: it hands each listener its own copy of the
// bytes, so one listener editing its delivery cannot change another's.
func (h *ConversationHistory) publishLocked() func() {
	h.version++
	if len(h.subscribers) == 0 {
		return func() {}
	}
	data, err := EncodeHistory(h.messages, h.lastUserIndex)
	mutation := HistoryMutation{Version: h.version, Data: data, Err: err}
	listeners := make([]func(HistoryMutation), 0, len(h.subscribers))
	for _, listener := range h.subscribers {
		listeners = append(listeners, listener)
	}
	return func() {
		for _, listener := range listeners {
			delivery := mutation
			delivery.Data = append([]byte(nil), mutation.Data...)
			listener(delivery)
		}
	}
}

// appendInterruptedToolResultsLocked closes tool calls that have a call but no
// result, in call order, keeping the results that were already recorded.
func (h *ConversationHistory) appendInterruptedToolResultsLocked() {
	pending := make(map[string]llms.ToolCall)
	var order []string
	for _, message := range h.messages {
		for _, part := range message.Parts {
			switch value := part.(type) {
			case llms.ToolCall:
				if value.FunctionCall != nil {
					pending[value.ID] = value
					order = append(order, value.ID)
				}
			case llms.ToolCallResponse:
				delete(pending, value.ToolCallID)
			}
		}
	}
	if len(pending) == 0 {
		return
	}
	content, _ := json.Marshal(map[string]string{"error": "Tool execution was interrupted; the saved call was not restarted."})
	for _, id := range order {
		if call, exists := pending[id]; exists {
			h.messages = append(h.messages, llms.MessageContent{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
				llms.ToolCallResponse{ToolCallID: id, Name: call.FunctionCall.Name, Content: string(content)},
			}})
			delete(pending, id)
		}
	}
}
