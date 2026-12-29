package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub/remote"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

const (
	sshBridgeRemoteCmd = `sh -lc 'BIN="${XDG_USER_BIN:-$HOME/.local/bin}/golemmus-hub"; if [ -x "$BIN" ]; then exec "$BIN" bridge; fi; exec golemmus-hub bridge'`
	sshStderrCapBytes  = 4096
	sshCloseWait       = 2 * time.Second
)

type sshHubTarget struct {
	PresetName string
	Host       string
	User       string
	Port       int
	KeyFile    string
	Dir        string
}

func validateSSHField(label, value string, required bool) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if required {
			return fmt.Errorf("SSH %s must not be empty", label)
		}
		return nil
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("SSH %s %q must not start with '-'", label, trimmed)
	}
	if strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return fmt.Errorf("SSH %s %q must not contain whitespace or control characters", label, trimmed)
	}
	return nil
}

func validateSSHHubTarget(target sshHubTarget) error {
	if err := validateSSHField("host", target.Host, true); err != nil {
		return err
	}
	if err := validateSSHField("user", target.User, false); err != nil {
		return err
	}
	if target.KeyFile != "" {
		trimmed := strings.TrimSpace(target.KeyFile)
		if strings.HasPrefix(trimmed, "-") {
			return fmt.Errorf("SSH key_file %q must not start with '-'", trimmed)
		}
		if strings.ContainsAny(trimmed, "\r\n\x00") {
			return fmt.Errorf("SSH key_file %q contains invalid control characters", trimmed)
		}
	}
	if target.Port < 0 || target.Port > 65535 {
		return fmt.Errorf("SSH port %d out of valid range (1-65535)", target.Port)
	}
	return nil
}

// parseSSHHubURI parses ssh://[user@]host[:port][/path] (supporting
// /~/rel/path -> ~/rel/path and /abs/path).
func parseSSHHubURI(raw string) (sshHubTarget, bool, error) {
	if !strings.HasPrefix(raw, "ssh://") {
		return sshHubTarget{}, false, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return sshHubTarget{}, true, fmt.Errorf("parse SSH hub URI %q: %w", raw, err)
	}
	host := u.Hostname()
	if host == "" {
		return sshHubTarget{}, true, fmt.Errorf("SSH hub URI %q is missing a host", raw)
	}
	var user string
	if u.User != nil {
		user = u.User.Username()
	}
	var port int
	if rawPort := u.Port(); rawPort != "" {
		parsedPort, convErr := strconv.Atoi(rawPort)
		if convErr != nil || parsedPort < 1 || parsedPort > 65535 {
			return sshHubTarget{}, true, fmt.Errorf("SSH hub URI %q has invalid port %q", raw, rawPort)
		}
		port = parsedPort
	}
	dir := ""
	switch {
	case u.Path == "/~":
		dir = "~"
	case strings.HasPrefix(u.Path, "/~/"):
		dir = "~/" + strings.TrimPrefix(u.Path, "/~/")
	case u.Path != "" && u.Path != "/":
		dir = u.Path
	}
	target := sshHubTarget{
		Host: host,
		User: user,
		Port: port,
		Dir:  dir,
	}
	return target, true, nil
}

// resolveHubTarget resolves --hub <rawHub> in order:
//  1. Named preset in cfg.Hub.Remotes[rawHub]
//  2. ssh://[user@]host[:port][/path] URI
//  3. Local Unix socket path or host:port TCP address
func resolveHubTarget(rawHub, flagDir string, cfg *config.Config) (sshTarget *sshHubTarget, localAddr string, resolvedDir string, err error) {
	rawHub = strings.TrimSpace(rawHub)
	flagDir = strings.TrimSpace(flagDir)
	if rawHub == "" {
		return nil, "", flagDir, nil
	}
	if cfg != nil && cfg.Hub.Remotes != nil {
		if preset, ok := cfg.Hub.Remotes[rawHub]; ok {
			t := sshHubTarget{
				PresetName: rawHub,
				Host:       strings.TrimSpace(preset.Host),
				User:       strings.TrimSpace(preset.User),
				Port:       preset.Port,
				KeyFile:    strings.TrimSpace(preset.KeyFile),
				Dir:        flagDir,
			}
			if err := validateSSHHubTarget(t); err != nil {
				return nil, "", "", err
			}
			return &t, "", t.Dir, nil
		}
	}
	if parsed, isSSH, parseErr := parseSSHHubURI(rawHub); isSSH {
		if parseErr != nil {
			return nil, "", "", parseErr
		}
		if flagDir != "" {
			parsed.Dir = flagDir
		}
		if err := validateSSHHubTarget(parsed); err != nil {
			return nil, "", "", err
		}
		return &parsed, "", parsed.Dir, nil
	}
	return nil, rawHub, flagDir, nil
}

