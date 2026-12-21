package agent

import (
	"encoding/json"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
)

// ContextUsageSnapshot summarizes current session context window usage broken
// down by message category, alongside active model metadata and auto-compaction
// threshold.
type ContextUsageSnapshot struct {
	ProviderName     string `json:"provider_name,omitempty"`
	ModelID          string `json:"model_id,omitempty"`
	ContextSize      int    `json:"context_size,omitempty"`   // 0 if unknown
	TriggerTokens    int    `json:"trigger_tokens,omitempty"` // 0 if compaction disabled
	TotalTokens      int    `json:"total_tokens"`
	SystemTokens     int    `json:"system_tokens"`
	ToolSchemaTokens int    `json:"tool_schema_tokens"`
	UserTokens       int    `json:"user_tokens"`
	AssistantTokens  int    `json:"assistant_tokens"`
	ReasoningTokens  int    `json:"reasoning_tokens"`
	ToolIOTokens     int    `json:"tool_io_tokens"`
	MessageCount     int    `json:"message_count"`
	UserCount        int    `json:"user_count"`
	AssistantCount   int    `json:"assistant_count"`
	ToolCallCount    int    `json:"tool_call_count"`
	ToolSchemaCount  int    `json:"tool_schema_count"`
	Estimated        bool   `json:"estimated"` // true (deterministic UTF-8 byte heuristic)
}

// EstimateContextUsageForPolicy estimates context usage for the effective
// messages that will actually be sent to the active (provider, model) under
// the given reasoning retention policy.
func EstimateContextUsageForPolicy(
	messages []session.Message,
	tools []llms.Tool,
	lastUserIndex int,
	policy provider.ReasoningRetention,
	activeProvider, activeModel string,
) ContextUsageSnapshot {
	effective := session.PrepareMessagesForModel(messages, lastUserIndex, policy, activeProvider, activeModel)
	return EstimateContextUsage(effective, tools)
}

// EstimateContextUsage estimates context usage by category using the exact same
// framing (+4 per message) and UTF-8 byte heuristic as EstimateTokens,
// guaranteeing EstimateContextUsage(m, t).TotalTokens == EstimateTokens(m, t).
func EstimateContextUsage(messages []session.Message, tools []llms.Tool) ContextUsageSnapshot {
	snap := ContextUsageSnapshot{
		MessageCount:    len(messages),
		ToolSchemaCount: len(tools),
		Estimated:       true,
	}
	for _, message := range messages {
		const framing = 4
		snap.TotalTokens += framing
		switch message.Role {
		case session.RoleSystem:
			snap.SystemTokens += framing
		case session.RoleUser:
			snap.UserTokens += framing
			snap.UserCount++
		case session.RoleTool:
			snap.ToolIOTokens += framing
		case session.RoleAssistant:
			snap.AssistantTokens += framing
			snap.AssistantCount++
		default:
			snap.AssistantTokens += framing
		}
		for _, part := range message.Parts {
			partTokens := estimatePartTokens(part)
			snap.TotalTokens += partTokens
			switch part.(type) {
			case session.ReasoningPart:
				snap.ReasoningTokens += partTokens
			case session.ToolCallPart:
				snap.ToolIOTokens += partTokens
				snap.ToolCallCount++
			case session.ToolResultPart:
				snap.ToolIOTokens += partTokens
			default:
				switch message.Role {
				case session.RoleSystem:
					snap.SystemTokens += partTokens
				case session.RoleUser:
					snap.UserTokens += partTokens
				case session.RoleTool:
					snap.ToolIOTokens += partTokens
				default:
					snap.AssistantTokens += partTokens
				}
			}
		}
	}
	if encoded, err := json.Marshal(tools); err == nil {
		schemaTokens := estimateUTF8Tokens(len(encoded))
		snap.ToolSchemaTokens = schemaTokens
		snap.TotalTokens += schemaTokens
	}
	return snap
}

// EstimateTokens estimates context usage without network access or tokenizer
// downloads. The UTF-8 byte heuristic is intentionally deterministic.
func EstimateTokens(messages []session.Message, tools []llms.Tool) int {
	tokens := 0
	for _, message := range messages {
		tokens += 4 // message framing
		for _, part := range message.Parts {
			tokens += estimatePartTokens(part)
		}
	}
	if encoded, err := json.Marshal(tools); err == nil {
		tokens += estimateUTF8Tokens(len(encoded))
	}
	return tokens
}

func estimatePartTokens(part session.Part) int {
	var content []byte
	switch value := part.(type) {
	case session.TextPart:
		content = []byte(value.Text)
	case session.ReasoningPart:
		content = []byte(value.Text)
	case session.ToolResultPart:
		content = []byte(value.Content)
	default:
		content, _ = json.Marshal(part)
	}
	return estimateUTF8Tokens(len(content))
}

func estimateUTF8Tokens(byteLength int) int { return (byteLength + 3) / 4 }

func hasCompactableWork(history []session.Message, lastUserIndex int) bool {
	_, input, err := session.SegmentConversation(history, lastUserIndex)
	if err != nil {
		return false
	}
	if len(input.BeforeLastUser) > 1 || (len(input.BeforeLastUser) == 1 && input.BeforeLastUser[0].Role != session.RoleSystem) {
		return true
	}
	return len(input.AfterLastUser) > 1 || (len(input.AfterLastUser) == 1 && hasToolParts(input.AfterLastUser[0]))
}

func hasToolParts(message session.Message) bool {
	for _, part := range message.Parts {
		switch part.(type) {
		case session.ToolCallPart, session.ToolResultPart:
			return true
		}
	}
	return false
}
