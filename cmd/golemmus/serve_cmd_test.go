package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/web"
	"github.com/yookoala/golemmus/pkg/wire"
)

func reserveGatewayLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve local port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitForGatewayHealthz(t *testing.T, addr string) {
	t.Helper()
	url := fmt.Sprintf("http://%s/healthz", addr)
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", url)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestServeCommandFlagDefaults(t *testing.T) {
	cmd := newServeCommand()
	httpFlag := cmd.Flags().Lookup("http")
	if httpFlag == nil || httpFlag.DefValue != web.DefaultListenAddr {
		t.Fatalf("--http default = %v, want %q", httpFlag, web.DefaultListenAddr)
	}
	for _, name := range []string{"hub", "dir", "token", "allow-origin", "static-dir"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("missing expected flag --%s", name)
		}
	}
}

func TestServeGatewayProxiesLocalUnixHub(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	token := "local-gw-token"

	a := agent.NewAgent()
	go a.Run()
	rt := hub.NewRuntime(a)
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	d := hub.NewDaemon(h, token, 0)
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	hubCtx, hubCancel := context.WithCancel(context.Background())
	go func() { _ = d.ServeListener(hubCtx, ln) }()
	t.Cleanup(func() {
		hubCancel()
		d.Close()
		_ = a.Exit()
	})

	httpAddr := reserveGatewayLocalAddr(t)
	gwCtx, gwCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeGateway(gwCtx, serveGatewayOptions{
			HTTPAddr: httpAddr,
			HubAddr:  socketPath,
		})
	}()

	waitForGatewayHealthz(t, httpAddr)

	wsCtx, wsCancel := context.WithTimeout(gwCtx, 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, fmt.Sprintf("ws://%s/ws", httpAddr), nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.CloseNow()

	authReq, _ := json.Marshal(wire.Request{
		ID:     "auth-1",
		Method: wire.MethodAuth,
		Params: json.RawMessage(fmt.Sprintf(`{"token":%q}`, token)),
	})
	if err := wsConn.Write(wsCtx, websocket.MessageText, authReq); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	_, authReply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("read auth: %v", err)
	}
	if !strings.Contains(string(authReply), `"ok":true`) {
		t.Fatalf("auth reply = %s, want ok:true", string(authReply))
	}

	pingReq, _ := json.Marshal(wire.Request{ID: "ping-1", Method: wire.MethodPing})
	if err := wsConn.Write(wsCtx, websocket.MessageText, pingReq); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	_, pingReply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if !strings.Contains(string(pingReply), `"pong"`) {
		t.Fatalf("ping reply = %s, want pong", string(pingReply))
	}

	gwCancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServeGateway error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServeGateway did not exit on context cancel")
	}
}

func TestServeGatewayProxiesSSHHub(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	origFactory := sshCommandFactory
	t.Cleanup(func() { sshCommandFactory = origFactory })

	sshCommandFactory = func(args []string) *exec.Cmd {
		script := `while IFS= read -r line; do printf '{"id":"ping-ssh","result":{"status":"pong","protocol_version":1}}\n'; done`
		return exec.Command("sh", "-c", script)
	}

	httpAddr := reserveGatewayLocalAddr(t)
	gwCtx, gwCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeGateway(gwCtx, serveGatewayOptions{
			HTTPAddr: httpAddr,
			HubAddr:  "ssh://example-host",
			Token:    "ssh-gw-secret",
		})
	}()

	waitForGatewayHealthz(t, httpAddr)

	// 1. Bad token is rejected.
	badCtx, badCancel := context.WithTimeout(gwCtx, 3*time.Second)
	defer badCancel()
	badConn, _, err := websocket.Dial(badCtx, fmt.Sprintf("ws://%s/ws", httpAddr), nil)
	if err != nil {
		t.Fatalf("dial ws (bad): %v", err)
	}
	defer badConn.CloseNow()
	badAuth, _ := json.Marshal(wire.Request{
		ID:     "auth-bad",
		Method: wire.MethodAuth,
		Params: json.RawMessage(`{"token":"wrong"}`),
	})
	if err := badConn.Write(badCtx, websocket.MessageText, badAuth); err != nil {
		t.Fatalf("write bad auth: %v", err)
	}
	_, badReply, err := badConn.Read(badCtx)
	if err != nil {
		t.Fatalf("read bad auth: %v", err)
	}
	if !strings.Contains(string(badReply), "authentication failed") {
		t.Fatalf("bad auth reply = %s, want authentication failed", string(badReply))
	}

	// 2. Valid token authenticates and proxies ping to the SSH bridge.
	wsCtx, wsCancel := context.WithTimeout(gwCtx, 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, fmt.Sprintf("ws://%s/ws", httpAddr), nil)
	if err != nil {
		t.Fatalf("dial ws (ok): %v", err)
	}
	defer wsConn.CloseNow()

	okAuth, _ := json.Marshal(wire.Request{
		ID:     "auth-ok",
		Method: wire.MethodAuth,
		Params: json.RawMessage(`{"token":"ssh-gw-secret"}`),
	})
	if err := wsConn.Write(wsCtx, websocket.MessageText, okAuth); err != nil {
		t.Fatalf("write ok auth: %v", err)
	}
	_, authReply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("read ok auth: %v", err)
	}
	if !strings.Contains(string(authReply), `"ok":true`) {
		t.Fatalf("ok auth reply = %s, want ok:true", string(authReply))
	}

	pingReq, _ := json.Marshal(wire.Request{ID: "ping-ssh", Method: wire.MethodPing})
	if err := wsConn.Write(wsCtx, websocket.MessageText, pingReq); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	_, pingReply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if !strings.Contains(string(pingReply), `"pong"`) {
		t.Fatalf("ssh ping reply = %s, want pong", string(pingReply))
	}

	gwCancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServeGateway ssh error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServeGateway ssh did not exit on context cancel")
	}
}

func TestServeGatewayReportsUnreachableHubError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	missingSocket := filepath.Join(t.TempDir(), "does-not-exist.sock")
	httpAddr := reserveGatewayLocalAddr(t)

	gwCtx, gwCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeGateway(gwCtx, serveGatewayOptions{
			HTTPAddr: httpAddr,
			HubAddr:  missingSocket,
		})
	}()

	waitForGatewayHealthz(t, httpAddr)

	wsCtx, wsCancel := context.WithTimeout(gwCtx, 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, fmt.Sprintf("ws://%s/ws", httpAddr), nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.CloseNow()

	authReq, _ := json.Marshal(wire.Request{
		ID:     "auth-err",
		Method: wire.MethodAuth,
		Params: json.RawMessage(`{"token":"any"}`),
	})
	if err := wsConn.Write(wsCtx, websocket.MessageText, authReq); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	_, reply, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("read error reply: %v", err)
	}
	if !strings.Contains(string(reply), `"id":"auth-err"`) || !strings.Contains(string(reply), "hub unavailable") {
		t.Fatalf("unexpected gateway error reply: %s", string(reply))
	}

	gwCancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServeGateway error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServeGateway did not exit on context cancel")
	}
}
