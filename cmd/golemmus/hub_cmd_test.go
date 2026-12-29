package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub/remote"
	"github.com/yookoala/golemmus/pkg/ui/tui/hubsetup"
)

func TestHubListCommandEmptyAndPopulated(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Empty (no config.yaml).
	out := &bytes.Buffer{}
	cmd := newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub list empty: %v", err)
	}
	if !strings.Contains(out.String(), "No remote hubs configured") {
		t.Fatalf("empty hub list output = %q", out.String())
	}

	// Populated hub.remotes.
	cfgPath := filepath.Join(home, ".config", "golemmus", "config.yaml")
	if err := config.UpsertHubRemoteFile(cfgPath, "devbox", config.HubRemoteConfig{
		Host: "devbox.internal",
		User: "alice",
		Port: 2222,
	}); err != nil {
		t.Fatalf("upsert remote: %v", err)
	}
	out.Reset()
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub list populated: %v", err)
	}
	got := out.String()
	if got != "devbox\talice@devbox.internal:2222\n" {
		t.Fatalf("populated hub list output = %q, want %q", got, "devbox\talice@devbox.internal:2222\n")
	}
}

func TestHubSetupCommandRequiresTTYAndForwardsArgs(t *testing.T) {
	origTTY := hubSetupIsTTY
	origRun := runHubSetupTUI
	t.Cleanup(func() {
		hubSetupIsTTY = origTTY
		runHubSetupTUI = origRun
	})

	// Non-TTY fails fast.
	hubSetupIsTTY = func() bool { return false }
	cmd := newHubCommand()
	cmd.SetArgs([]string{"setup"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "requires a terminal") {
		t.Fatalf("non-TTY hub setup err = %v, want terminal error", err)
	}

	// TTY invokes runHubSetupTUI with pre-filled host/dir/name.
	hubSetupIsTTY = func() bool { return true }
	var captured hubsetup.Options
	runHubSetupTUI = func(opts hubsetup.Options) error {
		captured = opts
		return nil
	}
	cmd = newHubCommand()
	cmd.SetArgs([]string{"setup", "devbox", "--user", "alice", "--port", "2222", "--name", "mydev"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub setup with args: %v", err)
	}
	if captured.InitialHost != "devbox" || captured.InitialUser != "alice" || captured.InitialPort != 2222 || captured.InitialPresetName != "mydev" {
		t.Fatalf("captured hubsetup options = %+v", captured)
	}
}

type fakeHubCmdSSHRunner struct {
	calls        []string
	probeBefore  string
	probeAfter   string
	probeCount   int
	shutdownResp string
	systemdResp  string
}

func (f *fakeHubCmdSSHRunner) RunSSH(_ context.Context, _ remote.Target, script string, _ io.Reader) (remote.SSHResult, error) {
	f.calls = append(f.calls, script)
	switch {
	case strings.Contains(script, "uname -s"):
		f.probeCount++
		if f.probeCount == 1 {
			return remote.SSHResult{Stdout: f.probeBefore}, nil
		}
		return remote.SSHResult{Stdout: f.probeAfter}, nil
	case strings.Contains(script, "shutdown"):
		if f.shutdownResp != "" {
			return remote.SSHResult{Stdout: f.shutdownResp}, nil
		}
		return remote.SSHResult{Stdout: `{"running":true,"shutdown":true}`}, nil
	case strings.Contains(script, "systemctl"):
		if f.systemdResp != "" {
			return remote.SSHResult{Stdout: f.systemdResp}, nil
		}
		return remote.SSHResult{Stdout: "NO_SYSTEMD\n"}, nil
	default:
		return remote.SSHResult{}, nil
	}
}

func (f *fakeHubCmdSSHRunner) StartSSHStream(_ context.Context, _ remote.Target, _ string) (io.ReadWriteCloser, error) {
	return nil, io.EOF
}

func TestHubUpdateCommandCheckUpdateForceAndAll(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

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
	if err := os.WriteFile(localHub, []byte("FAKE-HUB"), 0755); err != nil {
		t.Fatalf("write hub: %v", err)
	}
	if err := os.WriteFile(localExec, []byte("FAKE-STATIC-EXEC"), 0755); err != nil {
		t.Fatalf("write exec: %v", err)
	}
	if err := os.WriteFile(localClient, []byte("FAKE-CLIENT"), 0755); err != nil {
		t.Fatalf("write client: %v", err)
	}
	hubBinaryPath = func() (string, error) { return localHub, nil }
	executorBinaryPath = func() (string, error) { return localExec, nil }
	clientBinaryPath = func() (string, error) { return localClient, nil }
	hubLocalSourceDir = func() string { return "" }

	// Seed two remote presets.
	cfgPath := filepath.Join(home, ".config", "golemmus", "config.yaml")
	if err := config.UpsertHubRemoteFile(cfgPath, "devbox", config.HubRemoteConfig{Host: "devbox.internal", User: "alice"}); err != nil {
		t.Fatalf("upsert devbox: %v", err)
	}
	if err := config.UpsertHubRemoteFile(cfgPath, "gpu", config.HubRemoteConfig{Host: "gpu.internal", Port: 2222}); err != nil {
		t.Fatalf("upsert gpu: %v", err)
	}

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

	// 1. --check only probes without uploading or shutting down.
	runner := &fakeHubCmdSSHRunner{probeBefore: probeOutdated}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out := &bytes.Buffer{}
	cmd := newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"update", "devbox", "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub update --check: %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 SSH call for --check, got %d", len(runner.calls))
	}
	if !strings.Contains(out.String(), "outdated") || !strings.Contains(out.String(), "missing") {
		t.Fatalf("unexpected --check output:\n%s", out.String())
	}

	// 2. Normal update uploads both binaries and runs --if-idle shutdown (reporting busy warning).
	runner = &fakeHubCmdSSHRunner{
		probeBefore:  probeOutdated,
		probeAfter:   probeCurrent,
		shutdownResp: `{"running":true,"busy":true,"busy_sessions":1,"shutdown":false}`,
	}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"update", "ssh://devbox.internal"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub update ssh://: %v", err)
	}
	if !strings.Contains(out.String(), "active session(s)") || !strings.Contains(out.String(), "--force") {
		t.Fatalf("expected busy daemon warning in output:\n%s", out.String())
	}
	for _, want := range []string{"golemmus-hub: 100%", "golemmus-executor: 100%", "golemmus: 100%", "done"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("expected upload progress output %q in hub update output:\n%s", want, out.String())
		}
	}
	for _, call := range runner.calls {
		if strings.Contains(call, "systemctl") {
			t.Fatalf("must not invoke systemctl restart while remote daemon is busy: %q", call)
		}
	}

	// 3. --force updates even when up-to-date, omits --if-idle on shutdown, and restarts active systemd service.
	runner = &fakeHubCmdSSHRunner{
		probeBefore:  probeCurrent,
		probeAfter:   probeCurrent,
		shutdownResp: `{"running":true,"shutdown":true}`,
		systemdResp:  "RESTARTED\n",
	}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"update", "devbox", "--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub update --force: %v", err)
	}
	if len(runner.calls) < 2 {
		t.Fatalf("expected shutdown and systemctl calls, got %d calls", len(runner.calls))
	}
	shutdownCall := runner.calls[len(runner.calls)-2]
	if strings.Contains(shutdownCall, "--if-idle") || !strings.Contains(shutdownCall, "shutdown --json") {
		t.Fatalf("expected force shutdown without --if-idle, got %q", shutdownCall)
	}
	systemdCall := runner.calls[len(runner.calls)-1]
	if !strings.Contains(systemdCall, "systemctl --user restart golemmus-hub.service") {
		t.Fatalf("expected systemd restart check after shutdown, got %q", systemdCall)
	}
	if !strings.Contains(out.String(), "golemmus-hub.service restarted") {
		t.Fatalf("expected systemd restart confirmation in output:\n%s", out.String())
	}

	// 4. --all checks all presets.
	runner = &fakeHubCmdSSHRunner{probeBefore: probeCurrent, probeAfter: probeCurrent}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"update", "--all", "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub update --all --check: %v", err)
	}
	if !strings.Contains(out.String(), "==> devbox") || !strings.Contains(out.String(), "==> gpu") {
		t.Fatalf("expected both presets in --all output:\n%s", out.String())
	}

	// 5. Same version+commit but differing SHA-256 is flagged as outdated.
	probeMismatchSHA := strings.Join([]string{
		"OS=" + runtime.GOOS,
		"ARCH=" + runtime.GOARCH,
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"HUB_SHA256=" + strings.Repeat("a", 64),
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=1",
		"EXEC_VER=v0.12.5 (abc1234)",
		"EXEC_SHA256=" + strings.Repeat("b", 64),
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=1",
		"CLIENT_VER=v0.12.5 (abc1234)",
		"CLIENT_SHA256=" + strings.Repeat("c", 64),
	}, "\n")
	runner = &fakeHubCmdSSHRunner{probeBefore: probeMismatchSHA}
	newHubRemoteRunner = func() remote.SSHRunner { return runner }
	out.Reset()
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"update", "devbox", "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub update --check sha mismatch: %v", err)
	}
	if !strings.Contains(out.String(), "outdated") || !strings.Contains(out.String(), "checksum differs") {
		t.Fatalf("expected checksum mismatch to mark outdated:\n%s", out.String())
	}

	// 6. Cross-OS remote without local source prints explicit SHA-256 notice.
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
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"update", "devbox", "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub update --check cross-OS: %v", err)
	}
	if !strings.Contains(out.String(), "verified by version/commit only") {
		t.Fatalf("expected cross-OS SHA-256 notice in output:\n%s", out.String())
	}
}