func buildSSHBridgeArgs(target sshHubTarget) []string {
	args := []string{
		"-T",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		"-o", "ExitOnForwardFailure=yes",
	}
	if target.User != "" {
		args = append(args, "-l", target.User)
	}
	if target.Port > 0 {
		args = append(args, "-p", strconv.Itoa(target.Port))
	}
	if target.KeyFile != "" {
		args = append(args, "-i", target.KeyFile)
	}
	args = append(args, "--", target.Host, sshBridgeRemoteCmd)
	return args
}

// buildSSHReconnectBridgeArgs constructs non-interactive SSH bridge arguments
// for background auto-reconnect so reconnect attempts never block on password
// or host-key prompts or write to raw-mode os.Stderr.
func buildSSHReconnectBridgeArgs(target sshHubTarget) []string {
	args := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		"-o", "ExitOnForwardFailure=yes",
	}
	if target.User != "" {
		args = append(args, "-l", target.User)
	}
	if target.Port > 0 {
		args = append(args, "-p", strconv.Itoa(target.Port))
	}
	if target.KeyFile != "" {
		args = append(args, "-i", target.KeyFile)
	}
	args = append(args, "--", target.Host, sshBridgeRemoteCmd)
	return args
}

// switchableStderrWriter forwards SSH stderr directly to interactive os.Stderr
// during pre-TUI connection setup (so host-key prompts, passphrases, and 2FA
// work cleanly), then switches to a bounded buffer once Ping() succeeds so SSH
// warnings never corrupt the raw-mode TUI.
type switchableStderrWriter struct {
	mu          sync.Mutex
	interactive bool
	passthrough io.Writer
	buf         bytes.Buffer
	logger      *slog.Logger
}

func newSwitchableStderrWriter(passthrough io.Writer, logger *slog.Logger) *switchableStderrWriter {
	return &switchableStderrWriter{
		interactive: true,
		passthrough: passthrough,
		logger:      logger,
	}
}

func (w *switchableStderrWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	interactive := w.interactive
	passthrough := w.passthrough
	if w.buf.Len() < sshStderrCapBytes {
		rem := sshStderrCapBytes - w.buf.Len()
		if len(p) <= rem {
			w.buf.Write(p)
		} else {
			w.buf.Write(p[:rem])
		}
	}
	logger := w.logger
	w.mu.Unlock()

	if interactive && passthrough != nil {
		return passthrough.Write(p)
	}
	if logger != nil {
		if msg := strings.TrimSpace(string(p)); msg != "" {
			logger.Debug("ssh hub stderr", "message", msg)
		}
	}
	return len(p), nil
}

func (w *switchableStderrWriter) SetQuiet() {
	w.mu.Lock()
	w.interactive = false
	w.mu.Unlock()
}

func (w *switchableStderrWriter) Captured() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.TrimSpace(w.buf.String())
}

// stdioConn adapts an SSH child's stdin/stdout pipes into an io.ReadWriteCloser
// for tui.NewRemoteAgentClient.
type stdioConn struct {
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	closeOnce sync.Once
	onClose   func() error
}

func (c *stdioConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *stdioConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }
func (c *stdioConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = errors.Join(c.stdin.Close(), c.stdout.Close())
		if c.onClose != nil {
			err = errors.Join(err, c.onClose())
		}
	})
	return err
}

// sshCommandFactory is overridden in tests to avoid spawning a real ssh binary.
var sshCommandFactory = func(args []string) *exec.Cmd {
	return exec.Command("ssh", args...)
}

// dialSSHHubConn spawns a non-interactive SSH bridge child with quiet logger
// stderr capture (never writing to interactive os.Stderr) and returns a
// stdioConn whose Close() cleanly reaps/kills the child SSH process.
func dialSSHHubConn(ctx context.Context, l *slog.Logger, target sshHubTarget) (io.ReadWriteCloser, error) {
	if err := validateSSHHubTarget(target); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := buildSSHReconnectBridgeArgs(target)
	cmd := sshCommandFactory(args)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("ssh hub stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("ssh hub stdout pipe: %w", err)
	}
	stderrWriter := newSwitchableStderrWriter(nil, l)
	stderrWriter.SetQuiet()
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start ssh to %s: %w", target.Host, err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	return &stdioConn{
		stdin:  stdin,
		stdout: stdout,
		onClose: func() error {
			select {
			case <-waitDone:
				return nil
			case <-time.After(sshCloseWait):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-waitDone
				return nil
			}
		},
	}, nil
}

