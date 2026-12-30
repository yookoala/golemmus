package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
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

	// AgentName and AgentDescription identify the active agent profile.
	AgentName        string
	AgentDescription string

	// ExecutorID and ExecutorLabel identify the active workspace execution environment.
	ExecutorID    string
	ExecutorLabel string

	// Data is the TUI's single data seam for persistent session data such as
	// prompt history and TUI settings: *db.DB on sim harness runs,
	// RemoteAgentClient on hub runs.
	Data DataClient

	// InitialMessage is the startup prompt, dispatched at most once by the session.
	InitialMessage string

	// SessionTitle is the TUI-level title shown for the active conversation.
	SessionTitle  string
	PauseState    agent.PauseState
	PauseBlockers []string

	// MouseMode indicates whether the TUI has enabled terminal mouse tracking.
	MouseMode bool

	// EnterKeyMode controls whether Enter submits the prompt or inserts a newline.
	EnterKeyMode component.EnterKeyMode

	// ReasoningCollapsed controls the default presentation of reasoning output.
	ReasoningCollapsed bool

	// TokenPeekVisible indicates whether views should present latest-token activity.
	TokenPeekVisible bool

	// HubMode tracks the local hub lifecycle mode ("semi-persistent", "persistent", or "ephemeral").
	// Empty defaults to "semi-persistent".
	HubMode string

	// HubExternal reports whether the client is connected to an explicit external
	// --hub daemon (which is never shut down when the client exits).
	HubExternal bool

	// HubReconnecting, HubDisconnected, HubReconnectAttempt, and
	// HubReconnectStartedAt track automatic remote-hub reconnect progress so
	// views show non-destructive status while preserving the active session
	// identity and InputBox draft.
	HubReconnecting       bool
	HubDisconnected       bool
	HubReconnectAttempt   int
	HubReconnectStartedAt time.Time

	// SaveHubMode persists hub.mode changes toggled in /settings.
	SaveHubMode func(mode string) error

	// ProviderName is the provider currently reported by the agent.
	ProviderName string

	// ModelID is the model currently reported by the agent.
	ModelID string

	// PromptDraft is the unsent text to restore when rebuilding the prompt view.
	PromptDraft      string
	PromptCursorLine int
	PromptCursorCol  int

	// SessionDrafts holds in-memory unsent drafts keyed by SessionID, backed
	// optionally by DraftStore for persistence across TUI restarts.
	SessionDrafts map[string]SessionDraft
	DraftStore    DraftStore
	draftsLoaded  bool

	// SessionError describes the latest session-level failure shown by views.
	SessionError string

	// ForceQuitPromptVisible/Reason/SelectedYes drive the interactive
	// [ Yes ] / [ No ] force-quit confirmation bar whenever a blocker holds exit.
	ForceQuitPromptVisible bool
	ForceQuitPromptReason  string
	ForceQuitSelectedYes   bool

	// SessionID is the hub conversation session ID currently viewed (seeded on
	// attach/create and hub session_state notifications carrying a role).
	SessionID string

	// CurrentUser is the authenticated Principal returned by the hub (nil in
	// non-hub/simulation mode).
	CurrentUser *wire.Principal

	// SessionParticipants is the live roster of users attached to the current
	// session, updated from attach results and hub session_presence events.
	SessionParticipants []wire.SessionParticipant

	// SessionRole reports the hub role ("controller" or "viewer") this
	// connection holds on the session it currently views; SessionState is
	// the public session state ("running", "attached", or "idle") the hub's
	// session_state notification most recently reported for it;
	// SessionDirectory is the working directory of the currently attached
	// conversation session.
	SessionRole      string
	SessionState     string
	SessionDirectory string

	// RunningSessions tracks hub-known running session IDs (including sessions
	// left running in the background after switching away) so quit confirmation
	// stays accurate even when the currently viewed session is idle.
	RunningSessions map[string]bool

	// tailPaging carries the `[`/`]` transcript_tail paging state of the
	// session currently viewed (nil until an attach or restore seeds it).
	tailPaging *tailPagingState

	// LatestToken is the most recent nonempty streaming chunk for view status displays.
	LatestToken string

	// RateTracker tracks active streaming token generation speed (tok/s) for the conversation.
	RateTracker TokenRateTracker
	// HubSpeedStats holds the latest hub-computed token speed stats when connected to a hub.
	HubSpeedStats *agent.SpeedStats
	// nowFunc overrides time.Now() for deterministic local-clock testing.
	nowFunc func() time.Time

	// Queue state is the authoritative view of the session's instruction queue
	// (decision 012), refreshed by every hub queue_update notification. The
	// queue strip under the input box and the "queue: N (paused)" busy-state
	// status line render from it; a client without a hub surface keeps it
	// empty (no strip, no status).
	QueuePaused bool
	QueueItems  []wire.QueueItemView

	// Conversation stores transcript data and event-assembly state across views.
	Conversation *component.ConversationModel

	// modelFetchNoticeID tracks the stateful transcript notice shown while a
	// /models discovery is pending. It is removed without a result once the
	// selection resolves or the fetch fails; errors surface as normal error
	// lines instead.
	modelFetchNoticeID transcript.ItemID

	// TurnState contains progress data for the currently active agent turn.
	TurnState

	// PromptHistoryState contains persisted prompts and protects against stale loads.
	PromptHistoryState

	// Subagents contains child-agent tabs in the order they were first observed.
	Subagents []*SubagentTabState

	// ActiveTabID is empty for the primary conversation and otherwise identifies a subagent tab.
	ActiveTabID string

	// BashJobs tracks live and recently finished bash jobs keyed by JobID.
	BashJobs        map[string]*BashJobViewState
	BashJobByCallID map[string]string

	// InAltScreenOverlay tracks whether an alt-screen heavy overlay
	// (SessionBrowser, ExecutorsPopup, or RewindPicker) is currently active so
	// nested transitions (e.g. RewindPicker -> Focus Mode preview -> back)
	// never double-exit or drop alt-screen prematurely.
	InAltScreenOverlay bool

	// emittedBgNotices deduplicates background completion notices by key
	// ("bash:<jobID>" or "subagent:<subagentID>").
	emittedBgNotices map[string]bool

	// FlushedBlockKeys tracks finalized scrollback block keys already emitted
	// via tea.Println to the terminal's native main buffer.
	FlushedBlockKeys map[string]bool

	// HasFlushedBlock and LastFlushedBlockExpanded track blank-line spacing
	// between finalized scrollback blocks emitted to the main buffer.
	HasFlushedBlock          bool
	LastFlushedBlockExpanded bool

	// WelcomeBannerPrinted records whether the per-session Go Lemmus mascot
	// welcome banner has already been emitted to the main buffer for the
	// current session. Reset on session switch / rewind / clear.
	WelcomeBannerPrinted bool

	// PendingMainBufferClear records that a main-buffer clear + full re-render
	// is queued (e.g. triggered while in an alt-screen overlay) and must run
	// upon returning to the main buffer.
	PendingMainBufferClear bool

	// runtime tracks session-only subscriptions and one-time command scheduling.
	runtime *sessionRuntime
}

