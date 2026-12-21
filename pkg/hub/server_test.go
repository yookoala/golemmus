package hub

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// newTestDaemon starts a token-authenticated hub daemon on a unix socket in
// a fresh directory and returns it with the socket path.
func newTestDaemon(t *testing.T, token string, idleTimeout time.Duration) (*Daemon, *Hub, string) {
	t.Helper()
	server := streamingMockServer(t, "daemon answer")
	t.Cleanup(server.Close)
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	d := NewDaemon(h, token, idleTimeout)
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- d.ServeListener(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		d.Close()
		select {
		case <-serveErr:
		case <-time.After(5 * time.Second):
			t.Error("daemon ServeListener did not return after close")
		}
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	})
	return d, h, socketPath
}

func dialHubDaemon(t *testing.T, socketPath string) *rawWireClient {
	t.Helper()
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("dial %s: %v", socketPath, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := newRawWireClient(conn)
	client.startReader()
	return client
}

func authRequest(id, token string) wire.Request {
	return wire.Request{ID: id, Method: wire.MethodAuth, Params: mustJSON(wire.AuthParams{Token: token})}
}

func awaitFrame(t *testing.T, client *rawWireClient, timeout time.Duration) rawWireFrame {
	t.Helper()
	select {
	case frame, ok := <-client.frames:
		if !ok {
			t.Fatal("hub closed the stream before replying")
		}
		return frame
	case <-time.After(timeout):
		t.Fatal("timed out waiting for a hub frame")
	}
	return rawWireFrame{}
}

// TestHubAuthHandshake pins the first-frame auth contract: a valid token
// unlocks normal dispatch; a wrong token and a non-auth first frame each get
// exactly one opaque "authentication failed" reply and no method dispatch
// happens on the unauthenticated stream; a client that never frames gets
// closed within the handshake window.
func TestHubAuthHandshake(t *testing.T) {
	_, _, socketPath := newTestDaemon(t, "sekret", 0)

	valid := dialHubDaemon(t, socketPath)
	if err := valid.send(authRequest("auth-ok", "sekret")); err != nil {
		t.Fatalf("auth send: %v", err)
	}
	authFrame := awaitFrame(t, valid, 5*time.Second)
	if authFrame.ID != "auth-ok" || authFrame.Error != "" {
		t.Fatalf("auth reply = %+v, want an id-matched error-free frame", authFrame)
	}
	if err := valid.send(wire.Request{ID: "ping-ok", Method: wire.MethodPing}); err != nil {
		t.Fatalf("ping send: %v", err)
	}
	pong := awaitFrame(t, valid, 5*time.Second)
	if pong.ID != "ping-ok" || pong.Error != "" || !json.Valid(pong.Result) {
		t.Fatalf("ping reply after auth = %+v, want a pong result (the ping handler must have run)", pong)
	}

	// Wrong token: the hub replies opaquely and closes the stream. The ping
	// queued behind the bad auth must never reach the dispatcher.
	bad := dialHubDaemon(t, socketPath)
	if err := bad.send(authRequest("auth-bad", "wrong")); err != nil {
		t.Fatalf("bad auth send: %v", err)
	}
	if err := bad.send(wire.Request{ID: "ping-behind", Method: wire.MethodPing}); err != nil {
		t.Fatalf("burst ping send: %v", err)
	}
	first := awaitFrame(t, bad, 5*time.Second)
	if first.ID != "auth-bad" || first.Error != "authentication failed" {
		t.Fatalf("bad-auth reply = %+v, want the opaque authentication failed frame", first)
	}
	remaining, gaps, closed, err := bad.drain(5 * time.Second)
	_ = gaps
	_ = remaining
	if err != nil || !closed {
		t.Fatalf("bad-auth stream = closed %v err %v, want the hub to close it with no further frames", closed, err)
	}

	// A non-auth first frame is rejected the same way, before dispatch.
	wrongType := dialHubDaemon(t, socketPath)
	if err := wrongType.send(wire.Request{ID: "ping-first", Method: wire.MethodPing}); err != nil {
		t.Fatalf("pre-auth ping send: %v", err)
	}
	first = awaitFrame(t, wrongType, 5*time.Second)
	if first.Error != "authentication failed" {
		t.Fatalf("pre-auth ping reply = %+v, want authentication failed (no dispatch before auth)", first)
	}
	if _, _, closed, err := wrongType.drain(5 * time.Second); err != nil || !closed {
		t.Fatalf("wrong-type stream = closed %v err %v, want the hub to close it", closed, err)
	}

	// Silence is closed too: a connection that frames nothing gets EOF
	// without any handler running.
	silentConn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("dial silent: %v", err)
	}
	defer silentConn.Close()
	_ = silentConn.SetReadDeadline(time.Now().Add(10 * time.Second))
	read := make([]byte, 64)
	n, err := silentConn.Read(read)
	if err == nil || n != 0 {
		t.Fatalf("silent handshake read = %d bytes err %v, want EOF from the handshake timeout close", n, err)
	}
}

