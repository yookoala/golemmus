package executor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/tool"
)

type rpcResult struct {
	response rpcResponse
	err      error
}

type rpcError struct{ message string }

func (e *rpcError) Error() string { return e.message }

// RemoteClient multiplexes JSON-RPC requests over one stream connection.
type RemoteClient struct {
	conn        io.ReadWriteCloser
	writeMu     sync.Mutex
	pendingMu   sync.Mutex
	pending     map[string]chan rpcResult
	nextID      atomic.Uint64
	closed      chan struct{}
	closeOnce   sync.Once
	terminalErr error
}

// ConnectRemote opens a stream and verifies that the peer responds to ping.
func ConnectRemote(ctx context.Context, dialer StreamDialer) (*RemoteClient, PingResult, error) {
	if dialer == nil {
		return nil, PingResult{}, errors.New("remote stream dialer is nil")
	}
	conn, err := dialer(ctx)
	if err != nil {
		return nil, PingResult{}, err
	}
	client := newRemoteClient(conn)
	var ping PingResult
	if err := client.call(ctx, "ping", struct{}{}, &ping); err != nil {
		_ = client.Close()
		return nil, PingResult{}, err
	}
	return client, ping, nil
}

func newRemoteClient(conn io.ReadWriteCloser) *RemoteClient {
	client := &RemoteClient{
		conn:    conn,
		pending: make(map[string]chan rpcResult),
		closed:  make(chan struct{}),
	}
	go client.readResponses()
	return client
}

func (c *RemoteClient) readResponses() {
	reader := bufio.NewReader(c.conn)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var response rpcResponse
			if decodeErr := json.Unmarshal(line, &response); decodeErr != nil {
				c.terminate(fmt.Errorf("decode RPC response: %w", decodeErr))
				return
			}
			c.pendingMu.Lock()
			waiter := c.pending[response.ID]
			delete(c.pending, response.ID)
			c.pendingMu.Unlock()
			if waiter != nil {
				waiter <- rpcResult{response: response}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.terminate(err)
			} else {
				c.terminate(io.EOF)
			}
			return
		}
	}
}

func (c *RemoteClient) terminate(err error) {
	c.closeOnce.Do(func() {
		if err == nil {
			err = io.ErrClosedPipe
		}
		c.pendingMu.Lock()
		c.terminalErr = err
		close(c.closed)
		for id, waiter := range c.pending {
			delete(c.pending, id)
			waiter <- rpcResult{err: err}
		}
		c.pendingMu.Unlock()
	})
}

func (c *RemoteClient) Close() error {
	err := c.conn.Close()
	c.terminate(io.ErrClosedPipe)
	return err
}

