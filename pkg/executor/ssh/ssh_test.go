package ssh

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseConfigExtractsConcreteHostsAndInheritsWildcardDefaults(t *testing.T) {
	config := `# global defaults may appear before concrete hosts
Host *
  User defaultuser
  IdentityFile="~/.ssh/id_ed25519"

Host prod-web prod-worker
  HostName = "prod.internal" # inline comment
  IdentityFile "~/.ssh/prod key"
Host prod-worker
  User=worker
Host *.internal
  User wildcard-user
Host ?unknown !excluded
  User should-not-appear
Host dev
  HostName "dev.example.com"
  User=koala
`
	entries, err := ParseConfig(strings.NewReader(config))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	want := []HostEntry{
		{Alias: "prod-web", HostName: "prod.internal", User: "defaultuser", IdentityFile: "~/.ssh/prod key"},
		{Alias: "prod-worker", HostName: "prod.internal", User: "worker", IdentityFile: "~/.ssh/prod key"},
		{Alias: "dev", HostName: "dev.example.com", User: "koala", IdentityFile: "~/.ssh/id_ed25519"},
	}
	if len(entries) != len(want) {
		t.Fatalf("parsed %d entries, want %d: %+v", len(entries), len(want), entries)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, entries[i], want[i])
		}
	}
	if got := (HostEntry{HostName: "target.example"}).EffectiveHost(); got != "target.example" {
		t.Errorf("EffectiveHost without alias = %q, want HostName", got)
	}
	if got := entries[0].EffectiveHost(); got != "prod-web" {
		t.Errorf("EffectiveHost = %q, want alias", got)
	}
	if got := entries[0].Label(""); got != "defaultuser@prod-web" {
		t.Errorf("label = %q, want defaultuser@prod-web", got)
	}
	if got := entries[0].Label("staging"); got != "staging (defaultuser@prod-web)" {
		t.Errorf("nickname label = %q, want nickname format", got)
	}
}

func TestFilterHintsMatchesAliasHostNameAndUser(t *testing.T) {
	entries := []HostEntry{
		{Alias: "prod-web", HostName: "web.prod.internal", User: "koala"},
		{Alias: "web-prod", HostName: "other.internal", User: "ops"},
		{Alias: "dev", HostName: "dev.internal", User: "developer"},
	}
	got := FilterHints(entries, "PROD")
	if len(got) != 2 || got[0].Alias != "prod-web" || got[1].Alias != "web-prod" {
		t.Fatalf("prefix hints should rank before substring hints, got %+v", got)
	}
	got = FilterHints(entries, "KOALA")
	if len(got) != 1 || got[0].Alias != "prod-web" {
		t.Fatalf("user match = %+v, want prod-web", got)
	}
	got = FilterHints(entries, "WEB.PROD")
	if len(got) != 1 || got[0].Alias != "prod-web" {
		t.Fatalf("hostname match = %+v, want prod-web", got)
	}
	got = FilterHints(entries, "")
	if len(got) != len(entries) {
		t.Fatalf("empty query returned %d hints, want %d", len(got), len(entries))
	}
}

func TestTargetValidateAndSSHArgs(t *testing.T) {
	for _, target := range []Target{{Host: ""}, {Host: "-oProxyCommand=bad"}, {Host: "host", User: "-oProxyCommand=bad"}} {
		if err := target.Validate(); err == nil {
			t.Errorf("Validate(%+v) succeeded, want rejection", target)
		}
	}
	target := Target{Host: "remote", User: "koala", KeyFile: "/tmp/key"}
	if err := target.Validate(); err != nil {
		t.Fatalf("validate valid target: %v", err)
	}
	args := target.SSHArgs("true")
	joined := strings.Join(args, " ")
	for _, part := range []string{"ControlMaster=auto", "-l koala", "-i /tmp/key", "-- remote true"} {
		if !strings.Contains(joined, part) {
			t.Errorf("SSHArgs %q missing %q", joined, part)
		}
	}
	if len(args) < 2 || args[len(args)-2] != "remote" || args[len(args)-3] != "--" {
		t.Fatalf("SSHArgs does not put -- directly before host: %#v", args)
	}
}

