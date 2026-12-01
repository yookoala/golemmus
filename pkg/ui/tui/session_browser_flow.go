package tui

import (
	"errors"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// tuiTailLimit is the transcript_tail page size the view swap and the in-conversation
// paging use; it mirrors hub.DefaultTailLimit, the window every attach carries.
const tuiTailLimit = 500

// hubSessionClient is the hub capability surface the session browser and the
// view swap drive. *RemoteAgentClient satisfies it; local and sim clients do
// not, and /switch stays informational then.
type hubSessionClient interface {
	AttachSession(sessionID string) (wire.SessionsAttachResult, error)
	ViewSession(sessionID string) (wire.SessionsAttachResult, error)
	DetachSession(sessionID string) error
	WatchSession(attach wire.SessionsAttachResult) error
	CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error)
	TranscriptWindow(sessionID string, limit int, beforeItemID string) (wire.TranscriptTailResult, error)
	SessionsList(directory string) ([]component.SessionBrowserRow, error)
	SessionsDirectories() ([]string, error)
	SessionsScope() string
}

// hubSessionClient resolves the browsing capability from m.Agent, the same
// optional-assertion pattern sessionsScopeClient uses.
func (m *BasicStateModel) hubSessionClient() (hubSessionClient, bool) {
	client, ok := m.Agent.(hubSessionClient)
	return client, ok
}

// browserListing adapts the browser's scopes to hub listing directories: the
// current scope lists the directory of the session this connection views, and
// the all scope asks the hub for everything (an empty directory argument).
type browserListing struct{ client hubSessionClient }

