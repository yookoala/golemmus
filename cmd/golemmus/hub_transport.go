package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/wire"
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

// executorBinaryPath resolves the golemmus-executor executable used for remote
// hub uploads; tests may override it.
var executorBinaryPath = resolveExecutorBinary

// clientBinaryPath resolves the golemmus client executable used for remote
// hub uploads; tests may override it.
var clientBinaryPath = resolveClientBinary

// resolveHubBinary locates the golemmus-hub binary, checking for a sibling
// executable next to the running golemmus binary first and falling back to
// PATH via exec.LookPath.
func resolveHubBinary() (string, error) {
	return resolveHubBinaryWith(os.Executable, exec.LookPath)
}

func resolveHubBinaryWith(executable func() (string, error), lookPath func(string) (string, error)) (string, error) {
	return resolveSiblingBinaryWith("golemmus-hub", executable, lookPath)
}

// resolveExecutorBinary locates the golemmus-executor binary, checking for a
// sibling executable next to the running golemmus binary first and falling
// back to PATH via exec.LookPath.
func resolveExecutorBinary() (string, error) {
	return resolveSiblingBinaryWith("golemmus-executor", os.Executable, exec.LookPath)
}

// resolveClientBinary locates the golemmus client binary, checking next to
// (or as) the running executable first and falling back to PATH via exec.LookPath.
func resolveClientBinary() (string, error) {
	return resolveSiblingBinaryWith("golemmus", os.Executable, exec.LookPath)
}

