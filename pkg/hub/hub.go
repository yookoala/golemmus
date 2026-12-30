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
// Attachment is per connection: new connections start unattached with roleNone
// until they explicitly call sessions_create, sessions_attach (controller), or
// sessions_view (viewer). Only a controller may drive that runtime's agent;
// the role gate is applied at dispatch. Role changes and lifecycle transitions
// (live, detached under the detach grace, restoring, closed) are reported to
// the connections attached to that runtime as session_state notifications, and
// the grace/cursor bookkeeping a client needs to follow them stays client-side.
package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/provider"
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
	recorderDone   chan struct{}
	heartbeatDone  chan struct{}
	closeOnce      sync.Once
	restoreMu      sync.Mutex
	restores       map[string]*session.SessionRestoreHandoff

	// stateMu guards the internal residency flags the supervisor drives:
	// restoring (cold attach handoff in flight), closing (shutting down before
	// final save so no concurrent attach/view can re-claim), closed (final
	// save and lease release completed), and unread (background work finished
	// with zero attached clients and has not yet been attached/viewed).
	stateMu   sync.Mutex
	restoring bool
	closing   bool
	closed    bool
	unread    bool

	// syntheticID identifies an in-memory runtime adopted via hub.New without
	// a database so callers can still attach to it by session id.
	syntheticID string

	// controllers holds every connection currently holding the controller role
	// on this runtime (multi-user Co-Driver support); lastPublicState,
	// idleSince, cooldownTimer, and cooldownGen track public state transitions
	// and idle warm-cooldown eviction. All five are supervisor-owned and
	// guarded by supervisor.mu. turnMu guards the in-flight main-turn id.
	controllers     map[*conn]struct{}
	lastPublicState string
	idleSince       time.Time
	cooldownTimer   *time.Timer
	cooldownGen     uint64
	turnMu          sync.Mutex
	activeTurnID    string
	agentExitOnce   sync.Once

	// sendMu serializes human prompt submission (handleSend), hub-internal
	// queue dispatch (sendUserPrompt), and rewind execution (handleRewindExecute)
	// so concurrent Co-Drivers cannot race into the same idle turn.
	// Lock ordering: sendMu is strictly outside projMu, turnMu, Journal.mu,
	// coordinatorMu, and s.mu, and is never held across blocking waits.
	sendMu sync.Mutex

	// cmdOwnerMu guards commandOwners, mapping Request.ID -> requesting *conn
	// so interactive EventKindSelection popups are delivered only to the
	// caller that issued the slash command instead of all Co-Drivers.
	cmdOwnerMu        sync.Mutex
	commandOwners     map[string]*conn
	commandOwnerOrder []string

	// titleRoute/titleModel/titleSummarizeTimeout come from the supervisor
	// config at adopt time and feed the coordinator's one-shot hub-side title
	// generation (summarizer.go): the daemon configuration's fallback route,
	// used only when the conversation's agent has no active model.
	titleRoute            *provider.ProviderConfig
	titleModel            string
	titleSummarizeTimeout time.Duration

	// subagentProjectors accumulate the transcript of each stamped child event
	// (event.SubagentID set by subagentEventPublisher) under its subagent id;
	// subagent_inspect serves windowed pages from them, and the main canonical
	// transcript never sees those events. projMu guards the map and each
	// projector. See subagent_rpc.go.
	subagentProjectors     map[string]*projector.Projector
	subagentProjectorOrder []string

	// sandboxInit tracks an in-flight Light Sandbox container initiation for
	// this runtime so sandbox_cancel, executor_switch, and runtime close can
	// cancel and wait boundedly without leaking started containers.
	sandboxInitMu sync.Mutex
	sandboxInit   *sandboxInitState

	// timeline tracks rewind prompt checkpoints, compaction boundaries, and
	// the uncommitted in-memory /fast-forward tail.
	timeline *session.Timeline

	// Queue is the session's instruction queue (decision 012): an ordered,
	// persisted list of user instructions outside the conversation timeline.
	// Its own mutex guards mutations; the hub registers a notifier that
	// broadcasts queue_update to attached clients and saves the new snapshot.
	Queue *Queue

	// hook is the turn-end hook (decision 012, pkg/hub/hook.go): it reacts to
	// main-turn idle boundaries seen by the recorder — cancel/error demotion,
	// branch-out for a doing item, user-input supremacy, reply reset, and
	// auto-advance with one-shot ready/paused notices. nil when not started.
	hook *turnHook

	// noticeSink is an optional observer for queue control notices (hook
	// ready/paused lines, branch-out failure notices) invoked alongside the
	// transcript append. Tests use it to observe notices without a projector.
	noticeSink func(text string)

	// rateMu guards hub-owned token speed tracking (speed_stats.go) so all
	// throughput calculations use strictly the hub's clock.
	rateMu        sync.Mutex
	mainRate      agent.TokenRateTracker
	subagentRates map[string]*agent.TokenRateTracker
	subagentBg    map[string]bool
}

const maxCommandOwners = 256

// hasControllers reports whether at least one connection holds the controller
// role on this runtime. Caller must hold supervisor.mu.
func (rt *Runtime) hasControllers() bool {
	return rt != nil && len(rt.controllers) > 0
}

// isController reports whether c currently holds the controller role on this
// runtime. Caller must hold supervisor.mu.
func (rt *Runtime) isController(c *conn) bool {
	if rt == nil || c == nil {
		return false
	}
	_, ok := rt.controllers[c]
	return ok
}

// controllerCount reports the number of active controllers on this runtime.
// Caller must hold supervisor.mu.
func (rt *Runtime) controllerCount() int {
	if rt == nil {
		return 0
	}
	return len(rt.controllers)
}

// addController registers c as a controller on this runtime. Caller must hold
// supervisor.mu.
func (rt *Runtime) addController(c *conn) {
	if rt == nil || c == nil {
		return
	}
	if rt.controllers == nil {
		rt.controllers = make(map[*conn]struct{})
	}
	rt.controllers[c] = struct{}{}
}

