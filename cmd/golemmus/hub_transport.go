package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

const (
	// hubHealthCheckTimeout bounds the dial-and-ping wait for an autostarted
	// hub child; hubShutdownWait is how long a graceful `shutdown` RPC gets
	// before the child is killed.
	hubHealthCheckTimeout       = 10 * time.Second
	hubShutdownWait             = 5 * time.Second
	hubDialInitialRetryInterval = 15 * time.Millisecond
	hubDialRetryInterval        = 150 * time.Millisecond
	// privateHubDetachGrace is the --detach-grace value (idle warm-cooldown
	// duration before eviction) autostart forwards to a private hub child.
	// Autostart leaves --idle-timeout at the daemon default: a private hub
	// dies with the TUI anyway.
	privateHubDetachGrace = hub.DefaultDetachGrace
)

// hubBinaryPath resolves the golemmus-hub executable used to spawn private hub
// children; tests override it with a freshly built golemmus-hub binary.
var hubBinaryPath = resolveHubBinary

// resolveHubBinary locates the golemmus-hub binary, checking for a sibling
// executable next to the running golemmus binary first and falling back to
// PATH via exec.LookPath.
func resolveHubBinary() (string, error) {
	return resolveHubBinaryWith(os.Executable, exec.LookPath)
}

func resolveHubBinaryWith(executable func() (string, error), lookPath func(string) (string, error)) (string, error) {
	const name = "golemmus-hub"
	if executable != nil {
		if exe, err := executable(); err == nil && exe != "" {
			candidates := []string{filepath.Join(filepath.Dir(exe), name)}
			if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && resolved != "" {
				resolvedCandidate := filepath.Join(filepath.Dir(resolved), name)
				if resolvedCandidate != candidates[0] {
					candidates = append(candidates, resolvedCandidate)
				}
			}
			for _, candidate := range candidates {
				if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
					return candidate, nil
				}
			}
		}
	}
	if lookPath != nil {
		if path, err := lookPath(name); err == nil && path != "" {
			return path, nil
		}
	}
	return "", fmt.Errorf("could not find %s next to golemmus binary or on PATH; install %s alongside golemmus or add it to PATH", name, name)
}

// hubConfigSettings reads the hub section of the user config file; a missing
// or unreadable config simply means "no configured values".
func hubConfigSettings() (token, workDir string) {
	cfg, err := config.Load(filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml"))
	if err != nil || cfg == nil {
		return "", ""
	}
	return cfg.Hub.Token, cfg.Hub.WorkDir
}

// hubTransport is the TUI's hub connection: either a dial to an existing hub
// daemon (--hub) or a privately autostarted hub child that the TUI owns.
type hubTransport struct {
	client     *tui.RemoteAgentClient
	address    string
	socketPath string // "" for TCP hubs
	token      string
	child      *exec.Cmd // nil for --hub connections
	pid        int
	logFile    *os.File
	logPath    string
	waitDone   chan error
}

// socketFileState reports the transport socket's os.Stat error (nil while the
// hub listens, os.ErrNotExist once the child has cleaned up).
func (t *hubTransport) socketFileState() error {
	_, err := os.Stat(t.socketPath)
	return err
}

// connectHubTransport dials an existing hub daemon at a unix socket path or
// host:port address and authenticates the connection. It spawns no child.
func connectHubTransport(ctx context.Context, l *slog.Logger, address, directory string) (*hubTransport, error) {
	configToken, _ := hubConfigSettings()
	token, err := hub.ResolveToken("", configToken)
	if err != nil {
		return nil, err
	}
	client, err := dialHubWithBackoff(ctx, address, token, hubHealthCheckTimeout)
	if err != nil {
		return nil, fmt.Errorf("connect hub at %s: %w", address, err)
	}
	transport := &hubTransport{client: client, address: address, token: token}
	if !strings.Contains(address, ":") || strings.Contains(address, "/") {
		transport.socketPath = address
	}
	l.Debug("connected to hub", "address", address, "directory", directory)
	return transport, nil
}

// startPrivateHub autostarts the TUI's private hub child: an ephemeral
// socket path and token under the hub directory, the golemmus-hub binary as
// the child (Setpgid so terminal Ctrl-C never reaches it), the child's stdio
// in a hub log file, and a ping-backoff health check before the transport is
// usable. Phase 5: the client's provider-proxy flags travel as
// --proxy-url/--proxy-api-key so the daemon consumes the proxy at its own
// config load; unset flags stay unforwarded.
func startPrivateHub(ctx context.Context, l *slog.Logger, directory, proxyURL, proxyAPIKey string) (*hubTransport, error) {
	hubDir := hub.HubDir()
	if err := os.MkdirAll(hubDir, 0700); err != nil {
		return nil, fmt.Errorf("create hub directory: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate hub token: %w", err)
	}
	token := hex.EncodeToString(raw)
	socketPath := filepath.Join(hubDir, fmt.Sprintf("tui-%d.sock", os.Getpid()))
	logPath := filepath.Join(hubDir, fmt.Sprintf("tui-%d.log", os.Getpid()))
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, fmt.Errorf("open hub log file: %w", err)
	}
	hubBin, err := hubBinaryPath()
	if err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("resolve hub binary: %w", err)
	}
	child := exec.Command(hubBin,
		"--socket", socketPath,
		"--token", token,
		"--work-dir", directory,
		"--detach-grace", privateHubDetachGrace.String(),
	)
	if strings.TrimSpace(proxyURL) != "" {
		child.Args = append(child.Args, "--proxy-url", strings.TrimSpace(proxyURL))
	}
	if strings.TrimSpace(proxyAPIKey) != "" {
		child.Args = append(child.Args, "--proxy-api-key", strings.TrimSpace(proxyAPIKey))
	}
	child.Stdout = logFile
	child.Stderr = logFile
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start hub child: %w", err)
	}
	transport := &hubTransport{
		address:    socketPath,
		socketPath: socketPath,
		token:      token,
		child:      child,
		pid:        child.Process.Pid,
		logFile:    logFile,
		logPath:    logPath,
		waitDone:   make(chan error, 1),
	}
	go func() { transport.waitDone <- child.Wait() }()
	client, err := waitForHubChild(ctx, transport)
	if err != nil {
		transport.abort()
		return nil, err
	}
	transport.client = client
	l.Debug("private hub child started", "socket", socketPath, "pid", transport.pid, "directory", directory)
	return transport, nil
}

