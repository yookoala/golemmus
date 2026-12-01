package tui

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// RemoteAgentClient is the TUI-side hub client: it multiplexes hub RPC over
// one stream connection in the executor remote style (pending-ID response
// demultiplexing) and additionally dispatches hub event notifications to
// Subscribe channels, so the existing agent event pipeline consumes hub
// events unchanged.
type RemoteAgentClient struct {
	conn      io.ReadWriteCloser
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan remoteOutcome
	nextID    atomic.Uint64
	closed    chan struct{}
	closeOnce sync.Once
	terminal  error

	eventMu       sync.Mutex
	eventSubs     map[chan *agent.Event]struct{}
	lastSeq       atomic.Uint64
	gapMu         sync.Mutex
	gapRetries    int
	attachOnce    sync.Once
	attachErr     error
	statusMu      sync.Mutex
	statusHandler func(wire.SessionStatus)
	baselineMu    sync.Mutex
	baseline      *wire.PrepareRestoreResult
}

type remoteOutcome struct {
	response wire.Response
	err      error
}

// remoteGapRetryBudget is how many event_gap notifications this client will
// answer with a re-subscribe before it gives up on the hub connection. It
// mirrors hub.MaxConnectionGapReports: the hub closes the connection after the
// same number of gaps.
const remoteGapRetryBudget = 1

// NewRemoteAgentClient starts reading hub frames from conn; the client owns
// the connection and closes pending calls when the stream ends.
func NewRemoteAgentClient(conn io.ReadWriteCloser) *RemoteAgentClient {
	client := &RemoteAgentClient{
		conn:      conn,
		pending:   make(map[string]chan remoteOutcome),
		closed:    make(chan struct{}),
		eventSubs: make(map[chan *agent.Event]struct{}),
	}
	go client.readFrames()
	return client
}

// SetSessionStatusHandler registers the callback for hub session_status
// notifications (persistence and lease errors). Only one handler is kept.
func (c *RemoteAgentClient) SetSessionStatusHandler(handler func(wire.SessionStatus)) {
	c.statusMu.Lock()
	c.statusHandler = handler
	c.statusMu.Unlock()
}

func (c *RemoteAgentClient) readFrames() {
	reader := bufio.NewReader(c.conn)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var frame struct {
				ID     string          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
			}
			if decodeErr := json.Unmarshal(line, &frame); decodeErr != nil {
				c.terminate(fmt.Errorf("decode hub frame: %w", decodeErr))
				return
			}
			if frame.Method != "" {
				c.dispatchNotification(frame.Method, frame.Params)
			} else {
				c.pendingMu.Lock()
				waiter := c.pending[frame.ID]
				delete(c.pending, frame.ID)
				c.pendingMu.Unlock()
				if waiter != nil {
					waiter <- remoteOutcome{response: wire.Response{ID: frame.ID, Result: frame.Result, Error: frame.Error}}
				} else {
					slog.Warn("hub response frame has no matching request", "request_id", frame.ID)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.terminate(io.EOF)
			} else {
				c.terminate(err)
			}
			return
		}
	}
}

func (c *RemoteAgentClient) dispatchNotification(method string, params json.RawMessage) {
	switch method {
	case wire.NotifyEvent:
		var frame wire.EventFrame
		if err := json.Unmarshal(params, &frame); err != nil {
			return
		}
		if frame.Seq != 0 {
			// An event_gap re-subscribe replays from the client's own last
			// delivered sequence; anything at or below it has already reached
			// the consumers.
			if frame.Seq <= c.lastSeq.Load() {
				return
			}
			c.lastSeq.Store(frame.Seq)
		}
		event := wire.EventOf(frame)
		c.eventMu.Lock()
		for subscriber := range c.eventSubs {
			select {
			case subscriber <- event:
			default:
			}
		}
		c.eventMu.Unlock()
	case wire.NotifyEventGap:
		var gap wire.EventGapParams
		if err := json.Unmarshal(params, &gap); err != nil {
			return
		}
		c.handleEventGap(gap)
	case wire.NotifySessionStatus:
		var status wire.SessionStatus
		if err := json.Unmarshal(params, &status); err != nil {
			return
		}
		c.statusMu.Lock()
		handler := c.statusHandler
		c.statusMu.Unlock()
		if handler != nil {
			handler(status)
		}
	}
}

