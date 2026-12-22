package podman

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
)

const (
	ContainerExecutorBinPath = "/run/golemmus/golemmus-executor"
	ContainerSocketPath      = "/tmp/golemmus-executor.sock"
)

// ContainerRunSpec describes the Podman container launch configuration for a
// Light Sandbox session.
type ContainerRunSpec struct {
	Name            string
	SessionKey      string
	Image           string
	ExecutorBinPath string
	WorkDir         string
	Mounts          []executor.MountSpec
	FuseAvailable   bool
	Env             map[string]string
	EnvFile         string
}

// BuildRunArgs builds the exact `podman run` CLI arguments for a Light Sandbox
// container (rootless 0:0 UID mapping, SELinux label=disable without :Z/:z
// mount relabeling, seccomp=unconfined, conditional /dev/fuse, and
// golemmus-executor daemon as PID 1).
func BuildRunArgs(spec ContainerRunSpec) []string {
	args := []string{"run", "-d", "--rm"}
	if spec.Name != "" {
		args = append(args, "--name", spec.Name)
	}
	args = append(args, "--label", "golemmus.sandbox=true")
	if spec.SessionKey != "" {
		args = append(args, "--label", "golemmus.session="+spec.SessionKey)
	}
	args = append(args,
		"--user", "0:0",
		"--security-opt", "label=disable",
		"--security-opt", "seccomp=unconfined",
	)
	if spec.FuseAvailable {
		args = append(args, "--device", "/dev/fuse")
	}
	if spec.ExecutorBinPath != "" {
		args = append(args, "-v", spec.ExecutorBinPath+":"+ContainerExecutorBinPath+":ro")
	}
	for _, m := range deduplicateMounts(spec.Mounts) {
		vol := m.Path + ":" + m.Path
		if m.ReadOnly {
			vol += ":ro"
		}
		args = append(args, "-v", vol)
	}
	if spec.WorkDir != "" {
		args = append(args, "-w", spec.WorkDir)
	}
	if spec.EnvFile != "" {
		args = append(args, "--env-file", spec.EnvFile)
	}
	args = append(args,
		"--entrypoint", ContainerExecutorBinPath,
		spec.Image,
		"daemon",
		"--socket", ContainerSocketPath,
		"--idle-timeout", "0",
	)
	return args
}

func deduplicateMounts(mounts []executor.MountSpec) []executor.MountSpec {
	if len(mounts) == 0 {
		return nil
	}
	result := make([]executor.MountSpec, 0, len(mounts))
	indexByPath := make(map[string]int, len(mounts))
	for _, m := range mounts {
		cleaned := strings.TrimSpace(m.Path)
		if cleaned == "" {
			continue
		}
		cleaned = filepath.Clean(cleaned)
		if idx, exists := indexByPath[cleaned]; exists {
			if m.ReadOnly {
				result[idx].ReadOnly = true
			}
			continue
		}
		indexByPath[cleaned] = len(result)
		result = append(result, executor.MountSpec{Path: cleaned, ReadOnly: m.ReadOnly})
	}
	return result
}

// Runner abstracts local Podman CLI operations so LightSandboxExecutor can be
// tested deterministically without requiring rootless container privileges.
type Runner interface {
	HostArch(ctx context.Context) (unameArch, goArch string, err error)
	EnsureExecutorBinary(ctx context.Context, goArch, expectedVersion string, onLine func(string)) (string, error)
	ImageExists(ctx context.Context, imageRef string) (bool, error)
	PullImage(ctx context.Context, imageRef string, onLine func(string)) error
	BuildContainerfile(ctx context.Context, containerfilePath, imageTag string, onLine func(string)) error
	RunContainer(ctx context.Context, spec ContainerRunSpec, onLine func(string)) (string, error)
	IsContainerRunning(ctx context.Context, containerID string) (bool, error)
	RemoveContainer(ctx context.Context, containerID string) error
	StartExecStream(ctx context.Context, containerID string, cmd []string) (io.ReadWriteCloser, error)
}