func TestEnsureRemoteExecutorAlreadyInstalledCompatibleVersion(t *testing.T) {
	runner := &fakeRunner{probe: "Linux\nx86_64\nv1.2.3\ngo version go1.26.3 linux/amd64\n", sourceDir: "/source"}
	platform, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", nil)
	if err != nil {
		t.Fatalf("ensure installed executor: %v", err)
	}
	if platform.OS != "Linux" || platform.Arch != "x86_64" || platform.GoArch != "amd64" || platform.InstalledVersion != "v1.2.3" {
		t.Fatalf("platform = %+v, want Linux x86_64/amd64 with installed version", platform)
	}
	if len(runner.commands) != 1 || runner.crossBuildCalls != 0 {
		t.Fatalf("unexpected build/upload calls: commands=%v cross-build=%d", runner.commands, runner.crossBuildCalls)
	}
}

func TestEnsureRemoteExecutorCommandsWrapInPOSIXShForFishCompatibility(t *testing.T) {
	compatibleProbe := "Linux\nx86_64\n\ngo version go1.26.3 linux/amd64\n"
	cases := []struct {
		name   string
		runner *fakeRunner
	}{
		{
			name:   "remote source build",
			runner: &fakeRunner{probe: compatibleProbe, sourceDir: t.TempDir()},
		},
		{
			name:   "remote go install",
			runner: &fakeRunner{probe: compatibleProbe},
		},
		{
			name:   "binary upload",
			runner: &fakeRunner{probe: "Linux\nx86_64\n\n\n", localGo: "go version go1.26.3 linux/amd64", sourceDir: "/source", binary: []byte("executor")},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := EnsureRemoteExecutor(context.Background(), test.runner, Target{Host: "remote"}, "v1.2.3", nil); err != nil {
				t.Fatalf("ensure remote executor: %v", err)
			}
			for i, command := range test.runner.commands {
				if !strings.HasPrefix(command, "sh -c '") {
					t.Errorf("SSH command %d = %q, want POSIX sh -c wrapper", i, command)
				}
				if strings.Contains(command, "'\"'\"'") {
					t.Errorf("SSH command %d contains nested single quotes: %q", i, command)
				}
			}
		})
	}
}

func TestGoVersionCompatibleHandlesVendorSuffixesAndTwoPartVersions(t *testing.T) {
	tests := []struct {
		output string
		want   bool
	}{
		{"go version go1.26.10-X:nodwarf5 linux/amd64", true},
		{"go version go1.26.3 linux/amd64", true},
		{"go version go1.27 linux/amd64", true},
		{"go version go1.26.2-X:nodwarf5 linux/amd64", false},
		{"go version go1.25.9 linux/amd64", false},
	}
	for _, test := range tests {
		t.Run(test.output, func(t *testing.T) {
			if got := goVersionCompatible(test.output); got != test.want {
				t.Errorf("goVersionCompatible(%q) = %t, want %t", test.output, got, test.want)
			}
		})
	}
}

