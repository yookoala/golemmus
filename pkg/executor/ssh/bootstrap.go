package ssh

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/yookoala/golemmus/pkg/executor"
)

const (
	RequiredGoVersion     = "1.26.3"
	DefaultPackagePath    = "github.com/yookoala/golemmus"
	RemoteExecutorBinPath = ".local/share/golemmus/bin/golemmus-executor"
)

const remoteProbeCommand = `export PATH="$PATH:/usr/local/go/bin:$HOME/go/bin:$HOME/.local/bin"; uname -s; uname -m; "$HOME/.local/share/golemmus/bin/golemmus-executor" version 2>/dev/null || echo ""; go version 2>/dev/null || echo ""`

type Target struct {
	Host     string
	User     string
	KeyFile  string
	Nickname string
}

func (t Target) Validate() error {
	if strings.TrimSpace(t.Host) == "" {
		return errors.New("SSH host is required")
	}
	if strings.HasPrefix(t.Host, "-") {
		return errors.New("SSH host must not start with '-'")
	}
	if strings.HasPrefix(t.User, "-") {
		return errors.New("SSH user must not start with '-'")
	}
	return nil
}

func (t Target) SSHArgs(remoteCommand string) []string {
	args := []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=~/.local/share/golemmus/ssh-%C",
		"-o", "ControlPersist=60s",
	}
	if t.User != "" {
		args = append(args, "-l", t.User)
	}
	if t.KeyFile != "" {
		args = append(args, "-i", t.KeyFile)
	}
	return append(args, "--", t.Host, remoteCommand)
}

type PlatformInfo struct {
	OS               string
	Arch             string
	GoArch           string
	InstalledVersion string
	GoVersion        string
}

type Runner interface {
	RunSSH(ctx context.Context, target Target, remoteCommand string, stdin io.Reader) (stdout, stderr string, err error)
	StartSSHStream(ctx context.Context, target Target, remoteCommand string) (io.ReadWriteCloser, error)
	LocalGoVersion(ctx context.Context) (string, error)
	LocalCrossBuild(ctx context.Context, goOS, goArch, version, sourceDir string) ([]byte, error)
	FindLocalSourceDir() string
}

type ProgressFunc func(stage string)

type ExecRunner struct{}

func NewExecRunner() Runner { return ExecRunner{} }

func (ExecRunner) RunSSH(ctx context.Context, target Target, remoteCommand string, stdin io.Reader) (string, string, error) {
	if err := target.Validate(); err != nil {
		return "", "", err
	}
	command := exec.CommandContext(ctx, "ssh", target.SSHArgs(remoteCommand)...)
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	return stdout.String(), stderr.String(), err
}

func (ExecRunner) StartSSHStream(ctx context.Context, target Target, remoteCommand string) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := target.Validate(); err != nil {
		return nil, err
	}
	command := exec.Command("ssh", target.SSHArgs(remoteCommand)...)
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open SSH stdin: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open SSH stdout: %w", err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start SSH stream: %w", err)
	}
	return &sshStream{stdin: stdin, stdout: stdout, command: command}, nil
}

func (ExecRunner) LocalGoVersion(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "go", "version").CombinedOutput()
	if err != nil {
		return string(output), err
	}
	return strings.TrimSpace(string(output)), nil
}

func (ExecRunner) LocalCrossBuild(ctx context.Context, goOS, goArch, version, sourceDir string) ([]byte, error) {
	file, err := os.CreateTemp("", "golemmus-executor-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary executor path: %w", err)
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("close temporary executor file: %w", err)
	}
	defer os.Remove(path)
	args := []string{"build", "-o", path, "./cmd/golemmus-executor"}
	if ldflags := ExecutorVersionLdflags(version); ldflags != "" {
		args = []string{"build", "-ldflags", ldflags, "-o", path, "./cmd/golemmus-executor"}
	}
	command := exec.CommandContext(ctx, "go", args...)
	command.Dir = sourceDir
	command.Env = append(os.Environ(), "GOOS="+goOS, "GOARCH="+goArch, "CGO_ENABLED=0")
	if output, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("cross-compile executor: %w: %s", err, strings.TrimSpace(string(output)))
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cross-compiled executor: %w", err)
	}
	return binary, nil
}