func (c *RemoteClient) call(ctx context.Context, method string, params any, result any) error {
	encodedParams, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("encode %s params: %w", method, err)
	}
	id := strconv.FormatUint(c.nextID.Add(1), 10)
	request := rpcRequest{ID: id, Method: method, Params: encodedParams}
	encoded, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode %s request: %w", method, err)
	}
	encoded = append(encoded, '\n')
	waiter := make(chan rpcResult, 1)
	c.pendingMu.Lock()
	select {
	case <-c.closed:
		err := c.terminalErr
		c.pendingMu.Unlock()
		if err == nil {
			err = io.ErrClosedPipe
		}
		return err
	default:
	}
	c.pending[id] = waiter
	c.pendingMu.Unlock()
	c.writeMu.Lock()
	_, writeErr := writeAll(c.conn, encoded)
	c.writeMu.Unlock()
	if writeErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		c.terminate(writeErr)
		return writeErr
	}
	select {
	case outcome := <-waiter:
		if outcome.err != nil {
			return outcome.err
		}
		if outcome.response.Error != "" {
			return &rpcError{message: outcome.response.Error}
		}
		if result == nil || len(outcome.response.Result) == 0 {
			return nil
		}
		if err := json.Unmarshal(outcome.response.Result, result); err != nil {
			return fmt.Errorf("decode %s result: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ctx.Err()
	case <-c.closed:
		c.pendingMu.Lock()
		err := c.terminalErr
		c.pendingMu.Unlock()
		if err == nil {
			err = io.ErrClosedPipe
		}
		return err
	}
}

func (c *RemoteClient) ListSessions(ctx context.Context) ([]SessionSummary, error) {
	var result []SessionSummary
	err := c.call(ctx, "list_sessions", struct{}{}, &result)
	return result, err
}

func (c *RemoteClient) CreateSession(ctx context.Context, agentID, password, workDir string) (SessionSummary, error) {
	var result SessionSummary
	err := c.call(ctx, "create_session", createSessionParams{AgentID: agentID, Password: password, WorkDir: workDir}, &result)
	return result, err
}

func (c *RemoteClient) AttachSession(ctx context.Context, sessionID, agentID, password string) (SessionSummary, error) {
	var result SessionSummary
	err := c.call(ctx, "attach_session", sessionCredentials{SessionID: sessionID, AgentID: agentID, Password: password}, &result)
	return result, err
}

func (c *RemoteClient) CloseSession(ctx context.Context, sessionID, agentID, password string) error {
	return c.call(ctx, "close_session", closeSessionParams{sessionCredentials: sessionCredentials{SessionID: sessionID, AgentID: agentID, Password: password}}, nil)
}

func (c *RemoteClient) ListDirectories(ctx context.Context, prefix string) ([]string, bool, error) {
	var result directoryResult
	err := c.call(ctx, "list_dirs", directoryParams{Prefix: prefix}, &result)
	return result.Entries, result.ExactExists, err
}

func (c *RemoteClient) MakeDirectory(ctx context.Context, path string) error {
	return c.call(ctx, "mkdir", directoryParams{Path: path}, nil)
}

func (c *RemoteClient) executeTool(ctx context.Context, params execToolParams) (ToolResult, error) {
	var result ToolResult
	err := c.call(ctx, "exec_tool", params, &result)
	return result, err
}

func (c *RemoteClient) cancelCall(ctx context.Context, params cancelCallParams) error {
	var canceled bool
	return c.call(ctx, "cancel_call", params, &canceled)
}

func (c *RemoteClient) startBash(ctx context.Context, params startBashParams) (string, error) {
	var result startBashResult
	if err := c.call(ctx, "start_bash", params, &result); err != nil {
		return "", err
	}
	return result.JobID, nil
}

func (c *RemoteClient) readBash(ctx context.Context, params readBashParams) (BashJobSnapshot, error) {
	var result BashJobSnapshot
	err := c.call(ctx, "read_bash", params, &result)
	return result, err
}

func (c *RemoteClient) terminateBash(ctx context.Context, params terminateBashParams) error {
	return c.call(ctx, "terminate_bash", params, nil)
}

// StreamDialer creates a fresh transport stream, normally an SSH stdio bridge.
type StreamDialer func(ctx context.Context) (io.ReadWriteCloser, error)

// RemoteExecutor executes workspace tools in an authenticated daemon session.
type RemoteExecutor struct {
	identity    Identity
	session     SessionSummary
	password    string
	dialer      StreamDialer
	reconnectMu sync.Mutex
	mu          sync.RWMutex
	client      *RemoteClient
}

func NewRemoteExecutor(identity Identity, session SessionSummary, password string, dialer StreamDialer, initialClient *RemoteClient) *RemoteExecutor {
	if identity.WorkDir == "" {
		identity.WorkDir = session.WorkDir
	}
	return &RemoteExecutor{identity: identity, session: session, password: password, dialer: dialer, client: initialClient}
}

func (e *RemoteExecutor) Identity() Identity { return e.identity }

func (e *RemoteExecutor) ExecuteWorkspaceTool(ctx context.Context, name, input string) (tool.ToolExecutionResult, error) {
	result, err := e.ExecuteTool(ctx, ToolRequest{
		ToolName: name,
		Input:    input,
		WorkDir:  tool.WorkDirFrom(ctx),
		Security: securitySnapshot(tool.SecurityContextFrom(ctx)),
	})
	return tool.ToolExecutionResult(result), err
}

func (e *RemoteExecutor) ExecuteTool(ctx context.Context, req ToolRequest) (ToolResult, error) {
	if !tool.IsWorkspaceTool(req.ToolName) {
		return ToolResult{}, fmt.Errorf("tool %q is not a workspace tool", req.ToolName)
	}
	e.mu.RLock()
	session := e.session
	e.mu.RUnlock()
	params := execToolParams{
		sessionCredentials: sessionCredentials{SessionID: session.SessionID, AgentID: session.AgentID, Password: e.password},
		CallID:             uuid.NewString(),
		ToolName:           req.ToolName,
		Input:              req.Input,
		WorkDir:            req.WorkDir,
		Security:           req.Security,
	}
	for attempt := 0; attempt < 2; attempt++ {
		client, err := e.currentClient(ctx)
		if err != nil {
			return ToolResult{}, err
		}
		type outcome struct {
			result ToolResult
			err    error
		}
		completed := make(chan outcome, 1)
		go func() {
			result, err := client.executeTool(ctx, params)
			completed <- outcome{result: result, err: err}
		}()
		select {
		case outcome := <-completed:
			if outcome.err == nil {
				return outcome.result, nil
			}
			if ctx.Err() != nil {
				return ToolResult{}, ctx.Err()
			}
			var remoteErr *rpcError
			if errors.As(outcome.err, &remoteErr) || attempt == 1 || e.dialer == nil {
				return ToolResult{}, outcome.err
			}
			if err := e.reconnectIfCurrent(ctx, client); err != nil {
				return ToolResult{}, errors.Join(outcome.err, err)
			}
		case <-ctx.Done():
			cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			go func(client *RemoteClient) {
				defer cancel()
				cancelParams := cancelCallParams{
					sessionCredentials: params.sessionCredentials,
					CallID:             params.CallID,
				}
				if err := client.cancelCall(cancelCtx, cancelParams); err == nil {
					return
				}
				if e.reconnectIfCurrent(cancelCtx, client) != nil {
					return
				}
				if fresh, err := e.currentClient(cancelCtx); err == nil {
					_ = fresh.cancelCall(cancelCtx, cancelParams)
				}
			}(client)
			return ToolResult{}, ctx.Err()
		}
	}
	return ToolResult{}, errors.New("remote tool execution failed")
}

func (e *RemoteExecutor) currentClient(ctx context.Context) (*RemoteClient, error) {
	e.reconnectMu.Lock()
	defer e.reconnectMu.Unlock()
	e.mu.RLock()
	client := e.client
	e.mu.RUnlock()
	if client != nil {
		return client, nil
	}
	if err := e.reconnectLocked(ctx); err != nil {
		return nil, err
	}
	e.mu.RLock()
	client = e.client
	e.mu.RUnlock()
	if client == nil {
		return nil, errors.New("remote client is unavailable")
	}
	return client, nil
}

func (e *RemoteExecutor) reconnectIfCurrent(ctx context.Context, failed *RemoteClient) error {
	e.reconnectMu.Lock()
	defer e.reconnectMu.Unlock()
	e.mu.RLock()
	current := e.client
	e.mu.RUnlock()
	if current != nil && current != failed {
		return nil
	}
	return e.reconnectLocked(ctx)
}

func (e *RemoteExecutor) reconnectLocked(ctx context.Context) error {
	if e.dialer == nil {
		return errors.New("remote stream dialer is nil")
	}
	client, _, err := ConnectRemote(ctx, e.dialer)
	if err != nil {
		return err
	}
	e.mu.RLock()
	previousSession := e.session
	e.mu.RUnlock()
	session, err := client.AttachSession(ctx, previousSession.SessionID, previousSession.AgentID, e.password)
	if err != nil {
		_ = client.Close()
		return err
	}
	e.mu.Lock()
	old := e.client
	e.client = client
	e.session = session
	e.mu.Unlock()
	if old != nil && old != client {
		_ = old.Close()
	}
	return nil
}

func (e *RemoteExecutor) ListDirectories(ctx context.Context, prefix string) ([]string, bool, error) {
	client, err := e.currentClient(ctx)
	if err != nil {
		return nil, false, err
	}
	return client.ListDirectories(ctx, prefix)
}

func (e *RemoteExecutor) MakeDirectory(ctx context.Context, path string) error {
	client, err := e.currentClient(ctx)
	if err != nil {
		return err
	}
	return client.MakeDirectory(ctx, path)
}

func (e *RemoteExecutor) sessionCreds() sessionCredentials {
	e.mu.RLock()
	session := e.session
	e.mu.RUnlock()
	return sessionCredentials{
		SessionID: session.SessionID,
		AgentID:   session.AgentID,
		Password:  e.password,
	}
}

func (e *RemoteExecutor) StartBash(ctx context.Context, req BashStartRequest) (string, error) {
	params := startBashParams{
		sessionCredentials: e.sessionCreds(),
		Command:            req.Command,
		WorkDir:            req.WorkDir,
		Security:           req.Security,
	}
	if params.Security == nil {
		params.Security = SecuritySnapshotFromContext(ctx)
	}
	for attempt := 0; attempt < 2; attempt++ {
		client, err := e.currentClient(ctx)
		if err != nil {
			return "", err
		}
		jobID, err := client.startBash(ctx, params)
		if err == nil {
			return jobID, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var remoteErr *rpcError
		if errors.As(err, &remoteErr) || attempt == 1 || e.dialer == nil {
			return "", err
		}
		if recErr := e.reconnectIfCurrent(ctx, client); recErr != nil {
			return "", errors.Join(err, recErr)
		}
	}
	return "", errors.New("remote start_bash failed")
}

func (e *RemoteExecutor) ReadBash(ctx context.Context, jobID string, fromSeq int64, wait time.Duration) (BashJobSnapshot, error) {
	params := readBashParams{
		sessionCredentials: e.sessionCreds(),
		JobID:              jobID,
		FromSeq:            fromSeq,
		WaitMS:             wait.Milliseconds(),
	}
	for attempt := 0; attempt < 2; attempt++ {
		client, err := e.currentClient(ctx)
		if err != nil {
			return BashJobSnapshot{}, err
		}
		snap, err := client.readBash(ctx, params)
		if err == nil {
			return snap, nil
		}
		if ctx.Err() != nil {
			return BashJobSnapshot{}, ctx.Err()
		}
		var remoteErr *rpcError
		if errors.As(err, &remoteErr) || attempt == 1 || e.dialer == nil {
			return BashJobSnapshot{}, err
		}
		if recErr := e.reconnectIfCurrent(ctx, client); recErr != nil {
			return BashJobSnapshot{}, errors.Join(err, recErr)
		}
	}
	return BashJobSnapshot{}, errors.New("remote read_bash failed")
}

func (e *RemoteExecutor) TerminateBash(ctx context.Context, jobID string) error {
	params := terminateBashParams{
		sessionCredentials: e.sessionCreds(),
		JobID:              jobID,
	}
	for attempt := 0; attempt < 2; attempt++ {
		client, err := e.currentClient(ctx)
		if err != nil {
			return err
		}
		err = client.terminateBash(ctx, params)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var remoteErr *rpcError
		if errors.As(err, &remoteErr) || attempt == 1 || e.dialer == nil {
			return err
		}
		if recErr := e.reconnectIfCurrent(ctx, client); recErr != nil {
			return errors.Join(err, recErr)
		}
	}
	return errors.New("remote terminate_bash failed")
}

func (e *RemoteExecutor) Close() error {
	e.mu.Lock()
	client := e.client
	e.client = nil
	e.mu.Unlock()
	if client != nil {
		return client.Close()
	}
	return nil
}
