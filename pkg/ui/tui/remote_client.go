package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// ErrHubDisconnected is returned for RPCs interrupted by a hub transport drop
// while the client is reconnecting.
var ErrHubDisconnected = errors.New("hub disconnected")

// HubDialer establishes a fresh hub stream connection for automatic reconnect.
type HubDialer func(ctx context.Context) (io.ReadWriteCloser, error)

// HubConnState represents the transport connection lifecycle of a reconnectable
// RemoteAgentClient.
type HubConnState string

const (
	HubConnConnected    HubConnState = "connected"
	HubConnReconnecting HubConnState = "reconnecting"
	HubConnReconnected  HubConnState = "reconnected"
	HubConnDisconnected HubConnState = "disconnected"
)

// HubReconnectEvent describes one transport reconnect transition emitted to the
// TUI via SetReconnectHandler.
type HubReconnectEvent struct {
	State       HubConnState
	Attempt     int
	NextRetryIn time.Duration
	Err         error
}

const (
	defaultHubHeartbeatInterval       = 5 * time.Second
	defaultHubHeartbeatIdleThreshold  = 10 * time.Second
	defaultHubDialAttemptTimeout      = 20 * time.Second
	defaultHubReconnectGracePeriod    = 1 * time.Second
	defaultHubReconnectInitialBackoff = 1 * time.Second
	defaultHubReconnectMaxBackoff     = 15 * time.Second
)

// RemoteAgentClient is the TUI-side hub client: it multiplexes hub RPC over
// one stream connection in the executor remote style (pending-ID response
// demultiplexing) and additionally dispatches hub event notifications to
// Subscribe channels, so the existing agent event pipeline consumes hub
// events unchanged.
type RemoteAgentClient struct {
	connMu           sync.Mutex
	conn             io.ReadWriteCloser
	connGen          uint64
	dialer           HubDialer
	authToken        string
	authIdentity     wire.AuthParams
	currentUser      *wire.Principal
	reconnecting     bool
	heartbeatStarted bool

	writeMu         sync.Mutex
	pendingMu       sync.Mutex
	pending         map[string]pendingCall
	transportDown   bool
	handshakeGen    uint64
	nextID          atomic.Uint64
	closed          chan struct{}
	closeOnce       sync.Once
	closingByClient atomic.Bool
	terminal        error
	clientCtx       context.Context
	clientCancel    context.CancelFunc

	lastInboundAt      atomic.Int64
	nudgeReconnect     chan struct{}
	reconnectHandlerMu sync.Mutex
	reconnectHandler   func(HubReconnectEvent)

	heartbeatInterval       time.Duration
	heartbeatIdleThreshold  time.Duration
	heartbeatPingTimeout    time.Duration
	dialAttemptTimeout      time.Duration
	reconnectGracePeriod    time.Duration
	reconnectInitialBackoff time.Duration
	reconnectMaxBackoff     time.Duration
	nowFunc                 func() time.Time

	eventMu              sync.Mutex
	eventSubs            map[chan *agent.Event]struct{}
	lastSeq              atomic.Uint64
	gapMu                sync.Mutex
	gapRetries           int
	subscribeGapHandler  func(sessionID string, fromSeq uint64, result wire.EventsSubscribeResult)
	initialSubMu         sync.Mutex
	initialSubSessionID  string
	initialSubFromSeq    uint64
	initialSubResult     wire.EventsSubscribeResult
	hasInitialSub        bool
	attachOnce           sync.Once
	attachErr            error
	statusMu           sync.Mutex
	statusHandler      func(wire.SessionStatus)
	queueMu             sync.Mutex
	queueHandler        func(wire.QueueUpdateParams)
	queueNoticeHandler  func(wire.QueueNoticeParams)
	queuePromptHandler  func(wire.QueuePromptParams)
	pairMu              sync.Mutex
	pairRequestHandler  func(wire.PendingPairRequestInfo)
	pairResolvedHandler func(wire.PairResolvedParams)
	initialAttachMu        sync.Mutex
	initialAttach          *AttachedSession
	pendingResume          atomic.Bool
	pendingSessionPickMu   sync.Mutex
	pendingSessionPickDir  string
	pendingSessionPickRows []component.SessionBrowserRow
	hasPendingSessionPick  bool
	// attachParams carries the TUI-side agent configuration (the hub-path
	// --system-prompt/--agent flags) forwarded with every sessions_attach;
	// the hub applies it only when it constructs the session's runtime.
	attachParams wire.AttachParams
	// sessionStates holds the latest session_state notification per session
	// and an optional forwarder for the TUI's view layer.
	sessionStateMu         sync.Mutex
	sessionStates          map[string]wire.SessionStateParams
	sessionStateHandler    func(wire.SessionStateParams)
	sessionPresenceMu      sync.Mutex
	sessionPresenceHandler func(wire.SessionPresenceParams)
	transcriptResetMu      sync.Mutex
	transcriptResetHandler func(wire.TranscriptResetParams)
	sessionDirMu           sync.Mutex
	sessionDirectory       string
	sessionID              string
}

type pendingCall struct {
	waiter     chan remoteOutcome
	onResponse func(wire.Response)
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
	ctx, cancel := context.WithCancel(context.Background())
	client := &RemoteAgentClient{
		conn:                    conn,
		connGen:                 1,
		pending:                 make(map[string]pendingCall),
		closed:                  make(chan struct{}),
		clientCtx:               ctx,
		clientCancel:            cancel,
		nudgeReconnect:          make(chan struct{}, 1),
		eventSubs:               make(map[chan *agent.Event]struct{}),
		heartbeatInterval:       defaultHubHeartbeatInterval,
		heartbeatIdleThreshold:  defaultHubHeartbeatIdleThreshold,
		heartbeatPingTimeout:    controlRPCTimeout,
		dialAttemptTimeout:      defaultHubDialAttemptTimeout,
		reconnectGracePeriod:    defaultHubReconnectGracePeriod,
		reconnectInitialBackoff: defaultHubReconnectInitialBackoff,
		reconnectMaxBackoff:     defaultHubReconnectMaxBackoff,
		nowFunc:                 time.Now,
	}
	client.lastInboundAt.Store(client.now().UnixNano())
	go client.readFrames(1, conn)
	return client
}

func (c *RemoteAgentClient) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

// SetDialer configures a reconnect dialer for automatic transport recovery and
// starts the client-side heartbeat & sleep-jump watchdog.
func (c *RemoteAgentClient) SetDialer(dialer HubDialer) {
	c.connMu.Lock()
	c.dialer = dialer
	startHeartbeat := dialer != nil && !c.heartbeatStarted && c.clientCtx.Err() == nil && !c.closingByClient.Load()
	if startHeartbeat {
		c.heartbeatStarted = true
	}
	c.connMu.Unlock()
	if startHeartbeat {
		go c.heartbeatLoop()
	}
}

// SetAuthToken configures the hub auth token re-sent automatically after each
// reconnect before emitting HubConnReconnected.
func (c *RemoteAgentClient) SetAuthToken(token string) {
	c.connMu.Lock()
	c.authToken = token
	c.authIdentity.Token = token
	c.connMu.Unlock()
}

// SetAuthIdentity configures the full AuthParams (token + username/client info)
// re-sent automatically after each reconnect.
func (c *RemoteAgentClient) SetAuthIdentity(params wire.AuthParams) {
	c.connMu.Lock()
	c.authToken = params.Token
	c.authIdentity = params
	c.connMu.Unlock()
}

// CurrentUser returns a copy of the Principal returned by hub auth, if any.
func (c *RemoteAgentClient) CurrentUser() *wire.Principal {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	if c.currentUser == nil {
		return nil
	}
	copied := *c.currentUser
	return &copied
}

// SetSessionPresenceHandler registers the callback for hub session_presence
// notifications.
func (c *RemoteAgentClient) SetSessionPresenceHandler(handler func(wire.SessionPresenceParams)) {
	c.sessionPresenceMu.Lock()
	c.sessionPresenceHandler = handler
	c.sessionPresenceMu.Unlock()
}

