package remote

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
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
	"time"

	"github.com/yookoala/golemmus/pkg/wire"
)

// UploadProgress reports byte-level progress for a single remote binary upload.
type UploadProgress struct {
	Binary    string
	Sent      int64
	Total     int64
	Elapsed   time.Duration
	Verifying bool // true once all bytes have been piped and remote is verifying SHA-256 + mv
	Done      bool // true once remote upload and verification succeeded
}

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

// InstallOptions controls how InstallOrUpdateHubBinary and
// InstallOrUpdateRemoteBinaries acquire and upload the remote binaries.
type InstallOptions struct {
	LocalHubPath           string
	LocalExecutorPath      string
	LocalClientPath        string
	PreparedHubPath        string
	PreparedExecutorPath   string
	PreparedClientPath     string
	LocalSourceDir         string
	LocalVersion           string
	LocalCommit            string
	LocalGOOS              string
	LocalGOARCH            string
	CrossCompileFn         func(ctx context.Context, goos, goarch, outPath string) error
	CrossCompileExecutorFn func(ctx context.Context, goos, goarch, outPath string) error
	CrossCompileClientFn   func(ctx context.Context, goos, goarch, outPath string) error
	SkipHub                bool
	SkipExecutor           bool
	SkipClient             bool
	Progress               func(stage string)
	UploadProgress         func(UploadProgress)
}

// PreparedBinaries holds expected SHA-256 digests and any temporary binaries
// cross-compiled during pre-check so that a subsequent install/update can
// upload those exact files without compiling twice.
type PreparedBinaries struct {
	HubPath        string
	HubSHA256      string
	ExecutorPath   string
	ExecutorSHA256 string
	ClientPath     string
	ClientSHA256   string
	SHA256Notice   string
	tempFiles      []string
}