// handleEventGap applies the client half of the slow-consumer contract: the
// first gap re-issues events_subscribe from the last sequence this client
// actually delivered (the durable baseline covers anything older than the
// hub's oldest_seq), and the re-subscribe replays the dropped frames. A second
// gap means the hub cannot keep up with this client: rather than render a hole
// in the transcript, the client ends the session with an explicit error and
// drops the stream so the hub releases its subscription.
func (c *RemoteAgentClient) handleEventGap(gap wire.EventGapParams) {
	c.gapMu.Lock()
	if c.gapRetries >= remoteGapRetryBudget {
		c.gapMu.Unlock()
		c.terminate(fmt.Errorf("hub dropped event frames from sequence %d: event_gap retry budget exhausted", gap.FromSeq))
		_ = c.conn.Close()
		return
	}
	c.gapRetries++
	c.gapMu.Unlock()
	fromSeq := c.lastSeq.Load()
	go func() {
		var result wire.EventsSubscribeResult
		if err := c.call(wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: fromSeq}, &result); err != nil {
			c.terminate(fmt.Errorf("hub event resubscribe after event_gap failed: %w", err))
			_ = c.conn.Close()
		}
	}()
}

func (c *RemoteAgentClient) terminate(err error) {
	c.closeOnce.Do(func() {
		if err == nil {
			err = io.ErrClosedPipe
		}
		c.pendingMu.Lock()
		c.terminal = err
		close(c.closed)
		for id, waiter := range c.pending {
			delete(c.pending, id)
			waiter <- remoteOutcome{err: err}
		}
		c.pendingMu.Unlock()
	})
}

// Close ends the client session: the hub drops this connection's
// subscriptions when the stream closes.
func (c *RemoteAgentClient) Close() error {
	err := c.conn.Close()
	c.terminate(io.ErrClosedPipe)
	return err
}

func (c *RemoteAgentClient) call(method string, params any, result any) error {
	encodedParams, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("encode %s params: %w", method, err)
	}
	id := strconv.FormatUint(c.nextID.Add(1), 10)
	encoded, err := json.Marshal(wire.Request{ID: id, Method: method, Params: encodedParams})
	if err != nil {
		return fmt.Errorf("encode %s request: %w", method, err)
	}
	waiter := make(chan remoteOutcome, 1)
	c.pendingMu.Lock()
	select {
	case <-c.closed:
		err := c.terminal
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
	_, writeErr := c.conn.Write(append(encoded, '\n'))
	c.writeMu.Unlock()
	if writeErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		c.terminate(writeErr)
		return writeErr
	}
	outcome := <-waiter
	if outcome.err != nil {
		return outcome.err
	}
	if outcome.response.Error != "" {
		return errors.New(outcome.response.Error)
	}
	if result != nil && len(outcome.response.Result) > 0 {
		if err := json.Unmarshal(outcome.response.Result, result); err != nil {
			return fmt.Errorf("decode %s result: %w", method, err)
		}
	}
	return nil
}

// Send submits an agent request to the hub.
func (c *RemoteAgentClient) Send(request *agent.Request) error {
	if request == nil {
		return errors.New("request cannot be nil")
	}
	return c.call(wire.MethodSend, wire.SendParams{Request: *request}, nil)
}

// Subscribe returns a channel fed with hub event frames (journal replay plus
// live events, from sequence 0 on first attach) and a cancel that detaches
// the local consumer.
func (c *RemoteAgentClient) Subscribe() (<-chan *agent.Event, func()) {
	subscriber := make(chan *agent.Event, 4096)
	c.eventMu.Lock()
	c.eventSubs[subscriber] = struct{}{}
	c.eventMu.Unlock()
	c.attachOnce.Do(func() {
		var attach wire.EventsSubscribeResult
		c.attachErr = c.call(wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0}, &attach)
	})
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			c.eventMu.Lock()
			delete(c.eventSubs, subscriber)
			c.eventMu.Unlock()
			close(subscriber)
		})
	}
	return subscriber, cancel
}

// Terminate interrupts the hub agent's current turn.
func (c *RemoteAgentClient) Terminate() {
	_ = c.call(wire.MethodTerminate, struct{}{}, nil)
}

// Commands lists the hub agent's slash commands for the input palette.
func (c *RemoteAgentClient) Commands() []agent.CommandInfo {
	var commands []agent.CommandInfo
	if err := c.call(wire.MethodCommandsList, struct{}{}, &commands); err != nil {
		return nil
	}
	return commands
}

// SessionsScope reports the hub-side sessions listing scope through a
// zero-step cycle.
func (c *RemoteAgentClient) SessionsScope() string {
	var result wire.ScopeResult
	if err := c.call(wire.MethodSessionsScopeCycle, wire.ScopeCycleParams{Delta: 0}, &result); err != nil {
		return ""
	}
	return result.Scope
}

