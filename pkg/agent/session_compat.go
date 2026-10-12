package agent

import (
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
)

// Re-exports of the conversation-history symbols that live in
// github.com/yookoala/golemmus/pkg/session. The type aliases keep the agent
// package's public API identical for existing callers: agent.HistoryMutation
// and friends are the same types as their session counterparts.

type HistoryMutation = session.HistoryMutation
type HistorySnapshot = session.HistorySnapshot

const HistorySnapshotVersion = session.HistorySnapshotVersion

// EncodeHistory serializes conversation messages into a history snapshot.
func EncodeHistory(messages []llms.MessageContent, lastUserIndex int) ([]byte, error) {
	return session.EncodeHistory(messages, lastUserIndex)
}

// DecodeHistory restores conversation messages from an encoded history snapshot.
func DecodeHistory(data []byte) ([]llms.MessageContent, int, error) {
	return session.DecodeHistory(data)
}

type ConversationCompactor = session.ConversationCompactor
type CompactionInput = session.CompactionInput
type CompactionResult = session.CompactionResult
type CompactionStage = session.CompactionStage

const (
	CompactionStagePriorContext = session.CompactionStagePriorContext
	CompactionStageRecentWork   = session.CompactionStageRecentWork
)