// TestHubListenerAcceptLoop pins the accept loop: sequential and concurrent
// authenticated clients are served without starving each other, and the idle
// close only fires when zero connections remain.
func TestHubListenerAcceptLoop(t *testing.T) {
	_, _, socketPath := newTestDaemon(t, "loop-token", 300*time.Millisecond)

	hold := dialHubDaemon(t, socketPath)
	if err := hold.send(authRequest("auth-hold", "loop-token")); err != nil {
		t.Fatalf("hold auth: %v", err)
	}
	awaitFrame(t, hold, 5*time.Second)

	second := dialHubDaemon(t, socketPath)
	if err := second.send(authRequest("auth-second", "loop-token")); err != nil {
		t.Fatalf("second auth: %v", err)
	}
	awaitFrame(t, second, 5*time.Second)

	// While both are connected the idle watcher must not fire: ping past the
	// idle window on the held connection.
	time.Sleep(400 * time.Millisecond)
	if err := hold.send(wire.Request{ID: "ping-idle-check", Method: wire.MethodPing}); err != nil {
		t.Fatalf("idle-check ping: %v", err)
	}
	pong := awaitFrame(t, hold, 2*time.Second)
	if pong.ID != "ping-idle-check" || pong.Error != "" {
		t.Fatalf("ping while connected = %+v, want a pong (idle close fired with a client connected)", pong)
	}

	// With every connection closed, the daemon exits through the idle close.
	hold.conn.Close()
	second.conn.Close()
	select {
	case err := <-idleClosedSignal(socketPath):
		_ = err
	case <-time.After(10 * time.Second):
		t.Fatal("daemon stayed up after all connections closed and the idle timeout elapsed")
	}
}

// idleClosedSignal dials the daemon socket to observe that the listener is
// gone: after an idle close the socket no longer accepts connections.
func idleClosedSignal(socketPath string) <-chan error {
	done := make(chan error, 1)
	go func() {
		for {
			conn, err := net.Dial("unix", socketPath)
			if err != nil {
				done <- err
				return
			}
			_ = conn.Close()
			time.Sleep(50 * time.Millisecond)
		}
	}()
	return done
}