func TestEnsureRemoteExecutorHandlesUninstalledBinaryProbeOutputAndVendorGoVersion(t *testing.T) {
	const goVersion = "go version go1.26.10-X:nodwarf5 linux/amd64"
	for _, probe := range []string{
		"Linux\nx86_64\n\n" + goVersion + "\n",
		"Linux\nx86_64\n" + goVersion + "\n",
	} {
		t.Run(strings.ReplaceAll(probe, "\n", "/"), func(t *testing.T) {
			runner := &fakeRunner{probe: probe}
			platform, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", nil)
			if err != nil {
				t.Fatalf("ensure remote executor: %v", err)
			}
			if platform.GoVersion != goVersion || platform.InstalledVersion != "" {
				t.Fatalf("probe parsed platform = %+v, want GoVersion %q and no installed version", platform, goVersion)
			}
			if len(runner.commands) != 2 || !strings.Contains(runner.commands[1], "go install") {
				t.Fatalf("missing-executor install not selected: %v", runner.commands)
			}
		})
	}

	runner := &fakeRunner{
		probe:     "Linux\nx86_64\n\n\n",
		localGo:   goVersion,
		sourceDir: "/local/source",
		binary:    []byte("compiled-executor"),
	}
	if _, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", nil); err != nil {
		t.Fatalf("ensure with vendor-suffixed local Go version: %v", err)
	}
	if runner.crossBuildCalls != 1 {
		t.Fatalf("local cross-build calls = %d, want 1", runner.crossBuildCalls)
	}
}

func TestRemoteProbeCommandIncludesMissingExecutorPlaceholder(t *testing.T) {
	if !strings.Contains(remoteProbeCommand, `version 2>/dev/null || echo ""`) {
		t.Errorf("remote probe does not preserve an empty executor-version line: %q", remoteProbeCommand)
	}
	if !strings.Contains(remoteProbeCommand, `go version 2>/dev/null || echo ""`) {
		t.Errorf("remote probe does not preserve a Go-version line: %q", remoteProbeCommand)
	}
}

func TestRemoteBuildCommandsIncludeCommonGoBinaryPaths(t *testing.T) {
	commands := map[string]string{
		"probe":        remoteProbeCommand,
		"source build": remoteSourceBuildCommand("v1.2.3"),
	}
	runner := &fakeRunner{probe: "Linux\nx86_64\n\ngo version go1.27 linux/amd64\n"}
	if _, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", nil); err != nil {
		t.Fatalf("ensure remote go install: %v", err)
	}
	if len(runner.commands) != 2 {
		t.Fatalf("commands = %v, want probe and go install", runner.commands)
	}
	commands["go install"] = runner.commands[1]
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"/usr/local/go/bin", "$HOME/go/bin", "$HOME/.local/bin"} {
				if !strings.Contains(command, path) {
					t.Errorf("%s command %q missing PATH entry %q", name, command, path)
				}
			}
		})
	}
}

func TestStreamSourceTreeSkipsNonSourceDirectoriesAndRootBinary(t *testing.T) {
	source := t.TempDir()
	for _, path := range []string{
		"main.go",
		"golemmus",
		"bin/tool",
		".opencode/config",
		".superpowers/skill",
		".vscode/settings",
		".git/config",
	} {
		fullPath := filepath.Join(source, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var archive bytes.Buffer
	if err := streamSourceTree(context.Background(), source, &archive); err != nil {
		t.Fatalf("stream source tree: %v", err)
	}
	compressed, err := gzip.NewReader(&archive)
	if err != nil {
		t.Fatalf("open source archive: %v", err)
	}
	reader := tar.NewReader(compressed)
	var names []string
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read source archive: %v", err)
		}
		names = append(names, header.Name)
	}
	if len(names) != 1 || names[0] != "main.go" {
		t.Fatalf("archive entries = %v, want only main.go", names)
	}
}

func TestEnsureRemoteExecutorBuildsRemotelyFromSource(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, "cmd", "golemmus-executor"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "cmd", "golemmus-executor", "main.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{probe: "Linux\nx86_64\n\ngo version go1.26.3 linux/amd64\n", sourceDir: source}
	var stages []string
	platform, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", func(stage string) { stages = append(stages, stage) })
	if err != nil {
		t.Fatalf("ensure remote build: %v", err)
	}
	if platform.GoArch != "amd64" || len(runner.commands) != 2 || !strings.Contains(runner.commands[1], "go build") || !strings.Contains(runner.commands[1], RemoteExecutorBinPath) {
		t.Fatalf("remote build not selected: platform=%+v commands=%v", platform, runner.commands)
	}
	if !bytes.HasPrefix(runner.stdinData, []byte{0x1f, 0x8b}) {
		t.Fatalf("source was not uploaded as gzip tar archive: %x", runner.stdinData[:min(2, len(runner.stdinData))])
	}
	if runner.crossBuildCalls != 0 || len(stages) != 2 {
		t.Fatalf("unexpected fallback/progress: cross-build=%d stages=%v", runner.crossBuildCalls, stages)
	}
}

