package tui

import (
	"errors"
	"os"
	"path/filepath"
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

type dirBrowserFlowTestClient struct {
	*browserFlowTestClient
	sessionID       string
	sessionDir      string
	pendingResume   bool
	hubDirsCalls    []wire.HubDirsParams
	hubDirsByPath   map[string]wire.HubDirsResult
	hubDirsErrs     map[string]error
	hubRecentCalls  int
	hubRecentResult wire.HubRecentDirsResult
	hubRecentErr    error
	hubMkdirCalls   []wire.HubMkdirParams
	hubMkdirFunc    func(params wire.HubMkdirParams) (wire.HubMkdirResult, error)
	createCalls     []string
	createResult    func(dir string) (wire.SessionsAttachResult, error)
	watchCalls      []wire.SessionsAttachResult
	newestByDir     map[string]wire.SessionSummary
	newestCalls     []string
	attachResult    func(sessionID string) (wire.SessionsAttachResult, error)
	commitResult    func(attachID string) (wire.PrepareRestoreResult, error)
	sentRequests    []*agent.Request
	commandsCalls   int
	agentCommands   []agent.CommandInfo
}

func newDirBrowserFlowTestClient() *dirBrowserFlowTestClient {
	return &dirBrowserFlowTestClient{
		browserFlowTestClient: &browserFlowTestClient{},
		hubDirsByPath:         make(map[string]wire.HubDirsResult),
		hubDirsErrs:           make(map[string]error),
		newestByDir:           make(map[string]wire.SessionSummary),
	}
}

func (c *dirBrowserFlowTestClient) Subscribe() (<-chan *agent.Event, func()) {
	ch := make(chan *agent.Event)
	close(ch)
	return ch, func() {}
}

func (c *dirBrowserFlowTestClient) Send(req *agent.Request) error {
	c.sentRequests = append(c.sentRequests, req)
	return nil
}

func (c *dirBrowserFlowTestClient) Commands() []agent.CommandInfo {
	c.commandsCalls++
	return c.agentCommands
}

func (c *dirBrowserFlowTestClient) SessionID() string {
	return c.sessionID
}

func (c *dirBrowserFlowTestClient) SessionDirectory() string {
	return c.sessionDir
}

func (c *dirBrowserFlowTestClient) PendingResume() bool {
	return c.pendingResume
}

func (c *dirBrowserFlowTestClient) HubDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	c.hubDirsCalls = append(c.hubDirsCalls, params)
	if err, ok := c.hubDirsErrs[params.Path]; ok {
		return wire.HubDirsResult{}, err
	}
	if res, ok := c.hubDirsByPath[params.Path]; ok {
		return res, nil
	}
	return wire.HubDirsResult{}, errors.New("no such directory: " + params.Path)
}

func (c *dirBrowserFlowTestClient) HubRecentDirs() (wire.HubRecentDirsResult, error) {
	c.hubRecentCalls++
	if c.hubRecentErr != nil {
		return wire.HubRecentDirsResult{}, c.hubRecentErr
	}
	return c.hubRecentResult, nil
}

func (c *dirBrowserFlowTestClient) HubMkdir(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
	c.hubMkdirCalls = append(c.hubMkdirCalls, params)
	if c.hubMkdirFunc != nil {
		return c.hubMkdirFunc(params)
	}
	return wire.HubMkdirResult{Path: filepath.Join(params.Parent, params.Name)}, nil
}

func (c *dirBrowserFlowTestClient) CreateSession(directory string) (wire.SessionsAttachResult, error) {
	c.createCalls = append(c.createCalls, directory)
	if c.createResult != nil {
		res, err := c.createResult(directory)
		if err == nil {
			c.sessionID = res.SessionID
			c.sessionDir = directory
		}
		return res, err
	}
	id := "sess-" + strings.ReplaceAll(strings.Trim(directory, "/"), "/", "-")
	c.sessionID = id
	c.sessionDir = directory
	return wire.SessionsAttachResult{
		SessionID: id,
		Role:      "controller",
		Session:   &wire.SessionSummary{ID: id, Directory: directory},
	}, nil
}

func (c *dirBrowserFlowTestClient) WatchSession(attach wire.SessionsAttachResult) (wire.EventsSubscribeResult, error) {
	c.watchCalls = append(c.watchCalls, attach)
	return wire.EventsSubscribeResult{AttachSeq: attach.AttachSeq}, nil
}

func (c *dirBrowserFlowTestClient) NewestAvailableSession(directory string) (wire.SessionSummary, bool, error) {
	c.newestCalls = append(c.newestCalls, directory)
	summary, ok := c.newestByDir[directory]
	return summary, ok, nil
}

func (c *dirBrowserFlowTestClient) AttachSession(sessionID string) (wire.SessionsAttachResult, error) {
	if c.attachResult != nil {
		return c.attachResult(sessionID)
	}
	return c.browserFlowTestClient.AttachSession(sessionID)
}

func (c *dirBrowserFlowTestClient) CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error) {
	if c.commitResult != nil {
		return c.commitResult(attachID)
	}
	return c.browserFlowTestClient.CommitHubRestore(attachID)
}

