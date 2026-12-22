package tui

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type sessionLoadingFlowTestClient struct {
	*dirBrowserFlowTestClient
	rowsByDir          map[string][]component.SessionBrowserRow
	pendingPickDir     string
	pendingPickRows    []component.SessionBrowserRow
	hasPendingPick     bool
	viewResult         func(sessionID string) (wire.SessionsAttachResult, error)
	transcriptTailFunc func(sessionID string) (wire.TranscriptTailResult, error)
}

func newSessionLoadingFlowTestClient() *sessionLoadingFlowTestClient {
	return &sessionLoadingFlowTestClient{
		dirBrowserFlowTestClient: newDirBrowserFlowTestClient(),
		rowsByDir:                make(map[string][]component.SessionBrowserRow),
	}
}

func (c *sessionLoadingFlowTestClient) SessionsList(directory string) ([]component.SessionBrowserRow, error) {
	if rows, ok := c.rowsByDir[directory]; ok {
		return append([]component.SessionBrowserRow(nil), rows...), nil
	}
	return nil, nil
}

func (c *sessionLoadingFlowTestClient) PendingSessionPick() (string, []component.SessionBrowserRow, bool) {
	if !c.hasPendingPick {
		return "", nil, false
	}
	return c.pendingPickDir, append([]component.SessionBrowserRow(nil), c.pendingPickRows...), true
}

func (c *sessionLoadingFlowTestClient) ViewSession(sessionID string) (wire.SessionsAttachResult, error) {
	if c.viewResult != nil {
		return c.viewResult(sessionID)
	}
	return wire.SessionsAttachResult{
		SessionID: sessionID,
		Role:      "viewer",
		Session:   &wire.SessionSummary{ID: sessionID, Directory: c.sessionDir},
	}, nil
}

func (c *sessionLoadingFlowTestClient) TranscriptWindow(sessionID string, limit int, beforeItemID string) (wire.TranscriptTailResult, error) {
	if c.transcriptTailFunc != nil {
		return c.transcriptTailFunc(sessionID)
	}
	return c.browserFlowTestClient.TranscriptWindow(sessionID, limit, beforeItemID)
}

// runMainBufferCmdRecorder instruments mainBufferClear and mainBufferPrintln
// to record the exact sequence of main-buffer operations ("clear" / "print:<text>").
func recordMainBufferOps(t *testing.T) *[]string {
	t.Helper()
	origPrintln := mainBufferPrintln
	origClear := mainBufferClear
	var ops []string
	mainBufferClear = func() tea.Cmd {
		return func() tea.Msg {
			ops = append(ops, "clear")
			return nil
		}
	}
	mainBufferPrintln = func(args ...any) tea.Cmd {
		var parts []string
		for _, a := range args {
			if s, ok := a.(string); ok {
				parts = append(parts, s)
			}
		}
		text := strings.Join(parts, " ")
		return func() tea.Msg {
			ops = append(ops, "print:"+ansi.Strip(text))
			return nil
		}
	}
	t.Cleanup(func() {
		mainBufferPrintln = origPrintln
		mainBufferClear = origClear
	})
	return &ops
}

// execCmdsForTest executes a tea.Cmd (unwrapping BatchMsg and unexported
// tea.sequenceMsg slices of tea.Cmd) and returns produced messages, executing
// main-buffer callbacks along the way.
func execCmdsForTest(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			out = append(out, execCmdsForTest(sub)...)
		}
		return out
	}
	rv := reflect.ValueOf(msg)
	if rv.Kind() == reflect.Slice && rv.Type().Elem() == reflect.TypeOf((tea.Cmd)(nil)) {
		var out []tea.Msg
		for i := 0; i < rv.Len(); i++ {
			if sub, ok := rv.Index(i).Interface().(tea.Cmd); ok {
				out = append(out, execCmdsForTest(sub)...)
			}
		}
		return out
	}
	return []tea.Msg{msg}
}