func TestEnsureRemoteExecutorUsesGoInstallWithoutLocalSource(t *testing.T) {
	runner := &fakeRunner{probe: "Linux\narm64\n\ngo version go1.27.0 linux/arm64\n"}
	_, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", nil)
	if err != nil {
		t.Fatalf("ensure remote go install: %v", err)
	}
	if len(runner.commands) != 2 || !strings.Contains(runner.commands[1], "go install") || !strings.Contains(runner.commands[1], "github.com/yookoala/golemmus/cmd/golemmus-executor@v1.2.3") {
		t.Fatalf("go install not selected: %v", runner.commands)
	}
	runner.commands = nil
	if _, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "dev", nil); err != nil {
		t.Fatalf("ensure latest remote go install: %v", err)
	}
	if !strings.Contains(runner.commands[1], "golemmus-executor@latest") {
		t.Fatalf("non-module version should install latest: %v", runner.commands)
	}
}

func TestEnsureRemoteExecutorFallsBackToLocalCrossBuildAndUpload(t *testing.T) {
	const sourceDir = "/local/source"
	runner := &fakeRunner{
		probe: "Linux\naarch64\n\n\n", localGo: "go version go1.26.3 linux/amd64", sourceDir: sourceDir,
		binary: []byte("compiled-executor"),
	}
	platform, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1.2.3", nil)
	if err != nil {
		t.Fatalf("ensure local cross-build: %v", err)
	}
	if platform.GoArch != "arm64" || runner.crossBuildCalls != 1 || runner.goOS != "linux" || runner.goArch != "arm64" || runner.buildVersion != "v1.2.3" || runner.buildSource != sourceDir {
		t.Fatalf("unexpected cross-build args: platform=%+v calls=%d args=(%s,%s,%s,%s)", platform, runner.crossBuildCalls, runner.goOS, runner.goArch, runner.buildVersion, runner.buildSource)
	}
	if len(runner.commands) != 2 || !strings.Contains(runner.commands[1], RemoteExecutorBinPath+".tmp.$$") || !strings.Contains(runner.commands[1], "chmod 0755") || !strings.Contains(runner.commands[1], "mv -f") || !bytes.Equal(runner.stdinData, runner.binary) {
		t.Fatalf("upload not atomic or payload incorrect: commands=%v payload=%q", runner.commands, runner.stdinData)
	}
}

func TestEnsureRemoteExecutorRejectsNonLinuxAndMissingToolchains(t *testing.T) {
	runner := &fakeRunner{probe: "Darwin\nx86_64\n\n\n"}
	if _, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1", nil); err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Fatalf("non-Linux error = %v, want clear Linux-only error", err)
	}
	runner = &fakeRunner{probe: "Linux\nx86_64\n\ngo version go1.20.0 linux/amd64\n", localGo: "go version go1.26.3 linux/amd64"}
	if _, err := EnsureRemoteExecutor(context.Background(), runner, Target{Host: "remote"}, "v1", nil); err == nil || !strings.Contains(err.Error(), "neither remote nor local") {
		t.Fatalf("missing toolchain error = %v, want explicit fallback error", err)
	}
}

func TestNewBridgeDialerUsesExecutorBridgeCommand(t *testing.T) {
	runner := &fakeRunner{}
	dialer := NewBridgeDialer(runner, Target{Host: "remote"})
	stream, err := dialer(context.Background())
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	_ = stream.Close()
	if len(runner.streamCommands) != 1 || !strings.Contains(runner.streamCommands[0], "golemmus-executor\" bridge") {
		t.Fatalf("bridge command = %v", runner.streamCommands)
	}
}

