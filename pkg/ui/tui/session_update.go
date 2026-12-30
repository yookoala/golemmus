package tui

import (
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
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// hubSessionStatusMsg mirrors a hub session_status notification (persistence
// or lease errors) as a bubbletea message routed to GlobalState.Update.
type hubSessionStatusMsg wire.SessionStatus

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
	spinnerTickScheduled     bool
	titleResolved            bool
	titleEligible            bool // Set from the launch transcript; commands do not consume the hook.
	sandboxInitiating        bool
	sandboxInitID            string
	lastTurnEventSeq         uint64
	lastSandboxEventSeq      uint64
	hubReattachGen           uint64
	hubWatchGen              uint64
}

func (g *GlobalState) isSandboxInitiating() bool {
	return g != nil && g.runtime != nil && g.runtime.sandboxInitiating
}

type SessionUpdate struct {
	Handled             bool
	Command             tea.Cmd
	RefreshConversation bool
	PureStreamDelta     bool
	ActivityTick        bool
	SpinnerTick         bool
	WindowSize          bool
	ClearPromptDraft    bool
	Selection           *agent.SelectionRequest
	TokenPeek           string
	BashUpdated         string
	TUISettingsChanged  bool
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
		if gapProvider, ok := g.Agent.(interface {
			InitialSubscribeResult() (sessionID string, fromSeq uint64, result wire.EventsSubscribeResult, ok bool)
		}); ok {
			if sid, fromSeq, res, hasRes := gapProvider.InitialSubscribeResult(); hasRes && res.OldestSeq > fromSeq {
				commands = append(commands, func() tea.Msg {
					return hubWatchSessionResultMsg{
						SessionID: sid,
						FromSeq:   fromSeq,
						Result:    res,
					}
				})
			}
		}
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
	if g.runtime != nil && g.runtime.cancelSubscription != nil {
		g.runtime.cancelSubscription()
		g.runtime.cancelSubscription = nil
	}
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

func (g *GlobalState) Update(msg tea.Msg) SessionUpdate {
	g.normalizeExecutorState()
	effect := SessionUpdate{}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		g.ViewWidth, g.ViewHeight = msg.Width, msg.Height
		g.Initialized = true
		effect.Handled = true
		effect.WindowSize = true
	case activityTickMsg:
		runtime := g.ensureRuntime()
		runtime.activityTickScheduled = false
		effect.Handled = true
		if g.hasReceivingActivity() || g.HubReconnecting {
			effect.ActivityTick = true
			effect.Command = g.ensureActivityTick()
		}
	case spinnerTickMsg:
		runtime := g.ensureRuntime()
		runtime.spinnerTickScheduled = false
		effect.Handled = true
		if g.hasReceivingActivity() {
			effect.SpinnerTick = true
			effect.Command = g.ensureSpinnerTick()
		}
	case terminateResultMsg:
		effect.Handled = true
		if msg.err != nil {
			g.CancelRequested = false
			g.SessionError = fmt.Sprintf("Failed to cancel turn: %v", msg.err)
		}
	case hubSessionStatusMsg:
		effect.Handled = true
		if msg.OwnershipLost {
			g.SessionError = "Conversation session lease ownership lost"
		} else if msg.Error == "hub_disconnected" {
			g.Receiving = false
			g.CancelRequested = false
			if !g.HubReconnecting {
				g.HubDisconnected = true
			}
			if g.HubExternal || HubRemoteHost() != "" {
				g.SessionError = "Connection to remote hub dropped — sessions remain running on the hub"
			} else {
				g.SessionError = "Connection to hub dropped"
			}
		} else if msg.Error != "" {
			g.SessionError = "Conversation autosave failed"
		}
		// The hub generates session titles (pkg/hub summarizer.go); a status
		// notification carrying one keeps the live display's title in sync
		// with the row the daemon just titled.
		if msg.Title != "" && msg.Title != g.SessionTitle {
			g.SessionTitle = msg.Title
		}
		if msg.PauseState != "" {
			g.PauseState = agent.PauseState(msg.PauseState)
			g.PauseBlockers = append([]string(nil), msg.PauseBlockers...)
			if g.PauseState == agent.PauseStatePaused {
				g.freezeTokenRates(time.Now())
			} else {
				effect.Command = g.ensureSpinnerTick()
			}
		}
	case hubSessionStateMsg:
		effect.Handled = true
		state := wire.SessionStateParams(msg)
		if state.SessionID != "" {
			g.setRunningSession(state.SessionID, state.State == wire.SessionStateRunning)
		}
		isCurrent := false
		if state.Role != "" {
			g.SessionRole = state.Role
			if state.SessionID != "" {
				g.SessionID = state.SessionID
			}
			g.SessionState = state.State
			isCurrent = true
		} else if state.SessionID == "" || g.currentSessionID() == "" || state.SessionID == g.currentSessionID() {
			g.SessionState = state.State
			isCurrent = true
		}
		if isCurrent && state.State != "" && state.State != wire.SessionStateRunning && g.Receiving && g.ActiveTurnID == "" {
			g.Receiving = false
		}
	case hubQueueUpdateMsg:
		// The hub broadcasts the full ordered queue plus the pause flag on
		// every mutation (queue_add/edit/remove/reorder/set_paused), so the
		// authoritative state lands here without a list call per open. The
		// view layer refreshes the strip, the busy-state status line, and any
		// open /queue overlay.
		effect.Handled = true
		g.QueuePaused = msg.update.Paused
		g.QueueItems = append([]wire.QueueItemView(nil), msg.update.Items...)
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
	case tuiSettingsLoadMsg:
		effect.Handled = true
		if msg.err != nil {
			slog.Warn("load TUI settings failed", "error", msg.err)
			return effect
		}
		g.applyTUISettings(msg.settings)
		effect.TUISettingsChanged = true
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
			if msg.offer {
				// A failed queue offer (hub-less/unconnected client) is only a
				// user-visible notice: Receiving, the active turn, and the
				// agent send path stay untouched (see offerPromptToQueue).
				g.Conversation.AppendError(msg.err)
				effect.RefreshConversation = true
				return effect
			}
			if msg.command {
				g.Conversation.AppendError(msg.err)
				g.closeModelFetchNotice()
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
		if msg.queued {
			// Concurrent send collision: another Co-Driver started a turn first
			// so the hub diverted our prompt into the instruction queue. Roll
			// back our optimistic local user bubble and show the busy-queued
			// notice; the hub's queue_update populates the queue strip.
			g.ensureConversation()
			if msg.turnID != "" {
				g.Conversation.RemoveItem(transcript.ItemID("user:" + msg.turnID))
				if g.ActiveTurnID == msg.turnID {
					g.ActiveTurnID = ""
					g.Receiving = false
					g.CancelRequested = false
				}
			}
			g.Conversation.AppendNoticeWithTarget(
				"busy: instruction queued; it will be sent when the current turn ends",
				transcript.StateSucceeded,
				transcript.ItemID(""),
			)
			effect.RefreshConversation = true
		}
		effect.Command = g.ensureActivityTick()
	case agentEventMsg:
		effect.Handled = true
		if msg.err != nil {
			errEffect := g.handleAgentStreamError(msg.err)
			errEffect.Handled = true
			return errEffect
		}
		evEffect, needActivityTick, needSpinnerTick := g.handleAgentEvent(msg.event)
		effect = evEffect
		effect.Handled = true
		var cmds []tea.Cmd
		if effect.Command != nil {
			cmds = append(cmds, effect.Command)
		}
		if waitCmd := g.waitForNextEvent(msg.events); waitCmd != nil {
			cmds = append(cmds, waitCmd)
		}
		if needActivityTick {
			if tickCmd := g.ensureActivityTick(); tickCmd != nil {
				cmds = append(cmds, tickCmd)
			}
		}
		if needSpinnerTick {
			if spinCmd := g.ensureSpinnerTick(); spinCmd != nil {
				cmds = append(cmds, spinCmd)
			}
		}
		effect.Command = batchNonNilCmds(cmds...)
	case agentEventBatchMsg:
		effect.Handled = true
		var cmds []tea.Cmd
		needActivityTick := false
		needSpinnerTick := false
		for _, ev := range msg.batch {
			evEffect, actTick, spinTick := g.handleAgentEvent(ev)
			mergeSessionUpdate(&effect, evEffect, &cmds)
			needActivityTick = needActivityTick || actTick
			needSpinnerTick = needSpinnerTick || spinTick
		}
		if msg.closed {
			errEffect := g.handleAgentStreamError(errors.New("agent event stream closed"))
			mergeSessionUpdate(&effect, errEffect, &cmds)
		} else if waitCmd := g.waitForNextEvent(msg.events); waitCmd != nil {
			cmds = append(cmds, waitCmd)
		}
		if needActivityTick {
			if tickCmd := g.ensureActivityTick(); tickCmd != nil {
				cmds = append(cmds, tickCmd)
			}
		}
		if needSpinnerTick {
			if spinCmd := g.ensureSpinnerTick(); spinCmd != nil {
				cmds = append(cmds, spinCmd)
			}
		}
		effect.Command = batchNonNilCmds(cmds...)
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlE {
			g.MouseMode = !g.MouseMode
			effect.Handled = true
			effect.TUISettingsChanged = true
			if data := g.dataClient(); data != nil {
				value := strconv.FormatBool(g.MouseMode)
				effect.Command = saveTUISetting(data, component.SettingKeyMouseMode, value)
			}
		}
	}
	return effect
}

func batchNonNilCmds(cmds ...tea.Cmd) tea.Cmd {
	var nonNil []tea.Cmd
	for _, cmd := range cmds {
		if cmd != nil {
			nonNil = append(nonNil, cmd)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	default:
		return tea.Batch(nonNil...)
	}
}

func mergeSessionUpdate(dst *SessionUpdate, src SessionUpdate, cmds *[]tea.Cmd) {
	if src.RefreshConversation {
		if !dst.RefreshConversation {
			dst.PureStreamDelta = src.PureStreamDelta
		} else {
			dst.PureStreamDelta = dst.PureStreamDelta && src.PureStreamDelta
		}
		dst.RefreshConversation = true
	}
	dst.ClearPromptDraft = dst.ClearPromptDraft || src.ClearPromptDraft
	dst.TUISettingsChanged = dst.TUISettingsChanged || src.TUISettingsChanged
	if src.TokenPeek != "" {
		dst.TokenPeek = src.TokenPeek
	}
	if src.BashUpdated != "" {
		dst.BashUpdated = src.BashUpdated
	}
	if src.Selection != nil {
		dst.Selection = src.Selection
	}
	if src.Command != nil {
		*cmds = append(*cmds, src.Command)
	}
}

func (g *GlobalState) handleAgentStreamError(err error) SessionUpdate {
	var effect SessionUpdate
	failedTurnID := g.ActiveTurnID
	g.Receiving = false
	g.ActiveTurnID = ""
	g.CancelRequested = false
	g.TurnPhase = agent.TurnPhaseFailed
	g.SessionError = "Agent event channel failed"
	g.ensureConversation()
	g.Conversation.AppendErrorForTurn(failedTurnID, err)
	effect.RefreshConversation = true
	g.appendSubmission(&effect, g.submitPendingInitialMessage())
	return effect
}

// handleAgentEvent applies a single agent.Event to GlobalState without
// scheduling waitForNextEvent or tick commands; the caller schedules those
// once per single event or per coalesced agentEventBatchMsg.
func (g *GlobalState) handleAgentEvent(ev *agent.Event) (effect SessionUpdate, needActivityTick bool, needSpinnerTick bool) {
	if ev == nil {
		return effect, false, false
	}
	if ev.Kind == agent.EventKindPause && ev.PauseStatus != nil {
		eventTime := ev.OccurredAt
		if eventTime.IsZero() {
			eventTime = time.Now()
		}
		if ev.SubagentID == "" {
			g.PauseState = ev.PauseStatus.State
			g.PauseBlockers = append([]string(nil), ev.PauseStatus.Blockers...)
			if ev.SpeedStats != nil {
				g.HubSpeedStats = ev.SpeedStats.Clone()
			}
			if g.PauseState == agent.PauseStatePaused {
				g.freezeTokenRates(eventTime)
			}
		} else {
			tab, _ := g.ensureSubagentTab(ev.SubagentID)
			tab.PauseState = ev.PauseStatus.State
			tab.PauseBlockers = append([]string(nil), ev.PauseStatus.Blockers...)
			if ev.SpeedStats != nil {
				tab.HubSpeedStats = ev.SpeedStats.Clone()
			}
			if tab.PauseState == agent.PauseStatePaused {
				tab.RateTracker.FinishGeneration(eventTime)
				if tab.HubSpeedStats != nil {
					tab.HubSpeedStats.LiveTPS = 0
				}
			}
			effect.RefreshConversation = true
		}
		return effect, false, true
	}
	if ev.Kind == agent.EventKindBash && ev.Bash != nil && ev.SubagentID == "" {
		var prevState string
		var prevBackground bool
		if existing := g.BashJobs[ev.Bash.JobID]; existing != nil {
			prevState = existing.State
			prevBackground = existing.Background
		}
		g.applyBashEvent(ev.Bash)
		g.ensureConversation()
		_ = g.Conversation.AppendEvent(ev)
		if job := g.BashJobs[ev.Bash.JobID]; job != nil && (job.Background || prevBackground) && prevState == "running" && job.State != "" && job.State != "running" {
			g.emitBackgroundBashCompletionNotice(job)
		}
		effect.BashUpdated = ev.Bash.JobID
		effect.RefreshConversation = true
		return effect, true, false
	}
	if ev.Kind == agent.EventKindSubagent && ev.Subagent != nil {
		if subagent := ev.Subagent; subagent.SubagentID != "" {
			tab, _ := g.ensureSubagentTab(subagent.SubagentID)
			prevStatus := tab.Status
			prevBackground := tab.Background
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
			tab.Background = subagent.Background
			if !prevBackground && tab.Background && strings.HasPrefix(g.RateTracker.ActiveGenID(), "sub:"+tab.ID+":") {
				g.RateTracker.FinishGeneration(ev.OccurredAt)
			}
			if subagent.Setup != nil {
				setupCopy := *subagent.Setup
				if setupCopy.SessionID == "" {
					setupCopy.SessionID = subagent.SubagentID
				}
				tab.Setup = &setupCopy
				if tab.Conversation != nil {
					tab.Conversation.EnsureSubagentSetup(&setupCopy)
				}
				effect.RefreshConversation = true
			}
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
			if (tab.Background || prevBackground) && isSubagentActive(prevStatus) && isSubagentFinished(tab.Status) {
				if g.emitBackgroundSubagentCompletionNotice(tab) {
					effect.RefreshConversation = true
				}
			} else if prevStatus != tab.Status {
				effect.RefreshConversation = true
			}
		}
		return effect, true, false
	}
	if ev.SubagentID != "" {
		tab, _ := g.ensureSubagentTab(ev.SubagentID)
		if tab.ParentID == "" && ev.ParentActorID != uuid.Nil {
			tab.ParentID = ev.ParentActorID.String()
		}
		applyTurnPhaseProgress(&tab.TurnState, ev)
		streamingToken := (ev.Phase == agent.TurnPhaseStreamingText || ev.Phase == agent.TurnPhaseStreamingReasoning || ev.Phase == agent.TurnPhaseStreamingToolCall) && ev.Content != ""
		eventTime := ev.OccurredAt
		if eventTime.IsZero() {
			eventTime = time.Now()
		}
		isFgPrimary := g.isForegroundDescendantOf(tab, "")
		if streamingToken {
			tab.LatestToken = ev.Content
			tab.RateTracker.RecordChunk(ev.GenerationID, ev.Content, eventTime)
			if isFgPrimary {
				g.RateTracker.RecordChunk("sub:"+tab.ID+":"+ev.GenerationID, ev.Content, eventTime)
			}
		} else if isTokenRateFinishEvent(ev) {
			tab.RateTracker.FinishGeneration(eventTime)
			if isFgPrimary {
				g.RateTracker.FinishGeneration(eventTime)
			}
		}
		if ev.SpeedStats != nil {
			tab.HubSpeedStats = ev.SpeedStats.Clone()
			if isFgPrimary {
				if g.HubSpeedStats == nil {
					g.HubSpeedStats = ev.SpeedStats.Clone()
				} else {
					g.HubSpeedStats.LiveTPS = ev.SpeedStats.LiveTPS
					if g.HubSpeedStats.AvgTPS == 0 {
						g.HubSpeedStats.LastTPS = ev.SpeedStats.LastTPS
						g.HubSpeedStats.AvgTPS = ev.SpeedStats.AvgTPS
						g.HubSpeedStats.Generations = ev.SpeedStats.Generations
						g.HubSpeedStats.StreamingSeconds = ev.SpeedStats.StreamingSeconds
					}
				}
			}
		} else if ev.End {
			if tab.HubSpeedStats != nil {
				tab.HubSpeedStats.LiveTPS = 0
			}
			if isFgPrimary && g.HubSpeedStats != nil {
				g.HubSpeedStats.LiveTPS = 0
			}
		}
		if ev.Phase != agent.TurnPhaseNoRecentActivity && ev.Phase != agent.TurnPhaseCheckingProvider && ev.Phase != agent.TurnPhaseProviderReachable && ev.Phase != agent.TurnPhaseProviderUnavailable {
			tab.LastActivity = g.now()
		}
		switch ev.Phase {
		case agent.TurnPhaseProviderReachable:
			tab.ProviderReachableAt = g.now()
		case agent.TurnPhaseNoRecentActivity, agent.TurnPhaseCheckingProvider, agent.TurnPhaseProviderUnavailable:
		default:
			tab.ProviderReachableAt = time.Time{}
		}
		switch ev.Phase {
		case agent.TurnPhaseCompleted, agent.TurnPhaseFailed, agent.TurnPhaseCanceled:
			tab.Receiving = false
			tab.ProviderReachableAt = time.Time{}
			tab.ToolCallBytes = 0
		default:
			tab.Receiving = true
		}
		if err := tab.Conversation.AppendEvent(ev); err != nil {
			tab.Conversation.AppendErrorForTurn(ev.TurnID, err)
		}
		if g.ActiveTabID == tab.ID {
			effect.RefreshConversation = true
			if streamingToken {
				effect.TokenPeek = ev.Content
			}
		} else if streamingToken && g.isForegroundDescendantOf(tab, g.ActiveTabID) {
			effect.TokenPeek = ev.Content
			if g.ActiveTabID == "" {
				g.LatestToken = ev.Content
			} else if activeTab := g.findSubagentTab(g.ActiveTabID); activeTab != nil {
				activeTab.LatestToken = ev.Content
			}
		}
		return effect, true, false
	}
	if ev.Kind == agent.EventKindUserPrompt {
		if strings.TrimSpace(ev.Content) == "" {
			return effect, false, false
		}
		g.ensureConversation()
		itemID := ""
		if ev.TurnID != "" {
			itemID = "user:" + ev.TurnID
		}
		alreadyExists := false
		if itemID != "" {
			items := g.Conversation.Snapshot().Items
			for idx, existing := range items {
				if string(existing.ID) == itemID {
					if idx == len(items)-1 {
						alreadyExists = true
					} else {
						// An optimistic local bubble landed before another
						// turn's events arrived; remove the stale position so
						// it re-appends at the tail in canonical journal order.
						g.Conversation.RemoveItem(transcript.ItemID(itemID))
					}
					break
				}
			}
		}
		if !alreadyExists {
			modelID := g.ModelID
			providerName := g.ProviderName
			if ev.ModelState != nil {
				if ev.ModelState.ModelID != "" {
					modelID = ev.ModelState.ModelID
				}
				if ev.ModelState.ProviderName != "" {
					providerName = ev.ModelState.ProviderName
				}
			}
			if itemID == "" {
				itemID = "user:" + uuid.NewString()
			}
			if err := g.Conversation.AppendUserMessageForTurnWithAuthor(itemID, ev.TurnID, ev.Content, modelID, providerName, ev.AuthorID, ev.AuthorName); err != nil {
				g.Conversation.AppendError(err)
			}
			effect.RefreshConversation = true
		}
		if !g.Receiving || (ev.TurnID != "" && g.ActiveTurnID != ev.TurnID) {
			g.Receiving = true
			g.ActiveTurnID = ev.TurnID
			g.CancelRequested = false
			g.TurnPhase = agent.TurnPhaseConnecting
			g.LastActivity = g.now()
		}
		return effect, true, true
	}
	startedRemoteTurn := false
	if ev.SubagentID == "" && (ev.Kind == "" || ev.Kind == agent.EventKindTurn) {
		if ev.Seq > 0 {
			runtime := g.ensureRuntime()
			if ev.Seq > runtime.lastTurnEventSeq {
				runtime.lastTurnEventSeq = ev.Seq
			}
		}
		if !ev.End && !g.Receiving {
			g.Receiving = true
			g.ActiveTurnID = ev.TurnID
			g.CancelRequested = false
			startedRemoteTurn = true
		}
	}
	if ev.Kind == agent.EventKindCommand {
		g.handleCommandEvent(ev.Command)
		effect.RefreshConversation = true
		return effect, true, false
	}
	if ev.Kind == agent.EventKindSelection && ev.Selection != nil {
		selection := *ev.Selection
		if selection.Name == agent.CommandModel {
			// The selection popup is the outcome of /models; the pending
			// fetch line closes without a result.
			g.closeModelFetchNotice()
		}
		effect.Selection = &selection
		return effect, false, false
	}
	if ev.Kind == agent.EventKindModelState && ev.ModelState != nil {
		g.ProviderName = ev.ModelState.ProviderName
		g.ModelID = ev.ModelState.ModelID
		return effect, false, false
	}
	if ev.Kind == agent.EventKindAgentState && ev.AgentState != nil {
		g.AgentName = ev.AgentState.Name
		g.AgentDescription = ev.AgentState.Description
		return effect, false, false
	}
	if ev.Kind == agent.EventKindSandboxStatus && ev.SandboxStatus != nil {
		g.ensureConversation()
		if err := g.Conversation.AppendEvent(ev); err != nil {
			g.Conversation.AppendError(err)
		}
		runtime := g.ensureRuntime()
		if ev.Seq > runtime.lastSandboxEventSeq {
			runtime.lastSandboxEventSeq = ev.Seq
		}
		if ev.SandboxStatus.State == agent.SandboxStateRunning {
			runtime.sandboxInitiating = true
			runtime.sandboxInitID = ev.SandboxStatus.ID
		} else if runtime.sandboxInitID == "" || runtime.sandboxInitID == ev.SandboxStatus.ID {
			runtime.sandboxInitiating = false
			runtime.sandboxInitID = ""
		}
		effect.RefreshConversation = true
		return effect, ev.SandboxStatus.State == agent.SandboxStateRunning, false
	}
	if ev.Kind == agent.EventKindExecutorState && ev.ExecutorState != nil {
		g.ExecutorID = ev.ExecutorState.ID
		g.ExecutorLabel = ev.ExecutorState.Label
		g.normalizeExecutorState()
		if ev.Content != "" {
			g.ensureConversation()
			if err := g.Conversation.AppendEvent(ev); err != nil {
				g.Conversation.AppendError(err)
			}
			effect.RefreshConversation = true
		}
		if g.ActiveTabID != "" && g.ActiveSubagentTab() == nil {
			g.ActiveTabID = ""
			effect.RefreshConversation = true
		}
		return effect, false, false
	}
	if ev.Kind != "" && ev.Kind != agent.EventKindTurn {
		return effect, false, false
	}
	g.ensureConversation()
	activeEvent := g.ActiveTurnID == "" || ev.TurnID == "" || ev.TurnID == g.ActiveTurnID
	if activeEvent {
		applyTurnPhaseProgress(&g.TurnState, ev)
		eventTime := ev.OccurredAt
		if eventTime.IsZero() {
			eventTime = time.Now()
		}
		if (ev.Phase == agent.TurnPhaseStreamingText || ev.Phase == agent.TurnPhaseStreamingReasoning || ev.Phase == agent.TurnPhaseStreamingToolCall) && ev.Content != "" {
			g.LatestToken = ev.Content
			effect.TokenPeek = ev.Content
			g.RateTracker.RecordChunk(ev.GenerationID, ev.Content, eventTime)
		} else if isTokenRateFinishEvent(ev) {
			g.RateTracker.FinishGeneration(eventTime)
		}
		if ev.SpeedStats != nil {
			g.HubSpeedStats = ev.SpeedStats.Clone()
		} else if ev.End && g.HubSpeedStats != nil {
			g.HubSpeedStats.LiveTPS = 0
		}
		if ev.Phase != agent.TurnPhaseNoRecentActivity && ev.Phase != agent.TurnPhaseCheckingProvider && ev.Phase != agent.TurnPhaseProviderReachable && ev.Phase != agent.TurnPhaseProviderUnavailable {
			g.LastActivity = g.now()
		}
		switch ev.Phase {
		case agent.TurnPhaseProviderReachable:
			g.ProviderReachableAt = g.now()
		case agent.TurnPhaseNoRecentActivity, agent.TurnPhaseCheckingProvider, agent.TurnPhaseProviderUnavailable:
		default:
			g.ProviderReachableAt = time.Time{}
		}
		if ev.End {
			g.Receiving = false
			g.CancelRequested = false
			g.ProviderReachableAt = time.Time{}
			g.ToolCallBytes = 0
			g.clearSessionErrorIfRecoverable()
		}
	}
	isPureContentDelta := !ev.End &&
		ev.ToolCall == nil &&
		(ev.Phase == agent.TurnPhaseStreamingText || ev.Phase == agent.TurnPhaseStreamingReasoning)
	prevItemCount := 0
	if isPureContentDelta && g.Conversation != nil && g.Conversation.Transcript != nil {
		prevItemCount = g.Conversation.Transcript.ItemCount()
	}
	appendErr := g.Conversation.AppendEvent(ev)
	if appendErr != nil {
		g.Conversation.AppendErrorForTurn(ev.TurnID, appendErr)
	}
	if ev.End && g.ActiveTurnID != "" && (g.ActiveTurnID == ev.TurnID || ev.TurnID == "") {
		g.ActiveTurnID = ""
	}
	// Pure tool-call argument byte deltas only update ToolCallBytes / LatestToken /
	// SpeedStats; they do not modify the transcript, so skip RefreshConversation.
	isPureToolCallDelta := ev.Phase == agent.TurnPhaseStreamingToolCall &&
		ev.Type == agent.EventTypeToolCallRequest &&
		ev.ToolCall == nil &&
		!ev.End
	if appendErr != nil || !isPureToolCallDelta {
		effect.RefreshConversation = true
		if appendErr == nil && isPureContentDelta && g.Conversation != nil && g.Conversation.Transcript != nil &&
			g.Conversation.Transcript.ItemCount() == prevItemCount {
			effect.PureStreamDelta = true
		}
	}
	if ev.End && activeEvent && !g.Receiving {
		g.appendSubmission(&effect, g.submitPendingInitialMessage())
	}
	return effect, true, startedRemoteTurn
}

func (g *GlobalState) requestCancellation() tea.Cmd {
	if !g.Receiving || g.CancelRequested {
		return nil
	}
	g.CancelRequested = true
	if g.Agent == nil {
		return nil
	}
	if asyncTerm, ok := g.Agent.(interface{ TerminateWithError() error }); ok {
		return func() tea.Msg {
			return terminateResultMsg{err: asyncTerm.TerminateWithError()}
		}
	}
	g.Agent.Terminate()
	return nil
}

func (g *GlobalState) submitPrompt(content string, clearPromptDraft bool) promptSubmission {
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
		submission := promptSubmission{
			Command:          sendAgentRequest(g.Agent, &agent.Request{Kind: agent.RequestKindCommand, ID: uuid.NewString(), Command: parsed.Command}),
			ClearPromptDraft: clearPromptDraft,
			Attempted:        true,
		}
		if parsed.Command.Name == agent.CommandModel {
			// Model discovery can take a moment; show a transient status line
			// instead of leaving the transcript silent until the selection
			// popup arrives.
			g.startModelFetchNotice()
			submission.Refresh = true
		}
		return submission
	}
	// Plan §6: a prompt typed while the conversation is busy is offered to
	// the instruction queue instead of being silently dropped (the hub
	// enforces the busy check itself; this is the TUI-side offer so the
	// typed text always lands somewhere). The queue_update notification
	// carries the item to every client; this local notice is the immediate
	// user-visible confirmation in the transcript.
	if g.Receiving {
		g.ensureConversation()
		if g.Conversation.AppendNoticeWithTarget(
			"busy: instruction queued; it will be sent when the current turn ends",
			transcript.StateSucceeded,
			transcript.ItemID(""),
		) == "" {
			g.Conversation.AppendError(errors.New("queue offer failed: conversation not available"))
		}
		submission := promptSubmission{
			ClearPromptDraft: clearPromptDraft,
			Attempted:        true,
			Refresh:          true,
		}
		// The history entry is recorded only once the hub has accepted the
		// offer, mirroring the accepted-prompt path: a failed offer (e.g. a
		// hub-less client) must not pollute the prompt history.
		offer := offerPromptToQueue(g.Agent, parsed.Text)
		if data := g.dataClient(); data != nil {
			submission.Command = func() tea.Msg {
				result := offer()
				if sendResult, ok := result.(agentSendResultMsg); ok && sendResult.err == nil {
					prompt, err := data.RecordPromptEntry(content)
					return promptHistoryRecordMsg{prompt: prompt, err: err}
				}
				return result
			}
		} else {
			submission.Command = offer
		}
		return submission
	}
	if g.Receiving || g.isSandboxInitiating() {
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
	authorID, authorName := "", ""
	if g.CurrentUser != nil {
		authorID = g.CurrentUser.UserID
		authorName = g.CurrentUser.DisplayName
	}
	if err := g.Conversation.AppendUserMessageForTurnWithAuthor("user:"+turnID, turnID, parsed.Text, g.ModelID, g.ProviderName, authorID, authorName); err != nil {
		g.Conversation.AppendError(err)
		return promptSubmission{Attempted: true, Refresh: true}
	}
	if runtime.titleEligible && !runtime.titleResolved {
		g.setSessionTitle(fallbackSessionTitle(parsed.Text))
	}

	g.ActiveTurnID = turnID
	g.Receiving = true
	g.CancelRequested = false
	g.TurnPhase = agent.TurnPhaseConnecting
	g.LastActivity = time.Now()
	g.ProviderReachableAt = time.Time{}
	g.ToolCallBytes = 0
	g.clearSessionErrorIfRecoverable()
	g.LatestToken = ""
	if clearPromptDraft {
		g.PromptDraft = ""
		g.PromptCursorLine = 0
		g.PromptCursorCol = 0
		g.clearSessionDraft(g.currentSessionID())
	}
	command := sendAgentRequest(g.Agent, &agent.Request{Content: parsed.Text, TurnID: turnID})
	if data := g.dataClient(); data != nil {
		command = tea.Batch(command, recordPrompt(data, content))
	}
	return promptSubmission{Command: command, Refresh: true, ClearPromptDraft: clearPromptDraft, Attempted: true}
}

func (g *GlobalState) clearSessionErrorIfRecoverable() {
	if g.SessionError != "Conversation autosave failed" && g.SessionError != "Conversation session lease renewal failed" {
		g.SessionError = ""
	}
}

func (g *GlobalState) submitPendingInitialMessage() promptSubmission {
	runtime := g.ensureRuntime()
	if runtime.initialMessageConsumed || !runtime.hasPendingInitialMessage || g.Receiving {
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
	if len(prompt) > 80 {
		return prompt[:80]
	}
	return prompt
}

func (g *GlobalState) setSessionTitle(title string) {
	g.SessionTitle = title
	runtime := g.ensureRuntime()
	runtime.titleResolved = true
	runtime.titleEligible = false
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

// ensureActivityTick arms the turn clocks: a 1 Hz activity tick that refreshes
// the elapsed-time status and a faster spinner tick that animates spinners at
// their own frame rate. Each clock re-arms independently while receiving
// activity, and either may already be pending.
func (g *GlobalState) ensureActivityTick() tea.Cmd {
	receiving := g.hasReceivingActivity()
	if !receiving && !g.HubReconnecting {
		return nil
	}
	runtime := g.ensureRuntime()
	var cmds []tea.Cmd
	if !runtime.activityTickScheduled {
		runtime.activityTickScheduled = true
		cmds = append(cmds, activityTick())
	}
	if receiving && !runtime.spinnerTickScheduled {
		runtime.spinnerTickScheduled = true
		cmds = append(cmds, spinnerTick())
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

func (g *GlobalState) ensureSpinnerTick() tea.Cmd {
	if !g.hasReceivingActivity() {
		return nil
	}
	runtime := g.ensureRuntime()
	if runtime.spinnerTickScheduled {
		return nil
	}
	runtime.spinnerTickScheduled = true
	return spinnerTick()
}

func (g *GlobalState) hasReceivingActivity() bool {
	if g.PauseState == agent.PauseStatePausing {
		return true
	}
	if g.PauseState == agent.PauseStatePaused {
		for _, tab := range g.Subagents {
			if tab != nil && tab.Receiving && tab.PauseState != "" && tab.PauseState != agent.PauseStatePaused {
				return true
			}
		}
		return false
	}
	if g.Receiving || g.isSandboxInitiating() || g.runningBackgroundBashCount() > 0 {
		return true
	}
	for _, tab := range g.Subagents {
		if tab != nil && tab.Receiving && tab.PauseState != agent.PauseStatePaused {
			return true
		}
	}
	return false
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
	if command.Name == agent.CommandModel {
		g.closeModelFetchNotice()
		g.ensureConversation()
		if g.Conversation.ApplyModelCommandNotice(command) {
			return
		}
	}
	switch command.Status {
	case agent.CommandStatusRejected, agent.CommandStatusFailed:
		g.ensureConversation()
		g.Conversation.AppendError(errors.New(command.Message))
	case agent.CommandStatusAccepted, agent.CommandStatusPending, agent.CommandStatusSucceeded, agent.CommandStatusCanceled, agent.CommandStatusSuperseded:
		if command.SelectionAbandoned() {
			return
		}
		if command.Message != "" {
			g.ensureConversation()
			if err := g.Conversation.AppendEvent(&agent.Event{Type: agent.EventTypeOperation, Content: command.Message, End: !g.Receiving}); err != nil {
				g.Conversation.AppendError(err)
			}
		}
	}
}

// startModelFetchNotice opens the stateful transcript line shown while the
// agent resolves models for /models. A second /models while one is pending
// reuses the open notice.
func (g *GlobalState) startModelFetchNotice() {
	if g.modelFetchNoticeID != "" {
		return
	}
	g.ensureConversation()
	g.modelFetchNoticeID = g.Conversation.StartStatefulNotice("Fetching models...")
}

// closeModelFetchNotice closes the pending model-fetch notice without a
// result: the selection popup — or the error line the caller already appended
// — is the outcome of /models, so the fetch line leaves no trace.
func (g *GlobalState) closeModelFetchNotice() {
	if g.modelFetchNoticeID == "" {
		return
	}
	g.Conversation.CloseStatefulNotice(g.modelFetchNoticeID)
	g.modelFetchNoticeID = ""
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

func applyTurnPhaseProgress(state *TurnState, event *agent.Event) {
	if state == nil || event == nil {
		return
	}
	prevPhase := state.TurnPhase
	prevDetail := state.TurnDetail
	state.TurnPhase = event.Phase
	if event.Phase == agent.TurnPhaseStreamingToolCall {
		if prevPhase != agent.TurnPhaseStreamingToolCall {
			state.ToolCallBytes = 0
		}
		if event.Detail != "" {
			if prevPhase == agent.TurnPhaseStreamingToolCall && prevDetail != "" && !strings.HasPrefix(event.Detail, prevDetail) {
				state.ToolCallBytes = 0
			}
			state.TurnDetail = event.Detail
		} else if prevPhase != agent.TurnPhaseStreamingToolCall {
			state.TurnDetail = ""
		}
		state.ToolCallBytes += len(event.Content)
		return
	}
	state.TurnDetail = event.Detail
	state.ToolCallBytes = 0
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
