package remote

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeSSHCall struct {
	target Target
	script string
	stdin  []byte
}

type fakeSSHRunner struct {
	calls     []fakeSSHCall
	runFn     func(call fakeSSHCall) (SSHResult, error)
	streamFn  func(target Target, script string) (io.ReadWriteCloser, error)
}

func (f *fakeSSHRunner) RunSSH(_ context.Context, target Target, script string, stdin io.Reader) (SSHResult, error) {
	var data []byte
	if stdin != nil {
		data, _ = io.ReadAll(stdin)
	}
	call := fakeSSHCall{target: target, script: script, stdin: data}
	f.calls = append(f.calls, call)
	if f.runFn != nil {
		return f.runFn(call)
	}
	return SSHResult{}, nil
}

func (f *fakeSSHRunner) StartSSHStream(_ context.Context, target Target, script string) (io.ReadWriteCloser, error) {
	if f.streamFn != nil {
		return f.streamFn(target, script)
	}
	return nil, io.EOF
}

func TestValidateTargetAndSSHConfigParsing(t *testing.T) {
	if err := ValidateTarget(Target{Host: "-oProxyCommand=evil"}); err == nil {
		t.Fatal("expected leading '-' host to fail validation")
	}
	if err := ValidateTarget(Target{Host: "devbox", User: "-root"}); err == nil {
		t.Fatal("expected leading '-' user to fail validation")
	}
	if err := ValidateTarget(Target{Host: "devbox", KeyFile: "-bad"}); err == nil {
		t.Fatal("expected leading '-' key_file to fail validation")
	}
	if err := ValidateTarget(Target{Host: "devbox", Port: 70000}); err == nil {
		t.Fatal("expected port > 65535 to fail validation")
	}
	if err := ValidateTarget(Target{Host: "devbox", User: "alice", Port: 2222, KeyFile: "~/.ssh/id_ed25519"}); err != nil {
		t.Fatalf("valid target rejected: %v", err)
	}

	sshCfg := filepath.Join(t.TempDir(), "config")
	content := `
# comment
Host *
  ServerAliveInterval 60
Host devbox gpu-01 *.internal !excluded
  User alice
Host devbox
  Port 2222
Host staging
  HostName 10.0.0.2
`
	if err := os.WriteFile(sshCfg, []byte(content), 0600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}
	hosts := ParseSSHConfigHosts(sshCfg)
	want := []string{"devbox", "gpu-01", "staging"}
	if strings.Join(hosts, ",") != strings.Join(want, ",") {
		t.Fatalf("ParseSSHConfigHosts = %v, want %v", hosts, want)
	}
}

func TestProbeRemoteAndCompatibilityClassification(t *testing.T) {
	target := Target{Host: "devbox"}

	cases := []struct {
		name         string
		probeOut     string
		localVer     string
		localCommit  string
		wantStatus   CompatStatus
		wantBinDir   string
		wantCfgExist bool
	}{
		{
			name: "missing binary with XDG_USER_BIN",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/bin",
				"BIN_PATH=/home/alice/bin/golemmus-hub",
				"BIN_EXISTS=0",
				"VER_JSON=",
				"VER_PLAIN=",
				"GO_VER=go version go1.24.0 linux/amd64",
				"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
				"CFG_EXISTS=0",
			}, "\n"),
			localVer:     "v0.12.5",
			wantStatus:   CompatMissing,
			wantBinDir:   "/home/alice/bin",
			wantCfgExist: false,
		},
		{
			name: "legacy binary without version --json",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=aarch64",
				"BIN_DIR=/home/alice/.local/bin",
				"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
				"BIN_EXISTS=1",
				"VER_JSON=",
				"VER_PLAIN=v0.11.0 (oldhash)",
				"GO_VER=",
				"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
				"CFG_EXISTS=1",
			}, "\n"),
			localVer:     "v0.12.5",
			wantStatus:   CompatIncompatible,
			wantBinDir:   "/home/alice/.local/bin",
			wantCfgExist: true,
		},
		{
			name: "outdated semver",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/.local/bin",
				"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
				"BIN_EXISTS=1",
				`VER_JSON={"version":"v0.12.1","commit":"1111111","protocol":1}`,
				"VER_PLAIN=",
				"GO_VER=",
				"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
				"CFG_EXISTS=1",
			}, "\n"),
			localVer:     "v0.12.5",
			localCommit:  "2222222",
			wantStatus:   CompatOutdated,
			wantBinDir:   "/home/alice/.local/bin",
			wantCfgExist: true,
		},
		{
			name: "up to date",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/.local/bin",
				"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
				"BIN_EXISTS=1",
				`VER_JSON={"version":"v0.12.5","commit":"2222222","protocol":1}`,
				"VER_PLAIN=",
				"GO_VER=",
				"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
				"CFG_EXISTS=1",
			}, "\n"),
			localVer:     "v0.12.5",
			localCommit:  "2222222",
			wantStatus:   CompatUpToDate,
			wantBinDir:   "/home/alice/.local/bin",
			wantCfgExist: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeSSHRunner{
				runFn: func(call fakeSSHCall) (SSHResult, error) {
					return SSHResult{Stdout: tc.probeOut}, nil
				},
			}
			probe, err := ProbeRemote(context.Background(), runner, target)
			if err != nil {
				t.Fatalf("ProbeRemote: %v", err)
			}
			if probe.BinDir != tc.wantBinDir || probe.ConfigExists != tc.wantCfgExist {
				t.Fatalf("probe = %+v, want BinDir=%q ConfigExists=%v", probe, tc.wantBinDir, tc.wantCfgExist)
			}
			status, _ := CheckCompatibility(probe, tc.localVer, tc.localCommit)
			if status != tc.wantStatus {
				t.Fatalf("CheckCompatibility = %q, want %q", status, tc.wantStatus)
			}
		})
	}
}

