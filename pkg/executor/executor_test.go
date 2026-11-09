package executor_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/tool"
)

func TestLocalExecutorRunsWorkspaceTools(t *testing.T) {
	workDir := t.TempDir()
	local := executor.NewLocalExecutor(workDir)
	if got := local.Identity().ID; got != "local" {
		t.Fatalf("Identity().ID = %q", got)
	}
	ctx := context.Background()
	for _, req := range []executor.ToolRequest{
		{ToolName: "write_file", Input: `{"filename":"hello.txt","content":"hello"}`},
		{ToolName: "read", Input: `{"filename":"hello.txt"}`},
		{ToolName: "bash", Input: `{"command":"pwd"}`},
	} {
		result, err := local.ExecuteTool(ctx, req)
		if err != nil || result.Status != "success" {
			t.Fatalf("ExecuteTool(%s) = %#v, %v", req.ToolName, result, err)
		}
		if req.ToolName == "read" && result.Raw != "hello" {
			t.Fatalf("read result = %#v", result)
		}
		if req.ToolName == "bash" && !strings.Contains(result.Stdout, workDir) {
			t.Fatalf("bash stdout = %q", result.Stdout)
		}
	}
	entries, exact, err := local.ListDirectories(ctx, workDir+string(filepath.Separator))
	if err != nil || !exact || len(entries) != 0 {
		t.Fatalf("ListDirectories(empty dir) = %v, %v, %v", entries, exact, err)
	}
	newDir := filepath.Join(workDir, "sub")
	if err := local.MakeDirectory(ctx, newDir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(newDir); err != nil || !info.IsDir() {
		t.Fatalf("MakeDirectory result = %v, %v", info, err)
	}
}

func TestDaemonSessionAuthAndIsolation(t *testing.T) {
	workA, workB := t.TempDir(), t.TempDir()
	daemon := executor.NewDaemon("test-version", time.Minute)
	defer daemon.Close()
	client, dial := connectDaemon(t, daemon)
	defer client.Close()
	first, err := client.CreateSession(context.Background(), "agent-1", "secret-1", workA)
	if err != nil {
		t.Fatal(err)
	}
	listing, err := client.ListSessions(context.Background())
	if err != nil || len(listing) != 1 || listing[0].SessionID != first.SessionID || listing[0].WorkDir != workA {
		t.Fatalf("ListSessions() = %#v, %v", listing, err)
	}
	encoded, _ := json.Marshal(listing)
	if strings.Contains(string(encoded), "secret-1") || strings.Contains(string(encoded), "hash") || strings.Contains(string(encoded), "salt") {
		t.Fatalf("session listing disclosed credential data: %s", encoded)
	}
	if _, err := client.AttachSession(context.Background(), first.SessionID, "agent-1", "wrong"); err == nil {
		t.Fatal("AttachSession accepted wrong password")
	}
	if _, err := client.AttachSession(context.Background(), first.SessionID, "agent-2", "secret-1"); err == nil {
		t.Fatal("AttachSession accepted mismatched agent")
	}
	if _, err := client.AttachSession(context.Background(), first.SessionID, "agent-1", "secret-1"); err != nil {
		t.Fatalf("AttachSession rejected valid credentials: %v", err)
	}
	second, err := client.CreateSession(context.Background(), "agent-2", "secret-2", workB)
	if err != nil {
		t.Fatal(err)
	}
	remoteA := executor.NewRemoteExecutor(executor.Identity{ID: "local-a"}, first, "secret-1", dial, client)
	remoteB := executor.NewRemoteExecutor(executor.Identity{ID: "local-b"}, second, "secret-2", dial, client)
	var wg sync.WaitGroup
	for _, item := range []struct {
		remote *executor.RemoteExecutor
		dir    string
		name   string
	}{{remoteA, workA, "a.txt"}, {remoteB, workB, "b.txt"}} {
		wg.Add(1)
		go func(item struct {
			remote *executor.RemoteExecutor
			dir    string
			name   string
		}) {
			defer wg.Done()
			result, err := item.remote.ExecuteWorkspaceTool(context.Background(), "write_file", `{"filename":"`+item.name+`","content":"ok"}`)
			if err != nil || result.Status != "success" {
				t.Errorf("remote write = %#v, %v", result, err)
			}
			result, err = item.remote.ExecuteWorkspaceTool(context.Background(), "bash", `{"command":"pwd"}`)
			if err != nil || !strings.Contains(result.Stdout, item.dir) {
				t.Errorf("remote pwd = %#v, %v; want %q", result, err, item.dir)
			}
		}(item)
	}
	wg.Wait()
	for _, expected := range []string{filepath.Join(workA, "a.txt"), filepath.Join(workB, "b.txt")} {
		if _, err := os.Stat(expected); err != nil {
			t.Errorf("remote file %s: %v", expected, err)
		}
	}
	if err := client.CloseSession(context.Background(), first.SessionID, "agent-1", "wrong"); err == nil {
		t.Fatal("CloseSession accepted wrong password")
	}
}

func TestDaemonCreateSessionExpandsHomeWorkDir(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	daemon := executor.NewDaemon("test-version", time.Minute)
	defer daemon.Close()
	client, _ := connectDaemon(t, daemon)
	defer client.Close()

	for _, test := range []struct {
		workDir string
		want    string
	}{
		{workDir: "~", want: home},
		{workDir: "~/subdir", want: filepath.Join(home, "subdir")},
	} {
		t.Run(test.workDir, func(t *testing.T) {
			summary, err := client.CreateSession(context.Background(), "agent", "password", test.workDir)
			if err != nil {
				t.Fatalf("CreateSession(%q): %v", test.workDir, err)
			}
			if summary.WorkDir != test.want {
				t.Errorf("CreateSession(%q).WorkDir = %q, want %q", test.workDir, summary.WorkDir, test.want)
			}
		})
	}
}

func TestRemoteExecutorToolExecutionAndSecurityRules(t *testing.T) {
	remote, session, client, _ := newRemoteSession(t)
	registry := tool.NewRegistry(tool.AllTools()...)
	registry.SetExecutor(remote)
	if output, err := registry.Use(context.Background(), "write_file", `{"filename":"file.txt","content":"one two"}`); err != nil || !strings.Contains(output, "success") {
		t.Fatalf("write = %q, %v", output, err)
	}
	for _, call := range []struct{ name, input string }{
		{"read", `{"filename":"file.txt"}`},
		{"edit_file", `{"filename":"file.txt","old_text":"one","new_text":"two"}`},
		{"glob_search", `{"pattern":"*.txt"}`},
		{"find", `{"args":[".","-name","file.txt"]}`},
		{"grep", `{"args":["two","file.txt"]}`},
		{"git", `{"args":["init"]}`},
		{"bash", `{"command":"pwd"}`},
	} {
		if output, err := registry.Use(context.Background(), call.name, call.input); err != nil {
			t.Errorf("%s: %q, %v", call.name, output, err)
		}
	}
	localDir := t.TempDir()
	denied := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		AgentName: "child",
		Parent: &tool.SecurityContext{
			AgentName: "parent",
			WorkDir:   localDir,
			Rules:     []tool.PermissionRule{{Action: "write_file", Resource: "forbidden.txt", Effect: tool.EffectDeny}},
		},
	})
	output, err := registry.Use(denied, "write_file", `{"filename":"forbidden.txt","content":"no"}`)
	if err != nil {
		t.Fatalf("tool error should be represented in output: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(output), &payload); err != nil || payload["status"] != "error" {
		t.Fatalf("expected ErrorResponse: %q, %v", output, err)
	}
	if _, err := os.Stat(filepath.Join(session.WorkDir, "forbidden.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied remote file exists: %v", err)
	}
	_ = client.Close()
}

