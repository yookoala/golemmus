package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeSSHCall struct {
	target Target
	script string
	stdin  []byte
}

type fakeSSHRunner struct {
	calls    []fakeSSHCall
	runFn    func(call fakeSSHCall) (SSHResult, error)
	streamFn func(target Target, script string) (io.ReadWriteCloser, error)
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
		"CLIENT_PATH=/home/alice/.local/bin/golemmus",
		"CLIENT_EXISTS=1",
		"CLIENT_VER=v0.12.5 (abc1234)",
	}, "\n")

	// 1. Direct upload of all three binaries when executor is static.
	dir := t.TempDir()
	localHub := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	localClient := filepath.Join(dir, "golemmus")
	if err := os.WriteFile(localHub, []byte("HUB-BIN"), 0755); err != nil {
		t.Fatalf("write hub: %v", err)
	}
	if err := os.WriteFile(localExec, []byte("STATIC-EXEC-BIN"), 0755); err != nil {
		t.Fatalf("write exec: %v", err)
	}
	if err := os.WriteFile(localClient, []byte("CLIENT-BIN"), 0755); err != nil {
		t.Fatalf("write client: %v", err)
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
		LocalClientPath:   localClient,
		LocalGOOS:         "linux",
		LocalGOARCH:       "amd64",
	})
	if err != nil {
		t.Fatalf("InstallOrUpdateRemoteBinaries: %v", err)
	}
	if !after.BinaryExists || !after.ExecutorExists || after.ExecutorVersion != "v0.12.5 (abc1234)" || !after.ClientExists || after.ClientVersion != "v0.12.5 (abc1234)" {
		t.Fatalf("post-install probe = %+v", after)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("expected 4 SSH calls (hub upload, executor upload, client upload, re-probe), got %d", len(runner.calls))
	}
	if string(runner.calls[0].stdin) != "HUB-BIN" || !strings.Contains(runner.calls[0].script, "golemmus-hub") {
		t.Fatalf("unexpected hub upload call: %+v", runner.calls[0])
	}
	if string(runner.calls[1].stdin) != "STATIC-EXEC-BIN" || !strings.Contains(runner.calls[1].script, "golemmus-executor") {
		t.Fatalf("unexpected executor upload call: %+v", runner.calls[1])
	}
	if string(runner.calls[2].stdin) != "CLIENT-BIN" || !strings.Contains(runner.calls[2].script, "golemmus") {
		t.Fatalf("unexpected client upload call: %+v", runner.calls[2])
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
		LocalClientPath:   localClient,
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
	if !strings.Contains(runner3.calls[2].script, "GOBIN='/home/alice/bin' go install 'github.com/yookoala/golemmus/cmd/golemmus@v0.12.5'") {
		t.Fatalf("unexpected remote client go install script: %s", runner3.calls[2].script)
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

func TestProbeRemoteSHA256ScriptAndCompatibility(t *testing.T) {
	// 1. Verify remoteProbeScript executes cleanly in POSIX sh and computes real SHA-256 digests.
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hubPath := filepath.Join(binDir, "golemmus-hub")
	hubScript := "#!/bin/sh\necho '{\"version\":\"v0.12.5\",\"commit\":\"abc1234\",\"protocol\":1}'\n"
	if err := os.WriteFile(hubPath, []byte(hubScript), 0o755); err != nil {
		t.Fatal(err)
	}
	execPath := filepath.Join(binDir, "golemmus-executor")
	execScript := "#!/bin/sh\necho 'v0.12.5 (abc1234)'\n"
	if err := os.WriteFile(execPath, []byte(execScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stub `go` so `remoteProbeScript` does not invoke the real Go toolchain
	// against a temporary HOME (which can race with t.TempDir() cleanup via Go telemetry).
	goStubPath := filepath.Join(binDir, "go")
	if err := os.WriteFile(goStubPath, []byte("#!/bin/sh\necho 'go version go1.24.0 linux/amd64'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	wantHubSHA, err := FileSHA256(hubPath)
	if err != nil {
		t.Fatalf("FileSHA256(hub): %v", err)
	}
	wantExecSHA, err := FileSHA256(execPath)
	if err != nil {
		t.Fatalf("FileSHA256(exec): %v", err)
	}

	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			cmd := exec.Command("sh", "-c", call.script)
			cmd.Env = append(os.Environ(),
				"HOME="+home,
				"XDG_USER_BIN="+binDir,
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			)
			out, runErr := cmd.Output()
			return SSHResult{Stdout: string(out)}, runErr
		},
	}
	probe, err := ProbeRemote(context.Background(), runner, Target{Host: "devbox"})
	if err != nil {
		t.Fatalf("ProbeRemote via local sh: %v", err)
	}
	if probe.InstalledSHA256 != wantHubSHA {
		t.Fatalf("InstalledSHA256 = %q, want %q", probe.InstalledSHA256, wantHubSHA)
	}
	if probe.ExecutorSHA256 != wantExecSHA {
		t.Fatalf("ExecutorSHA256 = %q, want %q", probe.ExecutorSHA256, wantExecSHA)
	}

	// 2. CheckCompatibilityWithSHA256 & CheckExecutorCompatibilityWithSHA256.
	st, _ := CheckCompatibilityWithSHA256(probe, "v0.12.5", "abc1234", wantHubSHA)
	if st != CompatUpToDate {
		t.Fatalf("matching hub SHA-256 status = %q, want %q", st, CompatUpToDate)
	}
	st, reason := CheckCompatibilityWithSHA256(probe, "v0.12.5", "abc1234", strings.Repeat("0", 64))
	if st != CompatOutdated || !strings.Contains(reason, "checksum differs") {
		t.Fatalf("mismatched hub SHA-256 = (%q, %q), want outdated + checksum differs", st, reason)
	}
	st, _ = CheckExecutorCompatibilityWithSHA256(probe, "v0.12.5 (abc1234)", wantExecSHA)
	if st != CompatUpToDate {
		t.Fatalf("matching exec SHA-256 status = %q, want %q", st, CompatUpToDate)
	}
	st, reason = CheckExecutorCompatibilityWithSHA256(probe, "v0.12.5 (abc1234)", strings.Repeat("f", 64))
	if st != CompatOutdated || !strings.Contains(reason, "checksum differs") {
		t.Fatalf("mismatched exec SHA-256 = (%q, %q), want outdated + checksum differs", st, reason)
	}
}

func TestPrepareRemoteCheckSameArchCrossCompileReuseAndNoSource(t *testing.T) {
	dir := t.TempDir()
	localHub := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	localClient := filepath.Join(dir, "golemmus")
	if err := os.WriteFile(localHub, []byte("LOCAL-HUB-BYTES"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localExec, []byte("LOCAL-STATIC-EXEC"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localClient, []byte("LOCAL-CLIENT-BYTES"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantHubSHA, _ := FileSHA256(localHub)
	wantExecSHA, _ := FileSHA256(localExec)
	wantClientSHA, _ := FileSHA256(localClient)

	// 1. Same OS/arch hashes local binaries directly.
	sameProbe := &RemoteProbe{OS: "linux", GoArch: "amd64", BinDir: "/home/u/.local/bin"}
	prep, err := PrepareRemoteCheck(context.Background(), sameProbe, InstallOptions{
		LocalHubPath:      localHub,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalGOOS:         "linux",
		LocalGOARCH:       "amd64",
	})
	if err != nil {
		t.Fatalf("PrepareRemoteCheck same-arch: %v", err)
	}
	defer prep.Close()
	if prep.HubSHA256 != wantHubSHA || prep.ExecutorSHA256 != wantExecSHA || prep.ClientSHA256 != wantClientSHA || prep.SHA256Notice != "" {
		t.Fatalf("same-arch prepared = %+v", prep)
	}

	// 2. Cross OS/arch with custom cross-compile hooks hashes and reuses temp files without double-compiling.
	hubCompiles, execCompiles, clientCompiles := 0, 0, 0
	crossProbe := &RemoteProbe{
		OS:                "linux",
		GoArch:            "arm64",
		BinDir:            "/home/u/.local/bin",
		BinaryExists:      true,
		InstalledVersion:  "v0.12.5",
		InstalledCommit:   "abc1234",
		InstalledProtocol: 1,
		InstalledSHA256:   strings.Repeat("1", 64),
		ExecutorExists:    true,
		ExecutorVersion:   "v0.12.5 (abc1234)",
		ExecutorSHA256:    strings.Repeat("2", 64),
		ClientExists:      true,
		ClientVersion:     "v0.12.5 (abc1234)",
		ClientSHA256:      strings.Repeat("3", 64),
	}
	crossHubFn := func(_ context.Context, goos, goarch, outPath string) error {
		hubCompiles++
		if goos != "linux" || goarch != "arm64" {
			t.Fatalf("unexpected target %s/%s", goos, goarch)
		}
		return os.WriteFile(outPath, []byte("CROSS-HUB-ARM64"), 0o755)
	}
	crossExecFn := func(_ context.Context, goos, goarch, outPath string) error {
		execCompiles++
		return os.WriteFile(outPath, []byte("CROSS-EXEC-ARM64"), 0o755)
	}
	crossClientFn := func(_ context.Context, goos, goarch, outPath string) error {
		clientCompiles++
		return os.WriteFile(outPath, []byte("CROSS-CLIENT-ARM64"), 0o755)
	}
	prepCross, err := PrepareRemoteCheck(context.Background(), crossProbe, InstallOptions{
		LocalGOOS:              "darwin",
		LocalGOARCH:            "arm64",
		CrossCompileFn:         crossHubFn,
		CrossCompileExecutorFn: crossExecFn,
		CrossCompileClientFn:   crossClientFn,
	})
	if err != nil {
		t.Fatalf("PrepareRemoteCheck cross-compile: %v", err)
	}
	if hubCompiles != 1 || execCompiles != 1 || clientCompiles != 1 {
		t.Fatalf("expected 1 compile each during PrepareRemoteCheck, got hub=%d exec=%d client=%d", hubCompiles, execCompiles, clientCompiles)
	}

	// Matching remote SHA-256 -> CompatUpToDate (skip upload).
	matchingProbe := *crossProbe
	matchingProbe.InstalledSHA256 = prepCross.HubSHA256
	matchingProbe.ExecutorSHA256 = prepCross.ExecutorSHA256
	matchingProbe.ClientSHA256 = prepCross.ClientSHA256
	if st, _ := CheckCompatibilityWithSHA256(&matchingProbe, "v0.12.5", "abc1234", prepCross.HubSHA256); st != CompatUpToDate {
		t.Fatalf("cross-compiled matching hub status = %q, want %q", st, CompatUpToDate)
	}
	if st, _ := CheckClientCompatibilityWithSHA256(&matchingProbe, "v0.12.5 (abc1234)", prepCross.ClientSHA256); st != CompatUpToDate {
		t.Fatalf("cross-compiled matching client status = %q, want %q", st, CompatUpToDate)
	}

	// Mismatched remote SHA-256 -> InstallOrUpdateRemoteBinaries reuses prepared files (still 1 compile each!).
	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: "OS=linux\nARCH=aarch64\nBIN_DIR=/home/u/.local/bin\nBIN_EXISTS=1\nVER_JSON={\"version\":\"v0.12.5\",\"commit\":\"abc1234\",\"protocol\":1}\nEXEC_EXISTS=1\nEXEC_VER=v0.12.5 (abc1234)\nCLIENT_EXISTS=1\nCLIENT_VER=v0.12.5 (abc1234)\n"}, nil
			}
			return SSHResult{}, nil
		},
	}
	_, err = InstallOrUpdateRemoteBinaries(context.Background(), runner, Target{Host: "devbox"}, crossProbe, InstallOptions{
		LocalGOOS:              "darwin",
		LocalGOARCH:            "arm64",
		PreparedHubPath:        prepCross.HubPath,
		PreparedExecutorPath:   prepCross.ExecutorPath,
		PreparedClientPath:     prepCross.ClientPath,
		CrossCompileFn:         crossHubFn,
		CrossCompileExecutorFn: crossExecFn,
		CrossCompileClientFn:   crossClientFn,
	})
	if err != nil {
		t.Fatalf("InstallOrUpdateRemoteBinaries reusing prepared: %v", err)
	}
	if hubCompiles != 1 || execCompiles != 1 || clientCompiles != 1 {
		t.Fatalf("expected prepared binaries to be reused without double-compiling, got hub=%d exec=%d client=%d", hubCompiles, execCompiles, clientCompiles)
	}
	if string(runner.calls[0].stdin) != "CROSS-HUB-ARM64" || string(runner.calls[1].stdin) != "CROSS-EXEC-ARM64" || string(runner.calls[2].stdin) != "CROSS-CLIENT-ARM64" {
		t.Fatalf("unexpected uploaded payloads: hub=%q exec=%q client=%q", string(runner.calls[0].stdin), string(runner.calls[1].stdin), string(runner.calls[2].stdin))
	}

	hubTmpPath, execTmpPath, clientTmpPath := prepCross.HubPath, prepCross.ExecutorPath, prepCross.ClientPath
	if err := prepCross.Close(); err != nil {
		t.Fatalf("prepCross.Close(): %v", err)
	}
	if _, err := os.Stat(hubTmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp hub file %s to be deleted on Close", hubTmpPath)
	}
	if _, err := os.Stat(execTmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp exec file %s to be deleted on Close", execTmpPath)
	}
	if _, err := os.Stat(clientTmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp client file %s to be deleted on Close", clientTmpPath)
	}

	// 3. Cross OS/arch without local source or hooks returns clear notice.
	prepNoSrc, err := PrepareRemoteCheck(context.Background(), crossProbe, InstallOptions{
		LocalGOOS:   "darwin",
		LocalGOARCH: "arm64",
	})
	if err != nil {
		t.Fatalf("PrepareRemoteCheck no-source: %v", err)
	}
	defer prepNoSrc.Close()
	if prepNoSrc.HubSHA256 != "" || prepNoSrc.ExecutorSHA256 != "" {
		t.Fatalf("expected empty SHA256 without local source, got %+v", prepNoSrc)
	}
	if !strings.Contains(prepNoSrc.SHA256Notice, "cross-OS remote (linux/arm64)") || !strings.Contains(prepNoSrc.SHA256Notice, "version/commit only") {
		t.Fatalf("unexpected SHA256Notice: %q", prepNoSrc.SHA256Notice)
	}
}

func TestUploadRemoteBinaryAtomicVerifiesSHA256(t *testing.T) {
	localDir := t.TempDir()
	localBin := filepath.Join(localDir, "golemmus-hub")
	payload := []byte("EXACT-BINARY-PAYLOAD-FOR-SHA256-TEST")
	if err := os.WriteFile(localBin, payload, 0o755); err != nil {
		t.Fatal(err)
	}

	runLocalSh := func(corrupt bool) (string, error) {
		remoteBinDir := t.TempDir()
		runner := &fakeSSHRunner{
			runFn: func(call fakeSSHCall) (SSHResult, error) {
				if strings.Contains(call.script, "\n") {
					t.Errorf("upload script must be single-line: %q", call.script)
				}
				data := call.stdin
				if corrupt {
					data = append([]byte("CORRUPTED-"), data...)
				}
				cmd := exec.Command("sh", "-c", call.script)
				cmd.Stdin = bytes.NewReader(data)
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				err := cmd.Run()
				return SSHResult{Stdout: stdout.String(), Stderr: stderr.String()}, err
			},
		}
		err := uploadRemoteBinaryAtomic(context.Background(), runner, Target{Host: "devbox"}, remoteBinDir, "golemmus-hub", localBin, nil)
		return remoteBinDir, err
	}

	// 1. Clean transfer succeeds and installs atomically.
	okDir, err := runLocalSh(false)
	if err != nil {
		t.Fatalf("valid upload failed: %v", err)
	}
	installed, err := os.ReadFile(filepath.Join(okDir, "golemmus-hub"))
	if err != nil || !bytes.Equal(installed, payload) {
		t.Fatalf("installed binary = %q, err=%v", string(installed), err)
	}

	// 2. Corrupted transfer fails with checksum mismatch, leaves no target file, and cleans up temp file.
	badDir, err := runLocalSh(true)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("corrupted upload err = %v, want checksum mismatch", err)
	}
	entries, err := os.ReadDir(badDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected failed upload to leave remote dir clean (no target or .tmp files), found %d entries", len(entries))
	}
}

func TestRestartRemoteSystemdServiceIfActive(t *testing.T) {
	t.Run("restarts when service is active or enabled", func(t *testing.T) {
		runner := &fakeSSHRunner{
			runFn: func(call fakeSSHCall) (SSHResult, error) {
				if !strings.Contains(call.script, "systemctl --user restart golemmus-hub.service") {
					t.Errorf("unexpected script: %q", call.script)
				}
				return SSHResult{Stdout: "RESTARTED\n"}, nil
			},
		}
		restarted, err := RestartRemoteSystemdServiceIfActive(context.Background(), runner, Target{Host: "devbox"})
		if err != nil {
			t.Fatalf("RestartRemoteSystemdServiceIfActive: %v", err)
		}
		if !restarted {
			t.Fatal("expected restarted=true")
		}
	})

	t.Run("degrades cleanly on non-systemd host", func(t *testing.T) {
		runner := &fakeSSHRunner{
			runFn: func(call fakeSSHCall) (SSHResult, error) {
				return SSHResult{Stdout: "NO_SYSTEMD\n"}, nil
			},
		}
		restarted, err := RestartRemoteSystemdServiceIfActive(context.Background(), runner, Target{Host: "macbook"})
		if err != nil {
			t.Fatalf("unexpected error on non-systemd host: %v", err)
		}
		if restarted {
			t.Fatal("expected restarted=false on non-systemd host")
		}
	})

	t.Run("degrades cleanly when service is inactive and not enabled", func(t *testing.T) {
		runner := &fakeSSHRunner{
			runFn: func(call fakeSSHCall) (SSHResult, error) {
				return SSHResult{Stdout: "INACTIVE\n"}, nil
			},
		}
		restarted, err := RestartRemoteSystemdServiceIfActive(context.Background(), runner, Target{Host: "devbox"})
		if err != nil {
			t.Fatalf("unexpected error when inactive: %v", err)
		}
		if restarted {
			t.Fatal("expected restarted=false when inactive")
		}
	})

	t.Run("surfaces error when systemctl restart fails", func(t *testing.T) {
		runner := &fakeSSHRunner{
			runFn: func(call fakeSSHCall) (SSHResult, error) {
				return SSHResult{Stderr: "Job for golemmus-hub.service failed."}, errors.New("exit status 1")
			},
		}
		restarted, err := RestartRemoteSystemdServiceIfActive(context.Background(), runner, Target{Host: "devbox"})
		if err == nil || !strings.Contains(err.Error(), "restart remote golemmus-hub.service") {
			t.Fatalf("err = %v, want restart error", err)
		}
		if restarted {
			t.Fatal("expected restarted=false on error")
		}
	})
}

type inspectingSSHRunner struct {
	runFn func(target Target, script string, stdin io.Reader) (SSHResult, error)
}

func (r *inspectingSSHRunner) RunSSH(_ context.Context, target Target, script string, stdin io.Reader) (SSHResult, error) {
	return r.runFn(target, script, stdin)
}

func (r *inspectingSSHRunner) StartSSHStream(_ context.Context, _ Target, _ string) (io.ReadWriteCloser, error) {
	return nil, io.EOF
}

func TestUploadRemoteBinaryAtomicProgressLifecycle(t *testing.T) {
	t.Run("normal upload emits initial, verifying, and done without exposing *os.File", func(t *testing.T) {
		dir := t.TempDir()
		localBin := filepath.Join(dir, "golemmus-hub")
		payload := bytes.Repeat([]byte("A"), 128*1024)
		if err := os.WriteFile(localBin, payload, 0o755); err != nil {
			t.Fatal(err)
		}

		var gotEvents []UploadProgress
		var sawOSFile bool
		var uploaded bytes.Buffer
		runner := &inspectingSSHRunner{
			runFn: func(_ Target, _ string, stdin io.Reader) (SSHResult, error) {
				if _, ok := stdin.(*os.File); ok {
					sawOSFile = true
				}
				buf := make([]byte, 16*1024)
				for {
					n, err := stdin.Read(buf)
					if n > 0 {
						uploaded.Write(buf[:n])
					}
					if err == io.EOF {
						break
					}
					if err != nil {
						return SSHResult{}, err
					}
				}
				return SSHResult{}, nil
			},
		}

		err := uploadRemoteBinaryAtomic(context.Background(), runner, Target{Host: "devbox"}, "/home/a/.local/bin", "golemmus-hub", localBin, func(p UploadProgress) {
			gotEvents = append(gotEvents, p)
		})
		if err != nil {
			t.Fatalf("uploadRemoteBinaryAtomic: %v", err)
		}
		if sawOSFile {
			t.Fatal("stdin passed to RunSSH must not be *os.File when onProgress is set")
		}
		if !bytes.Equal(uploaded.Bytes(), payload) {
			t.Fatalf("uploaded %d bytes, want %d", uploaded.Len(), len(payload))
		}
		if len(gotEvents) < 3 {
			t.Fatalf("expected at least 3 events (initial, verifying, done), got %d: %+v", len(gotEvents), gotEvents)
		}
		first := gotEvents[0]
		if first.Binary != "golemmus-hub" || first.Sent != 0 || first.Total != int64(len(payload)) || first.Verifying || first.Done {
			t.Fatalf("unexpected initial event: %+v", first)
		}
		var sawVerifying bool
		var prevSent int64
		for _, ev := range gotEvents {
			if ev.Sent < prevSent {
				t.Fatalf("Sent decreased from %d to %d", prevSent, ev.Sent)
			}
			if ev.Sent > ev.Total {
				t.Fatalf("Sent %d exceeded Total %d", ev.Sent, ev.Total)
			}
			prevSent = ev.Sent
			if ev.Verifying {
				sawVerifying = true
			}
		}
		if !sawVerifying {
			t.Fatalf("expected Verifying event before Done, got %+v", gotEvents)
		}
		last := gotEvents[len(gotEvents)-1]
		if !last.Done || last.Sent != int64(len(payload)) || last.Total != int64(len(payload)) {
			t.Fatalf("unexpected final event: %+v", last)
		}
	})

	t.Run("nil callback passes *os.File directly", func(t *testing.T) {
		dir := t.TempDir()
		localBin := filepath.Join(dir, "golemmus-hub")
		if err := os.WriteFile(localBin, []byte("BIN"), 0o755); err != nil {
			t.Fatal(err)
		}
		var sawOSFile bool
		runner := &inspectingSSHRunner{
			runFn: func(_ Target, _ string, stdin io.Reader) (SSHResult, error) {
				_, sawOSFile = stdin.(*os.File)
				_, _ = io.Copy(io.Discard, stdin)
				return SSHResult{}, nil
			},
		}
		if err := uploadRemoteBinaryAtomic(context.Background(), runner, Target{Host: "devbox"}, "/home/a/.local/bin", "golemmus-hub", localBin, nil); err != nil {
			t.Fatalf("uploadRemoteBinaryAtomic(nil): %v", err)
		}
		if !sawOSFile {
			t.Fatal("expected *os.File stdin when onProgress is nil")
		}
	})

	t.Run("error path does not emit Done", func(t *testing.T) {
		dir := t.TempDir()
		localBin := filepath.Join(dir, "golemmus-hub")
		if err := os.WriteFile(localBin, []byte("PAYLOAD"), 0o755); err != nil {
			t.Fatal(err)
		}
		var gotEvents []UploadProgress
		runner := &inspectingSSHRunner{
			runFn: func(_ Target, _ string, stdin io.Reader) (SSHResult, error) {
				_, _ = io.Copy(io.Discard, stdin)
				return SSHResult{Stderr: "checksum mismatch"}, errors.New("exit status 1")
			},
		}
		err := uploadRemoteBinaryAtomic(context.Background(), runner, Target{Host: "devbox"}, "/home/a/.local/bin", "golemmus-hub", localBin, func(p UploadProgress) {
			gotEvents = append(gotEvents, p)
		})
		if err == nil {
			t.Fatal("expected error from failed upload")
		}
		for _, ev := range gotEvents {
			if ev.Done {
				t.Fatalf("must not emit Done on error, got %+v", gotEvents)
			}
		}
	})

	t.Run("zero-byte file completes safely", func(t *testing.T) {
		dir := t.TempDir()
		localBin := filepath.Join(dir, "empty-bin")
		if err := os.WriteFile(localBin, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		var gotEvents []UploadProgress
		runner := &inspectingSSHRunner{
			runFn: func(_ Target, _ string, stdin io.Reader) (SSHResult, error) {
				_, _ = io.Copy(io.Discard, stdin)
				return SSHResult{}, nil
			},
		}
		err := uploadRemoteBinaryAtomic(context.Background(), runner, Target{Host: "devbox"}, "/home/a/.local/bin", "empty-bin", localBin, func(p UploadProgress) {
			gotEvents = append(gotEvents, p)
		})
		if err != nil {
			t.Fatalf("zero-byte upload failed: %v", err)
		}
		if len(gotEvents) != 3 || !gotEvents[1].Verifying || !gotEvents[2].Done {
			t.Fatalf("unexpected events for zero-byte file: %+v", gotEvents)
		}
	})

	t.Run("throttling limits intermediate callbacks and emits after interval", func(t *testing.T) {
		data := bytes.Repeat([]byte("x"), 1024)
		var events []UploadProgress
		pr := &progressReader{
			r:        bytes.NewReader(data),
			binName:  "golemmus-hub",
			total:    int64(len(data)),
			start:    time.Now(),
			lastEmit: time.Now(),
			throttle: 15 * time.Millisecond,
			onProgress: func(p UploadProgress) {
				events = append(events, p)
			},
		}
		buf := make([]byte, 256)
		// Rapid reads within throttle window should be suppressed.
		if _, err := pr.Read(buf); err != nil {
			t.Fatal(err)
		}
		if _, err := pr.Read(buf); err != nil {
			t.Fatal(err)
		}
		if len(events) != 0 {
			t.Fatalf("expected 0 throttled events during rapid reads, got %d", len(events))
		}
		// After throttle window passes, next read emits progress.
		time.Sleep(20 * time.Millisecond)
		if _, err := pr.Read(buf); err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Sent != 768 || events[0].Verifying {
			t.Fatalf("expected 1 intermediate event at 768 bytes, got %+v", events)
		}
		// Drain to EOF -> must emit Verifying.
		if _, err := io.ReadAll(pr); err != nil {
			t.Fatal(err)
		}
		if len(events) != 2 || !events[1].Verifying || events[1].Sent != 1024 {
			t.Fatalf("expected Verifying event at EOF, got %+v", events)
		}
	})
}

func TestInstallOrUpdateRemoteBinariesThreadsUploadProgress(t *testing.T) {
	dir := t.TempDir()
	localHub := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	localClient := filepath.Join(dir, "golemmus")
	for _, p := range []string{localHub, localExec, localClient} {
		if err := os.WriteFile(p, []byte("BIN-DATA"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	verifiedOut := "OS=linux\nARCH=x86_64\nBIN_DIR=/home/a/.local/bin\nBIN_EXISTS=1\nVER_JSON={\"version\":\"v0.12.5\",\"commit\":\"abc1234\",\"protocol\":1}\nEXEC_EXISTS=1\nEXEC_VER=v0.12.5 (abc1234)\nCLIENT_EXISTS=1\nCLIENT_VER=v0.12.5 (abc1234)\n"
	runner := &fakeSSHRunner{
		runFn: func(call fakeSSHCall) (SSHResult, error) {
			if strings.Contains(call.script, "uname -s") {
				return SSHResult{Stdout: verifiedOut}, nil
			}
			return SSHResult{}, nil
		},
	}
	doneBins := make(map[string]bool)
	probe := &RemoteProbe{OS: "linux", Arch: "x86_64", GoArch: "amd64", BinDir: "/home/a/.local/bin"}
	_, err := InstallOrUpdateRemoteBinaries(context.Background(), runner, Target{Host: "devbox"}, probe, InstallOptions{
		LocalHubPath:      localHub,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalGOOS:         "linux",
		LocalGOARCH:       "amd64",
		UploadProgress: func(p UploadProgress) {
			if p.Done {
				doneBins[p.Binary] = true
			}
		},
	})
	if err != nil {
		t.Fatalf("InstallOrUpdateRemoteBinaries: %v", err)
	}
	for _, name := range []string{"golemmus-hub", "golemmus-executor", "golemmus"} {
		if !doneBins[name] {
			t.Fatalf("missing Done UploadProgress for %s (got %v)", name, doneBins)
		}
	}
}

func TestInstallOrUpdateRemoteBinariesPerBinarySkip(t *testing.T) {
	dir := t.TempDir()
	localHub := filepath.Join(dir, "golemmus-hub")
	localExec := filepath.Join(dir, "golemmus-executor")
	localClient := filepath.Join(dir, "golemmus")
	if err := os.WriteFile(localHub, []byte("HUB-DATA"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localExec, []byte("EXEC-DATA"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localClient, []byte("CLIENT-DATA"), 0o755); err != nil {
		t.Fatal(err)
	}

	verifiedOut := "OS=linux\nARCH=x86_64\nBIN_DIR=/home/a/.local/bin\nBIN_EXISTS=1\nVER_JSON={\"version\":\"v0.12.5\",\"commit\":\"abc1234\",\"protocol\":1}\nEXEC_EXISTS=1\nEXEC_VER=v0.12.5 (abc1234)\nCLIENT_EXISTS=1\nCLIENT_VER=v0.12.5 (abc1234)\n"
	probe := &RemoteProbe{OS: "linux", Arch: "x86_64", GoArch: "amd64", BinDir: "/home/a/.local/bin"}

	t.Run("partial skip skips hub and installs executor and client", func(t *testing.T) {
		runner := &fakeSSHRunner{
			runFn: func(call fakeSSHCall) (SSHResult, error) {
				if strings.Contains(call.script, "uname -s") {
					return SSHResult{Stdout: verifiedOut}, nil
				}
				return SSHResult{}, nil
			},
		}
		var stages []string
		after, err := InstallOrUpdateRemoteBinaries(context.Background(), runner, Target{Host: "devbox"}, probe, InstallOptions{
			LocalHubPath:      localHub,
			LocalExecutorPath: localExec,
			LocalClientPath:   localClient,
			LocalGOOS:         "linux",
			LocalGOARCH:       "amd64",
			SkipHub:           true,
			Progress: func(stage string) {
				stages = append(stages, stage)
			},
		})
		if err != nil {
			t.Fatalf("InstallOrUpdateRemoteBinaries: %v", err)
		}
		if after == nil || !after.BinaryExists {
			t.Fatalf("expected re-probed RemoteProbe, got %+v", after)
		}
		// 2 uploads (executor, client) + 1 re-probe = 3 SSH calls.
		if len(runner.calls) != 3 {
			t.Fatalf("expected 3 SSH calls (exec upload, client upload, re-probe), got %d", len(runner.calls))
		}
		if string(runner.calls[0].stdin) != "EXEC-DATA" || !strings.Contains(runner.calls[0].script, "golemmus-executor") {
			t.Fatalf("expected first upload to be golemmus-executor, got %+v", runner.calls[0])
		}
		if string(runner.calls[1].stdin) != "CLIENT-DATA" || !strings.Contains(runner.calls[1].script, "golemmus") {
			t.Fatalf("expected second upload to be golemmus, got %+v", runner.calls[1])
		}
		if len(stages) == 0 || stages[0] != "Skipping golemmus-hub..." {
			t.Fatalf("expected first stage 'Skipping golemmus-hub...', got %v", stages)
		}
	})

	t.Run("all three skipped short-circuits without SSH calls or re-probe", func(t *testing.T) {
		runner := &fakeSSHRunner{}
		var stages []string
		after, err := InstallOrUpdateRemoteBinaries(context.Background(), runner, Target{Host: "devbox"}, probe, InstallOptions{
			LocalHubPath:      localHub,
			LocalExecutorPath: localExec,
			LocalClientPath:   localClient,
			LocalGOOS:         "linux",
			LocalGOARCH:       "amd64",
			SkipHub:           true,
			SkipExecutor:      true,
			SkipClient:        true,
			Progress: func(stage string) {
				stages = append(stages, stage)
			},
		})
		if err != nil {
			t.Fatalf("all-skipped InstallOrUpdateRemoteBinaries: %v", err)
		}
		if after != probe {
			t.Fatalf("expected original probe pointer returned on all-skip, got %+v", after)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("expected 0 SSH calls when all binaries skipped, got %d", len(runner.calls))
		}
		wantStages := []string{"Skipping golemmus-hub...", "Skipping golemmus-executor...", "Skipping golemmus..."}
		if strings.Join(stages, "|") != strings.Join(wantStages, "|") {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
	})

	t.Run("PrepareRemoteCheck skips hashing and cross-compiling skipped binaries", func(t *testing.T) {
		// Same-arch skips hashing skipped binaries.
		prepSame, err := PrepareRemoteCheck(context.Background(), probe, InstallOptions{
			LocalHubPath:      localHub,
			LocalExecutorPath: localExec,
			LocalClientPath:   localClient,
			LocalGOOS:         "linux",
			LocalGOARCH:       "amd64",
			SkipHub:           true,
			SkipClient:        true,
		})
		if err != nil {
			t.Fatalf("PrepareRemoteCheck same-arch skip: %v", err)
		}
		defer prepSame.Close()
		if prepSame.HubSHA256 != "" || prepSame.HubPath != "" {
			t.Fatalf("expected hub to be skipped in PrepareRemoteCheck, got %+v", prepSame)
		}
		if prepSame.ExecutorSHA256 == "" || prepSame.ExecutorPath != localExec {
			t.Fatalf("expected executor to be hashed in PrepareRemoteCheck, got %+v", prepSame)
		}
		if prepSame.ClientSHA256 != "" || prepSame.ClientPath != "" {
			t.Fatalf("expected client to be skipped in PrepareRemoteCheck, got %+v", prepSame)
		}

		// Cross-arch skips cross-compiling skipped binaries.
		hubCompiles, execCompiles, clientCompiles := 0, 0, 0
		crossProbe := &RemoteProbe{OS: "linux", GoArch: "arm64", BinDir: "/home/a/.local/bin"}
		prepCross, err := PrepareRemoteCheck(context.Background(), crossProbe, InstallOptions{
			LocalGOOS:    "darwin",
			LocalGOARCH:  "arm64",
			SkipHub:      true,
			SkipExecutor: false,
			SkipClient:   true,
			CrossCompileFn: func(_ context.Context, _, _, outPath string) error {
				hubCompiles++
				return os.WriteFile(outPath, []byte("H"), 0o755)
			},
			CrossCompileExecutorFn: func(_ context.Context, _, _, outPath string) error {
				execCompiles++
				return os.WriteFile(outPath, []byte("E"), 0o755)
			},
			CrossCompileClientFn: func(_ context.Context, _, _, outPath string) error {
				clientCompiles++
				return os.WriteFile(outPath, []byte("C"), 0o755)
			},
		})
		if err != nil {
			t.Fatalf("PrepareRemoteCheck cross-arch skip: %v", err)
		}
		defer prepCross.Close()
		if hubCompiles != 0 || execCompiles != 1 || clientCompiles != 0 {
			t.Fatalf("expected only executor to compile, got hub=%d exec=%d client=%d", hubCompiles, execCompiles, clientCompiles)
		}
		if prepCross.HubSHA256 != "" || prepCross.ExecutorSHA256 == "" || prepCross.ClientSHA256 != "" {
			t.Fatalf("unexpected cross prepared digests: %+v", prepCross)
		}

		// Cross-arch with all 3 skipped produces no SHA256Notice even without local source.
		prepAllSkip, err := PrepareRemoteCheck(context.Background(), crossProbe, InstallOptions{
			LocalGOOS:    "darwin",
			LocalGOARCH:  "arm64",
			SkipHub:      true,
			SkipExecutor: true,
			SkipClient:   true,
		})
		if err != nil {
			t.Fatalf("PrepareRemoteCheck all-skip: %v", err)
		}
		defer prepAllSkip.Close()
		if prepAllSkip.SHA256Notice != "" {
			t.Fatalf("expected empty SHA256Notice when all binaries skipped, got %q", prepAllSkip.SHA256Notice)
		}
	})
}