// BashJobViewState tracks a bash job's live status and streamed output chunks for TUI rendering.
type BashJobViewState struct {
	JobID       string
	CallID      string
	Command     string
	Description string
	Background  bool
	State       string
	ExitCode    *int
	Error       string
	StartedAt   time.Time
	FinishedAt  *time.Time
	Truncated   bool
	Chunks      []component.BashModalChunk
}

func (g *GlobalState) applyBashEvent(ev *agent.BashEvent) {
	if ev == nil || ev.JobID == "" {
		return
	}
	if g.BashJobs == nil {
		g.BashJobs = make(map[string]*BashJobViewState)
	}
	if g.BashJobByCallID == nil {
		g.BashJobByCallID = make(map[string]string)
	}
	job := g.BashJobs[ev.JobID]
	if job == nil {
		job = &BashJobViewState{JobID: ev.JobID}
		g.BashJobs[ev.JobID] = job
	}
	if ev.CallID != "" {
		job.CallID = ev.CallID
		g.BashJobByCallID[ev.CallID] = ev.JobID
	}
	if ev.Command != "" {
		job.Command = ev.Command
	}
	if ev.Description != "" {
		job.Description = ev.Description
	}
	if ev.Background {
		job.Background = true
	}
	if ev.State != "" {
		job.State = ev.State
	}
	if ev.ExitCode != nil {
		code := *ev.ExitCode
		job.ExitCode = &code
	}
	if ev.Error != "" {
		job.Error = ev.Error
	}
	if !ev.StartedAt.IsZero() {
		job.StartedAt = ev.StartedAt
	}
	if ev.FinishedAt != nil {
		ft := *ev.FinishedAt
		job.FinishedAt = &ft
	}
	if ev.Truncated {
		job.Truncated = true
	}
	if ev.Reset {
		job.Chunks = nil
	}
	for _, c := range ev.Chunks {
		job.Chunks = append(job.Chunks, component.BashModalChunk{Stream: c.Stream, Data: c.Data})
	}
}