func resolveSiblingBinaryWith(name string, executable func() (string, error), lookPath func(string) (string, error)) (string, error) {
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
// or unreadable config simply means "no configured values" (default mode is
// semi-persistent).
func hubConfigSettings() (token, workDir, mode string) {
	cfg, err := config.Load(filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml"))
	if err != nil || cfg == nil {
		return "", "", config.HubModeSemiPersistent
	}
	resolvedMode, err := cfg.HubMode()
	if err != nil {
		resolvedMode = config.HubModeSemiPersistent
	}
	return cfg.Hub.Token, cfg.Hub.WorkDir, resolvedMode
}

// hubTransport is the TUI's hub connection: either a dial to an existing hub
// daemon (--hub or shared semi-persistent local hub) or an autostarted hub
// child.
type hubTransport struct {
	mu         sync.Mutex
	client     *tui.RemoteAgentClient
	address    string
	socketPath string // "" for TCP hubs
	token      string
	mode       string // config.HubModeSemiPersistent, config.HubModePersistent, or config.HubModeEphemeral
	shared     bool   // true for shared hub.DefaultSocketPath() transports
	external   bool   // true for explicit --hub connections
	child      *exec.Cmd
	pid        int
	logFile    *os.File
	logPath    string
	waitDone   chan error
}

// SetMode updates the transport's lifecycle mode dynamically when toggled in /settings.
func (t *hubTransport) SetMode(mode string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.mode = mode
	t.mu.Unlock()
}

// isSharedOrExternal reports whether Close() will only detach (never terminate
// the hub daemon), either because it is an external --hub, a shared
// DefaultSocketPath() hub, or a connection without an owned private child.
func (t *hubTransport) isSharedOrExternal() bool {
	if t == nil {
		return false
	}
	return t.shared || t.external || t.child == nil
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
	configToken, _, _ := hubConfigSettings()
	token, err := hub.ResolveToken("", configToken)
	if err != nil {
		return nil, err
	}
	client, err := dialHubWithBackoff(ctx, address, token, hubHealthCheckTimeout)
	if err != nil {
		return nil, fmt.Errorf("connect hub at %s: %w", address, err)
	}
	client.SetAuthToken(token)
	client.SetDialer(func(dialCtx context.Context) (io.ReadWriteCloser, error) {
		network := "unix"
		if strings.Contains(address, ":") && !strings.Contains(address, "/") {
			network = "tcp"
		}
		var d net.Dialer
		return d.DialContext(dialCtx, network, address)
	})
	transport := &hubTransport{
		client:   client,
		address:  address,
		token:    token,
		mode:     config.HubModeSemiPersistent,
		external: true,
	}
	if !strings.Contains(address, ":") || strings.Contains(address, "/") {
		transport.socketPath = address
	}
	l.Debug("connected to hub", "address", address, "directory", directory)
	return transport, nil
}

// startOrConnectLocalHub opens the local hub according to mode:
//   - ephemeral: spawns a private per-TUI hub child (terminated on Close).
//   - persistent: attaches to an already-running local hub on
//     hub.DefaultSocketPath() if reachable, or spawns golemmus-hub with
//     --idle-timeout 0 (and no --exit-when-idle) so it stays running across TUI
//     exits until explicitly stopped.
//   - semi-persistent (default): attaches to an already-running local hub on
//     hub.DefaultSocketPath() if reachable, or spawns golemmus-hub with
//     --exit-when-idle so running sessions finish in the background after the
//     client detaches. When --proxy-url is set, spawns a scoped tui-<pid>.sock
//     child so proxy-scoped sessions don't collide with the default socket.
func startOrConnectLocalHub(ctx context.Context, l *slog.Logger, directory, proxyURL, proxyAPIKey, mode string) (*hubTransport, error) {
	if mode == config.HubModeEphemeral {
		return startPrivateHub(ctx, l, directory, proxyURL, proxyAPIKey)
	}
	resolvedMode := config.HubModeSemiPersistent
	if mode == config.HubModePersistent {
		resolvedMode = config.HubModePersistent
	}
	if strings.TrimSpace(proxyURL) != "" {
		return startHubChild(ctx, l, directory, proxyURL, proxyAPIKey, resolvedMode, resolvedMode != config.HubModePersistent)
	}
	configToken, _, _ := hubConfigSettings()
	token, err := hub.ResolveToken("", configToken)
	if err != nil {
		return nil, err
	}
	socketPath := hub.DefaultSocketPath()
	if client, dialErr := dialHubWithBackoffOnce(socketPath, token); dialErr == nil {
		l.Debug("attached to existing local hub", "socket", socketPath, "mode", resolvedMode, "directory", directory)
		return &hubTransport{
			client:     client,
			address:    socketPath,
			socketPath: socketPath,
			token:      token,
			mode:       resolvedMode,
			shared:     true,
		}, nil
	}
	hubDir := hub.HubDir()
	if err := os.MkdirAll(hubDir, 0700); err != nil {
		return nil, fmt.Errorf("create hub directory: %w", err)
	}
	logPath := filepath.Join(hubDir, "hub.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("open hub log file: %w", err)
	}
	hubBin, err := hubBinaryPath()
	if err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("resolve hub binary: %w", err)
	}
	args := []string{
		"--socket", socketPath,
		"--token", token,
		"--work-dir", directory,
		"--detach-grace", privateHubDetachGrace.String(),
	}
	if resolvedMode == config.HubModePersistent {
		args = append(args, "--idle-timeout", "0")
	} else {
		args = append(args, "--exit-when-idle")
	}
	child := exec.Command(hubBin, args...)
	child.Stdout = logFile
	child.Stderr = logFile
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start %s hub child: %w", resolvedMode, err)
	}
	transport := &hubTransport{
		address:    socketPath,
		socketPath: socketPath,
		token:      token,
		mode:       resolvedMode,
		shared:     true,
		child:      child,
		pid:        child.Process.Pid,
		logFile:    logFile,
		logPath:    logPath,
		waitDone:   make(chan error, 1),
	}
	go func() { transport.waitDone <- child.Wait() }()
	client, err := waitForHubChild(ctx, transport)
	if err != nil {
		// Handle concurrent launcher race: another golemmus process may have
		// won the bind on DefaultSocketPath() just before our child did.
		if raced, raceErr := dialHubWithBackoff(ctx, socketPath, token, 2*time.Second); raceErr == nil {
			if transport.logFile != nil {
				_ = transport.logFile.Close()
			}
			l.Debug("attached to concurrently started local hub", "socket", socketPath, "mode", resolvedMode, "directory", directory)
			return &hubTransport{
				client:     raced,
				address:    socketPath,
				socketPath: socketPath,
				token:      token,
				mode:       resolvedMode,
				shared:     true,
			}, nil
		}
		transport.abort()
		return nil, err
	}
	transport.client = client
	l.Debug("local hub started", "socket", socketPath, "pid", transport.pid, "mode", resolvedMode, "directory", directory)
	return transport, nil
}

