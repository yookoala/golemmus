package main

// Phase 4 multi-client attach smoke. TestPhase4MultiClientHubSmoke drives the
// real hub daemon child (real sockets, real supervisor, mock provider) with
// protocol-level clients for the attach/view/grace/cross-directory/shutdown
// legs. TestPhase4TUIBrowserSmokePTY drives the actual TUI binary over a real
// PTY and skips cleanly when the environment has no PTY (CI-safe). Leg (e) —
// the sim path and the Phase 3 socket-hub legs — stays covered by the package
// tests in main_test.go, which the phase gate runs on every change.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

const (
	phase4SmokeGrace = 2 * time.Second
	phase4SmokeToken = "phase4-smoke-token"
)

// slowMockStreamServer answers chat completions as a chunked SSE stream with
// a delay between chunks, so smoke legs can attach or detach mid-turn.
func slowMockStreamServer(t *testing.T, reply string, delay time.Duration) *httptest.Server {
	t.Helper()
	words := strings.Fields(reply)
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := writer.(http.Flusher)
		for _, word := range words {
			fmt.Fprintf(writer, "data: %s\n\n", `{"choices":[{"delta":{"content":"`+word+` "}}]}`)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(delay)
		}
		fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		if flusher != nil {
			flusher.Flush()
		}
	}))
}

// startSmokeDaemon spawns the real `golemmus-hub` child on a unix socket with
// a short detach grace and no idle timeout, and waits until it answers the
// dial-and-auth handshake.
func startSmokeDaemon(t *testing.T, hubBinary, workDir string) *hubTransport {
	t.Helper()
	t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", "1")
	socketPath := filepath.Join(t.TempDir(), "phase4-hub.sock")
	logPath := filepath.Join(t.TempDir(), "phase4-hub.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("open hub log: %v", err)
	}
	child := exec.Command(hubBinary,
		"--socket", socketPath,
		"--token", phase4SmokeToken,
		"--work-dir", workDir,
		"--idle-timeout", "0",
		"--detach-grace", phase4SmokeGrace.String(),
	)
	child.Stdout = logFile
	child.Stderr = logFile
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start hub child: %v", err)
	}
	transport := &hubTransport{
		address:    socketPath,
		socketPath: socketPath,
		token:      phase4SmokeToken,
		child:      child,
		pid:        child.Process.Pid,
		logFile:    logFile,
		logPath:    logPath,
		waitDone:   make(chan error, 1),
	}
	go func() { transport.waitDone <- child.Wait() }()
	t.Cleanup(func() {
		if child.Process != nil {
			_ = child.Process.Signal(syscall.SIGTERM)
			select {
			case <-transport.waitDone:
			case <-time.After(10 * time.Second):
				_ = child.Process.Kill()
			}
		}
		_ = logFile.Close()
	})
	readyClient, err := dialHubWithBackoff(context.Background(), socketPath, phase4SmokeToken, 20*time.Second)
	if err != nil {
		t.Fatalf("hub child did not become ready: %v (see %s)", err, logPath)
	}
	// Close the readiness probe: an open bare connection is an implicit
	// controller of the default runtime and would hold the busy gate.
	if err := readyClient.Close(); err != nil {
		t.Fatalf("close readiness client: %v", err)
	}
	return transport
}

