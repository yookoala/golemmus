package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// tuiTailLimit is the transcript_tail page size the view swap and the in-conversation
// paging use; it mirrors hub.DefaultTailLimit, the window every attach carries.
const tuiTailLimit = 500

// browserListing adapts the browser's scopes to hub listing directories: the
// current scope lists the directory of the session this connection views, and
// the all scope asks the hub for everything (an empty directory argument).
type browserListing struct {
	client           HubClient
	currentDirectory string
}

func (l browserListing) SessionsList(scope string) ([]component.SessionBrowserRow, error) {
	directory := scope
	switch scope {
	case component.SessionBrowserScopeAll:
		directory = ""
	case component.SessionBrowserScopeCurrent:
		directory = l.currentDirectory
	}
	return l.client.SessionsList(directory)
}

func (l browserListing) SessionsDirectories() ([]string, error) {
	return l.client.SessionsDirectories()
}

// noHubListing keeps the browser honest when the TUI has no hub client.
type noHubListing struct{}

func (noHubListing) SessionsList(string) ([]component.SessionBrowserRow, error) {
	return nil, errors.New("session browsing needs a hub connection")
}

func (noHubListing) SessionsDirectories() ([]string, error) { return nil, nil }

// hubSessionStateMsg delivers one hub session_state notification into the
// model (the client's notification handler sends it, like hubSessionStatusMsg).
type hubSessionStateMsg wire.SessionStateParams

// hubReconnectMsg delivers a RemoteAgentClient transport reconnect lifecycle
// transition into BasicStateModel.Update via teaMsgDispatcher.
type hubReconnectMsg HubReconnectEvent

// hubReattachResultMsg delivers the outcome of automatic post-reconnect
// session re-attachment (sessions_attach / sessions_takeover / sessions_view).
type hubReattachResultMsg struct {
	SessionID string
	WasViewer bool
	Gen       uint64
	Attempt   int
	Attached  AttachedSession
	TookOver  bool
	Err       error
}

// hubReattachRetryMsg triggers a bounded-backoff retry of post-reconnect
// session re-attachment after a transient error.
type hubReattachRetryMsg struct {
	SessionID string
	WasViewer bool
	Gen       uint64
	Attempt   int
}

// hubTakeoverClient is the optional HubClient capability for claiming control
// of a session that is currently held by another (e.g. zombie SSH) connection.
type hubTakeoverClient interface {
	TakeoverSession(sessionID string) (wire.SessionsAttachResult, error)
}

// hubWatchSessionResultMsg delivers the outcome of the post-attach
// events_subscribe RPC (WatchSession, initial Subscribe gap, or event_gap
// resubscribe) so errors are surfaced and journal ring-buffer eviction gaps
// (OldestSeq > FromSeq) reconcile TUI Receiving/sandboxInitiating state.
type hubWatchSessionResultMsg struct {
	SessionID string
	Attach    wire.SessionsAttachResult
	FromSeq   uint64
	Gen       uint64
	Attempt   int
	Result    wire.EventsSubscribeResult
	Err       error
}

// hubWatchRetryMsg triggers a retry of WatchSession after a transient error.
type hubWatchRetryMsg struct {
	Attach  wire.SessionsAttachResult
	Gen     uint64
	Attempt int
}

var (
	hubReattachBaseBackoff = 1 * time.Second
	hubReattachMaxBackoff  = 15 * time.Second
	hubWatchRetryDelay     = 1 * time.Second
)

// sessionBrowserAttachResultMsg is one browser attach outcome: the claimed
// attach, the baseline window the conversation view is rebuilt from (a cold
// attach's committed restore baseline, a live join's transcript tail), and
// whether older transcript exists behind it.
type sessionBrowserAttachResultMsg struct {
	Row       component.SessionBrowserRow
	Viewer    bool
	Attach    wire.SessionsAttachResult
	Window    wire.Window
	HasMore   bool
	Err       error
	ErrIsBusy bool
}

// sessionBrowserDeleteResultMsg is one browser delete outcome.
type sessionBrowserDeleteResultMsg struct {
	Row component.SessionBrowserRow
	Err error
}

// sessionBrowserCreateResultMsg is one browser create outcome: the fresh
// session the hub created and claimed, plus the baseline window the
// conversation view is rebuilt from.
type sessionBrowserCreateResultMsg struct {
	Directory string
	Attach    wire.SessionsAttachResult
	Window    wire.Window
	HasMore   bool
	Err       error
}

// transcriptPageMsg is one older transcript page fetched by `[`.
type transcriptPageMsg struct {
	SessionID string
	Window    wire.Window
	HasMore   bool
	Err       error
}

// tailPagingState tracks the transcript_tail paging of the session currently
// viewed: pages newest-first (index 0 is the attach baseline), and whether
// older items exist behind the oldest loaded page.
type tailPagingState struct {
	sessionID string
	pages     []wire.Window
	hasMore   bool
}

// formatLoadingDirectory formats a workspace directory for the session switch
// loading screen, adding the remote host prefix when connected to an SSH hub.
func formatLoadingDirectory(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	return formatWelcomeDirectory(trimmed, HubRemoteHost())
}

func loadingRowTitle(row component.SessionBrowserRow) string {
	if title := strings.TrimSpace(row.Title); title != "" {
		return title
	}
	if preview := strings.TrimSpace(row.Preview); preview != "" {
		return preview
	}
	return strings.TrimSpace(row.ID)
}

// beginSessionLoading clears the main buffer immediately and displays the
// centered session loading widget while the hub attach/create/resume RPC runs.
func (m *BasicStateModel) beginSessionLoading(spec component.SessionLoadingSpec) tea.Cmd {
	m.sessionLoadingSeq++
	seq := m.sessionLoadingSeq
	m.SessionLoadingVisible = true
	m.SessionLoading = component.NewSessionLoadingModel(spec, m.ViewWidth, m.ViewHeight)

	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.SessionBrowserVisible = false
	m.DirBrowserVisible = false
	m.BackgroundDrawerOpen = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePromptVisible = false
	m.ExecutorsPopupVisible = false
	m.RewindPickerVisible = false
	m.QueueOverlayVisible = false
	m.InputBox.Blur()
	exitAltCmd := m.exitAltScreenOverlayCmd()

	m.FlushedBlockKeys = nil
	m.HasFlushedBlock = false
	m.LastFlushedBlockExpanded = false
	m.WelcomeBannerPrinted = false
	m.PendingMainBufferClear = false

	cmds := make([]tea.Cmd, 0, 3)
	if exitAltCmd != nil {
		cmds = append(cmds, exitAltCmd)
	}
	cmds = append(cmds, mainBufferClear(), sessionLoadingTickCmd(seq))
	return tea.Batch(cmds...)
}

