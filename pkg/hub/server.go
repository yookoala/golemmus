package hub

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/wire"
)

// AuthHandshakeTimeout bounds the first frame of every daemon connection: a
// client that does not deliver a valid auth frame within this window gets its
// socket closed. DefaultIdleTimeout is how long a daemon with zero
// connections stays up, mirroring the executor daemon's idle exit.
const (
	AuthHandshakeTimeout = 5 * time.Second
	DefaultIdleTimeout   = 5 * time.Minute
)

// ErrHubAlreadyRunning reports a live hub already listening on the socket.
var ErrHubAlreadyRunning = errors.New("hub already running")

// authFailure is the opaque reason every rejected handshake reports: the hub
// never distinguishes a wrong token from a wrong frame type or a missing one.
const authFailure = "authentication failed"

// Authenticator verifies the first-frame auth request and resolves the
// connection's immutable Principal. Swapping implementations (e.g. per-user
// tokens or OIDC) plugs in here without changing hub/session/runtime code.
type Authenticator interface {
	Authenticate(params wire.AuthParams) (wire.Principal, error)
}

// AuthOutcome carries the authenticated Principal and optional newly minted
// device credentials (populated when redeeming an Option 1 pairing code).
type AuthOutcome struct {
	Principal   wire.Principal
	DeviceToken string
	DeviceID    string
}

// DetailedAuthenticator is an optional extension of Authenticator that also
// returns newly minted device credentials when exchanging a pairing code.
type DetailedAuthenticator interface {
	Authenticator
	AuthenticateDetailed(params wire.AuthParams) (AuthOutcome, error)
}

// HubAuthenticator validates:
//  1. Option 1 single-use pairing codes (params.PairCode), minting a per-device token.
//  2. The shared master hub token (constant-time comparison).
//  3. Per-device tokens (SHA-256 hash lookup in SQLite PairedDevice table).
type HubAuthenticator struct {
	Token   string
	Pairing *PairingManager
	DB      *db.DB
}

// Authenticate satisfies Authenticator.
func (a *HubAuthenticator) Authenticate(params wire.AuthParams) (wire.Principal, error) {
	outcome, err := a.AuthenticateDetailed(params)
	if err != nil {
		return wire.Principal{}, err
	}
	return outcome.Principal, nil
}

// AuthenticateDetailed verifies Option 1 pairing codes, the master hub token,
// or persisted per-device tokens.
func (a *HubAuthenticator) AuthenticateDetailed(params wire.AuthParams) (AuthOutcome, error) {
	if a == nil {
		return AuthOutcome{}, errors.New(authFailure)
	}
	if strings.TrimSpace(params.PairCode) != "" {
		if a.Pairing == nil {
			return AuthOutcome{}, errors.New(authFailure)
		}
		rawToken, dev, principal, err := a.Pairing.RedeemPairingCode(
			params.PairCode,
			params.DeviceName,
			params.ClientID,
			params.ClientKind,
		)
		if err != nil {
			return AuthOutcome{}, errors.New(authFailure)
		}
		return AuthOutcome{
			Principal:   principal,
			DeviceToken: rawToken,
			DeviceID:    dev.ID,
		}, nil
	}
	if params.Token == "" {
		return AuthOutcome{}, errors.New(authFailure)
	}
	shared := &SharedTokenAuthenticator{Token: a.Token}
	if principal, err := shared.Authenticate(params); err == nil {
		return AuthOutcome{Principal: principal}, nil
	}
	if a.DB != nil {
		hash := db.HashDeviceToken(params.Token)
		dev, err := a.DB.LookupActivePairedDeviceByHash(hash)
		if err == nil && dev != nil {
			_ = a.DB.TouchPairedDeviceLastUsed(dev.ID, time.Now().UTC())
			clientID := strings.TrimSpace(params.ClientID)
			if clientID == "" {
				clientID = uuid.NewString()
			}
			principal := wire.Principal{
				UserID:      dev.UserID,
				DisplayName: dev.DisplayName,
				Role:        "member",
				ClientID:    clientID,
				ClientKind:  strings.TrimSpace(params.ClientKind),
				DeviceID:    dev.ID,
			}
			return AuthOutcome{
				Principal: principal,
				DeviceID:  dev.ID,
			}, nil
		}
	}
	return AuthOutcome{}, errors.New(authFailure)
}