func (g *GlobalState) bashWidgetStatuses() map[string]component.BashWidgetStatus {
	if len(g.BashJobs) == 0 {
		return nil
	}
	out := make(map[string]component.BashWidgetStatus, len(g.BashJobs))
	for _, job := range g.BashJobs {
		if job == nil || job.CallID == "" {
			continue
		}
		st := component.BashWidgetStatus{
			JobID:      job.JobID,
			State:      job.State,
			Background: job.Background,
			PauseState: g.PauseState,
		}
		if job.ExitCode != nil {
			code := *job.ExitCode
			st.ExitCode = &code
		}
		out[job.CallID] = st
	}
	return out
}

func (g *GlobalState) runningBackgroundBashCount() int {
	count := 0
	for _, job := range g.BashJobs {
		if job != nil && job.Background && job.State == "running" {
			count++
		}
	}
	return count
}

func (g *GlobalState) visibleBackgroundBashJobs() []*BashJobViewState {
	if len(g.BashJobs) == 0 {
		return nil
	}
	jobs := make([]*BashJobViewState, 0, len(g.BashJobs))
	for _, job := range g.BashJobs {
		if job != nil && job.Background {
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(i, j int) bool {
		if !jobs[i].StartedAt.Equal(jobs[j].StartedAt) {
			return jobs[i].StartedAt.Before(jobs[j].StartedAt)
		}
		return jobs[i].JobID < jobs[j].JobID
	})
	return jobs
}

func (g *GlobalState) subagentWidgetInfos() map[string]component.SubagentWidgetInfo {
	if len(g.Subagents) == 0 {
		return nil
	}
	out := make(map[string]component.SubagentWidgetInfo, len(g.Subagents))
	for _, tab := range g.Subagents {
		if tab == nil || tab.ID == "" {
			continue
		}
		tabPause := tab.PauseState
		if tabPause == "" {
			tabPause = g.PauseState
		}
		info := component.SubagentWidgetInfo{
			SubagentID: tab.ID,
			Status:     string(tab.Status),
			Background: tab.Background,
			PauseState: tabPause,
		}
		if tab.Setup != nil {
			info.Setup = &transcript.SubagentSetupInfo{
				SessionID:          tab.Setup.SessionID,
				ProfileName:        tab.Setup.ProfileName,
				ProfileDescription: tab.Setup.ProfileDescription,
				TaskDescription:    tab.Setup.TaskDescription,
				Prompt:             tab.Setup.Prompt,
				ProviderKey:        tab.Setup.ProviderKey,
				ProviderName:       tab.Setup.ProviderName,
				ModelID:            tab.Setup.ModelID,
				ContextSize:        tab.Setup.ContextSize,
				AllowedTools:       append([]string(nil), tab.Setup.AllowedTools...),
				Permissions:        append([]string(nil), tab.Setup.Permissions...),
				Background:         tab.Setup.Background,
				ExecutorID:         tab.Setup.ExecutorID,
			}
			if info.Setup.SessionID == "" {
				info.Setup.SessionID = tab.ID
			}
		}
		if tab.Conversation != nil && tab.Conversation.Transcript != nil {
			items := tab.Conversation.Transcript.Snapshot().Items
			for i := len(items) - 1; i >= 0; i-- {
				if items[i].Kind == transcript.KindAssistantText && strings.TrimSpace(items[i].Text) != "" {
					info.FinalMessage = items[i].Text
					break
				}
			}
		}
		if info.FinalMessage == "" && tab.Error != "" {
			info.FinalMessage = tab.Error
		}
		out[tab.ID] = info
	}
	return out
}

func (g *GlobalState) bashLiveDataMap(canTerminate bool) map[string]component.BashModalData {
	if len(g.BashJobs) == 0 {
		return nil
	}
	out := make(map[string]component.BashModalData, len(g.BashJobs))
	for _, job := range g.BashJobs {
		if job == nil || job.CallID == "" {
			continue
		}
		if data := g.bashModalDataFor(job.JobID, job.CallID, canTerminate); data != nil {
			out[job.CallID] = *data
		}
	}
	return out
}

func (g *GlobalState) bashModalDataFor(jobID, callID string, canTerminate bool) *component.BashModalData {
	var job *BashJobViewState
	if jobID != "" && g.BashJobs != nil {
		job = g.BashJobs[jobID]
	}
	if job == nil && callID != "" && g.BashJobByCallID != nil && g.BashJobs != nil {
		if mapped := g.BashJobByCallID[callID]; mapped != "" {
			job = g.BashJobs[mapped]
		}
	}
	if job == nil {
		return nil
	}
	data := &component.BashModalData{
		JobID:        job.JobID,
		CallID:       job.CallID,
		Command:      job.Command,
		Description:  job.Description,
		State:        job.State,
		Background:   job.Background,
		Error:        job.Error,
		StartedAt:    job.StartedAt,
		Truncated:    job.Truncated,
		CanTerminate: canTerminate,
	}
	if job.ExitCode != nil {
		code := *job.ExitCode
		data.ExitCode = &code
	}
	if job.FinishedAt != nil {
		ft := *job.FinishedAt
		data.FinishedAt = &ft
	}
	if len(job.Chunks) > 0 {
		data.Chunks = make([]component.BashModalChunk, len(job.Chunks))
		copy(data.Chunks, job.Chunks)
	}
	return data
}

// SubagentTabState stores a child agent's transcript and turn activity separately
// from the primary conversation.
type SubagentTabState struct {
	ID           string
	ParentID     string
	ExecutorID   string
	Name         string
	ProviderName string
	ModelID      string
	Status       agent.SubagentStatus
	Background   bool
	PauseState   agent.PauseState
	PauseBlockers []string
	Setup        *agent.SubagentSetup
	Dismissed        bool
	TranscriptLoaded bool
	Error            string
	LatestToken   string
	RateTracker   TokenRateTracker
	HubSpeedStats *agent.SpeedStats
	Conversation  *component.ConversationModel
	TurnState
}

// now returns the local machine's current time (or nowFunc in tests).
func (g *GlobalState) now() time.Time {
	if g != nil && g.nowFunc != nil {
		return g.nowFunc()
	}
	return time.Now()
}

// freezeTokenRates closes any active streaming rate windows on the primary
// session and all subagents so paused/sleep wall-clock time is never counted
// into live tok/s or session tok/s avg.
func (g *GlobalState) freezeTokenRates(at time.Time) {
	if g == nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	g.RateTracker.FinishGeneration(at)
	if g.HubSpeedStats != nil {
		g.HubSpeedStats.LiveTPS = 0
	}
	for _, tab := range g.Subagents {
		if tab != nil {
			tab.RateTracker.FinishGeneration(at)
			if tab.HubSpeedStats != nil {
				tab.HubSpeedStats.LiveTPS = 0
			}
		}
	}
}

// SelectTab selects the primary tab or an existing subagent tab.
func (g *GlobalState) SelectTab(tabID string) bool {
	if tabID == "" {
		changed := g.ActiveTabID != ""
		g.ActiveTabID = ""
		return changed
	}
	for _, tab := range g.VisibleSubagents() {
		if tab != nil && tab.ID == tabID {
			changed := g.ActiveTabID != tabID
			g.ActiveTabID = tabID
			return changed
		}
	}
	return false
}

// OpenSubagentTab activates any known subagent tab (running, idle, ended, or
// previously dismissed) and returns true when the tab exists.
func (g *GlobalState) OpenSubagentTab(tabID string) bool {
	if tabID == "" {
		return false
	}
	for _, tab := range g.Subagents {
		if tab != nil && tab.ID == tabID {
			tab.Dismissed = false
			g.ActiveTabID = tabID
			return true
		}
	}
	return false
}

const subagentTranscriptUnavailableNotice = "Subagent session transcript unavailable (not persisted)"

type subagentInspectClient interface {
	SubagentInspect(subagentID string, limit int, beforeItemID string) (wire.SubagentInspectResult, error)
}

type subagentTranscriptMsg struct {
	SubagentID string
	Window     wire.Window
	Err        error
}

// loadSubagentTranscriptCmd fetches a persisted/resumed subagent's transcript
// from the hub via subagent_inspect when the tab has not yet been hydrated.
func (g *GlobalState) loadSubagentTranscriptCmd(subagentID string) tea.Cmd {
	if g == nil || subagentID == "" {
		return nil
	}
	var tab *SubagentTabState
	for _, candidate := range g.Subagents {
		if candidate != nil && candidate.ID == subagentID {
			tab = candidate
			break
		}
	}
	if tab == nil || tab.TranscriptLoaded {
		return nil
	}
	if tab.Conversation != nil {
		for _, item := range tab.Conversation.Snapshot().Items {
			if item.Kind != transcript.KindSubagentSetup {
				tab.TranscriptLoaded = true
				return nil
			}
		}
	}
	client, ok := g.Agent.(subagentInspectClient)
	if !ok {
		return nil
	}
	return func() tea.Msg {
		res, err := client.SubagentInspect(subagentID, tuiTailLimit, "")
		if err != nil {
			return subagentTranscriptMsg{SubagentID: subagentID, Err: err}
		}
		return subagentTranscriptMsg{SubagentID: subagentID, Window: res.Window}
	}
}

// applySubagentTranscript hydrates a subagent tab's conversation from a
// subagent_inspect response.
func (g *GlobalState) applySubagentTranscript(msg subagentTranscriptMsg) bool {
	if g == nil || msg.SubagentID == "" {
		return false
	}
	if msg.Err != nil {
		g.SessionError = subagentTranscriptUnavailableNotice
		return false
	}
	var tab *SubagentTabState
	for _, candidate := range g.Subagents {
		if candidate != nil && candidate.ID == msg.SubagentID {
			tab = candidate
			break
		}
	}
	if tab == nil {
		return false
	}
	if tab.TranscriptLoaded {
		return false
	}
	if tab.Conversation != nil {
		for _, item := range tab.Conversation.Snapshot().Items {
			if item.Kind != transcript.KindSubagentSetup {
				tab.TranscriptLoaded = true
				return false
			}
		}
	}
	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       msg.Window.Turns,
		Generations: msg.Window.Generations,
		Items:       msg.Window.Items,
	}
	conv, err := component.RestoreConversationModel(snap)
	if err != nil {
		g.SessionError = subagentTranscriptUnavailableNotice
		return false
	}
	if tab.Setup != nil {
		conv.EnsureSubagentSetup(tab.Setup)
	}
	tab.Conversation = conv
	tab.TranscriptLoaded = true
	return true
}