func (l browserListing) SessionsList(scope string) ([]component.SessionBrowserRow, error) {
	directory := scope
	switch scope {
	case component.SessionBrowserScopeAll:
		directory = ""
	case component.SessionBrowserScopeCurrent:
		directory = l.client.SessionsScope()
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

// Hub runtime lifecycle states the session_state notification reports, and
// the view-level warnings detached and closed sessions produce.
const (
	hubSessionStateLive     = "live"
	hubSessionStateDetached = "detached"
	hubSessionStateClosed   = "closed"

	sessionDetachedWarning = "Hub session detached; grace window running"
	sessionClosedWarning   = "Hub session closed"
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

// openSessionBrowser opens the session browser popup over the current view.
func (m *BasicStateModel) openSessionBrowser() (BasicStateModel, tea.Cmd) {
	listing := component.SessionBrowserClient(noHubListing{})
	current := ""
	if client, ok := m.hubSessionClient(); ok {
		listing = browserListing{client: client}
		current = client.SessionsScope()
	}
	m.SessionBrowser = component.NewSessionBrowserModel(listing, current)
	m.SessionBrowser.Width = min(68, max(24, m.ViewWidth))
	m.SessionBrowser.Height = min(12, max(4, m.ViewHeight/2))
	m.SessionBrowserVisible = true
	m.Focus = FocusSessionBrowser
	m.InputBox.Blur()
	return *m, m.SessionBrowser.Init()
}

// closeSessionBrowser dismisses the popup.
func (m *BasicStateModel) closeSessionBrowser() (BasicStateModel, tea.Cmd) {
	m.SessionBrowserVisible = false
	m.Focus = FocusInputBox
	return *m, m.InputBox.Focus()
}

// routeSessionBrowserMsg feeds browser plumbing messages (listings, status
// lines, busy reports) into the open popup.
func (m *BasicStateModel) routeSessionBrowserMsg(msg tea.Msg) (BasicStateModel, tea.Cmd) {
	if m.SessionBrowserVisible {
		m.SessionBrowser, _ = m.SessionBrowser.Update(msg)
	}
	return *m, nil
}

// refreshBrowserRowFromSessionState applies one hub session_state notification
// to the open browser in place: the listed row's badge follows the runtime
// state the hub reports, with no re-list request. A notification for a session
// the browser does not list changes nothing; a closed runtime also drops the
// stale busy offer for that row.
func (m *BasicStateModel) refreshBrowserRowFromSessionState(state wire.SessionStateParams) {
	if !m.SessionBrowserVisible || state.SessionID == "" || state.State == "" {
		return
	}
	for index, row := range m.SessionBrowser.Rows {
		if row.ID != state.SessionID {
			continue
		}
		m.SessionBrowser.Rows[index].State = state.State
		m.SessionBrowser.Rows[index].Live = state.State != hubSessionStateClosed
		if state.State == hubSessionStateClosed && m.SessionBrowser.Busy != nil && m.SessionBrowser.Busy.ID == state.SessionID {
			m.SessionBrowser.Busy = nil
		}
		return
	}
}

// attachBrowserRow dispatches one browser attach (or viewer join). View-swap
// policy: confirming while the current session is streaming is refused with a
// status hint — no mid-turn view swap. The RPC work runs in the returned
// command and lands as sessionBrowserAttachResultMsg.
func (m *BasicStateModel) attachBrowserRow(row component.SessionBrowserRow, viewer bool) (BasicStateModel, tea.Cmd) {
	client, ok := m.hubSessionClient()
	if !ok {
		m.SessionBrowser.Status = "session attach needs a hub connection"
		return *m, nil
	}
	if m.Receiving {
		m.SessionBrowser.Status = "finish or terminate the current turn first"
		return *m, nil
	}
	m.SessionBrowserVisible = false
	m.Focus = FocusInputBox
	return *m, func() tea.Msg { return runHubAttach(client, row, viewer) }
}

// runHubAttach performs the RPC sequence of one hub attach (controller claim
// or viewer join): sessions_attach / sessions_view, then the windowed restore
// handshake for a cold row or the transcript tail for a live join, and the
// subscription re-point. The returned message carries the baseline window the
// view swap rebuilds from.
func runHubAttach(client hubSessionClient, row component.SessionBrowserRow, viewer bool) sessionBrowserAttachResultMsg {
	var attach wire.SessionsAttachResult
	var err error
	if viewer {
		attach, err = client.ViewSession(row.ID)
	} else {
		attach, err = client.AttachSession(row.ID)
	}
	msg := sessionBrowserAttachResultMsg{Row: row, Viewer: viewer, Attach: attach}
	if err != nil {
		msg.Err = err
		msg.ErrIsBusy = strings.Contains(err.Error(), "session_busy")
		return msg
	}
	if attach.SessionID == "" {
		attach.SessionID = row.ID
		msg.Attach = attach
	}
	if attach.AttachID != "" {
		// Closed row: complete the windowed restore handshake the attach
		// opened and rebuild from its committed baseline.
		committed, commitErr := client.CommitHubRestore(attach.AttachID)
		if commitErr != nil {
			msg.Err = commitErr
			return msg
		}
		msg.Window = committed.Window
		msg.HasMore = committed.TotalItems > len(committed.Window.Items)
		if attach.Session == nil {
			summary := committed.Session
			attach.Session = &summary
			msg.Attach = attach
		}
	} else {
		// Live join: the baseline is the transcript tail of the running
		// session, and the event stream is re-pointed at it.
		tail, tailErr := client.TranscriptWindow(attach.SessionID, tuiTailLimit, "")
		if tailErr != nil {
			msg.Err = tailErr
			return msg
		}
		msg.Window = tail.Window
		msg.HasMore = tail.HasMore
	}
	if watchErr := client.WatchSession(attach); watchErr != nil {
		msg.Err = watchErr
		return msg
	}
	return msg
}

// foreignResumeAttachCmd drives the existing hub attach flow for one
// attach_foreign hand-off from the agent's /sessions command (pkg/agent
// WithForeignResumeAttach): the controller claim runs the same RPC sequence a
// browser attach uses; a busy or failed attach lands as a rejected sessions
// command notice so the open selection stays retryable; a completed attach
// lands as the browser-attach result the view swap consumes.
func (g *GlobalState) foreignResumeAttachCmd(sessionID string) tea.Cmd {
	if sessionID == "" {
		return nil
	}
	client, ok := g.Agent.(hubSessionClient)
	if !ok {
		return func() tea.Msg {
			return foreignResumeNotice(sessionID, errors.New("foreign session resume needs a hub connection"))
		}
	}
	if g.Receiving {
		return func() tea.Msg {
			return foreignResumeNotice(sessionID, errors.New("finish or terminate the current turn first"))
		}
	}
	return func() tea.Msg {
		msg := runHubAttach(client, component.SessionBrowserRow{ID: sessionID}, false)
		if msg.Err != nil {
			return foreignResumeNotice(sessionID, msg.Err)
		}
		return msg
	}
}

// foreignResumeNotice renders one failed foreign resume as a rejected
// sessions command event through the regular command-notice path; the busy
// refusal keeps the hub's session_busy reason in its message.
func foreignResumeNotice(sessionID string, err error) agentEventMsg {
	code := "attach_failed"
	if strings.Contains(err.Error(), "session_busy") {
		code = "session_busy"
	}
	return agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: "foreign-resume", Name: agent.CommandSessions,
			Status: agent.CommandStatusRejected, Code: code,
			Message: fmt.Sprintf("resume session %s: %v", sessionID, err),
		},
	}}
}

