package tui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// hubSessionStatusMsg mirrors a hub session_status notification (persistence
// or lease errors) as a bubbletea message routed to GlobalState.Update.
type hubSessionStatusMsg wire.SessionStatus

// hubRestoreCommitter is the optional capability for acknowledging a
// hub-held restore handoff (an EventKindSession frame's AttachID) through
// the hub restore RPC.
type hubRestoreCommitter interface {
	CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error)
}

type sessionRuntime struct {
	events                   <-chan *agent.Event
	cancelSubscription       func()
	subscriptionStarted      bool
	historyLoadStarted       bool
	settingsLoadStarted      bool
	initialMessageDispatched bool
	initialMessageConsumed   bool
	pendingInitialMessage    string
	hasPendingInitialMessage bool
	activityTickScheduled    bool
	restorePending           bool
	lastSessionHandoff       *session.SessionRestoreHandoff
	persistenceSession       *SessionCoordinator
	pendingTitleContent      string
	pendingTitlePrompt       string
	pendingTitleTurnID       string
	pendingTitleConversation *component.ConversationModel
	titleInFlight            bool
	titleResolved            bool
	titleEligible            bool // Set from the launch transcript; commands do not consume the hook.
}

type sessionPersistenceMsg struct {
	session *SessionCoordinator
}

type titleSummaryMsg struct {
	title string
	err   error
}

const titleSummaryTimeout = 30 * time.Second

func summarizeSessionTitle(summarizer func(string) (string, error), prompt string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), titleSummaryTimeout)
		defer cancel()
		result := make(chan titleSummaryMsg, 1)
		go func() {
			title, err := summarizer(prompt)
			result <- titleSummaryMsg{title: title, err: err}
		}()
		select {
		case summary := <-result:
			return summary
		case <-ctx.Done():
			return titleSummaryMsg{err: ctx.Err()}
		}
	}
}

func waitForSessionPersistence(session *SessionCoordinator) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-session.changed:
			return sessionPersistenceMsg{session: session}
		case <-session.done:
			return sessionPersistenceMsg{session: session}
		}
	}
}

func (g *GlobalState) watchSessionPersistence() tea.Cmd {
	runtime := g.ensureRuntime()
	if g.Session == nil || runtime.persistenceSession == g.Session {
		return nil
	}
	runtime.persistenceSession = g.Session
	return waitForSessionPersistence(g.Session)
}

type SessionUpdate struct {
	Handled              bool
	Command              tea.Cmd
	RefreshConversation  bool
	ActivityTick         bool
	WindowSize           bool
	ClearPromptDraft     bool
	Selection            *agent.SelectionRequest
	TokenPeek            string
	TUISettingsChanged   bool
	RestoredConversation *component.ConversationModel
	RestoredSession      *SessionCoordinator
	RestoredTitle        string
	RestoreHandoff       *session.SessionRestoreHandoff
	RestoreAttachID      string
}

type promptSubmission struct {
	Command          tea.Cmd
	Refresh          bool
	ClearPromptDraft bool
	Attempted        bool
}

func (g *GlobalState) ensureRuntime() *sessionRuntime {
	if g.runtime == nil {
		titleEligible := true
		if g.Conversation != nil {
			titleEligible = len(g.Conversation.Transcript.Snapshot().Items) == 0
		}
		g.runtime = &sessionRuntime{titleEligible: titleEligible}
	}
	return g.runtime
}

func (g *GlobalState) ensureConversation() {
	if g.Conversation == nil {
		g.Conversation = component.NewConversationModel()
	}
}

func (g *GlobalState) InitCommands() []tea.Cmd {
	g.normalizeExecutorState()
	runtime := g.ensureRuntime()
	var commands []tea.Cmd
	data := g.dataClient()
	if data != nil && !runtime.historyLoadStarted {
		runtime.historyLoadStarted = true
		commands = append(commands, loadPromptHistory(data, g.PromptHistoryVersion))
	}
	if data != nil && !runtime.settingsLoadStarted {
		runtime.settingsLoadStarted = true
		commands = append(commands, loadTUISettings(data))
	}
	if g.Agent != nil && !runtime.subscriptionStarted {
		runtime.events, runtime.cancelSubscription = g.Agent.Subscribe()
		runtime.subscriptionStarted = true
		commands = append(commands, waitForAgentEventStream(runtime.events))
	}
	if command := g.watchSessionPersistence(); command != nil {
		commands = append(commands, command)
	}
	if !runtime.initialMessageDispatched {
		runtime.initialMessageDispatched = true
		if g.InitialMessage != "" {
			content := g.InitialMessage
			commands = append(commands, func() tea.Msg { return initialPromptMsg{content: content} })
		}
	}
	return commands
}

