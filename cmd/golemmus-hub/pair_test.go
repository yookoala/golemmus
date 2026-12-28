package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

func startTestHubSocketDaemon(t *testing.T) (socketPath, masterToken string, d *hub.Daemon) {
	t.Helper()
	dir := t.TempDir()
	socketPath = filepath.Join(dir, "hub.sock")
	masterToken = "cli-test-master-token"

	database, err := db.InitDB(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := database.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	a := agent.NewAgent()
	go a.Run()
	rt, err := hub.NewRuntimeWithPersistence(a, database, dir)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	h.SetPairingInfo(hub.PairingEndpointInfo{
		WebURL:      "https://golemmus.github.io/app/",
		SignalURL:   "https://ntfy.sh",
		HubID:       "hub-cli-test",
		Fingerprint: "AA:BB",
		HTTPAddr:    "127.0.0.1:4242",
	})
	d = hub.NewDaemon(h, masterToken, 0)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_ = d.ServeListener(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		d.Close()
		_ = a.Exit()
	})
	return socketPath, masterToken, d
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCommand()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func TestHubCLIPairApproveDenyDevices(t *testing.T) {
	socketPath, masterToken, _ := startTestHubSocketDaemon(t)

	// 1. `golemmus-hub pair --no-qr`
	out, err := runCLI(t, "pair", "--socket", socketPath, "--token", masterToken, "--no-qr", "--label", "Phone")
	if err != nil {
		t.Fatalf("pair command failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "gpc_") || !strings.Contains(out, "#") {
		t.Fatalf("unexpected pair output:\n%s", out)
	}

	// 2. Initiate Option 2 pair_request over unix socket and approve via `golemmus-hub approve`.
	c, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial unix: %v", err)
	}
	defer c.Close()
	r := bufio.NewReader(c)
	reqFrame, _ := json.Marshal(wire.Request{
		ID:     "pr-cli-1",
		Method: wire.MethodPairRequest,
		Params: json.RawMessage(`{"device_name":"Browser CLI Test"}`),
	})
	_, _ = c.Write(append(reqFrame, '\n'))

	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read pair_challenge: %v", err)
	}
	var notif wire.Notification
	_ = json.Unmarshal(line, &notif)
	var ch wire.PairChallengeParams
	_ = json.Unmarshal(notif.Params, &ch)

	approveOut, err := runCLI(t, "approve", ch.VerifyCode, "--socket", socketPath, "--token", masterToken, "--user", "alice")
	if err != nil {
		t.Fatalf("approve command failed: %v\n%s", err, approveOut)
	}
	if !strings.Contains(approveOut, "Approved device") {
		t.Fatalf("unexpected approve output: %s", approveOut)
	}

	// Client gets AuthResult with DeviceID.
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	authLine, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read auth resp: %v", err)
	}
	var authResp wire.Response
	_ = json.Unmarshal(authLine, &authResp)
	var authRes wire.AuthResult
	_ = json.Unmarshal(authResp.Result, &authRes)
	if !authRes.OK || authRes.DeviceID == "" {
		t.Fatalf("unexpected authRes: %+v", authRes)
	}

	// 3. `golemmus-hub devices list`
	listOut, err := runCLI(t, "devices", "list", "--socket", socketPath, "--token", masterToken)
	if err != nil {
		t.Fatalf("devices list failed: %v\n%s", err, listOut)
	}
	if !strings.Contains(listOut, authRes.DeviceID) || !strings.Contains(listOut, "Browser CLI Test") {
		t.Fatalf("expected device in list output:\n%s", listOut)
	}

	// 4. `golemmus-hub devices revoke <id>`
	revOut, err := runCLI(t, "devices", "revoke", authRes.DeviceID, "--socket", socketPath, "--token", masterToken)
	if err != nil {
		t.Fatalf("devices revoke failed: %v\n%s", err, revOut)
	}
	if !strings.Contains(revOut, "Revoked device") {
		t.Fatalf("unexpected revoke output: %s", revOut)
	}

	// 5. Deny flow via `golemmus-hub deny`
	c2, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial unix 2: %v", err)
	}
	defer c2.Close()
	r2 := bufio.NewReader(c2)
	_, _ = c2.Write(append(reqFrame, '\n'))
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	line2, _ := r2.ReadBytes('\n')
	var notif2 wire.Notification
	_ = json.Unmarshal(line2, &notif2)
	var ch2 wire.PairChallengeParams
	_ = json.Unmarshal(notif2.Params, &ch2)

	denyOut, err := runCLI(t, "deny", ch2.VerifyCode, "--socket", socketPath, "--token", masterToken)
	if err != nil {
		t.Fatalf("deny command failed: %v\n%s", err, denyOut)
	}
	if !strings.Contains(denyOut, "Denied pairing request") {
		t.Fatalf("unexpected deny output: %s", denyOut)
	}
}