// SharedTokenAuthenticator is the default Authenticator: it constant-time
// validates params.Token against the shared hub token and derives a Principal
// from the optional identity fields in AuthParams (falling back to "local").
type SharedTokenAuthenticator struct {
	Token string
}

// Authenticate validates the shared token and resolves the connection Principal.
func (a *SharedTokenAuthenticator) Authenticate(params wire.AuthParams) (wire.Principal, error) {
	if a == nil || subtle.ConstantTimeCompare([]byte(params.Token), []byte(a.Token)) != 1 {
		return wire.Principal{}, errors.New(authFailure)
	}
	userID := normalizeUserID(params.Username)
	displayName := strings.TrimSpace(params.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(params.Username)
	}
	if displayName == "" {
		displayName = userID
	}
	clientID := strings.TrimSpace(params.ClientID)
	if clientID == "" {
		clientID = uuid.NewString()
	}
	return wire.Principal{
		UserID:      userID,
		DisplayName: displayName,
		Role:        "member",
		ClientID:    clientID,
		ClientKind:  strings.TrimSpace(params.ClientKind),
	}, nil
}

func normalizeUserID(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "local"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastDash := false
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "local"
	}
	return slug
}

// Daemon fronts a Hub with the token-authenticated socket transport: an
// accept loop, a deadline-bounded auth first frame per connection, connection
// accounting, an idle close mirroring the executor daemon, and the shutdown
// RPC's graceful exit path.
type Daemon struct {
	hub                  *Hub
	token                string
	authenticator        Authenticator
	idleTimeout          time.Duration
	exitWhenIdle         bool
	authHandshakeTimeout time.Duration

	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once
	listenerMu sync.Mutex
	listener   net.Listener

	mu         sync.Mutex
	clients    int
	hadClient  bool
	lastActive time.Time
}

// NewDaemon wraps a hub with the authenticated transport and registers the
// daemon's graceful close as the hub's shutdown hook.
func NewDaemon(h *Hub, token string, idleTimeout time.Duration) *Daemon {
	return NewDaemonWithOptions(h, token, idleTimeout, false)
}

// NewDaemonWithOptions wraps a hub with configurable idleTimeout and
// exitWhenIdle behavior. When exitWhenIdle is true, the daemon stays alive
// while any session runtime is running and exits cleanly shortly after zero
// clients are connected and all sessions are idle (provided at least one client
// has connected).
func NewDaemonWithOptions(h *Hub, token string, idleTimeout time.Duration, exitWhenIdle bool) *Daemon {
	ctx, cancel := context.WithCancel(context.Background())
	var pairing *PairingManager
	var database *db.DB
	if h != nil {
		pairing = h.Pairing()
		database = h.database()
	}
	d := &Daemon{
		hub:   h,
		token: token,
		authenticator: &HubAuthenticator{
			Token:   token,
			Pairing: pairing,
			DB:      database,
		},
		idleTimeout:  idleTimeout,
		exitWhenIdle: exitWhenIdle,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		lastActive:   time.Now(),
	}
	h.SetShutdownHook(d.Close)
	if idleTimeout > 0 || exitWhenIdle {
		go d.watchIdle()
	}
	return d
}

// Hub returns the underlying Hub managed by this daemon.
func (d *Daemon) Hub() *Hub {
	if d == nil {
		return nil
	}
	return d.hub
}

// ServeListener accepts connections until the context is cancelled or the
// daemon closes. Closing the listener unblocks Accept and returns nil for an
// intentional shutdown.
func (d *Daemon) ServeListener(ctx context.Context, ln net.Listener) error {
	d.listenerMu.Lock()
	d.listener = ln
	d.listenerMu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
		case <-d.done:
		}
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-d.done:
				return nil
			case <-ctx.Done():
				return nil
			default:
				return err
			}
		}
		go d.ServeStream(conn)
	}
}

