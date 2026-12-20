package main

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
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
		"-o ServerAliveInterval=15",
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
}