// SetReconnectTiming overrides the reconnect grace period and backoff bounds.
// Passing negative durations leaves the corresponding value unchanged.
func (c *RemoteAgentClient) SetReconnectTiming(gracePeriod, initialBackoff, maxBackoff time.Duration) {
	c.connMu.Lock()
	if gracePeriod >= 0 {
		c.reconnectGracePeriod = gracePeriod
	}
	if initialBackoff > 0 {
		c.reconnectInitialBackoff = initialBackoff
	}
	if maxBackoff > 0 {
		c.reconnectMaxBackoff = maxBackoff
	}
	c.connMu.Unlock()
}

// SetReconnectHandler registers the callback notified on transport reconnect
// lifecycle transitions (reconnecting, reconnected, disconnected).
func (c *RemoteAgentClient) SetReconnectHandler(handler func(HubReconnectEvent)) {
	c.reconnectHandlerMu.Lock()
	c.reconnectHandler = handler
	c.reconnectHandlerMu.Unlock()
}

func (c *RemoteAgentClient) emitReconnectEvent(ev HubReconnectEvent) {
	c.reconnectHandlerMu.Lock()
	handler := c.reconnectHandler
	c.reconnectHandlerMu.Unlock()
	if handler != nil {
		handler(ev)
	}
}

// TriggerReconnect nudges an active reconnect backoff wait to retry immediately.
func (c *RemoteAgentClient) TriggerReconnect() {
	select {
	case c.nudgeReconnect <- struct{}{}:
	default:
	}
}

// PingWithTimeout health-checks the hub connection with a bounded RPC timeout.
func (c *RemoteAgentClient) PingWithTimeout(timeout time.Duration) error {
	return c.callWithTimeout(wire.MethodPing, nil, nil, timeout)
}

// SetSubscribeGapHandler registers the callback invoked when a background
// re-subscribe (e.g. after event_gap) detects a journal ring-buffer eviction
// gap (OldestSeq > FromSeq) and returns a fresh hub state snapshot.
func (c *RemoteAgentClient) SetSubscribeGapHandler(handler func(sessionID string, fromSeq uint64, result wire.EventsSubscribeResult)) {
	c.gapMu.Lock()
	c.subscribeGapHandler = handler
	c.gapMu.Unlock()
}

// InitialSubscribeResult reports the outcome of the initial events_subscribe
// performed by Subscribe(), if any, so the TUI can reconcile live state when
// an eviction gap occurred between attach and subscribe.
func (c *RemoteAgentClient) InitialSubscribeResult() (sessionID string, fromSeq uint64, result wire.EventsSubscribeResult, ok bool) {
	c.initialSubMu.Lock()
	defer c.initialSubMu.Unlock()
	if !c.hasInitialSub {
		return "", 0, wire.EventsSubscribeResult{}, false
	}
	return c.initialSubSessionID, c.initialSubFromSeq, c.initialSubResult, true
}

// SetSessionStatusHandler registers the callback for hub session_status
// notifications (persistence and lease errors). Only one handler is kept.
func (c *RemoteAgentClient) SetSessionStatusHandler(handler func(wire.SessionStatus)) {
	c.statusMu.Lock()
	c.statusHandler = handler
	c.statusMu.Unlock()
}

// SetQueueUpdateHandler registers the callback for hub queue_update
// notifications (plan §9): every queue mutation the hub applies is broadcast
// as the full ordered queue plus the pause flag, so the TUI renders identically
// for local and remote clients without a list call per open. Only one handler
// is kept.
func (c *RemoteAgentClient) SetQueueUpdateHandler(handler func(wire.QueueUpdateParams)) {
	c.queueMu.Lock()
	c.queueHandler = handler
	c.queueMu.Unlock()
}

// SetQueueNoticeHandler registers the callback for hub queue_notice
// notifications (ready/paused, exhausted cap, branch-out failure, busy-offer).
func (c *RemoteAgentClient) SetQueueNoticeHandler(handler func(wire.QueueNoticeParams)) {
	c.queueMu.Lock()
	c.queueNoticeHandler = handler
	c.queueMu.Unlock()
}

// SetQueuePromptHandler registers the callback for hub queue_prompt
// notifications (hub-originated auto-advance or manual queue_send user prompts).
func (c *RemoteAgentClient) SetQueuePromptHandler(handler func(wire.QueuePromptParams)) {
	c.queueMu.Lock()
	c.queuePromptHandler = handler
	c.queueMu.Unlock()
}

// Call performs one arbitrary hub RPC over the stream. It is the generic
// surface the queue (and future hub-side features) drive from the TUI without
// the client growing a method per hub call — remote callers satisfy
// queueAddClient / queueClient structurally through it.
func (c *RemoteAgentClient) Call(method string, params any, result any) error {
	return c.call(method, params, result)
}

func (c *RemoteAgentClient) readFrames(gen uint64, conn io.ReadWriteCloser) {
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			c.lastInboundAt.Store(c.now().UnixNano())
			var frame struct {
				ID     string          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
			}
			if decodeErr := json.Unmarshal(line, &frame); decodeErr != nil {
				c.handleTransportDrop(gen, fmt.Errorf("decode hub frame: %w", decodeErr))
				return
			}
			if frame.Method != "" {
				c.dispatchNotification(frame.Method, frame.Params)
			} else {
				c.pendingMu.Lock()
				entry, ok := c.pending[frame.ID]
				delete(c.pending, frame.ID)
				c.pendingMu.Unlock()
				if ok {
					resp := wire.Response{ID: frame.ID, Result: frame.Result, Error: frame.Error}
					if entry.onResponse != nil {
						entry.onResponse(resp)
					}
					entry.waiter <- remoteOutcome{response: resp}
				} else {
					slog.Warn("hub response frame has no matching request", "request_id", frame.ID)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.handleTransportDrop(gen, io.EOF)
			} else {
				c.handleTransportDrop(gen, err)
			}
			return
		}
	}
}