func dialSmokeClient(t *testing.T, transport *hubTransport) *tui.RemoteAgentClient {
	t.Helper()
	client, err := dialHubWithBackoffOnce(transport.socketPath, transport.token)
	if err != nil {
		t.Fatalf("dial hub client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func smokeTurnID(prompt string) string {
	return "p4-" + strings.ReplaceAll(prompt, " ", "-")
}

func startSmokeTurn(t *testing.T, client *tui.RemoteAgentClient, prompt string) string {
	t.Helper()
	turnID := smokeTurnID(prompt)
	if err := client.Send(&agent.Request{Content: prompt, TurnID: turnID}); err != nil {
		t.Fatalf("send %q: %v", prompt, err)
	}
	return turnID
}

func awaitSmokeTurnEnd(t *testing.T, events <-chan *agent.Event, turnID string) {
	t.Helper()
	deadline := time.After(25 * time.Second)
	for {
		select {
		case event := <-events:
			if event == nil {
				t.Fatalf("event stream closed before turn %s ended", turnID)
			}
			if event.Kind == agent.EventKindTurn && event.End && event.TurnID == turnID {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn %s end event", turnID)
		}
	}
}

// firstLiveSmokeRow polls the hub-global sessions_list until some session
// holds a running agent (Live, whatever its attach state).
func firstLiveSmokeRow(t *testing.T, client *tui.RemoteAgentClient) component.SessionBrowserRow {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		rows, err := client.SessionsList("")
		if err != nil {
			t.Fatalf("sessions_list: %v", err)
		}
		for _, row := range rows {
			if row.Live {
				return row
			}
		}
		select {
		case <-deadline:
			t.Fatalf("sessions_list never reported a running session: %+v", rows)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func smokeSessionRow(t *testing.T, client *tui.RemoteAgentClient, sessionID string) component.SessionBrowserRow {
	t.Helper()
	deadline := time.After(20 * time.Second)
	var last []component.SessionBrowserRow
	for {
		rows, listErr := client.SessionsList("")
		if listErr != nil {
			t.Fatalf("sessions_list: %v", listErr)
		}
		last = rows
		for _, row := range last {
			if row.ID == sessionID {
				return row
			}
		}
		select {
		case <-deadline:
			t.Fatalf("sessions_list never reported session %s: %+v", sessionID, last)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// waitForSmokeSessionState polls sessions_list until the session reports the
// wanted hub state.
func waitForSmokeSessionState(t *testing.T, client *tui.RemoteAgentClient, sessionID, want string) component.SessionBrowserRow {
	t.Helper()
	deadline := time.After(20 * time.Second)
	var last component.SessionBrowserRow
	for {
		last = smokeSessionRow(t, client, sessionID)
		if last.State == want {
			return last
		}
		select {
		case <-deadline:
			t.Fatalf("session %s state = %q, want %q within the window", sessionID, last.State, want)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// createSmokeRow inserts a conversation row for one directory through the hub
// database before the daemon takes ownership of it.
func createSmokeRow(t *testing.T, database *db.DB, directory, title string) db.ConversationSession {
	t.Helper()
	transcriptData, err := json.Marshal(projector.New().Snapshot())
	if err != nil {
		t.Fatalf("encode empty transcript: %v", err)
	}
	row, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History:    []byte(`{"version":1,"messages":[{"role":"system","parts":[{"type":"text","text":"phase4 smoke history"}]},{"role":"human","parts":[{"type":"text","text":"smoke prompt"}]}],"last_user_index":1}`),
		Transcript: transcriptData,
		Preview:    title,
		Title:      title,
	})
	if err != nil {
		t.Fatalf("create smoke row in %s: %v", directory, err)
	}
	return row
}

func windowItemsText(window wire.Window) string {
	var texts strings.Builder
	for _, item := range window.Items {
		texts.WriteString(item.Text)
		texts.WriteString("\n")
	}
	return texts.String()
}

// TestPhase4MultiClientHubSmoke covers legs (a)-(d) of the Phase 4 smoke
// against a real hub daemon child: mid-turn viewer join with the controller
// gate, controller close with the viewer streaming through detached and a
// window re-attach, a cross-directory attach bound to its own row, and
// shutdown saving every runtime and releasing every lease. Leg (e) stays with
// the package tests (sim + Phase 3 legs) that the phase gate runs.
func TestPhase4MultiClientHubSmoke(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := slowMockStreamServer(t, "alpha bravo charlie delta echo foxtrot golf hotel", 150*time.Millisecond)
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, phase4SmokeToken)

	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	directoryA, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical dir A: %v", err)
	}
	directoryB, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical dir B: %v", err)
	}

	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("init hub database: %v", err)
	}
	foreignRow := createSmokeRow(t, database, directoryB, "phase4 foreign row")
	if sqlDB, sqlErr := database.DB.DB(); sqlErr == nil {
		_ = sqlDB.Close()
	}

	hubBinary := buildHubBinary(t)
	transport := startSmokeDaemon(t, hubBinary, directoryA)

	// Leg (a): the controller runs a long mock turn; a second client joins as
	// viewer mid-turn, streams the same turn, and is gated out of sending.
	controller := dialSmokeClient(t, transport)
	if _, err := controller.CreateSession(directoryA); err != nil {
		t.Fatalf("sessions_create: %v", err)
	}
	controllerEvents, cancelControllerEvents := controller.Subscribe()
	defer cancelControllerEvents()
	turnA := startSmokeTurn(t, controller, "controller turn alpha")

	viewer := dialSmokeClient(t, transport)
	liveRow := firstLiveSmokeRow(t, viewer)
	viewAttach, err := viewer.ViewSession(liveRow.ID)
	if err != nil {
		t.Fatalf("sessions_view: %v", err)
	}
	if viewAttach.Role != "viewer" || viewAttach.AttachID != "" {
		t.Fatalf("viewer attach = %+v, want a live viewer role with no handoff", viewAttach)
	}
	viewerEvents, cancelViewerEvents := viewer.Subscribe()
	defer cancelViewerEvents()
	awaitSmokeTurnEnd(t, viewerEvents, turnA)

	sendErr := viewer.Send(&agent.Request{Content: "viewer send", TurnID: "p4-viewer-send"})
	if sendErr == nil || !strings.Contains(sendErr.Error(), "controller") {
		t.Fatalf("viewer send error = %v, want the controller-role rejection", sendErr)
	}
	awaitSmokeTurnEnd(t, controllerEvents, turnA)

	// Leg (b): the controller starts a second turn and its transport closes
	// mid-turn. The viewer keeps streaming through the shared session — with a
	// viewer still attached the runtime stays live (it only detaches once no
	// connection remains) — and a fresh client re-attaches and continues live.
	turnB := startSmokeTurn(t, controller, "detach continuation bravo")
	if err := controller.Close(); err != nil {
		t.Fatalf("close controller transport: %v", err)
	}
	awaitSmokeTurnEnd(t, viewerEvents, turnB)
	if row := smokeSessionRow(t, viewer, liveRow.ID); row.State != "idle" || row.Live {
		t.Fatalf("session after the controller left and turn finished with a viewer on it = %+v, want state=idle live=false (warm in memory)", row)
	}

	rejoin := dialSmokeClient(t, transport)
	rejoinAttach, err := rejoin.AttachSession(liveRow.ID)
	if err != nil {
		t.Fatalf("window re-attach: %v", err)
	}
	if rejoinAttach.AttachID != "" || rejoinAttach.Role != "controller" {
		t.Fatalf("re-attach = %+v, want a live controller join without a handoff", rejoinAttach)
	}
	rejoinEvents, cancelRejoinEvents := rejoin.Subscribe()
	defer cancelRejoinEvents()
	if row := smokeSessionRow(t, rejoin, liveRow.ID); row.State != "attached" {
		t.Fatalf("session state after re-attach = %q, want attached", row.State)
	}
	turnC := startSmokeTurn(t, rejoin, "reattach continuation charlie")
	awaitSmokeTurnEnd(t, rejoinEvents, turnC)
	// The viewer never left the session: it streamed the detached window and
	// the re-attached continuation alike.
	awaitSmokeTurnEnd(t, viewerEvents, turnC)

	// Everyone leaves: the default runtime stays hub-owned detached and
	// re-attaching still joins live.
	if err := rejoin.DetachSession(liveRow.ID); err != nil {
		t.Fatalf("detach after the window demo: %v", err)
	}
	_ = rejoin.Close()
	_ = viewer.Close()
	outsider := dialSmokeClient(t, transport)
	waitForSmokeSessionState(t, outsider, liveRow.ID, "idle")
	reattach, err := outsider.AttachSession(liveRow.ID)
	if err != nil || reattach.AttachID != "" || reattach.Role != "controller" {
		t.Fatalf("post-detach re-attach = %+v (%v), want a live controller join", reattach, err)
	}
	if err := outsider.DetachSession(liveRow.ID); err != nil {
		t.Fatalf("outsider detach: %v", err)
	}

	// Leg (c): the foreign-directory row shows up under its own directory,
	// attaches through the restore handshake, and runs bound to that row.
	cross := dialSmokeClient(t, transport)
	foreignList, err := cross.SessionsList(directoryB)
	if err != nil {
		t.Fatalf("sessions_list %s: %v", directoryB, err)
	}
	foundForeign := false
	for _, row := range foreignList {
		if row.ID == foreignRow.ID && row.Directory == directoryB {
			foundForeign = true
		}
	}
	if !foundForeign {
		t.Fatalf("sessions_list %s omits the foreign row: %+v", directoryB, foreignList)
	}
	coldAttach, err := cross.AttachSession(foreignRow.ID)
	if err != nil {
		t.Fatalf("cold attach: %v", err)
	}
	if coldAttach.AttachID == "" || coldAttach.Session == nil || coldAttach.Session.Directory != directoryB {
		t.Fatalf("cold attach = %+v, want a restore handoff over the directory-B row", coldAttach)
	}
	if _, err := cross.CommitHubRestore(coldAttach.AttachID); err != nil {
		t.Fatalf("restore commit: %v", err)
	}
	crossEvents, cancelCrossEvents := cross.Subscribe()
	defer cancelCrossEvents()
	// Re-point the event stream at the attached session's journal, the way
	// the TUI's browser flow does after a cold attach.
	if _, err := cross.WatchSession(coldAttach); err != nil {
		t.Fatalf("watch attached session: %v", err)
	}
	turnD := startSmokeTurn(t, cross, "cross directory prompt delta")
	awaitSmokeTurnEnd(t, crossEvents, turnD)
	if row := waitForSmokeSessionState(t, cross, foreignRow.ID, "attached"); row.Directory != directoryB {
		t.Fatalf("attached foreign row = %+v, want directory %s", row, directoryB)
	}
	page, err := cross.TranscriptWindow(foreignRow.ID, 100, "")
	if err != nil {
		t.Fatalf("transcript_tail on the attached foreign row: %v", err)
	}
	pageText := windowItemsText(page.Window)
	if !strings.Contains(pageText, "cross directory prompt delta") || !strings.Contains(pageText, "hotel") {
		t.Fatalf("attached foreign transcript = %q, want the cross-directory turn", pageText)
	}

	// Leg (d): shutdown saves every running runtime and releases every lease.
	if err := cross.Shutdown(); err != nil {
		t.Fatalf("shutdown RPC: %v", err)
	}
	select {
	case waitErr := <-transport.waitDone:
		_ = waitErr
	case <-time.After(20 * time.Second):
		t.Fatal("hub child did not exit after the shutdown RPC")
	}

	reloaded, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("reopen hub database: %v", err)
	}
	rowsA, err := reloaded.ListConversationSessions(directoryA)
	if err != nil {
		t.Fatalf("list dir A rows: %v", err)
	}
	if len(rowsA) != 1 {
		t.Fatalf("dir A rows = %d, want exactly the default session", len(rowsA))
	}
	if !strings.Contains(string(rowsA[0].Transcript), "detach continuation bravo") ||
		!strings.Contains(string(rowsA[0].Transcript), "reattach continuation charlie") {
		t.Fatalf("default row transcript omits the detached/re-attached turns: %s", rowsA[0].Transcript)
	}
	if rowsA[0].LeaseToken != "" {
		t.Fatalf("default row lease after shutdown = %q, want released", rowsA[0].LeaseToken)
	}
	rowsB, err := reloaded.ListConversationSessions(directoryB)
	if err != nil {
		t.Fatalf("list dir B rows: %v", err)
	}
	if len(rowsB) != 1 || rowsB[0].ID != foreignRow.ID {
		t.Fatalf("dir B rows = %+v, want exactly the foreign row", rowsB)
	}
	if !strings.Contains(string(rowsB[0].Transcript), "cross directory prompt delta") {
		t.Fatalf("foreign row transcript omits the cross-directory turn: %s", rowsB[0].Transcript)
	}
	if rowsB[0].LeaseToken != "" {
		t.Fatalf("foreign row lease after shutdown = %q, want released", rowsB[0].LeaseToken)
	}
}

// openSmokePTY allocates a master/slave PTY pair through /dev/ptmx and skips
// the caller when the environment has none (CI-safe).
func openSmokePTY(t *testing.T) (*os.File, string) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no PTY available for the phase 4 TUI smoke: %v", err)
	}
	var lock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&lock))); errno != 0 {
		_ = master.Close()
		t.Skipf("could not unlock PTY: %v", errno)
	}
	var minor int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&minor))); errno != 0 {
		_ = master.Close()
		t.Skipf("could not resolve PTY name: %v", errno)
	}
	winsize := struct{ Row, Col, X, Y uint16 }{Row: 40, Col: 120}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&winsize))); errno != 0 {
		_ = master.Close()
		t.Fatalf("set PTY size: %v", errno)
	}
	return master, fmt.Sprintf("/dev/pts/%d", minor)
}

