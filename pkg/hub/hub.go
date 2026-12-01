// Package hub hosts the embedded conversation hub: it owns the agent event
// journal, the canonical transcript projector, and (from Task 5) session
// persistence, serving clients over JSON-lines RPC connections in the same
// framing style as the executor daemon.
package hub

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// Runtime bundles the hub-owned state: the pinned agent, the canonical
// transcript projector, the sequenced event journal, and optionally the
// persistence binding (database plus canonical session directory).
type Runtime struct {
	Agent     *agent.Agent
	Projector *projector.Projector
	Journal   *journal
	Database  *db.DB
	Directory string
}

// NewRuntime builds the hub-owned runtime around an agent.
func NewRuntime(a *agent.Agent) *Runtime {
	return &Runtime{
		Agent:     a,
		Projector: projector.New(),
		Journal:   newJournal(DefaultJournalWindow),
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

// Hub serves hub RPC over connections it is handed. A single recorder
// subscription fans the agent event stream into the journal and the
// canonical projector; the projector is fed exactly the inputs the TUI fed
// its main Conversation (main-conversation events, command notices) so the
// persisted transcript matches the pre-hub layout.
type Hub struct {
	rt              *Runtime
	projMu          sync.Mutex
	recorderCancel  func()
	closeOnce       sync.Once
	connMu          sync.Mutex
	conns           map[*conn]struct{}
	coordinator     *coordinator
	coordinatorMu   sync.Mutex
	persistenceDone chan struct{}
	restoreMu       sync.Mutex
	restores        map[string]*session.SessionRestoreHandoff
	persistenceErr  error
	shutdownMu      sync.Mutex
	shutdownHook    func()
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

// New attaches the hub runtime to its agent and starts recording. When the
// runtime carries a persistence binding the hub creates its conversation
// session row, takes the lease, and starts the lease heartbeat.
func New(rt *Runtime) (*Hub, error) {
	h := &Hub{
		rt:              rt,
		conns:           make(map[*conn]struct{}),
		persistenceDone: make(chan struct{}),
		restores:        make(map[string]*session.SessionRestoreHandoff),
	}
	events, unsubscribe := rt.Agent.Subscribe()
	h.recorderCancel = unsubscribe
	go h.record(events)
	if rt.Database != nil && rt.Directory != "" {
		rt.Agent.InitializeHistory()
		go h.heartbeat()
	}
	return h, nil
}

// ensureCoordinator creates the hub-owned conversation session row on
// demand: on the first send for a fresh start, or lazily after a failed
// resume. Restore commit installs its own adopted coordinator.
func (h *Hub) ensureCoordinator() error {
	h.coordinatorMu.Lock()
	defer h.coordinatorMu.Unlock()
	if h.coordinator != nil || h.rt.Database == nil || h.rt.Directory == "" {
		return nil
	}
	coordinator, err := startCoordinator(h)
	if err != nil {
		return err
	}
	h.coordinator = coordinator
	return nil
}

// SessionID reports the hub-owned conversation session id, or "" when the
// hub has no persistence coordinator yet.
func (h *Hub) SessionID() string {
	h.coordinatorMu.Lock()
	defer h.coordinatorMu.Unlock()
	if h.coordinator == nil {
		return ""
	}
	return h.coordinator.ID()
}

// Close rejects pending restore handoffs, performs the final persistence
// save and lease release, and detaches the recorder subscription.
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
		h.restoreMu.Lock()
		attachIDs := make([]string, 0, len(h.restores))
		for attachID := range h.restores {
			attachIDs = append(attachIDs, attachID)
		}
		h.restoreMu.Unlock()
		for _, attachID := range attachIDs {
			h.rejectRestore(attachID, errors.New("hub closed"))
		}
		close(h.persistenceDone)
		h.coordinatorMu.Lock()
		coordinator := h.coordinator
		h.coordinator = nil
		h.coordinatorMu.Unlock()
		if coordinator != nil {
			if err := coordinator.Close(); err != nil {
				h.persistenceErr = err
			}
		}
		h.recorderCancel()
	})
}

// PersistenceError reports the final persistence outcome recorded by Close.
func (h *Hub) PersistenceError() error {
	return h.persistenceErr
}

