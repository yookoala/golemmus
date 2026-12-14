package agent

import (
	"encoding/json"

	"github.com/tmc/langchaingo/llms"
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
	ToolIOTokens     int    `json:"tool_io_tokens"`
	MessageCount     int    `json:"message_count"`
	UserCount        int    `json:"user_count"`
	AssistantCount   int    `json:"assistant_count"`
	ToolCallCount    int    `json:"tool_call_count"`
	ToolSchemaCount  int    `json:"tool_schema_count"`
	Estimated        bool   `json:"estimated"` // true (deterministic UTF-8 byte heuristic)
}

// EstimateContextUsage estimates context usage by category using the exact same
// framing (+4 per message) and UTF-8 byte heuristic as EstimateTokens,
// guaranteeing EstimateContextUsage(m, t).TotalTokens == EstimateTokens(m, t).
func EstimateContextUsage(messages []llms.MessageContent, tools []llms.Tool) ContextUsageSnapshot {
	snap := ContextUsageSnapshot{
		MessageCount:    len(messages),
		ToolSchemaCount: len(tools),
		Estimated:       true,
	}
	for _, message := range messages {
		const framing = 4
		snap.TotalTokens += framing
		switch message.Role {
		case llms.ChatMessageTypeSystem:
			snap.SystemTokens += framing
		case llms.ChatMessageTypeHuman:
			snap.UserTokens += framing
			snap.UserCount++
		case llms.ChatMessageTypeTool, llms.ChatMessageTypeFunction:
			snap.ToolIOTokens += framing
		case llms.ChatMessageTypeAI:
			snap.AssistantTokens += framing
			snap.AssistantCount++
		default:
			snap.AssistantTokens += framing
		}
		for _, part := range message.Parts {
			var content []byte
			switch value := part.(type) {
			case llms.TextContent:
				content = []byte(value.Text)
			case llms.ToolCallResponse:
				content = []byte(value.Content)
			default:
				content, _ = json.Marshal(part)
			}
			partTokens := estimateUTF8Tokens(len(content))
			snap.TotalTokens += partTokens
			switch part.(type) {
			case llms.ToolCall:
				snap.ToolIOTokens += partTokens
				snap.ToolCallCount++
			case llms.ToolCallResponse:
				snap.ToolIOTokens += partTokens
			default:
				switch message.Role {
				case llms.ChatMessageTypeSystem:
					snap.SystemTokens += partTokens
				case llms.ChatMessageTypeHuman:
					snap.UserTokens += partTokens
				case llms.ChatMessageTypeTool, llms.ChatMessageTypeFunction:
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
func EstimateTokens(messages []llms.MessageContent, tools []llms.Tool) int {
	tokens := 0
	for _, message := range messages {
		tokens += 4 // message framing
		for _, part := range message.Parts {
			var content []byte
			switch value := part.(type) {
			case llms.TextContent:
				content = []byte(value.Text)
			case llms.ToolCallResponse:
				content = []byte(value.Content)
			default:
				content, _ = json.Marshal(part)
			}
			tokens += estimateUTF8Tokens(len(content))
		}
	}
	if encoded, err := json.Marshal(tools); err == nil {
		tokens += estimateUTF8Tokens(len(encoded))
	}
	return tokens
}

func estimateUTF8Tokens(byteLength int) int { return (byteLength + 3) / 4 }

func hasCompactableWork(history []llms.MessageContent, lastUserIndex int) bool {
	_, input, err := session.SegmentConversation(history, lastUserIndex)
	if err != nil {
		return false
	}
	if len(input.BeforeLastUser) > 1 || (len(input.BeforeLastUser) == 1 && input.BeforeLastUser[0].Role != llms.ChatMessageTypeSystem) {
		return true
	}
	return len(input.AfterLastUser) > 1 || (len(input.AfterLastUser) == 1 && hasToolParts(input.AfterLastUser[0]))
}

func hasToolParts(message llms.MessageContent) bool {
	for _, part := range message.Parts {
		switch part.(type) {
		case llms.ToolCall, llms.ToolCallResponse:
			return true
		}
	}
	return false
}