func isTerminalAgentEvent(event *agent.Event) bool {
	if event == nil {
		return false
	}
	if event.End {
		return true
	}
	if event.Kind == agent.EventKindSandboxStatus && event.SandboxStatus != nil {
		switch event.SandboxStatus.State {
		case agent.SandboxStateSucceeded, agent.SandboxStateFailed, agent.SandboxStateCanceled:
			return true
		}
	}
	return false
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
		if streamTraceEnabled() {
			streamTraceRecv(frame.Seq, string(event.Phase), event.Type.String(), len(event.Content))
		}
		c.eventMu.Lock()
		for subscriber := range c.eventSubs {
			select {
			case subscriber <- event:
			default:
				// Never silently drop a terminal event (turn End=true or
				// terminal sandbox status): evict one oldest queued event to
				// make room so completion or cancellation always reaches the TUI.
				if isTerminalAgentEvent(event) {
					select {
					case <-subscriber:
					default:
					}
					select {
					case subscriber <- event:
					default:
					}
				}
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
	case wire.NotifySessionState:
		var state wire.SessionStateParams
		if err := json.Unmarshal(params, &state); err != nil {
			return
		}
		c.sessionStateMu.Lock()
		if c.sessionStates == nil {
			c.sessionStates = make(map[string]wire.SessionStateParams)
		}
		c.sessionStates[state.SessionID] = state
		handler := c.sessionStateHandler
		c.sessionStateMu.Unlock()
		if handler != nil {
			handler(state)
		}
	case wire.NotifySessionPresence:
		var presence wire.SessionPresenceParams
		if err := json.Unmarshal(params, &presence); err != nil {
			return
		}
		c.sessionPresenceMu.Lock()
		handler := c.sessionPresenceHandler
		c.sessionPresenceMu.Unlock()
		if handler != nil {
			handler(presence)
		}
	case wire.NotifyTranscriptReset:
		var reset wire.TranscriptResetParams
		if err := json.Unmarshal(params, &reset); err != nil {
			return
		}
		c.transcriptResetMu.Lock()
		handler := c.transcriptResetHandler
		c.transcriptResetMu.Unlock()
		if handler != nil {
			handler(reset)
		}
	case wire.NotifyQueueUpdate:
		var update wire.QueueUpdateParams
		if err := json.Unmarshal(params, &update); err != nil {
			return
		}
		c.queueMu.Lock()
		handler := c.queueHandler
		c.queueMu.Unlock()
		if handler != nil {
			handler(update)
		}
	case wire.NotifyQueueNotice:
		var notice wire.QueueNoticeParams
		if err := json.Unmarshal(params, &notice); err != nil {
			return
		}
		c.queueMu.Lock()
		handler := c.queueNoticeHandler
		c.queueMu.Unlock()
		if handler != nil {
			handler(notice)
		}
	case wire.NotifyQueuePrompt:
		var prompt wire.QueuePromptParams
		if err := json.Unmarshal(params, &prompt); err != nil {
			return
		}
		c.queueMu.Lock()
		handler := c.queuePromptHandler
		c.queueMu.Unlock()
		if handler != nil {
			handler(prompt)
		}
	case wire.NotifyPairRequest:
		var req wire.PendingPairRequestInfo
		if err := json.Unmarshal(params, &req); err != nil {
			return
		}
		c.pairMu.Lock()
		handler := c.pairRequestHandler
		c.pairMu.Unlock()
		if handler != nil {
			handler(req)
		}
	case wire.NotifyPairResolved:
		var resolved wire.PairResolvedParams
		if err := json.Unmarshal(params, &resolved); err != nil {
			return
		}
		c.pairMu.Lock()
		handler := c.pairResolvedHandler
		c.pairMu.Unlock()
		if handler != nil {
			handler(resolved)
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
	c.connMu.Lock()
	gen := c.connGen
	hasDialer := c.dialer != nil
	c.connMu.Unlock()

	c.gapMu.Lock()
	if c.gapRetries >= remoteGapRetryBudget {
		c.gapMu.Unlock()
		err := fmt.Errorf("hub dropped event frames from sequence %d: event_gap retry budget exhausted", gap.FromSeq)
		if hasDialer && !c.closingByClient.Load() {
			c.handleTransportDrop(gen, err)
			return
		}
		c.terminate(err)
		_ = c.closeActiveConn()
		return
	}
	c.gapRetries++
	c.gapMu.Unlock()
	fromSeq := c.lastSeq.Load()
	sessionID := c.SessionID()
	go func() {
		var result wire.EventsSubscribeResult
		if err := c.call(wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: fromSeq}, &result); err != nil {
			resubErr := fmt.Errorf("hub event resubscribe after event_gap failed: %w", err)
			c.connMu.Lock()
			curHasDialer := c.dialer != nil
			c.connMu.Unlock()
			if curHasDialer && !c.closingByClient.Load() {
				c.handleTransportDrop(gen, resubErr)
				return
			}
			c.terminate(resubErr)
			_ = c.closeActiveConn()
			return
		}
		if result.OldestSeq > fromSeq {
			c.gapMu.Lock()
			handler := c.subscribeGapHandler
			c.gapMu.Unlock()
			if handler != nil {
				handler(sessionID, fromSeq, result)
			}
		}
	}()
}

func (c *RemoteAgentClient) closeActiveConn() error {
	c.connMu.Lock()
	conn := c.conn
	c.connMu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

func (c *RemoteAgentClient) failPendingOnDrop() {
	c.pendingMu.Lock()
	c.transportDown = true
	c.handshakeGen = 0
	for id, entry := range c.pending {
		delete(c.pending, id)
		entry.waiter <- remoteOutcome{err: ErrHubDisconnected}
	}
	c.pendingMu.Unlock()
}

func (c *RemoteAgentClient) handleTransportDrop(gen uint64, err error) {
	c.connMu.Lock()
	if c.closingByClient.Load() {
		c.connMu.Unlock()
		c.terminate(err)
		return
	}
	if gen != c.connGen {
		c.connMu.Unlock()
		return
	}
	dialer := c.dialer
	if dialer == nil {
		c.connMu.Unlock()
		c.terminate(err)
		return
	}
	deadConn := c.conn
	alreadyReconnecting := c.reconnecting
	c.reconnecting = true
	c.connMu.Unlock()

	c.failPendingOnDrop()
	if deadConn != nil {
		_ = deadConn.Close()
	}
	if !alreadyReconnecting {
		go c.reconnectLoop(err)
	}
}

func (c *RemoteAgentClient) reconnectLoop(initialErr error) {
	c.connMu.Lock()
	gracePeriod := c.reconnectGracePeriod
	backoff := c.reconnectInitialBackoff
	maxBackoff := c.reconnectMaxBackoff
	attemptTimeout := c.dialAttemptTimeout
	pingTimeout := c.heartbeatPingTimeout
	c.connMu.Unlock()

	if backoff <= 0 {
		backoff = defaultHubReconnectInitialBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = defaultHubReconnectMaxBackoff
	}
	if attemptTimeout <= 0 {
		attemptTimeout = defaultHubDialAttemptTimeout
	}
	if pingTimeout <= 0 {
		pingTimeout = controlRPCTimeout
	}

	lastErr := initialErr
	if gracePeriod > 0 {
		if c.clientCtx.Err() != nil || c.closingByClient.Load() {
			return
		}
		c.emitReconnectEvent(HubReconnectEvent{
			State:       HubConnReconnecting,
			Attempt:     1,
			NextRetryIn: gracePeriod,
			Err:         lastErr,
		})
		timer := time.NewTimer(gracePeriod)
		select {
		case <-c.clientCtx.Done():
			timer.Stop()
			return
		case <-c.nudgeReconnect:
			timer.Stop()
		case <-timer.C:
		}
		if c.clientCtx.Err() != nil || c.closingByClient.Load() {
			return
		}
	}

	for attempt := 1; ; attempt++ {
		if c.clientCtx.Err() != nil || c.closingByClient.Load() {
			return
		}

		c.emitReconnectEvent(HubReconnectEvent{
			State:       HubConnReconnecting,
			Attempt:     attempt,
			NextRetryIn: 0,
			Err:         lastErr,
		})

		c.connMu.Lock()
		dialer := c.dialer
		authToken := c.authToken
		authIdentity := c.authIdentity
		if authIdentity.Token == "" {
			authIdentity.Token = authToken
		}
		c.connMu.Unlock()
		if dialer == nil {
			c.terminate(lastErr)
			return
		}

		attemptCtx, attemptCancel := context.WithTimeout(c.clientCtx, attemptTimeout)
		newConn, dialErr := dialer(attemptCtx)
		attemptCancel()

		if c.clientCtx.Err() != nil || c.closingByClient.Load() {
			if newConn != nil {
				_ = newConn.Close()
			}
			return
		}

		if dialErr == nil && newConn != nil {
			c.connMu.Lock()
			if c.clientCtx.Err() != nil || c.closingByClient.Load() {
				c.connMu.Unlock()
				_ = newConn.Close()
				return
			}
			c.connGen++
			newGen := c.connGen
			c.conn = newConn
			c.pendingMu.Lock()
			c.transportDown = true
			c.handshakeGen = newGen
			c.pendingMu.Unlock()
			c.connMu.Unlock()

			c.gapMu.Lock()
			c.gapRetries = 0
			c.gapMu.Unlock()

			go c.readFrames(newGen, newConn)

			var verifyErr error
			if authIdentity.Token != "" {
				var authRes wire.AuthResult
				verifyErr = c.callInternal(wire.MethodAuth, authIdentity, &authRes, pingTimeout, nil, newGen)
				if verifyErr == nil && authRes.User != nil {
					copied := *authRes.User
					c.connMu.Lock()
					c.currentUser = &copied
					c.connMu.Unlock()
				}
			}
			if verifyErr == nil {
				verifyErr = c.callInternal(wire.MethodPing, nil, nil, pingTimeout, nil, newGen)
			}

			if verifyErr == nil {
				var ready bool
				c.connMu.Lock()
				c.pendingMu.Lock()
				if c.clientCtx.Err() == nil && !c.closingByClient.Load() && c.connGen == newGen && c.handshakeGen == newGen {
					c.transportDown = false
					c.handshakeGen = 0
					c.reconnecting = false
					ready = true
				}
				c.pendingMu.Unlock()
				c.connMu.Unlock()

				if ready {
					c.lastInboundAt.Store(c.now().UnixNano())
					c.emitReconnectEvent(HubReconnectEvent{
						State:   HubConnReconnected,
						Attempt: attempt,
					})
					return
				}
				if c.clientCtx.Err() != nil || c.closingByClient.Load() {
					_ = newConn.Close()
					return
				}
				dialErr = ErrHubDisconnected
			} else {
				dialErr = verifyErr
				_ = newConn.Close()
				c.failPendingOnDrop()
			}
		}

		if c.clientCtx.Err() != nil || c.closingByClient.Load() {
			return
		}

		lastErr = dialErr
		waitDur := backoff
		c.emitReconnectEvent(HubReconnectEvent{
			State:       HubConnReconnecting,
			Attempt:     attempt,
			NextRetryIn: waitDur,
			Err:         lastErr,
		})

		timer := time.NewTimer(waitDur)
		select {
		case <-c.clientCtx.Done():
			timer.Stop()
			return
		case <-c.nudgeReconnect:
			timer.Stop()
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *RemoteAgentClient) heartbeatLoop() {
	c.connMu.Lock()
	interval := c.heartbeatInterval
	idleThreshold := c.heartbeatIdleThreshold
	pingTimeout := c.heartbeatPingTimeout
	c.connMu.Unlock()

	if interval <= 0 {
		interval = defaultHubHeartbeatInterval
	}
	if idleThreshold <= 0 {
		idleThreshold = defaultHubHeartbeatIdleThreshold
	}
	if pingTimeout <= 0 {
		pingTimeout = controlRPCTimeout
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastTick := c.now()
	for {
		select {
		case <-c.clientCtx.Done():
			return
		case <-ticker.C:
			now := c.now()
			// Strip monotonic clock reading via Round(0) so wall-clock jumps
			// across OS suspend/sleep are detected accurately.
			wallElapsed := now.Round(0).Sub(lastTick.Round(0))
			lastTick = now

			c.connMu.Lock()
			reconnecting := c.reconnecting
			gen := c.connGen
			conn := c.conn
			c.connMu.Unlock()
			if reconnecting || conn == nil {
				continue
			}

			sleepJump := wallElapsed > 2*interval
			lastIn := time.Unix(0, c.lastInboundAt.Load())
			idle := now.Round(0).Sub(lastIn.Round(0)) >= idleThreshold
			if !sleepJump && !idle {
				continue
			}

			if err := c.PingWithTimeout(pingTimeout); err != nil {
				c.connMu.Lock()
				stillSame := c.connGen == gen && c.conn == conn && !c.reconnecting
				c.connMu.Unlock()
				if stillSame && !c.closingByClient.Load() {
					_ = conn.Close()
					c.handleTransportDrop(gen, err)
				}
			}
		}
	}
}

func (c *RemoteAgentClient) terminate(err error) {
	c.closeOnce.Do(func() {
		if err == nil {
			err = io.ErrClosedPipe
		}
		c.clientCancel()
		c.pendingMu.Lock()
		c.terminal = err
		close(c.closed)
		for id, entry := range c.pending {
			delete(c.pending, id)
			entry.waiter <- remoteOutcome{err: err}
		}
		c.pendingMu.Unlock()
		if !c.closingByClient.Load() {
			c.statusMu.Lock()
			handler := c.statusHandler
			c.statusMu.Unlock()
			if handler != nil {
				go handler(wire.SessionStatus{Error: "hub_disconnected"})
			}
		}
	})
}

// Close ends the client session: the hub drops this connection's
// subscriptions when the stream closes.
func (c *RemoteAgentClient) Close() error {
	c.closingByClient.Store(true)
	c.clientCancel()
	err := c.closeActiveConn()
	c.terminate(io.ErrClosedPipe)
	return err
}

// ForceClose tears down the underlying connection immediately without waiting
// for any in-flight RPCs.
func (c *RemoteAgentClient) ForceClose() error {
	return c.Close()
}

const (
	controlRPCTimeout  = 5 * time.Second
	shutdownRPCTimeout = 2 * time.Second
)

func (c *RemoteAgentClient) call(method string, params any, result any) error {
	return c.callWithTimeout(method, params, result, 0)
}

func (c *RemoteAgentClient) callWithTimeout(method string, params any, result any, timeout time.Duration) error {
	return c.callWithHook(method, params, result, timeout, nil)
}

func (c *RemoteAgentClient) callWithHook(method string, params any, result any, timeout time.Duration, onResponse func(wire.Response)) error {
	return c.callInternal(method, params, result, timeout, onResponse, 0)
}

func (c *RemoteAgentClient) callInternal(method string, params any, result any, timeout time.Duration, onResponse func(wire.Response), handshakeGen uint64) error {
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
	c.connMu.Lock()
	c.pendingMu.Lock()
	select {
	case <-c.closed:
		err := c.terminal
		c.pendingMu.Unlock()
		c.connMu.Unlock()
		if err == nil {
			err = io.ErrClosedPipe
		}
		return err
	default:
	}
	if handshakeGen == 0 {
		if c.transportDown || c.reconnecting {
			c.pendingMu.Unlock()
			c.connMu.Unlock()
			return ErrHubDisconnected
		}
	} else {
		if c.handshakeGen != handshakeGen || c.connGen != handshakeGen {
			c.pendingMu.Unlock()
			c.connMu.Unlock()
			return ErrHubDisconnected
		}
	}
	expectedGen := c.connGen
	c.pending[id] = pendingCall{waiter: waiter, onResponse: onResponse}
	c.pendingMu.Unlock()
	c.connMu.Unlock()

	c.writeMu.Lock()
	c.connMu.Lock()
	conn := c.conn
	gen := c.connGen
	reconnecting := c.reconnecting
	c.connMu.Unlock()
	if conn == nil || gen != expectedGen || (handshakeGen == 0 && reconnecting) {
		c.writeMu.Unlock()
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ErrHubDisconnected
	}
	_, writeErr := conn.Write(append(encoded, '\n'))
	c.writeMu.Unlock()
	if writeErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		c.handleTransportDrop(gen, writeErr)
		return writeErr
	}
	var outcome remoteOutcome
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case outcome = <-waiter:
		case <-timer.C:
			c.pendingMu.Lock()
			delete(c.pending, id)
			c.pendingMu.Unlock()
			return fmt.Errorf("%s timed out after %v", method, timeout)
		}
	} else {
		outcome = <-waiter
	}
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
	_, err := c.SendWithResult(request)
	return err
}

// SendWithResult submits an agent request to the hub and returns the decoded
// wire.SendResult (including whether a concurrent turn diverted the prompt
// into the instruction queue).
func (c *RemoteAgentClient) SendWithResult(request *agent.Request) (wire.SendResult, error) {
	if request == nil {
		return wire.SendResult{}, errors.New("request cannot be nil")
	}
	var result wire.SendResult
	if err := c.call(wire.MethodSend, wire.SendParams{Request: *request}, &result); err != nil {
		return wire.SendResult{}, err
	}
	return result, nil
}

// Subscribe returns a channel fed with hub event frames (journal replay plus
// live events, from sequence 0 on first attach or from InitialAttach's cursor
// on startup resume) and a cancel that detaches the local consumer. When the
// client has neither an attached session nor an InitialAttach yet (e.g. remote
// SSH startup before directory selection), Subscribe registers the local
// subscriber and skips events_subscribe until WatchSession runs.
func (c *RemoteAgentClient) Subscribe() (<-chan *agent.Event, func()) {
	subscriber := make(chan *agent.Event, 4096)
	c.eventMu.Lock()
	c.eventSubs[subscriber] = struct{}{}
	c.eventMu.Unlock()
	attached, hasInitial := c.InitialAttach()
	if hasInitial || c.SessionID() != "" {
		c.attachOnce.Do(func() {
			params := wire.EventsSubscribeParams{FromSeq: 0}
			sessionID := c.SessionID()
			if hasInitial {
				params.FromSeq = attached.Attach.AttachSeq
				params.SessionID = attached.Attach.SessionID
				if params.SessionID != "" {
					sessionID = params.SessionID
				}
			}
			var subResult wire.EventsSubscribeResult
			c.attachErr = c.callWithHook(wire.MethodEventsSubscribe, params, &subResult, 0, func(resp wire.Response) {
				if resp.Error == "" {
					c.lastSeq.Store(params.FromSeq)
				}
			})
			if c.attachErr == nil {
				c.initialSubMu.Lock()
				c.initialSubSessionID = sessionID
				c.initialSubFromSeq = params.FromSeq
				c.initialSubResult = subResult
				c.hasInitialSub = true
				c.initialSubMu.Unlock()
			}
		})
	}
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

// TerminateWithError interrupts the hub agent's current turn with a bounded
// RPC timeout so an unresponsive hub cannot hang the TUI.
func (c *RemoteAgentClient) TerminateWithError() error {
	return c.callWithTimeout(wire.MethodTerminate, struct{}{}, nil, controlRPCTimeout)
}

// Terminate interrupts the hub agent's current turn.
func (c *RemoteAgentClient) Terminate() {
	_ = c.TerminateWithError()
}

// Pause requests opportunistic session pause with a bounded RPC timeout.
func (c *RemoteAgentClient) Pause() (agent.PauseStatus, error) {
	var status agent.PauseStatus
	err := c.callWithTimeout(wire.MethodPause, struct{}{}, &status, controlRPCTimeout)
	return status, err
}

// Unpause resumes the hub session from opportunistic pause with a bounded RPC timeout.
func (c *RemoteAgentClient) Unpause() (agent.PauseStatus, error) {
	var status agent.PauseStatus
	err := c.callWithTimeout(wire.MethodUnpause, struct{}{}, &status, controlRPCTimeout)
	return status, err
}

// Commands lists the hub agent's slash commands for the input palette.
func (c *RemoteAgentClient) Commands() []agent.CommandInfo {
	var commands []agent.CommandInfo
	if err := c.callWithTimeout(wire.MethodCommandsList, struct{}{}, &commands, controlRPCTimeout); err != nil {
		return nil
	}
	return commands
}

// SessionDirectory reports the working directory of the session this client
// most recently created, attached to, viewed, or restored.
func (c *RemoteAgentClient) SessionDirectory() string {
	c.sessionDirMu.Lock()
	defer c.sessionDirMu.Unlock()
	return c.sessionDirectory
}

func (c *RemoteAgentClient) setSessionDirectory(directory string) {
	if directory == "" {
		return
	}
	c.sessionDirMu.Lock()
	c.sessionDirectory = directory
	c.sessionDirMu.Unlock()
}

// SessionID reports the conversation session ID this client most recently
// created, attached to, viewed, or restored.
func (c *RemoteAgentClient) SessionID() string {
	c.sessionDirMu.Lock()
	defer c.sessionDirMu.Unlock()
	return c.sessionID
}

func (c *RemoteAgentClient) setSessionID(id string) {
	if id == "" {
		return
	}
	c.sessionDirMu.Lock()
	c.sessionID = id
	c.sessionDirMu.Unlock()
}

// SetAttachParams stores the TUI-side agent configuration forwarded with
// every sessions_attach (the hub-path --system-prompt/--agent flags). The
// hub applies it only when it constructs the attached session's runtime.
func (c *RemoteAgentClient) SetAttachParams(params wire.AttachParams) {
	c.attachParams = params
}

// AttachParams reports the stored sessions_attach agent configuration.
func (c *RemoteAgentClient) AttachParams() wire.AttachParams {
	return c.attachParams
}

// SetSessionStateHandler registers the callback for hub session_state
// notifications (runtime lifecycle and role changes). Only one handler is kept.
func (c *RemoteAgentClient) SetSessionStateHandler(handler func(wire.SessionStateParams)) {
	c.sessionStateMu.Lock()
	c.sessionStateHandler = handler
	c.sessionStateMu.Unlock()
}

// SetTranscriptResetHandler registers the callback for hub transcript_reset
// notifications (e.g. when a controller rewinds a session while a viewer watches).
func (c *RemoteAgentClient) SetTranscriptResetHandler(handler func(wire.TranscriptResetParams)) {
	c.transcriptResetMu.Lock()
	c.transcriptResetHandler = handler
	c.transcriptResetMu.Unlock()
}

func (c *RemoteAgentClient) RewindTimeline() (wire.RewindTimelineResult, error) {
	var result wire.RewindTimelineResult
	if err := c.call(wire.MethodRewindTimeline, nil, &result); err != nil {
		return wire.RewindTimelineResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) RewindPreview() (wire.RewindPreviewResult, error) {
	var result wire.RewindPreviewResult
	if err := c.call(wire.MethodRewindPreview, nil, &result); err != nil {
		return wire.RewindPreviewResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) RewindExecute(targetID, mode string) (wire.RewindExecuteResult, error) {
	var result wire.RewindExecuteResult
	if err := c.call(wire.MethodRewindExecute, wire.RewindExecuteParams{TargetID: targetID, Mode: mode}, &result); err != nil {
		return wire.RewindExecuteResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) ContextUsage(_ context.Context) (agent.ContextUsageSnapshot, error) {
	result, err := c.ContextUsageResult(context.Background())
	if err != nil {
		return agent.ContextUsageSnapshot{}, err
	}
	return result.Usage, nil
}

func (c *RemoteAgentClient) ContextUsageResult(_ context.Context) (wire.ContextUsageResult, error) {
	var result wire.ContextUsageResult
	if err := c.call(wire.MethodContextUsage, wire.ContextUsageParams{}, &result); err != nil {
		return wire.ContextUsageResult{}, err
	}
	return result, nil
}

func (c *RemoteAgentClient) ModelInfo(_ context.Context, providerKey, modelID string) (agent.ModelDetails, error) {
	var result wire.ModelInfoResult
	if err := c.call(wire.MethodModelInfo, wire.ModelInfoParams{ProviderKey: providerKey, ModelID: modelID}, &result); err != nil {
		return agent.ModelDetails{}, err
	}
	return result.Details, nil
}

func (c *RemoteAgentClient) SessionSkills(_ context.Context) (agent.SkillsSnapshot, error) {
	var result wire.SessionSkillsResult
	if err := c.call(wire.MethodSessionSkills, wire.SessionSkillsParams{}, &result); err != nil {
		return agent.SkillsSnapshot{}, err
	}
	return result.Snapshot, nil
}

func (c *RemoteAgentClient) SessionTools(_ context.Context) (agent.ToolsSnapshot, error) {
	var result wire.SessionToolsResult
	if err := c.call(wire.MethodSessionTools, wire.SessionToolsParams{}, &result); err != nil {
		return agent.ToolsSnapshot{}, err
	}
	return result.Snapshot, nil
}

// SessionState reports the latest session_state notification the hub sent for
// one conversation session, if any.
func (c *RemoteAgentClient) SessionState(sessionID string) (wire.SessionStateParams, bool) {
	c.sessionStateMu.Lock()
	defer c.sessionStateMu.Unlock()
	state, ok := c.sessionStates[sessionID]
	return state, ok
}

// CreateSession asks the hub to create a fresh conversation session bound to
// directory (or the hub's default work directory when empty) and claim the
// controller role on it. The stored AttachParams travel with the call.
func (c *RemoteAgentClient) CreateSession(directory string) (wire.SessionsAttachResult, error) {
	var result wire.SessionsAttachResult
	if err := c.call(wire.MethodSessionsCreate, wire.SessionsCreateParams{
		Directory:    directory,
		AttachParams: c.attachParams,
	}, &result); err != nil {
		return wire.SessionsAttachResult{}, err
	}
	if result.SessionID != "" {
		c.setSessionID(result.SessionID)
	} else if result.Session != nil && result.Session.ID != "" {
		c.setSessionID(result.Session.ID)
	}
	if result.Session != nil && result.Session.Directory != "" {
		c.setSessionDirectory(result.Session.Directory)
	} else if directory != "" {
		c.setSessionDirectory(directory)
	}
	return result, nil
}

// AttachSession claims the controller role for one conversation session: a
// live join attaches to the running session outright, a closed row starts a
// restore handoff (the result carries an attach id to commit through
// CommitHubRestore). A session another connection controls comes back as a
// session_busy error. The stored AttachParams travel with the call.
func (c *RemoteAgentClient) AttachSession(sessionID string) (wire.SessionsAttachResult, error) {
	var result wire.SessionsAttachResult
	if err := c.call(wire.MethodSessionsAttach, wire.SessionsAttachParams{
		SessionID:    sessionID,
		AttachParams: c.attachParams,
	}, &result); err != nil {
		return wire.SessionsAttachResult{}, err
	}
	if result.SessionID != "" {
		c.setSessionID(result.SessionID)
	} else if sessionID != "" {
		c.setSessionID(sessionID)
	}
	if result.Session != nil && result.Session.Directory != "" {
		c.setSessionDirectory(result.Session.Directory)
	}
	return result, nil
}

// TakeoverSession claims the controller role on one conversation session,
// cleanly demoting any existing controller connection (such as a zombie SSH
// connection after laptop sleep/network change) without interrupting an
// in-flight turn. The stored AttachParams travel with the call.
func (c *RemoteAgentClient) TakeoverSession(sessionID string) (wire.SessionsAttachResult, error) {
	var result wire.SessionsAttachResult
	if err := c.call(wire.MethodSessionsTakeover, wire.SessionsTakeoverParams{
		SessionID:    sessionID,
		AttachParams: c.attachParams,
	}, &result); err != nil {
		return wire.SessionsAttachResult{}, err
	}
	if result.SessionID != "" {
		c.setSessionID(result.SessionID)
	} else if sessionID != "" {
		c.setSessionID(sessionID)
	}
	if result.Session != nil && result.Session.Directory != "" {
		c.setSessionDirectory(result.Session.Directory)
	}
	return result, nil
}

// RenameSession updates the attached conversation session's title on the hub.
func (c *RemoteAgentClient) RenameSession(title string) (wire.SessionsRenameResult, error) {
	var result wire.SessionsRenameResult
	if err := c.call(wire.MethodSessionsRename, wire.SessionsRenameParams{Title: title}, &result); err != nil {
		return wire.SessionsRenameResult{}, err
	}
	return result, nil
}

// ViewSession takes the read-only viewer role on one live session.
func (c *RemoteAgentClient) ViewSession(sessionID string) (wire.SessionsAttachResult, error) {
	var result wire.SessionsAttachResult
	if err := c.call(wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionID}, &result); err != nil {
		return wire.SessionsAttachResult{}, err
	}
	if result.SessionID != "" {
		c.setSessionID(result.SessionID)
	} else if sessionID != "" {
		c.setSessionID(sessionID)
	}
	if result.Session != nil && result.Session.Directory != "" {
		c.setSessionDirectory(result.Session.Directory)
	}
	return result, nil
}

// DetachSession releases this connection's controller claim on one session,
// leaving its runtime in the hub's detach grace.
func (c *RemoteAgentClient) DetachSession(sessionID string) error {
	return c.call(wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID}, nil)
}

// DeleteSession asks the hub to delete one closed, unleased conversation
// session row.
func (c *RemoteAgentClient) DeleteSession(sessionID string) error {
	return c.call(wire.MethodSessionsDelete, wire.SessionsSessionParams{SessionID: sessionID}, nil)
}

// WatchSession re-points the event stream at the session one attach just
// claimed: the subscription starts at the attach's journal cursor, and the
// client's last-delivered sequence is re-based synchronously inside
// readFrames() when the events_subscribe response arrives — strictly before
// the first replayed frame of the new session is read from the wire.
func (c *RemoteAgentClient) WatchSession(attach wire.SessionsAttachResult) (wire.EventsSubscribeResult, error) {
	var result wire.EventsSubscribeResult
	if err := c.callWithHook(wire.MethodEventsSubscribe, wire.EventsSubscribeParams{
		FromSeq:   attach.AttachSeq,
		SessionID: attach.SessionID,
	}, &result, 0, func(resp wire.Response) {
		if resp.Error == "" {
			c.lastSeq.Store(attach.AttachSeq)
		}
	}); err != nil {
		return wire.EventsSubscribeResult{}, err
	}
	// Consume the one-shot attach so a later Subscribe() does not overwrite
	// this session-scoped subscription with a plain FromSeq-0 one.
	c.attachOnce.Do(func() {})
	return result, nil
}

// TranscriptWindow asks one transcript page of one conversation session; an
// empty session id targets the session this connection is attached to.
func (c *RemoteAgentClient) TranscriptWindow(sessionID string, limit int, beforeItemID string) (wire.TranscriptTailResult, error) {
	var result wire.TranscriptTailResult
	if err := c.call(wire.MethodTranscriptTail, wire.TranscriptTailParams{
		SessionID: sessionID, Limit: limit, BeforeItemID: beforeItemID,
	}, &result); err != nil {
		return wire.TranscriptTailResult{}, err
	}
	return result, nil
}

// SessionsList lists conversation sessions through the hub, mapped to the
// session browser's row shape. An empty directory lists every directory the
// hub holds rows in.
func (c *RemoteAgentClient) SessionsList(directory string) ([]component.SessionBrowserRow, error) {
	var infos []wire.SessionRuntimeInfo
	if err := c.call(wire.MethodSessionsList, wire.SessionsListParams{Directory: directory}, &infos); err != nil {
		return nil, err
	}
	rows := make([]component.SessionBrowserRow, 0, len(infos))
	for _, info := range infos {
		rows = append(rows, component.SessionBrowserRow{
			ID: info.ID, Directory: info.Directory, Title: info.Title, Preview: info.Preview,
			State: info.State, Live: info.Live, Unread: info.Unread, UpdatedAt: info.UpdatedAt,
		})
	}
	return rows, nil
}

// SessionsDirectories lists the directories the hub holds conversation
// sessions in, newest-first.
func (c *RemoteAgentClient) SessionsDirectories() ([]string, error) {
	var directories []string
	if err := c.call(wire.MethodSessionsDirectories, struct{}{}, &directories); err != nil {
		return nil, err
	}
	return directories, nil
}

// HubDirs lists subdirectories on the hub host's filesystem.
func (c *RemoteAgentClient) HubDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	var result wire.HubDirsResult
	if err := c.call(wire.MethodHubDirs, params, &result); err != nil {
		return wire.HubDirsResult{}, err
	}
	return result, nil
}

// HubRecentDirs returns working directory suggestions aggregated from hub
// sessions. If connected to an older hub that does not implement
// hub_recent_dirs, it falls back to aggregating SessionsList("") client-side.
func (c *RemoteAgentClient) HubRecentDirs() (wire.HubRecentDirsResult, error) {
	var result wire.HubRecentDirsResult
	err := c.call(wire.MethodHubRecentDirs, struct{}{}, &result)
	if err == nil {
		return result, nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unknown method") {
		return wire.HubRecentDirsResult{}, err
	}
	rows, listErr := c.SessionsList("")
	if listErr != nil {
		return wire.HubRecentDirsResult{}, err
	}
	return aggregateRecentDirsFromSessionRows(rows), nil
}

// HubMkdir creates a single child directory inside params.Parent on the hub host.
func (c *RemoteAgentClient) HubMkdir(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
	var result wire.HubMkdirResult
	if err := c.call(wire.MethodHubMkdir, params, &result); err != nil {
		return wire.HubMkdirResult{}, err
	}
	return result, nil
}

func aggregateRecentDirsFromSessionRows(rows []component.SessionBrowserRow) wire.HubRecentDirsResult {
	byDir := make(map[string]*wire.HubRecentDir)
	for _, row := range rows {
		dir := strings.TrimSpace(row.Directory)
		if dir == "" {
			continue
		}
		title := strings.TrimSpace(row.Title)
		if title == "" {
			title = strings.TrimSpace(row.Preview)
		}
		entry, ok := byDir[dir]
		if !ok {
			entry = &wire.HubRecentDir{
				Path:        dir,
				LastUsedAt:  row.UpdatedAt,
				LatestTitle: title,
			}
			byDir[dir] = entry
		} else if row.UpdatedAt.After(entry.LastUsedAt) {
			entry.LastUsedAt = row.UpdatedAt
			if title != "" {
				entry.LatestTitle = title
			}
		} else if entry.LatestTitle == "" && title != "" {
			entry.LatestTitle = title
		}
		entry.SessionCount++
		switch row.State {
		case wire.SessionStateRunning:
			entry.RunningCount++
			entry.ActiveCount++
		case wire.SessionStateAttached:
			entry.ActiveCount++
		}
	}
	dirs := make([]wire.HubRecentDir, 0, len(byDir))
	for _, entry := range byDir {
		dirs = append(dirs, *entry)
	}
	sort.Slice(dirs, func(i, j int) bool {
		iRunning := dirs[i].RunningCount > 0
		jRunning := dirs[j].RunningCount > 0
		if iRunning != jRunning {
			return iRunning
		}
		iActive := dirs[i].ActiveCount > 0
		jActive := dirs[j].ActiveCount > 0
		if iActive != jActive {
			return iActive
		}
		if !dirs[i].LastUsedAt.Equal(dirs[j].LastUsedAt) {
			return dirs[i].LastUsedAt.After(dirs[j].LastUsedAt)
		}
		return dirs[i].Path < dirs[j].Path
	})
	return wire.HubRecentDirsResult{Directories: dirs}
}

// BackgroundSubagents detaches hub-side foreground subagents.
func (c *RemoteAgentClient) BackgroundSubagents() bool {
	var result wire.BackgroundSubagentsResult
	if err := c.callWithTimeout(wire.MethodBackgroundSubagents, struct{}{}, &result, controlRPCTimeout); err != nil {
		return false
	}
	return result.Active
}

// ExecutorsList reports the hub's executor overview: connected remote
// executors, saved profiles, and daemon-side ssh host hints. It is part of
// HubClient.
func (c *RemoteAgentClient) ExecutorsList() (wire.ExecutorsListResult, error) {
	var result wire.ExecutorsListResult
	if err := c.call(wire.MethodExecutorsList, struct{}{}, &result); err != nil {
		return wire.ExecutorsListResult{}, err
	}
	return result, nil
}

// ExecutorsHints returns daemon-side ssh host entries for the setup form's
// host autocomplete.
func (c *RemoteAgentClient) ExecutorsHints() ([]wire.ExecutorHostHint, error) {
	var result wire.ExecutorsHintsResult
	if err := c.call(wire.MethodExecutorsHints, wire.ExecutorsHintsParams{}, &result); err != nil {
		return nil, err
	}
	return result.Hints, nil
}

// ExecutorsConnect dials one saved profile hub-side; the hub attaches the
// stored remote-session credential inside the call, so a ready executor needs
// no client-side work-directory step.
func (c *RemoteAgentClient) ExecutorsConnect(profileID string) (wire.ExecutorsOpResult, error) {
	var result wire.ExecutorsOpResult
	if err := c.call(wire.MethodExecutorsConnect, wire.ExecutorsConnectParams{ProfileID: profileID}, &result); err != nil {
		return wire.ExecutorsOpResult{}, err
	}
	return result, nil
}

// ExecutorsCreate runs the setup step hub-side: mkdir when asked, remote
// session creation with a generated credential, profile persistence, and
// credential keying under the hub session.
func (c *RemoteAgentClient) ExecutorsCreate(params wire.ExecutorsCreateParams) (wire.ExecutorsOpResult, error) {
	var result wire.ExecutorsOpResult
	if err := c.call(wire.MethodExecutorsCreate, params, &result); err != nil {
		return wire.ExecutorsOpResult{}, err
	}
	return result, nil
}

// ExecutorsDelete removes one saved profile hub-side, closing its registry
// connection.
func (c *RemoteAgentClient) ExecutorsDelete(profileID string) error {
	return c.call(wire.MethodExecutorsDelete, wire.ExecutorsDeleteParams{ProfileID: profileID}, nil)
}

// ExecutorsDirs browses one remote filesystem through the hub.
func (c *RemoteAgentClient) ExecutorsDirs(params wire.ExecutorsDirsParams) (wire.ExecutorsDirsResult, error) {
	var result wire.ExecutorsDirsResult
	if err := c.call(wire.MethodExecutorsDirs, params, &result); err != nil {
		return wire.ExecutorsDirsResult{}, err
	}
	return result, nil
}

// ExecutorSwitch rebinds the hub-side session's workspace executor; "local"
// (or empty) restores the agent's local executor.
func (c *RemoteAgentClient) ExecutorSwitch(executorID string) (wire.ExecutorSwitchResult, error) {
	var result wire.ExecutorSwitchResult
	if err := c.call(wire.MethodExecutorSwitch, wire.ExecutorSwitchParams{ExecutorID: executorID}, &result); err != nil {
		return wire.ExecutorSwitchResult{}, err
	}
	return result, nil
}

// SandboxProfileCreate creates a Light Sandbox profile on the hub.
func (c *RemoteAgentClient) SandboxProfileCreate(params wire.SandboxProfileCreateParams) (wire.SandboxProfileInfo, error) {
	var result wire.SandboxProfileInfo
	if err := c.call(wire.MethodSandboxProfileCreate, params, &result); err != nil {
		return wire.SandboxProfileInfo{}, err
	}
	return result, nil
}

// SandboxProfileDelete removes a Light Sandbox profile on the hub.
func (c *RemoteAgentClient) SandboxProfileDelete(profileID string) error {
	return c.call(wire.MethodSandboxProfileDelete, wire.SandboxProfileDeleteParams{ProfileID: profileID}, nil)
}

// SandboxLocalPaths queries hub-host filesystem autocomplete suggestions.
func (c *RemoteAgentClient) SandboxLocalPaths(params wire.SandboxLocalPathsParams) (wire.SandboxLocalPathsResult, error) {
	var result wire.SandboxLocalPathsResult
	if err := c.call(wire.MethodSandboxLocalPaths, params, &result); err != nil {
		return wire.SandboxLocalPathsResult{}, err
	}
	return result, nil
}

// SandboxValidatePath expands and validates a hub-host path.
func (c *RemoteAgentClient) SandboxValidatePath(params wire.SandboxValidatePathParams) (wire.SandboxValidatePathResult, error) {
	var result wire.SandboxValidatePathResult
	if err := c.call(wire.MethodSandboxValidatePath, params, &result); err != nil {
		return wire.SandboxValidatePathResult{}, err
	}
	return result, nil
}

// SandboxStart launches a Light Sandbox container on the attached hub runtime.
func (c *RemoteAgentClient) SandboxStart(params wire.SandboxStartParams) (wire.SandboxStartResult, error) {
	var result wire.SandboxStartResult
	if err := c.call(wire.MethodSandboxStart, params, &result); err != nil {
		return wire.SandboxStartResult{}, err
	}
	return result, nil
}

// SandboxCancel cancels an in-flight sandbox_start on the attached hub runtime.
func (c *RemoteAgentClient) SandboxCancel() error {
	return c.callWithTimeout(wire.MethodSandboxCancel, wire.SandboxCancelParams{}, nil, controlRPCTimeout)
}

// SubagentsState reports the hub-side snapshot of one session's subagent tree:
// the list a viewer seeds its subagent tabs from when the children started
// before it attached. An empty sessionID follows this connection's session.
func (c *RemoteAgentClient) SubagentsState(sessionID string) (wire.SubagentsStateResult, error) {
	var result wire.SubagentsStateResult
	if err := c.call(wire.MethodSubagentsState, wire.SubagentsStateParams{SessionID: sessionID}, &result); err != nil {
		return wire.SubagentsStateResult{}, err
	}
	return result, nil
}

// SubagentInspect reads one windowed page of one subagent's hub-side
// transcript, paging through the same before_item_id cursor transcript_tail
// uses.
func (c *RemoteAgentClient) SubagentInspect(subagentID string, limit int, beforeItemID string) (wire.SubagentInspectResult, error) {
	var result wire.SubagentInspectResult
	params := wire.SubagentInspectParams{SubagentID: subagentID, Limit: limit, BeforeItemID: beforeItemID}
	if err := c.call(wire.MethodSubagentInspect, params, &result); err != nil {
		return wire.SubagentInspectResult{}, err
	}
	return result, nil
}

// TerminateSubagent cancels one specific subagent (controller only).
func (c *RemoteAgentClient) TerminateSubagent(subagentID, reason string) error {
	return c.call(wire.MethodTerminateSubagent, wire.TerminateSubagentParams{SubagentID: subagentID, Reason: reason}, nil)
}

// BackgroundSubagent detaches one specific active foreground subagent (controller only).
func (c *RemoteAgentClient) BackgroundSubagent(subagentID string) (bool, error) {
	var result wire.BackgroundSubagentResult
	if err := c.call(wire.MethodBackgroundSubagent, wire.BackgroundSubagentParams{SubagentID: subagentID}, &result); err != nil {
		return false, err
	}
	return result.Backgrounded, nil
}

// BashJobsState reports the hub-side snapshot of one session's bash jobs.
func (c *RemoteAgentClient) BashJobsState(sessionID string) (wire.BashJobsStateResult, error) {
	var result wire.BashJobsStateResult
	if err := c.call(wire.MethodBashJobsState, wire.BashJobsStateParams{SessionID: sessionID}, &result); err != nil {
		return wire.BashJobsStateResult{}, err
	}
	return result, nil
}

// BashJobInspect reads full metadata and output chunks for one bash job.
func (c *RemoteAgentClient) BashJobInspect(jobID, callID string) (wire.BashJobInspectResult, error) {
	var result wire.BashJobInspectResult
	params := wire.BashJobInspectParams{JobID: jobID, CallID: callID}
	if err := c.call(wire.MethodBashJobInspect, params, &result); err != nil {
		return wire.BashJobInspectResult{}, err
	}
	return result, nil
}

// BashJobTerminate terminates a running bash job on the attached session (controller only).
func (c *RemoteAgentClient) BashJobTerminate(jobID, callID string) error {
	return c.call(wire.MethodBashJobTerminate, wire.BashJobTerminateParams{JobID: jobID, CallID: callID}, nil)
}

// BackgroundBash detaches the active foreground bash command on the attached session.
func (c *RemoteAgentClient) BackgroundBash() bool {
	var result wire.BackgroundBashResult
	if err := c.callWithTimeout(wire.MethodBackgroundBash, struct{}{}, &result, controlRPCTimeout); err != nil {
		return false
	}
	return result.Backgrounded
}

// Authenticate sends the mandatory auth first frame on a hub daemon
// connection; every other RPC requires it.
func (c *RemoteAgentClient) Authenticate(token string) error {
	return c.AuthenticateWithIdentity(wire.AuthParams{Token: token})
}

// AuthenticateWithIdentity sends the mandatory auth first frame carrying
// optional client identity metadata and records the resolved Principal.
func (c *RemoteAgentClient) AuthenticateWithIdentity(params wire.AuthParams) error {
	var result wire.AuthResult
	if err := c.call(wire.MethodAuth, params, &result); err != nil {
		return err
	}
	c.connMu.Lock()
	c.authToken = params.Token
	c.authIdentity = params
	if result.User != nil {
		copied := *result.User
		c.currentUser = &copied
	}
	c.connMu.Unlock()
	return nil
}

// Shutdown asks the hub daemon to exit gracefully (final save, lease
// release, listener down). On an embedded hub without a daemon it reports
// the unavailable shutdown.
func (c *RemoteAgentClient) Shutdown() error {
	return c.callWithTimeout(wire.MethodShutdown, nil, nil, shutdownRPCTimeout)
}

// RestoreCommit acknowledges a prepared restore handoff; the hub installs
// the restored session as its active conversation and returns the restored
// baseline the client rebuilds its conversation view from.
func (c *RemoteAgentClient) RestoreCommit(attachID string) (wire.PrepareRestoreResult, error) {
	var result wire.PrepareRestoreResult
	if err := c.call(wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attachID}, &result); err != nil {
		return wire.PrepareRestoreResult{}, err
	}
	if result.Session.ID != "" {
		c.setSessionID(result.Session.ID)
	}
	if result.Session.Directory != "" {
		c.setSessionDirectory(result.Session.Directory)
	}
	return result, nil
}

// CommitHubRestore acknowledges a hub-held restore handoff opened by
// sessions_attach on a closed row.
func (c *RemoteAgentClient) CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error) {
	return c.RestoreCommit(attachID)
}

// RestoreReject refuses a prepared restore handoff and releases its lease.
func (c *RemoteAgentClient) RestoreReject(attachID string, reason string) error {
	return c.call(wire.MethodRestoreReject, wire.RestoreRejectParams{AttachID: attachID, Reason: reason}, nil)
}

// SetInitialAttach remembers the full result of attaching to a hub session
// before RunWithHub starts (e.g. `golemmus tui --resume`), so the TUI hydrates
// identically to a /sessions attach.
func (c *RemoteAgentClient) SetInitialAttach(attached AttachedSession) {
	c.initialAttachMu.Lock()
	copyAttached := attached
	c.initialAttach = &copyAttached
	c.initialAttachMu.Unlock()
	if attached.Attach.SessionID != "" {
		c.setSessionID(attached.Attach.SessionID)
	} else if attached.Attach.Session != nil && attached.Attach.Session.ID != "" {
		c.setSessionID(attached.Attach.Session.ID)
	}
	if attached.Attach.Session != nil && attached.Attach.Session.Directory != "" {
		c.setSessionDirectory(attached.Attach.Session.Directory)
	}
}

// InitialAttach reports the full attached-session payload stored via
// SetInitialAttach, if any.
func (c *RemoteAgentClient) InitialAttach() (AttachedSession, bool) {
	c.initialAttachMu.Lock()
	defer c.initialAttachMu.Unlock()
	if c.initialAttach == nil {
		return AttachedSession{}, false
	}
	return *c.initialAttach, true
}

// SetPendingResume records that CLI startup requested --resume before a
// working directory was selected (remote SSH hub without --dir), so the TUI
// attempts to resume the newest available session in the directory chosen via
// the Directory Browser before falling back to a fresh session.
func (c *RemoteAgentClient) SetPendingResume(resume bool) {
	c.pendingResume.Store(resume)
}

// PendingResume reports whether startup --resume is deferred until the user
// selects a working directory in the inline Directory Browser.
func (c *RemoteAgentClient) PendingResume() bool {
	return c.pendingResume.Load()
}

// SetPendingSessionPick stores running/unread sessions found for directory at
// CLI startup (`--dir` / `ssh://host/path` / `--hub`) so the TUI presents the
// Step 2 workspace session picker instead of creating a new session eagerly.
func (c *RemoteAgentClient) SetPendingSessionPick(directory string, rows []component.SessionBrowserRow) {
	c.pendingSessionPickMu.Lock()
	c.pendingSessionPickDir = directory
	c.pendingSessionPickRows = append([]component.SessionBrowserRow(nil), rows...)
	c.hasPendingSessionPick = true
	c.pendingSessionPickMu.Unlock()
}

// PendingSessionPick reports the pre-fetched running/unread sessions queued at
// startup for the Step 2 workspace session picker, if any.
func (c *RemoteAgentClient) PendingSessionPick() (string, []component.SessionBrowserRow, bool) {
	c.pendingSessionPickMu.Lock()
	defer c.pendingSessionPickMu.Unlock()
	if !c.hasPendingSessionPick {
		return "", nil, false
	}
	return c.pendingSessionPickDir, append([]component.SessionBrowserRow(nil), c.pendingSessionPickRows...), true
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
