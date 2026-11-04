package agent

import (
	"encoding/json"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
)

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