func connectSSHHubTransport(ctx context.Context, l *slog.Logger, target sshHubTarget) (*hubTransport, error) {
	if err := validateSSHHubTarget(target); err != nil {
		return nil, err
	}
	args := buildSSHBridgeArgs(target)
	cmd := sshCommandFactory(args)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("ssh hub stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("ssh hub stdout pipe: %w", err)
	}
	stderrWriter := newSwitchableStderrWriter(os.Stderr, l)
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start ssh to %s: %w", target.Host, err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	conn := &stdioConn{
		stdin:  stdin,
		stdout: stdout,
		onClose: func() error {
			select {
			case <-waitDone:
				return nil
			case <-time.After(sshCloseWait):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-waitDone
				return nil
			}
		},
	}

	client := tui.NewRemoteAgentClient(conn)
	pingErrCh := make(chan error, 1)
	go func() {
		pingErrCh <- client.Ping()
	}()

	var pingErr error
	select {
	case pingErr = <-pingErrCh:
	case <-ctx.Done():
		pingErr = ctx.Err()
	}
	if pingErr != nil {
		_ = client.Close()
		detail := stderrWriter.Captured()
		if detail != "" {
			return nil, fmt.Errorf("connect remote hub %s via SSH: %w (ssh stderr: %s)", target.Host, pingErr, detail)
		}
		return nil, fmt.Errorf("connect remote hub %s via SSH: %w", target.Host, pingErr)
	}

	stderrWriter.SetQuiet()
	client.SetDialer(func(dialCtx context.Context) (io.ReadWriteCloser, error) {
		return dialSSHHubConn(dialCtx, l, target)
	})
	l.Debug("connected to remote SSH hub", "host", target.Host, "dir", target.Dir)
	return &hubTransport{
		client:   client,
		address:  "ssh://" + target.Host,
		mode:     config.HubModeSemiPersistent,
		external: true,
	}, nil
}

// errRemoteHubUpdateAborted is returned when the user chooses [A]bort at the
// pre-TUI remote binary mismatch prompt.
var errRemoteHubUpdateAborted = errors.New("aborted by user")

