package main

// Phase 5 executor and parity smoke. TestPhase5ExecutorSwitchHubSmoke drives
// a real in-process hub daemon (real socket, real supervisor, mock provider,
// fake ssh.Runner so the executor flow needs no sshd) with protocol-level
// clients across legs (a)-(c): controller connects a fake-transport remote
// profile hub-side, switches the session executor mid-turn while the viewer
// streams executor_state frames, a first-prompt title lands in sessions_list
// on both clients through the hub-side summarizer alone, and a viewer joining
// mid-session gets the live subagent tabs through subagents_state and inspects
// a running child through subagent_inspect; executor_switch during the live
// subagent gets the typed subagents_running refusal.
// TestPhase5SessionParityHubSmoke covers legs (e)-(f): --system-prompt attach
// params reach the default session's first turn, and a foreign-directory row
// resumed through the sessions flow lands in the attached cross-directory
// session. Leg (d) — the `tui mock` visual harness (scripts capture tests in
// pkg/ui/tui/component) — is covered by the package tests the phase gate runs.
// The Phase 4 legs in phase4_smoke_test.go stay untouched as regression
// guards; nothing here renames or replaces them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/wire"
)

const (
	phase5SmokeTitle      = "P5 hub titled session"
	phase5SmokeToken      = "phase5-smoke-token"
	phase5SmokeSystemMark = "P5 SMOKE SYSTEM MARKER"
)

// phase5MockServer is the phase-5 provider stand-in: it answers the hub-side
// title summarizer's non-streaming completion with a fixed title (so a title
// appearing in sessions_list proves the daemon produced it), streams tool
// calls that spawn a held-open background subagent, answers ordinary turns as
// SSE, and records every request body for the attach-params leg.
type phase5MockServer struct {
	server       *httptest.Server
	mu           sync.Mutex
	requests     []map[string]any
	spawnSeen    bool
	childRelease chan struct{}
	childOnce    sync.Once
}

func newPhase5MockServer(t *testing.T) *phase5MockServer {
	t.Helper()
	mock := &phase5MockServer{childRelease: make(chan struct{})}
	t.Cleanup(mock.releaseChild)
	mock.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		mock.mu.Lock()
		mock.requests = append(mock.requests, payload)
		spawned := mock.spawnSeen
		latestUser := ""
		summaryRequest := false
		if messages, ok := payload["messages"].([]any); ok {
			for _, entry := range messages {
				message, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				content, _ := message["content"].(string)
				switch message["role"] {
				case "user":
					latestUser = content
				case "system":
					if strings.Contains(content, "short title") {
						summaryRequest = true
					}
				}
			}
		}
		streaming, _ := payload["stream"].(bool)
		switch {
		case summaryRequest:
			mock.mu.Unlock()
			writer.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"choices": []any{map[string]any{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": phase5SmokeTitle},
					"finish_reason": "stop",
				}},
			})
		case latestUser == "P5 SMOKE CHILD":
			mock.mu.Unlock()
			select {
			case <-mock.childRelease:
			case <-time.After(25 * time.Second):
			}
			for _, word := range []string{"p5", "smoke", "child", "answer"} {
				writeSmokeChunk(writer, map[string]any{"content": word + " "})
				time.Sleep(250 * time.Millisecond)
			}
			writeSmokeCompletion(writer, map[string]any{"finish_reason": "stop"}, "stop")
		case latestUser == "p5 seed a background subagent" && !spawned:
			mock.spawnSeen = true
			mock.mu.Unlock()
			writeSmokeCompletion(writer, map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0, "id": "p5-spawn", "type": "function",
					"function": map[string]any{"name": "spawn_subagent", "arguments": `{"prompt":"P5 SMOKE CHILD","background":true}`},
				}},
			}, "tool_calls")
		case streaming:
			mock.mu.Unlock()
			writeSmokeCompletion(writer, map[string]any{"content": "p5 smoke answer " + latestUser}, "stop")
		default:
			mock.mu.Unlock()
			writer.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"choices": []any{map[string]any{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "p5 smoke default"},
					"finish_reason": "stop",
				}},
			})
		}
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

