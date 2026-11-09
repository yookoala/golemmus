package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/tmc/langchaingo/llms"
)

// Session owns the in-memory conversation history of an agent: the message
// list, its mutation machinery (append, restore, encode, compaction rewrite,
// interrupted-tool repair) and mutation subscription. It is deliberately
// provider-agnostic: it has no knowledge of providers, models, configuration
// or the database.
//
// Session is distinct from the persisted db.ConversationSession and from the
// agent package's SessionRestoreHandoff, which coordinate restoring persisted
// sessions into an Agent's Session.
type Session struct {
	logger *slog.Logger

	historyMu             sync.RWMutex
	messages              []llms.MessageContent
	lastUserIndex         int
	historyVersion        uint64
	historySubscribers    map[uint64]func(HistoryMutation)
	nextHistorySubscriber uint64

	// unfinishedToken is appended to incomplete messages.
	unfinishedToken string
}

// NewSession creates an empty conversation session. History stays
// uninitialized (nil messages) until Initialize installs a system prompt or
// Restore installs a decoded snapshot.
func NewSession(logger *slog.Logger, unfinishedToken string) *Session {
	return &Session{logger: logger, lastUserIndex: -1, unfinishedToken: unfinishedToken}
}

// SetLogger replaces the logger used by the session.
func (s *Session) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

// SetUnfinishedToken sets the special token appended to interrupted
// generations.
func (s *Session) SetUnfinishedToken(token string) {
	s.unfinishedToken = token
}

// UnfinishedToken returns the token appended to interrupted generations.
func (s *Session) UnfinishedToken() string {
	return s.unfinishedToken
}

// Initialize installs the initial system-prompt history unless the
// conversation already has messages.
func (s *Session) Initialize(systemPrompt string) {
	s.historyMu.Lock()
	if len(s.messages) != 0 {
		s.historyMu.Unlock()
		return
	}
	s.messages = []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, systemPrompt),
	}
	s.lastUserIndex = -1
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
}

// SetSystemPrompt updates the conversation's system prompt and publishes the change.
func (s *Session) SetSystemPrompt(prompt string) {
	s.historyMu.Lock()
	system := llms.TextParts(llms.ChatMessageTypeSystem, prompt)
	switch {
	case len(s.messages) == 0:
		s.messages = []llms.MessageContent{system}
	case s.messages[0].Role == llms.ChatMessageTypeSystem:
		s.messages[0] = system
	default:
		s.messages = append([]llms.MessageContent{system}, s.messages...)
		if s.lastUserIndex >= 0 {
			s.lastUserIndex++
		}
	}
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
}

// Messages returns a cloned snapshot of the conversation, or nil when history
// has not been initialized.
func (s *Session) Messages() []llms.MessageContent {
	s.historyMu.RLock()
	defer s.historyMu.RUnlock()
	if s.messages == nil {
		return nil
	}
	return CloneMessages(s.messages)
}

// HasUserTurns reports whether the conversation contains a user prompt.
func (s *Session) HasUserTurns() bool {
	s.historyMu.RLock()
	defer s.historyMu.RUnlock()
	return s.lastUserIndex >= 0
}

// Snapshot returns cloned copies of the messages together with the last user
// index and the history version, for optimistic-concurrency checks.
func (s *Session) Snapshot() ([]llms.MessageContent, int, uint64) {
	s.historyMu.RLock()
	defer s.historyMu.RUnlock()
	return CloneMessages(s.messages), s.lastUserIndex, s.historyVersion
}

// Append adds a message to the conversation.
func (s *Session) Append(message llms.MessageContent) {
	s.historyMu.Lock()
	s.messages = append(s.messages, message)
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
}

// AppendUserPrompt first closes interrupted tool results and then appends a
// new user prompt, tracking it as the compaction anchor.
func (s *Session) AppendUserPrompt(content string) {
	s.historyMu.Lock()
	s.appendInterruptedToolResultsLocked()
	s.messages = append(s.messages, llms.TextParts(llms.ChatMessageTypeHuman, content))
	s.lastUserIndex = len(s.messages) - 1
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
}

// Peek returns the last generated message, or an error if there's no history.
func (s *Session) Peek() (llms.MessageContent, error) {
	s.historyMu.RLock()
	defer s.historyMu.RUnlock()
	if len(s.messages) == 0 {
		return llms.MessageContent{}, fmt.Errorf("no messages to peek")
	}
	return CloneMessages(s.messages[len(s.messages)-1:])[0], nil
}