// completeDirSwitchCmd runs the async directory switch command chain
// (dirSessionsCheckResultMsg -> optional Loading batch -> dirBrowserSwitchResultMsg)
// and returns the updated model plus the final post-switch command.
func completeDirSwitchCmd(t *testing.T, m BasicStateModel, cmd tea.Cmd) (BasicStateModel, tea.Cmd) {
	t.Helper()
	var lastPostCmd tea.Cmd
	pending := []tea.Cmd{cmd}
	for len(pending) > 0 {
		next := pending[0]
		pending = pending[1:]
		if next == nil {
			continue
		}
		for _, msg := range collectBatchMsgs(next) {
			switch msg.(type) {
			case dirSessionsCheckResultMsg:
				updated, follow := m.Update(msg)
				m = updated.(BasicStateModel)
				if follow != nil {
					pending = append(pending, follow)
				}
			case dirBrowserSwitchResultMsg:
				updated, follow := m.Update(msg)
				m = updated.(BasicStateModel)
				lastPostCmd = follow
			}
		}
	}
	return m, lastPostCmd
}

func TestDirBrowserAutoOpensOnStartupWithoutDirectoryAndHoldsInitialMessage(t *testing.T) {
	origHost := HubRemoteHost()
	SetHubRemoteHost("devbox")
	t.Cleanup(func() { SetHubRemoteHost(origHost) })

	origPrintln := mainBufferPrintln
	origClear := mainBufferClear
	var printed []string
	mainBufferPrintln = func(args ...any) tea.Cmd {
		for _, a := range args {
			if s, ok := a.(string); ok {
				printed = append(printed, s)
			}
		}
		return nil
	}
	mainBufferClear = func() tea.Cmd { return nil }
	t.Cleanup(func() {
		mainBufferPrintln = origPrintln
		mainBufferClear = origClear
	})

	client := newDirBrowserFlowTestClient()
	client.agentCommands = []agent.CommandInfo{{Name: agent.CommandModel, Description: "Switch model"}}
	client.hubDirsByPath[""] = wire.HubDirsResult{
		Path:   "/home/alice",
		Parent: "/home",
		Home:   "/home/alice",
		Entries: []wire.HubDirEntry{
			{Name: "project", Path: "/home/alice/project"},
		},
	}
	client.hubDirsByPath["/home/alice/project"] = wire.HubDirsResult{
		Path:   "/home/alice/project",
		Parent: "/home/alice",
		Home:   "/home/alice",
	}

	m, err := newHubBasicStateModel("hello remote", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	if !m.DirBrowserVisible || !m.DirBrowser.Required || m.Focus != FocusDirBrowser {
		t.Fatalf("startup without dir: visible=%v required=%v focus=%v", m.DirBrowserVisible, m.DirBrowser.Required, m.Focus)
	}
	if m.InitialMessage != "" || m.pendingDirInitialMessage != "hello remote" {
		t.Fatalf("initial message must be held until dir selection: InitialMessage=%q pending=%q", m.InitialMessage, m.pendingDirInitialMessage)
	}

	// WindowSize before directory selection must not emit welcome banner with local cwd.
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)
	if m.WelcomeBannerPrinted || len(printed) != 0 {
		t.Fatalf("welcome banner must not print before directory selection: printed=%v", printed)
	}
	if client.commandsCalls != 0 {
		t.Fatalf("commands_list must not run before session exists, calls=%d", client.commandsCalls)
	}

	// Init() must fetch hub $HOME and must NOT emit initialPromptMsg yet.
	var loadedMsg component.DirBrowserLoadedMsg
	var gotLoaded bool
	for _, msg := range collectBatchMsgs(m.Init()) {
		if _, isInitial := msg.(initialPromptMsg); isInitial {
			t.Fatal("Init() dispatched initialPromptMsg before directory was selected")
		}
		if loaded, ok := msg.(component.DirBrowserLoadedMsg); ok {
			loadedMsg = loaded
			gotLoaded = true
		}
	}
	if !gotLoaded {
		t.Fatal("Init() did not emit DirBrowserLoadedMsg for hub $HOME")
	}
	if len(client.hubDirsCalls) != 1 || client.hubDirsCalls[0].Path != "" {
		t.Fatalf("HubDirs calls = %+v, want single empty-path call", client.hubDirsCalls)
	}

	updated, _ = m.Update(loadedMsg)
	m = updated.(BasicStateModel)

	// Verify inline layout: DirBrowser appears below InputBox and above footer.
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Directory — ~") || !strings.Contains(view, "✓ Use this directory") || !strings.Contains(view, "project/") {
		t.Fatalf("View() missing inline DirBrowser content:\n%s", view)
	}
	lines := strings.Split(view, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[len(lines)-1]) != "-" {
		t.Fatalf("View() missing footer below DirBrowser:\n%s", view)
	}

	// Esc while Required must NOT close browser and must show required notification.
	updated, escCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if escCmd != nil {
		t.Fatalf("Esc in required mode returned unexpected cmd: %v", escCmd)
	}
	if !m.DirBrowserVisible || m.Focus != FocusDirBrowser {
		t.Fatalf("Esc closed required DirBrowser: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}
	if !strings.Contains(ansi.Strip(m.View()), component.DirBrowserRequiredNotice) {
		t.Fatalf("View() missing required Esc notice:\n%s", ansi.Strip(m.View()))
	}

	// Navigate to project/ (row 0 = Use current, row 1 = + New directory, row 2 = .., row 3 = project/) and descend.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	updated, loadCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	if loadCmd == nil {
		t.Fatal("Enter on project/ did not emit load command")
	}
	updated, fetchCmd := m.Update(loadCmd())
	m = updated.(BasicStateModel)
	updated, _ = m.Update(fetchCmd())
	m = updated.(BasicStateModel)
	if m.DirBrowser.Path != "/home/alice/project" {
		t.Fatalf("DirBrowser.Path = %q, want /home/alice/project", m.DirBrowser.Path)
	}

	// Confirm "✓ Use this directory" (row 0).
	updated, selectCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, switchCmd := m.Update(selectCmd())
	m = updated.(BasicStateModel)
	if switchCmd == nil {
		t.Fatal("DirBrowserSelectMsg did not emit switch command")
	}
	var postCmd tea.Cmd
	m, postCmd = completeDirSwitchCmd(t, m, switchCmd)

	if m.DirBrowserVisible || m.Focus != FocusInputBox {
		t.Fatalf("after select: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}
	if m.SessionDirectory != "/home/alice/project" || m.SessionID == "" {
		t.Fatalf("session not bound after select: dir=%q id=%q", m.SessionDirectory, m.SessionID)
	}
	if len(client.createCalls) != 1 || client.createCalls[0] != "/home/alice/project" {
		t.Fatalf("CreateSession calls = %v, want [/home/alice/project]", client.createCalls)
	}
	if len(client.watchCalls) != 0 {
		t.Fatalf("WatchSession called before post-attach cmd ran: %d", len(client.watchCalls))
	}
	if client.commandsCalls != 0 {
		t.Fatalf("commands_list must run asynchronously via tea.Cmd, not synchronously in Update: calls=%d", client.commandsCalls)
	}
	if len(printed) == 0 || !strings.Contains(ansi.Strip(strings.Join(printed, "\n")), "devbox:/home/alice/project") {
		t.Fatalf("welcome banner did not print remote host + selected dir: %v", printed)
	}

	// Held InitialMessage, async commands_list, and deferred WatchSession must now be dispatched!
	var dispatchedInitial bool
	var loadedAgentCommands bool
	for _, msg := range collectBatchMsgs(postCmd) {
		if cmdMsg, ok := msg.(agentCommandsLoadedMsg); ok {
			loadedAgentCommands = true
			updated, _ = m.Update(cmdMsg)
			m = updated.(BasicStateModel)
		}
		if initMsg, ok := msg.(initialPromptMsg); ok {
			dispatchedInitial = true
			if initMsg.content != "hello remote" {
				t.Fatalf("dispatched initialPromptMsg = %q, want %q", initMsg.content, "hello remote")
			}
			updated, sendCmd := m.Update(initMsg)
			m = updated.(BasicStateModel)
			for _, sendMsg := range collectBatchMsgs(sendCmd) {
				updated, _ = m.Update(sendMsg)
				m = updated.(BasicStateModel)
			}
		}
	}
	if !loadedAgentCommands || client.commandsCalls == 0 {
		t.Fatalf("expected agent commands to sync asynchronously after session creation: loaded=%v calls=%d", loadedAgentCommands, client.commandsCalls)
	}
	if len(client.watchCalls) != 1 {
		t.Fatalf("WatchSession calls after post-attach cmd = %d, want 1", len(client.watchCalls))
	}
	if !dispatchedInitial {
		t.Fatal("held InitialMessage was not dispatched after directory selection")
	}
	if len(client.sentRequests) != 1 || client.sentRequests[0].Content != "hello remote" {
		t.Fatalf("sentRequests = %+v, want [hello remote]", client.sentRequests)
	}
}

func TestDirBrowserAutoOpenWithPendingResumeAndFallback(t *testing.T) {
	// 1. Resumable session exists in selected directory -> resumes via AttachHubSession + WatchSession.
	client := newDirBrowserFlowTestClient()
	client.pendingResume = true
	client.hubDirsByPath[""] = wire.HubDirsResult{Path: "/home/alice/app", Home: "/home/alice"}
	client.newestByDir["/home/alice/app"] = wire.SessionSummary{
		ID:        "sess-resumed",
		Directory: "/home/alice/app",
		Title:     "Previous Work",
	}
	client.attachResult = func(sessionID string) (wire.SessionsAttachResult, error) {
		return wire.SessionsAttachResult{
			SessionID: sessionID,
			Role:      "controller",
			AttachID:  "attach-1",
			Session:   &wire.SessionSummary{ID: sessionID, Directory: "/home/alice/app", Title: "Previous Work"},
		}, nil
	}
	client.commitResult = func(attachID string) (wire.PrepareRestoreResult, error) {
		return wire.PrepareRestoreResult{
			Session: wire.SessionSummary{ID: "sess-resumed", Directory: "/home/alice/app", Title: "Previous Work"},
			Window: wire.Window{
				Turns:       []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
				Generations: []transcript.Generation{{ID: "g1", TurnID: "t1", State: transcript.StateSucceeded}},
				Items:       []transcript.Item{{ID: "i1", TurnID: "t1", GenerationID: "g1", Kind: transcript.KindAssistantText, Text: "Resumed context", State: transcript.StateSucceeded}},
			},
			TotalItems: 1,
		}, nil
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	if !m.pendingDirResume {
		t.Fatal("expected pendingDirResume == true")
	}
	updated, switchCmd := m.Update(component.DirBrowserSelectMsg{Directory: "/home/alice/app"})
	m = updated.(BasicStateModel)
	var postCmd tea.Cmd
	m, postCmd = completeDirSwitchCmd(t, m, switchCmd)

	if len(client.createCalls) != 0 {
		t.Fatalf("expected resume without CreateSession, got createCalls=%v", client.createCalls)
	}
	if m.SessionID != "sess-resumed" || m.SessionDirectory != "/home/alice/app" || m.SessionTitle != "Previous Work" {
		t.Fatalf("resumed session state mismatch: id=%q dir=%q title=%q", m.SessionID, m.SessionDirectory, m.SessionTitle)
	}
	if len(client.watchCalls) != 0 {
		t.Fatalf("WatchSession called before post-attach cmd ran: %+v", client.watchCalls)
	}
	for _, msg := range collectBatchMsgs(postCmd) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if len(client.watchCalls) != 1 || client.watchCalls[0].SessionID != "sess-resumed" {
		t.Fatalf("WatchSession calls = %+v, want sess-resumed", client.watchCalls)
	}

	// 2. PendingResume with no available session in directory -> falls back to CreateSession.
	client2 := newDirBrowserFlowTestClient()
	client2.pendingResume = true
	m2, err := newHubBasicStateModel("", client2, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, switchCmd = m2.Update(component.DirBrowserSelectMsg{Directory: "/home/alice/empty"})
	m2 = updated.(BasicStateModel)
	m2, _ = completeDirSwitchCmd(t, m2, switchCmd)

	if len(client2.newestCalls) != 1 || client2.newestCalls[0] != "/home/alice/empty" {
		t.Fatalf("expected NewestAvailableSession lookup first, got %v", client2.newestCalls)
	}
	if len(client2.createCalls) != 1 || client2.createCalls[0] != "/home/alice/empty" {
		t.Fatalf("expected fallback CreateSession, got %v", client2.createCalls)
	}
	if m2.SessionDirectory != "/home/alice/empty" || m2.DirBrowserVisible {
		t.Fatalf("fallback create state mismatch: dir=%q visible=%v", m2.SessionDirectory, m2.DirBrowserVisible)
	}
}

func TestChdirCommandSwitchNoOpEscAndBackgroundRunning(t *testing.T) {
	client := newDirBrowserFlowTestClient()
	client.sessionID = "sess-a"
	client.sessionDir = "/work/a"
	client.hubDirsByPath["/work/a"] = wire.HubDirsResult{
		Path:   "/work/a",
		Parent: "/work",
		Home:   "/home/alice",
	}
	client.hubDirsByPath["/work"] = wire.HubDirsResult{
		Path:   "/work",
		Parent: "/",
		Home:   "/home/alice",
		Entries: []wire.HubDirEntry{
			{Name: "a", Path: "/work/a"},
			{Name: "b", Path: "/work/b"},
		},
	}
	client.hubDirsByPath["/work/b"] = wire.HubDirsResult{
		Path:   "/work/b",
		Parent: "/work",
		Home:   "/home/alice",
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	if m.DirBrowserVisible {
		t.Fatal("DirBrowser must NOT auto-open when SessionDirectory is already set")
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Verify /chdir is registered in the slash command palette.
	m.SetInput("/ch")
	if m.InputBox.PaletteMatchCount() == 0 || !strings.Contains(ansi.Strip(m.InputBox.View()), "/chdir") {
		t.Fatalf("expected /chdir in command palette, view:\n%s", ansi.Strip(m.InputBox.View()))
	}

	// Open /chdir browser (non-required).
	updated, openCmd := m.Update(component.InputSubmitMsg{Value: "/chdir"})
	m = updated.(BasicStateModel)
	if !m.DirBrowserVisible || m.DirBrowser.Required || m.Focus != FocusDirBrowser {
		t.Fatalf("after /chdir: visible=%v required=%v focus=%v", m.DirBrowserVisible, m.DirBrowser.Required, m.Focus)
	}
	for _, msg := range collectBatchMsgs(openCmd) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}

	// Esc closes when directory is already set.
	updated, closeCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if closeCmd == nil {
		t.Fatal("Esc in non-required mode did not emit DirBrowserCloseMsg")
	}
	updated, _ = m.Update(closeCmd())
	m = updated.(BasicStateModel)
	if m.DirBrowserVisible || m.Focus != FocusInputBox {
		t.Fatalf("after Esc close: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}

	// Selecting the current directory is a clean no-op with "Already in <dir>" notice.
	updated, openCmd = m.Update(component.InputSubmitMsg{Value: "/chdir"})
	m = updated.(BasicStateModel)
	for _, msg := range collectBatchMsgs(openCmd) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	updated, selectCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(selectCmd())
	m = updated.(BasicStateModel)
	if m.DirBrowserVisible || m.Focus != FocusInputBox {
		t.Fatalf("same-dir select should close browser: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}
	if len(client.createCalls) != 0 {
		t.Fatalf("same-dir select must not call CreateSession: %v", client.createCalls)
	}
	if m.StatusText != "Already in /work/a" {
		t.Fatalf("StatusText = %q, want %q", m.StatusText, "Already in /work/a")
	}

	// Switching to /work/b while current session is running preserves prev session in RunningSessions.
	m.Receiving = true
	updated, switchCmd := m.Update(component.DirBrowserSelectMsg{Directory: "/work/b"})
	m = updated.(BasicStateModel)
	m, _ = completeDirSwitchCmd(t, m, switchCmd)
	if m.SessionDirectory != "/work/b" || m.SessionID != "sess-work-b" {
		t.Fatalf("after switch to /work/b: dir=%q id=%q", m.SessionDirectory, m.SessionID)
	}
	if !m.RunningSessions["sess-a"] {
		t.Fatalf("expected outgoing busy session sess-a tracked in RunningSessions, got %+v", m.RunningSessions)
	}
}

func TestChdirWithPathArgumentValidAndInvalid(t *testing.T) {
	client := newDirBrowserFlowTestClient()
	client.sessionID = "sess-a"
	client.sessionDir = "/work/a"
	client.hubDirsByPath["/work/a"] = wire.HubDirsResult{Path: "/work/a", Parent: "/work", Home: "/home/alice"}
	client.hubDirsByPath["~/b"] = wire.HubDirsResult{Path: "/home/alice/b", Parent: "/home/alice", Home: "/home/alice"}
	client.hubDirsErrs["/no/such/path"] = errors.New("lstat /no/such/path: no such file or directory")

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// 1. Valid `/chdir ~/b` resolves canonical path and switches directly.
	updated, directCmd := m.Update(component.InputSubmitMsg{Value: "/chdir ~/b"})
	m = updated.(BasicStateModel)
	updated, switchCmd := m.Update(directCmd())
	m = updated.(BasicStateModel)
	m, _ = completeDirSwitchCmd(t, m, switchCmd)
	if m.SessionDirectory != "/home/alice/b" || m.DirBrowserVisible {
		t.Fatalf("direct /chdir ~/b failed: dir=%q visible=%v", m.SessionDirectory, m.DirBrowserVisible)
	}

	// 2. Invalid `/chdir /no/such/path` opens DirBrowser at fallback dir with error preserved after load.
	client.hubDirsByPath["/home/alice/b"] = wire.HubDirsResult{Path: "/home/alice/b", Parent: "/home/alice", Home: "/home/alice"}
	updated, badCmd := m.Update(component.InputSubmitMsg{Value: "/chdir /no/such/path"})
	m = updated.(BasicStateModel)
	updated, fallbackLoadCmd := m.Update(badCmd())
	m = updated.(BasicStateModel)
	if !m.DirBrowserVisible || m.Focus != FocusDirBrowser {
		t.Fatalf("invalid /chdir must open DirBrowser: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}
	for _, msg := range collectBatchMsgs(fallbackLoadCmd) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if !strings.Contains(m.DirBrowser.Warning, "/no/such/path") || !strings.Contains(m.DirBrowser.Warning, "no such file or directory") {
		t.Fatalf("DirBrowser.Warning = %q, want invalid path error preserved after fallback load", m.DirBrowser.Warning)
	}
}

func TestDirBrowserCreateSessionErrorKeepsBrowserOpenAndPreservesInitialMessage(t *testing.T) {
	client := newDirBrowserFlowTestClient()
	client.createResult = func(dir string) (wire.SessionsAttachResult, error) {
		return wire.SessionsAttachResult{}, errors.New("permission denied")
	}

	m, err := newHubBasicStateModel("keep me", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, switchCmd := m.Update(component.DirBrowserSelectMsg{Directory: "/root/secret"})
	m = updated.(BasicStateModel)
	m, _ = completeDirSwitchCmd(t, m, switchCmd)

	if !m.DirBrowserVisible || m.Focus != FocusDirBrowser {
		t.Fatalf("CreateSession error must keep DirBrowser open: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}
	if !strings.Contains(m.DirBrowser.Warning, "permission denied") {
		t.Fatalf("DirBrowser.Warning = %q, want permission denied", m.DirBrowser.Warning)
	}
	if m.pendingDirInitialMessage != "keep me" {
		t.Fatalf("pendingDirInitialMessage = %q, want %q", m.pendingDirInitialMessage, "keep me")
	}
}

func TestDirBrowserForceQuitInRequiredAndNonRequiredModes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dir      string
		required bool
	}{
		{name: "required_startup", dir: "", required: true},
		{name: "non_required_chdir", dir: "/work/a", required: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ResetForceQuit()
			client := newDirBrowserFlowTestClient()
			client.sessionDir = tc.dir
			if tc.dir != "" {
				client.sessionID = "sess-a"
				client.hubDirsByPath[tc.dir] = wire.HubDirsResult{Path: tc.dir, Parent: "/work"}
			} else {
				client.hubDirsByPath[""] = wire.HubDirsResult{Path: "/home/alice", Home: "/home/alice"}
			}

			m, err := newHubBasicStateModel("", client, nil)
			if err != nil {
				t.Fatalf("newHubBasicStateModel: %v", err)
			}
			updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
			m = updated.(BasicStateModel)

			if !tc.required {
				updated, _ = m.Update(component.InputSubmitMsg{Value: "/chdir"})
				m = updated.(BasicStateModel)
			}
			if !m.DirBrowserVisible {
				t.Fatal("expected DirBrowserVisible == true")
			}

			// First Ctrl+C opens Force-Quit prompt bar in View().
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
			m = updated.(BasicStateModel)
			if !m.ForceQuitPromptVisible {
				t.Fatal("Ctrl+C while DirBrowserVisible must open Force-Quit prompt")
			}
			view := ansi.Strip(m.View())
			if !strings.Contains(view, "[ Yes ]") || !strings.Contains(view, "[ No ]") {
				t.Fatalf("View() missing Force-Quit bar while DirBrowser open:\n%s", view)
			}

			// Pressing 'n' dismisses Force-Quit while keeping DirBrowser open.
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
			m = updated.(BasicStateModel)
			if m.ForceQuitPromptVisible || !m.DirBrowserVisible {
				t.Fatalf("after 'n': forceQuit=%v dirBrowser=%v", m.ForceQuitPromptVisible, m.DirBrowserVisible)
			}

			// Ctrl+C -> Ctrl+C quits immediately with WasForceQuit() == true.
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
			m = updated.(BasicStateModel)
			_, quitCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
			if quitCmd == nil {
				t.Fatal("repeated Ctrl+C must return tea.Quit")
			}
			if _, ok := quitCmd().(tea.QuitMsg); !ok {
				t.Fatalf("expected tea.QuitMsg, got %T", quitCmd())
			}
			if !WasForceQuit() {
				t.Fatal("expected WasForceQuit() == true")
			}
		})
	}
}

func TestChdirInSimulationModeWorksEndToEnd(t *testing.T) {
	baseDir := t.TempDir()
	if eval, err := filepath.EvalSymlinks(baseDir); err == nil && eval != "" {
		baseDir = eval
	}
	subDir := filepath.Join(baseDir, "subproj")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("mkdir subproj: %v", err)
	}

	client := NewSimAgentClient(SimAgentConfig{})
	if client.SessionDirectory() == "" || client.SessionID() == "" {
		t.Fatalf("SimAgentClient should initialize non-empty dir/id, got dir=%q id=%q", client.SessionDirectory(), client.SessionID())
	}

	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// /chdir in sim mode must open non-required browser so Esc closes cleanly.
	updated, openCmd := m.Update(component.InputSubmitMsg{Value: "/chdir"})
	m = updated.(BasicStateModel)
	if !m.DirBrowserVisible || m.DirBrowser.Required || m.Focus != FocusDirBrowser {
		t.Fatalf("sim /chdir state: visible=%v required=%v focus=%v", m.DirBrowserVisible, m.DirBrowser.Required, m.Focus)
	}
	if openCmd != nil {
		for _, msg := range collectBatchMsgs(openCmd) {
			updated, _ = m.Update(msg)
			m = updated.(BasicStateModel)
		}
	}
	updated, closeCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if closeCmd == nil {
		t.Fatal("Esc in sim /chdir must emit DirBrowserCloseMsg (must not soft-lock)")
	}
	updated, _ = m.Update(closeCmd())
	m = updated.(BasicStateModel)
	if m.DirBrowserVisible || m.Focus != FocusInputBox {
		t.Fatalf("Esc did not close sim /chdir: visible=%v focus=%v", m.DirBrowserVisible, m.Focus)
	}

	// Selecting a directory via /chdir <path> succeeds and updates SimAgentClient.
	updated, directCmd := m.Update(component.InputSubmitMsg{Value: "/chdir " + subDir})
	m = updated.(BasicStateModel)
	updated, switchCmd := m.Update(directCmd())
	m = updated.(BasicStateModel)
	if switchCmd == nil {
		t.Fatal("sim /chdir <path> did not return switch command")
	}
	m, _ = completeDirSwitchCmd(t, m, switchCmd)
	if m.DirBrowserVisible || m.Focus != FocusInputBox {
		t.Fatalf("sim /chdir <path> left browser open: visible=%v focus=%v warn=%q", m.DirBrowserVisible, m.Focus, m.DirBrowser.Warning)
	}
	if m.SessionDirectory != subDir || client.SessionDirectory() != subDir {
		t.Fatalf("sim dir = %q / client=%q, want %q", m.SessionDirectory, client.SessionDirectory(), subDir)
	}
}

func TestChdirRelativePathResolvesAgainstSessionDirectory(t *testing.T) {
	client := newDirBrowserFlowTestClient()
	client.sessionID = "sess-a"
	client.sessionDir = "/work/org/repo-a"
	client.hubDirsByPath["/work/org"] = wire.HubDirsResult{Path: "/work/org", Parent: "/work", Home: "/home/alice"}
	client.hubDirsByPath["/work/org/repo-b"] = wire.HubDirsResult{Path: "/work/org/repo-b", Parent: "/work/org", Home: "/home/alice"}
	client.hubDirsByPath["/work/org/repo-a/subdir"] = wire.HubDirsResult{Path: "/work/org/repo-a/subdir", Parent: "/work/org/repo-a", Home: "/home/alice"}
	client.hubDirsByPath["/work/org/repo-a"] = wire.HubDirsResult{Path: "/work/org/repo-a", Parent: "/work/org", Home: "/home/alice"}
	client.hubDirsErrs["/work/org/repo-a/missing"] = errors.New("no such file or directory")

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	cases := []struct {
		input     string
		wantQuery string
		wantDir   string
	}{
		{input: "/chdir subdir", wantQuery: "/work/org/repo-a/subdir", wantDir: "/work/org/repo-a/subdir"},
		{input: "/chdir ..", wantQuery: "/work/org/repo-a", wantDir: "/work/org/repo-a"},
		{input: "/chdir ../repo-b", wantQuery: "/work/org/repo-b", wantDir: "/work/org/repo-b"},
		{input: "/chdir ..", wantQuery: "/work/org", wantDir: "/work/org"},
	}

	for _, tc := range cases {
		before := len(client.hubDirsCalls)
		updated, directCmd := m.Update(component.InputSubmitMsg{Value: tc.input})
		m = updated.(BasicStateModel)
		updated, switchCmd := m.Update(directCmd())
		m = updated.(BasicStateModel)
		m, _ = completeDirSwitchCmd(t, m, switchCmd)
		if len(client.hubDirsCalls) != before+1 || client.hubDirsCalls[before].Path != tc.wantQuery {
			t.Fatalf("%q queried HubDirs path = %+v, want %q", tc.input, client.hubDirsCalls[before:], tc.wantQuery)
		}
		if m.SessionDirectory != tc.wantDir {
			t.Fatalf("%q resulting SessionDirectory = %q, want %q", tc.input, m.SessionDirectory, tc.wantDir)
		}
	}

	// Reset back to /work/org/repo-a and verify invalid relative path preserves user input in error.
	m.SessionDirectory = "/work/org/repo-a"
	updated, badCmd := m.Update(component.InputSubmitMsg{Value: "/chdir missing"})
	m = updated.(BasicStateModel)
	updated, fallbackCmd := m.Update(badCmd())
	m = updated.(BasicStateModel)
	for _, msg := range collectBatchMsgs(fallbackCmd) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if !m.DirBrowserVisible || !strings.Contains(m.DirBrowser.Warning, "chdir missing:") {
		t.Fatalf("invalid relative /chdir warning = %q (visible=%v), want 'chdir missing:'", m.DirBrowser.Warning, m.DirBrowserVisible)
	}
}

func TestDirBrowserStartupLandsOnRecentAndStartsFreshSession(t *testing.T) {
	now := time.Now()
	client := newDirBrowserFlowTestClient()
	client.hubRecentResult = wire.HubRecentDirsResult{
		Home: "/home/alice",
		Directories: []wire.HubRecentDir{
			{
				Path:         "/home/alice/alpha",
				SessionCount: 2,
				ActiveCount:  1,
				RunningCount: 1,
				LastUsedAt:   now.Add(-3 * time.Minute),
				LatestTitle:  "Running task",
			},
			{
				Path:         "/home/alice/beta",
				SessionCount: 1,
				LastUsedAt:   now.Add(-1 * time.Hour),
				LatestTitle:  "Old task",
			},
		},
	}
	client.hubDirsByPath[""] = wire.HubDirsResult{
		Path:   "/home/alice",
		Parent: "/home",
		Home:   "/home/alice",
		Entries: []wire.HubDirEntry{
			{Name: "alpha", Path: "/home/alice/alpha"},
		},
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	for _, msg := range collectBatchMsgs(m.Init()) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if m.DirBrowser.Tab != component.DirBrowserTabRecent {
		t.Fatalf("expected startup to land on Recent tab, got %v", m.DirBrowser.Tab)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Working Directory  [Recent]  Browse") || !strings.Contains(view, "~/alpha") {
		t.Fatalf("Recent startup view missing expected content:\n%s", view)
	}

	// Enter on suggested directory starts a FRESH session (CreateSession, not resume).
	updated, selectCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, switchCmd := m.Update(selectCmd())
	m = updated.(BasicStateModel)
	m, _ = completeDirSwitchCmd(t, m, switchCmd)

	if len(client.createCalls) != 1 || client.createCalls[0] != "/home/alice/alpha" {
		t.Fatalf("CreateSession calls = %v, want [/home/alice/alpha]", client.createCalls)
	}
	if len(client.newestCalls) != 0 {
		t.Fatalf("expected fresh session without resume lookup, got newestCalls=%v", client.newestCalls)
	}
	if m.DirBrowserVisible || m.SessionDirectory != "/home/alice/alpha" {
		t.Fatalf("after recent select: visible=%v dir=%q", m.DirBrowserVisible, m.SessionDirectory)
	}
}

func TestDirBrowserRecentToBrowseSwitchAndMkdirEndToEnd(t *testing.T) {
	now := time.Now()
	client := newDirBrowserFlowTestClient()
	client.hubRecentResult = wire.HubRecentDirsResult{
		Home: "/home/alice",
		Directories: []wire.HubRecentDir{
			{Path: "/home/alice/existing", SessionCount: 1, LastUsedAt: now.Add(-10 * time.Minute)},
		},
	}
	client.hubDirsByPath[""] = wire.HubDirsResult{
		Path:   "/home/alice",
		Parent: "/home",
		Home:   "/home/alice",
		Entries: []wire.HubDirEntry{
			{Name: "existing", Path: "/home/alice/existing"},
		},
	}
	client.hubDirsByPath["/home/alice/brand-new"] = wire.HubDirsResult{
		Path:   "/home/alice/brand-new",
		Parent: "/home/alice",
		Home:   "/home/alice",
	}
	failOnce := true
	client.hubMkdirFunc = func(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
		if failOnce {
			failOnce = false
			return wire.HubMkdirResult{}, errors.New("already exists")
		}
		return wire.HubMkdirResult{Path: filepath.Join(params.Parent, params.Name)}, nil
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)
	for _, msg := range collectBatchMsgs(m.Init()) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if m.DirBrowser.Tab != component.DirBrowserTabRecent {
		t.Fatalf("expected Recent tab initially, got %v", m.DirBrowser.Tab)
	}

	// Tab switches to Browse.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(BasicStateModel)
	if m.DirBrowser.Tab != component.DirBrowserTabBrowse {
		t.Fatalf("Tab did not switch to Browse, got %v", m.DirBrowser.Tab)
	}

	// Ctrl+N enters inline mkdir mode.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	m = updated.(BasicStateModel)
	if !m.DirBrowser.CreatingDir {
		t.Fatal("Ctrl+N did not open inline mkdir mode")
	}

	// Server error keeps creation mode open with warning.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("existing")})
	m = updated.(BasicStateModel)
	updated, mkdirCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, rpcCmd := m.Update(mkdirCmd())
	m = updated.(BasicStateModel)
	updated, _ = m.Update(rpcCmd())
	m = updated.(BasicStateModel)
	if !m.DirBrowser.CreatingDir || !strings.Contains(m.DirBrowser.Warning, "already exists") {
		t.Fatalf("expected mkdir error to keep CreatingDir open with warning: creating=%v warn=%q", m.DirBrowser.CreatingDir, m.DirBrowser.Warning)
	}

	// Esc exits creation mode without closing required browser or showing Required warning.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if m.DirBrowser.CreatingDir || !m.DirBrowserVisible || m.DirBrowser.Warning != "" {
		t.Fatalf("Esc in CreatingDir: creating=%v visible=%v warn=%q", m.DirBrowser.CreatingDir, m.DirBrowserVisible, m.DirBrowser.Warning)
	}

	// Re-enter via Ctrl+N, create "brand-new" -> navigates into /home/alice/brand-new -> Enter starts session there!
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("brand-new")})
	m = updated.(BasicStateModel)
	updated, mkdirCmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, rpcCmd = m.Update(mkdirCmd())
	m = updated.(BasicStateModel)
	updated, loadCmd := m.Update(rpcCmd())
	m = updated.(BasicStateModel)
	updated, fetchCmd := m.Update(loadCmd())
	m = updated.(BasicStateModel)
	updated, _ = m.Update(fetchCmd())
	m = updated.(BasicStateModel)

	if m.DirBrowser.CreatingDir || m.DirBrowser.Path != "/home/alice/brand-new" || m.DirBrowser.Selected != 0 {
		t.Fatalf("after mkdir success: creating=%v path=%q selected=%d", m.DirBrowser.CreatingDir, m.DirBrowser.Path, m.DirBrowser.Selected)
	}

	// Press Enter on "✓ Use this directory" to start session in the new directory.
	updated, selectCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, switchCmd := m.Update(selectCmd())
	m = updated.(BasicStateModel)
	m, _ = completeDirSwitchCmd(t, m, switchCmd)

	if m.DirBrowserVisible || m.SessionDirectory != "/home/alice/brand-new" {
		t.Fatalf("after select new dir: visible=%v dir=%q", m.DirBrowserVisible, m.SessionDirectory)
	}
}

func TestDirBrowserChdirShowsRecentWithCurrentMarkerAndForceQuitWorksInAllModes(t *testing.T) {
	ResetForceQuit()
	now := time.Now()
	client := newDirBrowserFlowTestClient()
	client.sessionID = "sess-a"
	client.sessionDir = "/work/a"
	client.hubRecentResult = wire.HubRecentDirsResult{
		Home: "/home/alice",
		Directories: []wire.HubRecentDir{
			{Path: "/work/a", SessionCount: 2, ActiveCount: 1, LastUsedAt: now.Add(-1 * time.Minute)},
			{Path: "/work/b", SessionCount: 1, LastUsedAt: now.Add(-5 * time.Minute)},
		},
	}
	client.hubDirsByPath["/work/a"] = wire.HubDirsResult{Path: "/work/a", Parent: "/work", Home: "/home/alice"}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	updated, openCmd := m.Update(component.InputSubmitMsg{Value: "/chdir"})
	m = updated.(BasicStateModel)
	for _, msg := range collectBatchMsgs(openCmd) {
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if m.DirBrowser.Tab != component.DirBrowserTabRecent {
		t.Fatalf("/chdir with recent dirs should open on Recent tab, got %v", m.DirBrowser.Tab)
	}
	if !strings.Contains(ansi.Strip(m.View()), "/work/a (current)") {
		t.Fatalf("/chdir Recent view missing (current) marker:\n%s", ansi.Strip(m.View()))
	}

	// Ctrl+C in Recent tab opens Force-Quit prompt; 'n' dismisses it.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.ForceQuitPromptVisible {
		t.Fatal("Ctrl+C in Recent tab must open Force-Quit prompt")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = updated.(BasicStateModel)

	// Switch to Browse -> Ctrl+N (CreatingDir) -> Ctrl+C opens Force-Quit prompt.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	m = updated.(BasicStateModel)
	if !m.DirBrowser.CreatingDir {
		t.Fatal("expected CreatingDir == true")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.ForceQuitPromptVisible {
		t.Fatal("Ctrl+C in CreatingDir mode must open Force-Quit prompt")
	}
}

func TestAggregateRecentDirsFromSessionRowsFallback(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	res := aggregateRecentDirsFromSessionRows([]component.SessionBrowserRow{
		{ID: "1", Directory: "/work/idle-old", Title: "Old", State: wire.SessionStateIdle, UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: "2", Directory: "/work/idle-new", Preview: "New preview", State: wire.SessionStateIdle, UpdatedAt: now.Add(-10 * time.Minute)},
		{ID: "3", Directory: "/work/running", Title: "Busy", State: wire.SessionStateRunning, Live: true, UpdatedAt: now.Add(-3 * time.Hour)},
		{ID: "4", Directory: "/work/idle-old", Title: "Old 2", State: wire.SessionStateIdle, UpdatedAt: now.Add(-1 * time.Hour)},
	})
	if len(res.Directories) != 3 {
		t.Fatalf("got %d dirs, want 3: %+v", len(res.Directories), res.Directories)
	}
	if res.Directories[0].Path != "/work/running" || res.Directories[0].RunningCount != 1 || res.Directories[0].ActiveCount != 1 {
		t.Fatalf("dir[0] = %+v, want /work/running", res.Directories[0])
	}
	if res.Directories[1].Path != "/work/idle-new" || res.Directories[1].LatestTitle != "New preview" {
		t.Fatalf("dir[1] = %+v, want /work/idle-new", res.Directories[1])
	}
	if res.Directories[2].Path != "/work/idle-old" || res.Directories[2].SessionCount != 2 || res.Directories[2].LatestTitle != "Old 2" {
		t.Fatalf("dir[2] = %+v, want /work/idle-old count=2 title='Old 2'", res.Directories[2])
	}
}