func TestRemoteExecutorCancelInFlightCall(t *testing.T) {
	remote, _, client, _ := newRemoteSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := remote.ExecuteWorkspaceTool(ctx, "bash", `{"command":"sleep 30"}`)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled command returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled remote call did not return promptly")
	}
	waitForNoActiveCommands(t, client)
}

func TestRemoteExecutorReconnectRecoversInFlightCall(t *testing.T) {
	daemon := executor.NewDaemon("test-version", time.Minute)
	defer daemon.Close()
	var dialCount int
	dial := func(context.Context) (io.ReadWriteCloser, error) {
		clientConn, serverConn := net.Pipe()
		go daemon.ServeConn(serverConn)
		dialCount++
		if dialCount == 1 {
			return &dropExecConnection{ReadWriteCloser: clientConn}, nil
		}
		return clientConn, nil
	}
	client, _, err := executor.ConnectRemote(context.Background(), dial)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	session, err := client.CreateSession(context.Background(), "agent", "pw", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := executor.NewRemoteExecutor(executor.Identity{ID: "remote"}, session, "pw", dial, client)
	result, err := remote.ExecuteWorkspaceTool(context.Background(), "bash", `{"command":"sleep 0.15; printf recovered-output"}`)
	if err != nil || result.Status != "success" || !strings.Contains(result.Stdout, "recovered-output") {
		t.Fatalf("recovered result = %#v, %v", result, err)
	}
	if dialCount < 2 {
		t.Fatalf("dial count = %d, want an initial and recovered stream", dialCount)
	}
}

func TestDaemonCloseSessionAndDirectoryHelpers(t *testing.T) {
	remote, session, client, _ := newRemoteSession(t)
	_, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, exact, err := client.ListDirectories(context.Background(), "~/")
	if err != nil || !exact {
		t.Fatalf("ListDirectories(~/) = %v, %v, %v", entries, exact, err)
	}
	for i := 1; i < len(entries); i++ {
		if entries[i-1] > entries[i] {
			t.Fatalf("directory entries are not sorted: %v", entries)
		}
	}
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "alpha"), 0755); err != nil {
		t.Fatal(err)
	}
	entries, exact, err = client.ListDirectories(context.Background(), filepath.Join(parent, "a"))
	if err != nil || exact || len(entries) != 1 || entries[0] != filepath.Join(parent, "alpha") {
		t.Fatalf("partial ListDirectories() = %v, %v, %v", entries, exact, err)
	}
	created := filepath.Join(parent, "created", "child")
	if err := remote.MakeDirectory(context.Background(), created); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseSession(context.Background(), session.SessionID, "wrong-agent", "pw"); err == nil {
		t.Fatal("CloseSession accepted wrong agent")
	}
	if err := client.CloseSession(context.Background(), session.SessionID, session.AgentID, "pw"); err != nil {
		t.Fatal(err)
	}
	if sessions, err := client.ListSessions(context.Background()); err != nil || len(sessions) != 0 {
		t.Fatalf("sessions after close = %#v, %v", sessions, err)
	}
}

