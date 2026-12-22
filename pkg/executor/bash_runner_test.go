package executor

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/tool"
)

var (
	_ BashRunner = (*LocalBashRunner)(nil)
	_ BashRunner = (*LocalExecutor)(nil)
	_ BashRunner = (*RemoteExecutor)(nil)
)

func TestLocalBashRunner_MixedStdoutStderrAndExitCode(t *testing.T) {
	runner := NewLocalBashRunner(t.TempDir())
	defer runner.Close()

	ctx := context.Background()
	cmd := `printf "o1\n"; sleep 0.05; printf "e1\n" >&2; sleep 0.05; printf "o2\n"`
	jobID, err := runner.StartBash(ctx, BashStartRequest{Command: cmd})
	if err != nil {
		t.Fatalf("StartBash() error = %v", err)
	}

	var (
		fromSeq int64
		chunks  []BashOutputChunk
		snap    BashJobSnapshot
	)
	for {
		snap, err = runner.ReadBash(ctx, jobID, fromSeq, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("ReadBash() error = %v", err)
		}
		chunks = append(chunks, snap.Chunks...)
		fromSeq = snap.NextSeq
		if snap.State.IsTerminal() {
			break
		}
	}

	if snap.State != BashJobStateSucceeded {
		t.Fatalf("state = %q, want %q", snap.State, BashJobStateSucceeded)
	}
	if snap.ExitCode == nil || *snap.ExitCode != 0 {
		t.Fatalf("exit_code = %v, want 0", snap.ExitCode)
	}
	var stdoutBuf, stderrBuf, mixedBuf strings.Builder
	for _, c := range chunks {
		mixedBuf.WriteString(string(c.Stream) + ":" + c.Data)
		if c.Stream == BashStreamStdout {
			stdoutBuf.WriteString(c.Data)
		} else if c.Stream == BashStreamStderr {
			stderrBuf.WriteString(c.Data)
		}
	}
	if stdoutBuf.String() != "o1\no2\n" {
		t.Errorf("stdout = %q, want %q", stdoutBuf.String(), "o1\no2\n")
	}
	if stderrBuf.String() != "e1\n" {
		t.Errorf("stderr = %q, want %q", stderrBuf.String(), "e1\n")
	}
	if mixedBuf.String() != "stdout:o1\nstderr:e1\nstdout:o2\n" {
		t.Errorf("mixed = %q, want chronological order", mixedBuf.String())
	}

	// Verify non-zero exit code.
	failID, err := runner.StartBash(ctx, BashStartRequest{Command: `printf "bad" >&2; exit 7`})
	if err != nil {
		t.Fatalf("StartBash(fail) error = %v", err)
	}
	for {
		snap, err = runner.ReadBash(ctx, failID, 0, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("ReadBash(fail) error = %v", err)
		}
		if snap.State.IsTerminal() {
			break
		}
	}
	if snap.State != BashJobStateFailed {
		t.Fatalf("fail state = %q, want %q", snap.State, BashJobStateFailed)
	}
	if snap.ExitCode == nil || *snap.ExitCode != 7 {
		t.Fatalf("fail exit_code = %v, want 7", snap.ExitCode)
	}
}

