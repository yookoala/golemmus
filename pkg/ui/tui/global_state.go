package tui

import (
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/prompt"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// GlobalState holds session-scoped data shared across TUI views.
type GlobalState struct {
	// Initialized reports whether the TUI has received its initial terminal dimensions.
	Initialized bool

	// ViewWidth is the current terminal width in cells.
	ViewWidth int

	// ViewHeight is the current terminal height in rows.
	ViewHeight int

	// Agent is the session's client for sending requests and receiving agent events.
	Agent AgentClient

	// Sessions provides persistent session data such as conversation sessions.
	Sessions session.Store

	// PromptStore persists editor prompt history; nil disables prompt persistence.
	PromptStore prompt.HistoryStore

	// InitialMessage is the startup prompt, dispatched at most once by the session.
	InitialMessage string

	// MouseMode indicates whether the TUI has enabled terminal mouse tracking.
	MouseMode bool

	// TokenPeekVisible indicates whether views should present latest-token activity.
	TokenPeekVisible bool

	// ProviderName is the provider currently reported by the agent.
	ProviderName string

	// ModelID is the model currently reported by the agent.
	ModelID string

	// PromptDraft is the unsent text to restore when rebuilding the prompt view.
	PromptDraft string

	// SessionError describes the latest session-level failure shown by views.
	SessionError string

	// LatestToken is the most recent nonempty streaming chunk for view status displays.
	LatestToken string

	// Conversation stores transcript data and event-assembly state across views.
	Conversation *component.ConversationModel

	// Session persists conversation state for normal interactive TUI runs.
	Session *SessionCoordinator

	// TurnState contains progress data for the currently active agent turn.
	TurnState

	// PromptHistoryState contains persisted prompts and protects against stale loads.
	PromptHistoryState

	// runtime tracks session-only subscriptions and one-time command scheduling.
	runtime *sessionRuntime
}

// TurnState contains the latest progress and activity data for an agent turn.
type TurnState struct {
	// Receiving indicates that the agent is currently processing a turn.
	Receiving bool

	// CancelRequested records session-wide user intent to stop the active turn.
	CancelRequested bool

	// ActiveTurnID identifies the turn whose events are currently being received.
	ActiveTurnID string

	// TurnPhase is the latest lifecycle phase reported for the active turn.
	TurnPhase agent.TurnPhase

	// TurnDetail provides phase-specific detail, such as the current tool or stage.
	TurnDetail string

	// LastActivity records when the latest meaningful turn activity occurred.
	LastActivity time.Time
}

// PromptHistoryState stores editor history and its asynchronous load version.
type PromptHistoryState struct {
	// PromptHistory contains prompts available for editor history navigation.
	PromptHistory []prompt.Entry

	// PromptHistoryVersion invalidates or merges asynchronous history-load results.
	PromptHistoryVersion uint64
}