// Pop removes and returns the last generated message. Error if no history.
func (s *Session) Pop() (llms.MessageContent, error) {
	s.historyMu.Lock()
	if len(s.messages) == 0 {
		s.historyMu.Unlock()
		return llms.MessageContent{}, fmt.Errorf("no messages to pop")
	}
	lastItem := CloneMessages(s.messages[len(s.messages)-1:])[0]
	s.messages = s.messages[:len(s.messages)-1]
	if s.lastUserIndex >= len(s.messages) {
		s.lastUserIndex = -1
	}
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
	return lastItem, nil
}

// Encode serializes the current conversation into a history snapshot.
func (s *Session) Encode() ([]byte, error) {
	messages, lastUserIndex, _ := s.Snapshot()
	return EncodeHistory(messages, lastUserIndex)
}

// Restore replaces the conversation with a decoded history snapshot.
func (s *Session) Restore(data []byte) error {
	messages, lastUserIndex, err := DecodeHistory(data)
	if err != nil {
		return err
	}
	s.InstallRestored(messages, lastUserIndex)
	return nil
}

// InstallRestored atomically installs already-decoded messages as the
// conversation and publishes the mutation to subscribers.
func (s *Session) InstallRestored(messages []llms.MessageContent, lastUserIndex int) {
	s.historyMu.Lock()
	s.messages = messages
	s.lastUserIndex = lastUserIndex
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
}

// Subscribe registers a history-mutation listener, immediately delivers the
// current history to it, and returns the unsubscribe function.
func (s *Session) Subscribe(listener func(HistoryMutation)) func() {
	s.historyMu.Lock()
	if s.historySubscribers == nil {
		s.historySubscribers = make(map[uint64]func(HistoryMutation))
	}
	s.nextHistorySubscriber++
	id := s.nextHistorySubscriber
	s.historySubscribers[id] = listener
	data, err := EncodeHistory(s.messages, s.lastUserIndex)
	mutation := HistoryMutation{Version: s.historyVersion, Data: data, Err: err}
	s.historyMu.Unlock()
	listener(mutation)
	return func() {
		s.historyMu.Lock()
		delete(s.historySubscribers, id)
		s.historyMu.Unlock()
	}
}

// Compact rewrites the conversation with the supplied compactor. It snapshots
// the history first and rejects the rewrite with an error if the history
// mutates while the compactor is running (optimistic concurrency). The
// progress callback is invoked without holding the history lock.
func (s *Session) Compact(ctx context.Context, compactor ConversationCompactor, progress func(CompactionStage)) error {
	history, lastUserIndex, version := s.Snapshot()
	originalSystem, input, err := SegmentConversation(history, lastUserIndex)
	if err != nil {
		return err
	}
	input.Progress = progress
	result, err := compactor.Compact(ctx, input)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return err
	}
	compacted, compactedLastUserIndex, err := AssembleCompactedHistory(originalSystem, input, result)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.historyMu.Lock()
	if s.historyVersion != version {
		s.historyMu.Unlock()
		return errors.New("conversation changed while compaction was running")
	}
	s.messages = compacted
	s.lastUserIndex = compactedLastUserIndex
	s.historyVersion++
	publish := s.historyPublicationLocked()
	s.historyMu.Unlock()
	publish()
	return nil
}

func (s *Session) historyPublicationLocked() func() {
	if len(s.historySubscribers) == 0 {
		return func() {}
	}
	data, err := EncodeHistory(s.messages, s.lastUserIndex)
	mutation := HistoryMutation{Version: s.historyVersion, Data: data, Err: err}
	listeners := make([]func(HistoryMutation), 0, len(s.historySubscribers))
	for _, listener := range s.historySubscribers {
		listeners = append(listeners, listener)
	}
	return func() {
		for _, listener := range listeners {
			copy := mutation
			copy.Data = append([]byte(nil), mutation.Data...)
			listener(copy)
		}
	}
}

func (s *Session) appendInterruptedToolResultsLocked() {
	pending := make(map[string]llms.ToolCall)
	var order []string
	for _, message := range s.messages {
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
			s.messages = append(s.messages, llms.MessageContent{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
				llms.ToolCallResponse{ToolCallID: id, Name: call.FunctionCall.Name, Content: string(content)},
			}})
			delete(pending, id)
		}
	}
}