// completeBrowserAttach applies a successful attach as a view swap: the
// conversation is rebuilt from the baseline window, the paging state starts
// from it, and a refused busy attach reopens the browser with the viewer
// offer up.
func (m *BasicStateModel) completeBrowserAttach(msg sessionBrowserAttachResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.Err != nil {
		m.SessionBrowserVisible = true
		m.Focus = FocusSessionBrowser
		if msg.ErrIsBusy {
			m.SessionBrowser, _ = m.SessionBrowser.Update(component.SessionBrowserBusyMsg{SessionID: msg.Row.ID})
			return *m, nil
		}
		m.SessionBrowser.Status = fmt.Sprintf("attach failed: %v", msg.Err)
		return *m, nil
	}
	conversation, err := component.RestoreConversationModel(wire.SnapshotFromWindow(msg.Window))
	if err != nil {
		m.SessionError = "Conversation session switch failed"
		return *m, nil
	}
	m.Conversation = conversation
	m.Subagents = nil
	m.ActiveTabID = ""
	title := msg.Row.Title
	if msg.Attach.Session != nil && msg.Attach.Session.Title != "" {
		title = msg.Attach.Session.Title
	}
	if title != "" {
		m.SessionTitle = title
	}
	m.SessionRole = msg.Attach.Role
	m.SessionState = "live"
	m.tailPaging = &tailPagingState{
		sessionID: msg.Attach.SessionID,
		pages:     []wire.Window{msg.Window},
		hasMore:   msg.HasMore,
	}
	m.bindActiveConversation(true)
	m.OutputBox.Title = m.SessionTitle
	m.resize(m.ViewWidth, m.ViewHeight)
	// The browser stole key routing and blurred the prompt bar; a completed
	// attach must hand both back or typed turns land nowhere.
	m.Focus = FocusInputBox
	// A session whose children started before this connection joined has no
	// lifecycle events in the journal the connection replayed; ask the hub for
	// its subagent snapshot so the tabs are there from the first frame.
	return *m, tea.Batch(m.InputBox.Focus(), m.seedSubagentTabs(msg.Attach.SessionID))
}

// subagentSnapshotClient is the optional hub seam that reports a session's
// subagent snapshot. *RemoteAgentClient carries it; sim and local clients do
// not, and their subagent tabs keep arriving through streamed events.
type subagentSnapshotClient interface {
	SubagentsState(sessionID string) (wire.SubagentsStateResult, error)
}

// subagentSeedMsg carries one hub subagents_state response back to the model.
type subagentSeedMsg struct {
	SessionID string
	Subagents []wire.SubagentSummary
}

// seedSubagentTabs fetches the hub-side subagent snapshot of a freshly attached
// session. It is nil for a client without the seam (the sim/local paths stream
// lifecycle events instead) and for an attach that resolved no session id.
func (m *BasicStateModel) seedSubagentTabs(sessionID string) tea.Cmd {
	client, ok := m.Agent.(subagentSnapshotClient)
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

// applySubagentSeed seeds subagent tabs from a hub snapshot. Tabs are keyed by
// subagent id, so a lifecycle event that arrives later for the same child
// updates the seeded tab instead of adding a second one — the same
// ensureSubagentTab dedupe the streamed path uses.
func (m *BasicStateModel) applySubagentSeed(msg subagentSeedMsg) (BasicStateModel, tea.Cmd) {
	if paging := m.tailPaging; paging != nil && msg.SessionID != "" && paging.sessionID != msg.SessionID {
		return *m, nil // the attach this seed answered was superseded
	}
	for _, summary := range msg.Subagents {
		if summary.ID == "" {
			continue
		}
		tab, _ := m.ensureSubagentTab(summary.ID)
		tab.ParentID = summary.ParentID
		tab.Name = summary.Description
		if tab.Name == "" {
			tab.Name = "subagent"
		}
		tab.ProviderName = summary.ProviderName
		tab.ModelID = summary.ModelLabel
		tab.ExecutorID = summary.ExecutorID
		if tab.ExecutorID == "" {
			tab.ExecutorID = m.effectiveExecutorID()
		}
		tab.Status = agent.SubagentStatus(summary.State)
		tab.Receiving = tab.Status == agent.SubagentStatusRunning || tab.Status == agent.SubagentStatusWaitingForSubagent
	}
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
		client, ok := m.hubSessionClient()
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