// removeController removes c from this runtime's controller set and reports
// whether c was present. Caller must hold supervisor.mu.
func (rt *Runtime) removeController(c *conn) bool {
	if rt == nil || c == nil || rt.controllers == nil {
		return false
	}
	if _, ok := rt.controllers[c]; !ok {
		return false
	}
	delete(rt.controllers, c)
	return true
}

func (rt *Runtime) hasActiveMainTurn() bool {
	if rt == nil {
		return false
	}
	rt.turnMu.Lock()
	defer rt.turnMu.Unlock()
	return rt.activeTurnID != ""
}

func (rt *Runtime) registerCommandOwner(commandID string, c *conn) {
	if rt == nil || commandID == "" || c == nil {
		return
	}
	rt.cmdOwnerMu.Lock()
	defer rt.cmdOwnerMu.Unlock()
	if rt.commandOwners == nil {
		rt.commandOwners = make(map[string]*conn)
	}
	if _, exists := rt.commandOwners[commandID]; !exists {
		rt.commandOwnerOrder = append(rt.commandOwnerOrder, commandID)
	}
	rt.commandOwners[commandID] = c
	for len(rt.commandOwnerOrder) > maxCommandOwners {
		evict := rt.commandOwnerOrder[0]
		rt.commandOwnerOrder = rt.commandOwnerOrder[1:]
		delete(rt.commandOwners, evict)
	}
}

func (rt *Runtime) takeCommandOwner(commandID string) *conn {
	if rt == nil || commandID == "" {
		return nil
	}
	rt.cmdOwnerMu.Lock()
	defer rt.cmdOwnerMu.Unlock()
	owner, ok := rt.commandOwners[commandID]
	if !ok {
		return nil
	}
	delete(rt.commandOwners, commandID)
	return owner
}

func (rt *Runtime) clearCommandOwner(c *conn) {
	if rt == nil || c == nil {
		return
	}
	rt.cmdOwnerMu.Lock()
	defer rt.cmdOwnerMu.Unlock()
	for id, owner := range rt.commandOwners {
		if owner == c {
			delete(rt.commandOwners, id)
		}
	}
}

// emitMultiUserNotice appends and broadcasts a concise attributed control
// notice when more than one connection is attached to this runtime. Single-
// client sessions emit nothing so existing UX and tests stay unchanged.
func (rt *Runtime) emitMultiUserNotice(actor *conn, action string) {
	if rt == nil || actor == nil || action == "" || rt.hub == nil || rt.hub.sup == nil {
		return
	}
	if rt.hub.sup.attachedConnCount(rt) <= 1 {
		return
	}
	name := actor.principal().DisplayName
	if name == "" {
		name = "user"
	}
	rt.emitQueueNotice(fmt.Sprintf("[%s %s]", name, action))
}

