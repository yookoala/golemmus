// Package hub hosts the embedded conversation hub: it owns the agent event
// journal, the canonical transcript projector, and session persistence,
// serving clients over JSON-lines RPC connections in the same framing style
// as the executor daemon.
//
// Hub state is per session runtime (supervisor.go): the supervisor owns a
// registry of runtimes, each holding its own agent, journal, projector,
// persistence coordinator, and restore handoffs. Hub itself holds transport
// state plus the default runtime, and every RPC is resolved against the
// runtime its connection is attached to.
//
// Event-gap bookkeeping is deliberately split: the hub reports gap ranges
// ({from_seq, oldest_seq}) against its per-runtime journal, while each client
// tracks its own cursor and deduplicates re-played frames (see
// pkg/ui/tui.RemoteAgentClient). The hub never remembers what a given
// connection has already seen — a client re-subscribes from its own last
// delivered sequence, and anything older than the reported oldest_seq is
// covered by the durable transcript baseline.
package hub

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// Runtime is one session's hub-owned state — the supervisor's runtime unit
// ("hubRuntime" in the Phase 4 plan): the session's agent, its canonical
// transcript projector, its sequenced event journal, its persistence binding
// with the coordinator that drives it, its lease heartbeat, and its restore
// handoffs. NewRuntime and NewRuntimeWithPersistence build one; the supervisor
// adopts it, records its agent's events, and starts its heartbeat.
type Runtime struct {
	Agent     *agent.Agent
	Projector *projector.Projector
	Journal   *journal
	Database  *db.DB
	Directory string

	// Hub back-reference and the per-runtime state that used to sit on Hub.
	// projMu guards projector mutations (the recorder, send-time appends, and
	// restore swaps all mutate it), coordinatorMu guards the coordinator swap.
	hub            *Hub
	projMu         sync.Mutex
	coordinator    *coordinator
	coordinatorMu  sync.Mutex
	recorderCancel func()
	heartbeatDone  chan struct{}
	closeOnce      sync.Once
	restoreMu      sync.Mutex
	restores       map[string]*session.SessionRestoreHandoff

	// stateMu guards the lifecycle state (runtimeState) the supervisor drives:
	// closed → restoring → live → detached → closed.
	stateMu sync.Mutex
	state   runtimeState
}

// NewRuntime builds the hub-owned runtime around an agent.
func NewRuntime(a *agent.Agent) *Runtime {
	return &Runtime{
		Agent:         a,
		Projector:     projector.New(),
		Journal:       newJournal(DefaultJournalWindow),
		heartbeatDone: make(chan struct{}),
	}
}

// NewRuntimeWithPersistence builds a runtime that owns conversation session
// persistence in the given database and directory.
func NewRuntimeWithPersistence(a *agent.Agent, database *db.DB, directory string) (*Runtime, error) {
	canonical, err := db.CanonicalDirectory(directory)
	if err != nil {
		return nil, fmt.Errorf("resolve hub session directory: %w", err)
	}
	runtime := NewRuntime(a)
	runtime.Database = database
	runtime.Directory = canonical
	return runtime, nil
}

// Hub serves hub RPC over connections it is handed, dispatching each request
// against the runtime its connection is attached to. Its default attachment is
// the supervisor's default runtime, which is what the Phase 3 single-client
// behavior runs on.
//
// The default runtime is embedded so the Phase 3 hub-level surface — rt,
// projMu, coordinator, coordinatorMu, record, ensureCoordinator — *is* that
// runtime's state: nothing session-scoped is left hub-level.
type Hub struct {
	*Runtime
	rt             *Runtime
	sup            *supervisor
	closeOnce      sync.Once
	connMu         sync.Mutex
	conns          map[*conn]struct{}
	writeMu        sync.Mutex
	writeTimeout   time.Duration
	persistenceMu  sync.Mutex
	persistenceErr error
	shutdownMu     sync.Mutex
	shutdownHook   func()
}

// SetShutdownHook registers the function the shutdown RPC runs after its
// response has been queued to the requesting client. The daemon registers
// its own graceful close here; a hub without a hook (embedded mode) rejects
// the RPC.
func (h *Hub) SetShutdownHook(hook func()) {
	h.shutdownMu.Lock()
	h.shutdownHook = hook
	h.shutdownMu.Unlock()
}