// CycleTab selects the next or previous tab, wrapping around the primary tab.
func (g *GlobalState) CycleTab(delta int) bool {
	visible := g.VisibleSubagents()
	count := len(visible) + 1
	if count <= 1 || delta == 0 {
		return false
	}
	current := 0
	for index, tab := range visible {
		if tab != nil && tab.ID == g.ActiveTabID {
			current = index + 1
			break
		}
	}
	next := (current + delta%count + count) % count
	if next == 0 {
		return g.SelectTab("")
	}
	for index, tab := range visible {
		if index+1 == next && tab != nil {
			return g.SelectTab(tab.ID)
		}
	}
	return false
}

// ActiveSubagentTab returns the selected child tab, if any.
func (g *GlobalState) ActiveSubagentTab() *SubagentTabState {
	if g.ActiveTabID == "" {
		return nil
	}
	for _, tab := range g.VisibleSubagents() {
		if tab != nil && tab.ID == g.ActiveTabID {
			return tab
		}
	}
	return nil
}

// ActiveConversation returns the transcript for the selected tab.
func (g *GlobalState) ActiveConversation() *component.ConversationModel {
	if tab := g.ActiveSubagentTab(); tab != nil && tab.Conversation != nil {
		return tab.Conversation
	}
	return g.Conversation
}