func TestInstallOrUpdateHubBinaryStrategies(t *testing.T) {
	target := Target{Host: "devbox"}
	verifiedProbeOut := strings.Join([]string{
		"OS=linux",
		"ARCH=x86_64",
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"CFG_PATH=/home/alice/.config/golemmus/config.yaml",
		"CFG_EXISTS=0",
	}, "\n")

	// 1. Same-arch direct upload uses atomic tmp -> chmod 0755 -> mv -f.
	localBin := filepath.Join(t.TempDir(), "golemmus-hub")
	if err := os.WriteFile(localBin, []byte("ELF-BINARY-BYTES"), 0755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedProbeOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	probe := &RemoteProbe{OS: "linux", Arch: "x86_64", GoArch: "amd64", BinDir: "/home/alice/.local/bin"}
	after, err := InstallOrUpdateHubBinary(context.Background(), runner, target, probe, InstallOptions{
		LocalHubPath: localBin,
		LocalGOOS:    "linux",
		LocalGOARCH:  "amd64",
	})
	if err != nil {
		t.Fatalf("direct upload failed: %v", err)
	}
	if !after.BinaryExists || after.InstalledProtocol != 1 {
		t.Fatalf("post-install probe = %+v", after)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 SSH calls (upload + re-probe), got %d", len(runner.calls))
	}
	uploadCall := runner.calls[0]
	if string(uploadCall.stdin) != "ELF-BINARY-BYTES" {
		t.Fatalf("uploaded stdin = %q, want ELF-BINARY-BYTES", string(uploadCall.stdin))
	}
	for _, want := range []string{"mkdir -p", "chmod 0755", "mv -f"} {
		if !strings.Contains(uploadCall.script, want) {
			t.Fatalf("upload script missing %q: %s", want, uploadCall.script)
		}
	}

	// 2. Cross-compile path when local arch differs.
	runner2 := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedProbeOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	crossCompiled := false
	probeArm := &RemoteProbe{OS: "linux", Arch: "aarch64", GoArch: "arm64", BinDir: "/home/alice/.local/bin"}
	_, err = InstallOrUpdateHubBinary(context.Background(), runner2, target, probeArm, InstallOptions{
		LocalGOOS:   "darwin",
		LocalGOARCH: "arm64",
		CrossCompileFn: func(_ context.Context, goos, goarch, outPath string) error {
			crossCompiled = goos == "linux" && goarch == "arm64"
			return os.WriteFile(outPath, []byte("CROSS-ARM64"), 0755)
		},
	})
	if err != nil || !crossCompiled {
		t.Fatalf("cross-compile install failed: err=%v crossCompiled=%v", err, crossCompiled)
	}
	if string(runner2.calls[0].stdin) != "CROSS-ARM64" {
		t.Fatalf("cross-compiled upload stdin = %q", string(runner2.calls[0].stdin))
	}

	// 3. Remote go install fallback when neither local binary nor cross-compile is available.
	runner3 := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedProbeOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	probeGo := &RemoteProbe{OS: "linux", Arch: "x86_64", GoArch: "amd64", BinDir: "/home/alice/bin", GoVersion: "go version go1.24.0 linux/amd64"}
	_, err = InstallOrUpdateHubBinary(context.Background(), runner3, target, probeGo, InstallOptions{
		LocalGOOS:    "darwin",
		LocalGOARCH:  "arm64",
		LocalVersion: "v0.12.5",
	})
	if err != nil {
		t.Fatalf("remote go install failed: %v", err)
	}
	if !strings.Contains(runner3.calls[0].script, "GOBIN='/home/alice/bin' go install 'github.com/yookoala/golemmus/cmd/golemmus-hub@v0.12.5'") {
		t.Fatalf("unexpected remote go install script: %s", runner3.calls[0].script)
	}
}

func TestRemoteConfigCheckTestAndAtomicWrite(t *testing.T) {
	target := Target{Host: "devbox"}
	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			switch {
			case strings.Contains(call.script, "check-config --json"):
				return SSHResult{Stdout: `{"exists":true,"path":"/home/a/.config/golemmus/config.yaml","default_provider":"openai","providers":[{"name":"openai","type":"openai","ok":true,"models_count":3,"sample_models":["gpt-4o"]}]}`}, nil
			case strings.Contains(call.script, "test-provider --stdin --json"):
				return SSHResult{Stdout: `{"exists":true,"path":"<stdin>","default_provider":"p1","providers":[{"name":"p1","type":"openai","ok":false,"error":"connection refused"}]}`}, nil
			default:
				return SSHResult{}, nil
			}
		},
	}

	checkRep, err := CheckRemoteConfig(context.Background(), runner, target, "/home/a/.local/bin/golemmus-hub")
	if err != nil || !checkRep.Exists || len(checkRep.Providers) != 1 || !checkRep.Providers[0].OK {
		t.Fatalf("CheckRemoteConfig = %+v, err=%v", checkRep, err)
	}

	testRep, err := TestRemoteProvider(context.Background(), runner, target, "/home/a/.local/bin/golemmus-hub", []byte("default_provider: p1\n"))
	if err != nil || len(testRep.Providers) != 1 || testRep.Providers[0].OK || testRep.Providers[0].Error != "connection refused" {
		t.Fatalf("TestRemoteProvider = %+v, err=%v", testRep, err)
	}

	yamlBytes := []byte("default_provider: openai\n")
	if err := WriteRemoteConfig(context.Background(), runner, target, "/home/a/.config/golemmus/config.yaml", yamlBytes); err != nil {
		t.Fatalf("WriteRemoteConfig: %v", err)
	}
	writeCall := runner.calls[len(runner.calls)-1]
	if !bytes.Equal(writeCall.stdin, yamlBytes) {
		t.Fatalf("written yaml = %q, want %q", string(writeCall.stdin), string(yamlBytes))
	}
	for _, want := range []string{"chmod 0700", "chmod 0600", "mv -f"} {
		if !strings.Contains(writeCall.script, want) {
			t.Fatalf("WriteRemoteConfig script missing %q: %s", want, writeCall.script)
		}
	}
}

