package agent

import (
	"encoding/json"
	"fmt"

	"github.com/tmc/langchaingo/llms"
)

const HistorySnapshotVersion = 1

type HistoryMutation struct {
	Version uint64
	Data    []byte
	Err     error
}

func (a *Agent) SubscribeHistory(listener func(HistoryMutation)) func() {
	a.historyMu.Lock()
	if a.historySubscribers == nil {
		a.historySubscribers = make(map[uint64]func(HistoryMutation))
	}
	a.nextHistorySubscriber++
	id := a.nextHistorySubscriber
	a.historySubscribers[id] = listener
	data, err := EncodeHistory(a.messages, a.lastUserIndex)
	mutation := HistoryMutation{Version: a.historyVersion, Data: data, Err: err}
	a.historyMu.Unlock()
	listener(mutation)
	return func() {
		a.historyMu.Lock()
		delete(a.historySubscribers, id)
		a.historyMu.Unlock()
	}
}

func (a *Agent) historyPublicationLocked() func() {
	if len(a.historySubscribers) == 0 {
		return func() {}
	}
	data, err := EncodeHistory(a.messages, a.lastUserIndex)
	mutation := HistoryMutation{Version: a.historyVersion, Data: data, Err: err}
	listeners := make([]func(HistoryMutation), 0, len(a.historySubscribers))
	for _, listener := range a.historySubscribers {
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

func (a *Agent) appendInterruptedToolResultsLocked() {
	pending := make(map[string]llms.ToolCall)
	var order []string
	for _, message := range a.messages {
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
			a.messages = append(a.messages, llms.MessageContent{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
				llms.ToolCallResponse{ToolCallID: id, Name: call.FunctionCall.Name, Content: string(content)},
			}})
			delete(pending, id)
		}
	}
}

type HistorySnapshot struct {
	Version       int                      `json:"version"`
	Messages      []historySnapshotMessage `json:"messages"`
	LastUserIndex int                      `json:"last_user_index"`
}

type historySnapshotMessage struct {
	Role  llms.ChatMessageType  `json:"role"`
	Parts []historySnapshotPart `json:"parts"`
}

type historySnapshotPart struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	ID         string `json:"id,omitempty"`
	ToolType   string `json:"tool_type,omitempty"`
	Name       string `json:"name,omitempty"`
	Arguments  string `json:"arguments,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	Content    string `json:"content,omitempty"`
}

func EncodeHistory(messages []llms.MessageContent, lastUserIndex int) ([]byte, error) {
	snapshot := HistorySnapshot{Version: HistorySnapshotVersion, LastUserIndex: lastUserIndex, Messages: make([]historySnapshotMessage, len(messages))}
	for messageIndex, message := range messages {
		if !validHistoryRole(message.Role) {
			return nil, fmt.Errorf("message %d has unsupported role %q", messageIndex, message.Role)
		}
		encoded := historySnapshotMessage{Role: message.Role, Parts: make([]historySnapshotPart, len(message.Parts))}
		for partIndex, part := range message.Parts {
			switch value := part.(type) {
			case llms.TextContent:
				encoded.Parts[partIndex] = historySnapshotPart{Type: "text", Text: value.Text}
			case llms.ToolCall:
				if value.FunctionCall == nil || value.ID == "" || value.Type == "" || value.FunctionCall.Name == "" {
					return nil, fmt.Errorf("message %d part %d has invalid tool call", messageIndex, partIndex)
				}
				encoded.Parts[partIndex] = historySnapshotPart{Type: "tool_call", ID: value.ID, ToolType: value.Type, Name: value.FunctionCall.Name, Arguments: value.FunctionCall.Arguments}
			case llms.ToolCallResponse:
				if value.ToolCallID == "" || value.Name == "" {
					return nil, fmt.Errorf("message %d part %d has invalid tool result", messageIndex, partIndex)
				}
				encoded.Parts[partIndex] = historySnapshotPart{Type: "tool_result", ToolCallID: value.ToolCallID, Name: value.Name, Content: value.Content}
			default:
				return nil, fmt.Errorf("message %d part %d has unsupported type %T", messageIndex, partIndex, part)
			}
		}
		snapshot.Messages[messageIndex] = encoded
	}
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(snapshot)
}

func DecodeHistory(data []byte) ([]llms.MessageContent, int, error) {
	var snapshot HistorySnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, 0, fmt.Errorf("decode history snapshot: %w", err)
	}
	if err := snapshot.Validate(); err != nil {
		return nil, 0, err
	}
	messages := make([]llms.MessageContent, len(snapshot.Messages))
	for messageIndex, message := range snapshot.Messages {
		decoded := llms.MessageContent{Role: message.Role, Parts: make([]llms.ContentPart, len(message.Parts))}
		for partIndex, part := range message.Parts {
			switch part.Type {
			case "text":
				decoded.Parts[partIndex] = llms.TextContent{Text: part.Text}
			case "tool_call":
				decoded.Parts[partIndex] = llms.ToolCall{ID: part.ID, Type: part.ToolType, FunctionCall: &llms.FunctionCall{Name: part.Name, Arguments: part.Arguments}}
			case "tool_result":
				decoded.Parts[partIndex] = llms.ToolCallResponse{ToolCallID: part.ToolCallID, Name: part.Name, Content: part.Content}
			}
		}
		messages[messageIndex] = decoded
	}
	return messages, snapshot.LastUserIndex, nil
}

func (s HistorySnapshot) Validate() error {
	if s.Version != HistorySnapshotVersion {
		return fmt.Errorf("unsupported history snapshot version %d", s.Version)
	}
	if len(s.Messages) == 0 {
		return fmt.Errorf("history snapshot has no messages")
	}
	if s.LastUserIndex < -1 || s.LastUserIndex >= len(s.Messages) {
		return fmt.Errorf("invalid last user index %d", s.LastUserIndex)
	}
	for messageIndex, message := range s.Messages {
		if !validHistoryRole(message.Role) || len(message.Parts) == 0 {
			return fmt.Errorf("invalid message %d", messageIndex)
		}
		for partIndex, part := range message.Parts {
			if err := part.validate(); err != nil {
				return fmt.Errorf("message %d part %d: %w", messageIndex, partIndex, err)
			}
		}
	}
	if s.LastUserIndex >= 0 && s.Messages[s.LastUserIndex].Role != llms.ChatMessageTypeHuman {
		return fmt.Errorf("last user index %d does not reference a human message", s.LastUserIndex)
	}
	return nil
}

func (p historySnapshotPart) validate() error {
	switch p.Type {
	case "text":
		return nil
	case "tool_call":
		if p.ID == "" || p.ToolType == "" || p.Name == "" {
			return fmt.Errorf("invalid tool call")
		}
	case "tool_result":
		if p.ToolCallID == "" || p.Name == "" {
			return fmt.Errorf("invalid tool result")
		}
	default:
		return fmt.Errorf("unsupported part type %q", p.Type)
	}
	return nil
}

func validHistoryRole(role llms.ChatMessageType) bool {
	switch role {
	case llms.ChatMessageTypeSystem, llms.ChatMessageTypeHuman, llms.ChatMessageTypeAI, llms.ChatMessageTypeTool:
		return true
	default:
		return false
	}
}
