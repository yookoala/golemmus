package agent

import (
	"github.com/yookoala/golemmus/pkg/session"
)

// Re-exports of the conversation-history symbols that live in
// github.com/yookoala/golemmus/pkg/session. The type aliases keep the agent
// package's public API identical for existing callers: agent.HistoryMutation
// and friends are the same types as their session counterparts.

type HistoryMutation = session.HistoryMutation
type HistorySnapshot = session.HistorySnapshot

const HistorySnapshotVersion = session.HistorySnapshotVersion

var EncodeHistory = session.EncodeHistory
var DecodeHistory = session.DecodeHistory

type ConversationCompactor = session.ConversationCompactor
type CompactionInput = session.CompactionInput
type CompactionResult = session.CompactionResult
type CompactionStage = session.CompactionStage

const (
	CompactionStagePriorContext = session.CompactionStagePriorContext
	CompactionStageRecentWork   = session.CompactionStageRecentWork
)
