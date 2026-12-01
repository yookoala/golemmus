package hub

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// handlePrepareRestore acquires the attached runtime's agent operation gate,
// leases the conversation session through its sessions manager, and registers
// the pending handoff under a fresh attach ID. The result carries the durable
// baseline (session summary plus normalized transcript) the client views
// while deciding.
func (h *Hub) handlePrepareRestore(c *conn, request wire.Request) (any, string) {
	var params wire.PrepareRestoreParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.ID == "" {
		return nil, "prepare_restore requires a session id"
	}
	// An explicitly attached runtime answers the restore. An unattached
	// connection restores on the hub's default runtime, and the request's
	// attach parameters are what a not-yet-built (or grace-closed) default
	// is constructed with — a live default keeps the configuration it was
	// built with.
	runtime := c.ownedRuntime()
	if runtime == nil {
		attach := wire.AttachParams{}
		if params.AttachParams != nil {
			attach = *params.AttachParams
		}
		runtime = h.sup.defaultRuntime(attach)
	}
	if runtime == nil {
		return nil, "prepare_restore: the hub has no default runtime"
	}
	if attachID, live := runtime.pendingConnRestore(c, params.ID); live {
		if handoff, held := runtime.peekRestore(attachID); held {
			// This connection already holds a pending handoff for the
			// session: repeat the same result instead of stacking a second
			// lease on the agent operation gate.
			window, totalItems, windowErr := baselineWindow(handoff.Transcript())
			if windowErr != nil {
				return nil, fmt.Sprintf("%s: baseline window: %v", request.Method, windowErr)
			}
			return wire.PrepareRestoreResult{
				AttachID:   attachID,
				Session:    sessionSummaryOf(handoff.Session()),
				Window:     window,
				TotalItems: totalItems,
				AttachSeq:  runtime.Journal.lastSeq(),
			}, ""
		}
	}
	handoff, err := runtime.Agent.PrepareSessionRestore(params.ID)
	if err != nil {
		return nil, err.Error()
	}
	attachID := uuid.NewString()
	runtime.registerRestore(attachID, handoff)
	runtime.registerConnRestore(c, params.ID, attachID)
	h.sup.indexAttach(attachID, runtime)
	conversation := handoff.Session()
	window, totalItems, err := baselineWindow(handoff.Transcript())
	if err != nil {
		return nil, err.Error()
	}
	return wire.PrepareRestoreResult{
		AttachID:   attachID,
		Session:    sessionSummaryOf(conversation),
		Window:     window,
		TotalItems: totalItems,
		AttachSeq:  runtime.Journal.lastSeq(),
	}, ""
}

// handleRestoreCommit acknowledges a pending handoff — whichever runtime
// prepared it, resolved through the supervisor's attach index: the lease is
// re-validated, that runtime's canonical projector and persistence coordinator
// swap to the restored session, and the restored history is installed into its
// agent session.
func (h *Hub) handleRestoreCommit(c *conn, request wire.Request) (any, string) {
	var params wire.RestoreCommitParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, ok := h.sup.runtimeForAttach(params.AttachID)
	if !ok {
		runtime = c.attachedRuntime()
		if runtime == nil {
			return nil, fmt.Sprintf("unknown restore attach id %q", params.AttachID)
		}
	}
	handoff, ok := runtime.takeRestore(params.AttachID)
	if !ok {
		h.sup.unindexAttach(params.AttachID)
		return nil, fmt.Sprintf("unknown restore attach id %q", params.AttachID)
	}
	if err := handoff.Commit(func() error { return runtime.installRestore(handoff) }); err != nil {
		h.sup.unindexAttach(params.AttachID)
		return nil, err.Error()
	}
	h.sup.unindexAttach(params.AttachID)
	if runtime.currentState() == RuntimeStateRestoring {
		// A cold attach's runtime is live from its commit on: the restoring
		// state existed only to hold the pending handoff.
		h.sup.finishRestore(runtime, c)
	}
	// The commit reply carries the restored baseline window (handoff
	// transcripts are already normalized) so an interactive /sessions
	// restore can rebuild the client conversation view from the same tail
	// the hub installed, while attach_seq marks the journal position the
	// client's event stream continues from.
	window, totalItems, err := baselineWindow(handoff.Transcript())
	if err != nil {
		return nil, err.Error()
	}
	return wire.PrepareRestoreResult{
		AttachID:   params.AttachID,
		Session:    sessionSummaryOf(handoff.Session()),
		Window:     window,
		TotalItems: totalItems,
		AttachSeq:  runtime.Journal.lastSeq(),
	}, ""
}

// handleRestoreReject refuses a pending handoff and releases its lease.
func (h *Hub) handleRestoreReject(c *conn, request wire.Request) (any, string) {
	var params wire.RestoreRejectParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, ok := h.sup.runtimeForAttach(params.AttachID)
	if !ok {
		runtime = c.attachedRuntime()
		if runtime == nil {
			return nil, fmt.Sprintf("unknown restore attach id %q", params.AttachID)
		}
	}
	if !runtime.rejectRestore(params.AttachID, restoreRejectReason(params.Reason)) {
		h.sup.unindexAttach(params.AttachID)
		return nil, fmt.Sprintf("unknown restore attach id %q", params.AttachID)
	}
	h.sup.unindexAttach(params.AttachID)
	return map[string]bool{"rejected": true}, ""
}