func TestRemoteProbeScriptIsSingleLineAndReadRemoteConfig(t *testing.T) {
	if strings.Contains(remoteProbeScript, "\n") {
		t.Fatalf("remoteProbeScript must be single-line (no literal newlines) for csh/tcsh safety: %q", remoteProbeScript)
	}
	args := buildSSHArgs(Target{Host: "devbox"}, remoteProbeScript)
	for _, arg := range args {
		if strings.Contains(arg, "\n") {
			t.Fatalf("SSH probe arg contains literal newline: %q", arg)
		}
	}

	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "\n") {
				t.Errorf("ReadRemoteConfig script contains literal newline: %q", call.script)
			}
			return SSHResult{Stdout: "default_provider: existing\n"}, nil
		},
	}
	got, err := ReadRemoteConfig(context.Background(), runner, Target{Host: "devbox"}, "/home/a/.config/golemmus/config.yaml")
	if err != nil || string(got) != "default_provider: existing\n" {
		t.Fatalf("ReadRemoteConfig = %q, err=%v", string(got), err)
	}
}

func TestProbeExecutorAndCompatibility(t *testing.T) {
	target := Target{Host: "devbox"}
	cases := []struct {
		name       string
		probeOut   string
		localVer   string
		wantStatus CompatStatus
		wantPath   string
	}{
		{
			name: "missing executor",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/.local/bin",
				"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
				"BIN_EXISTS=1",
				`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
				"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
				"EXEC_EXISTS=0",
				"EXEC_VER=",
			}, "\n"),
			localVer:   "v0.12.5 (abc1234)",
			wantStatus: CompatMissing,
			wantPath:   "/home/alice/.local/bin/golemmus-executor",
		},
		{
			name: "outdated executor semver",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/.local/bin",
				"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
				"EXEC_EXISTS=1",
				"EXEC_VER=v0.12.1 (1111111)",
			}, "\n"),
			localVer:   "v0.12.5 (abc1234)",
			wantStatus: CompatOutdated,
			wantPath:   "/home/alice/.local/bin/golemmus-executor",
		},
		{
			name: "different executor commit",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/.local/bin",
				"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
				"EXEC_EXISTS=1",
				"EXEC_VER=v0.12.5 (oldhash)",
			}, "\n"),
			localVer:   "v0.12.5 (abc1234)",
			wantStatus: CompatOutdated,
			wantPath:   "/home/alice/.local/bin/golemmus-executor",
		},
		{
			name: "up to date executor",
			probeOut: strings.Join([]string{
				"OS=linux",
				"ARCH=x86_64",
				"BIN_DIR=/home/alice/.local/bin",
				"EXEC_PATH=/home/alice/.local/share/golemmus/bin/golemmus-executor-linux-amd64",
				"EXEC_EXISTS=1",
				"EXEC_VER=v0.12.5 (abc1234)",
			}, "\n"),
			localVer:   "v0.12.5 (abc1234)",
			wantStatus: CompatUpToDate,
			wantPath:   "/home/alice/.local/share/golemmus/bin/golemmus-executor-linux-amd64",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeSSHRunner{
				runFn: func(call fakeSSHCall) (SSHResult, error) {
					return SSHResult{Stdout: tc.probeOut}, nil
				},
			}
			probe, err := ProbeRemote(context.Background(), runner, target)
			if err != nil {
				t.Fatalf("ProbeRemote: %v", err)
			}
			if probe.ExecutorPath != tc.wantPath {
				t.Fatalf("ExecutorPath = %q, want %q", probe.ExecutorPath, tc.wantPath)
			}
			status, _ := CheckExecutorCompatibility(probe, tc.localVer)
			if status != tc.wantStatus {
				t.Fatalf("CheckExecutorCompatibility = %q, want %q", status, tc.wantStatus)
			}
		})
	}
}

func TestInstallOrUpdateRemoteBinariesAndStaticCheck(t *testing.T) {
	target := Target{Host: "devbox"}
	verifiedOut := strings.Join([]string{
		"OS=linux",
		"ARCH=x86_64",
		"BIN_DIR=/home/alice/.local/bin",
		"BIN_PATH=/home/alice/.local/bin/golemmus-hub",
		"BIN_EXISTS=1",
		`VER_JSON={"version":"v0.12.5","commit":"abc1234","protocol":1}`,
		"EXEC_PATH=/home/alice/.local/bin/golemmus-executor",
		"EXEC_EXISTS=1",
		"EXEC_VER=v0.12.5 (abc1234)",
	}, "\n")

	// 1. Direct upload of both binaries when executor is static.
	dir := t.TempDir()
	localHub := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	if err := os.WriteFile(localHub, []byte("HUB-BIN"), 0755); err != nil {
		t.Fatalf("write hub: %v", err)
	}
	if err := os.WriteFile(localExec, []byte("STATIC-EXEC-BIN"), 0755); err != nil {
		t.Fatalf("write exec: %v", err)
	}

	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	probe := &RemoteProbe{OS: "linux", Arch: "x86_64", GoArch: "amd64", BinDir: "/home/alice/.local/bin"}
	after, err := InstallOrUpdateRemoteBinaries(context.Background(), runner, target, probe, InstallOptions{
		LocalHubPath:      localHub,
		LocalExecutorPath: localExec,
		LocalGOOS:         "linux",
		LocalGOARCH:       "amd64",
	})
	if err != nil {
		t.Fatalf("InstallOrUpdateRemoteBinaries: %v", err)
	}
	if !after.BinaryExists || !after.ExecutorExists || after.ExecutorVersion != "v0.12.5 (abc1234)" {
		t.Fatalf("post-install probe = %+v", after)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("expected 3 SSH calls (hub upload, executor upload, re-probe), got %d", len(runner.calls))
	}
	if string(runner.calls[0].stdin) != "HUB-BIN" || !strings.Contains(runner.calls[0].script, "golemmus-hub") {
		t.Fatalf("unexpected hub upload call: %+v", runner.calls[0])
	}
	if string(runner.calls[1].stdin) != "STATIC-EXEC-BIN" || !strings.Contains(runner.calls[1].script, "golemmus-executor") {
		t.Fatalf("unexpected executor upload call: %+v", runner.calls[1])
	}

	// 2. Dynamic local executor binary (containing /ld-linux) is rejected for direct upload and falls back to cross-compile.
	dynExec := filepath.Join(dir, "golemmus-executor-dyn")
	if err := os.WriteFile(dynExec, []byte("ELF.../lib64/ld-linux-x86-64.so.2..."), 0755); err != nil {
		t.Fatalf("write dyn exec: %v", err)
	}
	runner2 := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	crossExecCalled := false
	_, err = InstallOrUpdateRemoteBinaries(context.Background(), runner2, target, probe, InstallOptions{
		LocalHubPath:      localHub,
		LocalExecutorPath: dynExec,
		LocalGOOS:         "linux",
		LocalGOARCH:       "amd64",
		CrossCompileExecutorFn: func(_ context.Context, goos, goarch, outPath string) error {
			crossExecCalled = goos == "linux" && goarch == "amd64"
			return os.WriteFile(outPath, []byte("CROSS-STATIC-EXEC"), 0755)
		},
	})
	if err != nil || !crossExecCalled {
		t.Fatalf("expected dynamic executor to fall back to cross-compile: err=%v crossExecCalled=%v", err, crossExecCalled)
	}
	if string(runner2.calls[1].stdin) != "CROSS-STATIC-EXEC" {
		t.Fatalf("uploaded executor stdin = %q, want CROSS-STATIC-EXEC", string(runner2.calls[1].stdin))
	}

	// 3. Remote go install fallback uses CGO_ENABLED=0 for golemmus-executor.
	runner3 := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	probeGo := &RemoteProbe{OS: "linux", Arch: "x86_64", GoArch: "amd64", BinDir: "/home/alice/bin", GoVersion: "go version go1.24.0 linux/amd64"}
	_, err = InstallOrUpdateRemoteBinaries(context.Background(), runner3, target, probeGo, InstallOptions{
		LocalGOOS:    "darwin",
		LocalGOARCH:  "arm64",
		LocalVersion: "v0.12.5",
	})
	if err != nil {
		t.Fatalf("remote go install dual binaries: %v", err)
	}
	if !strings.Contains(runner3.calls[1].script, "CGO_ENABLED=0 GOBIN='/home/alice/bin' go install 'github.com/yookoala/golemmus/cmd/golemmus-executor@v0.12.5'") {
		t.Fatalf("unexpected remote executor go install script: %s", runner3.calls[1].script)
	}
}

func TestShutdownRemoteDaemonAndLdflags(t *testing.T) {
	if got := buildVersionLdflags("v0.12.5", "abc1234"); got != "-X main.versionTag=v0.12.5 -X main.commitHash=abc1234" {
		t.Fatalf("buildVersionLdflags = %q", got)
	}
	if got := buildVersionLdflags("v0.12.5 (abc1234)", ""); got != "-X main.versionTag=v0.12.5 -X main.commitHash=abc1234" {
		t.Fatalf("buildVersionLdflags with parens = %q", got)
	}

	target := Target{Host: "devbox"}
	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "--if-idle") {
				return SSHResult{Stdout: `{"running":true,"busy":true,"busy_sessions":2,"shutdown":false,"message":"busy"}`}, nil
			}
			return SSHResult{Stdout: `{"running":true,"shutdown":true,"message":"shut down"}`}, nil
		},
	}

	rep, err := ShutdownRemoteDaemon(context.Background(), runner, target, "/home/a/.local/bin/golemmus-hub", false)
	if err != nil || !rep.Running || !rep.Busy || rep.BusySessions != 2 || rep.Shutdown {
		t.Fatalf("idle shutdown report = %+v, err=%v", rep, err)
	}
	if !strings.Contains(runner.calls[0].script, "shutdown --if-idle --json") {
		t.Fatalf("expected --if-idle in script: %s", runner.calls[0].script)
	}

	rep2, err := ShutdownRemoteDaemon(context.Background(), runner, target, "/home/a/.local/bin/golemmus-hub", true)
	if err != nil || !rep2.Running || !rep2.Shutdown {
		t.Fatalf("force shutdown report = %+v, err=%v", rep2, err)
	}
	if strings.Contains(runner.calls[1].script, "--if-idle") || !strings.Contains(runner.calls[1].script, "shutdown --json") {
		t.Fatalf("expected force shutdown without --if-idle: %s", runner.calls[1].script)
	}
}