func (m *phase5MockServer) releaseChild() {
	m.childOnce.Do(func() { close(m.childRelease) })
}

func (m *phase5MockServer) systemMessages() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var seen []string
	for _, payload := range m.requests {
		messages, _ := payload["messages"].([]any)
		for _, entry := range messages {
			message, _ := entry.(map[string]any)
			if message["role"] != "system" {
				continue
			}
			if content, _ := message["content"].(string); !strings.Contains(content, "short title") {
				seen = append(seen, content)
			}
		}
	}
	return seen
}

func (m *phase5MockServer) sawSystemPrompt(marker string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, payload := range m.requests {
		messages, _ := payload["messages"].([]any)
		for _, entry := range messages {
			message, _ := entry.(map[string]any)
			if message["role"] != "system" {
				continue
			}
			if content, _ := message["content"].(string); strings.Contains(content, marker) {
				return true
			}
		}
	}
	return false
}

func writeSmokeChunk(writer http.ResponseWriter, delta map[string]any) {
	if writer.Header().Get("Content-Type") == "" {
		writer.Header().Set("Content-Type", "text/event-stream")
	}
	encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta}}})
	fmt.Fprintf(writer, "data: %s\n\n", encoded)
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

func writeSmokeCompletion(writer http.ResponseWriter, delta map[string]any, reason string) {
	writer.Header().Set("Content-Type", "text/event-stream")
	encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": reason}}})
	fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", encoded)
}

// phase5FakeRunner is the daemon-side stand-in for ssh.Runner (the cmd-level
// twin of pkg/hub's test fake): the probe reports a Linux host whose installed
// executor already matches the daemon's own "dev" build version, and the
// bridge stream is a net.Pipe served by a real in-process executor.Daemon.
type phase5FakeRunner struct {
	daemon *executor.Daemon
	mu     sync.Mutex
	opened int
	closed int
}

func newPhase5FakeRunner() *phase5FakeRunner {
	return &phase5FakeRunner{daemon: executor.NewDaemon("dev", 0)}
}

func (r *phase5FakeRunner) counters() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened, r.closed
}

func (r *phase5FakeRunner) RunSSH(_ context.Context, _ ssh.Target, _ string, _ io.Reader) (string, string, error) {
	return "Linux\nx86_64\ndev\n", "", nil
}

func (r *phase5FakeRunner) StartSSHStream(_ context.Context, _ ssh.Target, _ string) (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	r.mu.Lock()
	r.opened++
	r.mu.Unlock()
	go r.daemon.ServeConn(server)
	return &phase5CountedStream{ReadWriteCloser: client, runner: r}, nil
}

func (r *phase5FakeRunner) LocalGoVersion(_ context.Context) (string, error) {
	return "", errors.New("fake runner has no local Go")
}

func (r *phase5FakeRunner) LocalCrossBuild(_ context.Context, _, _, _, _ string) ([]byte, error) {
	return nil, errors.New("fake runner does not cross-compile")
}

func (r *phase5FakeRunner) FindLocalSourceDir() string { return "" }

type phase5CountedStream struct {
	io.ReadWriteCloser
	runner    *phase5FakeRunner
	closeOnce sync.Once
}

func (s *phase5CountedStream) Close() error {
	err := s.ReadWriteCloser.Close()
	s.closeOnce.Do(func() {
		s.runner.mu.Lock()
		s.runner.closed++
		s.runner.mu.Unlock()
	})
	return err
}

// startPhase5Daemon serves an in-process hub daemon on a unix socket with the
// fake executor runner and waits until the socket answers the dial-and-auth
// handshake.
// phase5Daemon is a running in-process hub daemon handle: cancel stops it
// through the context, waitStopped blocks until ServeDaemon has returned by
// any path (shutdown RPC or cancel).
type phase5Daemon struct {
	cancel  context.CancelFunc
	stopped chan struct{}
	logPath string
}