func newRemoteSession(t *testing.T) (*executor.RemoteExecutor, executor.SessionSummary, *executor.RemoteClient, executor.StreamDialer) {
	t.Helper()
	workDir := t.TempDir()
	daemon := executor.NewDaemon("test-version", time.Minute)
	t.Cleanup(func() { _ = daemon.Close() })
	client, dial := connectDaemon(t, daemon)
	session, err := client.CreateSession(context.Background(), "agent", "pw", workDir)
	if err != nil {
		t.Fatal(err)
	}
	remote := executor.NewRemoteExecutor(executor.Identity{ID: "remote"}, session, "pw", dial, client)
	t.Cleanup(func() { _ = client.Close() })
	return remote, session, client, dial
}

func connectDaemon(t *testing.T, daemon *executor.Daemon) (*executor.RemoteClient, executor.StreamDialer) {
	t.Helper()
	dial := func(context.Context) (io.ReadWriteCloser, error) {
		clientConn, serverConn := net.Pipe()
		go daemon.ServeConn(serverConn)
		return clientConn, nil
	}
	client, _, err := executor.ConnectRemote(context.Background(), dial)
	if err != nil {
		t.Fatal(err)
	}
	return client, dial
}

func waitForNoActiveCommands(t *testing.T, client *executor.RemoteClient) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sessions, err := client.ListSessions(context.Background())
		if err == nil && len(sessions) == 1 && sessions[0].ActiveCommands == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("active command did not finish")
}

type dropExecConnection struct{ io.ReadWriteCloser }

func (conn *dropExecConnection) Write(data []byte) (int, error) {
	n, err := conn.ReadWriteCloser.Write(data)
	if err == nil && strings.Contains(string(data), `"method":"exec_tool"`) {
		_ = conn.ReadWriteCloser.Close()
	}
	return n, err
}
