package remote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yookoala/golemmus/pkg/wire"
)

// ProviderCheckResult mirrors the JSON item returned by `golemmus-hub check-config`
// and `golemmus-hub test-provider`.
type ProviderCheckResult struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	OK           bool     `json:"ok"`
	ModelsCount  int      `json:"models_count"`
	SampleModels []string `json:"sample_models,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// ConfigCheckReport mirrors the JSON report returned by `golemmus-hub check-config`
// and `golemmus-hub test-provider`.
type ConfigCheckReport struct {
	Exists          bool                  `json:"exists"`
	Path            string                `json:"path"`
	DefaultProvider string                `json:"default_provider,omitempty"`
	Providers       []ProviderCheckResult `json:"providers"`
	Error           string                `json:"error,omitempty"`
}

// InstallOptions controls how InstallOrUpdateHubBinary acquires and uploads the
// remote golemmus-hub binary.
type InstallOptions struct {
	LocalHubPath   string
	LocalSourceDir string
	LocalVersion   string
	LocalGOOS      string
	LocalGOARCH    string
	CrossCompileFn func(ctx context.Context, goos, goarch, outPath string) error
	Progress       func(stage string)
}

func (o InstallOptions) emit(stage string) {
	if o.Progress != nil {
		o.Progress(stage)
	}
}

// InstallOrUpdateHubBinary installs or updates golemmus-hub into probe.BinDir
// (${XDG_USER_BIN:-$HOME/.local/bin}/golemmus-hub) using:
//  1. Direct atomic upload when local OS/arch matches remote and LocalHubPath exists.
//  2. Local cross-compile + atomic upload when local Go source is available.
//  3. Remote `go install` fallback when Go is installed on the remote host.
//
// It then re-probes the remote host to verify `version --json`.
func InstallOrUpdateHubBinary(ctx context.Context, runner SSHRunner, target Target, probe *RemoteProbe, opts InstallOptions) (*RemoteProbe, error) {
	if probe == nil {
		return nil, errors.New("remote probe is required")
	}
	if probe.BinDir == "" {
		return nil, errors.New("remote BinDir is empty")
	}
	localGOOS := opts.LocalGOOS
	if localGOOS == "" {
		localGOOS = runtime.GOOS
	}
	localGOARCH := opts.LocalGOARCH
	if localGOARCH == "" {
		localGOARCH = runtime.GOARCH
	}

	installed := false

	// 1. Same-arch direct upload fast path.
	if localGOOS == probe.OS && localGOARCH == probe.GoArch && opts.LocalHubPath != "" {
		if info, err := os.Stat(opts.LocalHubPath); err == nil && !info.IsDir() {
			opts.emit(fmt.Sprintf("Uploading local golemmus-hub (%s/%s) to %s...", probe.OS, probe.GoArch, probe.BinDir))
			if err := uploadHubBinaryAtomic(ctx, runner, target, probe.BinDir, opts.LocalHubPath); err != nil {
				return nil, err
			}
			installed = true
		}
	}

	// 2. Local cross-compile + upload path.
	if !installed && probe.OS != "" && probe.GoArch != "" && (opts.CrossCompileFn != nil || opts.LocalSourceDir != "") {
		opts.emit(fmt.Sprintf("Cross-compiling golemmus-hub for %s/%s...", probe.OS, probe.GoArch))
		tmpFile, err := os.CreateTemp("", "golemmus-hub-build-*")
		if err != nil {
			return nil, fmt.Errorf("create temp build file: %w", err)
		}
		tmpPath := tmpFile.Name()
		_ = tmpFile.Close()
		defer os.Remove(tmpPath)

		buildFn := opts.CrossCompileFn
		if buildFn == nil {
			buildFn = func(ctx context.Context, goos, goarch, outPath string) error {
				cmd := exec.CommandContext(ctx, "go", "build", "-o", outPath, "./cmd/golemmus-hub")
				cmd.Dir = opts.LocalSourceDir
				cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
				out, err := cmd.CombinedOutput()
				if err != nil {
					return fmt.Errorf("cross-compile failed: %w (%s)", err, strings.TrimSpace(string(out)))
				}
				return nil
			}
		}
		if err := buildFn(ctx, probe.OS, probe.GoArch, tmpPath); err == nil {
			opts.emit(fmt.Sprintf("Uploading cross-compiled golemmus-hub to %s...", probe.BinDir))
			if err := uploadHubBinaryAtomic(ctx, runner, target, probe.BinDir, tmpPath); err != nil {
				return nil, err
			}
			installed = true
		} else if probe.GoVersion == "" {
			return nil, err
		}
	}

	// 3. Remote `go install` fallback.
	if !installed && probe.GoVersion != "" {
		ver := strings.TrimSpace(opts.LocalVersion)
		if ver == "" || ver == "dev" || !strings.HasPrefix(ver, "v") {
			ver = "latest"
		} else if idx := strings.IndexByte(ver, ' '); idx > 0 {
			ver = ver[:idx]
		}
		pkgRef := "github.com/yookoala/golemmus/cmd/golemmus-hub@" + ver
		opts.emit(fmt.Sprintf("Installing %s remotely into %s...", pkgRef, probe.BinDir))
		script := fmt.Sprintf("mkdir -p -- %s && GOBIN=%s go install %s",
			ShellSingleQuote(probe.BinDir),
			ShellSingleQuote(probe.BinDir),
			ShellSingleQuote(pkgRef),
		)
		res, err := runner.RunSSH(ctx, target, script, nil)
		if err != nil {
			return nil, fmt.Errorf("remote go install failed: %w (stderr: %s)", err, strings.TrimSpace(res.Stderr))
		}
		installed = true
	}

	if !installed {
		return nil, fmt.Errorf("cannot install golemmus-hub for %s/%s: no matching local binary, local Go source, or remote Go toolchain available", probe.OS, probe.GoArch)
	}

	opts.emit("Verifying installed golemmus-hub...")
	return ProbeRemote(ctx, runner, target)
}

func uploadHubBinaryAtomic(ctx context.Context, runner SSHRunner, target Target, binDir, localPath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local binary %s: %w", localPath, err)
	}
	defer f.Close()

	dest := path.Join(binDir, "golemmus-hub")
	// $$ must expand in remote sh so concurrent uploads use distinct temp files.
	script := fmt.Sprintf(
		"set -e; mkdir -p -- %s; TMP=%s\".tmp.$$\"; cat > \"$TMP\"; chmod 0755 \"$TMP\"; mv -f \"$TMP\" %s",
		ShellSingleQuote(binDir),
		ShellSingleQuote(dest),
		ShellSingleQuote(dest),
	)
	res, err := runner.RunSSH(ctx, target, script, f)
	if err != nil {
		return fmt.Errorf("upload golemmus-hub to %s: %w (stderr: %s)", dest, err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// CheckRemoteConfig runs `golemmus-hub check-config --json` on the remote host.
func CheckRemoteConfig(ctx context.Context, runner SSHRunner, target Target, binPath string) (*ConfigCheckReport, error) {
	if strings.TrimSpace(binPath) == "" {
		binPath = "golemmus-hub"
	}
	script := fmt.Sprintf("%s check-config --json", ShellSingleQuote(binPath))
	res, err := runner.RunSSH(ctx, target, script, nil)
	if err != nil {
		return nil, fmt.Errorf("check remote config: %w (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	var report ConfigCheckReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &report); err != nil {
		return nil, fmt.Errorf("decode remote check-config output %q: %w", strings.TrimSpace(res.Stdout), err)
	}
	return &report, nil
}

// TestRemoteProvider pipes candidateYAML into `golemmus-hub test-provider --stdin --json`
// on the remote host so provider reachability is tested from the remote network.
func TestRemoteProvider(ctx context.Context, runner SSHRunner, target Target, binPath string, candidateYAML []byte) (*ConfigCheckReport, error) {
	if strings.TrimSpace(binPath) == "" {
		binPath = "golemmus-hub"
	}
	script := fmt.Sprintf("%s test-provider --stdin --json", ShellSingleQuote(binPath))
	res, err := runner.RunSSH(ctx, target, script, bytes.NewReader(candidateYAML))
	if err != nil {
		return nil, fmt.Errorf("test remote provider: %w (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	var report ConfigCheckReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &report); err != nil {
		return nil, fmt.Errorf("decode remote test-provider output %q: %w", strings.TrimSpace(res.Stdout), err)
	}
	return &report, nil
}

// ReadRemoteConfig reads the existing remote config.yaml so callers can merge
// new providers into it without losing existing providers or settings.
func ReadRemoteConfig(ctx context.Context, runner SSHRunner, target Target, configPath string) ([]byte, error) {
	if strings.TrimSpace(configPath) == "" {
		return nil, errors.New("remote config path must not be empty")
	}
	script := fmt.Sprintf("cat -- %s", ShellSingleQuote(configPath))
	res, err := runner.RunSSH(ctx, target, script, nil)
	if err != nil {
		return nil, fmt.Errorf("read remote config %s: %w (stderr: %s)", configPath, err, strings.TrimSpace(res.Stderr))
	}
	return []byte(res.Stdout), nil
}

// WriteRemoteConfig writes yamlBytes atomically to configPath on the remote host
// with 0700 parent directory permissions and 0600 file permissions.
func WriteRemoteConfig(ctx context.Context, runner SSHRunner, target Target, configPath string, yamlBytes []byte) error {
	if strings.TrimSpace(configPath) == "" {
		return errors.New("remote config path must not be empty")
	}
	dir := filepath.ToSlash(path.Dir(configPath))
	script := fmt.Sprintf(
		"set -e; mkdir -p -m 0700 -- %s; chmod 0700 %s; TMP=%s\".tmp.$$\"; umask 077; cat > \"$TMP\"; chmod 0600 \"$TMP\"; mv -f \"$TMP\" %s",
		ShellSingleQuote(dir),
		ShellSingleQuote(dir),
		ShellSingleQuote(configPath),
		ShellSingleQuote(configPath),
	)
	res, err := runner.RunSSH(ctx, target, script, bytes.NewReader(yamlBytes))
	if err != nil {
		return fmt.Errorf("write remote config %s: %w (stderr: %s)", configPath, err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// VerifyBridgePing verifies end-to-end connectivity by starting `golemmus-hub bridge`
// over SSH, sending a JSON-RPC ping frame, and expecting a pong response.
func VerifyBridgePing(ctx context.Context, runner SSHRunner, target Target, binPath string) error {
	if strings.TrimSpace(binPath) == "" {
		binPath = "golemmus-hub"
	}
	script := fmt.Sprintf("exec %s bridge", ShellSingleQuote(binPath))
	stream, err := runner.StartSSHStream(ctx, target, script)
	if err != nil {
		return fmt.Errorf("start remote bridge: %w", err)
	}
	defer stream.Close()

	if _, err := io.WriteString(stream, `{"id":"setup-ping","method":"ping"}`+"\n"); err != nil {
		return fmt.Errorf("write bridge ping: %w", err)
	}
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read bridge pong: %w", err)
	}
	var resp wire.Response
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		return fmt.Errorf("decode bridge pong %q: %w", line, err)
	}
	if resp.Error != "" {
		return fmt.Errorf("bridge ping error: %s", resp.Error)
	}
	return nil
}
