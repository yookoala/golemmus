package executor

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/tool"
)

const maxBufferedCalls = 128

type daemonSession struct {
	mu            sync.Mutex
	summary       SessionSummary
	closed        bool
	salt          string
	passwordHash  [sha256.Size]byte
	calls         map[string]*daemonCall
	pendingCancel map[string]time.Time
	bashRunner    *LocalBashRunner
}

type daemonCall struct {
	done      chan struct{}
	cancel    context.CancelFunc
	result    ToolResult
	completed time.Time
}

// Daemon owns in-memory executor sessions and serves the JSON-RPC stream
// protocol over any read/write/close stream.
type Daemon struct {
	version     string
	idleTimeout time.Duration
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	closeOnce   sync.Once
	mu          sync.RWMutex
	sessions    map[string]*daemonSession
	connections map[uint64]io.ReadWriteCloser
	clients     int
	nextClient  uint64
	activeCalls int
	lastActive  time.Time
}

func NewDaemon(version string, idleTimeout time.Duration) *Daemon {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		version:     version,
		idleTimeout: idleTimeout,
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
		sessions:    make(map[string]*daemonSession),
		connections: make(map[uint64]io.ReadWriteCloser),
		lastActive:  time.Now(),
	}
	if idleTimeout > 0 {
		go d.watchIdle()
	}
	return d
}

// Close stops the daemon and cancels all active tool executions.
func (d *Daemon) Close() error {
	d.closeOnce.Do(func() {
		close(d.done)
		d.cancel()
		d.mu.RLock()
		sessions := make([]*daemonSession, 0, len(d.sessions))
		for _, session := range d.sessions {
			sessions = append(sessions, session)
		}
		d.mu.RUnlock()
		for _, session := range sessions {
			session.mu.Lock()
			for _, call := range session.calls {
				if call.cancel != nil {
					call.cancel()
				}
			}
			runner := session.bashRunner
			session.mu.Unlock()
			if runner != nil {
				_ = runner.Close()
			}
		}
		d.mu.Lock()
		connections := make([]io.ReadWriteCloser, 0, len(d.connections))
		for _, conn := range d.connections {
			connections = append(connections, conn)
		}
		d.mu.Unlock()
		for _, conn := range connections {
			_ = conn.Close()
		}
	})
	return nil
}

// ServeListener accepts connections until the listener closes or the daemon
// reaches its configured idle timeout.
func (d *Daemon) ServeListener(ctx context.Context, listener net.Listener) error {
	stopListener := make(chan struct{})
	defer close(stopListener)
	go func() {
		select {
		case <-d.done:
			_ = listener.Close()
		case <-ctx.Done():
			_ = listener.Close()
		case <-stopListener:
		}
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-d.done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			default:
				return err
			}
		}
		go d.ServeConn(conn)
	}
}

// ServeConn serves requests from one JSON-RPC stream until it is closed.
func (d *Daemon) ServeConn(conn io.ReadWriteCloser) {
	d.mu.Lock()
	d.clients++
	d.nextClient++
	clientID := d.nextClient
	d.connections[clientID] = conn
	d.lastActive = time.Now()
	d.mu.Unlock()
	defer func() {
		_ = conn.Close()
		d.mu.Lock()
		d.clients--
		delete(d.connections, clientID)
		d.lastActive = time.Now()
		d.mu.Unlock()
	}()

	var writeMu sync.Mutex
	writeResponse := func(response rpcResponse) {
		data, err := json.Marshal(response)
		if err != nil {
			return
		}
		data = append(data, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = writeAll(conn, data)
	}

	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var request rpcRequest
			if decodeErr := json.Unmarshal(line, &request); decodeErr != nil {
				writeResponse(rpcResponse{Error: "invalid request: " + decodeErr.Error()})
			} else {
				go func(request rpcRequest) {
					result, callErr := d.handleRequest(request)
					response := rpcResponse{ID: request.ID}
					if callErr != nil {
						response.Error = callErr.Error()
					} else if result != nil {
						response.Result, _ = json.Marshal(result)
					}
					writeResponse(response)
				}(request)
			}
		}
		if err != nil {
			return
		}
	}
}