type ExecRunner struct{}

func NewExecRunner() Runner { return ExecRunner{} }

func (ExecRunner) HostArch(_ context.Context) (string, string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64", "amd64", nil
	case "arm64":
		return "aarch64", "arm64", nil
	case "riscv64":
		return "riscv64", "riscv64", nil
	default:
		return runtime.GOARCH, runtime.GOARCH, nil
	}
}

func (ExecRunner) EnsureExecutorBinary(ctx context.Context, goArch, expectedVersion string, onLine func(string)) (string, error) {
	return EnsureHostExecutorBinary(ctx, goArch, expectedVersion, onLine)
}

func (ExecRunner) ImageExists(ctx context.Context, imageRef string) (bool, error) {
	if strings.TrimSpace(imageRef) == "" {
		return false, nil
	}
	err := exec.CommandContext(ctx, "podman", "image", "exists", imageRef).Run()
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("podman image exists %s: %w", imageRef, err)
}

func (ExecRunner) PullImage(ctx context.Context, imageRef string, onLine func(string)) error {
	return runStreamingPodman(ctx, []string{"pull", imageRef}, onLine, "podman pull")
}

func (ExecRunner) BuildContainerfile(ctx context.Context, containerfilePath, imageTag string, onLine func(string)) error {
	contextDir := filepath.Dir(containerfilePath)
	return runStreamingPodman(ctx, []string{"build", "-f", containerfilePath, "-t", imageTag, contextDir}, onLine, "podman build")
}

// WriteTempEnvFile validates env and writes sorted KEY=VALUE lines to a
// 0600 temporary file suitable for `podman run --env-file`. The caller is
// responsible for removing the returned file path.
func WriteTempEnvFile(env map[string]string) (string, error) {
	keys := make([]string, 0, len(env))
	for k, v := range env {
		if k == "" {
			return "", errors.New("environment variable key must not be empty")
		}
		if strings.ContainsAny(k, "=\n\r\x00") {
			return "", fmt.Errorf("invalid environment variable key %q: must not contain '=', newline, carriage return, or NUL", k)
		}
		if strings.ContainsAny(v, "\n\r\x00") {
			return "", fmt.Errorf("invalid environment variable value for %q: must not contain newline, carriage return, or NUL", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tmp, err := os.CreateTemp("", "golemmus-sandbox-env-*.env")
	if err != nil {
		return "", fmt.Errorf("create temp env file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func(err error) (string, error) {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		return cleanup(fmt.Errorf("chmod temp env file: %w", err))
	}
	var buf strings.Builder
	for _, k := range keys {
		buf.WriteString(k)
		buf.WriteByte('=')
		buf.WriteString(env[k])
		buf.WriteByte('\n')
	}
	if _, err := tmp.WriteString(buf.String()); err != nil {
		return cleanup(fmt.Errorf("write temp env file: %w", err))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp env file: %w", err)
	}
	return tmpPath, nil
}

func (ExecRunner) RunContainer(ctx context.Context, spec ContainerRunSpec, onLine func(string)) (string, error) {
	if spec.SessionKey != "" {
		_ = exec.CommandContext(ctx, "podman", "rm", "-f", "--filter", "label=golemmus.session="+spec.SessionKey).Run()
	}
	if len(spec.Env) > 0 && spec.EnvFile == "" {
		envFile, err := WriteTempEnvFile(spec.Env)
		if err != nil {
			return "", fmt.Errorf("prepare sandbox env file: %w", err)
		}
		defer os.Remove(envFile)
		spec.EnvFile = envFile
	}
	cmd := exec.CommandContext(ctx, "podman", BuildRunArgs(spec)...)
	var stdout bytes.Buffer
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("open podman run stderr: %w", err)
	}
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start podman run: %w", err)
	}
	var tail []string
	_ = StreamProgressLines(stderrPipe, func(line string) {
		tail = appendTail(tail, line, 25)
		if onLine != nil {
			onLine(line)
		}
	})
	if err := cmd.Wait(); err != nil {
		detail := strings.TrimSpace(strings.Join(tail, "\n"))
		if detail != "" {
			return "", fmt.Errorf("podman run failed: %w: %s", err, detail)
		}
		return "", fmt.Errorf("podman run failed: %w", err)
	}
	var containerID string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			containerID = trimmed
		}
	}
	if containerID == "" {
		return "", errors.New("podman run returned empty container ID")
	}
	return containerID, nil
}