// endSessionLoading hides the loading screen and invalidates any in-flight
// animation tick.
func (m *BasicStateModel) endSessionLoading() {
	m.SessionLoadingVisible = false
	m.sessionLoadingSeq++
}

// openWorkspaceSessionPicker opens the inline SessionBrowser preloaded with
// running/unread sessions for directory (Step 2 after directory selection).
func (m *BasicStateModel) openWorkspaceSessionPicker(directory string, rows []component.SessionBrowserRow, required bool, backToDir bool) (BasicStateModel, tea.Cmd) {
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.BackgroundDrawerOpen = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePromptVisible = false
	m.DirBrowserVisible = false
	listing := component.SessionBrowserClient(noHubListing{})
	if client, ok := m.hubClient(); ok {
		listing = browserListing{client: client, currentDirectory: directory}
	}
	m.SessionBrowser = component.NewWorkspaceSessionPickerModel(listing, directory, rows, required, backToDir)
	m.SessionBrowserVisible = true
	m.sessionBrowserBackToDir = backToDir
	m.Focus = FocusSessionBrowser
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	var cmd tea.Cmd
	if m.SessionBrowser.HasRunningRow() {
		cmd = m.ensureBrowserSpinnerTick()
	}
	return *m, cmd
}

// openSessionBrowser opens the session browser inline below InputBox.
func (m *BasicStateModel) openSessionBrowser() (BasicStateModel, tea.Cmd) {
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.BackgroundDrawerOpen = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePromptVisible = false
	m.DirBrowserVisible = false
	listing := component.SessionBrowserClient(noHubListing{})
	current := m.SessionDirectory
	if client, ok := m.hubClient(); ok {
		if current == "" {
			current = client.SessionDirectory()
			m.SessionDirectory = current
		}
		listing = browserListing{client: client, currentDirectory: current}
	}
	m.SessionBrowser = component.NewSessionBrowserModel(listing, current)
	m.SessionBrowserVisible = true
	m.sessionBrowserBackToDir = false
	m.Focus = FocusSessionBrowser
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.SessionBrowser.Init()
}