func (ExecRunner) FindLocalSourceDir() string {
	candidates := []string{}
	if workingDirectory, err := os.Getwd(); err == nil {
		candidates = append(candidates, workingDirectory)
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		candidates = append(candidates, filepath.Dir(file))
	}
	if executable, err := os.Executable(); err == nil {
		directory := filepath.Dir(executable)
		candidates = append(candidates, directory, filepath.Join(directory, "golemmus"))
	}
	seen := make(map[string]struct{})
	for _, candidate := range candidates {
		for directory := candidate; directory != filepath.Dir(directory); directory = filepath.Dir(directory) {
			if _, ok := seen[directory]; ok {
				continue
			}
			seen[directory] = struct{}{}
			contents, err := os.ReadFile(filepath.Join(directory, "go.mod"))
			if err == nil {
				for _, line := range strings.Split(string(contents), "\n") {
					fields := strings.Fields(line)
					if len(fields) == 2 && fields[0] == "module" && fields[1] == DefaultPackagePath {
						return directory
					}
				}
			}
		}
	}
	return ""
}

type sshStream struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	command *exec.Cmd
	once    sync.Once
	err     error
}

func (s *sshStream) Read(data []byte) (int, error)  { return s.stdout.Read(data) }
func (s *sshStream) Write(data []byte) (int, error) { return s.stdin.Write(data) }

