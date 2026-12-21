package session

import (
	"fmt"
	"strings"
)

// Role identifies the speaker role of a conversation message.
// Its string values match the v1 history snapshot format for backward compatibility.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "human"
	RoleAssistant Role = "ai"
	RoleTool      Role = "tool"
)

// Message is a provider-agnostic conversation message composed of typed parts.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// Part is a typed content element inside a Message.
type Part interface {
	isMessagePart()
}

// TextPart holds plain text content.
type TextPart struct {
	Text string `json:"text"`
}

func (TextPart) isMessagePart() {}

// ReasoningPart holds model thinking/reasoning content and origin metadata.
type ReasoningPart struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
	Redacted  bool   `json:"redacted,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
}

func (ReasoningPart) isMessagePart() {}

// ToolCallPart holds a structured tool invocation emitted by the assistant.
type ToolCallPart struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Name             string `json:"name"`
	Arguments        string `json:"arguments"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

func (ToolCallPart) isMessagePart() {}

// ToolResultPart holds the output returned from a tool invocation.
type ToolResultPart struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Content    string `json:"content"`
}

func (ToolResultPart) isMessagePart() {}

// ReasoningRetention controls how reasoning parts are preserved and replayed
// across conversation turns.
type ReasoningRetention string

const (
	// ReasoningRetentionFullHistory preserves reasoning across all turns for
	// the matching (provider, model) route. This is the default when unset.
	ReasoningRetentionFullHistory ReasoningRetention = "full-history"
	// ReasoningRetentionIntraTurnOnly replays reasoning only for assistant
	// messages within the active user turn (strictly after lastUserIndex).
	ReasoningRetentionIntraTurnOnly ReasoningRetention = "intra-turn-only"
	// ReasoningRetentionDiscarded strips all reasoning parts and does not
	// persist new reasoning into conversation history.
	ReasoningRetentionDiscarded ReasoningRetention = "discarded"
)

// ParseReasoningRetention normalizes and validates a configured reasoning
// retention policy. An empty string defaults to ReasoningRetentionFullHistory.
func ParseReasoningRetention(raw string) (ReasoningRetention, error) {
	switch ReasoningRetention(strings.TrimSpace(raw)) {
	case "", ReasoningRetentionFullHistory:
		return ReasoningRetentionFullHistory, nil
	case ReasoningRetentionIntraTurnOnly:
		return ReasoningRetentionIntraTurnOnly, nil
	case ReasoningRetentionDiscarded:
		return ReasoningRetentionDiscarded, nil
	default:
		return "", fmt.Errorf("invalid reasoning_retention %q: must be %q, %q, or %q",
			raw, ReasoningRetentionFullHistory, ReasoningRetentionIntraTurnOnly, ReasoningRetentionDiscarded)
	}
}

// TextMessage creates a Message with a single TextPart.
func TextMessage(role Role, text string) Message {
	return Message{
		Role:  role,
		Parts: []Part{TextPart{Text: text}},
	}
}

// CloneMessage returns a deep copy of m.
func CloneMessage(m Message) Message {
	cloned := Message{
		Role: m.Role,
	}
	if m.Parts != nil {
		cloned.Parts = make([]Part, len(m.Parts))
		copy(cloned.Parts, m.Parts)
	}
	return cloned
}

// CloneMessages returns deep copies of the supplied conversation messages so
// callers cannot mutate shared message slices.
func CloneMessages(messages []Message) []Message {
	if messages == nil {
		return nil
	}
	cloned := make([]Message, len(messages))
	for i, message := range messages {
		cloned[i] = CloneMessage(message)
	}
	return cloned
}

// StripReasoning returns a copy of msgs with all ReasoningPart elements removed.
// Messages that had parts and become empty after stripping are omitted.
func StripReasoning(msgs []Message) []Message {
	if msgs == nil {
		return nil
	}
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if len(m.Parts) == 0 {
			out = append(out, CloneMessage(m))
			continue
		}
		parts := make([]Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			if _, isReasoning := p.(ReasoningPart); isReasoning {
				continue
			}
			parts = append(parts, p)
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, Message{Role: m.Role, Parts: parts})
	}
	return out
}

// PrepareMessagesForModel returns a non-mutating filtered copy of msgs ready
// for sending to the active (provider, model) under policy.
//
//   - ReasoningRetentionDiscarded: strips all ReasoningParts.
//   - ReasoningRetentionIntraTurnOnly: keeps ReasoningParts only on messages
//     strictly after lastUserIndex whose origin (Provider, Model) matches the
//     active route (or has empty origin metadata).
//   - ReasoningRetentionFullHistory (default): keeps ReasoningParts across all
//     turns whose origin (Provider, Model) matches the active route (or has
//     empty origin metadata).
func PrepareMessagesForModel(msgs []Message, lastUserIndex int, policy ReasoningRetention, activeProvider, activeModel string) []Message {
	if msgs == nil {
		return nil
	}
	if policy == "" {
		policy = ReasoningRetentionFullHistory
	}
	if policy == ReasoningRetentionDiscarded {
		return StripReasoning(msgs)
	}

	out := make([]Message, 0, len(msgs))
	for i, m := range msgs {
		if len(m.Parts) == 0 {
			out = append(out, CloneMessage(m))
			continue
		}
		allowReasoningAtIndex := policy == ReasoningRetentionFullHistory ||
			(policy == ReasoningRetentionIntraTurnOnly && lastUserIndex >= 0 && i > lastUserIndex)

		parts := make([]Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			rp, isReasoning := p.(ReasoningPart)
			if isReasoning {
				if !allowReasoningAtIndex || !reasoningMatchesRoute(rp, activeProvider, activeModel) {
					continue
				}
			}
			parts = append(parts, p)
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, Message{Role: m.Role, Parts: parts})
	}
	return out
}

func reasoningMatchesRoute(part ReasoningPart, activeProvider, activeModel string) bool {
	if part.Provider != "" && activeProvider != "" && part.Provider != activeProvider {
		return false
	}
	if part.Model != "" && activeModel != "" && part.Model != activeModel {
		return false
	}
	return true
}
