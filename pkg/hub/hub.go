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
//
// Attachment is per connection: every connection is attached to one runtime
// (the hub's default until it attaches a session explicitly) and carries a
// role on it — controller (implicit, which is the Phase 3 single-client
// behavior, or an explicit sessions_attach claim) or viewer (sessions_view).
// Only a controller may drive that runtime's agent; the role gate is applied
// at dispatch. Role changes and lifecycle transitions (live, detached under
// the detach grace, restoring, closed) are reported to the connections
// attached to that runtime as session_state notifications, and the grace/cursor
// bookkeeping a client needs to follow them stays client-side.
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

	// connRestores maps a (connection, session id) pair whose cold-attach
	// prepare_restore handoff is already pending to its attach id, so a
	// connection that repeats the prepare on a session it is already
	// restoring reuses the handoff instead of stacking another one. Guarded
	// by restoreMu.
	connRestores map[connRestoreKey]string

	// controller is the connection holding this runtime's explicit attach
	// claim, and graceTimer is the pending detach-grace close; both are
	// supervisor-owned and guarded by supervisor.mu. factoryBuilt marks a
	// runtime the supervisor's own factory constructed — only those are
	// grace-closed, so an adopted (hub.New) or primary runtime keeps the
	// Phase 3 lifecycle. turnMu guards the in-flight main-turn id the grace
	// drain waits on.
	controller    *conn
	graceTimer    *time.Timer
	factoryBuilt  bool
	turnMu        sync.Mutex
	activeTurnID  string
	agentExitOnce sync.Once

	// pendingExecutorCreds holds executor session credentials stored before
	// this runtime has a conversation row (a fresh default runtime that
	// connects an executor before its first send); credsMu guards them, and
	// flushPendingExecutorCredentials keys them under the row id once it
	// exists. See executors.go.
	credsMu              sync.Mutex
	pendingExecutorCreds map[string]db.ExecutorSessionCredential

	// titleSummarizer/titleSummarizeTimeout come from the supervisor config at
	// adopt time and feed the coordinator's one-shot hub-side title generation
	// (summarizer.go).
	titleSummarizer       func(string) (string, error)
	titleSummarizeTimeout time.Duration

	// subagentProjectors accumulate the transcript of each stamped child event
	// (event.SubagentID set by subagentEventPublisher) under its subagent id;
	// subagent_inspect serves windowed pages from them, and the main canonical
	// transcript never sees those events. projMu guards the map and each
	// projector. See subagent_rpc.go.
	subagentProjectors     map[string]*projector.Projector
	subagentProjectorOrder []string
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
// The default runtime is not embedded: hub-level access goes through
// defaultRuntime(), and nothing session-scoped is mirrored hub-level.
type Hub struct {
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
		rt:           rt,
		sup:          sup,
		conns:        make(map[*conn]struct{}),
		writeTimeout: DefaultConnectionWriteTimeout,
	}
	sup.hub = h
	if err := sup.adopt(rt); err != nil {
		return nil, err
	}
	// The adopted runtime is this hub's default: an empty supervisor config
	// cannot lazily build one.
	sup.mu.Lock()
	if sup.primary == nil {
		sup.primary = rt
	}
	sup.mu.Unlock()
	return h, nil
}

