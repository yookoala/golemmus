package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/executor"
)

func TestExecutorVersionCommand(t *testing.T) {
	command := newRootCommand()
	command.SetArgs([]string{"version"})
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), currentVersion()+"\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}

func TestDaemonKeepsExplicitSocketParentPermissions(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(directory, "executor.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runDaemon(ctx, socket, time.Minute) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", socket, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runDaemon() = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after cancellation")
	}
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0755 {
		t.Fatalf("explicit socket parent mode = %04o; want unchanged 0755", got)
	}
}

func TestDaemonDoesNotRemoveNonSocketAtRequestedPath(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "occupied")
	if err := os.Mkdir(socket, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runDaemon(ctx, socket, time.Minute); err == nil {
		t.Fatal("runDaemon accepted a directory as its socket path")
	}
	info, err := os.Stat(socket)
	if err != nil || !info.IsDir() {
		t.Fatalf("existing socket path was removed or replaced: info=%v err=%v", info, err)
	}
}

func TestExecutorBridgeAutoStartsDaemonAndProxiesRPC(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("executor daemon uses Unix domain sockets")
	}
	root := t.TempDir()
	socket := filepath.Join(root, "executor.sock")
	binary := filepath.Join(root, "golemmus-executor")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper binary: %v\n%s", err, output)
	}
	oldExecutable := executorExecutable
	executorExecutable = func() (string, error) { return binary, nil }
	t.Cleanup(func() { executorExecutable = oldExecutable })

	client, stopFirst := startBridgeClient(t, socket, "400ms")
	session, err := client.CreateSession(context.Background(), "agent-bridge", "bridge-password", root)
	if err != nil {
		stopFirst()
		t.Fatal(err)
	}
	remote := executor.NewRemoteExecutor(executor.Identity{ID: "test"}, session, "bridge-password", nil, client)
	result, err := remote.ExecuteWorkspaceTool(context.Background(), "bash", `{"command":"printf bridge-output"}`)
	if err != nil || result.Status != "success" || result.Stdout != "bridge-output" {
		stopFirst()
		t.Fatalf("bridged tool result = %#v, %v", result, err)
	}
	stopFirst()

	second, stopSecond := startBridgeClient(t, socket, "400ms")
	sessions, err := second.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != session.SessionID {
		stopSecond()
		t.Fatalf("session did not survive bridge disconnect: %#v, %v", sessions, err)
	}
	if _, err := second.AttachSession(context.Background(), session.SessionID, "agent-bridge", "bridge-password"); err != nil {
		stopSecond()
		t.Fatalf("reattach after bridge reconnect: %v", err)
	}
	stopSecond()
	waitForSocketRemoval(t, socket)
}

func startBridgeClient(t *testing.T, socket, idleTimeout string) (*executor.RemoteClient, func()) {
	t.Helper()
	executable, err := executorExecutable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "bridge", "--socket", socket, "--idle-timeout", idleTimeout)
	stdinWriter, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutReader, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	stream := &stdioStream{reader: stdoutReader, writer: stdinWriter}
	client, _, err := executor.ConnectRemote(context.Background(), func(context.Context) (io.ReadWriteCloser, error) { return stream, nil })
	if err != nil {
		_ = stream.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		t.Fatalf("connect through bridge: %v", err)
	}
	var once bool
	stop := func() {
		if once {
			return
		}
		once = true
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("bridge command did not stop after disconnect")
		}
	}
	t.Cleanup(stop)
	return client, stop
}

type stdioStream struct {
	reader io.ReadCloser
	writer io.WriteCloser
}

func (stream *stdioStream) Read(data []byte) (int, error)  { return stream.reader.Read(data) }
func (stream *stdioStream) Write(data []byte) (int, error) { return stream.writer.Write(data) }
func (stream *stdioStream) Close() error {
	err := stream.reader.Close()
	if writerErr := stream.writer.Close(); err == nil {
		err = writerErr
	}
	return err
}

func waitForSocketRemoval(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socket); os.IsNotExist(err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("idle daemon did not remove socket %q", socket)
}