// Done returns a channel that is closed when the daemon shuts down.
func (d *Daemon) Done() <-chan struct{} {
	return d.done
}

func (d *Daemon) handshakeTimeout() time.Duration {
	if d.authHandshakeTimeout > 0 {
		return d.authHandshakeTimeout
	}
	return AuthHandshakeTimeout
}

// Close stops the idle watcher, closes the listener, and gracefully closes
// the hub (final save and lease release). The brief grace period lets the
// shutdown RPC's queued response reach its client before streams come down.
func (d *Daemon) Close() {
	d.closeOnce.Do(func() {
		close(d.done)
		d.cancel()
		d.listenerMu.Lock()
		listener := d.listener
		d.listener = nil
		d.listenerMu.Unlock()
		if listener != nil {
			_ = listener.Close()
		}
		d.hub.Close()
		time.Sleep(100 * time.Millisecond)
	})
}

// ServeStream runs the auth handshake and then hands the (already partially
// read) stream to the hub's request loop. It accepts any framed
// io.ReadWriteCloser (net.Conn, WebSocket adapter, WebRTC DataChannel, io.Pipe).
func (d *Daemon) ServeStream(rw io.ReadWriteCloser) {
	stream := &activityStream{ReadWriteCloser: rw, daemon: d}
	stream.reader = bufio.NewReader(stream)
	principal, reader, ok := d.authenticate(stream)
	if !ok {
		_ = stream.Close()
		return
	}
	d.mu.Lock()
	d.clients++
	d.hadClient = true
	d.mu.Unlock()
	d.hub.serveReaderWithPrincipal(stream, reader, principal)
	d.mu.Lock()
	d.clients--
	d.lastActive = time.Now()
	d.mu.Unlock()
}

type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

type firstReadResult struct {
	line []byte
	err  error
}

// handoffReader transfers ownership of an underlying *bufio.Reader from a
// single-shot watcher goroutine (used during Option 2 pair_request) back to
// the hub's main request loop without data races or stolen bytes.
type handoffReader struct {
	firstCh   <-chan firstReadResult
	buf       []byte
	err       error
	received  bool
	handedOff bool
	rest      io.Reader
}

func (r *handoffReader) Read(p []byte) (int, error) {
	if r.handedOff {
		return r.rest.Read(p)
	}
	if !r.received {
		res := <-r.firstCh
		r.received = true
		r.buf = res.line
		r.err = res.err
	}
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		if len(r.buf) == 0 && r.err == nil {
			r.handedOff = true
		}
		return n, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	r.handedOff = true
	return r.rest.Read(p)
}