func (g *GlobalState) Close() {
	if g.Session != nil {
		g.persistSession()
		_ = g.Session.Close()
	}
	if g.runtime != nil && g.runtime.cancelSubscription != nil {
		g.runtime.cancelSubscription()
		g.runtime.cancelSubscription = nil
	}
}

func (g *GlobalState) persistSession() {
	if g.Session == nil {
		return
	}
	if err := g.Session.Save(g.Conversation); err != nil {
		g.SessionError = "Conversation autosave failed"
	}
	g.refreshPersistenceError()
}

func persistenceWarningText(sessionError string) string {
	switch sessionError {
	case "Conversation autosave failed", "Conversation session lease renewal failed":
		return "Autosave failed"
	case "Conversation session lease ownership lost":
		return "Lease lost"
	default:
		return ""
	}
}

func (g *GlobalState) refreshPersistenceError() {
	if g.Session == nil {
		return
	}
	if err := g.Session.Error(); err != nil {
		g.SessionError = "Conversation autosave failed"
		if errors.Is(err, db.ErrSessionOwnershipLost) {
			g.SessionError = "Conversation session lease ownership lost"
		}
	} else if g.SessionError == "Conversation autosave failed" || g.SessionError == "Conversation session lease renewal failed" || g.SessionError == "Conversation session lease ownership lost" {
		g.SessionError = ""
	}
}

