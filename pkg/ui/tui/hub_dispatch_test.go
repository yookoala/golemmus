package tui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestTeaMsgDispatcher_StrictFIFOOrder(t *testing.T) {
	const total = 200
	gate := make(chan struct{})
	var (
		mu       sync.Mutex
		received []int
		done     = make(chan struct{})
	)
	d := newTeaMsgDispatcher(func(msg tea.Msg) {
		<-gate
		mu.Lock()
		received = append(received, msg.(int))
		if len(received) == total {
			close(done)
		}
		mu.Unlock()
	})
	defer d.Close()

	for i := 0; i < total; i++ {
		d.Enqueue(i)
	}
	close(gate)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %d FIFO messages", total)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != total {
		t.Fatalf("received %d messages, want %d", len(received), total)
	}
	for i, got := range received {
		if got != i {
			t.Fatalf("FIFO violation at index %d: got %d, want %d", i, got, i)
		}
	}
}

func TestTeaMsgDispatcher_NonBlockingEnqueueWhileConsumerBlocked(t *testing.T) {
	inSend := make(chan struct{}, 1)
	releaseSend := make(chan struct{})
	allDelivered := make(chan struct{})

	var (
		mu       sync.Mutex
		received []string
	)
	d := newTeaMsgDispatcher(func(msg tea.Msg) {
		s := msg.(string)
		if s == "first" {
			inSend <- struct{}{}
			<-releaseSend
		}
		mu.Lock()
		received = append(received, s)
		if len(received) == 4 {
			close(allDelivered)
		}
		mu.Unlock()
	})
	defer d.Close()

	d.Enqueue("first")
	select {
	case <-inSend:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first message to enter send")
	}

	// While send is blocked on "first", subsequent Enqueue calls must return
	// immediately without blocking.
	enqueueDone := make(chan struct{})
	go func() {
		d.Enqueue("second")
		d.Enqueue("third")
		d.Enqueue("fourth")
		close(enqueueDone)
	}()

	select {
	case <-enqueueDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Enqueue blocked while consumer send was blocked")
	}

	close(releaseSend)

	select {
	case <-allDelivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for remaining messages after unblocking consumer")
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"first", "second", "third", "fourth"}
	if strings.Join(received, ",") != strings.Join(want, ",") {
		t.Fatalf("received = %v, want %v", received, want)
	}
}