// authenticate consumes the first frame under the handshake deadline: it must
// decode to either an auth request (master token, device token, or Option 1
// pair_code) or an Option 2 pair_request. Every failure writes exactly one
// error frame (when a frame was readable at all) and leaves the caller to
// close the stream.
func (d *Daemon) authenticate(stream *activityStream) (wire.Principal, *bufio.Reader, bool) {
	timeout := d.handshakeTimeout()
	var fallbackTimer *time.Timer
	if dl, ok := stream.ReadWriteCloser.(readDeadliner); ok {
		_ = dl.SetReadDeadline(time.Now().Add(timeout))
	} else {
		fallbackTimer = time.AfterFunc(timeout, func() {
			_ = stream.Close()
		})
	}
	line, err := stream.reader.ReadBytes('\n')
	if fallbackTimer != nil {
		fallbackTimer.Stop()
	}
	if err != nil {
		slog.Warn("hub auth failed", "reason", "handshake_read_error", "error", err)
		return wire.Principal{}, nil, false
	}
	if dl, ok := stream.ReadWriteCloser.(readDeadliner); ok {
		_ = dl.SetReadDeadline(time.Time{})
	}
	var request wire.Request
	if decodeErr := json.Unmarshal(line, &request); decodeErr != nil {
		slog.Warn("hub auth failed", "reason", "invalid_json")
		d.writeFrame(stream, wire.Response{Error: authFailure})
		return wire.Principal{}, nil, false
	}
	if request.Method == wire.MethodPairRequest {
		return d.authenticatePairRequest(stream, request)
	}
	var params wire.AuthParams
	if request.Method != wire.MethodAuth || json.Unmarshal(request.Params, &params) != nil {
		slog.Warn("hub auth failed", "reason", "invalid_method_or_params", "method", request.Method)
		d.writeFrame(stream, wire.Response{ID: request.ID, Error: authFailure})
		return wire.Principal{}, nil, false
	}
	auth := d.authenticator
	if auth == nil {
		auth = &SharedTokenAuthenticator{Token: d.token}
	}
	var (
		outcome AuthOutcome
		authErr error
	)
	if detailed, ok := auth.(DetailedAuthenticator); ok {
		outcome, authErr = detailed.AuthenticateDetailed(params)
	} else {
		var p wire.Principal
		p, authErr = auth.Authenticate(params)
		outcome = AuthOutcome{Principal: p, DeviceID: p.DeviceID}
	}
	if authErr != nil {
		slog.Warn("hub auth failed", "reason", "invalid_token", "method", request.Method)
		d.writeFrame(stream, wire.Response{ID: request.ID, Error: authFailure})
		return wire.Principal{}, nil, false
	}
	d.mu.Lock()
	d.lastActive = time.Now()
	d.mu.Unlock()
	result, _ := json.Marshal(wire.AuthResult{
		OK:              true,
		ProtocolVersion: wire.ProtocolVersion,
		User:            &outcome.Principal,
		DeviceToken:     outcome.DeviceToken,
		DeviceID:        outcome.DeviceID,
	})
	if !d.writeFrame(stream, wire.Response{ID: request.ID, Result: result}) {
		return wire.Principal{}, nil, false
	}
	return outcome.Principal, stream.reader, true
}

func (d *Daemon) authenticatePairRequest(stream *activityStream, request wire.Request) (wire.Principal, *bufio.Reader, bool) {
	if d.hub == nil || d.hub.Pairing() == nil {
		d.writeFrame(stream, wire.Response{ID: request.ID, Error: "pairing is not enabled on this hub"})
		return wire.Principal{}, nil, false
	}
	var params wire.PairRequestParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			d.writeFrame(stream, wire.Response{ID: request.ID, Error: authFailure})
			return wire.Principal{}, nil, false
		}
	}

	info, decisionCh, cleanup, err := d.hub.Pairing().SubmitApprovalRequest(
		params.DeviceName,
		params.ClientID,
		params.ClientKind,
		params.Username,
		params.DisplayName,
	)
	if err != nil {
		d.writeFrame(stream, wire.Response{ID: request.ID, Error: err.Error()})
		return wire.Principal{}, nil, false
	}

	challenge := wire.Notification{
		Method: wire.NotifyPairChallenge,
		Params: mustJSON(wire.PairChallengeParams{
			RequestID:  info.RequestID,
			VerifyCode: info.VerifyCode,
			ExpiresAt:  info.ExpiresAt,
		}),
	}
	if !d.writeNotification(stream, challenge) {
		cleanup("cancelled")
		return wire.Principal{}, nil, false
	}

	// Single-shot reader goroutine detects client disconnect (or disallowed
	// pre-auth frames) while waiting for operator approval. On approval,
	// handoffReader safely drains this goroutine's first post-auth frame before
	// delegating back to stream.reader.
	readCh := make(chan firstReadResult, 1)
	go func() {
		line, readErr := stream.reader.ReadBytes('\n')
		readCh <- firstReadResult{line: line, err: readErr}
	}()

	ttl := time.Until(info.ExpiresAt)
	if ttl <= 0 {
		ttl = time.Millisecond
	}
	ttlTimer := time.NewTimer(ttl)
	defer ttlTimer.Stop()

	select {
	case decision := <-decisionCh:
		if !decision.Approved {
			reason := decision.Reason
			if reason == "" {
				reason = "pairing denied"
			}
			d.writeFrame(stream, wire.Response{ID: request.ID, Error: reason})
			return wire.Principal{}, nil, false
		}
		d.mu.Lock()
		d.lastActive = time.Now()
		d.mu.Unlock()
		result, _ := json.Marshal(wire.AuthResult{
			OK:              true,
			ProtocolVersion: wire.ProtocolVersion,
			User:            &decision.Principal,
			DeviceToken:     decision.DeviceToken,
			DeviceID:        decision.Device.ID,
		})
		if !d.writeFrame(stream, wire.Response{ID: request.ID, Result: result}) {
			return wire.Principal{}, nil, false
		}
		postReader := bufio.NewReader(&handoffReader{
			firstCh: readCh,
			rest:    stream.reader,
		})
		return decision.Principal, postReader, true

	case res := <-readCh:
		cleanup("cancelled")
		if res.err == nil {
			d.writeFrame(stream, wire.Response{ID: request.ID, Error: authFailure})
		}
		return wire.Principal{}, nil, false

	case <-ttlTimer.C:
		cleanup("expired")
		d.writeFrame(stream, wire.Response{ID: request.ID, Error: "pairing request expired"})
		return wire.Principal{}, nil, false

	case <-d.done:
		cleanup("cancelled")
		d.writeFrame(stream, wire.Response{ID: request.ID, Error: "hub shutting down"})
		return wire.Principal{}, nil, false
	}
}