func (g *GlobalState) Update(msg tea.Msg) SessionUpdate {
	g.normalizeExecutorState()
	defer g.refreshPersistenceError()
	effect := SessionUpdate{}
	switch msg := msg.(type) {
	case sessionPersistenceMsg:
		effect.Handled = true
		if msg.session == g.Session {
			effect.Command = waitForSessionPersistence(g.Session)
		} else {
			effect.Command = g.watchSessionPersistence()
		}
	case tea.WindowSizeMsg:
		g.ViewWidth, g.ViewHeight = msg.Width, msg.Height
		g.Initialized = true
		effect.Handled = true
		effect.WindowSize = true
	case activityTickMsg:
		runtime := g.ensureRuntime()
		runtime.activityTickScheduled = false
		effect.Handled = true
		if g.hasReceivingActivity() {
			effect.ActivityTick = true
			effect.Command = g.ensureActivityTick()
		}
	case hubSessionStatusMsg:
		effect.Handled = true
		if msg.OwnershipLost {
			g.SessionError = "Conversation session lease ownership lost"
		} else if msg.Error != "" {
			g.SessionError = "Conversation autosave failed"
		}
		// The hub generates session titles (pkg/hub summarizer.go); a status
		// notification carrying one keeps the live display's title in sync
		// with the row the daemon just titled.
		if msg.Title != "" && msg.Title != g.SessionTitle {
			g.SessionTitle = msg.Title
		}
	case sessionHeartbeatMsg:
		effect.Handled = true
		if err := g.Session.Heartbeat(); err != nil {
			g.SessionError = "Conversation session lease renewal failed"
		}
		effect.Command = sessionHeartbeat()
	case hubSessionStateMsg:
		effect.Handled = true
		state := wire.SessionStateParams(msg)
		if state.Role != "" {
			g.SessionRole = state.Role
		}
		g.SessionState = state.State
		switch state.State {
		case hubSessionStateDetached:
			g.SessionError = sessionDetachedWarning
		case hubSessionStateClosed:
			g.SessionError = sessionClosedWarning
		case hubSessionStateLive:
			if g.SessionError == sessionDetachedWarning || g.SessionError == sessionClosedWarning {
				g.SessionError = ""
			}
		}
	case initialPromptMsg:
		effect.Handled = true
		runtime := g.ensureRuntime()
		if !runtime.initialMessageConsumed && !runtime.hasPendingInitialMessage {
			runtime.pendingInitialMessage = msg.content
			runtime.hasPendingInitialMessage = true
		}
		g.appendSubmission(&effect, g.submitPendingInitialMessage())
	case component.InputSubmitMsg:
		effect.Handled = true
		g.PromptDraft = msg.Value
		submission := g.submitPrompt(msg.Value, true)
		effect.Command = submission.Command
		effect.RefreshConversation = submission.Refresh
		effect.ClearPromptDraft = submission.ClearPromptDraft
	case promptHistoryLoadMsg:
		effect.Handled = true
		if msg.err != nil {
			if msg.version == g.PromptHistoryVersion {
				g.PromptHistory = nil
			}
			g.ensureConversation()
			g.Conversation.AppendError(msg.err)
			effect.RefreshConversation = true
			return effect
		}
		if msg.version == g.PromptHistoryVersion {
			g.PromptHistory = msg.prompts
		} else {
			g.mergePromptHistory(msg.prompts)
		}
	case promptHistoryRecordMsg:
		effect.Handled = true
		if msg.err != nil {
			g.ensureConversation()
			g.Conversation.AppendError(msg.err)
			effect.RefreshConversation = true
			return effect
		}
		g.PromptHistoryVersion++
		g.mergePromptHistory([]db.PromptHistory{msg.prompt})
	case titleSummaryMsg:
		effect.Handled = true
		runtime := g.ensureRuntime()
		if !runtime.titleInFlight {
			return effect
		}
		content, prompt := runtime.pendingTitleContent, runtime.pendingTitlePrompt
		turnID, conversation := runtime.pendingTitleTurnID, runtime.pendingTitleConversation
		runtime.pendingTitleContent = ""
		runtime.pendingTitlePrompt = ""
		runtime.pendingTitleTurnID = ""
		runtime.pendingTitleConversation = nil
		runtime.titleInFlight = false
		g.Receiving = false
		g.CancelRequested = false
		title := strings.TrimSpace(msg.title)
		if msg.err != nil || title == "" {
			if msg.err != nil {
				slog.Warn("session title summary failed; using prompt fallback", "error", msg.err)
			}
			title = fallbackSessionTitle(prompt)
		}
		g.setSessionTitle(title)
		if g.Conversation != conversation {
			// A session restore can replace the conversation while title
			// summarization is pending. Preserve the existing behavior by
			// releasing the original prompt into the newly active conversation.
			submission := g.submitPrompt(content, false)
			effect.Command = submission.Command
			effect.RefreshConversation = submission.Refresh
			effect.ClearPromptDraft = submission.ClearPromptDraft
			return effect
		}

		g.ActiveTurnID = turnID
		g.Receiving = true
		g.CancelRequested = false
		g.TurnPhase = agent.TurnPhaseConnecting
		g.clearSessionErrorIfRecoverable()
		g.LatestToken = ""
		effect.Command = sendAgentRequest(g.Agent, &agent.Request{Content: prompt, TurnID: turnID})
		if data := g.dataClient(); data != nil {
			effect.Command = tea.Batch(effect.Command, recordPrompt(data, content))
		}
	case tuiSettingsLoadMsg:
		effect.Handled = true
		if msg.err != nil {
			slog.Warn("load TUI settings failed", "error", msg.err)
			return effect
		}
		previousMouseMode := g.MouseMode
		g.applyTUISettings(msg.settings)
		effect.TUISettingsChanged = true
		if previousMouseMode != g.MouseMode {
			if g.MouseMode {
				effect.Command = tea.EnableMouseCellMotion
			} else {
				effect.Command = tea.DisableMouse
			}
		}
	case tuiSettingSaveMsg:
		effect.Handled = true
		if msg.err != nil {
			slog.Warn("save TUI setting failed", "key", msg.key, "error", msg.err)
			g.ensureConversation()
			g.Conversation.AppendError(fmt.Errorf("save TUI setting %q: %w", msg.key, msg.err))
			effect.RefreshConversation = true
		}
	case agentSendResultMsg:
		effect.Handled = true
		if msg.err != nil {
			g.ensureConversation()
			if msg.command {
				g.Conversation.AppendError(msg.err)
			} else {
				if msg.turnID == g.ActiveTurnID {
					g.Receiving = false
					g.CancelRequested = false
					g.TurnPhase = agent.TurnPhaseFailed
					g.SessionError = "Request could not be sent"
					g.ActiveTurnID = ""
				}
				g.Conversation.AppendErrorForTurn(msg.turnID, msg.err)
			}
			effect.RefreshConversation = true
			if !msg.command && !g.Receiving {
				g.appendSubmission(&effect, g.submitPendingInitialMessage())
			}
			return effect
		}
		effect.Command = g.ensureActivityTick()
	case agentEventMsg:
		effect.Handled = true
		if msg.err != nil {
			failedTurnID := g.ActiveTurnID
			g.Receiving = false
			g.ActiveTurnID = ""
			g.CancelRequested = false
			g.TurnPhase = agent.TurnPhaseFailed
			g.SessionError = "Agent event channel failed"
			g.ensureConversation()
			g.Conversation.AppendErrorForTurn(failedTurnID, msg.err)
			effect.RefreshConversation = true
			g.appendSubmission(&effect, g.submitPendingInitialMessage())
			return effect
		}
		if msg.event == nil {
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindSubagent && msg.event.Subagent != nil {
			if subagent := msg.event.Subagent; subagent.SubagentID != "" {
				tab, _ := g.ensureSubagentTab(subagent.SubagentID)
				tab.ParentID = subagent.ParentID
				tab.ExecutorID = subagent.ExecutorID
				if tab.ExecutorID == "" {
					tab.ExecutorID = g.effectiveExecutorID()
				}
				tab.Name = subagent.Name
				if tab.Name == "" {
					tab.Name = "subagent"
				}
				tab.ProviderName = subagent.ProviderName
				tab.ModelID = subagent.ModelID
				tab.Status = subagent.Status
				tab.Receiving = subagent.Status == agent.SubagentStatusRunning || subagent.Status == agent.SubagentStatusWaitingForSubagent
				switch subagent.Status {
				case agent.SubagentStatusWaitingForSubagent:
					tab.TurnPhase = agent.TurnPhaseWaitingForSubagent
				case agent.SubagentStatusSucceeded:
					tab.TurnPhase = agent.TurnPhaseCompleted
				case agent.SubagentStatusCanceled:
					tab.TurnPhase = agent.TurnPhaseCanceled
				case agent.SubagentStatusFailed:
					tab.TurnPhase = agent.TurnPhaseFailed
				}
				if subagent.Result != nil && subagent.Result.Error != "" {
					tab.Error = subagent.Result.Error
				}
			}
			effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.ensureActivityTick())
			return effect
		}
		if msg.event.SubagentID != "" {
			tab, _ := g.ensureSubagentTab(msg.event.SubagentID)
			tab.TurnPhase = msg.event.Phase
			tab.TurnDetail = msg.event.Detail
			streamingToken := (msg.event.Phase == agent.TurnPhaseStreamingText || msg.event.Phase == agent.TurnPhaseStreamingReasoning || msg.event.Phase == agent.TurnPhaseStreamingToolCall) && msg.event.Content != ""
			if streamingToken {
				tab.LatestToken = msg.event.Content
			}
			if !msg.event.OccurredAt.IsZero() && msg.event.Phase != agent.TurnPhaseNoRecentActivity && msg.event.Phase != agent.TurnPhaseCheckingProvider && msg.event.Phase != agent.TurnPhaseProviderReachable && msg.event.Phase != agent.TurnPhaseProviderUnavailable {
				tab.LastActivity = msg.event.OccurredAt
			}
			switch msg.event.Phase {
			case agent.TurnPhaseCompleted, agent.TurnPhaseFailed, agent.TurnPhaseCanceled:
				tab.Receiving = false
			default:
				tab.Receiving = true
			}
			if err := tab.Conversation.AppendEvent(msg.event); err != nil {
				tab.Conversation.AppendErrorForTurn(msg.event.TurnID, err)
			}
			if g.ActiveTabID == tab.ID {
				effect.RefreshConversation = true
				if streamingToken {
					effect.TokenPeek = msg.event.Content
				}
			}
			effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.ensureActivityTick())
			return effect
		}
		if msg.event.SubagentID == "" && (msg.event.Kind == "" || msg.event.Kind == agent.EventKindTurn) && !msg.event.End && !g.Receiving {
			g.Receiving = true
			g.ActiveTurnID = msg.event.TurnID
			g.CancelRequested = false
		}
		if msg.event.Kind == agent.EventKindCommand {
			command := msg.event.Command
			if command != nil && command.Name == agent.CommandSessions {
				if command.Code == "restore_pending" {
					g.ensureRuntime().restorePending = true
					effect.Command = g.waitForNextEvent(msg.events)
					return effect
				}
				if command.Code == "restore_failed" {
					g.ensureRuntime().restorePending = false
					g.SessionError = "Conversation session restore failed"
					effect.Command = g.waitForNextEvent(msg.events)
					return effect
				}
				if command.Code == "attach_foreign" && command.Status == agent.CommandStatusAccepted {
					// The hub-routed foreign resume hand-off (pkg/agent
					// WithForeignResumeAttach): drive the existing attach
					// flow instead of a plain notice, keeping the event
					// stream live while the attach RPC runs.
					effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.foreignResumeAttachCmd(command.Message))
					return effect
				}
			}
			g.handleCommandEvent(msg.event.Command)
			effect.RefreshConversation = true
			effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.ensureActivityTick())
			return effect
		}
		if msg.event.Kind == agent.EventKindSelection && msg.event.Selection != nil {
			selection := *msg.event.Selection
			effect.Selection = &selection
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindModelState && msg.event.ModelState != nil {
			g.ProviderName = msg.event.ModelState.ProviderName
			g.ModelID = msg.event.ModelState.ModelID
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindAgentState && msg.event.AgentState != nil {
			g.AgentName = msg.event.AgentState.Name
			g.AgentDescription = msg.event.AgentState.Description
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindExecutorState && msg.event.ExecutorState != nil {
			g.ExecutorID = msg.event.ExecutorState.ID
			g.ExecutorLabel = msg.event.ExecutorState.Label
			g.normalizeExecutorState()
			if g.ActiveTabID != "" && g.ActiveSubagentTab() == nil {
				g.ActiveTabID = ""
				effect.RefreshConversation = true
			}
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindSession {
			effect.Command = g.waitForNextEvent(msg.events)
			handoff := msg.event.SessionHandoff
			if handoff != nil && handoff == g.ensureRuntime().lastSessionHandoff {
				return effect
			}
			if handoff == nil && msg.event.AttachID != "" {
				// Hub-held handoff: commit it through the restore RPC and
				// rebuild the conversation from the returned baseline.
				var prepared wire.PrepareRestoreResult
				var err error
				if committer, ok := g.Agent.(hubRestoreCommitter); ok {
					prepared, err = committer.CommitHubRestore(msg.event.AttachID)
				} else {
					err = errors.New("agent client does not support hub restore commits")
				}
				var conversation *component.ConversationModel
				if err == nil {
					conversation, err = component.RestoreConversationModel(wire.SnapshotFromWindow(prepared.Window))
				}
				if err != nil {
					g.ensureRuntime().restorePending = false
					g.SessionError = "Conversation session restore failed"
					return effect
				}
				title := ""
				if prepared.Session.ID != "" {
					title = prepared.Session.Title
				}
				effect.RestoreAttachID = msg.event.AttachID
				effect.RestoredConversation = conversation
				effect.RestoredTitle = title
				return effect
			}
			var directory string
			if g.Session != nil {
				directory = g.Session.directory
			}
			conversation, coordinator, err := prepareSessionHandoff(g.Database, directory, g.Agent, handoff)
			if err != nil {
				if handoff != nil {
					handoff.Reject(err)
				}
				g.ensureRuntime().restorePending = false
				g.SessionError = "Conversation session restore failed"
				return effect
			}
			effect.RestoreHandoff = handoff
			effect.RestoredConversation = conversation
			effect.RestoredSession = coordinator
			effect.RestoredTitle = handoff.Session().Title
			return effect
		}
		if msg.event.Kind != "" && msg.event.Kind != agent.EventKindTurn {
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		g.ensureConversation()
		activeEvent := g.ActiveTurnID == "" || msg.event.TurnID == "" || msg.event.TurnID == g.ActiveTurnID
		if activeEvent {
			g.TurnPhase = msg.event.Phase
			g.TurnDetail = msg.event.Detail
			if (msg.event.Phase == agent.TurnPhaseStreamingText || msg.event.Phase == agent.TurnPhaseStreamingReasoning || msg.event.Phase == agent.TurnPhaseStreamingToolCall) && msg.event.Content != "" {
				g.LatestToken = msg.event.Content
				effect.TokenPeek = msg.event.Content
			}
			if !msg.event.OccurredAt.IsZero() && msg.event.Phase != agent.TurnPhaseNoRecentActivity && msg.event.Phase != agent.TurnPhaseCheckingProvider && msg.event.Phase != agent.TurnPhaseProviderReachable && msg.event.Phase != agent.TurnPhaseProviderUnavailable {
				g.LastActivity = msg.event.OccurredAt
			}
			if msg.event.End {
				g.Receiving = false
				g.CancelRequested = false
				g.clearSessionErrorIfRecoverable()
			}
		}
		if err := g.Conversation.AppendEvent(msg.event); err != nil {
			g.Conversation.AppendErrorForTurn(msg.event.TurnID, err)
		}
		if msg.event.End && g.ActiveTurnID != "" && (g.ActiveTurnID == msg.event.TurnID || msg.event.TurnID == "") {
			g.ActiveTurnID = ""
		}
		effect.RefreshConversation = true
		effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.ensureActivityTick())
		if msg.event.End && activeEvent && !g.Receiving {
			g.appendSubmission(&effect, g.submitPendingInitialMessage())
		}
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlE {
			g.MouseMode = !g.MouseMode
			effect.Handled = true
			effect.TUISettingsChanged = true
			if g.MouseMode {
				effect.Command = tea.EnableMouseCellMotion
			} else {
				effect.Command = tea.DisableMouse
			}
			if data := g.dataClient(); data != nil {
				value := strconv.FormatBool(g.MouseMode)
				effect.Command = tea.Batch(effect.Command, saveTUISetting(data, component.SettingKeyMouseMode, value))
			}
		}
	}
	return effect
}

func (g *GlobalState) completeSessionRestore(effect *SessionUpdate, installView func()) {
	if effect.RestoreHandoff == nil {
		// Hub-side restore: the hub already committed the handoff and
		// adopted persistence; the client only swaps in the restored view.
		g.Session = effect.RestoredSession
		g.SessionTitle = effect.RestoredTitle
		g.ensureRuntime().titleResolved = true
		g.ensureRuntime().titleEligible = false
		g.Conversation = effect.RestoredConversation
		g.TurnState = TurnState{}
		g.Subagents = nil
		g.ActiveTabID = ""
		g.LatestToken = ""
		g.PromptDraft = ""
		g.SessionError = ""
		installView()
		runtime := g.ensureRuntime()
		runtime.restorePending = false
		runtime.activityTickScheduled = false
		effect.RefreshConversation = true
		g.appendSubmission(effect, g.submitPendingInitialMessage())
		return
	}
	previous := g.Session
	if err := effect.RestoreHandoff.Commit(func() error {
		if previous != nil {
			if err := previous.StopObserving(); err != nil {
				return err
			}
		}
		g.Session = effect.RestoredSession
		g.SessionTitle = effect.RestoredTitle
		g.ensureRuntime().titleResolved = true
		g.ensureRuntime().titleEligible = false
		g.Conversation = effect.RestoredConversation
		g.TurnState = TurnState{}
		g.Subagents = nil
		g.ActiveTabID = ""
		g.LatestToken = ""
		g.PromptDraft = ""
		g.SessionError = ""
		installView()
		return nil
	}); err != nil {
		g.ensureRuntime().restorePending = false
		g.SessionError = "Conversation session restore failed"
		effect.RestoredConversation = nil
		g.refreshPersistenceError()
		return
	}
	runtime := g.ensureRuntime()
	runtime.restorePending = false
	runtime.lastSessionHandoff = effect.RestoreHandoff
	runtime.activityTickScheduled = false
	g.Session.Observe(g.Conversation)
	g.refreshPersistenceError()
	if previous != nil {
		if err := previous.Close(); err != nil {
			slog.Warn("previous conversation lease release failed", "error", err)
		}
	}
	effect.RefreshConversation = true
	g.appendSubmission(effect, g.submitPendingInitialMessage())
}

func (g *GlobalState) requestCancellation() {
	if !g.Receiving || g.CancelRequested {
		return
	}
	g.CancelRequested = true
	if g.Agent != nil {
		g.Agent.Terminate()
	}
}

func (g *GlobalState) submitPrompt(content string, clearPromptDraft bool) promptSubmission {
	if g.ensureRuntime().restorePending {
		return promptSubmission{}
	}
	if strings.TrimSpace(content) == "" {
		return promptSubmission{Attempted: true}
	}
	parsed, err := agent.ParseUserInput(content)
	if err != nil {
		g.ensureConversation()
		g.Conversation.AppendError(err)
		return promptSubmission{Attempted: true, Refresh: true}
	}
	if parsed.Command != nil {
		if g.Agent == nil {
			g.ensureConversation()
			g.Conversation.AppendError(errors.New("agent is not configured"))
			return promptSubmission{Attempted: true, Refresh: true}
		}
		if clearPromptDraft {
			g.PromptDraft = ""
		}
		return promptSubmission{
			Command:          sendAgentRequest(g.Agent, &agent.Request{Kind: agent.RequestKindCommand, ID: uuid.NewString(), Command: parsed.Command}),
			ClearPromptDraft: clearPromptDraft,
			Attempted:        true,
		}
	}
	if g.Receiving {
		return promptSubmission{}
	}
	if g.Agent == nil {
		g.ensureConversation()
		g.Conversation.AppendError(errors.New("agent is not configured"))
		return promptSubmission{Attempted: true, Refresh: true}
	}
	g.ensureConversation()
	runtime := g.ensureRuntime()
	turnID := uuid.NewString()
	if err := g.Conversation.AppendUserMessageForTurn("user:"+turnID, turnID, parsed.Text, g.ModelID, g.ProviderName); err != nil {
		g.Conversation.AppendError(err)
		return promptSubmission{Attempted: true, Refresh: true}
	}
	if runtime.titleEligible && !runtime.titleResolved && !runtime.titleInFlight {
		// Phase 5: a hub-backed session gets its title from the daemon
		// (hub/summarizer.go, delivered through session summaries), so the
		// client-side summarizer belongs to sim and local agents only. Naming
		// a title here would otherwise spend a model call the hub also spends.
		if summarizer := configuredTitleSummarizer(); summarizer != nil && !hubManagedAgent(g.Agent) {
			runtime.pendingTitleContent = content
			runtime.pendingTitlePrompt = parsed.Text
			runtime.pendingTitleTurnID = turnID
			runtime.pendingTitleConversation = g.Conversation
			runtime.titleInFlight = true
			if clearPromptDraft {
				g.PromptDraft = ""
			}
			g.Receiving = true
			g.CancelRequested = false
			g.TurnPhase = agent.TurnPhaseConnecting
			return promptSubmission{
				Command:          summarizeSessionTitle(summarizer, parsed.Text),
				Refresh:          true,
				ClearPromptDraft: clearPromptDraft,
				Attempted:        true,
			}
		}
		g.setSessionTitle(fallbackSessionTitle(parsed.Text))
	}

	g.ActiveTurnID = turnID
	g.Receiving = true
	g.CancelRequested = false
	g.TurnPhase = agent.TurnPhaseConnecting
	g.clearSessionErrorIfRecoverable()
	g.LatestToken = ""
	if clearPromptDraft {
		g.PromptDraft = ""
	}
	command := sendAgentRequest(g.Agent, &agent.Request{Content: parsed.Text, TurnID: turnID})
	if data := g.dataClient(); data != nil {
		command = tea.Batch(command, recordPrompt(data, content))
	}
	return promptSubmission{Command: command, Refresh: true, ClearPromptDraft: clearPromptDraft, Attempted: true}
}

func (g *GlobalState) clearSessionErrorIfRecoverable() {
	if g.SessionError != "Conversation autosave failed" && g.SessionError != "Conversation session lease renewal failed" && (g.Session == nil || !g.Session.OwnershipLost()) {
		g.SessionError = ""
	}
}

func (g *GlobalState) submitPendingInitialMessage() promptSubmission {
	runtime := g.ensureRuntime()
	if runtime.initialMessageConsumed || !runtime.hasPendingInitialMessage || g.Receiving || runtime.restorePending {
		return promptSubmission{}
	}
	submission := g.submitPrompt(runtime.pendingInitialMessage, false)
	if submission.Attempted {
		runtime.initialMessageConsumed = true
		runtime.hasPendingInitialMessage = false
		runtime.pendingInitialMessage = ""
	}
	return submission
}

func fallbackSessionTitle(prompt string) string {
	return truncateSessionTitle(prompt)
}

func (g *GlobalState) setSessionTitle(title string) {
	g.SessionTitle = title
	runtime := g.ensureRuntime()
	runtime.titleResolved = true
	runtime.titleEligible = false
	if g.Session != nil {
		g.Session.SetTitle(title)
	}
}

func (g *GlobalState) setInitialSessionTitle(title string) {
	if title == "" {
		g.SessionTitle = ""
		return
	}
	g.setSessionTitle(title)
}

func (g *GlobalState) appendSubmission(effect *SessionUpdate, submission promptSubmission) {
	effect.Command = tea.Batch(effect.Command, submission.Command)
	effect.RefreshConversation = effect.RefreshConversation || submission.Refresh
	effect.ClearPromptDraft = effect.ClearPromptDraft || submission.ClearPromptDraft
}

func (g *GlobalState) waitForNextEvent(events <-chan *agent.Event) tea.Cmd {
	if events == nil && g.runtime != nil {
		events = g.runtime.events
	}
	return waitForAgentEventStream(events)
}

func (g *GlobalState) ensureActivityTick() tea.Cmd {
	if !g.hasReceivingActivity() {
		return nil
	}
	runtime := g.ensureRuntime()
	if runtime.activityTickScheduled {
		return nil
	}
	runtime.activityTickScheduled = true
	return activityTick()
}

func (g *GlobalState) hasReceivingActivity() bool {
	if g.Receiving {
		return true
	}
	for _, tab := range g.Subagents {
		if tab != nil && tab.Receiving {
			return true
		}
	}
	return false
}

func sessionHeartbeat() tea.Cmd {
	return tea.Tick(sessionLeaseTTL/3, func(now time.Time) tea.Msg { return sessionHeartbeatMsg(now) })
}

func (g *GlobalState) handleCommandEvent(command *agent.CommandEvent) {
	if command == nil {
		return
	}
	if (command.Name == agent.CommandModel || command.Name == agent.CommandAgents) && command.Status == agent.CommandStatusAccepted && command.Code == "selection_required" {
		return
	}
	if command.Name == agent.CommandCompact && command.Status == agent.CommandStatusAccepted {
		g.ensureConversation()
		if err := g.Conversation.BeginTurn(command.RequestID); err != nil {
			g.Conversation.AppendError(err)
			return
		}
		g.ActiveTurnID = command.RequestID
		g.Receiving = true
		g.CancelRequested = false
		g.TurnPhase = agent.TurnPhaseCompacting
		g.TurnDetail = string(session.CompactionStagePriorContext)
		g.LatestToken = ""
	}
	switch command.Status {
	case agent.CommandStatusRejected, agent.CommandStatusFailed:
		g.ensureConversation()
		g.Conversation.AppendError(errors.New(command.Message))
	case agent.CommandStatusAccepted, agent.CommandStatusPending, agent.CommandStatusSucceeded, agent.CommandStatusCanceled, agent.CommandStatusSuperseded:
		if command.Message != "" {
			g.ensureConversation()
			if err := g.Conversation.AppendEvent(&agent.Event{Type: agent.EventTypeOperation, Content: command.Message, End: !g.Receiving}); err != nil {
				g.Conversation.AppendError(err)
			}
		}
	}
}

func (g *GlobalState) mergePromptHistory(prompts []db.PromptHistory) {
	byID := make(map[uint]db.PromptHistory, len(prompts)+len(g.PromptHistory))
	for _, prompt := range prompts {
		byID[prompt.ID] = prompt
	}
	for _, prompt := range g.PromptHistory {
		byID[prompt.ID] = prompt
	}
	g.PromptHistory = make([]db.PromptHistory, 0, len(byID))
	for _, prompt := range byID {
		g.PromptHistory = append(g.PromptHistory, prompt)
	}
	sort.Slice(g.PromptHistory, func(i, j int) bool {
		if g.PromptHistory[i].CreatedAt.Equal(g.PromptHistory[j].CreatedAt) {
			return g.PromptHistory[i].ID > g.PromptHistory[j].ID
		}
		return g.PromptHistory[i].CreatedAt.After(g.PromptHistory[j].CreatedAt)
	})
}

type tuiSettingsLoadMsg struct {
	settings map[string]string
	err      error
}

type tuiSettingSaveMsg struct {
	key   string
	value string
	err   error
}

func loadTUISettings(data DataClient) tea.Cmd {
	if data == nil {
		return nil
	}
	return func() tea.Msg {
		settings, err := data.GetTUISettings()
		return tuiSettingsLoadMsg{settings: settings, err: err}
	}
}

func saveTUISetting(data DataClient, key, value string) tea.Cmd {
	if data == nil {
		return nil
	}
	return func() tea.Msg {
		return tuiSettingSaveMsg{key: key, value: value, err: data.SetTUISetting(key, value)}
	}
}

func (g *GlobalState) applyTUISettings(settings map[string]string) {
	for key, value := range settings {
		switch key {
		case component.SettingKeyEnterMode:
			if value == string(component.EnterKeyModeSubmit) || value == string(component.EnterKeyModeNewline) {
				g.EnterKeyMode = component.EnterKeyMode(value)
			}
		case component.SettingKeyReasoningOutput:
			switch value {
			case "expanded":
				g.ReasoningCollapsed = false
			case "collapsed":
				g.ReasoningCollapsed = true
			}
		case component.SettingKeySidebarVisible:
			if visible, err := strconv.ParseBool(value); err == nil {
				g.SidebarVisible = visible
			}
		case component.SettingKeyTokenPeek:
			if visible, err := strconv.ParseBool(value); err == nil {
				g.TokenPeekVisible = visible
			}
		case component.SettingKeyMouseMode:
			if enabled, err := strconv.ParseBool(value); err == nil {
				g.MouseMode = enabled
			}
		}
	}
}