func (d *Daemon) handleRequest(request rpcRequest) (any, error) {
	if d.ctx.Err() != nil {
		return nil, errors.New("executor daemon is closed")
	}
	switch request.Method {
	case "ping":
		home, _ := os.UserHomeDir()
		return PingResult{Version: d.version, OS: runtime.GOOS, Arch: runtime.GOARCH, HomeDir: home}, nil
	case "list_sessions":
		return d.listSessions(), nil
	case "create_session":
		var params createSessionParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return d.createSession(params)
	case "attach_session":
		var params sessionCredentials
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		session, err := d.authenticatedSession(params)
		if err != nil {
			return nil, err
		}
		return session.sessionSummary(), nil
	case "close_session":
		var params closeSessionParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return nil, d.closeSession(params.sessionCredentials)
	case "list_dirs":
		var params directoryParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		entries, exact, err := listDirectories(params.Prefix)
		return directoryResult{Entries: entries, ExactExists: exact}, err
	case "mkdir":
		var params directoryParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		path, err := expandHome(params.Path)
		if err != nil {
			return nil, err
		}
		return nil, os.MkdirAll(path, 0755)
	case "exec_tool":
		var params execToolParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return d.executeTool(params)
	case "cancel_call":
		var params cancelCallParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return d.cancelCall(params)
	case "start_bash":
		var params startBashParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return d.startBash(params)
	case "read_bash":
		var params readBashParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return d.readBash(params)
	case "terminate_bash":
		var params terminateBashParams
		if err := decodeParams(request.Params, &params); err != nil {
			return nil, err
		}
		return nil, d.terminateBash(params)
	default:
		return nil, fmt.Errorf("unknown RPC method %q", request.Method)
	}
}

func (d *Daemon) createSession(params createSessionParams) (SessionSummary, error) {
	if params.AgentID == "" {
		return SessionSummary{}, errors.New("agent_id is required")
	}
	if params.Password == "" {
		return SessionSummary{}, errors.New("password is required")
	}
	if params.WorkDir == "" {
		return SessionSummary{}, errors.New("work_dir is required")
	}
	workDir, err := expandHome(params.WorkDir)
	if err != nil {
		return SessionSummary{}, err
	}
	workDir, err = filepath.Abs(workDir)
	if err != nil {
		return SessionSummary{}, err
	}
	info, err := os.Stat(workDir)
	if err != nil {
		return SessionSummary{}, fmt.Errorf("validate work directory: %w", err)
	}
	if !info.IsDir() {
		return SessionSummary{}, fmt.Errorf("work directory %q is not a directory", workDir)
	}
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		return SessionSummary{}, fmt.Errorf("generate session salt: %w", err)
	}
	salt := hex.EncodeToString(saltBytes)
	session := &daemonSession{
		summary: SessionSummary{
			SessionID: uuid.NewString(),
			AgentID:   params.AgentID,
			WorkDir:   workDir,
			UpdatedAt: time.Now().UTC(),
		},
		salt:          salt,
		passwordHash:  hashPassword(salt, params.Password),
		calls:         make(map[string]*daemonCall),
		pendingCancel: make(map[string]time.Time),
		bashRunner:    NewLocalBashRunner(workDir),
	}
	d.mu.Lock()
	d.sessions[session.summary.SessionID] = session
	d.lastActive = time.Now()
	d.mu.Unlock()
	return session.sessionSummary(), nil
}

func (d *Daemon) listSessions() []SessionSummary {
	d.mu.RLock()
	sessions := make([]*daemonSession, 0, len(d.sessions))
	for _, session := range d.sessions {
		sessions = append(sessions, session)
	}
	d.mu.RUnlock()
	result := make([]SessionSummary, 0, len(sessions))
	for _, session := range sessions {
		result = append(result, session.sessionSummary())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].SessionID < result[j].SessionID })
	return result
}