// startPrivateHub autostarts the TUI's private hub child in ephemeral mode.
func startPrivateHub(ctx context.Context, l *slog.Logger, directory, proxyURL, proxyAPIKey string) (*hubTransport, error) {
	return startHubChild(ctx, l, directory, proxyURL, proxyAPIKey, config.HubModeEphemeral, false)
}

func startHubChild(ctx context.Context, l *slog.Logger, directory, proxyURL, proxyAPIKey, mode string, exitWhenIdle bool) (*hubTransport, error) {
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
	args := []string{
		"--socket", socketPath,
		"--token", token,
		"--work-dir", directory,
		"--detach-grace", privateHubDetachGrace.String(),
	}
	if exitWhenIdle {
		args = append(args, "--exit-when-idle")
	} else if mode == config.HubModePersistent {
		args = append(args, "--idle-timeout", "0")
	}
	if strings.TrimSpace(proxyURL) != "" {
		args = append(args, "--proxy-url", strings.TrimSpace(proxyURL))
	}
	if strings.TrimSpace(proxyAPIKey) != "" {
		args = append(args, "--proxy-api-key", strings.TrimSpace(proxyAPIKey))
	}
	child := exec.Command(hubBin, args...)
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
		mode:       mode,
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
	l.Debug("hub child started", "socket", socketPath, "pid", transport.pid, "mode", mode, "directory", directory)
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

func tuiAuthParams(token string) wire.AuthParams {
	username := resolveTUIUsername(tuiUser)
	return wire.AuthParams{
		Token:       token,
		Username:    username,
		DisplayName: username,
		ClientID:    uuid.NewString(),
		ClientKind:  "tui",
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
	authParams := tuiAuthParams(token)
	if err := client.AuthenticateWithIdentity(authParams); err != nil {
		_ = client.Close()
		return nil, err
	}
	client.SetAuthIdentity(authParams)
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
	t.mu.Lock()
	mode := t.mode
	shared := t.shared
	external := t.external
	t.mu.Unlock()
	if tui.WasForceQuit() {
		if t.client != nil {
			_ = t.client.ForceClose()
		}
		if t.child != nil && !shared && !external && mode != config.HubModeSemiPersistent && mode != config.HubModePersistent && t.pid > 0 {
			_ = syscall.Kill(-t.pid, syscall.SIGKILL)
			select {
			case <-t.waitDone:
			case <-time.After(250 * time.Millisecond):
			}
			_ = os.Remove(t.logPath)
		}
		if t.logFile != nil {
			_ = t.logFile.Close()
		}
		return nil
	}
	if t.child == nil || shared || external || mode == config.HubModeSemiPersistent || mode == config.HubModePersistent {
		if t.client != nil {
			_ = t.client.Close()
		}
		if t.logFile != nil {
			_ = t.logFile.Close()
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
// followed by the shared AttachHubSession handshake (sessions_attach, then
// restore_commit or transcript_tail). events_subscribe is deferred until
// RemoteAgentClient.Subscribe() registers the TUI subscriber so initial state
// snapshots are not dropped. A missing or ineligible row returns false so the
// caller can fall back to a fresh session without an error.
func resumeSessionOverHub(l *slog.Logger, client *tui.RemoteAgentClient, directory string) bool {
	summary, available, err := client.NewestAvailableSession(directory)
	if err != nil {
		l.Warn("hub resume lookup failed", "error", err)
		return false
	}
	if !available {
		return false
	}
	attached, err := tui.AttachHubSession(client, summary.ID, false)
	if err != nil {
		l.Warn("hub conversation session attach failed", "error", err, "session", summary.ID)
		return false
	}
	if attached.Attach.Session == nil {
		summaryCopy := summary
		attached.Attach.Session = &summaryCopy
	}
	client.SetInitialAttach(attached)
	return true
}

// createSessionOverHub creates a fresh hub session in directory and records
// its SessionsAttachResult via SetInitialAttach so RunWithHub hydrates through
// applyAttachedSession identically to --resume and /sessions.
func createSessionOverHub(client *tui.RemoteAgentClient, directory string) error {
	attach, err := client.CreateSession(directory)
	if err != nil {
		return err
	}
	client.SetInitialAttach(tui.AttachedSession{Attach: attach})
	return nil
}