// SubagentSummary returns a compact count of the observed child-agent states.
func (g *GlobalState) SubagentSummary() string {
	visible := g.VisibleSubagents()
	if len(visible) == 0 {
		return "-"
	}
	counts := map[string]int{}
	for _, tab := range visible {
		if tab == nil {
			continue
		}
		switch tab.Status {
		case agent.SubagentStatusRunning:
			counts["running"]++
		case agent.SubagentStatusWaitingForSubagent:
			counts["waiting"]++
		case agent.SubagentStatusSucceeded:
			counts["done"]++
		case agent.SubagentStatusFailed:
			counts["failed"]++
		case agent.SubagentStatusCanceled:
			counts["canceled"]++
		}
	}
	var parts []string
	for _, status := range []string{"running", "waiting", "done", "failed", "canceled"} {
		if counts[status] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[status], status))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " · ")
}

// VisibleSubagents returns child tabs belonging to the active executor that
// have not been dismissed. Tabs with no executor ID remain visible for
// compatibility with older event data.
func (g *GlobalState) VisibleSubagents() []*SubagentTabState {
	executorID := g.effectiveExecutorID()
	visible := make([]*SubagentTabState, 0, len(g.Subagents))
	for _, tab := range g.Subagents {
		if tab != nil && !tab.Dismissed && (tab.ExecutorID == "" || tab.ExecutorID == executorID) {
			visible = append(visible, tab)
		}
	}
	return visible
}