// SessionID reports the hub's default conversation session id, or "" when the
// default runtime has no persistence coordinator yet. It resolves through
// defaultRuntime().
func (h *Hub) SessionID() string {
	runtime := h.defaultRuntime()
	if runtime == nil {
		return ""
	}
	return runtime.SessionID()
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
		h.releaseConn(c)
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
	if requiresSessionController(request.Method) && !c.currentRole().isController() {
		response.Error = fmt.Sprintf("%s requires the session controller role", request.Method)
		c.respond(response)
		return
	}
	var result any
	switch request.Method {
	case wire.MethodPing:
		result = map[string]string{"status": "pong"}
	case wire.MethodSend:
		result, response.Error = h.handleSend(c, request)
	case wire.MethodTerminate:
		if runtime := c.attachedRuntime(); runtime != nil {
			runtime.Agent.Terminate()
		}
	case wire.MethodEventsSubscribe:
		h.handleSubscribe(c, request, &response)
		return
	case wire.MethodCommandsList:
		if runtime := c.attachedRuntime(); runtime != nil {
			result = runtime.Agent.Commands()
		} else {
			response.Error = fmt.Sprintf("%s: the hub has no default runtime", request.Method)
		}
	case wire.MethodSessionsScopeCycle:
		var params wire.ScopeCycleParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
			c.respond(response)
			return
		}
		if runtime := c.attachedRuntime(); runtime == nil {
			response.Error = fmt.Sprintf("%s: the hub has no default runtime", request.Method)
			c.respond(response)
			return
		} else {
			result = wire.ScopeResult{Scope: runtime.Agent.CycleSessionsScope(params.Delta)}
		}
	case wire.MethodSessionsScopeSet:
		var params wire.ScopeSetParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
			c.respond(response)
			return
		}
		runtime := c.attachedRuntime()
		if runtime == nil {
			response.Error = fmt.Sprintf("%s: the hub has no default runtime", request.Method)
			c.respond(response)
			return
		}
		runtime.Agent.SetSessionsScope(params.Scope)
		result = wire.ScopeResult{Scope: runtime.Agent.SessionsScope()}
	case wire.MethodBackgroundSubagents:
		if runtime := c.attachedRuntime(); runtime != nil {
			result = wire.BackgroundSubagentsResult{Active: runtime.Agent.BackgroundSubagents()}
		} else {
			result = wire.BackgroundSubagentsResult{}
		}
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
	case wire.MethodSessionsAttach:
		result, response.Error = h.handleSessionsAttach(c, request)
	case wire.MethodSessionsView:
		result, response.Error = h.handleSessionsView(c, request)
	case wire.MethodSessionsDetach:
		result, response.Error = h.handleSessionsDetach(c, request)
	case wire.MethodExecutorsList:
		result, response.Error = h.handleExecutorsList(c, request)
	case wire.MethodExecutorsConnect:
		result, response.Error = h.handleExecutorsConnect(c, request)
	case wire.MethodExecutorsCreate:
		result, response.Error = h.handleExecutorsCreate(c, request)
	case wire.MethodExecutorsDelete:
		result, response.Error = h.handleExecutorsDelete(request)
	case wire.MethodExecutorsDirs:
		result, response.Error = h.handleExecutorsDirs(c, request)
	case wire.MethodExecutorsHints:
		result, response.Error = h.handleExecutorsHints(request)
	case wire.MethodExecutorSwitch:
		result, response.Error = h.handleExecutorSwitch(c, request)
	case wire.MethodSubagentsState:
		result, response.Error = h.handleSubagentsState(c, request)
	case wire.MethodSubagentInspect:
		result, response.Error = h.handleSubagentInspect(c, request)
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
	if runtime == nil {
		return nil, "send: the hub has no default runtime"
	}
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
	if params.SessionID != "" {
		c.runtimeMu.Lock()
		claim := c.claim
		c.runtimeMu.Unlock()
		target, ok := h.sup.runtimeForSubscribe(params.SessionID)
		if !ok {
			response.Error = fmt.Sprintf("events_subscribe: no live runtime for session %s", params.SessionID)
			c.respond(*response)
			return
		}
		if claim != nil && claim != target {
			if detached := h.sup.releaseClaim(claim, c); detached {
				h.sup.notifyRuntimeState(claim, "", "", string(RuntimeStateDetached))
			}
			c.runtimeMu.Lock()
			c.claim = nil
			c.runtimeMu.Unlock()
		}
		c.runtimeMu.Lock()
		c.runtime = target
		c.runtimeMu.Unlock()
	}
	c.attachMu.Lock()
	defer c.attachMu.Unlock()
	if !c.resumeAfterGap() {
		response.Error = "connection closed"
		c.respond(*response)
		return
	}
	runtime := c.attachedRuntime()
	if runtime == nil {
		response.Error = "events_subscribe: the hub has no default runtime"
		c.respond(*response)
		return
	}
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

// requiresSessionController classifies the dispatch table per the Phase 4
// role gate: send, terminate, background_subagents, the sessions-scope
// mutations, and the restore handshake all mutate (or claim) the attached
// runtime's agent, so only that runtime's controller may call them. Everything
// else — ping, events_subscribe, transcript_tail, commands_list,
// sessions_view/detach/list/directories/newest_available, the hub-global data
// RPCs, and shutdown — a viewer may use; sessions_attach resolves its own
// busy/claim semantics in the handler.
func requiresSessionController(method string) bool {
	switch method {
	case wire.MethodSend, wire.MethodTerminate, wire.MethodBackgroundSubagents,
		wire.MethodSessionsScopeCycle, wire.MethodSessionsScopeSet,
		wire.MethodPrepareRestore, wire.MethodRestoreCommit, wire.MethodRestoreReject:
		return true
	default:
		return false
	}
}

