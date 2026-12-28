package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

func TestHubTransportSemiPersistentVsEphemeral(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Slow streaming mock server so the session stays actively running when
	// client 1 disconnects and client 2 reconnects.
	releaseStream := make(chan struct{})
	streamStarted := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"working\"}}]}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case streamStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseStream:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	defer close(releaseStream)

	writeTestHubConfig(t, home, upstream.URL, "")
	binary := buildHubBinary(t)
	useHubBinary(t, binary)

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}

	// 1. Semi-persistent mode spawns hub on DefaultSocketPath with --exit-when-idle.
	first, err := startOrConnectLocalHub(context.Background(), slog.Default(), directory, "", "", config.HubModeSemiPersistent)
	if err != nil {
		t.Fatalf("start semi-persistent hub: %v", err)
	}
	if first.child == nil {
		t.Fatal("expected first semi-persistent launch to spawn a hub child")
	}
	if !first.isSharedOrExternal() {
		t.Fatal("expected shared semi-persistent launcher transport to report isSharedOrExternal() == true")
	}
	if first.socketPath != hub.DefaultSocketPath() {
		t.Fatalf("semi-persistent socket = %q, want %q", first.socketPath, hub.DefaultSocketPath())
	}
	hasExitFlag := false
	for _, arg := range first.child.Args {
		if arg == "--exit-when-idle" {
			hasExitFlag = true
			break
		}
	}
	if !hasExitFlag {
		t.Fatalf("semi-persistent child args missing --exit-when-idle: %v", first.child.Args)
	}

	// Start a turn so the session is running in the hub.
	created, err := first.client.CreateSession(directory)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := first.client.Send(&agent.Request{Content: "keep running", TurnID: "semi-turn-1"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-streamStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn stream to start")
	}

	// Dynamically toggling Hub Mode to ephemeral on the shared launcher
	// transport must NOT shut down the shared hub or delete hub.log on Close().
	first.SetMode(config.HubModeEphemeral)
	if err := first.Close(); err != nil {
		t.Fatalf("first.Close(): %v", err)
	}
	if _, err := os.Stat(first.logPath); err != nil {
		t.Fatalf("shared hub log %q was removed on Close after SetMode(ephemeral): %v", first.logPath, err)
	}
	select {
	case err := <-first.waitDone:
		t.Fatalf("shared semi-persistent hub exited prematurely after SetMode(ephemeral) + Close: %v", err)
	case <-time.After(250 * time.Millisecond):
	}

	// Second client attaches to the already-running semi-persistent hub (no new child).
	second, err := startOrConnectLocalHub(context.Background(), slog.Default(), directory, "", "", config.HubModeSemiPersistent)
	if err != nil {
		t.Fatalf("second semi-persistent connect: %v", err)
	}
	if second.child != nil {
		t.Fatal("expected second client to attach to existing semi-persistent hub, not spawn a new child")
	}
	sessions, err := second.client.SessionsList(directory)
	if err != nil {
		t.Fatalf("SessionsList on reconnected client: %v", err)
	}
	found := false
	for _, s := range sessions {
		if s.ID == created.SessionID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("reconnected client did not see session %q in %+v", created.SessionID, sessions)
	}

	// Release the running stream and close client 2 -> hub exits cleanly once idle!
	releaseStream <- struct{}{}
	if err := second.Close(); err != nil {
		t.Fatalf("second.Close(): %v", err)
	}
	select {
	case err := <-first.waitDone:
		if err != nil {
			t.Fatalf("semi-persistent hub exited with error: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("semi-persistent hub did not exit after all clients disconnected and session became idle")
	}

	// 2. Ephemeral mode shuts down the private hub immediately on Close().
	eph, err := startOrConnectLocalHub(context.Background(), slog.Default(), directory, "", "", config.HubModeEphemeral)
	if err != nil {
		t.Fatalf("start ephemeral hub: %v", err)
	}
	if eph.child == nil {
		t.Fatal("expected ephemeral mode to spawn private child")
	}
	if eph.isSharedOrExternal() {
		t.Fatal("expected owned private ephemeral transport to report isSharedOrExternal() == false")
	}
	ephSock := eph.socketPath
	if err := eph.Close(); err != nil {
		t.Fatalf("ephemeral Close: %v", err)
	}
	if _, err := os.Stat(ephSock); !os.IsNotExist(err) {
		t.Fatalf("ephemeral socket %q still exists after Close: %v", ephSock, err)
	}
}

func TestHubTransportPersistentModeStaysRunningAcrossExit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	writeTestHubConfig(t, home, "http://127.0.0.1:1", "")
	binary := buildHubBinary(t)
	useHubBinary(t, binary)

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}

	first, err := startOrConnectLocalHub(context.Background(), slog.Default(), directory, "", "", config.HubModePersistent)
	if err != nil {
		t.Fatalf("start persistent hub: %v", err)
	}
	t.Cleanup(func() {
		// Ensure persistent hub child is shut down after test completes.
		if c, dialErr := dialHubWithBackoffOnce(first.socketPath, first.token); dialErr == nil {
			_ = c.Shutdown()
			_ = c.Close()
		}
		select {
		case <-first.waitDone:
		case <-time.After(3 * time.Second):
		}
	})
	if first.child == nil {
		t.Fatal("expected first persistent launch to spawn a hub child")
	}
	if !first.isSharedOrExternal() {
		t.Fatal("expected persistent transport to report isSharedOrExternal() == true")
	}
	if first.socketPath != hub.DefaultSocketPath() {
		t.Fatalf("persistent socket = %q, want %q", first.socketPath, hub.DefaultSocketPath())
	}
	hasIdleZero := false
	for i, arg := range first.child.Args {
		if arg == "--exit-when-idle" {
			t.Fatalf("persistent child args must not include --exit-when-idle: %v", first.child.Args)
		}
		if arg == "--idle-timeout" && i+1 < len(first.child.Args) && first.child.Args[i+1] == "0" {
			hasIdleZero = true
		}
	}
	if !hasIdleZero {
		t.Fatalf("persistent child args missing --idle-timeout 0: %v", first.child.Args)
	}

	// Closing client must NOT shut down the persistent hub, even when idle.
	if err := first.Close(); err != nil {
		t.Fatalf("first.Close(): %v", err)
	}
	select {
	case err := <-first.waitDone:
		t.Fatalf("persistent hub exited after client Close: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	// Second client attaches to the still-running persistent hub without spawning.
	second, err := startOrConnectLocalHub(context.Background(), slog.Default(), directory, "", "", config.HubModePersistent)
	if err != nil {
		t.Fatalf("second persistent connect: %v", err)
	}
	if second.child != nil {
		t.Fatal("expected second client to attach to existing persistent hub, not spawn a new child")
	}
	if err := second.client.Shutdown(); err != nil {
		t.Fatalf("explicit Shutdown: %v", err)
	}
	_ = second.Close()
	select {
	case err := <-first.waitDone:
		if err != nil {
			t.Fatalf("persistent hub exited with error after explicit Shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("persistent hub did not exit after explicit Shutdown")
	}
}

func TestHubTransportCloseSkipsShutdownRPCOnForceQuit(t *testing.T) {
	t.Cleanup(tui.ResetForceQuit)

	clientSide, serverSide := net.Pipe()
	defer serverSide.Close()

	client := tui.NewRemoteAgentClient(clientSide)
	transport := &hubTransport{
		client:   client,
		mode:     config.HubModeEphemeral,
		external: false,
	}

	tui.RequestForceQuit()
	done := make(chan error, 1)
	go func() {
		done <- transport.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("force-quit Close() error = %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("force-quit Close() hung instead of skipping Shutdown RPC")
	}
}