// record fans the agent event stream into the canonical projector and the
// journal, mirroring the TUI's event routing (session_update.go
// agentEventMsg) for the main conversation.
func (h *Hub) record(events <-chan *agent.Event) {
	for event := range events {
		if event == nil {
			return
		}
		h.projMu.Lock()
		h.projectEventLocked(event)
		h.projMu.Unlock()
		attachID := event.AttachID
		if event.Kind == agent.EventKindSession && event.SessionHandoff != nil {
			// The handoff is a runtime pointer that cannot cross the wire:
			// hold it under an attach id the client can commit or reject
			// through the restore RPCs, exactly like a prepare_restore result.
			attachID = uuid.NewString()
			h.restoreMu.Lock()
			h.restores[attachID] = event.SessionHandoff
			h.restoreMu.Unlock()
		}
		h.rt.Journal.append(wire.EventFrameOf(event, attachID))
	}
}

func (h *Hub) projectEventLocked(event *agent.Event) {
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
		h.rt.Projector.AppendCommandNotice(event)
	case (event.Kind == "" || event.Kind == agent.EventKindTurn) && event.SubagentID == "":
		if err := h.rt.Projector.Apply(event); err != nil {
			h.rt.Projector.AppendErrorForTurn(event.TurnID, err)
		}
	}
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
		result, response.Error = h.handleSend(request)
	case wire.MethodTerminate:
		h.rt.Agent.Terminate()
	case wire.MethodEventsSubscribe:
		h.handleSubscribe(c, request, &response)
		return
	case wire.MethodCommandsList:
		result = h.rt.Agent.Commands()
	case wire.MethodSessionsScopeCycle:
		var params wire.ScopeCycleParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
			c.respond(response)
			return
		}
		result = wire.ScopeResult{Scope: h.rt.Agent.CycleSessionsScope(params.Delta)}
	case wire.MethodSessionsScopeSet:
		var params wire.ScopeSetParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			response.Error = fmt.Sprintf("invalid %s params: %v", request.Method, err)
			c.respond(response)
			return
		}
		h.rt.Agent.SetSessionsScope(params.Scope)
		result = wire.ScopeResult{Scope: h.rt.Agent.SessionsScope()}
	case wire.MethodBackgroundSubagents:
		result = wire.BackgroundSubagentsResult{Active: h.rt.Agent.BackgroundSubagents()}
	case wire.MethodPrepareRestore:
		result, response.Error = h.handlePrepareRestore(request)
	case wire.MethodRestoreCommit:
		result, response.Error = h.handleRestoreCommit(request)
	case wire.MethodRestoreReject:
		result, response.Error = h.handleRestoreReject(request)
	case wire.MethodTranscriptTail:
		result, response.Error = h.handleTranscriptTail(request)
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
func (h *Hub) handleSend(request wire.Request) (any, string) {
	var params wire.SendParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.Request.Kind != agent.RequestKindCommand && params.Request.Content != "" {
		if err := h.ensureCoordinator(); err != nil {
			return nil, fmt.Sprintf("hub persistence: %v", err)
		}
		model := h.rt.Agent.ActiveModelState()
		h.projMu.Lock()
		if params.Request.TurnID != "" {
			if err := h.rt.Projector.AppendUserMessageForTurn("user:"+params.Request.TurnID, params.Request.TurnID, params.Request.Content, model.ModelID, model.ProviderName); err != nil {
				h.rt.Projector.AppendError(err)
			}
		} else {
			h.rt.Projector.PendingUserMessage(params.Request.Content, model.ModelID, model.ProviderName)
		}
		h.projMu.Unlock()
	}
	if err := h.rt.Agent.Send(&params.Request); err != nil {
		return nil, err.Error()
	}
	return map[string]bool{"accepted": true}, ""
}

// handleSubscribe attaches, or re-attaches, the connection to the journal.
// The attach response and the replay frames are queued ahead of any live
// frame: handleSubscribe holds the connection's attach lock while it queues
// and the fan-out closure takes the same lock, so a live frame cannot overtake
// the replay it belongs behind. A re-subscribe after an event_gap reopens the
// connection's queue and cancels the pending gap close.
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
	cancel, replayed, oldestSeq := h.rt.Journal.subscribe(params.FromSeq, c.deliverEvent)
	c.replaceSubscribeCancel(cancel)
	attachSeq := params.FromSeq
	if len(replayed) > 0 {
		attachSeq = replayed[len(replayed)-1].Seq
	} else if last := h.rt.Journal.lastSeq(); last > attachSeq {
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

func mustJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage{}
	}
	return encoded
}