// SetWriteTimeout bounds how long one connection write may block before the
// hub closes that connection with a final event_gap (master §5.3). It applies
// to connections opened after the call; zero keeps the default.
func (h *Hub) SetWriteTimeout(timeout time.Duration) {
	h.writeMu.Lock()
	if timeout > 0 {
		h.writeTimeout = timeout
	}
	h.writeMu.Unlock()
}

// currentWriteTimeout reports the connection write deadline new connections
// inherit.
func (h *Hub) currentWriteTimeout() time.Duration {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	return h.writeTimeout
}

// New adopts an externally built runtime as the hub's default runtime and
// starts recording it: the supervisor keeps the registry the hub dispatches
// through.
func New(rt *Runtime) (*Hub, error) {
	sup := newSupervisor(supervisorConfig{})
	h := &Hub{
		Runtime:      rt,
		rt:           rt,
		sup:          sup,
		conns:        make(map[*conn]struct{}),
		writeTimeout: DefaultConnectionWriteTimeout,
	}
	sup.hub = h
	if err := sup.adopt(rt); err != nil {
		return nil, err
	}
	return h, nil
}

// ensureCoordinator creates the runtime-owned conversation session row on
// demand: on the first send for a fresh start, or lazily after a failed
// resume. Restore commit installs its own adopted coordinator.
func (h *Hub) ensureCoordinator() error {
	return h.rt.ensureCoordinator()
}

// SessionID reports the hub's default conversation session id, or "" when the
// default runtime has no persistence coordinator yet.
func (h *Hub) SessionID() string {
	return h.rt.SessionID()
}

// defaultRuntime reports the runtime connections attach to when they attached
// no session explicitly: the supervisor's primary (default) runtime, which is
// the hub's own runtime.
func (h *Hub) defaultRuntime() *Runtime {
	if runtime := h.sup.defaultRuntime(); runtime != nil {
		return runtime
	}
	return h.rt
}

// Close rejects pending restore handoffs, performs every runtime's final
// persistence save and lease release, and detaches each runtime's recorder
// subscription.
func (h *Hub) Close() {
	h.closeOnce.Do(func() {
		h.connMu.Lock()
		conns := make([]*conn, 0, len(h.conns))
		for c := range h.conns {
			conns = append(conns, c)
		}
		h.connMu.Unlock()
		for _, c := range conns {
			c.beginClose()
		}
		h.recordPersistenceError(h.sup.closeRuntimes())
	})
}

// recordPersistenceError accumulates a persistence outcome reported by a
// runtime.
func (h *Hub) recordPersistenceError(err error) {
	if err == nil {
		return
	}
	h.persistenceMu.Lock()
	defer h.persistenceMu.Unlock()
	h.persistenceErr = errors.Join(h.persistenceErr, err)
}

// PersistenceError reports the final persistence outcome recorded by Close.
func (h *Hub) PersistenceError() error {
	h.persistenceMu.Lock()
	defer h.persistenceMu.Unlock()
	return h.persistenceErr
}

// ServeConn reads newline-delimited wire requests until the stream ends and
// closes the connection's subscriptions afterwards.
func (h *Hub) ServeConn(rw io.ReadWriteCloser) {
	h.serveReader(rw, bufio.NewReader(rw))
}

// serveReader runs the request loop over an already-buffered stream so a
// caller that consumed the first frames (the daemon's auth handshake) can
// hand the connection over without losing buffered bytes.
func (h *Hub) serveReader(rw io.ReadWriteCloser, reader *bufio.Reader) {
	c := newConn(h, rw)
	h.connMu.Lock()
	h.conns[c] = struct{}{}
	h.connMu.Unlock()
	defer func() {
		_ = rw.Close()
		c.beginClose()
		h.connMu.Lock()
		delete(h.conns, c)
		h.connMu.Unlock()
	}()
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var request wire.Request
			if decodeErr := json.Unmarshal(line, &request); decodeErr != nil {
				c.respond(wire.Response{Error: "invalid request frame"})
				continue
			}
			go h.handle(c, request)
		}
		if err != nil {
			return
		}
	}
}