// NewRuntime builds the hub-owned runtime around an agent.
func NewRuntime(a *agent.Agent) *Runtime {
	return &Runtime{
		Agent:         a,
		Projector:     projector.New(),
		Journal:       newJournal(DefaultJournalWindow),
		heartbeatDone: make(chan struct{}),
		timeline:      session.NewTimeline(),
		Queue:         NewQueue(),
		controllers:   make(map[*conn]struct{}),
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
// against the runtime its connection is attached to.
type Hub struct {
	sup            *supervisor
	pairing        *PairingManager
	closeOnce      sync.Once
	connMu         sync.Mutex
	conns          map[*conn]struct{}
	writeMu        sync.Mutex
	writeTimeout   time.Duration
	connQueueSize  int
	persistenceMu  sync.Mutex
	persistenceErr error
	shutdownMu     sync.Mutex
	shutdownHook   func()
}

// Pairing returns the hub's PairingManager.
func (h *Hub) Pairing() *PairingManager {
	if h == nil {
		return nil
	}
	return h.pairing
}

// SetPairingInfo registers the hub's active web / WebRTC endpoints so
// pair_create can return ready-to-scan URLs.
func (h *Hub) SetPairingInfo(info PairingEndpointInfo) {
	if h != nil && h.pairing != nil {
		h.pairing.SetEndpointInfo(info)
	}
}

// PairingInfo returns the hub's registered web / WebRTC endpoint metadata.
func (h *Hub) PairingInfo() PairingEndpointInfo {
	if h == nil || h.pairing == nil {
		return PairingEndpointInfo{}
	}
	return h.pairing.EndpointInfo()
}

func (h *Hub) database() *db.DB {
	if h == nil || h.sup == nil {
		return nil
	}
	return h.sup.cfg.DB
}

func (h *Hub) broadcastNotification(method string, params any) {
	if h == nil {
		return
	}
	h.connMu.Lock()
	conns := make([]*conn, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	h.connMu.Unlock()
	for _, c := range conns {
		c.notify(method, params)
	}
}

func (h *Hub) disconnectDevice(deviceID string) int {
	if h == nil || deviceID == "" {
		return 0
	}
	h.connMu.Lock()
	var victims []*conn
	for c := range h.conns {
		if c.principal().DeviceID == deviceID {
			victims = append(victims, c)
		}
	}
	h.connMu.Unlock()
	for _, c := range victims {
		c.beginClose()
	}
	return len(victims)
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

func (h *Hub) setConnectionQueueSize(size int) {
	h.writeMu.Lock()
	h.connQueueSize = size
	h.writeMu.Unlock()
}

func (h *Hub) currentConnectionQueueSize() int {
	h.writeMu.Lock()
	size := h.connQueueSize
	h.writeMu.Unlock()
	if size <= 0 {
		return MaxConnectionQueue
	}
	return size
}

// New adopts an externally built runtime into a supervisor-backed hub and
// starts recording it. If the runtime is persistence-bound, its coordinator
// and ConversationSession row are created immediately so it has a real session
// ID; otherwise a synthetic session ID is assigned so clients can attach to it
// through sessions_attach.
func New(rt *Runtime) (*Hub, error) {
	sup := newSupervisor(supervisorConfig{
		DB:      rt.Database,
		WorkDir: rt.Directory,
	})
	h := &Hub{
		sup:          sup,
		conns:        make(map[*conn]struct{}),
		writeTimeout: DefaultConnectionWriteTimeout,
	}
	h.pairing = NewPairingManager(rt.Database, h.broadcastNotification)
	sup.hub = h
	if (rt.Database == nil || rt.Directory == "") && rt.SessionID() == "" {
		rt.syntheticID = uuid.NewString()
	}
	if err := sup.adopt(rt); err != nil {
		return nil, err
	}
	if rt.Database != nil && rt.Directory != "" {
		if _, err := rt.ensureCoordinator(); err != nil {
			sup.closeRuntimeNow(rt)
			return nil, err
		}
	}
	return h, nil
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
		h.sup.closeMCPManager()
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

// serveReader runs the request loop over an already-buffered stream with the
// default "local" principal (used by in-process unit tests).
func (h *Hub) serveReader(rw io.ReadWriteCloser, reader *bufio.Reader) {
	h.serveReaderWithPrincipal(rw, reader, defaultLocalPrincipal())
}

// serveReaderWithPrincipal runs the request loop over an already-buffered
// stream with an authenticated Principal so a caller that consumed the auth
// handshake can hand the connection over without losing buffered bytes.
func (h *Hub) serveReaderWithPrincipal(rw io.ReadWriteCloser, reader *bufio.Reader, principal wire.Principal) {
	c := newConnWithPrincipal(h, rw, principal)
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

// authorize is the centralized dispatch authorization gate for Hub.handle.
// Currently checks session controller role for mutating session RPCs; future
// RBAC / per-user permission checks slot in here without dispatch refactors.
func (h *Hub) authorize(c *conn, method string) string {
	if requiresSessionController(method) && !c.currentRole().isController() {
		return fmt.Sprintf("%s requires the session controller role", method)
	}
	return ""
}

func (h *Hub) handle(c *conn, request wire.Request) {
	response := wire.Response{ID: request.ID}
	if authErr := h.authorize(c, request.Method); authErr != "" {
		response.Error = authErr
		c.respond(response)
		return
	}
	var result any
	switch request.Method {
	case wire.MethodPing:
		result = map[string]any{"status": "pong", "protocol_version": wire.ProtocolVersion}
	case wire.MethodSend:
		result, response.Error = h.handleSend(c, request)
	case wire.MethodQueueSend:
		result, response.Error = h.handleQueueSend(c, request)
	case wire.MethodTerminate:
		if runtime := c.attachedRuntime(); runtime != nil {
			runtime.Agent.Terminate()
			runtime.emitMultiUserNotice(c, "terminated the turn")
		}
	case wire.MethodPause:
		result, response.Error = h.handlePause(c)
	case wire.MethodUnpause:
		result, response.Error = h.handleUnpause(c)
	case wire.MethodEventsSubscribe:
		h.handleSubscribe(c, request, &response)
		return
	case wire.MethodCommandsList:
		if runtime := c.attachedRuntime(); runtime != nil {
			result = runtime.Agent.Commands()
		} else {
			response.Error = fmt.Sprintf("%s: no attached session", request.Method)
		}
	case wire.MethodBackgroundSubagents:
		if runtime := c.attachedRuntime(); runtime != nil {
			result = wire.BackgroundSubagentsResult{Active: runtime.Agent.BackgroundSubagents()}
		} else {
			result = wire.BackgroundSubagentsResult{}
		}
	case wire.MethodRestoreCommit:
		result, response.Error = h.handleRestoreCommit(c, request)
	case wire.MethodRestoreReject:
		result, response.Error = h.handleRestoreReject(c, request)
	case wire.MethodTranscriptTail:
		result, response.Error = h.handleTranscriptTail(c, request)
	case wire.MethodPromptHistoryList:
		result, response.Error = h.handlePromptHistoryList(c, request)
	case wire.MethodPromptHistoryRecord:
		result, response.Error = h.handlePromptHistoryRecord(c, request)
	case wire.MethodSettingsGet:
		result, response.Error = h.handleSettingsGet(c, request)
	case wire.MethodSettingsSet:
		result, response.Error = h.handleSettingsSet(c, request)
	case wire.MethodSessionsNewestAvailable:
		result, response.Error = h.handleSessionsNewestAvailable(request)
	case wire.MethodSessionsList:
		result, response.Error = h.handleSessionsList(request)
	case wire.MethodSessionsDirectories:
		result, response.Error = h.handleSessionsDirectories(request)
	case wire.MethodHubDirs:
		result, response.Error = h.handleHubDirs(request)
	case wire.MethodHubRecentDirs:
		result, response.Error = h.handleHubRecentDirs(request)
	case wire.MethodHubMkdir:
		result, response.Error = h.handleHubMkdir(request)
	case wire.MethodSessionsCreate:
		result, response.Error = h.handleSessionsCreate(c, request)
	case wire.MethodSessionsAttach:
		result, response.Error = h.handleSessionsAttach(c, request)
	case wire.MethodSessionsTakeover:
		result, response.Error = h.handleSessionsTakeover(c, request)
	case wire.MethodSessionsView:
		result, response.Error = h.handleSessionsView(c, request)
	case wire.MethodSessionsDetach:
		result, response.Error = h.handleSessionsDetach(c, request)
	case wire.MethodSessionsDelete:
		result, response.Error = h.handleSessionsDelete(request)
	case wire.MethodSessionsRename:
		result, response.Error = h.handleSessionsRename(c, request)
	case wire.MethodSessionsExport:
		result, response.Error = h.handleSessionsExport(request)
	case wire.MethodSessionsImport:
		result, response.Error = h.handleSessionsImport(request)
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
	case wire.MethodSandboxProfileCreate:
		result, response.Error = h.handleSandboxProfileCreate(request)
	case wire.MethodSandboxProfileDelete:
		result, response.Error = h.handleSandboxProfileDelete(request)
	case wire.MethodSandboxLocalPaths:
		result, response.Error = h.handleSandboxLocalPaths(request)
	case wire.MethodSandboxValidatePath:
		result, response.Error = h.handleSandboxValidatePath(request)
	case wire.MethodSandboxStart:
		result, response.Error = h.handleSandboxStart(c, request)
	case wire.MethodSandboxCancel:
		result, response.Error = h.handleSandboxCancel(c, request)
	case wire.MethodSubagentsState:
		result, response.Error = h.handleSubagentsState(c, request)
	case wire.MethodSubagentInspect:
		result, response.Error = h.handleSubagentInspect(c, request)
	case wire.MethodTerminateSubagent:
		result, response.Error = h.handleTerminateSubagent(c, request)
	case wire.MethodBackgroundSubagent:
		result, response.Error = h.handleBackgroundSubagent(c, request)
	case wire.MethodBashJobsState:
		result, response.Error = h.handleBashJobsState(c, request)
	case wire.MethodBashJobInspect:
		result, response.Error = h.handleBashJobInspect(c, request)
	case wire.MethodBashJobTerminate:
		result, response.Error = h.handleBashJobTerminate(c, request)
	case wire.MethodBackgroundBash:
		result, response.Error = h.handleBackgroundBash(c, request)
	case wire.MethodRewindTimeline:
		result, response.Error = h.handleRewindTimeline(c, request)
	case wire.MethodRewindPreview:
		result, response.Error = h.handleRewindPreview(c, request)
	case wire.MethodRewindExecute:
		result, response.Error = h.handleRewindExecute(c, request)
	case wire.MethodContextUsage:
		result, response.Error = h.handleContextUsage(c, request)
	case wire.MethodModelInfo:
		result, response.Error = h.handleModelInfo(c, request)
	case wire.MethodSessionSkills:
		result, response.Error = h.handleSessionSkills(c, request)
	case wire.MethodSessionTools:
		result, response.Error = h.handleSessionTools(c, request)
	case wire.MethodQueueList, wire.MethodQueueAdd, wire.MethodQueueEdit, wire.MethodQueueRemove, wire.MethodQueueReorder, wire.MethodQueueSetPaused:
		result, response.Error = h.handleQueueRPC(c, request.Method, request)
	case wire.MethodPairCreate:
		result, response.Error = h.handlePairCreate(request)
	case wire.MethodPairListPending:
		result, response.Error = h.handlePairListPending()
	case wire.MethodPairApprove:
		result, response.Error = h.handlePairApprove(request)
	case wire.MethodPairDeny:
		result, response.Error = h.handlePairDeny(request)
	case wire.MethodDevicesList:
		result, response.Error = h.handleDevicesList(request)
	case wire.MethodDevicesRevoke:
		result, response.Error = h.handleDevicesRevoke(request)
	case wire.MethodMCPList:
		result, response.Error = h.handleMCPList()
	case wire.MethodMCPReconnect:
		result, response.Error = h.handleMCPReconnect(request)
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
//
// Plan §6: a human prompt that carries no turn id is the busy-state offer
// path — the hub mints its turn id and, while the main conversation is busy,
// the prompt is offered to the instruction queue instead of being dropped
// (see runtime.OfferPromptToQueue). Queued items never enter history, the
// transcript, or the rewind timeline; the queue_update notification confirms
// the offer to every client.
func (h *Hub) handleSend(c *conn, request wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "send: no attached session"
	}
	var params wire.SendParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.Request.Kind == agent.RequestKindCommand {
		if params.Request.ID != "" {
			runtime.registerCommandOwner(params.Request.ID, c)
		}
		if err := runtime.Agent.Send(&params.Request); err != nil {
			return nil, err.Error()
		}
		return wire.SendResult{Accepted: true}, ""
	}
	isHumanPrompt := params.Request.Content != "" && (params.Request.Kind == "" || params.Request.Kind == agent.RequestKindUser)
	if !isHumanPrompt {
		if params.Request.Content != "" {
			if _, err := runtime.ensureCoordinator(); err != nil {
				return nil, fmt.Sprintf("hub persistence: %v", err)
			}
		}
		if err := runtime.Agent.Send(&params.Request); err != nil {
			return nil, err.Error()
		}
		return wire.SendResult{Accepted: true}, ""
	}

	if _, err := runtime.ensureCoordinator(); err != nil {
		return nil, fmt.Sprintf("hub persistence: %v", err)
	}

	principal := c.principal()
	runtime.sendMu.Lock()
	if runtime.IsPausedOrPausing() {
		runtime.sendMu.Unlock()
		return nil, "session is paused — run /unpause to resume"
	}
	if runtime.hasActiveMainTurn() {
		if runtime.OfferPromptToQueueWithAuthor(params.Request.Content, principal.UserID, principal.DisplayName) {
			if runtime.hook != nil {
				runtime.hook.clearUserInput()
			}
			runtime.sendMu.Unlock()
			return wire.SendResult{Accepted: true, Queued: true}, ""
		}
	}

	turnID := params.Request.TurnID
	if turnID == "" {
		turnID = uuid.NewString()
		params.Request.TurnID = turnID
	}
	// Reserve the active turn atomically before releasing sendMu so a
	// concurrent Co-Driver sending at the exact same instant diverts cleanly
	// to the queue instead of starting a second overlapping turn.
	runtime.turnMu.Lock()
	runtime.activeTurnID = turnID
	runtime.turnMu.Unlock()

	runtime.Agent.InitializeHistory()
	preHistory, _ := runtime.Agent.EncodeHistory()
	runtime.projMu.Lock()
	preSnap := runtime.Projector.Snapshot()
	runtime.projMu.Unlock()
	preTranscript, _ := json.Marshal(preSnap)
	model := runtime.Agent.ActiveModelState()
	runtime.projMu.Lock()
	if err := runtime.Projector.AppendUserMessageForTurnWithAuthor("user:"+turnID, turnID, params.Request.Content, model.ModelID, model.ProviderName, principal.UserID, principal.DisplayName); err != nil {
		runtime.Projector.AppendError(err)
	}
	runtime.projMu.Unlock()
	// Emit sequenced user_prompt through the agent event bus BEFORE Agent.Send
	// so every attached client receives it with a contiguous Seq strictly ahead
	// of the turn's first assistant frame.
	runtime.Agent.EmitUserPrompt(turnID, params.Request.Content, principal.UserID, principal.DisplayName, &model)

	// Send raw anonymous content to the LLM (no speaker prefixing).
	if err := runtime.Agent.Send(&params.Request); err != nil {
		runtime.turnMu.Lock()
		if runtime.activeTurnID == turnID {
			runtime.activeTurnID = ""
		}
		runtime.turnMu.Unlock()
		runtime.sendMu.Unlock()
		return nil, err.Error()
	}
	runtime.noteUserInput(turnID)
	if tl := runtime.currentTimeline(); tl != nil {
		tl.RecordPrompt(turnID, params.Request.Content, preHistory, preTranscript)
	}
	runtime.sendMu.Unlock()
	return wire.SendResult{Accepted: true, TurnID: turnID}, ""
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
		oldRuntime, oldRole := c.runtime, c.role
		c.runtimeMu.Unlock()
		target, ok := h.sup.runtimeForSubscribe(params.SessionID)
		if !ok {
			response.Error = fmt.Sprintf("events_subscribe: no live runtime for session %s", params.SessionID)
			c.respond(*response)
			return
		}
		if oldRuntime != nil && oldRuntime != target && oldRole == roleController {
			c.runtimeMu.Lock()
			c.runtime, c.role = target, roleViewer
			c.runtimeMu.Unlock()
			h.sup.releaseClaim(oldRuntime, c)
			h.sup.notifyRuntimePresence(oldRuntime, "")
			h.sup.reconcileRuntime(target)
			h.sup.notifyRuntimePresence(target, params.SessionID)
		} else if oldRuntime != target {
			c.runtimeMu.Lock()
			c.runtime = target
			if c.role == roleNone {
				c.role = roleViewer
			}
			c.runtimeMu.Unlock()
			if oldRuntime != nil {
				h.sup.reconcileRuntime(oldRuntime)
				h.sup.notifyRuntimePresence(oldRuntime, "")
			}
			h.sup.reconcileRuntime(target)
			h.sup.notifyRuntimePresence(target, params.SessionID)
		}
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
		response.Error = "events_subscribe: no attached session"
		c.respond(*response)
		return
	}
	cancel, replayed, stateSnapshots, oldestSeq := runtime.Journal.subscribe(params.FromSeq, c.deliverEvent)
	c.replaceSubscribeCancel(cancel)
	lastSeq, _, activeTurnID, sandboxInitiating, sandboxInitID := runtime.Journal.attachSnapshot()
	attachSeq := params.FromSeq
	if len(replayed) > 0 {
		attachSeq = replayed[len(replayed)-1].Seq
	} else if lastSeq > attachSeq {
		attachSeq = lastSeq
	}
	result, err := json.Marshal(wire.EventsSubscribeResult{
		AttachSeq:         attachSeq,
		OldestSeq:         oldestSeq,
		ActiveTurnID:      activeTurnID,
		SandboxInitiating: sandboxInitiating,
		SandboxInitID:     sandboxInitID,
	})
	if err != nil {
		response.Error = fmt.Sprintf("encode result: %v", err)
		c.respond(*response)
		return
	}
	response.Result = result
	attachResponse := *response
	queued := c.enqueue(outboundFrame{response: &attachResponse})
	for _, frame := range stateSnapshots {
		if !queued {
			break
		}
		queued = c.queueEvent(frame)
	}
	for _, frame := range replayed {
		if !queued {
			break
		}
		queued = c.queueEvent(frame)
	}
}

func (h *Hub) handleContextUsage(c *conn, request wire.Request) (any, string) {
	var params wire.ContextUsageParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	if runtime == nil || runtime.Agent == nil {
		return wire.ContextUsageResult{Usage: agent.ContextUsageSnapshot{Estimated: true}}, ""
	}
	return wire.ContextUsageResult{
		Usage:      runtime.Agent.ContextUsage(context.Background()),
		SpeedStats: runtime.speedStatsPtr(),
	}, ""
}

func (h *Hub) handleSessionSkills(c *conn, request wire.Request) (any, string) {
	var params wire.SessionSkillsParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	if runtime == nil || runtime.Agent == nil {
		return wire.SessionSkillsResult{Snapshot: agent.SkillsSnapshot{Skills: []agent.SkillInspectionEntry{}}}, ""
	}
	return wire.SessionSkillsResult{
		Snapshot: runtime.Agent.LoadedSkills(runtime.Directory),
	}, ""
}

func (h *Hub) handleSessionTools(c *conn, request wire.Request) (any, string) {
	var params wire.SessionToolsParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	if runtime == nil || runtime.Agent == nil {
		return wire.SessionToolsResult{Snapshot: agent.ToolsSnapshot{Tools: []agent.ToolInspectionEntry{}}}, ""
	}
	return wire.SessionToolsResult{
		Snapshot: runtime.Agent.LoadedTools(),
	}, ""
}

func (h *Hub) handleModelInfo(c *conn, request wire.Request) (any, string) {
	var params wire.ModelInfoParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	if runtime == nil || runtime.Agent == nil {
		return wire.ModelInfoResult{
			Details: agent.ModelDetails{
				ProviderKey: params.ProviderKey,
				ModelID:     params.ModelID,
				Error:       "agent unavailable",
			},
		}, ""
	}
	return wire.ModelInfoResult{
		Details: runtime.Agent.InspectModel(context.Background(), params.ProviderKey, params.ModelID),
	}, ""
}

// requiresSessionController classifies the dispatch table per the Phase 4
// role gate: send, terminate, background_subagents, and the restore handshake
// all mutate (or claim) the attached runtime's agent, so only that runtime's
// controller may call them. Everything else — ping, events_subscribe,
// transcript_tail, commands_list,
// sessions_create/attach/view/detach/delete/list/directories/newest_available,
// the hub-global data RPCs, and shutdown — is handled without a pre-existing
// controller role.
func requiresSessionController(method string) bool {
	switch method {
	case wire.MethodSend, wire.MethodTerminate, wire.MethodPause, wire.MethodUnpause, wire.MethodBackgroundSubagents,
		wire.MethodTerminateSubagent, wire.MethodBackgroundSubagent,
		wire.MethodBashJobTerminate, wire.MethodBackgroundBash,
		wire.MethodRestoreCommit, wire.MethodRestoreReject, wire.MethodRewindExecute,
		wire.MethodSessionsRename,
		wire.MethodQueueAdd, wire.MethodQueueEdit, wire.MethodQueueRemove,
		wire.MethodQueueReorder, wire.MethodQueueSetPaused, wire.MethodQueueSend:
		return true
	default:
		return false
	}
}

// handleSessionsCreate creates a fresh directory-bound conversation session
// row + runtime + lease, claims the controller role for the calling
// connection, and notifies session_state (attached).
func (h *Hub) handleSessionsCreate(c *conn, request wire.Request) (any, string) {
	var params wire.SessionsCreateParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, summary, err := h.sup.createSession(params.Directory, params.AttachParams, c)
	if err != nil {
		return nil, err.Error()
	}
	c.runtimeMu.Lock()
	oldRuntime, oldRole := c.runtime, c.role
	c.runtime, c.role = runtime, roleController
	c.runtimeMu.Unlock()
	if oldRuntime != nil && oldRuntime != runtime {
		if oldRole == roleController {
			h.sup.releaseClaim(oldRuntime, c)
		} else {
			h.sup.reconcileRuntime(oldRuntime)
		}
		h.sup.notifyRuntimePresence(oldRuntime, "")
	}
	h.sup.notifyRuntimeState(runtime, summary.ID, RoleWireController, h.sup.publicState(runtime))
	h.sup.notifyRuntimePresence(runtime, summary.ID)
	ps := runtime.PauseStatus()
	runtime.pushQueueUpdateTo(c)
	attachSeq, _, activeTurnID, sandboxInitiating, sandboxInitID := runtime.Journal.attachSnapshot()
	return wire.SessionsAttachResult{
		SessionID:         summary.ID,
		Role:              RoleWireController,
		AttachSeq:         attachSeq,
		Session:           &summary,
		PauseState:        string(ps.State),
		PauseBlockers:     ps.Blockers,
		ActiveTurnID:      activeTurnID,
		SandboxInitiating: sandboxInitiating,
		SandboxInitID:     sandboxInitID,
		SpeedStats:        runtime.speedStatsPtr(),
		Participants:      h.sup.sessionParticipants(runtime),
	}, ""
}

// handleSessionsAttach claims the controller role on one conversation session.
// A warm runtime answers with a live-join result carrying the journal cursor;
// an evicted row first gets a directory-bound runtime in internal restoring
// substate and a PrepareRestore-shaped handoff the client completes through
// restore_commit/restore_reject. A session another connection already controls
// reports the typed session_busy rejection.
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
		return nil, fmt.Sprintf("%s: session %s is currently restoring or closing", sessionBusyReason, params.SessionID)
	}

	c.runtimeMu.Lock()
	oldRuntime, oldRole := c.runtime, c.role
	c.runtime, c.role = runtime, roleController
	c.runtimeMu.Unlock()
	if oldRuntime != nil && oldRuntime != runtime {
		if oldRole == roleController {
			h.sup.releaseClaim(oldRuntime, c)
		} else {
			h.sup.reconcileRuntime(oldRuntime)
		}
		h.sup.notifyRuntimePresence(oldRuntime, "")
	}
	h.sup.clearUnread(runtime, params.SessionID)
	h.sup.notifyRuntimeRoles(runtime, params.SessionID, h.sup.publicState(runtime))
	h.sup.notifyRuntimePresence(runtime, params.SessionID)

	if !cold {
		ps := runtime.PauseStatus()
		runtime.pushQueueUpdateTo(c)
		attachSeq, oldestSeq, activeTurnID, sandboxInitiating, sandboxInitID := runtime.Journal.attachSnapshot()
		return wire.SessionsAttachResult{
			SessionID:         params.SessionID,
			Role:              RoleWireController,
			AttachSeq:         attachSeq,
			OldestSeq:         oldestSeq,
			Session:           runtime.sessionSummary(params.SessionID),
			PauseState:        string(ps.State),
			PauseBlockers:     ps.Blockers,
			ActiveTurnID:      activeTurnID,
			SandboxInitiating: sandboxInitiating,
			SandboxInitID:     sandboxInitID,
			SpeedStats:        runtime.speedStatsPtr(),
			Participants:      h.sup.sessionParticipants(runtime),
		}, ""
	}

	return h.prepareColdAttach(c, runtime, params.SessionID, "sessions_attach")
}

// handleSessionsTakeover claims the controller role on one conversation session,
// cleanly demoting any previous controller to viewer (and notifying both
// connections via session_state) without interrupting an in-flight turn or
// dropping the previous controller's event subscription.
func (h *Hub) handleSessionsTakeover(c *conn, request wire.Request) (any, string) {
	var params wire.SessionsTakeoverParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SessionID == "" {
		return nil, "sessions_takeover requires a session id"
	}

	runtime, _, cold, err := h.sup.takeoverSession(params.SessionID, params.AttachParams, c)
	if err != nil {
		return nil, err.Error()
	}

	c.runtimeMu.Lock()
	oldRuntime, oldRole := c.runtime, c.role
	c.runtime, c.role = runtime, roleController
	c.runtimeMu.Unlock()
	if oldRuntime != nil && oldRuntime != runtime {
		if oldRole == roleController {
			h.sup.releaseClaim(oldRuntime, c)
		} else {
			h.sup.reconcileRuntime(oldRuntime)
		}
		h.sup.notifyRuntimePresence(oldRuntime, "")
	}
	h.sup.clearUnread(runtime, params.SessionID)
	h.sup.notifyRuntimeRoles(runtime, params.SessionID, h.sup.publicState(runtime))
	h.sup.notifyRuntimePresence(runtime, params.SessionID)

	if !cold {
		ps := runtime.PauseStatus()
		runtime.pushQueueUpdateTo(c)
		attachSeq, oldestSeq, activeTurnID, sandboxInitiating, sandboxInitID := runtime.Journal.attachSnapshot()
		return wire.SessionsAttachResult{
			SessionID:         params.SessionID,
			Role:              RoleWireController,
			AttachSeq:         attachSeq,
			OldestSeq:         oldestSeq,
			Session:           runtime.sessionSummary(params.SessionID),
			PauseState:        string(ps.State),
			PauseBlockers:     ps.Blockers,
			ActiveTurnID:      activeTurnID,
			SandboxInitiating: sandboxInitiating,
			SandboxInitID:     sandboxInitID,
			SpeedStats:        runtime.speedStatsPtr(),
			Participants:      h.sup.sessionParticipants(runtime),
		}, ""
	}
	return h.prepareColdAttach(c, runtime, params.SessionID, "sessions_takeover")
}

func (h *Hub) prepareColdAttach(c *conn, runtime *Runtime, sessionID, method string) (any, string) {
	// Cold attach: the just-built runtime's own directory-matched sessions
	// manager runs the restore lease, reusing the unchanged prepare/commit
	// handoff protocol.
	handoff, prepareErr := runtime.Agent.PrepareSessionRestore(sessionID)
	if prepareErr != nil {
		h.sup.clearClaim(runtime, c)
		c.runtimeMu.Lock()
		c.runtime, c.role = nil, roleNone
		c.runtimeMu.Unlock()
		h.sup.closeRuntimeNow(runtime)
		return nil, fmt.Sprintf("%s: %v", method, prepareErr)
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
		c.runtime, c.role = nil, roleNone
		c.runtimeMu.Unlock()
		h.sup.closeRuntimeNow(runtime)
		return nil, fmt.Sprintf("%s: baseline window: %v", method, windowErr)
	}
	summary := sessionSummaryOf(handoff.Session())
	attachSeq, _, activeTurnID, sandboxInitiating, sandboxInitID := runtime.Journal.attachSnapshot()
	return wire.SessionsAttachResult{
		SessionID:         sessionID,
		Role:              RoleWireController,
		AttachID:          attachID,
		Session:           &summary,
		Window:            &window,
		TotalItems:        totalItems,
		AttachSeq:         attachSeq,
		ActiveTurnID:      activeTurnID,
		SandboxInitiating: sandboxInitiating,
		SandboxInitID:     sandboxInitID,
		Participants:      h.sup.sessionParticipants(runtime),
	}, ""
}

// handleSessionsView takes the read-only viewer role on one live runtime,
// allowed while it is restoring too: a viewer streams the baseline events that
// follow the commit. A controller claim the connection held on another runtime
// is released (that runtime goes detached under grace), matching the
// no-controller-leaks rule.
func (h *Hub) handleSessionsView(c *conn, request wire.Request) (any, string) {
	var params wire.SessionsSessionParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SessionID == "" {
		return nil, "sessions_view requires a session id"
	}
	runtime, ok := h.sup.viewSession(params.SessionID)
	if !ok {
		return nil, fmt.Sprintf("sessions_view: no live runtime for session %s; attach it first", params.SessionID)
	}
	c.runtimeMu.Lock()
	oldRuntime, oldRole := c.runtime, c.role
	c.runtime, c.role = runtime, roleViewer
	c.runtimeMu.Unlock()
	if oldRuntime != nil {
		if oldRole == roleController {
			h.sup.releaseClaim(oldRuntime, c)
		} else if oldRuntime != runtime {
			h.sup.reconcileRuntime(oldRuntime)
		}
		if oldRuntime != runtime {
			h.sup.notifyRuntimePresence(oldRuntime, "")
		}
	}
	h.sup.clearUnread(runtime, params.SessionID)
	h.sup.reconcileRuntime(runtime)
	h.sup.notifyRuntimeRoles(runtime, params.SessionID, h.sup.publicState(runtime))
	h.sup.notifyRuntimePresence(runtime, params.SessionID)
	ps := runtime.PauseStatus()
	runtime.pushQueueUpdateTo(c)
	attachSeq, oldestSeq, activeTurnID, sandboxInitiating, sandboxInitID := runtime.Journal.attachSnapshot()
	return wire.SessionsAttachResult{
		SessionID:         params.SessionID,
		Role:              RoleWireViewer,
		AttachSeq:         attachSeq,
		OldestSeq:         oldestSeq,
		Session:           runtime.sessionSummary(params.SessionID),
		PauseState:        string(ps.State),
		PauseBlockers:     ps.Blockers,
		ActiveTurnID:      activeTurnID,
		SandboxInitiating: sandboxInitiating,
		SandboxInitID:     sandboxInitID,
		SpeedStats:        runtime.speedStatsPtr(),
		Participants:      h.sup.sessionParticipants(runtime),
	}, ""
}

// sessionSummary returns a wire-safe summary of the session this runtime
// drives, preferring the stored row when persistence is attached and falling
// back to the runtime's directory when no row is available.
func (rt *Runtime) sessionSummary(sessionID string) *wire.SessionSummary {
	if rt == nil {
		return nil
	}
	if rt.Database != nil && sessionID != "" {
		if row, err := rt.Database.GetConversationSession(sessionID, ""); err == nil {
			summary := sessionSummaryOf(row)
			summary.Unread = rt.isUnread()
			return &summary
		}
	}
	if rt.Directory == "" {
		return nil
	}
	return &wire.SessionSummary{ID: sessionID, Directory: rt.Directory, Unread: rt.isUnread()}
}

// handleSessionsDetach ends a connection's controller claim on one runtime —
// the runtime then runs under the detach grace with its lease renewed — or,
// for a viewer, removes only that connection's own viewer role.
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
	if attached != target {
		c.runtimeMu.Unlock()
		return nil, fmt.Sprintf("sessions_detach: connection is not attached to session %s", params.SessionID)
	}
	c.runtime, c.role = nil, roleNone
	c.runtimeMu.Unlock()
	target.clearCommandOwner(c)
	h.sup.detachConnection(c, target, role)
	h.sup.notifyRuntimePresence(target, params.SessionID)
	return map[string]bool{"accepted": true}, ""
}

// releaseConn reports a closed connection to the supervisor: a controller
// claim it held is released and runtime state is reconciled, and a departing
// viewer on an idle uncontrolled runtime arms cooldown if it was the last
// connection.
func (h *Hub) releaseConn(c *conn) {
	c.runtimeMu.Lock()
	runtime, role := c.runtime, c.role
	c.runtime, c.role = nil, roleNone
	c.runtimeMu.Unlock()
	if runtime == nil {
		return
	}
	h.sup.connClosed(c, runtime, role)
}

// record fans this runtime's agent event stream into its canonical projector
// and its journal, mirroring the TUI's event routing (session_update.go
// agentEventMsg) for the main conversation. It also tracks the in-flight main
// turn and reconciles runtime state on main turn start/end and subagent events.
func (rt *Runtime) record(events <-chan *agent.Event) {
	defer func() {
		if !rt.isClosing() && !rt.isClosed() {
			slog.Error("hub runtime event recorder exited unexpectedly", "session_id", rt.SessionID())
		}
	}()
	for event := range events {
		if event == nil {
			return
		}
		reconcile := false
		if event.Kind == agent.EventKindTurn && event.SubagentID == "" {
			rt.turnMu.Lock()
			if event.End {
				if rt.activeTurnID == event.TurnID {
					rt.activeTurnID = ""
					reconcile = true
				}
			} else if rt.activeTurnID == "" {
				rt.activeTurnID = event.TurnID
				reconcile = true
			}
			rt.turnMu.Unlock()
		} else if event.Kind == agent.EventKindSubagent {
			reconcile = true
		} else if event.Kind == agent.EventKindBash && event.Bash != nil && event.SubagentID == "" {
			reconcile = true
		} else if event.Kind == agent.EventKindPause && event.PauseStatus != nil && event.SubagentID == "" {
			reconcile = true
			ps := event.PauseStatus.Clone()
			if ps.State == agent.PauseStatePaused {
				rt.coordinatorMu.Lock()
				coord := rt.coordinator
				rt.coordinatorMu.Unlock()
				if coord != nil {
					go func() { _ = coord.Save() }()
				}
			}
			rt.notifyPauseStatus(ps)
		}
		if event.Kind == agent.EventKindSelection && event.Selection != nil {
			if owner := rt.takeCommandOwner(event.Selection.CommandID); owner != nil {
				if owner.attachesTo(rt) {
					frame := wire.EventFrameOf(event)
					frame.Seq = 0
					owner.notify(wire.NotifyEvent, frame)
				}
				continue
			}
		}
		rt.projMu.Lock()
		rt.projectEventLocked(event)
		rt.projMu.Unlock()
		if event.Kind == agent.EventKindSubagent && event.Subagent != nil && shouldPersistSubagentEvent(event.Subagent) {
			rt.persistSubagent(event.Subagent.SubagentID, event.Subagent)
		}
		frame := wire.EventFrameOf(event)
		if stats := rt.recordSpeedStats(event); stats != nil {
			frame.SpeedStats = stats
		}
		rt.Journal.append(frame)
		if event.Kind == agent.EventKindTurn && event.SubagentID == "" {
			// Feed the turn-end hook AFTER projecting and journaling the
			// terminal frame so notices and auto-advanced prompts land strictly
			// after the completed turn in both projector and live streams.
			rt.onTurnEvent(event)
			if event.End {
				rt.coordinatorMu.Lock()
				coord := rt.coordinator
				rt.coordinatorMu.Unlock()
				if coord != nil {
					coord.RequestFlush()
				}
			}
		}
		if reconcile && rt.hub != nil && rt.hub.sup != nil {
			rt.hub.sup.reconcileRuntime(rt)
		}
	}
}

func (rt *Runtime) projectEventLocked(event *agent.Event) {
	switch {
	case event.Kind == agent.EventKindSubagent && event.Subagent != nil:
		if event.Subagent.Setup != nil {
			rt.projectSubagentSetupLocked(event.Subagent.SubagentID, event.Subagent.Setup)
		}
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
		rt.Projector.AppendCommandNotice(event)
	case event.Kind == agent.EventKindSandboxStatus && event.SandboxStatus != nil && event.SubagentID == "":
		if err := rt.Projector.Apply(event); err != nil {
			rt.Projector.AppendError(err)
		}
	case event.Kind == agent.EventKindBash && event.Bash != nil && event.SubagentID == "":
		if err := rt.Projector.Apply(event); err != nil {
			rt.Projector.AppendError(err)
		}
	case event.Kind == agent.EventKindExecutorState && event.Content != "" && event.SubagentID == "":
		if err := rt.Projector.Apply(event); err != nil {
			rt.Projector.AppendError(err)
		}
	case event.Kind == agent.EventKindUserPrompt:
		// Already projected at send time in handleSend; skip re-projecting to
		// avoid duplicate transcript items while letting the sequenced frame
		// enter rt.Journal for all connected clients.
	case (event.Kind == "" || event.Kind == agent.EventKindTurn) && event.SubagentID == "":
		if err := rt.Projector.Apply(event); err != nil {
			rt.Projector.AppendErrorForTurn(event.TurnID, err)
		}
		if event.Phase == agent.TurnPhaseCompacted && event.Content == "[Conversation compacted]" && rt.timeline != nil {
			rt.timeline.RecordCompaction()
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
