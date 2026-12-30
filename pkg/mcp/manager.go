package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/tool"
)

// ServerState represents the lifecycle state of a configured MCP server.
// Corresponds to MCPManager.tla ServerStates plus "disabled" for enabled:false configs.
type ServerState string

const (
	StateDisconnected ServerState = "disconnected"
	StateConnecting   ServerState = "connecting"
	StateConnected    ServerState = "connected"
	StateFailed       ServerState = "failed"
	StateClosed       ServerState = "closed"
	StateDisabled     ServerState = "disabled"
)

// ServerStatus is an immutable snapshot of a single MCP server's status.
type ServerStatus struct {
	Name       string      `json:"name"`
	Transport  string      `json:"transport"`
	State      ServerState `json:"state"`
	ToolCount  int         `json:"tool_count"`
	LastError  string      `json:"last_error,omitempty"`
	AlwaysLoad bool        `json:"always_load,omitempty"`
	Enabled    bool        `json:"enabled"`
}

// RegisteredMCPTool pairs an adapted tool.Tool with its MCP origin metadata.
type RegisteredMCPTool struct {
	Server     string
	AlwaysLoad bool
	Tool       tool.Tool
}

type serverEntry struct {
	name           string
	cfg            config.MCPServerConfig
	transport      string
	enabled        bool
	alwaysLoad     bool
	timeout        time.Duration
	maxOutputBytes int

	state      ServerState
	generation uint64
	session    Session
	tools      []*ToolAdapter
	lastError  string
}

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithConnector overrides the Connector used by Manager (primarily for testing).
func WithConnector(c Connector) ManagerOption {
	return func(m *Manager) {
		if c != nil {
			m.connector = c
		}
	}
}

// WithLogger sets the structured logger used by Manager.
func WithLogger(l *slog.Logger) ManagerOption {
	return func(m *Manager) {
		if l != nil {
			m.logger = l
		}
	}
}