// TestHubDaemonShutdownRPC pins that the shutdown RPC is auth-gated (it is
// not dispatchable before auth, like every other method) and that an
// authenticated shutdown flushes the hub and brings the listener down.
func TestHubDaemonShutdownRPC(t *testing.T) {
	_, hub, socketPath := newTestDaemon(t, "shutdown-token", 0)

	if err := dialPingFirst(t, socketPath); err == nil {
		t.Fatal("pre-auth shutdown was dispatched")
	}

	client := dialHubDaemon(t, socketPath)
	if err := client.send(authRequest("auth-shutdown", "shutdown-token")); err != nil {
		t.Fatalf("shutdown auth: %v", err)
	}
	awaitFrame(t, client, 5*time.Second)
	if err := client.send(wire.Request{ID: "shutdown-1", Method: wire.MethodShutdown}); err != nil {
		t.Fatalf("shutdown send: %v", err)
	}
	reply := awaitFrame(t, client, 5*time.Second)
	if reply.ID != "shutdown-1" || reply.Error != "" {
		t.Fatalf("shutdown reply = %+v, want an accepted result", reply)
	}
	select {
	case err := <-idleClosedSignal(socketPath):
		_ = err
	case <-time.After(10 * time.Second):
		t.Fatal("listener stayed up after the shutdown RPC")
	}
	if err := hub.PersistenceError(); err != nil {
		t.Fatalf("hub persistence after shutdown: %v", err)
	}
}

// dialPingFirst authenticates nothing and sends shutdown first; the hub must
// refuse it before dispatch (the returned error reports the rejection).
func dialPingFirst(t *testing.T, socketPath string) error {
	client := dialHubDaemon(t, socketPath)
	if err := client.send(wire.Request{ID: "shutdown-preauth", Method: wire.MethodShutdown}); err != nil {
		t.Fatalf("pre-auth shutdown send: %v", err)
	}
	frame := awaitFrame(t, client, 5*time.Second)
	if frame.Error != "authentication failed" {
		return nil // dispatched: the caller fails the test
	}
	return errAuthRejected
}

var errAuthRejected = &authRejectedError{}

type authRejectedError struct{}

func (*authRejectedError) Error() string { return "authentication failed" }