func (d *Daemon) authenticatedSession(credentials sessionCredentials) (*daemonSession, error) {
	d.mu.RLock()
	session := d.sessions[credentials.SessionID]
	d.mu.RUnlock()
	if session == nil {
		return nil, errors.New("authentication failed")
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return nil, errors.New("authentication failed")
	}
	actual := hashPassword(session.salt, credentials.Password)
	if credentials.AgentID != session.summary.AgentID || subtle.ConstantTimeCompare(actual[:], session.passwordHash[:]) != 1 {
		return nil, errors.New("authentication failed")
	}
	session.summary.UpdatedAt = time.Now().UTC()
	d.touch()
	return session, nil
}

func hashPassword(salt, password string) [sha256.Size]byte {
	return sha256.Sum256([]byte(salt + ":" + password))
}

func (s *daemonSession) sessionSummary() SessionSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.summary
}

func (d *Daemon) closeSession(credentials sessionCredentials) error {
	session, err := d.authenticatedSession(credentials)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if d.sessions[credentials.SessionID] != session {
		d.mu.Unlock()
		return errors.New("authentication failed")
	}
	delete(d.sessions, credentials.SessionID)
	d.lastActive = time.Now()
	d.mu.Unlock()
	session.mu.Lock()
	session.closed = true
	for _, call := range session.calls {
		if call.cancel != nil {
			call.cancel()
		}
	}
	runner := session.bashRunner
	session.mu.Unlock()
	if runner != nil {
		_ = runner.Close()
	}
	return nil
}

func (d *Daemon) executeTool(params execToolParams) (ToolResult, error) {
	session, err := d.authenticatedSession(params.sessionCredentials)
	if err != nil {
		return ToolResult{}, err
	}
	if params.CallID == "" {
		return ToolResult{}, errors.New("call_id is required")
	}
	if !tool.IsWorkspaceTool(params.ToolName) {
		return ToolResult{}, fmt.Errorf("tool %q is not a workspace tool", params.ToolName)
	}

	session.mu.Lock()
	d.mu.RLock()
	activeSession := d.sessions[params.SessionID] == session
	d.mu.RUnlock()
	if session.closed || !activeSession {
		session.mu.Unlock()
		return ToolResult{}, errors.New("authentication failed")
	}
	if call, exists := session.calls[params.CallID]; exists {
		session.mu.Unlock()
		<-call.done
		return call.result, nil
	}
	callCtx, cancel := context.WithCancel(d.ctx)
	call := &daemonCall{done: make(chan struct{}), cancel: cancel}
	session.calls[params.CallID] = call
	if expiry, pending := session.pendingCancel[params.CallID]; pending {
		delete(session.pendingCancel, params.CallID)
		if time.Now().Before(expiry) {
			cancel()
		}
	}
	session.summary.ActiveCommands++
	session.summary.UpdatedAt = time.Now().UTC()
	session.mu.Unlock()
	d.mu.Lock()
	d.activeCalls++
	d.lastActive = time.Now()
	d.mu.Unlock()

	result, execErr := d.runWorkspaceTool(callCtx, session, params)
	if execErr != nil {
		result = ToolResult{Status: "error", Message: execErr.Error()}
	}
	session.mu.Lock()
	call.result = result
	call.completed = time.Now()
	call.cancel()
	call.cancel = nil
	session.summary.ActiveCommands--
	session.summary.UpdatedAt = time.Now().UTC()
	close(call.done)
	d.pruneCallsLocked(session)
	session.mu.Unlock()
	d.mu.Lock()
	d.activeCalls--
	d.lastActive = time.Now()
	d.mu.Unlock()
	return result, nil
}

func (d *Daemon) runWorkspaceTool(ctx context.Context, session *daemonSession, params execToolParams) (ToolResult, error) {
	workDir := session.sessionSummary().WorkDir
	toolCtx := tool.WithWorkDir(ctx, workDir)
	if params.Security != nil {
		security := params.Security.securityContext()
		for current := security; current != nil; current = current.Parent {
			current.WorkDir = workDir
		}
		toolCtx = tool.WithSecurityContext(toolCtx, security)
	}
	return executeLocalWorkspaceTool(toolCtx, params.ToolName, params.Input)
}