func (d *Daemon) writeNotification(rw io.ReadWriteCloser, notif wire.Notification) bool {
	encoded, err := json.Marshal(notif)
	if err != nil {
		return false
	}
	if dl, ok := rw.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	}
	_, err = rw.Write(append(encoded, '\n'))
	return err == nil
}

func (d *Daemon) writeFrame(rw io.ReadWriteCloser, response wire.Response) bool {
	encoded, err := json.Marshal(response)
	if err != nil {
		return false
	}
	if dl, ok := rw.(writeDeadliner); ok {
		_ = dl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	}
	_, err = rw.Write(append(encoded, '\n'))
	return err == nil
}

// watchIdle mirrors pkg/executor/daemon.go: a slow ticker over the idle
// window that closes the daemon only while zero clients are connected and no
// session runtime is actively running in the background.
func (d *Daemon) watchIdle() {
	exitGrace := time.Second
	if d.exitWhenIdle && d.idleTimeout > 0 && d.idleTimeout < exitGrace {
		exitGrace = d.idleTimeout
	}
	interval := 250 * time.Millisecond
	if d.idleTimeout > 0 && d.idleTimeout/4 < interval {
		interval = d.idleTimeout / 4
	}
	if d.exitWhenIdle && exitGrace/4 < interval {
		interval = exitGrace / 4
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-d.done:
			return
		case <-ticker.C:
			running := d.hub != nil && d.hub.sup != nil && d.hub.sup.hasRunningRuntimes()
			d.mu.Lock()
			if running {
				d.lastActive = time.Now()
			}
			shouldExit := false
			if !running && d.clients == 0 {
				elapsed := time.Since(d.lastActive)
				if d.exitWhenIdle && d.hadClient && elapsed >= exitGrace {
					shouldExit = true
				} else if d.idleTimeout > 0 && elapsed >= d.idleTimeout {
					shouldExit = true
				}
			}
			d.mu.Unlock()
			if shouldExit {
				d.Close()
				return
			}
		}
	}
}

// activityStream keeps the daemon's idle bookkeeping honest: the hub's read
// loop consumes through this wrapper, so any frame arriving counts as
// activity and extends the idle window. The buffered reader travels with the
// wrapper so the auth handshake's over-read stays in the stream.
type activityStream struct {
	io.ReadWriteCloser
	daemon *Daemon
	reader *bufio.Reader
}

func (c *activityStream) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if n > 0 {
		c.daemon.mu.Lock()
		c.daemon.lastActive = time.Now()
		c.daemon.mu.Unlock()
	}
	return n, err
}

func (c *activityStream) SetWriteDeadline(t time.Time) error {
	if dl, ok := c.ReadWriteCloser.(writeDeadliner); ok {
		return dl.SetWriteDeadline(t)
	}
	return nil
}