// waitForHubChild retries dial+auth+ping against the child's socket until the
// hub answers, the child dies, or the health-check window runs out.
func waitForHubChild(ctx context.Context, transport *hubTransport) (*tui.RemoteAgentClient, error) {
	deadline := time.Now().Add(hubHealthCheckTimeout)
	retryInterval := hubDialInitialRetryInterval
	var lastErr error
	for {
		select {
		case waitErr := <-transport.waitDone:
			if waitErr != nil {
				return nil, fmt.Errorf("hub child exited before it was ready: %w (see %s)", waitErr, transport.logPath)
			}
			return nil, fmt.Errorf("hub child exited before it was ready (see %s)", transport.logPath)
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		client, err := dialHubWithBackoffOnce(transport.address, transport.token)
		if err == nil {
			return client, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("hub child did not become ready: %v (see %s)", lastErr, transport.logPath)
		}
		timer := time.NewTimer(retryInterval)
		select {
		case waitErr := <-transport.waitDone:
			timer.Stop()
			if waitErr != nil {
				return nil, fmt.Errorf("hub child exited before it was ready: %w (see %s)", waitErr, transport.logPath)
			}
			return nil, fmt.Errorf("hub child exited before it was ready (see %s)", transport.logPath)
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		retryInterval = min(retryInterval*2, hubDialRetryInterval)
	}
}

// dialHubWithBackoff dials and authenticates an existing hub, retrying until
// the timeout expires: --hub connections give the client a fair chance to
// catch a hub that is still coming up.
func dialHubWithBackoff(ctx context.Context, address, token string, timeout time.Duration) (*tui.RemoteAgentClient, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		client, err := dialHubWithBackoffOnce(address, token)
		if err == nil {
			return client, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(hubDialRetryInterval):
		}
	}
}

func dialHubWithBackoffOnce(address, token string) (*tui.RemoteAgentClient, error) {
	network := "unix"
	if strings.Contains(address, ":") && !strings.Contains(address, "/") {
		network = "tcp"
	}
	conn, err := net.DialTimeout(network, address, 2*time.Second)
	if err != nil {
		return nil, err
	}
	client := tui.NewRemoteAgentClient(conn)
	if err := client.Authenticate(token); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.Ping(); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// Close ends the transport. For an autostarted child it asks the hub to
// shut down gracefully (final save + lease release), waits out the child,
// and SIGKILLs the whole hub process group if it overstays. For a --hub
// connection only the client socket is closed; the hub is somebody else's.
// Phase 4 makes that asymmetry explicit on the server side: closing a shared
// hub connection detaches that connection's runtime (its agent and lease keep
// running through the detach grace), so the daemon outlives its clients and the
// next client picks the same session up. shutdown is still the only save-all
// path, and only the autostarted child sends it.
func (t *hubTransport) Close() error {
	if t.child == nil {
		if t.client != nil {
			_ = t.client.Close()
		}
		return nil
	}
	if t.client != nil {
		if err := t.client.Shutdown(); err != nil {
			slog.Warn("hub shutdown RPC failed", "error", err, "socket", t.socketPath)
		}
		_ = t.client.Close()
	}
	select {
	case <-t.waitDone:
	case <-time.After(hubShutdownWait):
		_ = syscall.Kill(-t.pid, syscall.SIGKILL)
		<-t.waitDone
	}
	if t.logFile != nil {
		_ = t.logFile.Close()
	}
	_ = os.Remove(t.logPath)
	return nil
}

// abort tears down a child that never became usable (health-check failure).
func (t *hubTransport) abort() {
	if t.child == nil {
		return
	}
	_ = syscall.Kill(-t.pid, syscall.SIGKILL)
	select {
	case <-t.waitDone:
	case <-time.After(hubShutdownWait):
	}
	if t.logFile != nil {
		_ = t.logFile.Close()
	}
}

// resumeSessionOverHub runs the hub-side resume pick: sessions_newest_available
// then the sessions_attach + restore_commit handshake on the chosen row. A
// missing or fully ineligible row returns false so the caller can fall back
// to a fresh session without an error.
func resumeSessionOverHub(l *slog.Logger, client *tui.RemoteAgentClient, directory string) bool {
	summary, available, err := client.NewestAvailableSession(directory)
	if err != nil {
		l.Warn("hub resume lookup failed", "error", err)
		return false
	}
	if !available {
		return false
	}
	attach, err := client.AttachSession(summary.ID)
	if err != nil {
		l.Warn("hub conversation session attach failed", "error", err, "session", summary.ID)
		return false
	}
	if attach.AttachID != "" {
		committed, err := client.RestoreCommit(attach.AttachID)
		if err != nil {
			l.Warn("hub conversation session restore commit failed", "error", err, "session", summary.ID)
			return false
		}
		client.SetRestoredBaseline(committed)
	}
	return true
}