func TestTeaMsgDispatcher_CloseCleanlyWithoutGoroutineLeak(t *testing.T) {
	t.Run("idle close is idempotent and exits pump", func(t *testing.T) {
		delivered := make(chan tea.Msg, 1)
		d := newTeaMsgDispatcher(func(msg tea.Msg) {
			delivered <- msg
		})
		d.Enqueue("hello")
		select {
		case got := <-delivered:
			if got != "hello" {
				t.Fatalf("got %v, want hello", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for delivery")
		}

		d.Close()
		d.Close() // idempotent
		d.Enqueue("after-close")

		select {
		case <-d.done():
		case <-time.After(2 * time.Second):
			t.Fatal("dispatcher pump goroutine did not exit after Close")
		}
	})

	t.Run("close while send is blocked returns immediately and drops queued items", func(t *testing.T) {
		inSend := make(chan struct{}, 1)
		releaseSend := make(chan struct{})
		var (
			mu       sync.Mutex
			received []string
		)
		d := newTeaMsgDispatcher(func(msg tea.Msg) {
			s := msg.(string)
			if s == "in-flight" {
				inSend <- struct{}{}
				<-releaseSend
			}
			mu.Lock()
			received = append(received, s)
			mu.Unlock()
		})

		d.Enqueue("in-flight")
		select {
		case <-inSend:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight send")
		}
		d.Enqueue("queued-1")
		d.Enqueue("queued-2")

		// Close must return immediately even while send is blocked.
		closeDone := make(chan struct{})
		go func() {
			d.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(1 * time.Second):
			t.Fatal("Close blocked while send was blocked")
		}

		// Once the blocked send unblocks (e.g. Bubble Tea cancels p.ctx on exit),
		// the pump exits cleanly without delivering queued-1 or queued-2.
		close(releaseSend)
		select {
		case <-d.done():
		case <-time.After(2 * time.Second):
			t.Fatal("pump goroutine did not exit after blocked send returned")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(received) != 1 || received[0] != "in-flight" {
			t.Fatalf("received = %v, want only [in-flight]", received)
		}
	})
}

// TestHubDirSwitchNoDeadlockWithPrioritizedNotifications reproduces the AB-BA
// deadlock between RemoteAgentClient.readFrames() and Bubble Tea's eventLoop:
//   1. TUI selects a directory in DirBrowser -> async sessions_create RPC.
//   2. Hub answers sessions_create immediately followed by prioritized
//      session_state and queue_update notifications on the same wire stream.
//   3. Bubble Tea's single-threaded eventLoop processes dirBrowserSwitchResultMsg
//      (completeDirBrowserSwitch -> async commands_list + events_subscribe)
//      while readFrames() concurrently receives session_state + queue_update.
// With teaMsgDispatcher + async syncAgentCommandsCmd, no deadlock occurs and
// notifications arrive in strict FIFO order.
func TestHubDirSwitchNoDeadlockWithPrioritizedNotifications(t *testing.T) {
	fake, client := newFakeHub(t)
	defer client.Close()
	defer fake.close()

	// Unbuffered channel simulates Bubble Tea's p.msgs: p.Send blocks while
	// the eventLoop is busy inside Update().
	eventLoopCh := make(chan tea.Msg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sendToLoop := func(msg tea.Msg) {
		select {
		case eventLoopCh <- msg:
		case <-ctx.Done():
		}
	}

	dispatcher := newTeaMsgDispatcher(sendToLoop)
	defer dispatcher.Close()

	client.SetSessionStateHandler(func(state wire.SessionStateParams) {
		dispatcher.Enqueue(hubSessionStateMsg(state))
	})
	client.SetQueueUpdateHandler(func(update wire.QueueUpdateParams) {
		dispatcher.Enqueue(hubQueueUpdateMsg{update: update})
	})

	model, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	model.ViewWidth = 100
	model.ViewHeight = 30

	// Helper to run Bubble Tea commands asynchronously onto eventLoopCh,
	// matching tea.Program's command execution model.
	var runCmd func(tea.Cmd)
	runCmd = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		go func() {
			msg := cmd()
			if msg == nil {
				return
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					runCmd(sub)
				}
				return
			}
			sendToLoop(msg)
		}()
	}

	// Start directory switch -> checks sessions_list first, then spawns async sessions_create RPC.
	model, switchCmd := model.selectDirBrowserDirectory("/work/project")
	runCmd(switchCmd)

	listReq := fake.awaitRequest(t)
	if listReq.Method != wire.MethodSessionsList {
		t.Fatalf("first request = %q, want %q", listReq.Method, wire.MethodSessionsList)
	}
	fake.respond(wire.Response{ID: listReq.ID, Result: mustJSON(t, []wire.SessionRuntimeInfo{})})
	// Deliver dirSessionsCheckResultMsg to model.Update so it launches sessions_create.
	checkMsg := <-eventLoopCh
	updatedAfterCheck, nextCmd := model.Update(checkMsg)
	model = updatedAfterCheck.(BasicStateModel)
	runCmd(nextCmd)

	// Hub receives sessions_create and writes the response immediately followed
	// by session_state and queue_update notifications (matching conn.serveWriter).
	createReq := fake.awaitRequest(t)
	if createReq.Method != wire.MethodSessionsCreate {
		t.Fatalf("second request = %q, want %q", createReq.Method, wire.MethodSessionsCreate)
	}
	attachResult := wire.SessionsAttachResult{
		SessionID: "sess-deadlock-repro",
		Role:      "controller",
		AttachSeq: 1,
		Session: &wire.SessionSummary{
			ID:        "sess-deadlock-repro",
			Directory: "/work/project",
		},
	}
	fake.respond(wire.Response{ID: createReq.ID, Result: mustJSON(t, attachResult)})
	fake.notify(wire.NotifySessionState, wire.SessionStateParams{
		SessionID: "sess-deadlock-repro",
		Role:      "controller",
		State:     "attached",
	})
	fake.notify(wire.NotifyQueueUpdate, wire.QueueUpdateParams{
		Paused: true,
	})

	// Answer follow-up RPCs (commands_list and events_subscribe) on the hub side.
	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		gotCommands := false
		gotSubscribe := false
		for !gotCommands || !gotSubscribe {
			req := fake.awaitRequest(t)
			switch req.Method {
			case wire.MethodCommandsList:
				gotCommands = true
				fake.respond(wire.Response{
					ID: req.ID,
					Result: mustJSON(t, []agent.CommandInfo{
						{Name: agent.CommandCompact, Description: "Compact conversation"},
					}),
				})
			case wire.MethodEventsSubscribe:
				gotSubscribe = true
				fake.respond(wire.Response{
					ID:     req.ID,
					Result: mustJSON(t, wire.EventsSubscribeResult{AttachSeq: 1, OldestSeq: 1}),
				})
			case wire.MethodQueueList:
				fake.respond(wire.Response{
					ID:     req.ID,
					Result: mustJSON(t, wire.QueueUpdateParams{Paused: true}),
				})
			default:
				fake.respond(wire.Response{ID: req.ID, Result: mustJSON(t, struct{}{})})
			}
		}
	}()

	// Drive the simulated Bubble Tea eventLoop until dir switch, commands_list,
	// and both FIFO notifications are processed.
	deadline := time.After(5 * time.Second)
	var (
		gotCommandsLoaded bool
		notifOrder        []string
	)
	for !(gotCommandsLoaded && len(notifOrder) >= 2) {
		select {
		case msg := <-eventLoopCh:
			switch msg.(type) {
			case hubSessionStateMsg:
				notifOrder = append(notifOrder, "session_state")
			case hubQueueUpdateMsg:
				notifOrder = append(notifOrder, "queue_update")
			case agentCommandsLoadedMsg:
				gotCommandsLoaded = true
			}
			updated, cmd := model.Update(msg)
			model = updated.(BasicStateModel)
			runCmd(cmd)
		case <-deadline:
			t.Fatalf("deadlock/timeout: gotCommandsLoaded=%v notifOrder=%v dirBrowserVisible=%v",
				gotCommandsLoaded, notifOrder, model.DirBrowserVisible)
		}
	}

	select {
	case <-hubDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hub follow-up RPCs to complete")
	}

	if len(notifOrder) < 2 || notifOrder[0] != "session_state" || notifOrder[1] != "queue_update" {
		t.Fatalf("notification order = %v, want prefix [session_state queue_update]", notifOrder)
	}
	if model.DirBrowserVisible {
		t.Fatal("expected DirBrowserVisible to be false after switch")
	}
	if model.SessionID != "sess-deadlock-repro" {
		t.Fatalf("SessionID = %q, want sess-deadlock-repro", model.SessionID)
	}
	// Verify remote command (/compact) was applied to InputBox.
	model.InputBox.Focus()
	model.InputBox.SetValue("/comp")
	model.resize(model.ViewWidth, model.ViewHeight)
	if model.InputBox.PaletteRows() == 0 {
		t.Fatal("expected /compact command from async commands_list to populate InputBox palette")
	}

	cancel()
	dispatcher.Close()
	select {
	case <-dispatcher.done():
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher did not exit cleanly")
	}
}

func TestBasicStateModel_StaleAgentCommandsLoadedMsgIgnored(t *testing.T) {
	client := newDirBrowserFlowTestClient()
	client.sessionID = "sess-1"
	client.agentCommands = []agent.CommandInfo{{Name: agent.CommandName("oldcmd"), Description: "old session command"}}

	m := NewBasicStateModel()
	m.Agent = client
	m.SessionID = "sess-1"
	m.SessionDirectory = "/work/one"
	m.CommandsLoaded = true
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.InputBox.Focus()

	cmd1 := m.syncAgentCommandsCmd()
	if cmd1 == nil {
		t.Fatal("expected async tea.Cmd for hub client")
	}
	msg1 := cmd1().(agentCommandsLoadedMsg)

	// Switch to sess-2 before msg1 arrives.
	client.sessionID = "sess-2"
	client.agentCommands = []agent.CommandInfo{{Name: agent.CommandName("newcmd"), Description: "new session command"}}
	m.SessionID = "sess-2"
	cmd2 := m.syncAgentCommandsCmd()
	if cmd2 == nil {
		t.Fatal("expected second async tea.Cmd for hub client")
	}
	msg2 := cmd2().(agentCommandsLoadedMsg)

	// Deliver newer response first, then stale response.
	updated, _ := m.Update(msg2)
	m = updated.(BasicStateModel)
	updated, _ = m.Update(msg1)
	m = updated.(BasicStateModel)

	m.InputBox.SetValue("/newcmd")
	m.resize(m.ViewWidth, m.ViewHeight)
	if m.InputBox.PaletteRows() == 0 {
		t.Fatal("expected /newcmd from latest session to remain registered")
	}
	m.InputBox.SetValue("/oldcmd")
	m.resize(m.ViewWidth, m.ViewHeight)
	if m.InputBox.PaletteRows() != 0 {
		t.Fatal("stale agentCommandsLoadedMsg overwrote commands with /oldcmd")
	}

	// Session ID mismatch with matching seq is also rejected.
	m.SessionID = "sess-3"
	updated, _ = m.Update(agentCommandsLoadedMsg{
		sessionID: "sess-2",
		seq:       m.commandsLoadSeq,
		commands:  []agent.CommandInfo{{Name: agent.CommandName("wrongsession"), Description: "should be ignored"}},
	})
	m = updated.(BasicStateModel)
	m.InputBox.SetValue("/wrongsession")
	m.resize(m.ViewWidth, m.ViewHeight)
	if m.InputBox.PaletteRows() != 0 {
		t.Fatal("agentCommandsLoadedMsg for mismatched sessionID was not ignored")
	}
}

type asyncCtrlBTestClient struct {
	*browserFlowTestClient
	subagentsResult bool
	bashResult      bool
	subagentsCalls  int
	bashCalls       int
}

func (c *asyncCtrlBTestClient) BackgroundSubagents() bool {
	c.subagentsCalls++
	return c.subagentsResult
}

func (c *asyncCtrlBTestClient) BackgroundBash() bool {
	c.bashCalls++
	return c.bashResult
}

func TestBasicStateModel_CtrlBAsyncOnHubClient(t *testing.T) {
	t.Run("subagents handled asynchronously", func(t *testing.T) {
		client := &asyncCtrlBTestClient{
			browserFlowTestClient: &browserFlowTestClient{},
			subagentsResult:       true,
		}
		m := NewBasicStateModel()
		m.Agent = client
		m.CommandsLoaded = true
		m.Receiving = true

		updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
		m = updated.(BasicStateModel)
		if client.subagentsCalls != 0 || client.bashCalls != 0 {
			t.Fatalf("Ctrl+B on hub client must not block Update synchronously: subagents=%d bash=%d", client.subagentsCalls, client.bashCalls)
		}
		if cmd == nil {
			t.Fatal("expected async tea.Cmd from Ctrl+B on hub client")
		}
		res := cmd()
		if op, ok := res.(hubBackgroundOpResultMsg); !ok || !op.handled {
			t.Fatalf("cmd() = %#v, want hubBackgroundOpResultMsg{handled: true}", res)
		}
		if client.subagentsCalls != 1 || client.bashCalls != 0 {
			t.Fatalf("calls = (subagents=%d, bash=%d), want (1, 0)", client.subagentsCalls, client.bashCalls)
		}
	})

	t.Run("falls back to BackgroundBash then CycleTab asynchronously", func(t *testing.T) {
		client := &asyncCtrlBTestClient{
			browserFlowTestClient: &browserFlowTestClient{},
			subagentsResult:       false,
			bashResult:            false,
		}
		m := NewBasicStateModel()
		m.Agent = client
		m.CommandsLoaded = true
		m.Receiving = true
		m.Subagents = []*SubagentTabState{{ID: "child-1", Name: "helper", Status: agent.SubagentStatusRunning}}

		updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
		m = updated.(BasicStateModel)
		if cmd == nil {
			t.Fatal("expected async tea.Cmd from Ctrl+B on hub client")
		}
		res := cmd()
		if client.subagentsCalls != 1 || client.bashCalls != 1 {
			t.Fatalf("calls = (subagents=%d, bash=%d), want (1, 1)", client.subagentsCalls, client.bashCalls)
		}
		updated, _ = m.Update(res)
		fs, ok := updated.(FullScreenOutputStateModel)
		if !ok || fs.ActiveTabID != "child-1" {
			t.Fatalf("expected fallback to CycleTab(-1) into FullScreenOutputStateModel for child-1, got %T active=%q", updated, m.ActiveTabID)
		}
	})
}