// HubDir is the hub's runtime directory under the golemmus data dir; the
// socket and token file live there with 0700/0600 permissions.
func HubDir() string {
	return filepath.Join(os.ExpandEnv("$HOME"), ".local", "share", "golemmus", "hub")
}

// DefaultSocketPath is the unix socket a hub daemon listens on when no
// --socket or --listen is given.
func DefaultSocketPath() string {
	return filepath.Join(HubDir(), "hub.sock")
}

// DefaultTokenPath is the create-if-missing hub token file, stable across
// daemon restarts.
func DefaultTokenPath() string {
	return filepath.Join(HubDir(), "token")
}

// ResolveToken applies the token precedence chain: an explicit flag token
// wins, then the config file's hub.token, then the shared token file —
// created with 0600 on first use and reused verbatim afterwards.
func ResolveToken(flagToken, configToken string) (string, error) {
	if flagToken != "" {
		return flagToken, nil
	}
	if configToken != "" {
		return configToken, nil
	}
	return EnsureTokenFile(DefaultTokenPath())
}

// EnsureTokenFile reads the token file, generating a 256-bit token into it
// (0600 file, 0700 directory) when it does not exist yet.
func EnsureTokenFile(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil {
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("hub token file %s is empty", path)
		}
		return token, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read hub token file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", fmt.Errorf("create hub directory: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate hub token: %w", err)
	}
	token := hex.EncodeToString(raw)
	if err := os.WriteFile(path, append([]byte(token), '\n'), 0600); err != nil {
		return "", fmt.Errorf("write hub token file: %w", err)
	}
	_ = os.Chmod(path, 0600)
	return token, nil
}

// DaemonOptions carries the hub daemon command surface; the golemmus-hub
// binary and the `golemmus hub` subcommand build the same daemon from it.
type DaemonOptions struct {
	SocketPath  string
	ListenAddr  string
	Token       string
	ConfigToken string
	WorkDir      string
	IdleTimeout  time.Duration
	ExitWhenIdle bool
	// DetachGrace overrides how long an unattached session runtime stays
	// alive holding its lease (zero: hub.DefaultDetachGrace).
	DetachGrace time.Duration
	// ProxyURL / ProxyAPIKey fetch the daemon's provider configuration from
	// a provider proxy at startup (pkg/hub daemon_proxy.go), replacing the
	// config file's providers the way the client path used to.
	ProxyURL    string
	ProxyAPIKey string
	// ExecutorRunner overrides the daemon-side SSH runner used for remote
	// executors (nil: the real ssh command runner). Smoke tests inject a
	// fake runner so the executor flow needs no sshd.
	ExecutorRunner ssh.Runner
	// DefaultLocalExecutor skips the default Light Sandbox executor and starts
	// new sessions on the local executor instead. Production default is false;
	// can also be enabled via GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR=1/true.
	DefaultLocalExecutor bool
	Logger               *slog.Logger
	// OnServe, when non-nil, runs concurrently alongside ServeListener once
	// the daemon is ready (used by `golemmus-hub serve` to run the HTTP/WS
	// server on the same Daemon). If either side exits, the other is cancelled.
	OnServe func(ctx context.Context, d *Daemon) error
}