// TestPhase4TUIBrowserSmokePTY runs the real TUI binary over a real PTY
// against the smoke hub: the prompt bar opens the session browser with
// /sessions (the browser header lands on screen), ctrl+g closes it, and Ctrl-C
// exits cleanly with the shared hub child left serving. Skips when no PTY
// exists.
func TestPhase4TUIBrowserSmokePTY(t *testing.T) {
	master, slaveName := openSmokePTY(t)
	defer master.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	server := slowMockStreamServer(t, "hotel india juliett", 100*time.Millisecond)
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, phase4SmokeToken)

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	hubBinary := buildHubBinary(t)
	transport := startSmokeDaemon(t, hubBinary, directory)
	binary := buildGolemmusBinary(t)

	slave, err := os.OpenFile(slaveName, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open PTY slave %s: %v", slaveName, err)
	}
	defer slave.Close()

	tuiLogPath := filepath.Join(t.TempDir(), "phase4-tui.log")
	tuiLog, err := os.Create(tuiLogPath)
	if err != nil {
		t.Fatalf("open TUI log: %v", err)
	}
	defer tuiLog.Close()

	tuiCmd := exec.Command(binary, "tui", "--hub", transport.socketPath)
	tuiCmd.Stdin = slave
	tuiCmd.Stdout = slave
	tuiCmd.Stderr = tuiLog
	tuiCmd.Env = append(os.Environ(), "TERM=xterm-256color")
	if err := tuiCmd.Start(); err != nil {
		t.Fatalf("start TUI under PTY: %v", err)
	}
	t.Cleanup(func() {
		if tuiCmd.Process != nil {
			_ = tuiCmd.Process.Kill()
		}
	})

	seen := make(chan string, 1)
	var seenOnce sync.Once
	go func() {
		var buffer strings.Builder
		chunk := make([]byte, 4096)
		for {
			read, readErr := master.Read(chunk)
			buffer.Write(chunk[:read])
			if strings.Contains(buffer.String(), "Sessions") {
				seenOnce.Do(func() { seen <- buffer.String() })
			}
			if readErr != nil {
				seenOnce.Do(func() { seen <- buffer.String() })
				return
			}
		}
	}()

	// Let the TUI paint its startup frame, then drive the browser keys.
	time.Sleep(2 * time.Second)
	if _, err := master.Write([]byte("/sessions\r")); err != nil {
		t.Fatalf("write /sessions to PTY: %v", err)
	}
	var output string
	select {
	case output = <-seen:
	case <-time.After(25 * time.Second):
		t.Fatalf("TUI PTY output never showed the session browser (TUI log: %s)", readTail(tuiLogPath))
	}
	if !strings.Contains(output, "Sessions") {
		t.Fatalf("PTY output has no session browser:\n%s", output)
	}

	if _, err := master.Write([]byte{0x07}); err != nil { // ctrl+g closes the browser
		t.Fatalf("write ctrl+g to PTY: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := master.Write([]byte{0x03}); err != nil { // first Ctrl-C arms quit confirmation
		t.Fatalf("write first ctrl+c to PTY: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := master.Write([]byte{0x03}); err != nil { // second Ctrl-C confirms quit
		t.Fatalf("write second ctrl+c to PTY: %v", err)
	}
	exitDone := make(chan error, 1)
	go func() { exitDone <- tuiCmd.Wait() }()
	select {
	case exitErr := <-exitDone:
		_ = exitErr
	case <-time.After(25 * time.Second):
		t.Fatal("TUI did not exit after ctrl+c")
	}

	// The shared hub stays up while a TUI client leaves (leg (b)'s daemon side).
	probe := dialSmokeClient(t, transport)
	if err := probe.Shutdown(); err != nil {
		t.Fatalf("hub daemon not serving after the TUI client left (shutdown): %v", err)
	}
	select {
	case waitErr := <-transport.waitDone:
		_ = waitErr
	case <-time.After(20 * time.Second):
		t.Fatal("hub child did not exit after shutdown")
	}
}

func readTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("read %s: %v", path, err)
	}
	if len(data) > 2000 {
		data = data[len(data)-2000:]
	}
	return string(data)
}