func (h *Hub) handle(c *conn, request wire.Request) {
	response := wire.Response{ID: request.ID}
	var result any
	switch request.Method {
	case wire.MethodPing:
		result = map[string]string{"status": "pong"}
	case wire.MethodSend:
		result, response.Error = h.handleSend(c, request)
	case wire.MethodTerminate:
		c.attachedRuntime().Agent.Terminate()
	case wire.MethodEventsSubscribe:
		h.handleSubscribe(c, request, &response)
		return
	case wire.MethodCommandsList:
		result = c.attachedRuntime().Agent.Commands()
	case wire.MethodSessionsScopeCycle:
		var params wire.ScopeCycleParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
			c.respond(response)
			return
		}
		result = wire.ScopeResult{Scope: c.attachedRuntime().Agent.CycleSessionsScope(params.Delta)}
	case wire.MethodSessionsScopeSet:
		var params wire.ScopeSetParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
			c.respond(response)
			return
		}
		c.attachedRuntime().Agent.SetSessionsScope(params.Scope)
		result = wire.ScopeResult{Scope: c.attachedRuntime().Agent.SessionsScope()}
	case wire.MethodBackgroundSubagents:
		result = wire.BackgroundSubagentsResult{Active: c.attachedRuntime().Agent.BackgroundSubagents()}
	case wire.MethodPrepareRestore:
		result, response.Error = h.handlePrepareRestore(c, request)
	case wire.MethodRestoreCommit:
		result, response.Error = h.handleRestoreCommit(c, request)
	case wire.MethodRestoreReject:
		result, response.Error = h.handleRestoreReject(c, request)
	case wire.MethodTranscriptTail:
		result, response.Error = h.handleTranscriptTail(c, request)
	case wire.MethodPromptHistoryList:
		result, response.Error = h.handlePromptHistoryList(request)
	case wire.MethodPromptHistoryRecord:
		result, response.Error = h.handlePromptHistoryRecord(request)
	case wire.MethodSettingsGet:
		result, response.Error = h.handleSettingsGet(request)
	case wire.MethodSettingsSet:
		result, response.Error = h.handleSettingsSet(request)
	case wire.MethodSessionsNewestAvailable:
		result, response.Error = h.handleSessionsNewestAvailable(request)
	case wire.MethodSessionsList:
		result, response.Error = h.handleSessionsList(request)
	case wire.MethodSessionsDirectories:
		result, response.Error = h.handleSessionsDirectories(request)
	case wire.MethodShutdown:
		h.shutdownMu.Lock()
		hook := h.shutdownHook
		h.shutdownMu.Unlock()
		if hook == nil {
			response.Error = "hub shutdown is only available on a hub daemon"
			c.respond(response)
			return
		}
		// The hook runs only after the accepted response is queued, so the
		// closing daemon flushes it to the client before tearing streams down.
		defer hook()
		result = map[string]bool{"accepted": true}
	default:
		response.Error = fmt.Sprintf("unknown method %q", request.Method)
		c.respond(response)
		return
	}
	if result != nil {
		encoded, err := json.Marshal(result)
		if err != nil {
			c.respond(wire.Response{ID: request.ID, Error: fmt.Sprintf("encode result: %v", err)})
			return
		}
		response.Result = encoded
	}
	c.respond(response)
}

// handleSend mirrors the TUI submit-time transcript append before handing
// the request to the agent: user requests with a known turn commit their
// user message under "user:"+turnID (session_update.go submitPrompt), user
// requests without a turn stage it until the turn's first event arrives,
// and command requests contribute nothing until their command events
// arrive through the recorder.
func (h *Hub) handleSend(c *conn, request wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	var params wire.SendParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.Request.Kind != agent.RequestKindCommand && params.Request.Content != "" {
		if err := runtime.ensureCoordinator(); err != nil {
			return nil, fmt.Sprintf("hub persistence: %v", err)
		}
		model := runtime.Agent.ActiveModelState()
		runtime.projMu.Lock()
		if params.Request.TurnID != "" {
			if err := runtime.Projector.AppendUserMessageForTurn("user:"+params.Request.TurnID, params.Request.TurnID, params.Request.Content, model.ModelID, model.ProviderName); err != nil {
				runtime.Projector.AppendError(err)
			}
		} else {
			runtime.Projector.PendingUserMessage(params.Request.Content, model.ModelID, model.ProviderName)
		}
		runtime.projMu.Unlock()
	}
	if err := runtime.Agent.Send(&params.Request); err != nil {
		return nil, err.Error()
	}
	return map[string]bool{"accepted": true}, ""
}