// ServeDaemon wires the full daemon: persistence-bound runtime, agent from
// the application config, transport listener (stale socket removed, live one
// reported), and the serve loop until the context ends or the hub shuts down.
func ServeDaemon(ctx context.Context, opts DaemonOptions) error {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	token := opts.Token
	if token == "" {
		token = opts.ConfigToken
	}
	if token == "" {
		resolved, err := EnsureTokenFile(DefaultTokenPath())
		if err != nil {
			return err
		}
		token = resolved
	}

	cfg, err := config.Load(filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml"))
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("load config: %w", err)
		}
		cfg = nil
	}
	// Phase 5: the daemon owns provider-proxy wiring. The --proxy-url /
	// --proxy-api-key flags (forwarded by the TUI's autostart) are consumed
	// here, before the supervisor builds any agent.
	cfg, err = applyDaemonProxyConfig(ctx, cfg, opts.ProxyURL, opts.ProxyAPIKey)
	if err != nil {
		return fmt.Errorf("load provider proxy configuration: %w", err)
	}

	dataDir := filepath.Join(os.ExpandEnv("$HOME"), ".local", "share", "golemmus")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return fmt.Errorf("create golemmus data directory: %w", err)
	}
	database, err := db.InitDB(filepath.Join(dataDir, "golemmus.db"))
	if err != nil {
		return fmt.Errorf("open hub database: %w", err)
	}
	if sqlDB, sqlErr := database.DB.DB(); sqlErr == nil {
		defer sqlDB.Close()
	}
	// The hub is the database owner on the TUI path, so periodic backups run
	// here rather than in the client process.
	backupPolicy := config.DefaultBackupPolicy()
	if cfg != nil {
		backupPolicy, err = cfg.BackupPolicy()
		if err != nil {
			return fmt.Errorf("invalid backup configuration: %w", err)
		}
	}
	backupScheduler := db.StartBackupScheduler(database, db.BackupOptions{
		Directory: filepath.Join(dataDir, "backups"),
		Keep:      backupPolicy.Keep,
	}, backupPolicy.Interval, func(backupErr error) {
		logger.Warn("database backup failed", "error", backupErr)
	})
	defer backupScheduler.Stop()

	workDir := opts.WorkDir
	if workDir == "" {
		workDir = dataDir
	}

	sup := newSupervisor(supervisorConfig{
		Context:              ctx,
		AppConfig:            cfg,
		DB:                   database,
		Logger:               logger,
		WorkDir:              workDir,
		DetachGrace:          opts.DetachGrace,
		ExecutorRunner:       opts.ExecutorRunner,
		DefaultLocalExecutor: resolveDefaultLocalExecutor(opts),
	})
	h, err := sup.newHub()
	if err != nil {
		return err
	}
	d := NewDaemonWithOptions(h, token, opts.IdleTimeout, opts.ExitWhenIdle)

	ln, err := listenDaemonTransport(opts)
	if err != nil {
		d.Close()
		return err
	}
	logger.Info("hub daemon listening",
		"socket", transportLabel(opts, ln), "work_dir", workDir,
		"idle_timeout", opts.IdleTimeout.String())
	if opts.OnServe == nil {
		serveErr := d.ServeListener(ctx, ln)
		d.Close()
		return serveErr
	}
	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()

	errCh := make(chan error, 2)
	go func() {
		errCh <- d.ServeListener(serveCtx, ln)
	}()
	go func() {
		errCh <- opts.OnServe(serveCtx, d)
	}()

	firstErr := <-errCh
	serveCancel()
	d.Close()
	secondErr := <-errCh
	if firstErr != nil {
		return firstErr
	}
	return secondErr
}

// listenDaemonTransport opens the unix socket (creating the 0700 directory,
// removing a stale socket, refusing to pre-empt a live hub) or the TCP listen
// address; the socket file is chmod-ed to 0600.
func listenDaemonTransport(opts DaemonOptions) (net.Listener, error) {
	if opts.ListenAddr != "" {
		return net.Listen("tcp", opts.ListenAddr)
	}
	socketPath := opts.SocketPath
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0700); err != nil {
		return nil, fmt.Errorf("create hub socket directory: %w", err)
	}
	if _, err := os.Stat(socketPath); err == nil {
		if socketIsLive(socketPath) {
			return nil, fmt.Errorf("%w: a hub is already listening on %s", ErrHubAlreadyRunning, socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("remove stale hub socket: %w", err)
		}
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod hub socket: %w", err)
	}
	return ln, nil
}

func socketIsLive(socketPath string) bool {
	conn, err := net.DialTimeout("unix", socketPath, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func transportLabel(opts DaemonOptions, ln net.Listener) string {
	if opts.ListenAddr != "" {
		return ln.Addr().String()
	}
	if opts.SocketPath != "" {
		return opts.SocketPath
	}
	return DefaultSocketPath()
}

func resolveDefaultLocalExecutor(opts DaemonOptions) bool {
	return opts.DefaultLocalExecutor || envTruthy("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR")
}

func envTruthy(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