// closeSessionBrowser dismisses the inline session browser, or navigates back
// to DirBrowser / displays a required hint when no session is attached yet.
func (m *BasicStateModel) closeSessionBrowser() (BasicStateModel, tea.Cmd) {
	if m.SessionBrowser.Required && m.currentSessionID() == "" {
		if m.sessionBrowserBackToDir {
			dir := m.SessionBrowser.CurrentDirectory
			m.SessionBrowserVisible = false
			m.sessionBrowserBackToDir = false
			return m.openDirBrowser(dir, true, "")
		}
		m.SessionBrowserVisible = true
		m.Focus = FocusSessionBrowser
		m.SessionBrowser.Status = "select a session or press n for a new session (Ctrl+C to quit)"
		m.resize(m.ViewWidth, m.ViewHeight)
		return *m, nil
	}
	m.SessionBrowserVisible = false
	m.sessionBrowserBackToDir = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

// routeSessionBrowserMsg feeds browser plumbing messages (listings, status
// lines, busy reports) into the open inline browser.
func (m *BasicStateModel) routeSessionBrowserMsg(msg tea.Msg) (BasicStateModel, tea.Cmd) {
	if rowsMsg, ok := msg.(component.SessionBrowserRowsMsg); ok && rowsMsg.Error == nil {
		m.syncRunningSessionsFromRows(rowsMsg.Rows)
	}
	var cmd tea.Cmd
	if m.SessionBrowserVisible {
		m.SessionBrowser, _ = m.SessionBrowser.Update(msg)
		m.resize(m.ViewWidth, m.ViewHeight)
		if m.SessionBrowser.HasRunningRow() {
			cmd = m.ensureBrowserSpinnerTick()
		}
	}
	return *m, cmd
}

// refreshBrowserRowFromSessionState applies one hub session_state notification
// to the open browser in place: the listed row's state, live, and unread flags
// follow the runtime state the hub reports, with no re-list request. A
// notification for a session the browser does not list changes nothing; an idle
// runtime also drops any stale busy offer for that row.
func (m *BasicStateModel) refreshBrowserRowFromSessionState(state wire.SessionStateParams) {
	if !m.SessionBrowserVisible || state.SessionID == "" || state.State == "" {
		return
	}
	for index, row := range m.SessionBrowser.Rows {
		if row.ID != state.SessionID {
			continue
		}
		m.SessionBrowser.Rows[index].State = state.State
		m.SessionBrowser.Rows[index].Live = state.State != wire.SessionStateIdle
		m.SessionBrowser.Rows[index].Unread = state.Unread
		if state.State == wire.SessionStateIdle && m.SessionBrowser.Busy != nil && m.SessionBrowser.Busy.ID == state.SessionID {
			m.SessionBrowser.Busy = nil
		}
		return
	}
}

// attachBrowserRow dispatches one browser attach (or viewer join). Switching
// while the current session is running is allowed: the hub keeps the outgoing
// runtime running in the background and marks it unread if it finishes while
// detached.
func (m *BasicStateModel) attachBrowserRow(row component.SessionBrowserRow, viewer bool) (BasicStateModel, tea.Cmd) {
	client, ok := m.hubClient()
	if !ok {
		m.SessionBrowser.Status = "session attach needs a hub connection"
		return *m, nil
	}
	if m.Receiving || m.HasRunningSubagents() || m.runningBackgroundBashCount() > 0 {
		if prevID := m.currentSessionID(); prevID != "" {
			m.setRunningSession(prevID, true)
		}
	}
	action := "Connecting to session"
	if viewer {
		action = "Joining session (viewer)"
	}
	loadCmd := m.beginSessionLoading(component.SessionLoadingSpec{
		Action:       action,
		SessionTitle: loadingRowTitle(row),
		SessionID:    row.ID,
		Directory:    formatLoadingDirectory(row.Directory),
		State:        row.State,
		Unread:       row.Unread,
		Subtitle:     "Fetching transcript from hub…",
	})
	return *m, tea.Batch(loadCmd, func() tea.Msg { return runHubAttach(client, row, viewer) })
}

// AttachedSession carries the full result of attaching to a hub session
// (cold restore or live join) so both /sessions and `golemmus tui --resume`
// hydrate the TUI identically.
type AttachedSession struct {
	Attach  wire.SessionsAttachResult
	Window  wire.Window
	HasMore bool
}

// AttachHubSession performs the RPC sequence of one hub attach (controller
// claim or viewer join): sessions_attach / sessions_view, then the windowed
// restore handshake for a cold row or the transcript tail for a live join.
// WatchSession / events_subscribe is ALWAYS deferred until after
// applyAttachedSession hydrates the TUI model (post-attach tea.Cmd for
// interactive switches; RemoteAgentClient.Subscribe for startup).
func AttachHubSession(client HubClient, sessionID string, viewer bool) (AttachedSession, error) {
	var attach wire.SessionsAttachResult
	var err error
	if viewer {
		attach, err = client.ViewSession(sessionID)
	} else {
		attach, err = client.AttachSession(sessionID)
	}
	if err != nil {
		return AttachedSession{}, err
	}
	return completeHubAttachWindow(client, sessionID, attach)
}

// TakeoverHubSession claims controller role on a session via sessions_takeover
// (demoting any existing controller connection, such as a zombie SSH session)
// and completes the restore or transcript-tail handshake identically to
// AttachHubSession.
func TakeoverHubSession(client HubClient, sessionID string) (AttachedSession, error) {
	takeoverClient, ok := client.(hubTakeoverClient)
	if !ok {
		return AttachedSession{}, errors.New("hub client does not support session takeover")
	}
	attach, err := takeoverClient.TakeoverSession(sessionID)
	if err != nil {
		return AttachedSession{}, err
	}
	return completeHubAttachWindow(client, sessionID, attach)
}

func completeHubAttachWindow(client HubClient, sessionID string, attach wire.SessionsAttachResult) (AttachedSession, error) {
	if attach.SessionID == "" {
		attach.SessionID = sessionID
	}
	result := AttachedSession{Attach: attach}
	if attach.AttachID != "" {
		// Closed row: complete the windowed restore handshake the attach
		// opened and rebuild from its committed baseline.
		committed, commitErr := client.CommitHubRestore(attach.AttachID)
		if commitErr != nil {
			return AttachedSession{}, commitErr
		}
		result.Window = committed.Window
		result.HasMore = committed.TotalItems > len(committed.Window.Items)
		if attach.Session == nil {
			summary := committed.Session
			attach.Session = &summary
			result.Attach = attach
		}
	} else {
		// Live join: the baseline is the transcript tail of the running
		// session, and the event stream is re-pointed at it.
		tail, tailErr := client.TranscriptWindow(attach.SessionID, tuiTailLimit, "")
		if tailErr != nil {
			return AttachedSession{}, tailErr
		}
		result.Window = tail.Window
		result.HasMore = tail.HasMore
	}
	return result, nil
}

// runHubAttach performs the RPC sequence of one hub attach (controller claim
// or viewer join) via AttachHubSession and maps the outcome into a browser
// attach result message. WatchSession is deferred until completeBrowserAttach
// has hydrated the TUI model via applyAttachedSession.
func runHubAttach(client HubClient, row component.SessionBrowserRow, viewer bool) sessionBrowserAttachResultMsg {
	attached, err := AttachHubSession(client, row.ID, viewer)
	msg := sessionBrowserAttachResultMsg{
		Row:     row,
		Viewer:  viewer,
		Attach:  attached.Attach,
		Window:  attached.Window,
		HasMore: attached.HasMore,
	}
	if err != nil {
		msg.Err = err
		msg.ErrIsBusy = strings.Contains(err.Error(), "session_busy")
	}
	return msg
}

// deleteBrowserRow dispatches deletion of one confirmed closed session row.
func (m *BasicStateModel) deleteBrowserRow(row component.SessionBrowserRow) (BasicStateModel, tea.Cmd) {
	client, ok := m.hubClient()
	if !ok {
		m.SessionBrowser.Status = "session delete needs a hub connection"
		return *m, nil
	}
	return *m, func() tea.Msg {
		return sessionBrowserDeleteResultMsg{Row: row, Err: client.DeleteSession(row.ID)}
	}
}

// completeBrowserDelete refreshes the open browser list after a successful
// delete or surfaces the error in the browser status line.
func (m *BasicStateModel) completeBrowserDelete(msg sessionBrowserDeleteResultMsg) (BasicStateModel, tea.Cmd) {
	if !m.SessionBrowserVisible {
		return *m, nil
	}
	if msg.Err != nil {
		m.SessionBrowser.Status = fmt.Sprintf("delete failed: %v", msg.Err)
		return *m, nil
	}
	m.SessionBrowser.Status = "session deleted"
	m.SessionBrowser.Loading = true
	return *m, m.SessionBrowser.Init()
}

// createBrowserSession dispatches the pinned strip's create: a fresh session
// bound to directory. Creating while the current session is running is allowed:
// the hub keeps the outgoing runtime running in the background and marks it
// unread if it finishes while detached.
func (m *BasicStateModel) createBrowserSession(directory string) (BasicStateModel, tea.Cmd) {
	client, ok := m.hubClient()
	if !ok {
		m.SessionBrowser.Status = "session create needs a hub connection"
		return *m, nil
	}
	if m.Receiving || m.HasRunningSubagents() || m.runningBackgroundBashCount() > 0 {
		if prevID := m.currentSessionID(); prevID != "" {
			m.setRunningSession(prevID, true)
		}
	}
	loadCmd := m.beginSessionLoading(component.SessionLoadingSpec{
		Action:    "Opening new session",
		Directory: formatLoadingDirectory(directory),
		Subtitle:  "Creating session on hub…",
	})
	return *m, tea.Batch(loadCmd, func() tea.Msg { return runHubCreate(client, directory) })
}

// runHubCreate performs the RPC sequence of one create: sessions_create.
// A freshly created session has an empty transcript, so the redundant
// TranscriptWindow RPC is skipped. WatchSession is deferred until
// completeBrowserAttach has hydrated the TUI model via applyAttachedSession.
func runHubCreate(client HubClient, directory string) sessionBrowserCreateResultMsg {
	msg := sessionBrowserCreateResultMsg{Directory: directory}
	attach, err := client.CreateSession(directory)
	msg.Attach = attach
	if err != nil {
		msg.Err = err
		return msg
	}
	if attach.SessionID == "" {
		// A create with no id would otherwise tail whatever runtime the
		// connection already holds instead of the fresh one.
		msg.Err = errors.New("session create returned no session id")
		return msg
	}
	return msg
}

// completeBrowserCreate applies a successful create as a view swap onto the
// fresh session. It is untitled until the hub summarizes its first prompt, so
// the title is cleared before the shared attach completion runs.
func (m *BasicStateModel) completeBrowserCreate(msg sessionBrowserCreateResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.Err != nil {
		m.endSessionLoading()
		m.SessionBrowserVisible = true
		m.Focus = FocusSessionBrowser
		m.SessionBrowser.Status = fmt.Sprintf("create failed: %v", msg.Err)
		m.resize(m.ViewWidth, m.ViewHeight)
		restoreCmd := mainBufferClear()
		if m.currentSessionID() != "" {
			restoreCmd = m.rewriteMainBufferCmd()
		}
		if m.SessionBrowser.HasRunningRow() {
			if spinCmd := m.ensureBrowserSpinnerTick(); spinCmd != nil {
				return *m, tea.Batch(restoreCmd, spinCmd)
			}
		}
		return *m, restoreCmd
	}
	m.SessionTitle = ""
	attachMsg := sessionBrowserAttachResultMsg{
		Row:     component.SessionBrowserRow{ID: msg.Attach.SessionID, Directory: msg.Directory},
		Attach:  msg.Attach,
		Window:  msg.Window,
		HasMore: msg.HasMore,
	}
	return m.completeBrowserAttach(attachMsg)
}

// applyAttachedSession hydrates m from an attached hub session (both /sessions
// view swaps and `golemmus tui --resume` initial startup) and returns the
// post-attach commands (subagent tab seed, bash jobs seed, and any running
// spinner/activity ticks).
func (m *BasicStateModel) applyAttachedSession(
	attach wire.SessionsAttachResult,
	window wire.Window,
	hasMore bool,
	fallbackRow component.SessionBrowserRow,
) ([]tea.Cmd, error) {
	conversation, err := component.RestoreConversationModel(wire.SnapshotFromWindow(window))
	if err != nil {
		return nil, err
	}
	m.resetBackgroundNotices()
	rt := m.ensureRuntime()
	rt.hubReattachGen++
	rt.hubWatchGen++
	m.RateTracker.Reset()
	m.HubSpeedStats = attach.SpeedStats.Clone()
	m.TurnState = TurnState{}
	m.LatestToken = ""
	m.StopConfirmationUntil = time.Time{}
	m.SessionError = ""
	m.QueueItems = nil
	m.QueuePaused = true
	m.QueueOverlayVisible = false
	m.RenamePromptVisible = false
	m.Conversation = conversation
	m.Subagents = nil
	m.ActiveTabID = ""
	m.BackgroundDrawerOpen = false
	m.BackgroundDrawerIndex = 0
	m.BackgroundDrawerTab = bgDrawerTabSubagents
	m.BackgroundDrawerShowEnded = false
	m.OutputBox.Focused = false
	m.OutputBox.Hovered = false
	m.OutputBox.ResetCapture()
	m.OutputBox.FocusedRow = -1
	m.OutputBox.InlineBash = make(map[string]*component.InlineBashState)
	m.OutputBox.InlineTables = make(map[string]*component.InlineTableState)
	m.BashJobs = nil
	m.BashJobByCallID = nil
	m.OutputBox.SetBashStates(nil)
	title := fallbackRow.Title
	if attach.Session != nil && attach.Session.Title != "" {
		title = attach.Session.Title
	}
	if title != "" {
		m.SessionTitle = title
	}
	if attach.Session != nil && attach.Session.Directory != "" {
		m.SessionDirectory = attach.Session.Directory
	} else if fallbackRow.Directory != "" {
		m.SessionDirectory = fallbackRow.Directory
	}
	prevSessionID := m.currentSessionID()
	if prevSessionID != "" && prevSessionID != attach.SessionID {
		m.saveCurrentSessionDraft()
	}
	m.SessionID = attach.SessionID
	if attach.SessionID != "" && attach.SessionID != prevSessionID {
		if prevSessionID != "" || (m.InitialMessage == "" && m.PromptDraft == "") {
			m.restoreSessionDraft(attach.SessionID)
		}
	}
	m.SessionRole = attach.Role
	m.SessionParticipants = append([]wire.SessionParticipant(nil), attach.Participants...)
	m.PauseState = agent.PauseState(attach.PauseState)
	m.PauseBlockers = append([]string(nil), attach.PauseBlockers...)
	m.OutputBox.SetBashLiveData(nil, m.canTerminateBash())
	m.OutputBox.SetSubagentInfos(nil)
	var postCmds []tea.Cmd
	runtime := m.ensureRuntime()
	runtime.sandboxInitiating = attach.SandboxInitiating
	runtime.sandboxInitID = attach.SandboxInitID
	runtime.lastTurnEventSeq = attach.AttachSeq
	runtime.lastSandboxEventSeq = attach.AttachSeq
	m.ActiveTurnID = attach.ActiveTurnID
	m.Receiving = attach.ActiveTurnID != ""

	isRunning := attach.ActiveTurnID != "" || attach.SandboxInitiating || fallbackRow.State == wire.SessionStateRunning
	if !isRunning && attach.SessionID != "" {
		if stateProvider, ok := m.Agent.(interface {
			SessionState(sessionID string) (wire.SessionStateParams, bool)
		}); ok {
			if st, ok := stateProvider.SessionState(attach.SessionID); ok && st.State == wire.SessionStateRunning {
				isRunning = true
			}
		}
	}
	if isRunning {
		m.SessionState = wire.SessionStateRunning
	} else {
		m.SessionState = wire.SessionStateAttached
	}
	if m.Receiving || m.isSandboxInitiating() {
		m.LastActivity = time.Now()
		if spinCmd := m.ensureSpinnerTick(); spinCmd != nil {
			postCmds = append(postCmds, spinCmd)
		}
		if actCmd := m.ensureActivityTick(); actCmd != nil {
			postCmds = append(postCmds, actCmd)
		}
	}
	m.tailPaging = &tailPagingState{
		sessionID: attach.SessionID,
		pages:     []wire.Window{window},
		hasMore:   hasMore,
	}
	m.bindActiveConversation(true)
	m.syncSessionTitle()
	m.updateTurnStatus(time.Now())
	// A session whose children started before this connection joined has no
	// lifecycle events in the journal the connection replayed; ask the hub for
	// its subagent and bash-job snapshots so tabs/widgets are ready immediately.
	if cmd := m.seedSubagentTabs(attach.SessionID); cmd != nil {
		postCmds = append(postCmds, cmd)
	}
	if cmd := m.seedBashJobs(attach.SessionID); cmd != nil {
		postCmds = append(postCmds, cmd)
	}
	if cmd := m.exitAltScreenOverlayCmd(); cmd != nil {
		postCmds = append(postCmds, cmd)
	}
	if cmd := m.refreshQueue(); cmd != nil {
		postCmds = append(postCmds, cmd)
	}
	return postCmds, nil
}

// completeBrowserAttach applies a successful attach as a view swap: the
// conversation is rebuilt from the baseline window, the paging state starts
// from it, and a refused busy attach reopens the browser with the viewer
// offer up.
func (m *BasicStateModel) completeBrowserAttach(msg sessionBrowserAttachResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.Err != nil {
		m.endSessionLoading()
		m.SessionBrowserVisible = true
		m.Focus = FocusSessionBrowser
		if msg.ErrIsBusy {
			m.SessionBrowser, _ = m.SessionBrowser.Update(component.SessionBrowserBusyMsg{SessionID: msg.Row.ID})
		} else {
			m.SessionBrowser.Status = fmt.Sprintf("attach failed: %v", msg.Err)
		}
		m.resize(m.ViewWidth, m.ViewHeight)
		restoreCmd := mainBufferClear()
		if m.currentSessionID() != "" {
			restoreCmd = m.rewriteMainBufferCmd()
		}
		if m.SessionBrowser.HasRunningRow() {
			if spinCmd := m.ensureBrowserSpinnerTick(); spinCmd != nil {
				return *m, tea.Batch(restoreCmd, spinCmd)
			}
		}
		return *m, restoreCmd
	}
	postCmds, err := m.applyAttachedSession(msg.Attach, msg.Window, msg.HasMore, msg.Row)
	if err != nil {
		m.endSessionLoading()
		m.SessionError = "Conversation session switch failed"
		restoreCmd := mainBufferClear()
		if m.currentSessionID() != "" {
			restoreCmd = m.rewriteMainBufferCmd()
		}
		return *m, restoreCmd
	}
	m.endSessionLoading()
	m.SessionBrowser.Required = false
	m.sessionBrowserBackToDir = false
	m.resize(m.ViewWidth, m.ViewHeight)
	// The browser stole key routing and blurred the prompt bar; a completed
	// attach must hand both back or typed turns land nowhere.
	m.Focus = FocusInputBox
	cmds := append([]tea.Cmd{m.rewriteMainBufferCmd(), m.InputBox.Focus()}, postCmds...)
	if !m.CommandsLoaded {
		m.CommandsLoaded = true
		if syncCmd := m.syncAgentCommandsCmd(); syncCmd != nil {
			cmds = append(cmds, syncCmd)
		}
	}
	m.SkillsLoaded = true
	if syncSkillsCmd := m.syncSessionSkillsCmd(); syncSkillsCmd != nil {
		cmds = append(cmds, syncSkillsCmd)
	}
	if watchCmd := m.watchSessionCmd(msg.Attach); watchCmd != nil {
		cmds = append(cmds, watchCmd)
	}
	if held := m.pendingDirInitialMessage; strings.TrimSpace(held) != "" {
		m.pendingDirInitialMessage = ""
		m.InitialMessage = held
		cmds = append(cmds, func() tea.Msg { return initialPromptMsg{content: held} })
	}
	return *m, tea.Batch(cmds...)
}

// watchSessionCmd schedules events_subscribe strictly AFTER
// applyAttachedSession has hydrated the TUI model, so replayed terminal frames
// can never be overwritten by an out-of-order attach snapshot.
func (m *BasicStateModel) watchSessionCmd(attach wire.SessionsAttachResult) tea.Cmd {
	rt := m.ensureRuntime()
	rt.hubWatchGen++
	return m.watchSessionWithGenCmd(attach, rt.hubWatchGen, 1)
}

func (m *BasicStateModel) watchSessionWithGenCmd(attach wire.SessionsAttachResult, gen uint64, attempt int) tea.Cmd {
	client, ok := m.hubClient()
	if !ok || attach.SessionID == "" {
		return nil
	}
	return func() tea.Msg {
		res, err := client.WatchSession(attach)
		return hubWatchSessionResultMsg{
			SessionID: attach.SessionID,
			Attach:    attach,
			FromSeq:   attach.AttachSeq,
			Gen:       gen,
			Attempt:   attempt,
			Result:    res,
			Err:       err,
		}
	}
}

func isPermanentSessionMissingError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session not found") ||
		strings.Contains(msg, "session_not_found") ||
		strings.Contains(msg, "no such session") ||
		strings.Contains(msg, "deleted")
}