// checkAndPromptRemoteHubUpdate probes an SSH hub target before entering raw
// TUI mode. When stdin is a TTY and either golemmus-hub or golemmus-executor
// is missing, incompatible, or outdated, it prompts the user to update,
// continue (if compatible), or abort.
func checkAndPromptRemoteHubUpdate(
	ctx context.Context,
	l *slog.Logger,
	target sshHubTarget,
	in io.Reader,
	out io.Writer,
	isTTY bool,
	skipCheck bool,
) error {
	if skipCheck || !isTTY {
		return nil
	}
	runner := newHubRemoteRunner()
	rt := remote.Target{
		Host:    target.Host,
		User:    target.User,
		Port:    target.Port,
		KeyFile: target.KeyFile,
	}
	probeCtx, cancelProbe := context.WithTimeout(ctx, 15*time.Second)
	probe, err := remote.ProbeRemote(probeCtx, runner, rt)
	cancelProbe()
	if err != nil {
		// Let connectSSHHubTransport surface the primary SSH connection error.
		if l != nil {
			l.Debug("pre-connect remote probe failed; continuing to bridge", "host", target.Host, "error", err)
		}
		return nil
	}

	localVer, localCommit := currentVersionParts()
	localFullVer := currentVersion()
	localHub, _ := hubBinaryPath()
	localExec, _ := executorBinaryPath()
	localClient, _ := clientBinaryPath()
	sourceDir := hubLocalSourceDir()

	prepCtx, cancelPrep := context.WithTimeout(ctx, 2*time.Minute)
	prepared, prepErr := remote.PrepareRemoteCheck(prepCtx, probe, remote.InstallOptions{
		LocalHubPath:      localHub,
		LocalExecutorPath: localExec,
		LocalClientPath:   localClient,
		LocalSourceDir:    sourceDir,
		LocalVersion:      localVer,
		LocalCommit:       localCommit,
	})
	cancelPrep()
	if prepErr != nil {
		if l != nil {
			l.Debug("pre-connect SHA-256 prepare failed; falling back to version check", "host", target.Host, "error", prepErr)
		}
		prepared = &remote.PreparedBinaries{}
	}
	defer prepared.Close()

	if prepared.SHA256Notice != "" {
		fmt.Fprintf(out, "Note: %s\n", prepared.SHA256Notice)
	}

	hubStatus, hubReason := remote.CheckCompatibilityWithSHA256(probe, localVer, localCommit, prepared.HubSHA256)
	execStatus, execReason := remote.CheckExecutorCompatibilityWithSHA256(probe, localFullVer, prepared.ExecutorSHA256)
	clientStatus, clientReason := remote.CheckClientCompatibilityWithSHA256(probe, localFullVer, prepared.ClientSHA256)
	if hubStatus == remote.CompatUpToDate && execStatus == remote.CompatUpToDate && clientStatus == remote.CompatUpToDate {
		return nil
	}

	allowContinue := hubStatus != remote.CompatMissing && hubStatus != remote.CompatIncompatible
	label := target.PresetName
	if label == "" {
		label = target.Host
	}

	fmt.Fprintf(out, "\nRemote host %s (%s/%s) binaries do not match local %s:\n", label, probe.OS, probe.GoArch, localFullVer)
	fmt.Fprintf(out, "  golemmus:          %s — %s\n", clientStatus, clientReason)
	fmt.Fprintf(out, "  golemmus-hub:      %s — %s\n", hubStatus, hubReason)
	fmt.Fprintf(out, "  golemmus-executor: %s — %s\n", execStatus, execReason)
	if allowContinue {
		fmt.Fprint(out, "[U]pdate remote binaries now / [C]ontinue anyway / [A]bort [U]: ")
	} else {
		fmt.Fprint(out, "[U]pdate remote binaries now / [A]bort [U]: ")
	}

	line, readErr := bufio.NewReader(in).ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return fmt.Errorf("read update prompt response: %w", readErr)
	}
	choice := strings.ToLower(strings.TrimSpace(line))
	switch choice {
	case "", "u", "update":
		skipHub := hubStatus == remote.CompatUpToDate
		skipExec := execStatus == remote.CompatUpToDate
		skipClient := clientStatus == remote.CompatUpToDate
		uploadCount := 0
		if !skipHub {
			uploadCount++
		}
		if !skipExec {
			uploadCount++
		}
		if !skipClient {
			uploadCount++
		}
		if uploadCount == 0 {
			return nil
		}
		installCtx, cancelInstall := context.WithTimeout(ctx, time.Duration(uploadCount)*3*time.Minute)
		defer cancelInstall()
		progressRenderer := newCLIUploadProgressRenderer(out)
		defer progressRenderer.Finish()
		after, installErr := remote.InstallOrUpdateRemoteBinaries(installCtx, runner, rt, probe, remote.InstallOptions{
			LocalHubPath:         localHub,
			LocalExecutorPath:    localExec,
			LocalClientPath:      localClient,
			PreparedHubPath:      prepared.HubPath,
			PreparedExecutorPath: prepared.ExecutorPath,
			PreparedClientPath:   prepared.ClientPath,
			LocalSourceDir:       sourceDir,
			LocalVersion:         localVer,
			LocalCommit:          localCommit,
			SkipHub:              skipHub,
			SkipExecutor:         skipExec,
			SkipClient:           skipClient,
			Progress: func(stage string) {
				progressRenderer.Finish()
				fmt.Fprintf(out, "  %s\n", stage)
			},
			UploadProgress: progressRenderer.Handle,
		})
		if installErr != nil {
			return fmt.Errorf("update remote binaries on %s: %w", label, installErr)
		}
		if !skipHub {
			shutCtx, cancelShut := context.WithTimeout(ctx, 15*time.Second)
			defer cancelShut()
			if rep, shutErr := remote.ShutdownRemoteDaemon(shutCtx, runner, rt, after.BinaryPath, false); shutErr == nil && rep != nil {
				if rep.Busy {
					fmt.Fprintf(out, "  Warning: remote daemon has %d active session(s) and was not restarted; continuing with existing daemon.\n", rep.BusySessions)
				} else if rep.Shutdown {
					restartCtx, cancelRestart := context.WithTimeout(ctx, 20*time.Second)
					restarted, restartErr := remote.RestartRemoteSystemdServiceIfActive(restartCtx, runner, rt)
					cancelRestart()
					if restartErr != nil {
						fmt.Fprintf(out, "  Warning: remote daemon shut down, but could not restart golemmus-hub.service: %v\n", restartErr)
					} else if restarted {
						fmt.Fprintln(out, "  Remote golemmus-hub.service restarted cleanly.")
					} else {
						fmt.Fprintln(out, "  Remote golemmus-hub daemon restarted cleanly.")
					}
				}
			}
		}
		return nil
	case "c", "continue":
		if allowContinue {
			return nil
		}
		return errRemoteHubUpdateAborted
	default:
		return errRemoteHubUpdateAborted
	}
}
