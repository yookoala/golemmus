package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

type CompactionInput struct {
	BeforeLastUser []llms.MessageContent
	LastUser       llms.MessageContent
	AfterLastUser  []llms.MessageContent
	Progress       func(CompactionStage)
}

type CompactionStage string

const (
	CompactionStagePriorContext CompactionStage = "prior_context"
	CompactionStageRecentWork   CompactionStage = "recent_work"
)

type CompactionResult struct {
	PriorContext   string
	PostPromptWork string
}

type ConversationCompactor interface {
	Compact(context.Context, CompactionInput) (CompactionResult, error)
}

func cloneMessages(messages []llms.MessageContent) []llms.MessageContent {
	cloned := make([]llms.MessageContent, len(messages))
	for i, message := range messages {
		cloned[i].Role = message.Role
		cloned[i].Parts = make([]llms.ContentPart, len(message.Parts))
		for j, part := range message.Parts {
			switch part := part.(type) {
			case llms.TextContent:
				cloned[i].Parts[j] = part
			case llms.ImageURLContent:
				cloned[i].Parts[j] = part
			case llms.BinaryContent:
				part.Data = append([]byte(nil), part.Data...)
				cloned[i].Parts[j] = part
			case llms.ToolCall:
				if part.FunctionCall != nil {
					functionCall := *part.FunctionCall
					part.FunctionCall = &functionCall
				}
				cloned[i].Parts[j] = part
			case llms.ToolCallResponse:
				cloned[i].Parts[j] = part
			default:
				cloned[i].Parts[j] = part
			}
		}
	}
	return cloned
}

func segmentConversation(messages []llms.MessageContent, lastUserIndex int) (llms.MessageContent, CompactionInput, error) {
	if len(messages) == 0 || messages[0].Role != llms.ChatMessageTypeSystem {
		return llms.MessageContent{}, CompactionInput{}, fmt.Errorf("conversation has no original system message")
	}
	if lastUserIndex <= 0 || lastUserIndex >= len(messages) || messages[lastUserIndex].Role != llms.ChatMessageTypeHuman {
		return llms.MessageContent{}, CompactionInput{}, fmt.Errorf("conversation has no tracked user prompt to compact")
	}
	input := CompactionInput{
		BeforeLastUser: cloneMessages(messages[1:lastUserIndex]),
		LastUser:       cloneMessages(messages[lastUserIndex : lastUserIndex+1])[0],
		AfterLastUser:  cloneMessages(messages[lastUserIndex+1:]),
	}
	return cloneMessages(messages[:1])[0], input, nil
}

func assembleCompactedHistory(originalSystem llms.MessageContent, input CompactionInput, result CompactionResult) ([]llms.MessageContent, int, error) {
	if len(input.BeforeLastUser) > 0 && strings.TrimSpace(result.PriorContext) == "" {
		return nil, -1, fmt.Errorf("compactor returned an empty prior-context summary")
	}
	if len(input.AfterLastUser) > 0 && strings.TrimSpace(result.PostPromptWork) == "" {
		return nil, -1, fmt.Errorf("compactor returned an empty post-prompt summary")
	}
	history := []llms.MessageContent{cloneMessages([]llms.MessageContent{originalSystem})[0]}
	if len(input.BeforeLastUser) > 0 {
		history = append(history, llms.TextParts(llms.ChatMessageTypeSystem, result.PriorContext))
	}
	lastUserIndex := len(history)
	history = append(history, cloneMessages([]llms.MessageContent{input.LastUser})[0])
	if len(input.AfterLastUser) > 0 {
		history = append(history, llms.TextParts(llms.ChatMessageTypeAI, result.PostPromptWork))
	}
	return history, lastUserIndex, nil
}