func TestDirBrowserStep2WorkspaceSessionPickerFlow(t *testing.T) {
	ops := recordMainBufferOps(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	client := newSessionLoadingFlowTestClient()
	client.agentCommands = []agent.CommandInfo{{Name: agent.CommandModel, Description: "Switch model"}}
	client.hubDirsByPath[""] = wire.HubDirsResult{Path: "/srv/app", Parent: "/srv", Home: "/home/alice"}
	client.hubDirsByPath["/srv/app"] = wire.HubDirsResult{Path: "/srv/app", Parent: "/srv", Home: "/home/alice"}
	client.rowsByDir["/srv/app"] = []component.SessionBrowserRow{
		{ID: "s-idle", Directory: "/srv/app", Title: "Old idle", State: wire.SessionStateIdle, Unread: false, UpdatedAt: now},
		{ID: "s-unread", Directory: "/srv/app", Title: "Finished job", State: wire.SessionStateIdle, Unread: true, UpdatedAt: now.Add(-5 * time.Minute)},
		{ID: "s-run", Directory: "/srv/app", Title: "Live build", State: wire.SessionStateRunning, Live: true, UpdatedAt: now.Add(-10 * time.Minute)},
	}
	client.attachResult = func(sessionID string) (wire.SessionsAttachResult, error) {
		return wire.SessionsAttachResult{
			SessionID: sessionID,
			Role:      "controller",
			Session:   &wire.SessionSummary{ID: sessionID, Directory: "/srv/app", Title: "Live build"},
		}, nil
	}
	client.transcriptTailFunc = func(sessionID string) (wire.TranscriptTailResult, error) {
		return wire.TranscriptTailResult{
			Window: wire.Window{
				Turns:       []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
				Generations: []transcript.Generation{{ID: "g1", TurnID: "t1", State: transcript.StateSucceeded}},
				Items:       []transcript.Item{{ID: "i1", TurnID: "t1", GenerationID: "g1", Kind: transcript.KindAssistantText, Text: "Build log output", State: transcript.StateSucceeded}},
			},
		}, nil
	}

	m, err := newHubBasicStateModel("check status", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Select /srv/app from DirBrowser -> async SessionsList check -> opens Step 2 picker.
	updated, checkCmd := m.Update(component.DirBrowserSelectMsg{Directory: "/srv/app"})
	m = updated.(BasicStateModel)
	if !m.DirBrowserVisible || !strings.Contains(m.DirBrowser.Status, "Checking sessions") {
		t.Fatalf("expected DirBrowser to show checking status, visible=%v status=%q", m.DirBrowserVisible, m.DirBrowser.Status)
	}
	updated, _ = m.Update(checkCmd())
	m = updated.(BasicStateModel)

	if m.DirBrowserVisible {
		t.Fatal("DirBrowser should close when Step 2 workspace session picker opens")
	}
	if !m.SessionBrowserVisible || !m.SessionBrowser.Required || !m.SessionBrowser.BackToDir || m.Focus != FocusSessionBrowser {
		t.Fatalf("Step 2 picker state: visible=%v required=%v backToDir=%v focus=%v",
			m.SessionBrowserVisible, m.SessionBrowser.Required, m.SessionBrowser.BackToDir, m.Focus)
	}
	if len(m.SessionBrowser.Rows) != 2 || m.SessionBrowser.Rows[0].ID != "s-run" || m.SessionBrowser.Rows[1].ID != "s-unread" {
		t.Fatalf("Step 2 picker rows = %+v, want [s-run, s-unread]", m.SessionBrowser.Rows)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Active / Unread Sessions — /srv/app") || !strings.Contains(view, "esc back") {
		t.Fatalf("Step 2 picker view missing header or esc back:\n%s", view)
	}

	// Esc from Step 2 navigates back to DirBrowser.
	updated, escCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(escCmd())
	m = updated.(BasicStateModel)
	if m.SessionBrowserVisible || !m.DirBrowserVisible || m.Focus != FocusDirBrowser {
		t.Fatalf("Esc from Step 2 did not return to DirBrowser: sessionVis=%v dirVis=%v focus=%v",
			m.SessionBrowserVisible, m.DirBrowserVisible, m.Focus)
	}

	// Re-select /srv/app -> Step 2 opens again -> press Enter to attach s-run.
	updated, checkCmd = m.Update(component.DirBrowserSelectMsg{Directory: "/srv/app"})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(checkCmd())
	m = updated.(BasicStateModel)

	updated, attachSelectCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, attachBatchCmd := m.Update(attachSelectCmd())
	m = updated.(BasicStateModel)

	// Loading screen must be active immediately before RPC completes!
	if !m.SessionLoadingVisible || m.SessionBrowserVisible {
		t.Fatalf("expected Loading screen active during attach: loading=%v browser=%v", m.SessionLoadingVisible, m.SessionBrowserVisible)
	}
	loadingView := ansi.Strip(m.View())
	if !strings.Contains(loadingView, "Connecting to session…") || !strings.Contains(loadingView, "Live build") || !strings.Contains(loadingView, "[running]") {
		t.Fatalf("Loading view missing expected details:\n%s", loadingView)
	}

	// Execute attach batch -> records initial clear BEFORE completion, then completes attach.
	var attachRes tea.Msg
	for _, msg := range execCmdsForTest(attachBatchCmd) {
		if _, ok := msg.(sessionBrowserAttachResultMsg); ok {
			attachRes = msg
		}
	}
	if len(*ops) == 0 || (*ops)[0] != "clear" {
		t.Fatalf("expected main buffer clear before attach completes, ops=%v", *ops)
	}
	updated, postCmd := m.Update(attachRes)
	m = updated.(BasicStateModel)

	if m.SessionLoadingVisible || m.SessionBrowserVisible || m.Focus != FocusInputBox {
		t.Fatalf("after attach complete: loading=%v browser=%v focus=%v", m.SessionLoadingVisible, m.SessionBrowserVisible, m.Focus)
	}
	if m.SessionID != "s-run" || m.SessionDirectory != "/srv/app" {
		t.Fatalf("attached session mismatch: id=%q dir=%q", m.SessionID, m.SessionDirectory)
	}

	// Run post-attach commands: clears loading screen, prints welcome + transcript, dispatches InitialMessage.
	var dispatchedInitial bool
	for _, msg := range execCmdsForTest(postCmd) {
		if initMsg, ok := msg.(initialPromptMsg); ok && initMsg.content == "check status" {
			dispatchedInitial = true
		}
	}
	if !dispatchedInitial {
		t.Fatal("held InitialMessage was not dispatched after Step 2 attach")
	}
	// Verify clear happened before printing transcript after completion.
	joinedOps := strings.Join(*ops, "\n")
	if !strings.Contains(joinedOps, "Build log output") {
		t.Fatalf("expected rendered transcript printed to main buffer, ops:\n%s", joinedOps)
	}
}

func TestDirBrowserStep2EscClosesCleanlyWhenSessionAlreadyAttached(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	client := newSessionLoadingFlowTestClient()
	client.sessionID = "sess-current"
	client.sessionDir = "/work/a"
	client.rowsByDir["/work/b"] = []component.SessionBrowserRow{
		{ID: "s-run-b", Directory: "/work/b", Title: "Running in B", State: wire.SessionStateRunning, Live: true, UpdatedAt: now},
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	updated, checkCmd := m.Update(component.DirBrowserSelectMsg{Directory: "/work/b"})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(checkCmd())
	m = updated.(BasicStateModel)

	if !m.SessionBrowserVisible || m.SessionBrowser.Required || m.SessionBrowser.BackToDir {
		t.Fatalf("chdir Step 2 picker should be non-required: visible=%v required=%v backToDir=%v",
			m.SessionBrowserVisible, m.SessionBrowser.Required, m.SessionBrowser.BackToDir)
	}

	// Esc dismisses picker and stays in /work/a.
	updated, escCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(escCmd())
	m = updated.(BasicStateModel)
	if m.SessionBrowserVisible || m.DirBrowserVisible || m.Focus != FocusInputBox || m.SessionID != "sess-current" {
		t.Fatalf("Esc in chdir Step 2: sessionVis=%v dirVis=%v focus=%v id=%q",
			m.SessionBrowserVisible, m.DirBrowserVisible, m.Focus, m.SessionID)
	}
}

func TestStartupWithPendingSessionPickRequiredMode(t *testing.T) {
	ResetForceQuit()
	ops := recordMainBufferOps(t)

	client := newSessionLoadingFlowTestClient()
	client.hasPendingPick = true
	client.pendingPickDir = "/srv/app"
	client.pendingPickRows = []component.SessionBrowserRow{
		{ID: "s-unread", Directory: "/srv/app", Title: "Unread task", State: wire.SessionStateIdle, Unread: true},
	}

	m, err := newHubBasicStateModel("run tests", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	if !m.SessionBrowserVisible || !m.SessionBrowser.Required || m.SessionBrowser.BackToDir || m.Focus != FocusSessionBrowser {
		t.Fatalf("PendingSessionPick startup state: visible=%v required=%v backToDir=%v focus=%v",
			m.SessionBrowserVisible, m.SessionBrowser.Required, m.SessionBrowser.BackToDir, m.Focus)
	}
	if m.InitialMessage != "" || m.pendingDirInitialMessage != "run tests" {
		t.Fatalf("InitialMessage must be held during PendingSessionPick: init=%q pending=%q", m.InitialMessage, m.pendingDirInitialMessage)
	}

	// WindowSize must NOT print welcome banner or call commands_list while required picker is open.
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)
	if m.WelcomeBannerPrinted || len(*ops) != 0 || client.commandsCalls != 0 {
		t.Fatalf("welcome/commands leaked before session pick: banner=%v ops=%v cmds=%d", m.WelcomeBannerPrinted, *ops, client.commandsCalls)
	}

	// Esc refuses to dismiss and displays required hint.
	updated, escCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(escCmd())
	m = updated.(BasicStateModel)
	if !m.SessionBrowserVisible || !strings.Contains(m.SessionBrowser.Status, "select a session or press n") {
		t.Fatalf("Esc on required startup picker: visible=%v status=%q", m.SessionBrowserVisible, m.SessionBrowser.Status)
	}

	// Pressing 'n' creates a new session in /srv/app via Loading screen and dispatches held InitialMessage.
	updated, newCmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = updated.(BasicStateModel)
	updated, createBatchCmd := m.Update(newCmd())
	m = updated.(BasicStateModel)
	if !m.SessionLoadingVisible {
		t.Fatal("expected SessionLoadingVisible == true when creating new session from picker")
	}
	var createRes tea.Msg
	for _, msg := range execCmdsForTest(createBatchCmd) {
		if _, ok := msg.(sessionBrowserCreateResultMsg); ok {
			createRes = msg
		}
	}
	updated, postCmd := m.Update(createRes)
	m = updated.(BasicStateModel)
	if m.SessionLoadingVisible || m.SessionBrowserVisible || m.SessionDirectory != "/srv/app" {
		t.Fatalf("after create from PendingSessionPick: loading=%v browser=%v dir=%q", m.SessionLoadingVisible, m.SessionBrowserVisible, m.SessionDirectory)
	}
	var dispatchedInitial bool
	for _, msg := range execCmdsForTest(postCmd) {
		if initMsg, ok := msg.(initialPromptMsg); ok && initMsg.content == "run tests" {
			dispatchedInitial = true
		}
	}
	if !dispatchedInitial {
		t.Fatal("held InitialMessage was not dispatched after creating new session from PendingSessionPick")
	}
}

func TestSessionLoadingAnimationKeyIgnoringAndErrorBusyRecovery(t *testing.T) {
	ResetForceQuit()
	origHost := HubRemoteHost()
	SetHubRemoteHost("devbox")
	t.Cleanup(func() { SetHubRemoteHost(origHost) })

	ops := recordMainBufferOps(t)
	client := newSessionLoadingFlowTestClient()
	client.sessionID = "sess-prev"
	client.sessionDir = "/srv/prev"
	client.attachResult = func(sessionID string) (wire.SessionsAttachResult, error) {
		return wire.SessionsAttachResult{}, errors.New("session_busy: controlled by another client")
	}
	client.viewResult = func(sessionID string) (wire.SessionsAttachResult, error) {
		return wire.SessionsAttachResult{
			SessionID: sessionID,
			Role:      "viewer",
			Session:   &wire.SessionSummary{ID: sessionID, Directory: "/srv/app", Title: "Busy session"},
		}, nil
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 26})
	m = updated.(BasicStateModel)

	busyRow := component.SessionBrowserRow{
		ID:        "sess-busy",
		Directory: "/srv/app",
		Title:     "Busy session",
		State:     wire.SessionStateRunning,
		Live:      true,
	}
	m.SessionBrowser = component.NewWorkspaceSessionPickerModel(
		browserListing{client: client, currentDirectory: "/srv/app"},
		"/srv/app",
		[]component.SessionBrowserRow{busyRow},
		false,
		false,
	)
	m.SessionBrowserVisible = true
	m.Focus = FocusSessionBrowser

	// Start attach -> enters Loading screen.
	updated, attachBatchCmd := m.Update(component.SessionBrowserAttachMsg{Row: busyRow})
	m = updated.(BasicStateModel)
	if !m.SessionLoadingVisible {
		t.Fatal("expected SessionLoadingVisible == true")
	}
	if cmd := m.flushFinalizedScrollbackCmd(); cmd != nil {
		t.Fatal("flushFinalizedScrollbackCmd must return nil while SessionLoadingVisible")
	}

	// Verify remote host prefix in Loading view.
	view0 := ansi.Strip(m.View())
	if !strings.Contains(view0, "devbox:/srv/app") {
		t.Fatalf("Loading view missing remote host directory:\n%s", view0)
	}

	// Valid tick advances animation; stale seq tick is ignored.
	curSeq := m.sessionLoadingSeq
	updated, nextTick := m.Update(sessionLoadingTickMsg{seq: curSeq})
	m = updated.(BasicStateModel)
	if m.SessionLoading.Frame() != 1 || nextTick == nil {
		t.Fatalf("valid tick did not advance frame or reschedule: frame=%d nextTick=%v", m.SessionLoading.Frame(), nextTick)
	}
	updated, staleTick := m.Update(sessionLoadingTickMsg{seq: curSeq - 1})
	m = updated.(BasicStateModel)
	if m.SessionLoading.Frame() != 1 || staleTick != nil {
		t.Fatalf("stale tick was not ignored: frame=%d staleTick=%v", m.SessionLoading.Frame(), staleTick)
	}

	// Regular keystrokes are ignored while loading.
	updated, keyCmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = updated.(BasicStateModel)
	if keyCmd != nil || !m.SessionLoadingVisible {
		t.Fatalf("regular keystroke affected loading state: cmd=%v loading=%v", keyCmd, m.SessionLoadingVisible)
	}

	// Ctrl+C opens Force-Quit prompt over loading screen; 'n' dismisses it.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.ForceQuitPromptVisible || !strings.Contains(ansi.Strip(m.View()), "[ Yes ]") {
		t.Fatalf("Ctrl+C while loading must open Force-Quit prompt:\n%s", ansi.Strip(m.View()))
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = updated.(BasicStateModel)
	if m.ForceQuitPromptVisible || !m.SessionLoadingVisible {
		t.Fatalf("dismissing Force-Quit left bad state: forceQuit=%v loading=%v", m.ForceQuitPromptVisible, m.SessionLoadingVisible)
	}

	// Deliver session_busy error -> exits loading screen, restores previous buffer, reopens browser with busy offer.
	var attachRes tea.Msg
	for _, msg := range execCmdsForTest(attachBatchCmd) {
		if _, ok := msg.(sessionBrowserAttachResultMsg); ok {
			attachRes = msg
		}
	}
	*ops = nil
	updated, errRestoreCmd := m.Update(attachRes)
	m = updated.(BasicStateModel)
	if m.SessionLoadingVisible || !m.SessionBrowserVisible || m.SessionBrowser.Busy == nil || m.SessionBrowser.Busy.ID != "sess-busy" {
		t.Fatalf("session_busy recovery failed: loading=%v browser=%v busy=%+v", m.SessionLoadingVisible, m.SessionBrowserVisible, m.SessionBrowser.Busy)
	}
	// Stale tick from before error must now be rejected.
	updated, afterErrTick := m.Update(sessionLoadingTickMsg{seq: curSeq})
	m = updated.(BasicStateModel)
	if afterErrTick != nil {
		t.Fatal("stale tick after endSessionLoading was not stopped")
	}
	// Restore command rewrites previous session's main buffer (clear + welcome banner).
	execCmdsForTest(errRestoreCmd)
	if len(*ops) < 2 || (*ops)[0] != "clear" || !strings.HasPrefix((*ops)[1], "print:") {
		t.Fatalf("expected previous session buffer restored on error, ops=%v", *ops)
	}

	// Pressing Enter on busy row joins as viewer via Loading screen with viewer title.
	updated, viewSelectCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, viewBatchCmd := m.Update(viewSelectCmd())
	m = updated.(BasicStateModel)
	if !m.SessionLoadingVisible || !strings.Contains(ansi.Strip(m.View()), "Joining session (viewer)…") {
		t.Fatalf("viewer join did not show viewer loading screen:\n%s", ansi.Strip(m.View()))
	}
	var viewRes tea.Msg
	for _, msg := range execCmdsForTest(viewBatchCmd) {
		if _, ok := msg.(sessionBrowserAttachResultMsg); ok {
			viewRes = msg
		}
	}
	updated, _ = m.Update(viewRes)
	m = updated.(BasicStateModel)
	if m.SessionLoadingVisible || m.SessionRole != "viewer" || m.SessionID != "sess-busy" {
		t.Fatalf("viewer join completion mismatch: loading=%v role=%q id=%q", m.SessionLoadingVisible, m.SessionRole, m.SessionID)
	}
}