// Manager owns external MCP server connections and exposes their tools to
// golemmus agents. Its state transitions follow docs/specs/MCPManager.tla.
type Manager struct {
	mu        sync.RWMutex
	closed    bool
	started   bool
	connector Connector
	logger    *slog.Logger
	servers   map[string]*serverEntry
	listeners []func()

	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewManager constructs a Manager for the configured MCP servers.
// Call Start(ctx) to begin non-blocking connections.
func NewManager(cfg config.MCPConfig, opts ...ManagerOption) *Manager {
	m := &Manager{
		connector: &SDKConnector{},
		logger:    slog.Default(),
		servers:   make(map[string]*serverEntry, len(cfg.Servers)),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if sc, ok := m.connector.(*SDKConnector); ok && sc.Logger == nil {
		sc.Logger = m.logger
	}
	for name, scfg := range cfg.Servers {
		timeout, err := scfg.EffectiveTimeout()
		if err != nil {
			timeout = config.DefaultMCPTimeout
		}
		state := StateDisconnected
		enabled := scfg.IsEnabled()
		if !enabled {
			state = StateDisabled
		}
		m.servers[name] = &serverEntry{
			name:           name,
			cfg:            scfg,
			transport:      scfg.EffectiveTransport(),
			enabled:        enabled,
			alwaysLoad:     scfg.AlwaysLoad,
			timeout:        timeout,
			maxOutputBytes: scfg.EffectiveMaxOutputBytes(),
			state:          state,
		}
	}
	return m
}

// Start launches non-blocking, fault-isolated connection goroutines for all
// enabled MCP servers.
func (m *Manager) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed || m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.baseCtx, m.cancel = context.WithCancel(ctx)
	names := make([]string, 0, len(m.servers))
	for name, entry := range m.servers {
		if entry.enabled {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	m.wg.Add(len(names))
	baseCtx := m.baseCtx
	m.mu.Unlock()

	for _, name := range names {
		srvName := name
		go func() {
			defer m.wg.Done()
			_ = m.connectServer(baseCtx, srvName)
		}()
	}
}

// Reconnect reconnects a single named server, or all enabled servers when
// serverName is "" or "all".
func (m *Manager) Reconnect(ctx context.Context, serverName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	serverName = strings.TrimSpace(serverName)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return fmt.Errorf("MCP manager is closed")
	}
	if m.baseCtx == nil {
		m.baseCtx, m.cancel = context.WithCancel(context.Background())
		m.started = true
	}
	var targets []string
	if serverName == "" || serverName == "all" {
		for name, entry := range m.servers {
			if entry.enabled {
				targets = append(targets, name)
			}
		}
		sort.Strings(targets)
	} else {
		entry, ok := m.servers[serverName]
		if !ok {
			m.mu.Unlock()
			return fmt.Errorf("unknown MCP server %q", serverName)
		}
		if !entry.enabled {
			m.mu.Unlock()
			return fmt.Errorf("MCP server %q is disabled", serverName)
		}
		targets = []string{serverName}
	}
	m.wg.Add(len(targets))
	m.mu.Unlock()

	if len(targets) == 0 {
		return nil
	}
	if len(targets) == 1 {
		defer m.wg.Done()
		return m.connectServer(ctx, targets[0])
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, name := range targets {
		srvName := name
		wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer wg.Done()
			if err := m.connectServer(ctx, srvName); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", srvName, err))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (m *Manager) connectServer(ctx context.Context, name string) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return fmt.Errorf("MCP manager is closed")
	}
	entry, ok := m.servers[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("unknown MCP server %q", name)
	}
	if !entry.enabled {
		m.mu.Unlock()
		return fmt.Errorf("MCP server %q is disabled", name)
	}
	entry.generation++
	gen := entry.generation
	prevSession := entry.session
	entry.session = nil
	entry.tools = nil
	entry.lastError = ""
	entry.state = StateConnecting
	cfg := entry.cfg
	timeout := entry.timeout
	baseCtx := m.baseCtx
	m.mu.Unlock()

	if prevSession != nil {
		_ = prevSession.Close()
	}

	connectCtx, cancel := mergeContextWithTimeout(baseCtx, ctx, timeout)
	defer cancel()

	onChanged := func() {
		m.mu.RLock()
		if m.closed {
			m.mu.RUnlock()
			return
		}
		bctx := m.baseCtx
		m.wg.Add(1)
		m.mu.RUnlock()
		go func() {
			defer m.wg.Done()
			_ = m.refreshTools(bctx, name, gen)
		}()
	}

	sess, err := m.connector.Connect(connectCtx, name, cfg, onChanged)
	if err != nil {
		m.mu.Lock()
		if !m.closed && entry.generation == gen {
			entry.state = StateFailed
			entry.lastError = err.Error()
			entry.tools = nil
			entry.session = nil
		}
		m.mu.Unlock()
		m.notifyListeners()
		return err
	}

	m.mu.Lock()
	if m.closed || entry.generation != gen {
		m.mu.Unlock()
		_ = sess.Close()
		return fmt.Errorf("MCP server %q connection superseded or closed", name)
	}
	entry.session = sess
	entry.state = StateConnected
	entry.lastError = ""
	m.mu.Unlock()

	return m.refreshTools(ctx, name, gen)
}

func (m *Manager) refreshTools(ctx context.Context, name string, gen uint64) error {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return fmt.Errorf("MCP manager is closed")
	}
	entry, ok := m.servers[name]
	if !ok || entry.generation != gen || entry.state != StateConnected || entry.session == nil {
		m.mu.RUnlock()
		return nil
	}
	sess := entry.session
	timeout := entry.timeout
	maxOutputBytes := entry.maxOutputBytes
	baseCtx := m.baseCtx
	m.mu.RUnlock()

	listCtx, cancel := mergeContextWithTimeout(baseCtx, ctx, timeout)
	defer cancel()

	rawTools, err := sess.ListTools(listCtx)
	return m.applyRefresh(name, gen, rawTools, timeout, maxOutputBytes, err)
}

func (m *Manager) applyRefresh(name string, gen uint64, rawTools []*sdkmcp.Tool, timeout time.Duration, maxOutputBytes int, listErr error) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	entry, ok := m.servers[name]
	// Stale generation guard (MCPManager.tla: NoStaleGenerationOverwrite).
	if !ok || entry.generation != gen || entry.state != StateConnected {
		m.mu.Unlock()
		return nil
	}
	if listErr != nil {
		entry.lastError = fmt.Sprintf("list tools: %v", listErr)
		m.mu.Unlock()
		m.notifyListeners()
		return listErr
	}
	entry.tools = buildAdapters(m, name, rawTools, timeout, maxOutputBytes)
	entry.lastError = ""
	m.mu.Unlock()

	m.notifyListeners()
	return nil
}

// CallTool invokes a tool on a connected MCP server.
func (m *Manager) CallTool(ctx context.Context, serverName, rawToolName string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, fmt.Errorf("MCP manager is closed")
	}
	entry, ok := m.servers[serverName]
	if !ok {
		m.mu.RUnlock()
		return nil, fmt.Errorf("unknown MCP server %q", serverName)
	}
	if entry.state != StateConnected || entry.session == nil {
		state := entry.state
		m.mu.RUnlock()
		return nil, fmt.Errorf("MCP server %q is not connected (state: %s)", serverName, state)
	}
	sess := entry.session
	baseCtx := m.baseCtx
	m.mu.RUnlock()

	callCtx, cancel := mergeContext(baseCtx, ctx)
	defer cancel()

	return sess.CallTool(callCtx, rawToolName, args)
}