func (d *phase5Daemon) waitStopped(t *testing.T, label string) {
	t.Helper()
	select {
	case <-d.stopped:
	case <-time.After(20 * time.Second):
		if data, readErr := os.ReadFile(d.logPath); readErr == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			start := 0
			if len(lines) > 25 {
				start = len(lines) - 25
			}
			t.Errorf("%s; daemon log tail:\n%s", label, strings.Join(lines[start:], "\n"))
		} else {
			t.Errorf("%s (daemon log unreadable: %v)", label, readErr)
		}
	}
}

// startPhase5Daemon serves an in-process hub daemon on a unix socket with the
// fake executor runner and waits until the socket answers the dial handshake.
func startPhase5Daemon(t *testing.T, socketPath, workDir string, runner *phase5FakeRunner) *phase5Daemon {
	t.Helper()
	logFile, logErr := os.Create(filepath.Join(t.TempDir(), "phase5-hub.log"))
	if logErr != nil {
		t.Fatalf("open phase 5 hub log: %v", logErr)
	}
	t.Cleanup(func() {
		_ = logFile.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		serveErr := hub.ServeDaemon(ctx, hub.DaemonOptions{
			SocketPath:     socketPath,
			Token:          phase5SmokeToken,
			WorkDir:        workDir,
			IdleTimeout:    0,
			DetachGrace:    2 * time.Second,
			ExecutorRunner: runner,
			Logger:         slog.New(slog.NewTextHandler(logFile, nil)),
		})
		if serveErr != nil && !errors.Is(serveErr, context.Canceled) {
			t.Errorf("phase 5 hub daemon serve error: %v", serveErr)
		}
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
	})
	readyDeadline := time.After(20 * time.Second)
	for {
		probe, probeErr := net.Dial("unix", socketPath)
		if probeErr == nil {
			_ = probe.Close()
			break
		}
		select {
		case <-stopped:
			t.Fatalf("phase 5 hub daemon socket never came up: %v (daemon stopped, see %s)", probeErr, logFile.Name())
		case <-readyDeadline:
			t.Fatalf("phase 5 hub daemon socket never came up: %v (see %s)", probeErr, logFile.Name())
		case <-time.After(100 * time.Millisecond):
		}
	}
	return &phase5Daemon{cancel: cancel, stopped: stopped, logPath: logFile.Name()}
}