// Close deletes any temporary files created during PrepareRemoteCheck.
func (p *PreparedBinaries) Close() error {
	if p == nil {
		return nil
	}
	var errs []error
	for _, f := range p.tempFiles {
		if f != "" {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	p.tempFiles = nil
	return errors.Join(errs...)
}

// PrepareRemoteCheck resolves expected SHA-256 digests for golemmus-hub and
// golemmus-executor against probe:
//   - Same OS/arch: hashes LocalHubPath and (if static) LocalExecutorPath directly.
//   - Cross OS/arch with local source (or custom cross-compile hooks):
//     cross-compiles with -trimpath, CGO_ENABLED=0, and matching -ldflags into
//     temporary files, hashes them, and retains those paths so
//     InstallOrUpdateRemoteBinaries can upload them without double-compiling.
//   - Cross OS/arch without local source: skips SHA-256 comparison, falls back
//     to version+commit matching, and populates SHA256Notice.
//
// Callers must invoke Close() on the returned PreparedBinaries when done.
func PrepareRemoteCheck(ctx context.Context, probe *RemoteProbe, opts InstallOptions) (*PreparedBinaries, error) {
	prepared := &PreparedBinaries{}
	if probe == nil {
		return prepared, nil
	}
	localGOOS := opts.LocalGOOS
	if localGOOS == "" {
		localGOOS = runtime.GOOS
	}
	localGOARCH := opts.LocalGOARCH
	if localGOARCH == "" {
		localGOARCH = runtime.GOARCH
	}

	samePlatform := localGOOS == probe.OS && localGOARCH == probe.GoArch
	if samePlatform {
		if !opts.SkipHub && opts.LocalHubPath != "" {
			if info, err := os.Stat(opts.LocalHubPath); err == nil && !info.IsDir() {
				if sum, err := FileSHA256(opts.LocalHubPath); err == nil {
					prepared.HubPath = opts.LocalHubPath
					prepared.HubSHA256 = sum
				}
			}
		}
		if !opts.SkipExecutor && opts.LocalExecutorPath != "" {
			if info, err := os.Stat(opts.LocalExecutorPath); err == nil && !info.IsDir() && isStaticBinaryFile(opts.LocalExecutorPath) {
				if sum, err := FileSHA256(opts.LocalExecutorPath); err == nil {
					prepared.ExecutorPath = opts.LocalExecutorPath
					prepared.ExecutorSHA256 = sum
				}
			}
		}
		if !opts.SkipClient && opts.LocalClientPath != "" {
			if info, err := os.Stat(opts.LocalClientPath); err == nil && !info.IsDir() {
				if sum, err := FileSHA256(opts.LocalClientPath); err == nil {
					prepared.ClientPath = opts.LocalClientPath
					prepared.ClientSHA256 = sum
				}
			}
		}
		return prepared, nil
	}

	if opts.SkipHub && opts.SkipExecutor && opts.SkipClient {
		return prepared, nil
	}

	canCrossHub := !opts.SkipHub && probe.OS != "" && probe.GoArch != "" && (opts.CrossCompileFn != nil || opts.LocalSourceDir != "")
	canCrossExec := !opts.SkipExecutor && probe.OS != "" && probe.GoArch != "" && (opts.CrossCompileExecutorFn != nil || opts.LocalSourceDir != "")
	canCrossClient := !opts.SkipClient && probe.OS != "" && probe.GoArch != "" && (opts.CrossCompileClientFn != nil || opts.LocalSourceDir != "")
	if !canCrossHub && !canCrossExec && !canCrossClient {
		platform := strings.Trim(probe.OS+"/"+probe.GoArch, "/")
		if platform == "" {
			platform = "unknown"
		}
		prepared.SHA256Notice = fmt.Sprintf("cross-OS remote (%s) without local source: verified by version/commit only (SHA-256 binary check unavailable)", platform)
		return prepared, nil
	}

	buildAndHash := func(binName, pkgPath string, customFn func(ctx context.Context, goos, goarch, outPath string) error) (string, string, error) {
		opts.emit(fmt.Sprintf("Cross-compiling %s for %s/%s...", binName, probe.OS, probe.GoArch))
		tmpFile, err := os.CreateTemp("", binName+"-prep-*")
		if err != nil {
			return "", "", fmt.Errorf("create temp build file: %w", err)
		}
		tmpPath := tmpFile.Name()
		_ = tmpFile.Close()

		buildFn := customFn
		if buildFn == nil {
			buildFn = defaultCrossCompileFn(opts.LocalSourceDir, binName, pkgPath, opts.LocalVersion, opts.LocalCommit)
		}
		if err := buildFn(ctx, probe.OS, probe.GoArch, tmpPath); err != nil {
			_ = os.Remove(tmpPath)
			return "", "", err
		}
		sum, err := FileSHA256(tmpPath)
		if err != nil {
			_ = os.Remove(tmpPath)
			return "", "", fmt.Errorf("hash cross-compiled %s: %w", binName, err)
		}
		prepared.tempFiles = append(prepared.tempFiles, tmpPath)
		return tmpPath, sum, nil
	}

	if canCrossHub {
		p, sum, err := buildAndHash("golemmus-hub", "./cmd/golemmus-hub", opts.CrossCompileFn)
		if err != nil {
			if probe.GoVersion == "" {
				_ = prepared.Close()
				return nil, err
			}
			prepared.SHA256Notice = fmt.Sprintf("cross-compile for %s/%s failed (%v): verified by version/commit only", probe.OS, probe.GoArch, err)
		} else {
			prepared.HubPath = p
			prepared.HubSHA256 = sum
		}
	}

	if canCrossExec {
		p, sum, err := buildAndHash("golemmus-executor", "./cmd/golemmus-executor", opts.CrossCompileExecutorFn)
		if err != nil {
			if probe.GoVersion == "" {
				_ = prepared.Close()
				return nil, err
			}
			if prepared.SHA256Notice == "" {
				prepared.SHA256Notice = fmt.Sprintf("cross-compile for %s/%s failed (%v): verified by version/commit only", probe.OS, probe.GoArch, err)
			}
		} else {
			prepared.ExecutorPath = p
			prepared.ExecutorSHA256 = sum
		}
	}

	if canCrossClient {
		p, sum, err := buildAndHash("golemmus", "./cmd/golemmus", opts.CrossCompileClientFn)
		if err != nil {
			if probe.GoVersion == "" {
				_ = prepared.Close()
				return nil, err
			}
			if prepared.SHA256Notice == "" {
				prepared.SHA256Notice = fmt.Sprintf("cross-compile for %s/%s failed (%v): verified by version/commit only", probe.OS, probe.GoArch, err)
			}
		} else {
			prepared.ClientPath = p
			prepared.ClientSHA256 = sum
		}
	}

	return prepared, nil
}

func defaultCrossCompileFn(sourceDir, binName, pkgPath, localVersion, localCommit string) func(ctx context.Context, goos, goarch, outPath string) error {
	ldflags := buildVersionLdflags(localVersion, localCommit)
	return func(ctx context.Context, goos, goarch, outPath string) error {
		args := []string{"build", "-trimpath"}
		if ldflags != "" {
			args = append(args, "-ldflags", ldflags)
		}
		args = append(args, "-o", outPath, pkgPath)
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = sourceDir
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("cross-compile %s failed: %w (%s)", binName, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

// RemoteDaemonShutdownReport mirrors the JSON report returned by
// `golemmus-hub shutdown --json`.
type RemoteDaemonShutdownReport struct {
	Running      bool   `json:"running"`
	Busy         bool   `json:"busy,omitempty"`
	BusySessions int    `json:"busy_sessions,omitempty"`
	Shutdown     bool   `json:"shutdown"`
	Message      string `json:"message,omitempty"`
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
	if err := installOneRemoteBinary(ctx, runner, target, probe, opts, "golemmus-hub", "./cmd/golemmus-hub", opts.PreparedHubPath, opts.LocalHubPath, opts.CrossCompileFn, false); err != nil {
		return nil, err
	}
	opts.emit("Verifying installed golemmus-hub...")
	return ProbeRemote(ctx, runner, target)
}

// InstallOrUpdateRemoteBinaries installs or updates golemmus-hub, a static
// golemmus-executor, and the golemmus client binary into probe.BinDir (honoring
// SkipHub, SkipExecutor, and SkipClient), then re-probes the remote host to
// verify installed versions unless all three binaries were skipped.
func InstallOrUpdateRemoteBinaries(ctx context.Context, runner SSHRunner, target Target, probe *RemoteProbe, opts InstallOptions) (*RemoteProbe, error) {
	if opts.SkipHub {
		opts.emit("Skipping golemmus-hub...")
	} else if err := installOneRemoteBinary(ctx, runner, target, probe, opts, "golemmus-hub", "./cmd/golemmus-hub", opts.PreparedHubPath, opts.LocalHubPath, opts.CrossCompileFn, false); err != nil {
		return nil, err
	}
	if opts.SkipExecutor {
		opts.emit("Skipping golemmus-executor...")
	} else if err := installOneRemoteBinary(ctx, runner, target, probe, opts, "golemmus-executor", "./cmd/golemmus-executor", opts.PreparedExecutorPath, opts.LocalExecutorPath, opts.CrossCompileExecutorFn, true); err != nil {
		return nil, err
	}
	if opts.SkipClient {
		opts.emit("Skipping golemmus...")
	} else if err := installOneRemoteBinary(ctx, runner, target, probe, opts, "golemmus", "./cmd/golemmus", opts.PreparedClientPath, opts.LocalClientPath, opts.CrossCompileClientFn, false); err != nil {
		return nil, err
	}
	if opts.SkipHub && opts.SkipExecutor && opts.SkipClient {
		return probe, nil
	}
	opts.emit("Verifying installed golemmus, golemmus-hub, and golemmus-executor...")
	return ProbeRemote(ctx, runner, target)
}

func installOneRemoteBinary(
	ctx context.Context,
	runner SSHRunner,
	target Target,
	probe *RemoteProbe,
	opts InstallOptions,
	binName string,
	pkgPath string,
	preparedPath string,
	localBinPath string,
	crossCompileFn func(ctx context.Context, goos, goarch, outPath string) error,
	requireStatic bool,
) error {
	if probe == nil {
		return errors.New("remote probe is required")
	}
	if probe.BinDir == "" {
		return errors.New("remote BinDir is empty")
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

	// 0. Prepared binary fast path (e.g. already cross-compiled during PrepareRemoteCheck).
	if preparedPath != "" {
		if info, err := os.Stat(preparedPath); err == nil && !info.IsDir() {
			if !requireStatic || isStaticBinaryFile(preparedPath) {
				opts.emit(fmt.Sprintf("Uploading %s (%s/%s) to %s...", binName, probe.OS, probe.GoArch, probe.BinDir))
				if err := uploadRemoteBinaryAtomic(ctx, runner, target, probe.BinDir, binName, preparedPath, opts.UploadProgress); err != nil {
					return err
				}
				installed = true
			}
		}
	}

	// 1. Same-arch direct upload fast path.
	if !installed && localGOOS == probe.OS && localGOARCH == probe.GoArch && localBinPath != "" {
		if info, err := os.Stat(localBinPath); err == nil && !info.IsDir() {
			if !requireStatic || isStaticBinaryFile(localBinPath) {
				opts.emit(fmt.Sprintf("Uploading local %s (%s/%s) to %s...", binName, probe.OS, probe.GoArch, probe.BinDir))
				if err := uploadRemoteBinaryAtomic(ctx, runner, target, probe.BinDir, binName, localBinPath, opts.UploadProgress); err != nil {
					return err
				}
				installed = true
			}
		}
	}

	// 2. Local cross-compile + upload path.
	if !installed && probe.OS != "" && probe.GoArch != "" && (crossCompileFn != nil || opts.LocalSourceDir != "") {
		opts.emit(fmt.Sprintf("Cross-compiling %s for %s/%s...", binName, probe.OS, probe.GoArch))
		tmpFile, err := os.CreateTemp("", binName+"-build-*")
		if err != nil {
			return fmt.Errorf("create temp build file: %w", err)
		}
		tmpPath := tmpFile.Name()
		_ = tmpFile.Close()
		defer os.Remove(tmpPath)

		buildFn := crossCompileFn
		if buildFn == nil {
			buildFn = defaultCrossCompileFn(opts.LocalSourceDir, binName, pkgPath, opts.LocalVersion, opts.LocalCommit)
		}
		if err := buildFn(ctx, probe.OS, probe.GoArch, tmpPath); err == nil {
			opts.emit(fmt.Sprintf("Uploading cross-compiled %s to %s...", binName, probe.BinDir))
			if err := uploadRemoteBinaryAtomic(ctx, runner, target, probe.BinDir, binName, tmpPath, opts.UploadProgress); err != nil {
				return err
			}
			installed = true
		} else if probe.GoVersion == "" {
			return err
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
		pkgRef := "github.com/yookoala/golemmus/cmd/" + binName + "@" + ver
		opts.emit(fmt.Sprintf("Installing %s remotely into %s...", pkgRef, probe.BinDir))
		var script string
		if requireStatic {
			script = fmt.Sprintf("mkdir -p -- %s && CGO_ENABLED=0 GOBIN=%s go install %s",
				ShellSingleQuote(probe.BinDir),
				ShellSingleQuote(probe.BinDir),
				ShellSingleQuote(pkgRef),
			)
		} else {
			script = fmt.Sprintf("mkdir -p -- %s && GOBIN=%s go install %s",
				ShellSingleQuote(probe.BinDir),
				ShellSingleQuote(probe.BinDir),
				ShellSingleQuote(pkgRef),
			)
		}
		res, err := runner.RunSSH(ctx, target, script, nil)
		if err != nil {
			return fmt.Errorf("remote go install %s failed: %w (stderr: %s)", binName, err, strings.TrimSpace(res.Stderr))
		}
		installed = true
	}

	if !installed {
		return fmt.Errorf("cannot install %s for %s/%s: no matching local binary, local Go source, or remote Go toolchain available", binName, probe.OS, probe.GoArch)
	}
	return nil
}

func buildVersionLdflags(version, commit string) string {
	ver := strings.TrimSpace(version)
	comm := strings.TrimSpace(commit)
	if idx := strings.IndexByte(ver, ' '); idx > 0 {
		if comm == "" {
			comm = extractVersionCommit(ver)
		}
		ver = strings.TrimSpace(ver[:idx])
	}
	if ver == "dev" {
		ver = ""
	}
	var parts []string
	if ver != "" {
		parts = append(parts, "-X main.versionTag="+ver)
	}
	if comm != "" {
		parts = append(parts, "-X main.commitHash="+comm)
	}
	return strings.Join(parts, " ")
}

func isStaticBinaryFile(binPath string) bool {
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		for _, prog := range f.Progs {
			if prog.Type == elf.PT_INTERP {
				return false
			}
		}
		return true
	}
	data, err := os.ReadFile(binPath)
	if err != nil || len(data) < 4 {
		return false
	}
	// Reject Mach-O binaries or dynamic linker references.
	if bytes.HasPrefix(data, []byte{0xcf, 0xfa, 0xed, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xed, 0xfa, 0xcf}) {
		return false
	}
	return !bytes.Contains(data, []byte("/ld-linux")) && !bytes.Contains(data, []byte("/ld-musl"))
}

const uploadProgressThrottle = 50 * time.Millisecond

// progressReader wraps an io.Reader (intentionally NOT implementing *os.File)
// so os/exec streams chunks through Go and invokes onProgress with throttled
// byte counts plus a Verifying notification at EOF.
type progressReader struct {
	r          io.Reader
	binName    string
	total      int64
	sent       int64
	start      time.Time
	lastEmit   time.Time
	throttle   time.Duration
	onProgress func(UploadProgress)
	verifying  bool
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.sent += int64(n)
	}
	sent := pr.sent
	if pr.total > 0 && sent > pr.total {
		sent = pr.total
	}
	if err == io.EOF {
		if !pr.verifying {
			pr.verifying = true
			pr.onProgress(UploadProgress{
				Binary:    pr.binName,
				Sent:      sent,
				Total:     pr.total,
				Elapsed:   time.Since(pr.start),
				Verifying: true,
			})
		}
		return n, err
	}
	if n > 0 {
		now := time.Now()
		if now.Sub(pr.lastEmit) >= pr.throttle {
			pr.lastEmit = now
			pr.onProgress(UploadProgress{
				Binary:  pr.binName,
				Sent:    sent,
				Total:   pr.total,
				Elapsed: now.Sub(pr.start),
			})
		}
	}
	return n, err
}

func uploadRemoteBinaryAtomic(ctx context.Context, runner SSHRunner, target Target, binDir, binName, localPath string, onProgress func(UploadProgress)) error {
	expectedSHA256, err := FileSHA256(localPath)
	if err != nil {
		return fmt.Errorf("checksum local binary %s: %w", localPath, err)
	}
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local binary %s: %w", localPath, err)
	}
	defer f.Close()

	var stdin io.Reader = f
	var total int64
	var start time.Time
	if onProgress != nil {
		if info, statErr := f.Stat(); statErr == nil {
			total = info.Size()
		}
		start = time.Now()
		onProgress(UploadProgress{
			Binary: binName,
			Sent:   0,
			Total:  total,
		})
		stdin = &progressReader{
			r:          f,
			binName:    binName,
			total:      total,
			start:      start,
			lastEmit:   start,
			throttle:   uploadProgressThrottle,
			onProgress: onProgress,
		}
	}

	dest := path.Join(binDir, binName)
	// $$ must expand in remote sh so concurrent uploads use distinct temp files.
	// Verify the remote temp file SHA-256 (when sha256sum or shasum is available)
	// before chmod + atomic mv -f; remove "$TMP" and fail on mismatch.
	script := fmt.Sprintf(
		`set -e; mkdir -p -- %s; TMP=%s".tmp.$$"; cat > "$TMP"; WANT=%s; GOT=""; if command -v sha256sum >/dev/null 2>&1; then GOT=$(sha256sum "$TMP" 2>/dev/null | { read -r h _ && printf '%%s' "$h"; }); elif command -v shasum >/dev/null 2>&1; then GOT=$(shasum -a 256 "$TMP" 2>/dev/null | { read -r h _ && printf '%%s' "$h"; }); fi; if [ -n "$GOT" ] && [ "$GOT" != "$WANT" ]; then rm -f "$TMP"; printf 'checksum mismatch for %%s: remote %%s != expected %%s\n' %s "$GOT" "$WANT" >&2; exit 1; fi; chmod 0755 "$TMP"; mv -f "$TMP" %s`,
		ShellSingleQuote(binDir),
		ShellSingleQuote(dest),
		ShellSingleQuote(expectedSHA256),
		ShellSingleQuote(binName),
		ShellSingleQuote(dest),
	)
	res, err := runner.RunSSH(ctx, target, script, stdin)
	if err != nil {
		return fmt.Errorf("upload %s to %s: %w (stderr: %s)", binName, dest, err, strings.TrimSpace(res.Stderr))
	}
	if onProgress != nil {
		onProgress(UploadProgress{
			Binary:  binName,
			Sent:    total,
			Total:   total,
			Elapsed: time.Since(start),
			Done:    true,
		})
	}
	return nil
}

// ShutdownRemoteDaemon runs `golemmus-hub shutdown --json` (with `--if-idle`
// unless force is true) on the remote host so the next connection launches the
// newly installed binary.
func ShutdownRemoteDaemon(ctx context.Context, runner SSHRunner, target Target, binPath string, force bool) (*RemoteDaemonShutdownReport, error) {
	if strings.TrimSpace(binPath) == "" {
		binPath = "golemmus-hub"
	}
	args := "shutdown --json"
	if !force {
		args = "shutdown --if-idle --json"
	}
	script := fmt.Sprintf("%s %s", ShellSingleQuote(binPath), args)
	res, err := runner.RunSSH(ctx, target, script, nil)
	if err != nil {
		return nil, fmt.Errorf("shutdown remote daemon: %w (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	var report RemoteDaemonShutdownReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &report); err != nil {
		return nil, fmt.Errorf("decode remote shutdown output %q: %w", strings.TrimSpace(res.Stdout), err)
	}
	return &report, nil
}

// RestartRemoteSystemdServiceIfActive checks whether golemmus-hub.service is
// active or enabled under systemd --user on the remote host; if so, it runs
// `systemctl --user restart golemmus-hub.service` so a persistent service
// immediately comes back up on the newly installed binary.
//
// Callers should only invoke this after ShutdownRemoteDaemon confirms the
// daemon was idle (or --force was passed) and shut down cleanly. On
// non-systemd hosts (e.g. macOS or containers without a user systemd bus) or
// hosts without golemmus-hub.service active/enabled, it degrades cleanly and
// returns (false, nil).
func RestartRemoteSystemdServiceIfActive(ctx context.Context, runner SSHRunner, target Target) (bool, error) {
	const script = `if ! command -v systemctl >/dev/null 2>&1; then printf 'NO_SYSTEMD\n'; exit 0; fi; if systemctl --user is-active --quiet golemmus-hub.service 2>/dev/null || systemctl --user is-enabled --quiet golemmus-hub.service 2>/dev/null; then systemctl --user restart golemmus-hub.service && printf 'RESTARTED\n'; else printf 'INACTIVE\n'; fi`
	res, err := runner.RunSSH(ctx, target, script, nil)
	if err != nil {
		return false, fmt.Errorf("restart remote golemmus-hub.service: %w (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	return strings.TrimSpace(res.Stdout) == "RESTARTED", nil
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