// handleSessionsAttach claims the controller role on one conversation session.
// A live (or detached, or restoring) runtime answers with a live-join result
// carrying the journal cursor; a closed row first gets a factory-built,
// directory-bound runtime in restoring and a PrepareRestore-shaped handoff the
// client completes through restore_commit/restore_reject. A session another
// connection already controls reports the typed session_busy rejection.
func (h *Hub) handleSessionsAttach(c *conn, request wire.Request) (any, string) {
	var params wire.SessionsAttachParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SessionID == "" {
		return nil, "sessions_attach requires a session id"
	}

	runtime, cold, busy, err := h.sup.attachSession(params.SessionID, params.AttachParams, c)
	if err != nil {
		return nil, err.Error()
	}
	if busy {
		return nil, fmt.Sprintf("%s: session %s is already controlled by another connection", sessionBusyReason, params.SessionID)
	}

	c.runtimeMu.Lock()
	oldRuntime, oldClaim, oldRole := c.runtime, c.claim, c.role
	c.runtime, c.claim, c.role = runtime, runtime, roleController
	c.runtimeMu.Unlock()
	if oldClaim != nil && oldClaim != runtime {
		if detached := h.sup.releaseClaim(oldClaim, c); detached {
			h.sup.notifyRuntimeState(oldClaim, "", "", string(RuntimeStateDetached))
		}
	} else if oldRuntime != nil && oldRuntime != runtime && oldRole.isController() {
		// The connection was this runtime's implicit (Phase 3) controller and
		// moved on: the runtime detaches only when nobody else is left on it.
		if detached := h.sup.releaseIdleRuntime(oldRuntime); detached {
			h.sup.notifyRuntimeState(oldRuntime, "", "", string(RuntimeStateDetached))
		}
	}
	h.sup.notifyRuntimeState(runtime, params.SessionID, RoleWireController, string(runtime.currentState()))

	if !cold {
		return wire.SessionsAttachResult{
			SessionID: params.SessionID,
			Role:      RoleWireController,
			AttachSeq: runtime.Journal.lastSeq(),
			OldestSeq: runtime.Journal.oldest(),
		}, ""
	}

	// Cold attach: the just-built runtime's own directory-matched sessions
	// manager runs the restore lease, reusing the unchanged prepare/commit
	// handoff protocol.
	handoff, prepareErr := runtime.Agent.PrepareSessionRestore(params.SessionID)
	if prepareErr != nil {
		h.sup.clearClaim(runtime, c)
		c.runtimeMu.Lock()
		c.runtime, c.claim, c.role = nil, nil, roleNone
		c.runtimeMu.Unlock()
		h.sup.closeRuntimeNow(runtime)
		return nil, fmt.Sprintf("sessions_attach: %v", prepareErr)
	}
	attachID := uuid.NewString()
	runtime.registerRestore(attachID, handoff)
	h.sup.indexAttach(attachID, runtime)
	window, totalItems, windowErr := baselineWindow(handoff.Transcript())
	if windowErr != nil {
		runtime.rejectRestore(attachID, windowErr)
		h.sup.unindexAttach(attachID)
		h.sup.clearClaim(runtime, c)
		c.runtimeMu.Lock()
		c.runtime, c.claim, c.role = nil, nil, roleNone
		c.runtimeMu.Unlock()
		h.sup.closeRuntimeNow(runtime)
		return nil, fmt.Sprintf("sessions_attach: baseline window: %v", windowErr)
	}
	summary := sessionSummaryOf(handoff.Session())
	return wire.SessionsAttachResult{
		SessionID:  params.SessionID,
		Role:       RoleWireController,
		AttachID:   attachID,
		Session:    &summary,
		Window:     &window,
		TotalItems: totalItems,
		AttachSeq:  runtime.Journal.lastSeq(),
	}, ""
}