func TestStartSSHStreamLifetimeIsOwnedByClose(t *testing.T) {
	installFakeSSH(t, "exec cat")
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := (ExecRunner{}).StartSSHStream(ctx, Target{Host: "remote"}, "bridge")
	if err != nil {
		t.Fatalf("start SSH stream: %v", err)
	}
	cancel()

	type readResult struct {
		data string
		err  error
	}
	read := make(chan readResult, 1)
	go func() {
		message := []byte("alive\n")
		if _, err := stream.Write(message); err != nil {
			read <- readResult{err: err}
			return
		}
		response := make([]byte, len(message))
		_, err := io.ReadFull(stream, response)
		read <- readResult{data: string(response), err: err}
	}()
	select {
	case result := <-read:
		if result.err != nil || result.data != "alive\n" {
			t.Fatalf("stream after setup context cancellation = %q, %v", result.data, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("SSH stream stopped responding after setup context cancellation")
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("close SSH stream: %v", err)
	}
}

func TestStartSSHStreamCloseKillsRunningProcess(t *testing.T) {
	installFakeSSH(t, "exec sleep 30")
	stream, err := (ExecRunner{}).StartSSHStream(context.Background(), Target{Host: "remote"}, "bridge")
	if err != nil {
		t.Fatalf("start SSH stream: %v", err)
	}
	sshStream := stream.(*sshStream)
	done := make(chan error, 1)
	go func() { done <- stream.Close() }()
	select {
	case <-done:
		if sshStream.command.ProcessState == nil {
			t.Fatal("SSH process was not waited after close")
		}
	case <-time.After(time.Second):
		_ = sshStream.command.Process.Kill()
		<-done
		t.Fatal("closing SSH stream left the subprocess running")
	}
}

func TestStartSSHStreamRejectsCanceledContext(t *testing.T) {
	installFakeSSH(t, "exit 0")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream, err := (ExecRunner{}).StartSSHStream(ctx, Target{Host: "remote"}, "bridge")
	if stream != nil || !errors.Is(err, context.Canceled) {
		if stream != nil {
			_ = stream.Close()
		}
		t.Fatalf("StartSSHStream with canceled context = %v, %v; want context.Canceled", stream, err)
	}
}

func TestExecutorVersionLdflags(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{name: "empty", version: "", want: ""},
		{name: "whitespace only", version: "   \t\n ", want: ""},
		{name: "single token", version: "v1.2.3", want: "-X 'main.commitHash=v1.2.3'"},
		{name: "tag and commit", version: "v0.1.0+ (fd125f0)", want: "-X 'main.versionTag=v0.1.0+' -X 'main.commitHash=fd125f0'"},
		{name: "arbitrary spaces", version: "custom build 42", want: "-X 'main.commitHash=custom build 42'"},
		{name: "embedded single quotes stripped", version: "v0.1.0' (fd125'f0)", want: "-X 'main.versionTag=v0.1.0' -X 'main.commitHash=fd125f0'"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExecutorVersionLdflags(tc.version); got != tc.want {
				t.Errorf("ExecutorVersionLdflags(%q) = %q, want %q", tc.version, got, tc.want)
			}
		})
	}
}