func TestHubUpdatePerBinarySkipAndOnlySkipFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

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
	if err := os.WriteFile(localHub, []byte("FAKE-HUB"), 0o755); err != nil {
		t.Fatalf("write hub: %v", err)
	}
	if err := os.WriteFile(localExec, []byte("FAKE-STATIC-EXEC"), 0o755); err != nil {
		t.Fatalf("write exec: %v", err)
	}
	if err := os.WriteFile(localClient, []byte("FAKE-CLIENT"), 0o755); err != nil {
		t.Fatalf("write client: %v", err)
	}
	hubBinaryPath = func() (string, error) { return localHub, nil }
	executorBinaryPath = func() (string, error) { return localExec, nil }
	clientBinaryPath = func() (string, error) { return localClient, nil }
	hubLocalSourceDir = func() string { return "" }

	cfgPath := filepath.Join(home, ".config", "golemmus", "config.yaml")
	if err := config.UpsertHubRemoteFile(cfgPath, "devbox", config.HubRemoteConfig{Host: "devbox.internal", User: "alice"}); err != nil {
		t.Fatalf("upsert devbox: %v", err)
	}

	probeHubCurrentOthersOutdated := strings.Join([]string{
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
	probeAllOutdated := strings.Join([]string{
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
	probeAllCurrent := strings.Join([]string{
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

	uploadedBinaries := func(calls []string) []string {
		var uploaded []string
		for _, script := range calls {
			if !strings.Contains(script, "mv -f") {
				continue
			}
			switch {
			case strings.Contains(script, "'golemmus-hub'"):
				uploaded = append(uploaded, "hub")
			case strings.Contains(script, "'golemmus-executor'"):
				uploaded = append(uploaded, "executor")
			case strings.Contains(script, "'golemmus'"):
				uploaded = append(uploaded, "client")
			}
		}
		return uploaded
	}
	hasCallContaining := func(calls []string, substr string) bool {
		for _, c := range calls {
			if strings.Contains(c, substr) {
				return true
			}
		}
		return false
	}

	// 1. Auto-skip up-to-date hub while uploading outdated executor + client, without shutting down hub.
	t.Run("auto-skip up-to-date hub skips hub upload and daemon shutdown", func(t *testing.T) {
		runner := &fakeHubCmdSSHRunner{
			probeBefore: probeHubCurrentOthersOutdated,
			probeAfter:  probeAllCurrent,
		}
		newHubRemoteRunner = func() remote.SSHRunner { return runner }
		out := &bytes.Buffer{}
		cmd := newHubCommand()
		cmd.SetOut(out)
		cmd.SetArgs([]string{"update", "devbox"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hub update auto-skip: %v", err)
		}
		got := strings.Join(uploadedBinaries(runner.calls), ",")
		if got != "executor,client" {
			t.Fatalf("uploaded binaries = %q, want %q", got, "executor,client")
		}
		if hasCallContaining(runner.calls, "shutdown") || hasCallContaining(runner.calls, "systemctl") {
			t.Fatalf("must not shut down or restart hub daemon when hub was skipped: %v", runner.calls)
		}
		if !strings.Contains(out.String(), "Skipping golemmus-hub...") {
			t.Fatalf("expected 'Skipping golemmus-hub...' in output:\n%s", out.String())
		}
	})

	// 2. --only executor updates only executor even when hub and client are outdated, and skips daemon shutdown.
	t.Run("only executor updates only executor and skips daemon shutdown", func(t *testing.T) {
		runner := &fakeHubCmdSSHRunner{
			probeBefore: probeAllOutdated,
			probeAfter:  probeAllCurrent,
		}
		newHubRemoteRunner = func() remote.SSHRunner { return runner }
		out := &bytes.Buffer{}
		cmd := newHubCommand()
		cmd.SetOut(out)
		cmd.SetArgs([]string{"update", "devbox", "--only", "golemmus-executor"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hub update --only executor: %v", err)
		}
		got := strings.Join(uploadedBinaries(runner.calls), ",")
		if got != "executor" {
			t.Fatalf("uploaded binaries = %q, want %q", got, "executor")
		}
		if hasCallContaining(runner.calls, "shutdown") {
			t.Fatalf("must not shut down hub daemon when --only executor: %v", runner.calls)
		}
		if !strings.Contains(out.String(), "(skipped by flag)") {
			t.Fatalf("expected '(skipped by flag)' note in output:\n%s", out.String())
		}
	})

	// 3. --force --skip client re-uploads hub and executor even when all are up-to-date, skips client, and force-restarts daemon.
	t.Run("force with skip client still skips client and force restarts daemon", func(t *testing.T) {
		runner := &fakeHubCmdSSHRunner{
			probeBefore:  probeAllCurrent,
			probeAfter:   probeAllCurrent,
			shutdownResp: `{"running":true,"shutdown":true}`,
		}
		newHubRemoteRunner = func() remote.SSHRunner { return runner }
		out := &bytes.Buffer{}
		cmd := newHubCommand()
		cmd.SetOut(out)
		cmd.SetArgs([]string{"update", "devbox", "--force", "--skip", "CLIENT"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hub update --force --skip CLIENT: %v", err)
		}
		got := strings.Join(uploadedBinaries(runner.calls), ",")
		if got != "hub,executor" {
			t.Fatalf("uploaded binaries = %q, want %q", got, "hub,executor")
		}
		if !hasCallContaining(runner.calls, "shutdown --json") {
			t.Fatalf("expected force shutdown call, got %v", runner.calls)
		}
	})

	// 4. --only hub when hub is already up-to-date prints nothing to update and makes no upload/shutdown calls.
	t.Run("only up-to-date binary does not upload or restart", func(t *testing.T) {
		runner := &fakeHubCmdSSHRunner{
			probeBefore: probeHubCurrentOthersOutdated,
		}
		newHubRemoteRunner = func() remote.SSHRunner { return runner }
		out := &bytes.Buffer{}
		cmd := newHubCommand()
		cmd.SetOut(out)
		cmd.SetArgs([]string{"update", "devbox", "--only", "hub"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hub update --only hub (up to date): %v", err)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("expected only 1 probe call when nothing to update, got %d", len(runner.calls))
		}
		if !strings.Contains(out.String(), "Nothing to update") {
			t.Fatalf("expected 'Nothing to update' in output:\n%s", out.String())
		}
	})

	// 5. --force --only executor re-uploads executor even when up-to-date, without shutting down or restarting hub daemon.
	t.Run("force with only executor does not shut down or restart hub daemon", func(t *testing.T) {
		runner := &fakeHubCmdSSHRunner{
			probeBefore: probeAllCurrent,
			probeAfter:  probeAllCurrent,
		}
		newHubRemoteRunner = func() remote.SSHRunner { return runner }
		out := &bytes.Buffer{}
		cmd := newHubCommand()
		cmd.SetOut(out)
		cmd.SetArgs([]string{"update", "devbox", "--force", "--only", "executor"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hub update --force --only executor: %v", err)
		}
		got := strings.Join(uploadedBinaries(runner.calls), ",")
		if got != "executor" {
			t.Fatalf("uploaded binaries = %q, want %q", got, "executor")
		}
		if hasCallContaining(runner.calls, "shutdown") || hasCallContaining(runner.calls, "systemctl") {
			t.Fatalf("must not shut down or restart hub daemon when hub was excluded: %v", runner.calls)
		}
	})

	// 6. Validation errors: combining --only and --skip, empty --only/--skip values, and invalid binary names.
	t.Run("validation rejects conflicting flags, empty values, and unknown binary names", func(t *testing.T) {
		cmd := newHubCommand()
		cmd.SetArgs([]string{"update", "devbox", "--only", "hub", "--skip", "client"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot specify both --only and --skip") {
			t.Fatalf("conflicting --only/--skip err = %v", err)
		}

		cmd = newHubCommand()
		cmd.SetArgs([]string{"update", "devbox", "--only", "", "--skip", "client"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot specify both --only and --skip") {
			t.Fatalf("conflicting empty --only with --skip err = %v", err)
		}

		cmd = newHubCommand()
		cmd.SetArgs([]string{"update", "devbox", "--only", ""})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--only requires at least one binary name") {
			t.Fatalf("empty --only err = %v", err)
		}

		cmd = newHubCommand()
		cmd.SetArgs([]string{"update", "devbox", "--skip", ""})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--skip requires at least one binary name") {
			t.Fatalf("empty --skip err = %v", err)
		}

		cmd = newHubCommand()
		cmd.SetArgs([]string{"update", "devbox", "--only", "bogus"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown binary") {
			t.Fatalf("unknown --only err = %v", err)
		}

		cmd = newHubCommand()
		cmd.SetArgs([]string{"update", "devbox", "--skip", "hub,invalid"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown binary") {
			t.Fatalf("unknown --skip err = %v", err)
		}
	})
}
