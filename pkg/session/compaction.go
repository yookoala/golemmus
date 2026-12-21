package session

import (
	"context"
	"fmt"
	"strings"
)

type CompactionInput struct {
	BeforeLastUser []Message
	LastUser       Message
	AfterLastUser  []Message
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

// SegmentConversation splits the conversation around its tracked user prompt:
// the original system message plus the before-prompt, prompt, and after-prompt
// compaction segments.
func SegmentConversation(messages []Message, lastUserIndex int) (Message, CompactionInput, error) {
	if len(messages) == 0 || messages[0].Role != RoleSystem {
		return Message{}, CompactionInput{}, fmt.Errorf("conversation has no original system message")
	}
	if lastUserIndex <= 0 || lastUserIndex >= len(messages) || messages[lastUserIndex].Role != RoleUser {
		return Message{}, CompactionInput{}, fmt.Errorf("conversation has no tracked user prompt to compact")
	}
	input := CompactionInput{
		BeforeLastUser: CloneMessages(messages[1:lastUserIndex]),
		LastUser:       CloneMessage(messages[lastUserIndex]),
		AfterLastUser:  CloneMessages(messages[lastUserIndex+1:]),
	}
	return CloneMessage(messages[0]), input, nil
}

// AssembleCompactedHistory rebuilds the conversation from the original system
// message, the compaction input segments, and the compactor's summaries.
func AssembleCompactedHistory(originalSystem Message, input CompactionInput, result CompactionResult) ([]Message, int, error) {
	if len(input.BeforeLastUser) > 0 && strings.TrimSpace(result.PriorContext) == "" {
		return nil, -1, fmt.Errorf("compactor returned an empty prior-context summary")
	}
	if len(input.AfterLastUser) > 0 && strings.TrimSpace(result.PostPromptWork) == "" {
		return nil, -1, fmt.Errorf("compactor returned an empty post-prompt summary")
	}
	history := []Message{CloneMessage(originalSystem)}
	if len(input.BeforeLastUser) > 0 {
		history = append(history, TextMessage(RoleSystem, result.PriorContext))
	}
	lastUserIndex := len(history)
	history = append(history, CloneMessage(input.LastUser))
	if len(input.AfterLastUser) > 0 {
		history = append(history, TextMessage(RoleAssistant, result.PostPromptWork))
	}
	return history, lastUserIndex, nil
}