func TestRemoteSourceBuildCommandQuoting(t *testing.T) {
	cmd := remoteSourceBuildCommand("v0.1.0+ (fd125f0)")
	if !strings.HasPrefix(cmd, "sh -c '") {
		t.Fatalf("command = %q, want sh -c wrapper", cmd)
	}
	if strings.Contains(cmd, "'\"'\"'") {
		t.Fatalf("command contains nested single quotes: %q", cmd)
	}
	wantFlag := `-ldflags="-X \"main.versionTag=v0.1.0+\" -X \"main.commitHash=fd125f0\""`
	if !strings.Contains(cmd, wantFlag) {
		t.Fatalf("command = %q, want substring %q", cmd, wantFlag)
	}

	spaceCmd := remoteSourceBuildCommand("custom build 42")
	if strings.Contains(spaceCmd, "'\"'\"'") {
		t.Fatalf("space command contains nested single quotes: %q", spaceCmd)
	}
	wantSpaceFlag := `-ldflags="-X \"main.commitHash=custom build 42\""`
	if !strings.Contains(spaceCmd, wantSpaceFlag) {
		t.Fatalf("space command = %q, want substring %q", spaceCmd, wantSpaceFlag)
	}

	emptyCmd := remoteSourceBuildCommand("")
	if strings.Contains(emptyCmd, "-ldflags") {
		t.Fatalf("empty version command should omit -ldflags: %q", emptyCmd)
	}
}

func TestLocalCrossBuildWithSpaceVersion(t *testing.T) {
	runner := ExecRunner{}
	sourceDir := runner.FindLocalSourceDir()
	if sourceDir == "" {
		t.Fatal("FindLocalSourceDir() returned empty string")
	}

	cases := []struct {
		version string
		exact   bool
	}{
		{version: "v0.1.0+ (fd125f0)", exact: true},
		{version: "custom build 42", exact: false},
	}
	for _, tc := range cases {
		t.Run(tc.version, func(t *testing.T) {
			binary, err := runner.LocalCrossBuild(context.Background(), runtime.GOOS, runtime.GOARCH, tc.version, sourceDir)
			if err != nil {
				t.Fatalf("LocalCrossBuild(%q) failed: %v", tc.version, err)
			}
			binPath := filepath.Join(t.TempDir(), "golemmus-executor")
			if err := os.WriteFile(binPath, binary, 0o755); err != nil {
				t.Fatalf("write built executor binary: %v", err)
			}
			out, err := exec.Command(binPath, "version").CombinedOutput()
			if err != nil {
				t.Fatalf("run built executor version: %v (%s)", err, strings.TrimSpace(string(out)))
			}
			got := strings.TrimSpace(string(out))
			if tc.exact {
				if got != tc.version {
					t.Fatalf("built executor version = %q, want %q", got, tc.version)
				}
			} else if !strings.Contains(got, tc.version) {
				t.Fatalf("built executor version = %q, want it to contain %q", got, tc.version)
			}
		})
	}
}

func installFakeSSH(t *testing.T, script string) {
	t.Helper()
	directory := t.TempDir()
	path := filepath.Join(directory, "ssh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type fakeRunner struct {
	probe           string
	localGo         string
	sourceDir       string
	binary          []byte
	commands        []string
	stdinData       []byte
	streamCommands  []string
	crossBuildCalls int
	goOS            string
	goArch          string
	buildVersion    string
	buildSource     string
}

func (r *fakeRunner) RunSSH(_ context.Context, _ Target, command string, stdin io.Reader) (string, string, error) {
	r.commands = append(r.commands, command)
	if strings.Contains(command, "uname -s") {
		return r.probe, "", nil
	}
	if stdin != nil {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", "", err
		}
		r.stdinData = data
	}
	return "", "", nil
}

func (r *fakeRunner) StartSSHStream(_ context.Context, _ Target, command string) (io.ReadWriteCloser, error) {
	r.streamCommands = append(r.streamCommands, command)
	left, right := net.Pipe()
	_ = right.Close()
	return left, nil
}

func (r *fakeRunner) LocalGoVersion(context.Context) (string, error) { return r.localGo, nil }

func (r *fakeRunner) LocalCrossBuild(_ context.Context, goOS, goArch, version, sourceDir string) ([]byte, error) {
	r.crossBuildCalls++
	r.goOS, r.goArch, r.buildVersion, r.buildSource = goOS, goArch, version, sourceDir
	return r.binary, nil
}

func (r *fakeRunner) FindLocalSourceDir() string { return r.sourceDir }
