package session

import (
	"encoding/json"
	"fmt"
)

const HistorySnapshotVersion = 1

type HistoryMutation struct {
	Version uint64
	Data    []byte
	Err     error
}

type HistorySnapshot struct {
	Version       int                      `json:"version"`
	Messages      []historySnapshotMessage `json:"messages"`
	LastUserIndex int                      `json:"last_user_index"`
}

type historySnapshotMessage struct {
	Role  Role                  `json:"role"`
	Parts []historySnapshotPart `json:"parts"`
}

type historySnapshotPart struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	Signature        string `json:"signature,omitempty"`
	Redacted         bool   `json:"redacted,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	ID               string `json:"id,omitempty"`
	ToolType         string `json:"tool_type,omitempty"`
	Name             string `json:"name,omitempty"`
	Arguments        string `json:"arguments,omitempty"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
	ToolCallID       string `json:"tool_call_id,omitempty"`
	Content          string `json:"content,omitempty"`
}

func EncodeHistory(messages []Message, lastUserIndex int) ([]byte, error) {
	snapshot := HistorySnapshot{Version: HistorySnapshotVersion, LastUserIndex: lastUserIndex, Messages: make([]historySnapshotMessage, len(messages))}
	for messageIndex, message := range messages {
		if !validHistoryRole(message.Role) {
			return nil, fmt.Errorf("message %d has unsupported role %q", messageIndex, message.Role)
		}
		encoded := historySnapshotMessage{Role: message.Role, Parts: make([]historySnapshotPart, len(message.Parts))}
		for partIndex, part := range message.Parts {
			switch value := part.(type) {
			case TextPart:
				encoded.Parts[partIndex] = historySnapshotPart{Type: "text", Text: value.Text}
			case ReasoningPart:
				encoded.Parts[partIndex] = historySnapshotPart{
					Type:      "reasoning",
					Text:      value.Text,
					Signature: value.Signature,
					Redacted:  value.Redacted,
					Provider:  value.Provider,
					Model:     value.Model,
				}
			case ToolCallPart:
				if value.ID == "" || value.Type == "" || value.Name == "" {
					return nil, fmt.Errorf("message %d part %d has invalid tool call", messageIndex, partIndex)
				}
				encoded.Parts[partIndex] = historySnapshotPart{
					Type:             "tool_call",
					ID:               value.ID,
					ToolType:         value.Type,
					Name:             value.Name,
					Arguments:        value.Arguments,
					ThoughtSignature: value.ThoughtSignature,
				}
			case ToolResultPart:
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

func DecodeHistory(data []byte) ([]Message, int, error) {
	var snapshot HistorySnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, 0, fmt.Errorf("decode history snapshot: %w", err)
	}
	if err := snapshot.Validate(); err != nil {
		return nil, 0, err
	}
	messages := make([]Message, len(snapshot.Messages))
	for messageIndex, message := range snapshot.Messages {
		decoded := Message{Role: message.Role, Parts: make([]Part, len(message.Parts))}
		for partIndex, part := range message.Parts {
			switch part.Type {
			case "text":
				decoded.Parts[partIndex] = TextPart{Text: part.Text}
			case "reasoning":
				decoded.Parts[partIndex] = ReasoningPart{
					Text:      part.Text,
					Signature: part.Signature,
					Redacted:  part.Redacted,
					Provider:  part.Provider,
					Model:     part.Model,
				}
			case "tool_call":
				decoded.Parts[partIndex] = ToolCallPart{
					ID:               part.ID,
					Type:             part.ToolType,
					Name:             part.Name,
					Arguments:        part.Arguments,
					ThoughtSignature: part.ThoughtSignature,
				}
			case "tool_result":
				decoded.Parts[partIndex] = ToolResultPart{
					ToolCallID: part.ToolCallID,
					Name:       part.Name,
					Content:    part.Content,
				}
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
	if s.LastUserIndex >= 0 && s.Messages[s.LastUserIndex].Role != RoleUser {
		return fmt.Errorf("last user index %d does not reference a human message", s.LastUserIndex)
	}
	return nil
}

func (p historySnapshotPart) validate() error {
	switch p.Type {
	case "text", "reasoning":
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

func validHistoryRole(role Role) bool {
	switch role {
	case RoleSystem, RoleUser, RoleAssistant, RoleTool:
		return true
	default:
		return false
	}
}