// DismissSubagent hides a finished subagent tab from the UI. If the dismissed
// tab was currently active, ActiveTabID returns to Primary ("").
func (g *GlobalState) DismissSubagent(id string) bool {
	if id == "" {
		return false
	}
	for _, tab := range g.Subagents {
		if tab == nil || tab.ID != id {
			continue
		}
		if tab.Dismissed {
			return false
		}
		switch tab.Status {
		case agent.SubagentStatusSucceeded, agent.SubagentStatusFailed, agent.SubagentStatusCanceled:
			tab.Dismissed = true
			if g.ActiveTabID == id {
				g.ActiveTabID = ""
			}
			return true
		default:
			return false
		}
	}
	return false
}

// HasRunningSubagents reports whether any child tab is running or waiting for
// one of its own subagents, regardless of which executor owns the tab.
func (g *GlobalState) HasRunningSubagents() bool {
	for _, tab := range g.Subagents {
		if tab != nil && (tab.Status == agent.SubagentStatusRunning || tab.Status == agent.SubagentStatusWaitingForSubagent) {
			return true
		}
	}
	return false
}

func (g GlobalState) effectiveHubMode() string {
	switch strings.TrimSpace(g.HubMode) {
	case config.HubModeEphemeral:
		return config.HubModeEphemeral
	case config.HubModePersistent:
		return config.HubModePersistent
	default:
		return config.HubModeSemiPersistent
	}
}

func (g *GlobalState) effectiveExecutorID() string {
	if g.ExecutorID == "" {
		return "local"
	}
	return g.ExecutorID
}

func (g *GlobalState) normalizeExecutorState() {
	if g.ExecutorID == "" {
		g.ExecutorID = "local"
	}
	if g.ExecutorLabel == "" {
		g.ExecutorLabel = "local"
	}
}

func (g *GlobalState) findSubagentTab(id string) *SubagentTabState {
	if g == nil || id == "" {
		return nil
	}
	for _, tab := range g.Subagents {
		if tab != nil && tab.ID == id {
			return tab
		}
	}
	return nil
}

// isForegroundDescendantOf reports whether tab is a strictly foreground
// descendant of activeTabID (where activeTabID == "" represents the primary
// conversation). Any background link along the chain returns false.
func (g *GlobalState) isForegroundDescendantOf(tab *SubagentTabState, activeTabID string) bool {
	if g == nil || tab == nil {
		return false
	}
	visited := make(map[string]bool)
	for cur := tab; cur != nil; {
		if cur.ID != "" {
			if visited[cur.ID] {
				return false
			}
			visited[cur.ID] = true
		}
		if cur.Background {
			return false
		}
		if activeTabID != "" && cur.ParentID == activeTabID {
			return true
		}
		parent := g.findSubagentTab(cur.ParentID)
		if parent == nil {
			return activeTabID == ""
		}
		cur = parent
	}
	return false
}

func (g *GlobalState) ensureSubagentTab(id string) (*SubagentTabState, bool) {
	for _, tab := range g.Subagents {
		if tab != nil && tab.ID == id {
			return tab, false
		}
	}
	tab := &SubagentTabState{
		ID:           id,
		Name:         "subagent",
		Conversation: component.NewConversationModel(),
	}
	g.Subagents = append(g.Subagents, tab)
	return tab, true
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

	// ProviderReachableAt records when the latest provider reachability check succeeded.
	ProviderReachableAt time.Time

	// ToolCallBytes counts streamed argument bytes for the currently streaming tool call.
	ToolCallBytes int
}

