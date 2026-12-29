package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub/remote"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

func TestParseSSHHubURI(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantSSH bool
		want    sshHubTarget
		wantErr bool
	}{
		{
			name:    "non-ssh path",
			raw:     "/tmp/hub.sock",
			wantSSH: false,
		},
		{
			name:    "tilde relative path",
			raw:     "ssh://devbox/~/Workspace/app",
			wantSSH: true,
			want:    sshHubTarget{Host: "devbox", Dir: "~/Workspace/app"},
		},
		{
			name:    "user port absolute path",
			raw:     "ssh://alice@devbox.example:2222/srv/repo",
			wantSSH: true,
			want:    sshHubTarget{Host: "devbox.example", User: "alice", Port: 2222, Dir: "/srv/repo"},
		},
		{
			name:    "bare tilde",
			raw:     "ssh://devbox/~",
			wantSSH: true,
			want:    sshHubTarget{Host: "devbox", Dir: "~"},
		},
		{
			name:    "no path",
			raw:     "ssh://devbox",
			wantSSH: true,
			want:    sshHubTarget{Host: "devbox", Dir: ""},
		},
		{
			name:    "invalid port",
			raw:     "ssh://devbox:99999/srv/repo",
			wantSSH: true,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, isSSH, err := parseSSHHubURI(tc.raw)
			if isSSH != tc.wantSSH {
				t.Fatalf("isSSH = %v, want %v", isSSH, tc.wantSSH)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("parsed = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResolveHubTargetPrecedenceAndValidation(t *testing.T) {
	cfg := &config.Config{
		Hub: config.HubConfig{
			Remotes: map[string]config.HubRemoteConfig{
				"devbox": {
					Host:    "devbox.internal",
					User:    "koala",
					Port:    2200,
					KeyFile: "~/.ssh/id_ed25519",
				},
				"badhost": {
					Host: "-oProxyCommand=evil",
				},
			},
		},
	}

	// 1. Named preset without --dir resolves with empty dir (TUI will open directory browser).
	sshTarget, localAddr, dir, err := resolveHubTarget("devbox", "", cfg)
	if err != nil || sshTarget == nil || localAddr != "" || dir != "" {
		t.Fatalf("preset resolve = (%+v, %q, %q, %v)", sshTarget, localAddr, dir, err)
	}
	if sshTarget.Host != "devbox.internal" || sshTarget.User != "koala" || sshTarget.Port != 2200 {
		t.Fatalf("unexpected preset target: %+v", sshTarget)
	}

	// 2. --dir sets the remote dir on preset.
	sshTarget, _, dir, err = resolveHubTarget("devbox", "/srv/other", cfg)
	if err != nil || sshTarget == nil || dir != "/srv/other" {
		t.Fatalf("preset + --dir = (%+v, %q, %v)", sshTarget, dir, err)
	}

	// 3. ssh:// URI without path succeeds with empty dir (TUI opens directory browser).
	sshTarget, _, dir, err = resolveHubTarget("ssh://devbox", "", cfg)
	if err != nil || sshTarget == nil || dir != "" {
		t.Fatalf("ssh:// without path = (%+v, %q, %v)", sshTarget, dir, err)
	}

	// 4. ssh:// URI without path uses --dir when supplied.
	sshTarget, _, dir, err = resolveHubTarget("ssh://devbox", "~/proj", cfg)
	if err != nil || sshTarget == nil || dir != "~/proj" {
		t.Fatalf("ssh:// + --dir = (%+v, %q, %v)", sshTarget, dir, err)
	}

	// 5. Reject leading '-' on host/user/key_file.
	if _, _, _, err := resolveHubTarget("badhost", "", cfg); err == nil {
		t.Fatal("expected leading '-' host to be rejected")
	}
	if _, _, _, err := resolveHubTarget("ssh://-evil/srv/app", "", cfg); err == nil {
		t.Fatal("expected leading '-' ssh URI host to be rejected")
	}
	if _, _, _, err := resolveHubTarget("ssh://-baduser@devbox/srv/app", "", cfg); err == nil {
		t.Fatal("expected leading '-' ssh URI user to be rejected")
	}

	// 6. Local socket/TCP passthrough.
	sshTarget, localAddr, dir, err = resolveHubTarget("/tmp/hub.sock", "/local/dir", cfg)
	if err != nil || sshTarget != nil || localAddr != "/tmp/hub.sock" || dir != "/local/dir" {
		t.Fatalf("local hub resolve = (%+v, %q, %q, %v)", sshTarget, localAddr, dir, err)
	}
}

func TestBuildSSHBridgeArgs(t *testing.T) {
	args := buildSSHBridgeArgs(sshHubTarget{
		Host:    "devbox",
		User:    "alice",
		Port:    2222,
		KeyFile: "/home/alice/.ssh/id_ed25519",
		Dir:     "~/app",
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-T",
		"-o ServerAliveInterval=5",
		"-o ServerAliveCountMax=3",
		"-o ExitOnForwardFailure=yes",
		"-l alice",
		"-p 2222",
		"-i /home/alice/.ssh/id_ed25519",
		"-- devbox",
		"XDG_USER_BIN",
		"golemmus-hub",
		"bridge",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("SSH args missing %q: %v", want, args)
		}
	}
}

func TestBuildSSHReconnectBridgeArgs(t *testing.T) {
	args := buildSSHReconnectBridgeArgs(sshHubTarget{
		Host:    "devbox",
		User:    "alice",
		Port:    2222,
		KeyFile: "/home/alice/.ssh/id_ed25519",
		Dir:     "~/app",
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-T",
		"-o BatchMode=yes",
		"-o ConnectTimeout=10",
		"-o ServerAliveInterval=5",
		"-o ServerAliveCountMax=3",
		"-o ExitOnForwardFailure=yes",
		"-l alice",
		"-p 2222",
		"-i /home/alice/.ssh/id_ed25519",
		"-- devbox",
		"XDG_USER_BIN",
		"golemmus-hub",
		"bridge",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("SSH reconnect args missing %q: %v", want, args)
		}
	}
}

func TestDialSSHHubConnAndReconnectClose(t *testing.T) {
	origFactory := sshCommandFactory
	t.Cleanup(func() { sshCommandFactory = origFactory })

	var capturedArgs [][]string
	sshCommandFactory = func(args []string) *exec.Cmd {
		capturedArgs = append(capturedArgs, append([]string(nil), args...))
		// Fake bridge: emit stderr (must stay quiet on reconnect), answer ping,
		// and stay alive until stdin closes.
		script := `echo "ssh reconnect notice" >&2; while IFS= read -r line; do id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p'); printf '{"id":"%s","result":{"status":"pong"}}\n' "$id"; done`
		return exec.Command("sh", "-c", script)
	}

	transport, err := connectSSHHubTransport(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), sshHubTarget{
		Host: "devbox",
		Dir:  "~/Workspace/app",
	})
	if err != nil {
		t.Fatalf("connectSSHHubTransport: %v", err)
	}
	if len(capturedArgs) != 1 {
		t.Fatalf("expected 1 initial ssh invocation, got %d", len(capturedArgs))
	}

	// Verify dialSSHHubConn uses reconnect args (BatchMode=yes, ConnectTimeout=10)
	// and closes cleanly.
	conn, err := dialSSHHubConn(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), sshHubTarget{
		Host: "devbox",
	})
	if err != nil {
		t.Fatalf("dialSSHHubConn: %v", err)
	}
	if len(capturedArgs) != 2 {
		t.Fatalf("expected 2 ssh invocations, got %d", len(capturedArgs))
	}
	reconnectJoined := strings.Join(capturedArgs[1], " ")
	if !strings.Contains(reconnectJoined, "-o BatchMode=yes") || !strings.Contains(reconnectJoined, "-o ConnectTimeout=10") {
		t.Fatalf("reconnect dialer missing BatchMode/ConnectTimeout: %v", capturedArgs[1])
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("dialSSHHubConn Close(): %v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("transport.Close(): %v", err)
	}
}

func TestConnectSSHHubTransportWithFakeCommand(t *testing.T) {
	origFactory := sshCommandFactory
	t.Cleanup(func() { sshCommandFactory = origFactory })

	var capturedArgs []string
	sshCommandFactory = func(args []string) *exec.Cmd {
		capturedArgs = append([]string(nil), args...)
		// Fake bridge: emit a pre-ping stderr line, read one JSON-RPC ping line,
		// reply with pong, then block until stdin closes.
		script := `echo "connecting..." >&2; IFS= read -r line; printf '{"id":"1","result":{"status":"pong"}}\n'; cat >/dev/null`
		return exec.Command("sh", "-c", script)
	}

	transport, err := connectSSHHubTransport(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), sshHubTarget{
		Host: "devbox",
		Dir:  "~/Workspace/app",
	})
	if err != nil {
		t.Fatalf("connectSSHHubTransport: %v", err)
	}
	if !transport.external || !transport.isSharedOrExternal() {
		t.Fatalf("expected external=true / isSharedOrExternal()=true, got %+v", transport)
	}
	if len(capturedArgs) == 0 || capturedArgs[0] != "-T" {
		t.Fatalf("unexpected ssh args: %v", capturedArgs)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("transport.Close(): %v", err)
	}
}

func TestRunTUIRemoteSSHStartupDirectorySemantics(t *testing.T) {
	origFactory := sshCommandFactory
	origRunHubTUI := runHubTUI
	origHubAddr := tuiHubAddress
	origDir := tuiDir
	origMode := tuiHubMode
	t.Cleanup(func() {
		sshCommandFactory = origFactory
		runHubTUI = origRunHubTUI
		tuiHubAddress = origHubAddr
		tuiDir = origDir
		tuiHubMode = origMode
	})

	// Fake SSH bridge script handling ping and sessions_create; fails if called unexpectedly.
	fakeBridgeScript := `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *'"method":"ping"'*)
      printf '{"id":"%s","result":{"status":"pong","protocol_version":1}}\n' "$id"
      ;;
    *'"method":"sessions_create"'*)
      dir=$(printf '%s' "$line" | sed -n 's/.*"directory":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","result":{"session_id":"sess-remote-1","role":"controller","session":{"id":"sess-remote-1","directory":"%s"}}}\n' "$id" "$dir"
      ;;
    *)
      printf '{"id":"%s","error":"unexpected method"}\n' "$id"
      ;;
  esac
done
`

	t.Run("remote_without_dir_skips_pre_tui_create_session", func(t *testing.T) {
		sshCommandFactory = func(args []string) *exec.Cmd {
			return exec.Command("sh", "-c", fakeBridgeScript)
		}
		tuiHubAddress = "ssh://devbox"
		tuiDir = ""
		tuiHubMode = ""

		var launched bool
		var gotMsg, gotDir, gotID, gotHost string
		var gotPendingResume bool
		runHubTUI = func(initialMessage string, client tui.AgentClient, _ ...tui.DataClient) error {
			launched = true
			gotMsg = initialMessage
			gotHost = tui.HubRemoteHost()
			rc := client.(*tui.RemoteAgentClient)
			gotDir = rc.SessionDirectory()
			gotID = rc.SessionID()
			gotPendingResume = rc.PendingResume()
			return nil
		}

		runTUICommandWithContext(context.Background(), "hi there", "", false, 0, 0, 0, 0, nil, false, "", "", "", "")
		if !launched {
			t.Fatal("expected runHubTUI to be called")
		}
		if gotMsg != "hi there" || gotHost != "devbox" {
			t.Fatalf("got msg=%q host=%q, want 'hi there'/'devbox'", gotMsg, gotHost)
		}
		if gotDir != "" || gotID != "" || gotPendingResume {
			t.Fatalf("remote without --dir must not create session pre-TUI: dir=%q id=%q pendingResume=%v", gotDir, gotID, gotPendingResume)
		}
	})

	t.Run("remote_without_dir_preserves_resume_intent", func(t *testing.T) {
		sshCommandFactory = func(args []string) *exec.Cmd {
			return exec.Command("sh", "-c", fakeBridgeScript)
		}
		tuiHubAddress = "ssh://devbox"
		tuiDir = ""
		tuiHubMode = ""

		var launched bool
		var gotDir, gotID string
		var gotPendingResume bool
		runHubTUI = func(_ string, client tui.AgentClient, _ ...tui.DataClient) error {
			launched = true
			rc := client.(*tui.RemoteAgentClient)
			gotDir = rc.SessionDirectory()
			gotID = rc.SessionID()
			gotPendingResume = rc.PendingResume()
			return nil
		}

		runTUICommandWithContext(context.Background(), "", "", false, 0, 0, 0, 0, nil, true, "", "", "", "")
		if !launched {
			t.Fatal("expected runHubTUI to be called")
		}
		if gotDir != "" || gotID != "" || !gotPendingResume {
			t.Fatalf("remote --resume without --dir: dir=%q id=%q pendingResume=%v, want empty/empty/true", gotDir, gotID, gotPendingResume)
		}
	})

	t.Run("remote_with_dir_creates_session_pre_tui", func(t *testing.T) {
		sshCommandFactory = func(args []string) *exec.Cmd {
			return exec.Command("sh", "-c", fakeBridgeScript)
		}
		tuiHubAddress = "ssh://devbox/srv/app"
		tuiDir = ""
		tuiHubMode = ""

		var launched bool
		var gotDir, gotID string
		runHubTUI = func(_ string, client tui.AgentClient, _ ...tui.DataClient) error {
			launched = true
			rc := client.(*tui.RemoteAgentClient)
			gotDir = rc.SessionDirectory()
			gotID = rc.SessionID()
			return nil
		}

		runTUICommandWithContext(context.Background(), "", "", false, 0, 0, 0, 0, nil, false, "", "", "", "")
		if !launched {
			t.Fatal("expected runHubTUI to be called")
		}
		if gotDir != "/srv/app" || gotID != "sess-remote-1" {
			t.Fatalf("remote with path: dir=%q id=%q, want /srv/app / sess-remote-1", gotDir, gotID)
		}
	})

	t.Run("remote_with_dir_defers_create_when_running_or_unread_sessions_exist", func(t *testing.T) {
		scriptWithActive := `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *'"method":"ping"'*)
      printf '{"id":"%s","result":{"status":"pong","protocol_version":1}}\n' "$id"
      ;;
    *'"method":"sessions_list"'*)
      printf '{"id":"%s","result":[{"id":"sess-idle","directory":"/srv/app","title":"Old","state":"idle","live":false,"unread":false},{"id":"sess-unread","directory":"/srv/app","title":"Unread work","state":"idle","live":false,"unread":true},{"id":"sess-run","directory":"/srv/app","title":"Running job","state":"running","live":true,"unread":false}]}\n' "$id"
      ;;
    *'"method":"sessions_create"'*)
      printf '{"id":"%s","error":"sessions_create must not be called when active sessions exist"}\n' "$id"
      ;;
    *)
      printf '{"id":"%s","error":"unexpected method"}\n' "$id"
      ;;
  esac
done
`
		sshCommandFactory = func(args []string) *exec.Cmd {
			return exec.Command("sh", "-c", scriptWithActive)
		}
		tuiHubAddress = "ssh://devbox/srv/app"
		tuiDir = ""
		tuiHubMode = ""

		var launched bool
		var gotDir, gotID, pickDir string
		var pickRows []string
		var hasPick bool
		runHubTUI = func(_ string, client tui.AgentClient, _ ...tui.DataClient) error {
			launched = true
			rc := client.(*tui.RemoteAgentClient)
			gotDir = rc.SessionDirectory()
			gotID = rc.SessionID()
			d, r, ok := rc.PendingSessionPick()
			pickDir, hasPick = d, ok
			for _, row := range r {
				pickRows = append(pickRows, row.ID)
			}
			return nil
		}

		runTUICommandWithContext(context.Background(), "hello", "", false, 0, 0, 0, 0, nil, false, "", "", "", "")
		if !launched {
			t.Fatal("expected runHubTUI to be called")
		}
		if gotDir != "" || gotID != "" {
			t.Fatalf("expected no eager session creation when running/unread sessions exist: dir=%q id=%q", gotDir, gotID)
		}
		if !hasPick || pickDir != "/srv/app" {
			t.Fatalf("PendingSessionPick = (%q, %v), want (/srv/app, true)", pickDir, hasPick)
		}
		if strings.Join(pickRows, ",") != "sess-run,sess-unread" {
			t.Fatalf("PendingSessionPick rows = %v, want [sess-run sess-unread]", pickRows)
		}
	})

	t.Run("remote_with_dir_creates_session_when_only_idle_sessions_exist", func(t *testing.T) {
		scriptOnlyIdle := `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *'"method":"ping"'*)
      printf '{"id":"%s","result":{"status":"pong","protocol_version":1}}\n' "$id"
      ;;
    *'"method":"sessions_list"'*)
      printf '{"id":"%s","result":[{"id":"sess-idle","directory":"/srv/app","title":"Old","state":"idle","live":false,"unread":false}]}\n' "$id"
      ;;
    *'"method":"sessions_create"'*)
      dir=$(printf '%s' "$line" | sed -n 's/.*"directory":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","result":{"session_id":"sess-new-1","role":"controller","session":{"id":"sess-new-1","directory":"%s"}}}\n' "$id" "$dir"
      ;;
    *)
      printf '{"id":"%s","error":"unexpected method"}\n' "$id"
      ;;
  esac
done
`
		sshCommandFactory = func(args []string) *exec.Cmd {
			return exec.Command("sh", "-c", scriptOnlyIdle)
		}
		tuiHubAddress = "ssh://devbox/srv/app"
		tuiDir = ""
		tuiHubMode = ""

		var launched bool
		var gotDir, gotID string
		var hasPick bool
		runHubTUI = func(_ string, client tui.AgentClient, _ ...tui.DataClient) error {
			launched = true
			rc := client.(*tui.RemoteAgentClient)
			gotDir = rc.SessionDirectory()
			gotID = rc.SessionID()
			_, _, hasPick = rc.PendingSessionPick()
			return nil
		}

		runTUICommandWithContext(context.Background(), "", "", false, 0, 0, 0, 0, nil, false, "", "", "", "")
		if !launched {
			t.Fatal("expected runHubTUI to be called")
		}
		if hasPick {
			t.Fatal("expected PendingSessionPick == false when only idle read sessions exist")
		}
		if gotDir != "/srv/app" || gotID != "sess-new-1" {
			t.Fatalf("expected eager session create: dir=%q id=%q", gotDir, gotID)
		}
	})
}

func TestCheckAndPromptRemoteHubUpdate(t *testing.T) {
	origRunner := newHubRemoteRunner
	origHubBin := hubBinaryPath
	origExecBin := executorBinaryPath
	origClientBin := clientBinaryPath
	origSrcDir := hubLocalSourceDir
	origTag, origCommit := versionTag, commitHash
	t.Cleanup(func() {
		newHubRemoteRunner = origRunner
		hubBinaryPath = origHubBin
		executorBinaryPath = origExecBin
		clientBinaryPath = origClientBin
		hubLocalSourceDir = origSrcDir
		versionTag, commitHash = origTag, origCommit
	})

	versionTag, commitHash = "v0.12.5", "abc1234"
	binDir := t.TempDir()
	localHub := filepath.Join(binDir, "golemmus-hub")
	localExec := filepath.Join(binDir, "golemmus-executor")
	localClient := filepath.Join(binDir, "golemmus")
	if err := os.WriteFile(localHub, []byte("HUB"), 0755); err != nil {
		t.Fatalf("write hub: %v", err)
	}
	if err := os.WriteFile(localExec, []byte("STATIC-EXEC"), 0755); err != nil {
		t.Fatalf("write exec: %v", err)
	}
	if err := os.WriteFile(localClient, []byte("CLIENT"), 0755); err != nil {
		t.Fatalf("write client: %v", err)
	}
	hubBinaryPath = func() (string, error) { return localHub, nil }
	executorBinaryPath = func() (string, error) { return localExec, nil }
	clientBinaryPath = func() (string, error) { return localClient, nil }
	hubLocalSourceDir = func() string { return "" }

	probeOutdated := strings.Join([]string{
		"OS=" + runtime.GOOS,
		"ARCH=" + runtime.GOARCH,
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.1","commit":"1111111","protocol":1}`,
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=0",
		"EXEC_VER=",
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=0",
		"CLIENT_VER=",
	}, "\n")
	probeMissingHub := strings.Join([]string{
		"OS=" + runtime.GOOS,
		"ARCH=" + runtime.GOARCH,
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=0",
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=0",
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=0",
	}, "\n")
	probeCurrent := strings.Join([]string{
		"OS=" + runtime.GOOS,
		"ARCH=" + runtime.GOARCH,
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=1",
		"EXEC_VER=v0.12.5 (abc1234)",
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=1",
		"CLIENT_VER=v0.12.5 (abc1234)",
	}, "\n")

	target := sshHubTarget{PresetName: "devbox", Host: "devbox.internal"}

	// 1. Non-TTY skips probe and prompt completely.
	runner := &fakeHubCmdSSHRunner{probeBefore: probeOutdated}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out := &bytes.Buffer{}
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader(""), out, false, false); err != nil {
		t.Fatalf("non-TTY err = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("non-TTY should not run SSH probe, got %d calls", len(runner.calls))
	}

	// 2. --skip-version-check skips probe and prompt even on TTY.
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader(""), out, true, true); err != nil {
		t.Fatalf("skipCheck err = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("skipCheck should not run SSH probe, got %d calls", len(runner.calls))
	}

	// 3. Up-to-date remote returns nil silently without prompting.
	runner = &fakeHubCmdSSHRunner{probeBefore: probeCurrent}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader(""), out, true, false); err != nil {
		t.Fatalf("up-to-date err = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("up-to-date should not prompt, got %q", out.String())
	}

	// 4. Outdated remote + user chooses [C]ontinue proceeds without uploading.
	runner = &fakeHubCmdSSHRunner{probeBefore: probeOutdated}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader("c\n"), out, true, false); err != nil {
		t.Fatalf("continue err = %v", err)
	}
	if len(runner.calls) != 1 || !strings.Contains(out.String(), "[C]ontinue") {
		t.Fatalf("expected 1 probe call and [C]ontinue option; calls=%d out=%q", len(runner.calls), out.String())
	}

	// 5. Outdated remote + user chooses [A]bort returns errRemoteHubUpdateAborted.
	runner = &fakeHubCmdSSHRunner{probeBefore: probeOutdated}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader("a\n"), out, true, false); !errors.Is(err, errRemoteHubUpdateAborted) {
		t.Fatalf("abort err = %v, want errRemoteHubUpdateAborted", err)
	}

	// 6. Missing hub disallows [C]ontinue.
	runner = &fakeHubCmdSSHRunner{probeBefore: probeMissingHub}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader("c\n"), out, true, false); !errors.Is(err, errRemoteHubUpdateAborted) {
		t.Fatalf("missing hub + 'c' err = %v, want errRemoteHubUpdateAborted", err)
	}
	if strings.Contains(out.String(), "[C]ontinue") {
		t.Fatalf("missing hub should not offer [C]ontinue:\n%s", out.String())
	}

	// 7. Outdated remote + Enter (default U) installs both binaries and runs idle shutdown.
	runner = &fakeHubCmdSSHRunner{
		probeBefore:  probeOutdated,
		probeAfter:   probeCurrent,
		shutdownResp: `{"running":true,"shutdown":true}`,
	}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader("\n"), out, true, false); err != nil {
		t.Fatalf("default U update err = %v", err)
	}
	if len(runner.calls) < 4 || !strings.Contains(out.String(), "restarted cleanly") {
		t.Fatalf("expected probe + hub upload + exec upload + re-probe + shutdown; calls=%d out=%q", len(runner.calls), out.String())
	}
	for _, want := range []string{"golemmus-hub: 100%", "golemmus-executor: 100%", "golemmus: 100%", "done"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("expected upload progress output %q in pre-TUI update output:\n%s", want, out.String())
		}
	}

	// 8. Same version+commit but differing SHA-256 prompts for update.
	probeSHAMismatch := strings.Join([]string{
		"OS=" + runtime.GOOS,
		"ARCH=" + runtime.GOARCH,
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"HUB_SHA256=" + strings.Repeat("1", 64),
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=1",
		"EXEC_VER=v0.12.5 (abc1234)",
		"EXEC_SHA256=" + strings.Repeat("2", 64),
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=1",
		"CLIENT_VER=v0.12.5 (abc1234)",
		"CLIENT_SHA256=" + strings.Repeat("3", 64),
	}, "\n")
	runner = &fakeHubCmdSSHRunner{probeBefore: probeSHAMismatch}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader("c\n"), out, true, false); err != nil {
		t.Fatalf("sha mismatch continue err = %v", err)
	}
	if !strings.Contains(out.String(), "checksum differs") || !strings.Contains(out.String(), "[U]pdate") {
		t.Fatalf("expected SHA-256 mismatch prompt, got:\n%s", out.String())
	}

	// 9. Cross-OS remote without local source prints explicit notice and proceeds when versions match.
	otherOS := "darwin"
	if runtime.GOOS == "darwin" {
		otherOS = "linux"
	}
	probeCrossOS := strings.Join([]string{
		"OS=" + otherOS,
		"ARCH=arm64",
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=1",
		"EXEC_VER=v0.12.5 (abc1234)",
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=1",
		"CLIENT_VER=v0.12.5 (abc1234)",
	}, "\n")
	runner = &fakeHubCmdSSHRunner{probeBefore: probeCrossOS}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader(""), out, true, false); err != nil {
		t.Fatalf("cross-OS up-to-date err = %v", err)
	}
	if !strings.Contains(out.String(), "verified by version/commit only") {
		t.Fatalf("expected cross-OS notice in output, got:\n%s", out.String())
	}

	// 10. Auto-skip: up-to-date hub with outdated executor/client skips hub upload and daemon shutdown.
	probeHubCurrentOthersMissing := strings.Join([]string{
		"OS=" + runtime.GOOS,
		"ARCH=" + runtime.GOARCH,
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=0",
		"EXEC_VER=",
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=0",
		"CLIENT_VER=",
	}, "\n")
	runner = &fakeHubCmdSSHRunner{
		probeBefore: probeHubCurrentOthersMissing,
		probeAfter:  probeCurrent,
	}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	if err := checkAndPromptRemoteHubUpdate(context.Background(), nil, target, strings.NewReader("u\n"), out, true, false); err != nil {
		t.Fatalf("partial auto-skip update err = %v", err)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, "'golemmus-hub'") && strings.Contains(call, "mv -f") {
			t.Fatalf("must not re-upload up-to-date golemmus-hub: %q", call)
		}
		if strings.Contains(call, "shutdown") || strings.Contains(call, "systemctl") {
			t.Fatalf("must not shut down or restart hub daemon when hub was skipped: %q", call)
		}
	}
	if !strings.Contains(out.String(), "Skipping golemmus-hub...") {
		t.Fatalf("expected 'Skipping golemmus-hub...' in output:\n%s", out.String())
	}
	for _, want := range []string{"golemmus-executor: 100%", "golemmus: 100%"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("expected upload progress %q in output:\n%s", want, out.String())
		}
	}
}