// handleSessionsView takes the read-only viewer role on one live runtime,
// allowed while it is restoring too: a viewer streams the baseline events that
// follow the commit. It never detaches anything: a controller claim the
// connection held on another runtime is released (that runtime goes detached
// under grace), matching the no-controller-leaks rule.
func (h *Hub) handleSessionsView(c *conn, request wire.Request) (any, string) {
	var params wire.SessionsSessionParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SessionID == "" {
		return nil, "sessions_view requires a session id"
	}
	c.runtimeMu.Lock()
	oldClaim := c.claim
	c.runtimeMu.Unlock()
	if oldClaim != nil && oldClaim != h.sup.runtimeFor(params.SessionID) {
		if detached := h.sup.releaseClaim(oldClaim, c); detached {
			h.sup.notifyRuntimeState(oldClaim, "", "", string(RuntimeStateDetached))
		}
		c.runtimeMu.Lock()
		c.claim = nil
		c.runtimeMu.Unlock()
	}
	runtime, ok := h.sup.viewSession(params.SessionID)
	if !ok {
		return nil, fmt.Sprintf("sessions_view: no live runtime for session %s; attach it first", params.SessionID)
	}
	c.runtimeMu.Lock()
	c.runtime, c.role = runtime, roleViewer
	c.runtimeMu.Unlock()
	h.sup.notifyRuntimeState(runtime, params.SessionID, RoleWireViewer, string(runtime.currentState()))
	return wire.SessionsAttachResult{
		SessionID: params.SessionID,
		Role:      RoleWireViewer,
		AttachSeq: runtime.Journal.lastSeq(),
		OldestSeq: runtime.Journal.oldest(),
	}, ""
}

// handleSessionsDetach ends a connection's controller claim on one runtime —
// the runtime then runs under the detach grace with its lease renewed — or,
// for a viewer, removes only that connection's own viewer role. The default
// (implicit) controller of the runtime it is attached to detaches that runtime
// like an explicit claim would.
func (h *Hub) handleSessionsDetach(c *conn, request wire.Request) (any, string) {
	var params wire.SessionsSessionParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SessionID == "" {
		return nil, "sessions_detach requires a session id"
	}
	target := h.sup.runtimeFor(params.SessionID)
	if target == nil {
		return nil, fmt.Sprintf("sessions_detach: unknown session %s", params.SessionID)
	}
	c.runtimeMu.Lock()
	attached, role := c.runtime, c.role
	if attached == nil {
		// An unattached connection implicitly follows the hub's default
		// runtime: that following is what a sessions_detach on the default's
		// session ends. The follow itself stays dynamic.
		attached = h.sup.peekDefaultRuntime()
	}
	c.role = roleNone
	c.runtimeMu.Unlock()
	if attached != target {
		c.runtimeMu.Lock()
		c.role = role
		c.runtimeMu.Unlock()
		return nil, fmt.Sprintf("sessions_detach: connection is not attached to session %s", params.SessionID)
	}
	detached := h.sup.detachConnection(c, target, role)
	if detached {
		h.sup.notifyRuntimeState(target, params.SessionID, "", string(RuntimeStateDetached))
	}
	return map[string]bool{"accepted": true}, ""
}

// releaseConn reports a closed connection to the supervisor: an explicit claim
// it held is released into the detach grace, and a runtime nobody else is
// attached to detaches. It notifies the affected runtime's other connections.
func (h *Hub) releaseConn(c *conn) {
	c.runtimeMu.Lock()
	runtime, role := c.runtime, c.role
	c.runtime, c.claim, c.role = nil, nil, roleNone
	c.runtimeMu.Unlock()
	if runtime == nil {
		// An unattached connection followed the hub's default runtime: its
		// departure may be what detaches the default.
		runtime = h.sup.peekDefaultRuntime()
		if runtime == nil {
			return
		}
	}
	if h.sup.connClosed(c, runtime, role) {
		h.sup.notifyRuntimeState(runtime, "", "", string(RuntimeStateDetached))
	}
}

// record fans this runtime's agent event stream into its canonical projector
// and its journal, mirroring the TUI's event routing (session_update.go
// agentEventMsg) for the main conversation. It also tracks the in-flight main
// turn so the detach-grace drain knows what to wait for.
func (rt *Runtime) record(events <-chan *agent.Event) {
	for event := range events {
		if event == nil {
			return
		}
		if event.Kind == agent.EventKindTurn {
			rt.turnMu.Lock()
			if event.End {
				if rt.activeTurnID == event.TurnID {
					rt.activeTurnID = ""
				}
			} else if rt.activeTurnID == "" {
				rt.activeTurnID = event.TurnID
			}
			rt.turnMu.Unlock()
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
	case event.SubagentID != "":
		// Stamped child events belong to their own transcript: the runtime
		// accumulates a per-subagent projector (subagent_rpc.go) and the
		// canonical conversation never sees them.
		rt.projectSubagentEventLocked(event)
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