func (s *sshStream) Close() error {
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

func EnsureRemoteExecutor(ctx context.Context, runner Runner, target Target, expectedVersion string, progress ProgressFunc) (PlatformInfo, error) {
	if runner == nil {
		return PlatformInfo{}, errors.New("SSH runner is required")
	}
	if err := target.Validate(); err != nil {
		return PlatformInfo{}, err
	}
	if progress != nil {
		progress("Inspecting remote host...")
	}
	stdout, stderr, err := runner.RunSSH(ctx, target, posixShellCommand(remoteProbeCommand), nil)
	if err != nil {
		return PlatformInfo{}, fmt.Errorf("probe remote executor on %s: %w: %s", target.Host, err, strings.TrimSpace(stderr))
	}
	lines := strings.Split(stdout, "\n")
	if len(lines) < 2 {
		return PlatformInfo{}, fmt.Errorf("probe remote executor on %s returned incomplete uname output", target.Host)
	}
	platform := PlatformInfo{OS: strings.TrimSpace(lines[0]), Arch: strings.TrimSpace(lines[1])}
	if len(lines) > 2 {
		versionLine := strings.TrimSpace(lines[2])
		if strings.HasPrefix(versionLine, "go version ") {
			platform.GoVersion = versionLine
		} else {
			platform.InstalledVersion = versionLine
		}
	}
	if len(lines) > 3 && strings.TrimSpace(lines[3]) != "" {
		platform.GoVersion = strings.TrimSpace(lines[3])
	}
	if platform.OS != "Linux" {
		return PlatformInfo{}, fmt.Errorf("remote executor supports Linux only; host %q reports %q", target.Host, platform.OS)
	}
	var supported bool
	platform.GoArch, supported = goArchFor(platform.Arch)
	if !supported {
		return PlatformInfo{}, fmt.Errorf("remote executor does not support Linux architecture %q", platform.Arch)
	}
	if expectedVersion != "" && platform.InstalledVersion == expectedVersion {
		return platform, nil
	}

	sourceDir := runner.FindLocalSourceDir()
	if goVersionCompatible(platform.GoVersion) {
		if progress != nil {
			progress("Building executor on remote host...")
		}
		if sourceDir != "" {
			archiveReader, archiveWriter := io.Pipe()
			archiveResult := make(chan error, 1)
			go func() {
				archiveErr := streamSourceTree(ctx, sourceDir, archiveWriter)
				_ = archiveWriter.CloseWithError(archiveErr)
				archiveResult <- archiveErr
			}()
			command := remoteSourceBuildCommand(expectedVersion)
			_, remoteErr, err := runner.RunSSH(ctx, target, command, archiveReader)
			_ = archiveReader.Close()
			archiveErr := <-archiveResult
			if archiveErr != nil && !errors.Is(archiveErr, io.ErrClosedPipe) {
				return PlatformInfo{}, fmt.Errorf("archive local golemmus source: %w", archiveErr)
			}
			if err != nil {
				return PlatformInfo{}, fmt.Errorf("build remote executor from local source: %w: %s", err, strings.TrimSpace(remoteErr))
			}
			if archiveErr != nil {
				return PlatformInfo{}, fmt.Errorf("stream local golemmus source: %w", archiveErr)
			}
		} else {
			version := goInstallVersion(expectedVersion)
			packageVersion := DefaultPackagePath + "/cmd/golemmus-executor@" + version
			command := posixShellCommand(fmt.Sprintf(`export PATH="$PATH:/usr/local/go/bin:$HOME/go/bin:$HOME/.local/bin"; mkdir -p "$HOME/.local/share/golemmus/bin" && GOBIN="$HOME/.local/share/golemmus/bin" go install %s`, shellDoubleQuote(packageVersion)))
			_, remoteErr, err := runner.RunSSH(ctx, target, command, nil)
			if err != nil {
				return PlatformInfo{}, fmt.Errorf("install remote executor with go install: %w: %s", err, strings.TrimSpace(remoteErr))
			}
		}
		return platform, nil
	}

	localGo, localGoErr := runner.LocalGoVersion(ctx)
	if localGoErr == nil && goVersionCompatible(localGo) && sourceDir != "" {
		if progress != nil {
			progress("Cross-compiling executor locally...")
		}
		binary, err := runner.LocalCrossBuild(ctx, "linux", platform.GoArch, expectedVersion, sourceDir)
		if err != nil {
			return PlatformInfo{}, fmt.Errorf("cross-compile remote executor for linux/%s: %w", platform.GoArch, err)
		}
		if progress != nil {
			progress("Uploading executor to remote host...")
		}
		command := posixShellCommand(fmt.Sprintf(`set -eu; mkdir -p "$HOME/.local/share/golemmus/bin"; tmp="$HOME/%s.tmp.$$"; cat > "$tmp"; chmod 0755 "$tmp"; mv -f "$tmp" "$HOME/%s"`, RemoteExecutorBinPath, RemoteExecutorBinPath))
		_, remoteErr, err := runner.RunSSH(ctx, target, command, bytes.NewReader(binary))
		if err != nil {
			return PlatformInfo{}, fmt.Errorf("upload cross-compiled remote executor: %w: %s", err, strings.TrimSpace(remoteErr))
		}
		return platform, nil
	}
	return PlatformInfo{}, fmt.Errorf("cannot install remote executor: neither remote nor local environment has compatible Go toolchain and golemmus source (required Go %s)", RequiredGoVersion)
}

func NewBridgeDialer(runner Runner, target Target) executor.StreamDialer {
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		if runner == nil {
			return nil, errors.New("SSH runner is required")
		}
		if err := target.Validate(); err != nil {
			return nil, err
		}
		return runner.StartSSHStream(ctx, target, `sh -lc 'exec "$HOME/.local/share/golemmus/bin/golemmus-executor" bridge'`)
	}
}

func goArchFor(arch string) (string, bool) {
	switch arch {
	case "x86_64", "amd64":
		return "amd64", true
	case "aarch64", "arm64":
		return "arm64", true
	case "riscv64":
		return "riscv64", true
	default:
		return "", false
	}
}

var goVersionPattern = regexp.MustCompile(`\bgo([0-9]+)\.([0-9]+)(?:\.([0-9]+))?`)
var goModuleVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