// Snapshot returns a sorted slice of current server statuses.
func (m *Manager) Snapshot() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.servers))
	for _, entry := range m.servers {
		out = append(out, ServerStatus{
			Name:       entry.name,
			Transport:  entry.transport,
			State:      entry.state,
			ToolCount:  len(entry.tools),
			LastError:  entry.lastError,
			AlwaysLoad: entry.alwaysLoad,
			Enabled:    entry.enabled,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// Tools returns all currently discovered MCP tools in deterministic order.
func (m *Manager) Tools() []RegisteredMCPTool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.servers))
	for name := range m.servers {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []RegisteredMCPTool
	for _, name := range names {
		entry := m.servers[name]
		if entry.state != StateConnected {
			continue
		}
		for _, adapter := range entry.tools {
			out = append(out, RegisteredMCPTool{
				Server:     entry.name,
				AlwaysLoad: entry.alwaysLoad,
				Tool:       adapter,
			})
		}
	}
	return out
}

// AlwaysLoadServers returns a sorted list of configured MCP server names that
// have always_load: true.
func (m *Manager) AlwaysLoadServers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var names []string
	for name, entry := range m.servers {
		if entry.enabled && entry.alwaysLoad {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// OnToolsChanged registers a callback invoked whenever any server's tool list
// or connection state updates.
func (m *Manager) OnToolsChanged(fn func()) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.listeners = append(m.listeners, fn)
	m.mu.Unlock()
}

func (m *Manager) notifyListeners() {
	m.mu.RLock()
	listeners := append([]func(){}, m.listeners...)
	m.mu.RUnlock()
	for _, fn := range listeners {
		fn()
	}
}

// Close shuts down the manager, cancels in-flight connects/calls, closes all
// sessions, and waits for background goroutines to exit.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	cancel := m.cancel
	sessions := make([]Session, 0, len(m.servers))
	for _, entry := range m.servers {
		if entry.session != nil {
			sessions = append(sessions, entry.session)
			entry.session = nil
		}
		entry.tools = nil
		entry.state = StateClosed
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	var errs []error
	for _, sess := range sessions {
		if err := sess.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	m.wg.Wait()
	return errors.Join(errs...)
}

func mergeContext(baseCtx, callCtx context.Context) (context.Context, context.CancelFunc) {
	if callCtx == nil {
		callCtx = context.Background()
	}
	if baseCtx == nil {
		return context.WithCancel(callCtx)
	}
	ctx, cancel := context.WithCancel(callCtx)
	stop := context.AfterFunc(baseCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func mergeContextWithTimeout(baseCtx, callCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	merged, cancelMerged := mergeContext(baseCtx, callCtx)
	if timeout <= 0 {
		return merged, cancelMerged
	}
	ctx, cancelTimeout := context.WithTimeout(merged, timeout)
	return ctx, func() {
		cancelTimeout()
		cancelMerged()
	}
}