func (d *Daemon) pruneCallsLocked(session *daemonSession) {
	if len(session.calls) <= maxBufferedCalls {
		return
	}
	type completedCall struct {
		id   string
		time time.Time
	}
	var completed []completedCall
	for id, call := range session.calls {
		if call.completed.IsZero() {
			continue
		}
		completed = append(completed, completedCall{id: id, time: call.completed})
	}
	sort.Slice(completed, func(i, j int) bool { return completed[i].time.Before(completed[j].time) })
	for len(session.calls) > maxBufferedCalls && len(completed) > 0 {
		delete(session.calls, completed[0].id)
		completed = completed[1:]
	}
}

func (d *Daemon) cancelCall(params cancelCallParams) (bool, error) {
	if params.CallID == "" {
		return false, errors.New("call_id is required")
	}
	session, err := d.authenticatedSession(params.sessionCredentials)
	if err != nil {
		return false, err
	}
	session.mu.Lock()
	d.mu.RLock()
	activeSession := d.sessions[params.SessionID] == session
	d.mu.RUnlock()
	if session.closed || !activeSession {
		session.mu.Unlock()
		return false, errors.New("authentication failed")
	}
	call := session.calls[params.CallID]
	if call != nil && call.cancel != nil {
		call.cancel()
	} else if call == nil {
		now := time.Now()
		for callID, expiry := range session.pendingCancel {
			if now.After(expiry) {
				delete(session.pendingCancel, callID)
			}
		}
		if len(session.pendingCancel) < maxBufferedCalls {
			session.pendingCancel[params.CallID] = now.Add(time.Minute)
		}
	}
	session.mu.Unlock()
	return true, nil
}

func (d *Daemon) startBash(params startBashParams) (startBashResult, error) {
	session, err := d.authenticatedSession(params.sessionCredentials)
	if err != nil {
		return startBashResult{}, err
	}
	workDir := session.sessionSummary().WorkDir
	if params.WorkDir != "" {
		workDir = params.WorkDir
	}
	jobID, err := session.bashRunner.StartBash(d.ctx, BashStartRequest{
		Command:  params.Command,
		WorkDir:  workDir,
		Security: params.Security,
	})
	if err != nil {
		return startBashResult{}, err
	}
	return startBashResult{JobID: jobID}, nil
}

func (d *Daemon) readBash(params readBashParams) (BashJobSnapshot, error) {
	session, err := d.authenticatedSession(params.sessionCredentials)
	if err != nil {
		return BashJobSnapshot{}, err
	}
	wait := time.Duration(params.WaitMS) * time.Millisecond
	return session.bashRunner.ReadBash(d.ctx, params.JobID, params.FromSeq, wait)
}

func (d *Daemon) terminateBash(params terminateBashParams) error {
	session, err := d.authenticatedSession(params.sessionCredentials)
	if err != nil {
		return err
	}
	return session.bashRunner.TerminateBash(d.ctx, params.JobID)
}

func (d *Daemon) touch() {
	d.mu.Lock()
	d.lastActive = time.Now()
	d.mu.Unlock()
}

func (d *Daemon) watchIdle() {
	interval := d.idleTimeout / 4
	if interval <= 0 || interval > 250*time.Millisecond {
		interval = 250 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-d.done:
			return
		case <-ticker.C:
			d.mu.RLock()
			idle := d.clients == 0 && d.activeCalls == 0 && time.Since(d.lastActive) >= d.idleTimeout
			d.mu.RUnlock()
			if idle {
				_ = d.Close()
				return
			}
		}
	}
}

func decodeParams(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return errors.New("missing params")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	return nil
}

func writeAll(writer io.Writer, data []byte) (int, error) {
	total := 0
	for len(data) > 0 {
		written, err := writer.Write(data)
		total += written
		data = data[written:]
		if err != nil {
			return total, err
		}
		if written == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}