func goInstallVersion(expectedVersion string) string {
	version := strings.TrimSpace(expectedVersion)
	if index := strings.Index(version, " ("); index >= 0 {
		version = version[:index]
	}
	if version == "latest" || goModuleVersionPattern.MatchString(version) {
		return version
	}
	return "latest"
}

func goVersionCompatible(output string) bool {
	version := goVersionPattern.FindStringSubmatch(output)
	if len(version) != 4 {
		return false
	}
	actual := [3]int{}
	for i := 0; i < 2; i++ {
		value, err := strconv.Atoi(version[i+1])
		if err != nil {
			return false
		}
		actual[i] = value
	}
	if version[3] != "" {
		value, err := strconv.Atoi(version[3])
		if err != nil {
			return false
		}
		actual[2] = value
	}
	required := [3]int{1, 26, 3}
	for i := range actual {
		if actual[i] != required[i] {
			return actual[i] > required[i]
		}
	}
	return true
}

// ExecutorVersionLdflags builds the Go -ldflags argument for embedding version
// metadata into golemmus-executor. Each -X argument is single-quoted so values
// containing spaces (such as "<tag> (<commit>)") are parsed cleanly by go tool link.
func ExecutorVersionLdflags(version string) string {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" {
		return ""
	}
	if strings.HasSuffix(trimmed, ")") {
		if idx := strings.LastIndex(trimmed, " ("); idx > 0 {
			tag := strings.TrimSpace(trimmed[:idx])
			commit := strings.TrimSpace(trimmed[idx+2 : len(trimmed)-1])
			if tag != "" && commit != "" {
				return fmt.Sprintf("-X 'main.versionTag=%s' -X 'main.commitHash=%s'", sanitizeLdflagValue(tag), sanitizeLdflagValue(commit))
			}
		}
	}
	return fmt.Sprintf("-X 'main.commitHash=%s'", sanitizeLdflagValue(trimmed))
}

func sanitizeLdflagValue(value string) string {
	return strings.ReplaceAll(value, "'", "")
}

func remoteSourceBuildCommand(version string) string {
	ldflags := ""
	if raw := ExecutorVersionLdflags(version); raw != "" {
		// Convert single-quoted -X values to double-quoted ones so the outer
		// sh -c '...' wrapper stays free of nested single quotes.
		remoteFlags := strings.ReplaceAll(strings.ReplaceAll(raw, `"`, ""), "'", `"`)
		ldflags = " -ldflags=" + shellDoubleQuote(remoteFlags)
	}
	script := `set -eu; export PATH="$PATH:/usr/local/go/bin:$HOME/go/bin:$HOME/.local/bin"; mkdir -p "$HOME/.local/share/golemmus/bin"; build_dir="$(mktemp -d "$HOME/.local/share/golemmus/build.XXXXXX")"; trap "rm -rf \"\$build_dir\"" EXIT; tar -xzf - -C "$build_dir"; cd "$build_dir"; CGO_ENABLED=0 go build` + ldflags + ` -o "$HOME/.local/share/golemmus/bin/golemmus-executor" ./cmd/golemmus-executor; chmod 0755 "$HOME/.local/share/golemmus/bin/golemmus-executor"`
	return posixShellCommand(script)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func shellDoubleQuote(value string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\"+"`").Replace(value)
	return `"` + escaped + `"`
}

func posixShellCommand(script string) string {
	return "sh -c " + shellQuote(script)
}

func streamSourceTree(ctx context.Context, sourceDir string, destination io.Writer) error {
	gz := gzip.NewWriter(destination)
	tarWriter := tar.NewWriter(gz)
	err := filepath.WalkDir(sourceDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "bin", ".opencode", ".superpowers", ".vscode":
				return filepath.SkipDir
			}
		}
		relative, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		if relative == "golemmus" && !entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relative)
		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tarWriter, file)
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		_ = tarWriter.Close()
		_ = gz.Close()
		return err
	}
	if err := tarWriter.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return nil
}