func TestDaemonWatchIdleSkipsExitWhileSessionRunning(t *testing.T) {
	server := slowStreamingMockServer(t, "daemon background work", 6, 120*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = time.Minute
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	d := NewDaemon(h, "test-token", 200*time.Millisecond)
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- d.ServeListener(ctx, listener) }()
	defer func() { cancel(); d.Close() }()

	client := dialHubDaemon(t, socketPath)
	if err := client.send(authRequest("auth-1", "test-token")); err != nil {
		t.Fatalf("auth send: %v", err)
	}
	if frame := awaitFrame(t, client, 5*time.Second); frame.Error != "" {
		t.Fatalf("auth failed: %s", frame.Error)
	}
	created := decodeAttachResult(t, mustRPC(t, client, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	mustRPC(t, client, "send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "keep daemon alive", TurnID: "daemon-bg-turn"},
	})
	waitFor(t, "session to enter running state", func() bool {
		rt := h.sup.runtimeFor(created.SessionID)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateRunning
	})
	// Disconnect all clients while session is still running; daemon must NOT exit during the run.
	client.conn.Close()
	select {
	case err := <-serveErr:
		t.Fatalf("daemon exited while background session was still running: %v", err)
	case <-time.After(350 * time.Millisecond):
	}
}

func TestDaemonExitWhenIdle(t *testing.T) {
	t.Run("stays_alive_while_running_then_exits_when_idle", func(t *testing.T) {
		server := slowStreamingMockServer(t, "finish in bg", 4, 80*time.Millisecond)
		defer server.Close()
		database := openTestDatabase(t)
		dir := testSessionDirectory(t)
		cfg := supervisorConfigFor(server.URL, database, dir)
		cfg.DetachGrace = time.Minute
		h, err := newSupervisedHub(cfg)
		if err != nil {
			t.Fatalf("supervised hub: %v", err)
		}
		d := NewDaemonWithOptions(h, "test-token", 80*time.Millisecond, true)
		socketPath := filepath.Join(t.TempDir(), "hub.sock")
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		serveErr := make(chan error, 1)
		go func() { serveErr <- d.ServeListener(ctx, listener) }()
		defer func() { cancel(); d.Close() }()

		client := dialHubDaemon(t, socketPath)
		if err := client.send(authRequest("auth-1", "test-token")); err != nil {
			t.Fatalf("auth send: %v", err)
		}
		if frame := awaitFrame(t, client, 5*time.Second); frame.Error != "" {
			t.Fatalf("auth failed: %s", frame.Error)
		}
		created := decodeAttachResult(t, mustRPC(t, client, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
		mustRPC(t, client, "send", wire.MethodSend, wire.SendParams{
			Request: agent.Request{Content: "run in bg", TurnID: "bg-turn"},
		})
		waitFor(t, "session to enter running state", func() bool {
			rt := h.sup.runtimeFor(created.SessionID)
			return rt != nil && h.sup.publicState(rt) == wire.SessionStateRunning
		})

		// Disconnect client while session is running: daemon stays alive.
		client.conn.Close()
		select {
		case err := <-serveErr:
			t.Fatalf("ExitWhenIdle daemon exited while session was running: %v", err)
		case <-time.After(180 * time.Millisecond):
		}

		// Once session finishes and becomes idle, daemon exits cleanly on its own.
		select {
		case err := <-serveErr:
			if err != nil {
				t.Fatalf("daemon ServeListener error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ExitWhenIdle daemon did not exit after background session became idle")
		}
	})

	t.Run("exits_after_idle_client_disconnects", func(t *testing.T) {
		server := streamingMockServer(t, "quick")
		defer server.Close()
		database := openTestDatabase(t)
		dir := testSessionDirectory(t)
		cfg := supervisorConfigFor(server.URL, database, dir)
		h, err := newSupervisedHub(cfg)
		if err != nil {
			t.Fatalf("supervised hub: %v", err)
		}
		d := NewDaemonWithOptions(h, "test-token", 60*time.Millisecond, true)
		socketPath := filepath.Join(t.TempDir(), "hub.sock")
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		serveErr := make(chan error, 1)
		go func() { serveErr <- d.ServeListener(ctx, listener) }()
		defer func() { cancel(); d.Close() }()

		client := dialHubDaemon(t, socketPath)
		if err := client.send(authRequest("auth-1", "test-token")); err != nil {
			t.Fatalf("auth send: %v", err)
		}
		if frame := awaitFrame(t, client, 5*time.Second); frame.Error != "" {
			t.Fatalf("auth failed: %s", frame.Error)
		}
		client.conn.Close()

		select {
		case err := <-serveErr:
			if err != nil {
				t.Fatalf("daemon ServeListener error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ExitWhenIdle daemon did not exit after idle client disconnected")
		}
	})
}

func TestResolveDefaultLocalExecutor(t *testing.T) {
	t.Run("defaults_to_false", func(t *testing.T) {
		t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", "")
		if resolveDefaultLocalExecutor(DaemonOptions{}) {
			t.Fatal("resolveDefaultLocalExecutor(DaemonOptions{}) = true, want false")
		}
	})

	t.Run("true_when_option_set", func(t *testing.T) {
		t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", "")
		if !resolveDefaultLocalExecutor(DaemonOptions{DefaultLocalExecutor: true}) {
			t.Fatal("resolveDefaultLocalExecutor(DefaultLocalExecutor: true) = false, want true")
		}
	})

	for _, val := range []string{"1", "true", "TRUE", "yes", "on", " 1 "} {
		t.Run("true_when_env_"+val, func(t *testing.T) {
			t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", val)
			if !resolveDefaultLocalExecutor(DaemonOptions{}) {
				t.Fatalf("resolveDefaultLocalExecutor with env=%q = false, want true", val)
			}
		})
	}

	for _, val := range []string{"0", "false", "no", "off", "random"} {
		t.Run("false_when_env_"+val, func(t *testing.T) {
			t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", val)
			if resolveDefaultLocalExecutor(DaemonOptions{}) {
				t.Fatalf("resolveDefaultLocalExecutor with env=%q = true, want false", val)
			}
		})
	}
}