// TestPhase5ExecutorSwitchHubSmoke covers the Phase 5 legs (a)-(c) against a
// real daemon with the fake-transport executor and protocol-level clients.
func TestPhase5ExecutorSwitchHubSmoke(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mock := newPhase5MockServer(t)
	writeTestHubConfig(t, home, mock.server.URL, phase5SmokeToken)

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0o755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("init hub database: %v", err)
	}
	profile, err := database.SaveRemoteExecutorProfile(db.RemoteExecutorProfile{
		Host: "phase5-fake.test", User: "smoke", Nickname: "fake",
	})
	if err != nil {
		t.Fatalf("seed executor profile: %v", err)
	}
	if sqlDB, sqlErr := database.DB.DB(); sqlErr == nil {
		_ = sqlDB.Close()
	}

	socketPath := filepath.Join(t.TempDir(), "phase5-hub.sock")
	runner := newPhase5FakeRunner()
	daemon := startPhase5Daemon(t, socketPath, directory, runner)
	transport := &hubTransport{socketPath: socketPath, token: phase5SmokeToken}

	controller := dialSmokeClient(t, transport)
	controllerEvents, cancelControllerEvents := controller.Subscribe()
	defer cancelControllerEvents()

	// Leg (b): the first turn finalizes and the hub-side summarizer titles
	// the session. The row title must appear through sessions_list for both
	// clients; no client-side summarizer exists on these protocol clients.
	turn1 := startSmokeTurn(t, controller, "p5 titled session prompt alpha")
	awaitSmokeTurnEnd(t, controllerEvents, turn1)
	titleDeadline := time.After(25 * time.Second)
	var titledRowID string
	for titledRowID == "" {
		rows, listErr := controller.SessionsList("")
		if listErr != nil {
			t.Fatalf("controller sessions_list: %v", listErr)
		}
		for _, row := range rows {
			if row.Title == phase5SmokeTitle {
				titledRowID = row.ID
			}
		}
		if titledRowID == "" {
			select {
			case <-titleDeadline:
				t.Fatalf("sessions_list never carried the hub-summarized title %q: %+v", phase5SmokeTitle, rows)
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	// Leg (a): the viewer joins the live default session, then the controller
	// dials the fake-transport profile hub-side, completes the work-dir step,
	// and switches the session executor mid-session.
	viewer := dialSmokeClient(t, transport)
	viewerEvents, cancelViewerEvents := viewer.Subscribe()
	defer cancelViewerEvents()
	viewAttach, err := viewer.ViewSession(titledRowID)
	if err != nil {
		t.Fatalf("sessions_view: %v", err)
	}
	if viewAttach.Role != "viewer" {
		t.Fatalf("viewer attach = %+v, want the viewer role", viewAttach)
	}

	list, err := controller.ExecutorsList()
	if err != nil {
		t.Fatalf("executors_list: %v", err)
	}
	profileSeen := false
	for _, entry := range list.Profiles {
		if entry.ID == profile.ID {
			profileSeen = true
		}
	}
	if !profileSeen {
		t.Fatalf("executors_list profiles = %+v, want the seeded profile %s", list.Profiles, profile.ID)
	}
	connect, err := controller.ExecutorsConnect(profile.ID)
	if err != nil {
		t.Fatalf("executors_connect: %v", err)
	}
	if !connect.NeedsWorkDir {
		t.Fatalf("connect result = %+v, want needs_work_dir", connect)
	}
	if opened, _ := runner.counters(); opened != 1 {
		t.Fatalf("runner streams after connect = %d, want the hub-side dial (1)", opened)
	}
	workDir := filepath.Join(t.TempDir(), "remote-work")
	created, err := controller.ExecutorsCreate(wire.ExecutorsCreateParams{
		ProfileID: profile.ID, WorkDir: workDir, CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("executors_create: %v", err)
	}
	if !created.Executor.Ready || created.Executor.ID != profile.ID || !created.Executor.IsRemote {
		t.Fatalf("create result = %+v, want a ready remote executor for %s", created, profile.ID)
	}
	switched, err := controller.ExecutorSwitch(profile.ID)
	if err != nil {
		t.Fatalf("executor_switch: %v", err)
	}
	if switched.State.ID != profile.ID || !switched.State.IsRemote || switched.State.WorkDir != workDir {
		t.Fatalf("switch state = %+v, want the remote executor on %s", switched.State, workDir)
	}

	// The viewer sees the switch as executor_state frames on its stream.
	remoteStateSeen := false
	viewerDeadline := time.After(20 * time.Second)
	for !remoteStateSeen {
		select {
		case event := <-viewerEvents:
			if event == nil {
				continue
			}
			if event.Kind == agent.EventKindExecutorState && event.ExecutorState != nil && event.ExecutorState.ID == profile.ID {
				remoteStateSeen = true
			}
		case <-viewerDeadline:
			t.Fatal("viewer never streamed the executor_state frame for the switched executor")
		}
	}

	// Mid-session work runs bound to the remote executor and journals.
	turn2 := startSmokeTurn(t, controller, "p5 remote workdir turn")
	awaitSmokeTurnEnd(t, controllerEvents, turn2)
	page, err := controller.TranscriptWindow(titledRowID, 100, "")
	if err != nil {
		t.Fatalf("transcript_tail on the switched session: %v", err)
	}
	if !strings.Contains(windowItemsText(page.Window), "p5 remote workdir turn") {
		t.Fatalf("switched session transcript = %q, want the remote turn", windowItemsText(page.Window))
	}

	// Leg (c): a background subagent goes live; the viewer mid-session seeds
	// its tabs through subagents_state and inspects the running child's
	// transcript through subagent_inspect; executor_switch while the child
	// runs gets the typed subagents_running refusal.
	turn3 := startSmokeTurn(t, controller, "p5 seed a background subagent")
	var childID string
	subagentDeadline := time.After(25 * time.Second)
	for childID == "" {
		state, stateErr := viewer.SubagentsState(titledRowID)
		if stateErr != nil {
			t.Fatalf("subagents_state: %v", stateErr)
		}
		for _, entry := range state.Subagents {
			if entry.Background && entry.ID != "" {
				childID = entry.ID
				if entry.ParentID == "" {
					t.Fatalf("live subagent entry = %+v, want the parent id populated", entry)
				}
			}
		}
		if childID == "" {
			select {
			case <-subagentDeadline:
				t.Fatal("subagents_state never reported the live background child")
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	if _, err := controller.SubagentsState(titledRowID); err != nil {
		t.Fatalf("controller subagents_state: %v", err)
	}
	inspect, err := viewer.SubagentInspect(childID, 20, "")
	if err != nil {
		t.Fatalf("subagent_inspect on the live child: %v", err)
	}
	if switchErr := mustFailSwitch(t, controller, "local"); !strings.Contains(switchErr.Error(), "subagents_running") {
		t.Fatalf("executor_switch during a live subagent = %v, want the subagents_running refusal", switchErr)
	}

	// Releasing the held child lets it stream; the inspect follows the live
	// child's transcript through the hub-side per-subagent projector.
	mock.releaseChild()
	inspectDeadline := time.After(25 * time.Second)
	for !strings.Contains(windowItemsText(inspect.Window), "p5 smoke child answer") {
		select {
		case <-inspectDeadline:
			t.Fatalf("live child inspect never produced the child's streamed answer: %+v", inspect)
		case <-time.After(250 * time.Millisecond):
			inspect, err = viewer.SubagentInspect(childID, 20, "")
			if err != nil {
				t.Fatalf("subagent_inspect while the child streams: %v", err)
			}
		}
	}
	if inspect.SubagentID != childID {
		t.Fatalf("child inspect = %+v, want transcript for %s", inspect, childID)
	}
	for _, item := range inspect.Window.Items {
		if item.Kind == "notice" && item.State == "failed" {
			t.Fatalf("live child transcript carries an error item: %q", item.Text)
		}
	}
	awaitSmokeTurnEnd(t, controllerEvents, turn3)
	childDone := time.After(25 * time.Second)
	for {
		state, stateErr := viewer.SubagentsState(titledRowID)
		if stateErr != nil {
			t.Fatalf("subagents_state after release: %v", stateErr)
		}
		running := false
		for _, entry := range state.Subagents {
			if entry.ID == childID && (entry.State == "running" || entry.State == "waiting_for_subagent") {
				running = true
			}
		}
		if !running {
			break
		}
		select {
		case <-childDone:
			t.Fatalf("background child %s never drained after release: %+v", childID, state.Subagents)
		case <-time.After(250 * time.Millisecond):
		}
	}

	// Shutdown closes what the hub registry still holds.
	if err := controller.Shutdown(); err != nil {
		t.Fatalf("shutdown RPC: %v", err)
	}
	daemon.waitStopped(t, "phase 5 hub daemon did not stop after shutdown")
	opened, closed := runner.counters()
	if opened == 0 || closed != opened {
		t.Fatalf("runner streams after shutdown = %d open/%d closed, want every registry connection closed", opened, closed)
	}
}

func mustFailSwitch(t *testing.T, client *tui.RemoteAgentClient, executorID string) error {
	t.Helper()
	_, err := client.ExecutorSwitch(executorID)
	if err == nil {
		t.Fatalf("executor_switch(%s) unexpectedly succeeded", executorID)
	}
	return err
}

// TestPhase5SessionParityHubSmoke covers legs (e)-(f): attach params
// (--system-prompt) reach the default session's first turn, and a foreign
// row resumed through the sessions flow lands in the attached
// cross-directory session.
func TestPhase5SessionParityHubSmoke(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mock := newPhase5MockServer(t)
	writeTestHubConfig(t, home, mock.server.URL, phase5SmokeToken)

	directoryA, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical dir A: %v", err)
	}
	directoryB, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical dir B: %v", err)
	}
	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0o755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("init hub database: %v", err)
	}
	foreignRow := createSmokeRow(t, database, directoryB, "phase5 foreign resume row")
	homeRow := createSmokeRow(t, database, directoryA, "phase5 home restore row")
	if sqlDB, sqlErr := database.DB.DB(); sqlErr == nil {
		_ = sqlDB.Close()
	}

	socketPath := filepath.Join(t.TempDir(), "phase5-parity.sock")
	daemon := startPhase5Daemon(t, socketPath, directoryA, nil)
	transport := &hubTransport{socketPath: socketPath, token: phase5SmokeToken}

	// Leg (e): --system-prompt travels as attach params on the restore that
	// builds the hub's default runtime (the TUI's hub startup path). The
	// client rejects the seeded baseline and keeps talking to the freshly
	// built default: the marker must land on that session's first provider
	// request.
	controller := dialSmokeClient(t, transport)
	controller.SetAttachParams(wire.AttachParams{SystemPrompt: phase5SmokeSystemMark})
	preparedHome, err := controller.PrepareRestore(homeRow.ID)
	if err != nil {
		t.Fatalf("prepare_restore on the home row: %v", err)
	}
	if preparedHome.AttachID == "" || preparedHome.Session.ID != homeRow.ID {
		t.Fatalf("prepare_restore result = %+v, want a pending restore of %s", preparedHome, homeRow.ID)
	}
	if err := controller.RestoreReject(preparedHome.AttachID, "smoke: start fresh instead"); err != nil {
		t.Fatalf("restore reject on the home row: %v", err)
	}
	controllerEvents, cancelControllerEvents := controller.Subscribe()
	defer cancelControllerEvents()
	turn := startSmokeTurn(t, controller, "p5 system probe turn")
	awaitSmokeTurnEnd(t, controllerEvents, turn)
	if !mock.sawSystemPrompt(phase5SmokeSystemMark) {
		for _, payload := range mock.systemMessages() {
			t.Logf("provider system message: %q", payload)
		}
		t.Fatal("the default session's provider request never carried the --system-prompt attach param")
	}

	// Leg (f): a foreign-directory row resumed through the sessions flow
	// lands in the attached cross-directory session.
	resumer := dialSmokeClient(t, transport)
	resumerEvents, cancelResumerEvents := resumer.Subscribe()
	defer cancelResumerEvents()
	foreignList, err := resumer.SessionsList(directoryB)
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
	coldAttach, err := resumer.AttachSession(foreignRow.ID)
	if err != nil {
		t.Fatalf("sessions_attach (resume) on the foreign row: %v", err)
	}
	if coldAttach.AttachID == "" {
		t.Fatalf("resume attach = %+v, want a restore handoff", coldAttach)
	}
	prepared, err := resumer.CommitHubRestore(coldAttach.AttachID)
	if err != nil {
		t.Fatalf("restore commit: %v", err)
	}
	if prepared.Session.ID != foreignRow.ID {
		t.Fatalf("restore baseline session = %+v, want the foreign row %s", prepared.Session, foreignRow.ID)
	}
	if err := resumer.WatchSession(coldAttach); err != nil {
		t.Fatalf("watch resumed session: %v", err)
	}
	resumeTurn := startSmokeTurn(t, resumer, "p5 foreign resume turn")
	awaitSmokeTurnEnd(t, resumerEvents, resumeTurn)
	row := waitForSmokeSessionState(t, resumer, foreignRow.ID, "live")
	if row.Directory != directoryB {
		t.Fatalf("resumed foreign row = %+v, want directory %s", row, directoryB)
	}
	page, err := resumer.TranscriptWindow(foreignRow.ID, 100, "")
	if err != nil {
		t.Fatalf("transcript_tail on the resumed foreign row: %v", err)
	}
	if !strings.Contains(windowItemsText(page.Window), "p5 foreign resume turn") {
		t.Fatalf("resumed transcript = %q, want the foreign resume turn", windowItemsText(page.Window))
	}

	if err := controller.Shutdown(); err != nil {
		t.Fatalf("shutdown RPC: %v", err)
	}
	daemon.waitStopped(t, "phase 5 parity hub daemon did not stop after shutdown")
}