func restoreRejectReason(reason string) error {
	if reason == "" {
		return errors.New("restore rejected by client")
	}
	return errors.New(reason)
}

// registerRestore holds one pending handoff for this runtime, under the attach
// id the client commits or rejects through the restore RPCs.
func (rt *Runtime) registerRestore(attachID string, handoff *session.SessionRestoreHandoff) {
	rt.restoreMu.Lock()
	defer rt.restoreMu.Unlock()
	if rt.restores == nil {
		rt.restores = make(map[string]*session.SessionRestoreHandoff)
	}
	rt.restores[attachID] = handoff
}

// connRestoreKey names one connection's pending prepare_restore for one
// session on this runtime.
type connRestoreKey struct {
	c         *conn
	sessionID string
}

// pendingConnRestore reports the attach id of the handoff this connection
// already holds for the session, if any.
func (rt *Runtime) pendingConnRestore(c *conn, sessionID string) (string, bool) {
	rt.restoreMu.Lock()
	defer rt.restoreMu.Unlock()
	attachID, ok := rt.connRestores[connRestoreKey{c: c, sessionID: sessionID}]
	return attachID, ok
}

// registerConnRestore records that this connection's prepare_restore for the
// session is held under attachID.
func (rt *Runtime) registerConnRestore(c *conn, sessionID, attachID string) {
	rt.restoreMu.Lock()
	defer rt.restoreMu.Unlock()
	if rt.connRestores == nil {
		rt.connRestores = make(map[connRestoreKey]string)
	}
	rt.connRestores[connRestoreKey{c: c, sessionID: sessionID}] = attachID
}

// peekRestore returns a pending handoff without taking it.
func (rt *Runtime) peekRestore(attachID string) (*session.SessionRestoreHandoff, bool) {
	rt.restoreMu.Lock()
	defer rt.restoreMu.Unlock()
	handoff, ok := rt.restores[attachID]
	return handoff, ok
}

// dropConnRestoreLocked clears the (conn, session) entries that pointed at a
// resolved handoff. restoreMu must be held.
func (rt *Runtime) dropConnRestoreLocked(attachID string) {
	for key, recorded := range rt.connRestores {
		if recorded == attachID {
			delete(rt.connRestores, key)
		}
	}
}

func (rt *Runtime) takeRestore(attachID string) (*session.SessionRestoreHandoff, bool) {
	rt.restoreMu.Lock()
	handoff, ok := rt.restores[attachID]
	if ok {
		delete(rt.restores, attachID)
		rt.dropConnRestoreLocked(attachID)
	}
	rt.restoreMu.Unlock()
	return handoff, ok
}

// rejectRestore resolves a pending (or already resolved) handoff with a
// rejection and releases its lease.
func (rt *Runtime) rejectRestore(attachID string, reason error) bool {
	rt.restoreMu.Lock()
	handoff, ok := rt.restores[attachID]
	if ok {
		delete(rt.restores, attachID)
		rt.dropConnRestoreLocked(attachID)
	}
	rt.restoreMu.Unlock()
	if !ok {
		return false
	}
	handoff.Reject(reason)
	return true
}

// pendingRestoreIDs lists the handoffs this runtime still holds.
func (rt *Runtime) pendingRestoreIDs() []string {
	rt.restoreMu.Lock()
	defer rt.restoreMu.Unlock()
	ids := make([]string, 0, len(rt.restores))
	for attachID := range rt.restores {
		ids = append(ids, attachID)
	}
	return ids
}

// installRestore runs inside the handoff commit while its lease is
// re-validated. Ordering matters: the canonical projector is swapped to the
// restored transcript before the adopted coordinator starts observing, so
// the restored row is only ever written from restored state — never from
// the outgoing projector. The outgoing coordinator is saved and its lease
// released after the swap freezes its transcript subscription.
func (rt *Runtime) installRestore(handoff *session.SessionRestoreHandoff) error {
	restored, err := projector.Restore(handoff.Transcript())
	if err != nil {
		return err
	}
	conversation := handoff.Session()
	var adopted, outgoingCoordinator *coordinator
	if rt.Database != nil {
		adopted, err = rt.adoptCoordinator(conversation, handoff.LeaseToken())
		if err != nil {
			return err
		}
	}
	rt.projMu.Lock()
	rt.Projector = restored
	rt.projMu.Unlock()
	rt.coordinatorMu.Lock()
	outgoingCoordinator = rt.coordinator
	rt.coordinator = adopted
	rt.coordinatorMu.Unlock()
	if outgoingCoordinator != nil {
		if err := outgoingCoordinator.Close(); err != nil {
			if rt.hub != nil {
				rt.hub.recordPersistenceError(err)
			}
		}
	}
	if adopted != nil {
		adopted.Observe()
	}
	if rt.hub != nil {
		restoredID := ""
		if adopted != nil {
			restoredID = adopted.ID()
		}
		rt.hub.sup.indexRuntime(rt, restoredID)
	}
	return nil
}

func sessionSummaryOf(conversation db.ConversationSession) wire.SessionSummary {
	return wire.SessionSummary{
		ID: conversation.ID, Directory: conversation.Directory,
		Title: conversation.Title, Preview: conversation.Preview,
		Version: conversation.Version, UpdatedAt: conversation.UpdatedAt,
	}
}