// handleSubscribe attaches, or re-attaches, the connection to its runtime's
// journal. The attach response and the replay frames are queued ahead of any
// live frame: handleSubscribe holds the connection's attach lock while it
// queues and the fan-out closure takes the same lock, so a live frame cannot
// overtake the replay it belongs behind. A re-subscribe after an event_gap
// reopens the connection's queue and cancels the pending gap close.
func (h *Hub) handleSubscribe(c *conn, request wire.Request, response *wire.Response) {
	var params wire.EventsSubscribeParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
		c.respond(*response)
		return
	}
	c.attachMu.Lock()
	defer c.attachMu.Unlock()
	if !c.resumeAfterGap() {
		response.Error = "connection closed"
		c.respond(*response)
		return
	}
	runtime := c.attachedRuntime()
	cancel, replayed, oldestSeq := runtime.Journal.subscribe(params.FromSeq, c.deliverEvent)
	c.replaceSubscribeCancel(cancel)
	attachSeq := params.FromSeq
	if len(replayed) > 0 {
		attachSeq = replayed[len(replayed)-1].Seq
	} else if last := runtime.Journal.lastSeq(); last > attachSeq {
		attachSeq = last
	}
	result, err := json.Marshal(wire.EventsSubscribeResult{AttachSeq: attachSeq, OldestSeq: oldestSeq})
	if err != nil {
		response.Error = fmt.Sprintf("encode result: %v", err)
		c.respond(*response)
		return
	}
	response.Result = result
	attachResponse := *response
	queued := c.enqueue(outboundFrame{response: &attachResponse})
	for _, frame := range replayed {
		if !queued {
			break
		}
		queued = c.queueEvent(frame)
	}
}

// record fans this runtime's agent event stream into its canonical projector
// and its journal, mirroring the TUI's event routing (session_update.go
// agentEventMsg) for the main conversation.
func (rt *Runtime) record(events <-chan *agent.Event) {
	for event := range events {
		if event == nil {
			return
		}
		rt.projMu.Lock()
		rt.projectEventLocked(event)
		rt.projMu.Unlock()
		attachID := event.AttachID
		if event.Kind == agent.EventKindSession && event.SessionHandoff != nil {
			// The handoff is a runtime pointer that cannot cross the wire:
			// hold it under an attach id the client can commit or reject
			// through the restore RPCs, exactly like a prepare_restore result.
			attachID = uuid.NewString()
			rt.registerRestore(attachID, event.SessionHandoff)
		}
		rt.Journal.append(wire.EventFrameOf(event, attachID))
	}
}

func (rt *Runtime) projectEventLocked(event *agent.Event) {
	switch {
	case event.Kind == agent.EventKindCommand && event.Command != nil && event.SubagentID == "":
		// Forwarded child-agent command events carry SubagentID on the parent
		// bus (subagentEventPublisher); the legacy TUI routed them to the
		// subagent tab, never the main conversation transcript, so the
		// canonical transcript must exclude them too.
		// restore_pending/restore_failed are client-interpreted codes the
		// TUI never fed to the main Conversation transcript.
		if event.Command.Name == agent.CommandSessions &&
			(event.Command.Code == "restore_pending" || event.Command.Code == "restore_failed") {
			return
		}
		rt.Projector.AppendCommandNotice(event)
	case (event.Kind == "" || event.Kind == agent.EventKindTurn) && event.SubagentID == "":
		if err := rt.Projector.Apply(event); err != nil {
			rt.Projector.AppendErrorForTurn(event.TurnID, err)
		}
	}
}

func mustJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage{}
	}
	return encoded
}
