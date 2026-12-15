package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yookoala/golemmus/pkg/web"
	"github.com/yookoala/golemmus/pkg/wire"
)

func reserveFreeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve local port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestServeCommandFlagDefaults(t *testing.T) {
	cmd := newServeCommand()
	httpFlag := cmd.Flags().Lookup("http")
	if httpFlag == nil || httpFlag.DefValue != web.DefaultListenAddr {
		t.Fatalf("--http default = %v, want %q", httpFlag, web.DefaultListenAddr)
	}
	idleFlag := cmd.Flags().Lookup("idle-timeout")
	if idleFlag == nil || idleFlag.DefValue != "0s" {
		t.Fatalf("--idle-timeout default = %v, want 0s", idleFlag)
	}
	for _, name := range []string{"socket", "token", "work-dir", "detach-grace", "allow-origin", "static-dir", "webrtc", "signal", "webrtc-manual", "hub-id", "web-url", "no-qr"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("missing expected flag --%s", name)
		}
	}
	if noQR := cmd.Flags().Lookup("no-qr"); noQR == nil || noQR.DefValue != "false" {
		t.Fatalf("--no-qr default = %v, want false", noQR)
	}
	if webURLFlag := cmd.Flags().Lookup("web-url"); webURLFlag == nil || webURLFlag.DefValue != defaultPairingWebURL {
		t.Fatalf("--web-url default = %v, want %q", webURLFlag, defaultPairingWebURL)
	}
}

func TestHubServeRunsUnixSocketAndWebSocketConcurrently(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workDir := t.TempDir()
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	httpAddr := reserveFreeLocalAddr(t)
	token := "hub-serve-test-token"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := newRootCommand()
	root.SetArgs([]string{
		"serve",
		"--http", httpAddr,
		"--socket", socketPath,
		"--token", token,
		"--work-dir", workDir,
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- root.ExecuteContext(ctx)
	}()

	// Wait for /healthz to come up.
	healthURL := fmt.Sprintf("http://%s/healthz", httpAddr)
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(healthURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", healthURL)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify Unix socket is also live concurrently.
	unixConn, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial unix socket %s: %v", socketPath, err)
	}
	_ = unixConn.Close()

	// Verify /ws authenticates and responds to ping.
	wsURL := fmt.Sprintf("ws://%s/ws", httpAddr)
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws %s: %v", wsURL, err)
	}
	defer wsConn.CloseNow()

	authPayload, _ := json.Marshal(wire.Request{
		ID:     "auth-1",
		Method: wire.MethodAuth,
		Params: json.RawMessage(fmt.Sprintf(`{"token":%q}`, token)),
	})
	if err := wsConn.Write(wsCtx, websocket.MessageText, authPayload); err != nil {
		t.Fatalf("ws write auth: %v", err)
	}
	_, authReply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("ws read auth: %v", err)
	}
	if !strings.Contains(string(authReply), `"ok":true`) {
		t.Fatalf("unexpected auth reply: %s", string(authReply))
	}

	pingPayload, _ := json.Marshal(wire.Request{ID: "ping-1", Method: wire.MethodPing})
	if err := wsConn.Write(wsCtx, websocket.MessageText, pingPayload); err != nil {
		t.Fatalf("ws write ping: %v", err)
	}
	_, pingReply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("ws read ping: %v", err)
	}
	if !strings.Contains(string(pingReply), `"pong"`) {
		t.Fatalf("unexpected ping reply: %s", string(pingReply))
	}

	// Cancel context and verify clean shutdown.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serve exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("golemmus-hub serve did not exit after context cancellation")
	}
}