// PromptHistoryState stores editor history and its asynchronous load version.
type PromptHistoryState struct {
	// PromptHistory contains prompts available for editor history navigation.
	PromptHistory []db.PromptHistory

	// PromptHistoryVersion invalidates or merges asynchronous history-load results.
	PromptHistoryVersion uint64
}

func (g *GlobalState) resetBackgroundNotices() {
	g.emittedBgNotices = nil
}

func (g *GlobalState) emitBackgroundBashCompletionNotice(job *BashJobViewState) bool {
	if job == nil || job.JobID == "" {
		return false
	}
	if g.emittedBgNotices == nil {
		g.emittedBgNotices = make(map[string]bool)
	}
	key := "bash:" + job.JobID
	if g.emittedBgNotices[key] {
		return false
	}
	g.ensureConversation()
	targetID := component.FindBashItemIDInTranscript(g.Conversation.Transcript, job.JobID, job.CallID, g.bashWidgetStatuses())
	label := strings.TrimSpace(job.Description)
	if label == "" {
		label = strings.TrimSpace(job.Command)
	}
	if label == "" {
		label = job.JobID
	}
	outcome := job.State
	noticeState := transcript.StateSucceeded
	switch job.State {
	case "succeeded":
		noticeState = transcript.StateSucceeded
	case "terminated", "canceled":
		noticeState = transcript.StateCanceled
	case "incomplete":
		noticeState = transcript.StateIncomplete
	default:
		noticeState = transcript.StateFailed
		if job.ExitCode != nil {
			outcome = fmt.Sprintf("exit %d", *job.ExitCode)
		}
	}
	text := fmt.Sprintf("Background bash finished (%s): %s", outcome, label)
	if g.Conversation.AppendNoticeWithTarget(text, noticeState, transcript.ItemID(targetID)) == "" {
		return false
	}
	g.emittedBgNotices[key] = true
	return true
}

func (g *GlobalState) emitBackgroundSubagentCompletionNotice(tab *SubagentTabState) bool {
	if tab == nil || tab.ID == "" {
		return false
	}
	if g.emittedBgNotices == nil {
		g.emittedBgNotices = make(map[string]bool)
	}
	key := "subagent:" + tab.ID
	if g.emittedBgNotices[key] {
		return false
	}
	g.ensureConversation()
	targetID := component.FindSpawnSubagentItemIDInTranscript(g.Conversation.Transcript, tab.ID)
	name := strings.TrimSpace(tab.Name)
	if name == "" {
		name = tab.ID
	}
	noticeState := transcript.StateSucceeded
	switch tab.Status {
	case agent.SubagentStatusSucceeded:
		noticeState = transcript.StateSucceeded
	case agent.SubagentStatusCanceled:
		noticeState = transcript.StateCanceled
	case agent.SubagentStatus("incomplete"):
		noticeState = transcript.StateIncomplete
	default:
		noticeState = transcript.StateFailed
	}
	text := fmt.Sprintf("Background subagent finished (%s): %s", string(tab.Status), name)
	if g.Conversation.AppendNoticeWithTarget(text, noticeState, transcript.ItemID(targetID)) == "" {
		return false
	}
	g.emittedBgNotices[key] = true
	return true
}

func (g *GlobalState) currentSessionID() string {
	if g.tailPaging != nil && g.tailPaging.sessionID != "" {
		return g.tailPaging.sessionID
	}
	return g.SessionID
}

func (g *GlobalState) setRunningSession(sessionID string, running bool) {
	if sessionID == "" {
		return
	}
	if running {
		if g.RunningSessions == nil {
			g.RunningSessions = make(map[string]bool)
		}
		g.RunningSessions[sessionID] = true
		return
	}
	if g.RunningSessions != nil {
		delete(g.RunningSessions, sessionID)
	}
}

func (g *GlobalState) syncRunningSessionsFromRows(rows []component.SessionBrowserRow) {
	for _, row := range rows {
		if row.ID == "" {
			continue
		}
		g.setRunningSession(row.ID, row.State == wire.SessionStateRunning)
	}
}