// CycleSessionsScope steps the hub-side sessions listing scope.
func (c *RemoteAgentClient) CycleSessionsScope(delta int) string {
	var result wire.ScopeResult
	if err := c.call(wire.MethodSessionsScopeCycle, wire.ScopeCycleParams{Delta: delta}, &result); err != nil {
		return ""
	}
	return result.Scope
}

// BackgroundSubagents detaches hub-side foreground subagents.
func (c *RemoteAgentClient) BackgroundSubagents() bool {
	var result wire.BackgroundSubagentsResult
	if err := c.call(wire.MethodBackgroundSubagents, struct{}{}, &result); err != nil {
		return false
	}
	return result.Active
}

// Authenticate sends the mandatory auth first frame on a hub daemon
// connection; every other RPC requires it.
func (c *RemoteAgentClient) Authenticate(token string) error {
	return c.call(wire.MethodAuth, wire.AuthParams{Token: token}, nil)
}

// Shutdown asks the hub daemon to exit gracefully (final save, lease
// release, listener down). On an embedded hub without a daemon it reports
// the unavailable shutdown.
func (c *RemoteAgentClient) Shutdown() error {
	return c.call(wire.MethodShutdown, nil, nil)
}

// PrepareRestore asks the hub to lease and prepare a conversation session
// for restoration; the result carries the pending attach ID and the durable
// baseline the client views before deciding.
func (c *RemoteAgentClient) PrepareRestore(id string) (wire.PrepareRestoreResult, error) {
	var result wire.PrepareRestoreResult
	if err := c.call(wire.MethodPrepareRestore, wire.PrepareRestoreParams{ID: id}, &result); err != nil {
		return wire.PrepareRestoreResult{}, err
	}
	return result, nil
}

// RestoreCommit acknowledges a prepared restore handoff; the hub installs
// the restored session as its active conversation and returns the restored
// baseline the client rebuilds its conversation view from.
func (c *RemoteAgentClient) RestoreCommit(attachID string) (wire.PrepareRestoreResult, error) {
	var result wire.PrepareRestoreResult
	if err := c.call(wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attachID}, &result); err != nil {
		return wire.PrepareRestoreResult{}, err
	}
	return result, nil
}

// CommitHubRestore acknowledges a hub-held handoff published as an
// EventKindSession frame's attach id (an interactive /sessions restore).
func (c *RemoteAgentClient) CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error) {
	return c.RestoreCommit(attachID)
}

// RestoreReject refuses a prepared restore handoff and releases its lease.
func (c *RemoteAgentClient) RestoreReject(attachID string, reason string) error {
	return c.call(wire.MethodRestoreReject, wire.RestoreRejectParams{AttachID: attachID, Reason: reason}, nil)
}

// PrepareRestoreAndCommit performs the full restore handshake and remembers
// the committed baseline window so RunWithHub can start the conversation
// view from the restored tail.
func (c *RemoteAgentClient) PrepareRestoreAndCommit(id string) (wire.SessionSummary, error) {
	prepared, err := c.PrepareRestore(id)
	if err != nil {
		return wire.SessionSummary{}, err
	}
	committed, err := c.RestoreCommit(prepared.AttachID)
	if err != nil {
		return prepared.Session, err
	}
	c.baselineMu.Lock()
	c.baseline = &committed
	c.baselineMu.Unlock()
	return committed.Session, nil
}

// RestoredBaseline reports the baseline transcript window (rebuilt into a
// standalone snapshot) and session title left by a successful
// PrepareRestoreAndCommit.
func (c *RemoteAgentClient) RestoredBaseline() (transcript.Snapshot, string, bool) {
	c.baselineMu.Lock()
	defer c.baselineMu.Unlock()
	if c.baseline == nil {
		return transcript.Snapshot{}, "", false
	}
	return wire.SnapshotFromWindow(c.baseline.Window), c.baseline.Session.Title, true
}

// TranscriptTail fetches one page of the hub conversation transcript. limit
// 0 asks for the hub default page; beforeItemID walks older, ending exactly
// at that item.
func (c *RemoteAgentClient) TranscriptTail(limit int, beforeItemID string) (wire.TranscriptTailResult, error) {
	var result wire.TranscriptTailResult
	if err := c.call(wire.MethodTranscriptTail, wire.TranscriptTailParams{Limit: limit, BeforeItemID: beforeItemID}, &result); err != nil {
		return wire.TranscriptTailResult{}, err
	}
	return result, nil
}