func isTransientHubError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrHubDisconnected) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "disconnected") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "closed") ||
		strings.Contains(msg, "restoring")
}

func hubReattachBackoff(attempt int) time.Duration {
	delay := hubReattachBaseBackoff
	if delay <= 0 {
		delay = time.Second
	}
	maxDelay := hubReattachMaxBackoff
	if maxDelay < delay {
		maxDelay = delay
	}
	for i := 1; i < attempt && delay < maxDelay; i++ {
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
	return delay
}

func hubReattachRetryCmd(sessionID string, wasViewer bool, gen uint64, attempt int) tea.Cmd {
	delay := hubReattachBackoff(attempt)
	return tea.Tick(delay, func(time.Time) tea.Msg {
		return hubReattachRetryMsg{
			SessionID: sessionID,
			WasViewer: wasViewer,
			Gen:       gen,
			Attempt:   attempt,
		}
	})
}

func hubWatchRetryCmd(attach wire.SessionsAttachResult, gen uint64, attempt int) tea.Cmd {
	delay := hubWatchRetryDelay
	if delay <= 0 {
		delay = time.Second
	}
	return tea.Tick(delay, func(time.Time) tea.Msg {
		return hubWatchRetryMsg{
			Attach:  attach,
			Gen:     gen,
			Attempt: attempt,
		}
	})
}

// handleWatchSessionResult surfaces WatchSession errors and reconciles live
// TUI Receiving / sandboxInitiating state when events_subscribe reports a
// journal ring-buffer eviction gap (OldestSeq > FromSeq).
func (m *BasicStateModel) handleWatchSessionResult(msg hubWatchSessionResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.SessionID != "" && m.currentSessionID() != "" && msg.SessionID != m.currentSessionID() {
		return *m, nil
	}
	if msg.Gen != 0 && msg.Gen != m.ensureRuntime().hubWatchGen {
		return *m, nil
	}
	if msg.Err != nil {
		if m.HubReconnecting || errors.Is(msg.Err, ErrHubDisconnected) {
			// Active reconnect will re-attach and re-subscribe once the transport is back.
			return *m, nil
		}
		if !m.HubDisconnected && isTransientHubError(msg.Err) && msg.Attach.SessionID != "" {
			return *m, hubWatchRetryCmd(msg.Attach, msg.Gen, msg.Attempt+1)
		}
		m.SessionError = fmt.Sprintf("Session event stream failed: %v", msg.Err)
		m.updateTurnStatus(m.now())
		return *m, nil
	}
	if msg.Result.OldestSeq > msg.FromSeq {
		runtime := m.ensureRuntime()
		if runtime.lastTurnEventSeq <= msg.Result.AttachSeq {
			m.ActiveTurnID = msg.Result.ActiveTurnID
			m.Receiving = msg.Result.ActiveTurnID != ""
			if !m.Receiving {
				m.CancelRequested = false
			}
		}
		if runtime.lastSandboxEventSeq <= msg.Result.AttachSeq {
			runtime.sandboxInitiating = msg.Result.SandboxInitiating
			runtime.sandboxInitID = msg.Result.SandboxInitID
		}
		var cmds []tea.Cmd
		if m.Receiving || m.isSandboxInitiating() {
			m.LastActivity = time.Now()
			if spinCmd := m.ensureSpinnerTick(); spinCmd != nil {
				cmds = append(cmds, spinCmd)
			}
			if actCmd := m.ensureActivityTick(); actCmd != nil {
				cmds = append(cmds, actCmd)
			}
		}
		m.updateTurnStatus(time.Now())
		if len(cmds) > 0 {
			return *m, tea.Batch(cmds...)
		}
	}
	return *m, nil
}

func (m *BasicStateModel) handleHubWatchRetry(msg hubWatchRetryMsg) (BasicStateModel, tea.Cmd) {
	if m.HubReconnecting || m.HubDisconnected {
		return *m, nil
	}
	if msg.Attach.SessionID == "" || msg.Attach.SessionID != m.currentSessionID() {
		return *m, nil
	}
	if msg.Gen != 0 && msg.Gen != m.ensureRuntime().hubWatchGen {
		return *m, nil
	}
	return *m, m.watchSessionWithGenCmd(msg.Attach, msg.Gen, msg.Attempt)
}

// handleHubReconnect responds to transport reconnect lifecycle events emitted
// by RemoteAgentClient.
func (m *BasicStateModel) handleHubReconnect(ev HubReconnectEvent) (BasicStateModel, tea.Cmd) {
	rt := m.ensureRuntime()
	switch ev.State {
	case HubConnReconnecting:
		rt.hubReattachGen++
		rt.hubWatchGen++
		attempt := ev.Attempt
		if attempt < 1 {
			attempt = 1
		}
		m.HubReconnecting = true
		m.HubDisconnected = false
		if m.HubReconnectStartedAt.IsZero() {
			m.HubReconnectStartedAt = m.now()
		}
		m.HubReconnectAttempt = attempt
		m.Receiving = false
		m.CancelRequested = false
		m.SessionError = fmt.Sprintf("Reconnecting to remote hub (attempt %d)… — sessions remain running on the hub", attempt)
		m.updateTurnStatus(m.now())
		return *m, m.ensureActivityTick()
	case HubConnReconnected:
		rt.hubReattachGen++
		reattachGen := rt.hubReattachGen
		m.HubDisconnected = false
		client, ok := m.hubClient()
		if sessionID := m.currentSessionID(); sessionID != "" && ok {
			m.SessionError = "Reconnected — restoring session state…"
			m.updateTurnStatus(m.now())
			wasViewer := m.SessionRole == "viewer"
			return *m, tea.Batch(m.ensureActivityTick(), m.reattachAfterReconnectCmd(client, sessionID, wasViewer, reattachGen, 1))
		}
		m.HubReconnecting = false
		m.HubReconnectAttempt = 0
		m.HubReconnectStartedAt = time.Time{}
		m.SessionError = ""
		m.StatusText = "Reconnected to remote hub"
		if m.DirBrowserVisible && ok {
			m.DirBrowser.Request++
			req := m.DirBrowser.Request
			return *m, tea.Batch(
				fetchHubRecentDirsCmd(client, req),
				fetchHubDirsCmd(client, req, m.DirBrowser.Path, m.DirBrowser.ShowHidden),
			)
		}
		m.updateTurnStatus(m.now())
		return *m, nil
	case HubConnDisconnected:
		rt.hubReattachGen++
		rt.hubWatchGen++
		m.HubReconnecting = false
		m.HubDisconnected = true
		m.HubReconnectAttempt = 0
		m.HubReconnectStartedAt = time.Time{}
		m.Receiving = false
		m.CancelRequested = false
		m.SessionError = "Connection to remote hub dropped — sessions remain running on the hub"
		m.updateTurnStatus(m.now())
		return *m, nil
	default:
		return *m, nil
	}
}

func (m *BasicStateModel) reattachAfterReconnectCmd(client HubClient, sessionID string, wasViewer bool, gen uint64, attempt int) tea.Cmd {
	return func() tea.Msg {
		if wasViewer {
			attached, err := AttachHubSession(client, sessionID, true)
			return hubReattachResultMsg{
				SessionID: sessionID,
				WasViewer: true,
				Gen:       gen,
				Attempt:   attempt,
				Attached:  attached,
				Err:       err,
			}
		}
		attached, err := AttachHubSession(client, sessionID, false)
		if err != nil && strings.Contains(err.Error(), "session_busy") {
			tookAttached, takeErr := TakeoverHubSession(client, sessionID)
			if takeErr == nil {
				return hubReattachResultMsg{
					SessionID: sessionID,
					WasViewer: false,
					Gen:       gen,
					Attempt:   attempt,
					Attached:  tookAttached,
					TookOver:  true,
				}
			}
			err = takeErr
		}
		return hubReattachResultMsg{
			SessionID: sessionID,
			WasViewer: false,
			Gen:       gen,
			Attempt:   attempt,
			Attached:  attached,
			Err:       err,
		}
	}
}

func (m *BasicStateModel) handleHubReattachRetry(msg hubReattachRetryMsg) (BasicStateModel, tea.Cmd) {
	if !m.HubReconnecting || m.HubDisconnected {
		return *m, nil
	}
	if msg.SessionID == "" || msg.SessionID != m.currentSessionID() {
		return *m, nil
	}
	if msg.Gen != 0 && msg.Gen != m.ensureRuntime().hubReattachGen {
		return *m, nil
	}
	client, ok := m.hubClient()
	if !ok {
		return *m, nil
	}
	return *m, m.reattachAfterReconnectCmd(client, msg.SessionID, msg.WasViewer, msg.Gen, msg.Attempt)
}

func (m *BasicStateModel) handleHubReattachResult(msg hubReattachResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.SessionID != "" && m.currentSessionID() != "" && msg.SessionID != m.currentSessionID() {
		return *m, nil
	}
	if msg.Gen != 0 && msg.Gen != m.ensureRuntime().hubReattachGen {
		return *m, nil
	}
	if msg.Err != nil {
		if isPermanentSessionMissingError(msg.Err) {
			m.HubReconnecting = false
			m.HubDisconnected = false
			m.HubReconnectAttempt = 0
			m.HubReconnectStartedAt = time.Time{}
			m.SessionError = fmt.Sprintf("Reconnected to hub, but session is no longer available: %v (use /sessions to attach)", msg.Err)
			m.updateTurnStatus(m.now())
			return *m, nil
		}
		// Transient error: keep HubReconnecting true and preserve HubReconnectStartedAt.
		m.HubReconnecting = true
		m.HubDisconnected = false
		if m.HubReconnectStartedAt.IsZero() {
			m.HubReconnectStartedAt = m.now()
		}
		if errors.Is(msg.Err, ErrHubDisconnected) {
			// Transport dropped again; wait for the next HubConnReconnected.
			m.updateTurnStatus(m.now())
			return *m, m.ensureActivityTick()
		}
		nextAttempt := msg.Attempt + 1
		if nextAttempt < 1 {
			nextAttempt = 1
		}
		m.HubReconnectAttempt = nextAttempt
		m.SessionError = fmt.Sprintf("Reconnected — retrying session re-attach (attempt %d)…", nextAttempt)
		m.updateTurnStatus(m.now())
		return *m, tea.Batch(
			m.ensureActivityTick(),
			hubReattachRetryCmd(msg.SessionID, msg.WasViewer, msg.Gen, nextAttempt),
		)
	}
	m.HubReconnecting = false
	m.HubDisconnected = false
	m.HubReconnectAttempt = 0
	m.HubReconnectStartedAt = time.Time{}
	postCmds, err := m.applyAttachedSession(
		msg.Attached.Attach,
		msg.Attached.Window,
		msg.Attached.HasMore,
		component.SessionBrowserRow{
			ID:        msg.SessionID,
			Directory: m.SessionDirectory,
		},
	)
	if err != nil {
		m.SessionError = fmt.Sprintf("Reconnected to hub, but session re-attach failed: %v (use /sessions to attach)", err)
		m.updateTurnStatus(m.now())
		return *m, nil
	}
	m.SessionError = ""
	m.StatusText = "Reconnected to remote hub"
	m.resize(m.ViewWidth, m.ViewHeight)
	cmds := append([]tea.Cmd{m.rewriteMainBufferCmd()}, postCmds...)
	if watchCmd := m.watchSessionCmd(msg.Attached.Attach); watchCmd != nil {
		cmds = append(cmds, watchCmd)
	}
	if syncCmd := m.syncAgentCommandsCmd(); syncCmd != nil {
		cmds = append(cmds, syncCmd)
	}
	m.SkillsLoaded = true
	if syncSkillsCmd := m.syncSessionSkillsCmd(); syncSkillsCmd != nil {
		cmds = append(cmds, syncSkillsCmd)
	}
	return *m, tea.Batch(cmds...)
}

// bashJobsSeedMsg carries one hub bash_jobs_state response back to the model.
type bashJobsSeedMsg struct {
	SessionID string
	Jobs      []wire.BashJobState
}

func (m *BasicStateModel) seedBashJobs(sessionID string) tea.Cmd {
	client, ok := m.hubClient()
	if !ok || sessionID == "" {
		return nil
	}
	return func() tea.Msg {
		state, err := client.BashJobsState(sessionID)
		if err != nil || len(state.Jobs) == 0 {
			return nil
		}
		return bashJobsSeedMsg{SessionID: sessionID, Jobs: state.Jobs}
	}
}

func (g *GlobalState) applyBashJobsSeedState(msg bashJobsSeedMsg) bool {
	if current := g.currentSessionID(); current != "" && msg.SessionID != "" && current != msg.SessionID {
		return false
	}
	for _, job := range msg.Jobs {
		g.applyBashEvent(&agent.BashEvent{
			JobID:       job.JobID,
			CallID:      job.CallID,
			Command:     job.Command,
			Description: job.Description,
			Background:  job.Background,
			State:       job.State,
			ExitCode:    job.ExitCode,
			Error:       job.Error,
			StartedAt:   job.StartedAt,
			FinishedAt:  job.FinishedAt,
			Truncated:   job.Truncated,
			Reset:       true,
			Chunks:      job.Chunks,
		})
	}
	return true
}

func (m *BasicStateModel) applyBashJobsSeed(msg bashJobsSeedMsg) (BasicStateModel, tea.Cmd) {
	if !m.applyBashJobsSeedState(msg) {
		return *m, nil
	}
	m.OutputBox.SetBashStates(m.bashWidgetStatuses())
	m.OutputBox.SetBashLiveData(m.bashLiveDataMap(m.canTerminateBash()), m.canTerminateBash())
	m.updateTurnStatus(time.Now())
	return *m, m.ensureActivityTick()
}

// subagentSeedMsg carries one hub subagents_state response back to the model.
type subagentSeedMsg struct {
	SessionID string
	Subagents []wire.SubagentSummary
}

// seedSubagentTabs fetches the hub-side subagent snapshot of a freshly attached
// session. It is nil for a client without HubClient or for an attach that
// resolved no session id.
func (m *BasicStateModel) seedSubagentTabs(sessionID string) tea.Cmd {
	client, ok := m.hubClient()
	if !ok || sessionID == "" {
		return nil
	}
	return func() tea.Msg {
		state, err := client.SubagentsState(sessionID)
		if err != nil || len(state.Subagents) == 0 {
			return nil
		}
		return subagentSeedMsg{SessionID: sessionID, Subagents: state.Subagents}
	}
}

// applySubagentSeedState seeds subagent tabs on GlobalState from a hub
// snapshot. Tabs are keyed by subagent id, so a lifecycle event that arrives
// later for the same child updates the seeded tab instead of adding a second
// one — the same ensureSubagentTab dedupe the streamed path uses.
func (g *GlobalState) applySubagentSeedState(msg subagentSeedMsg) bool {
	if current := g.currentSessionID(); current != "" && msg.SessionID != "" && current != msg.SessionID {
		return false // the attach this seed answered was superseded
	}
	for _, summary := range msg.Subagents {
		if summary.ID == "" {
			continue
		}
		tab, _ := g.ensureSubagentTab(summary.ID)
		tab.ParentID = summary.ParentID
		tab.Name = summary.Description
		if tab.Name == "" {
			tab.Name = "subagent"
		}
		tab.ProviderName = summary.ProviderName
		tab.ModelID = summary.ModelLabel
		tab.ExecutorID = summary.ExecutorID
		if tab.ExecutorID == "" {
			tab.ExecutorID = g.effectiveExecutorID()
		}
		tab.Status = agent.SubagentStatus(summary.State)
		tab.Background = summary.Background
		if summary.Setup != nil {
			setupCopy := *summary.Setup
			if setupCopy.SessionID == "" {
				setupCopy.SessionID = summary.ID
			}
			tab.Setup = &setupCopy
			if tab.Conversation != nil {
				tab.Conversation.EnsureSubagentSetup(&setupCopy)
			}
		}
		tab.Receiving = tab.Status == agent.SubagentStatusRunning || tab.Status == agent.SubagentStatusWaitingForSubagent
	}
	return true
}

func (m *BasicStateModel) applySubagentSeed(msg subagentSeedMsg) (BasicStateModel, tea.Cmd) {
	if !m.applySubagentSeedState(msg) {
		return *m, nil
	}
	m.OutputBox.SetSubagentInfos(m.subagentWidgetInfos())
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

// pageTranscript drives the in-conversation `[`/`]` tail paging: `[` fetches
// the next older page of the viewed session, `]` steps back to a newer view.
func (m *BasicStateModel) pageTranscript(delta int) (BasicStateModel, tea.Cmd) {
	paging := m.tailPaging
	if paging == nil || len(paging.pages) == 0 {
		return *m, nil
	}
	if delta < 0 {
		if !paging.hasMore {
			m.SessionError = "No older transcript pages"
			return *m, nil
		}
		client, ok := m.hubClient()
		if !ok {
			return *m, nil
		}
		before := oldestLoadedItemID(paging)
		sessionID := paging.sessionID
		return *m, func() tea.Msg {
			page, err := client.TranscriptWindow(sessionID, tuiTailLimit, before)
			if err != nil {
				return transcriptPageMsg{SessionID: sessionID, Err: err}
			}
			return transcriptPageMsg{SessionID: sessionID, Window: page.Window, HasMore: page.HasMore}
		}
	}
	if len(paging.pages) <= 1 {
		m.SessionError = "Already viewing the newest transcript page"
		return *m, nil
	}
	dropping := paging.pages[len(paging.pages)-1]
	paging.pages = paging.pages[:len(paging.pages)-1]
	// The page just dropped is older than the view's new oldest item.
	paging.hasMore = true
	dropped := make([]transcript.ItemID, 0, len(dropping.Items))
	for _, item := range dropping.Items {
		dropped = append(dropped, item.ID)
	}
	return m.rebuildTailView(dropped)
}

// applyTranscriptPage extends the paging with one fetched older page.
func (m *BasicStateModel) applyTranscriptPage(msg transcriptPageMsg) (BasicStateModel, tea.Cmd) {
	paging := m.tailPaging
	if paging == nil {
		return *m, nil
	}
	if msg.Err != nil {
		m.SessionError = "Transcript paging failed"
		return *m, nil
	}
	paging.pages = append(paging.pages, msg.Window)
	paging.hasMore = msg.HasMore
	return m.rebuildTailView(nil)
}

// rebuildTailView reconstructs the conversation from the loaded pages plus
// whatever items the session streamed live since the last rebuild. Dropped
// names the items of a page `]` just left behind: they are cut out of the
// live conversation's current snapshot instead of merging back in.
func (m *BasicStateModel) rebuildTailView(dropped []transcript.ItemID) (BasicStateModel, tea.Cmd) {
	paging := m.tailPaging
	if paging == nil || m.Conversation == nil {
		return *m, nil
	}
	live := m.Conversation.Snapshot()
	if len(dropped) > 0 {
		droppedSet := make(map[transcript.ItemID]bool, len(dropped))
		for _, id := range dropped {
			droppedSet[id] = true
		}
		kept := make([]transcript.Item, 0, len(live.Items))
		for _, item := range live.Items {
			if droppedSet[item.ID] {
				continue
			}
			kept = append(kept, item)
		}
		live.Items = kept
	}
	snapshot := mergeTailPages(paging, live)
	conversation, err := component.RestoreConversationModel(snapshot)
	if err != nil {
		m.SessionError = "Transcript paging failed"
		return *m, nil
	}
	m.Conversation = conversation
	m.bindActiveConversation(true)
	return *m, nil
}

// mergeTailPages assembles the view snapshot: loaded pages oldest-first, then
// the items the live conversation carries that no loaded page covers (turn and
// generation records follow their items).
func mergeTailPages(paging *tailPagingState, live transcript.Snapshot) transcript.Snapshot {
	seenItems := make(map[transcript.ItemID]bool)
	var items []transcript.Item
	for index := len(paging.pages) - 1; index >= 0; index-- {
		for _, item := range paging.pages[index].Items {
			if seenItems[item.ID] {
				continue
			}
			seenItems[item.ID] = true
			items = append(items, item)
		}
	}
	for _, item := range live.Items {
		if seenItems[item.ID] {
			continue
		}
		seenItems[item.ID] = true
		items = append(items, item)
	}

	snapshot := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       append([]transcript.Turn(nil), live.Turns...),
		Generations: append([]transcript.Generation(nil), live.Generations...),
		Items:       items,
	}
	seenTurns := make(map[transcript.TurnID]bool)
	for _, turn := range snapshot.Turns {
		seenTurns[turn.ID] = true
	}
	seenGenerations := make(map[transcript.GenerationID]bool)
	for _, generation := range snapshot.Generations {
		seenGenerations[generation.ID] = true
	}
	for _, page := range paging.pages {
		for _, turn := range page.Turns {
			if !seenTurns[turn.ID] {
				seenTurns[turn.ID] = true
				snapshot.Turns = append(snapshot.Turns, turn)
			}
		}
		for _, generation := range page.Generations {
			if !seenGenerations[generation.ID] {
				seenGenerations[generation.ID] = true
				snapshot.Generations = append(snapshot.Generations, generation)
			}
		}
	}
	return snapshot
}

// oldestLoadedItemID names the cursor for the next older transcript page:
// the oldest item the current view carries.
func oldestLoadedItemID(paging *tailPagingState) string {
	for index := len(paging.pages) - 1; index >= 0; index-- {
		items := paging.pages[index].Items
		if len(items) > 0 {
			return string(items[0].ID)
		}
	}
	return ""
}
