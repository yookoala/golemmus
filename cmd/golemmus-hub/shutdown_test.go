package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestShutdownCommandNotRunning(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "missing.sock")

	out := &bytes.Buffer{}
	cmd := newRootCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"shutdown", "--socket", socketPath, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("shutdown on missing socket: %v", err)
	}
	var report shutdownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal shutdown report %q: %v", out.String(), err)
	}
	if report.Running || report.Shutdown || report.Busy {
		t.Fatalf("report = %+v, want running=false shutdown=false busy=false", report)
	}
}

func TestShutdownCommandIdleAndForce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	const secretToken = "shutdown-test-token"
	a := agent.NewAgent()
	go a.Run()
	t.Cleanup(func() { _ = a.Exit() })

	rt := hub.NewRuntime(a)
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	daemon := hub.NewDaemon(h, secretToken, 0)
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- daemon.ServeListener(ctx, listener)
	}()
	t.Cleanup(func() {
		daemon.Close()
		cancel()
	})

	out := &bytes.Buffer{}
	cmd := newRootCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"shutdown", "--socket", socketPath, "--token", secretToken, "--if-idle", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("shutdown --if-idle: %v", err)
	}
	var report shutdownReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal report %q: %v", out.String(), err)
	}
	if !report.Running || !report.Shutdown || report.Busy {
		t.Fatalf("report = %+v, want running=true shutdown=true busy=false", report)
	}

	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not exit after shutdown")
	}
}

func TestShutdownCommandIfIdleSkipsBusyDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	const secretToken = "busy-shutdown-token"
	dbPath := filepath.Join(t.TempDir(), "test.db")
	database, err := db.InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	workDir := t.TempDir()
	seedAgent := agent.NewAgent()
	seedAgent.InitializeHistory()
	historyBytes, err := seedAgent.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	seedProj := projector.New()
	if err := seedProj.AppendUserMessageForTurn("user:turn-1", "turn-1", "hello", "test-model", "test"); err != nil {
		t.Fatalf("seed transcript: %v", err)
	}
	transcriptBytes, err := json.Marshal(seedProj.Snapshot())
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	seeded, err := database.CreateConversationSession(workDir, db.SessionSnapshot{
		History:    historyBytes,
		Transcript: transcriptBytes,
		Preview:    "hello",
	})
	if err != nil {
		t.Fatalf("CreateConversationSession: %v", err)
	}

	a := agent.NewAgent()
	go a.Run()
	t.Cleanup(func() { _ = a.Exit() })

	rt, err := hub.NewRuntimeWithPersistence(a, database, workDir)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	daemon := hub.NewDaemon(h, secretToken, 0)
	socketPath := filepath.Join(t.TempDir(), "busy.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- daemon.ServeListener(ctx, listener)
	}()
	t.Cleanup(func() {
		daemon.Close()
		cancel()
	})

	// Attach a controller to the seeded session so it is reported as Live ("attached").
	ctrlConn, err := dialUnixSocket(socketPath)
	if err != nil {
		t.Fatalf("dial controller: %v", err)
	}
	defer ctrlConn.Close()
	ctrlReader, err := authenticateBridgeConn(ctrlConn, secretToken)
	if err != nil {
		t.Fatalf("auth controller: %v", err)
	}
	attachResp, err := sendHubRPC(ctrlConn, ctrlReader, "attach-1", wire.MethodSessionsAttach, wire.SessionsAttachParams{
		SessionID: seeded.ID,
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	var attachRes wire.SessionsAttachResult
	if err := json.Unmarshal(attachResp.Result, &attachRes); err != nil {
		t.Fatalf("unmarshal attach: %v", err)
	}
	if attachRes.AttachID != "" {
		if _, err := sendHubRPC(ctrlConn, ctrlReader, "commit-1", wire.MethodRestoreCommit, wire.RestoreCommitParams{
			AttachID: attachRes.AttachID,
		}); err != nil {
			t.Fatalf("restore_commit: %v", err)
		}
	}

	// 1. --if-idle must report busy=true and NOT shut down the daemon.
	out := &bytes.Buffer{}
	cmd := newRootCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"shutdown", "--socket", socketPath, "--token", secretToken, "--if-idle", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("shutdown --if-idle on busy daemon: %v", err)
	}
	var busyReport shutdownReport
	if err := json.Unmarshal(out.Bytes(), &busyReport); err != nil {
		t.Fatalf("unmarshal busy report %q: %v", out.String(), err)
	}
	if !busyReport.Running || !busyReport.Busy || busyReport.BusySessions < 1 || busyReport.Shutdown {
		t.Fatalf("busy report = %+v, want running=true busy=true busy_sessions>=1 shutdown=false", busyReport)
	}

	// Daemon must still be alive and responding to ping.
	if _, err := sendHubRPC(ctrlConn, ctrlReader, "ping-after-skip", wire.MethodPing, nil); err != nil {
		t.Fatalf("daemon died despite --if-idle busy skip: %v", err)
	}

	// 2. Without --if-idle (force), shutdown succeeds even with attached session.
	out.Reset()
	cmd = newRootCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"shutdown", "--socket", socketPath, "--token", secretToken, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("force shutdown: %v", err)
	}
	var forceReport shutdownReport
	if err := json.Unmarshal(out.Bytes(), &forceReport); err != nil {
		t.Fatalf("unmarshal force report %q: %v", out.String(), err)
	}
	if !forceReport.Running || !forceReport.Shutdown {
		t.Fatalf("force report = %+v, want running=true shutdown=true", forceReport)
	}

	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not exit after force shutdown")
	}

	// Drain bufio reader reference.
	_ = bufio.NewReader(bytes.NewReader(nil))
}