func TestLocalBashRunner_TerminateKillsProcessGroup(t *testing.T) {
	runner := NewLocalBashRunner(t.TempDir())
	defer runner.Close()

	ctx := context.Background()
	jobID, err := runner.StartBash(ctx, BashStartRequest{
		Command: `printf "started\n"; sleep 30 & wait`,
	})
	if err != nil {
		t.Fatalf("StartBash() error = %v", err)
	}

	// Wait until we see the first chunk so the child is running.
	snap, err := runner.ReadBash(ctx, jobID, 0, 2*time.Second)
	if err != nil {
		t.Fatalf("ReadBash() error = %v", err)
	}
	if len(snap.Chunks) == 0 {
		t.Fatalf("expected initial output chunk before terminate")
	}

	start := time.Now()
	if err := runner.TerminateBash(ctx, jobID); err != nil {
		t.Fatalf("TerminateBash() error = %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("TerminateBash took too long: %v", time.Since(start))
	}

	finalSnap, err := runner.ReadBash(ctx, jobID, snap.NextSeq, 0)
	if err != nil {
		t.Fatalf("ReadBash(final) error = %v", err)
	}
	if finalSnap.State != BashJobStateTerminated {
		t.Fatalf("final state = %q, want %q", finalSnap.State, BashJobStateTerminated)
	}
}

func TestLocalBashRunner_Truncation(t *testing.T) {
	runner := NewLocalBashRunner(t.TempDir())
	runner.maxBufferBytes = 64
	defer runner.Close()

	ctx := context.Background()
	jobID, err := runner.StartBash(ctx, BashStartRequest{Command: `python3 -c 'print("x" * 200)' 2>/dev/null || printf '%0200d' 0`})
	if err != nil {
		t.Fatalf("StartBash() error = %v", err)
	}

	var snap BashJobSnapshot
	for {
		snap, err = runner.ReadBash(ctx, jobID, 0, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("ReadBash() error = %v", err)
		}
		if snap.State.IsTerminal() {
			break
		}
	}
	if !snap.Truncated {
		t.Fatalf("expected Truncated=true when output exceeds maxBufferBytes")
	}
	total := 0
	for _, c := range snap.Chunks {
		total += len(c.Data)
	}
	if total > 64 {
		t.Fatalf("buffered bytes = %d, want <= 64", total)
	}
}

func TestLocalBashRunner_SecurityDenied(t *testing.T) {
	runner := NewLocalBashRunner(t.TempDir())
	defer runner.Close()

	sec := &SecuritySnapshot{
		AgentName: "test",
		Rules: []tool.PermissionRule{
			{Action: "bash", Resource: "rm -rf*", Effect: tool.EffectDeny},
		},
	}
	_, err := runner.StartBash(context.Background(), BashStartRequest{
		Command:  "rm -rf /tmp/nonexistent",
		Security: sec,
	})
	if err == nil {
		t.Fatal("expected permission error for denied command")
	}
}

func TestRemoteExecutor_BashRunnerOverDaemon(t *testing.T) {
	workDir := t.TempDir()
	daemon := NewDaemon("test", 0)
	defer daemon.Close()

	dialer := func(ctx context.Context) (io.ReadWriteCloser, error) {
		clientConn, serverConn := net.Pipe()
		go daemon.ServeConn(serverConn)
		return clientConn, nil
	}

	ctx := context.Background()
	client, _, err := ConnectRemote(ctx, dialer)
	if err != nil {
		t.Fatalf("ConnectRemote() error = %v", err)
	}
	session, err := client.CreateSession(ctx, "agent-1", "secret", workDir)
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}
	remote := NewRemoteExecutor(Identity{ID: "remote", Kind: KindRemote, IsRemote: true, WorkDir: workDir}, session, "secret", dialer, client)
	defer remote.Close()

	// 1. Streaming run.
	jobID, err := remote.StartBash(ctx, BashStartRequest{
		Command: `printf "remote-out\n"; printf "remote-err\n" >&2`,
	})
	if err != nil {
		t.Fatalf("remote.StartBash() error = %v", err)
	}
	var all []BashOutputChunk
	var seq int64
	var snap BashJobSnapshot
	for {
		snap, err = remote.ReadBash(ctx, jobID, seq, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("remote.ReadBash() error = %v", err)
		}
		all = append(all, snap.Chunks...)
		seq = snap.NextSeq
		if snap.State.IsTerminal() {
			break
		}
	}
	if snap.State != BashJobStateSucceeded {
		t.Fatalf("remote state = %q, want succeeded", snap.State)
	}
	var gotOut, gotErr string
	for _, c := range all {
		if c.Stream == BashStreamStdout {
			gotOut += c.Data
		} else {
			gotErr += c.Data
		}
	}
	if gotOut != "remote-out\n" || gotErr != "remote-err\n" {
		t.Fatalf("remote output out=%q err=%q", gotOut, gotErr)
	}

	// 2. Remote terminate.
	longID, err := remote.StartBash(ctx, BashStartRequest{Command: `printf "tick\n"; sleep 30`})
	if err != nil {
		t.Fatalf("remote.StartBash(long) error = %v", err)
	}
	_, err = remote.ReadBash(ctx, longID, 0, 2*time.Second)
	if err != nil {
		t.Fatalf("remote.ReadBash(long) error = %v", err)
	}
	if err := remote.TerminateBash(ctx, longID); err != nil {
		t.Fatalf("remote.TerminateBash() error = %v", err)
	}
	termSnap, err := remote.ReadBash(ctx, longID, 0, 0)
	if err != nil {
		t.Fatalf("remote.ReadBash(term) error = %v", err)
	}
	if termSnap.State != BashJobStateTerminated {
		t.Fatalf("remote terminated state = %q, want terminated", termSnap.State)
	}
}

func TestLocalBashRunnerWithEnvInjectsAndOverridesWithoutMutatingProcessEnv(t *testing.T) {
	t.Setenv("GOLEMMUS_RUNNER_ENV_OVERRIDE", "host-runner-val")
	const injectedKey = "GOLEMMUS_RUNNER_ENV_INJECTED"
	_ = os.Unsetenv(injectedKey)

	runner := NewLocalBashRunnerWithEnv(t.TempDir(), map[string]string{
		"GOLEMMUS_RUNNER_ENV_OVERRIDE": "runner-override",
		injectedKey:                    "runner-injected",
	})
	defer runner.Close()

	jobID, err := runner.StartBash(context.Background(), BashStartRequest{
		Command: `printf '%s|%s' "$GOLEMMUS_RUNNER_ENV_OVERRIDE" "$GOLEMMUS_RUNNER_ENV_INJECTED"`,
	})
	if err != nil {
		t.Fatalf("StartBash error = %v", err)
	}
	var out string
	var seq int64
	var snap BashJobSnapshot
	for {
		snap, err = runner.ReadBash(context.Background(), jobID, seq, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("ReadBash error = %v", err)
		}
		for _, c := range snap.Chunks {
			if c.Stream == BashStreamStdout {
				out += c.Data
			}
		}
		seq = snap.NextSeq
		if snap.State.IsTerminal() {
			break
		}
	}
	if snap.State != BashJobStateSucceeded {
		t.Fatalf("state = %q, want succeeded", snap.State)
	}
	if out != "runner-override|runner-injected" {
		t.Fatalf("stdout = %q, want runner-override|runner-injected", out)
	}
	if got := os.Getenv("GOLEMMUS_RUNNER_ENV_OVERRIDE"); got != "host-runner-val" {
		t.Fatalf("os.Getenv(GOLEMMUS_RUNNER_ENV_OVERRIDE) = %q, want host-runner-val", got)
	}
	if _, exists := os.LookupEnv(injectedKey); exists {
		t.Fatalf("os.LookupEnv(%s) unexpectedly became set", injectedKey)
	}
}