func (ExecRunner) IsContainerRunning(ctx context.Context, containerID string) (bool, error) {
	if strings.TrimSpace(containerID) == "" {
		return false, nil
	}
	out, err := exec.CommandContext(ctx, "podman", "inspect", "--format", "{{.State.Running}}", containerID).Output()
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (ExecRunner) RemoveContainer(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return nil
	}
	out, err := exec.CommandContext(ctx, "podman", "rm", "-f", "-i", containerID).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm %s: %w: %s", containerID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (ExecRunner) StartExecStream(ctx context.Context, containerID string, cmdArgs []string) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(containerID) == "" {
		return nil, errors.New("sandbox container ID is empty")
	}
	args := append([]string{"exec", "-i", containerID}, cmdArgs...)
	command := exec.Command("podman", args...)
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open podman exec stdin: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open podman exec stdout: %w", err)
	}
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start podman exec stream: %w", err)
	}
	return &execStream{stdin: stdin, stdout: stdout, command: command}, nil
}

type execStream struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	command *exec.Cmd
	once    sync.Once
	err     error
}

func (s *execStream) Read(data []byte) (int, error)  { return s.stdout.Read(data) }
func (s *execStream) Write(data []byte) (int, error) { return s.stdin.Write(data) }

func (s *execStream) Close() error {
	s.once.Do(func() {
		_ = s.stdin.Close()
		_ = s.stdout.Close()
		if s.command.Process != nil {
			_ = s.command.Process.Kill()
		}
		s.err = s.command.Wait()
		var exitErr *exec.ExitError
		if errors.As(s.err, &exitErr) && exitErr.ExitCode() == -1 {
			s.err = nil
		}
	})
	return s.err
}

func runStreamingPodman(ctx context.Context, args []string, onLine func(string), label string) error {
	cmd := exec.CommandContext(ctx, "podman", args...)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("start %s: %w", label, err)
	}
	var tail []string
	scanDone := make(chan error, 1)
	go func() {
		scanDone <- StreamProgressLines(pr, func(line string) {
			tail = appendTail(tail, line, 25)
			if onLine != nil {
				onLine(line)
			}
		})
	}()
	waitErr := cmd.Wait()
	_ = pw.Close()
	_ = <-scanDone
	_ = pr.Close()
	if waitErr != nil {
		detail := strings.TrimSpace(strings.Join(tail, "\n"))
		if detail != "" {
			return fmt.Errorf("%s failed: %w: %s", label, waitErr, detail)
		}
		return fmt.Errorf("%s failed: %w", label, waitErr)
	}
	return nil
}

func appendTail(lines []string, line string, limit int) []string {
	lines = append(lines, line)
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}

// StreamProgressLines reads from r, splitting on both '\r' and '\n' so Podman
// carriage-return progress updates and newline-delimited warnings stream live.
func StreamProgressLines(r io.Reader, onLine func(string)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	scanner.Split(splitCROrLF)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if onLine != nil {
			onLine(line)
		}
	}
	return scanner.Err()
}

func splitCROrLF(data []byte, atEOF bool) (advance int, token []byte, err error) {
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// IsWarningLine reports whether a Podman output line represents a warning that
// should be retained in initiation/restart summaries.
func IsWarningLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	return strings.HasPrefix(lower, "warn") ||
		strings.Contains(lower, "level=warn") ||
		strings.Contains(lower, "warning:")
}

// EnsureHostExecutorBinary returns the path to a static Linux golemmus-executor
// binary for goArch matching expectedVersion, reusing the cached binary under
// ~/.local/share/golemmus/bin when current or building from local source.
func EnsureHostExecutorBinary(ctx context.Context, goArch, expectedVersion string, onLine func(string)) (string, error) {
	if strings.TrimSpace(goArch) == "" {
		goArch = runtime.GOARCH
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for executor binary cache: %w", err)
	}
	cacheDir := filepath.Join(home, ".local", "share", "golemmus", "bin")
	cachePath := filepath.Join(cacheDir, "golemmus-executor-linux-"+goArch)

	if runtime.GOOS == "linux" && goArch == runtime.GOARCH {
		var candidates []string
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), "golemmus-executor"))
		}
		if pathBin, err := exec.LookPath("golemmus-executor"); err == nil {
			candidates = append(candidates, pathBin)
		}
		for _, candidate := range candidates {
			if binaryMatchesVersion(ctx, candidate, expectedVersion) && isStaticBinary(candidate) {
				if filepath.Clean(candidate) == filepath.Clean(cachePath) {
					return cachePath, nil
				}
				candHash, candErr := fileSHA256(candidate)
				cacheHash, cacheErr := fileSHA256(cachePath)
				if candErr == nil && cacheErr == nil && candHash == cacheHash {
					return cachePath, nil
				}
				if err := copyExecutableAtomically(candidate, cachePath); err == nil {
					return cachePath, nil
				}
			}
		}
	}

	if binaryMatchesVersion(ctx, cachePath, expectedVersion) {
		return cachePath, nil
	}

	sourceDir := ssh.NewExecRunner().FindLocalSourceDir()
	if sourceDir == "" {
		return "", fmt.Errorf("no matching static golemmus-executor binary found (expected %q for linux/%s) and no local golemmus source directory is available; run 'golemmus hub update <target>' from your client or install a matching static golemmus-executor binary alongside golemmus-hub", expectedVersion, goArch)
	}
	if onLine != nil {
		onLine("Building static golemmus-executor binary...")
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("create executor cache directory: %w", err)
	}
	tmpFile, err := os.CreateTemp(cacheDir, "golemmus-executor-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary executor binary: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	buildArgs := []string{"build", "-o", tmpPath, "./cmd/golemmus-executor"}
	if ldflags := ssh.ExecutorVersionLdflags(expectedVersion); ldflags != "" {
		buildArgs = []string{"build", "-ldflags", ldflags, "-o", tmpPath, "./cmd/golemmus-executor"}
	}
	cmd := exec.CommandContext(ctx, "go", buildArgs...)
	cmd.Dir = sourceDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goArch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build static golemmus-executor: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return "", fmt.Errorf("chmod executor binary: %w", err)
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		return "", fmt.Errorf("install executor binary into cache: %w", err)
	}
	return cachePath, nil
}

func binaryMatchesVersion(ctx context.Context, binPath, expectedVersion string) bool {
	info, err := os.Stat(binPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	out, err := exec.CommandContext(ctx, binPath, "version").Output()
	if err != nil {
		return false
	}
	got := strings.TrimSpace(string(out))
	if got == "" {
		return false
	}
	if strings.TrimSpace(expectedVersion) == "" {
		return true
	}
	return got == strings.TrimSpace(expectedVersion)
}

func isStaticBinary(binPath string) bool {
	// Reject dynamic ELF binaries with a PT_INTERP segment when copying from PATH
	// so minimal musl/UBI-micro images can always exec the bind-mounted binary.
	data, err := os.ReadFile(binPath)
	if err != nil || len(data) < 4 {
		return false
	}
	return !bytes.Contains(data, []byte("/ld-linux"))
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyExecutableAtomically(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "golemmus-executor-copy-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dst)
}
