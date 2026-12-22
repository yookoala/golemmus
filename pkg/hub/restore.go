package hub

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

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
	if runtime.isRestoring() {
		// A cold attach's runtime exits its internal restoring substate once
		// the handoff commits.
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
	attachSeq, _, _, _, _ := runtime.Journal.attachSnapshot()
	return wire.PrepareRestoreResult{
		AttachID:   params.AttachID,
		Session:    sessionSummaryOf(handoff.Session()),
		Window:     window,
		TotalItems: totalItems,
		AttachSeq:  attachSeq,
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

func (rt *Runtime) takeRestore(attachID string) (*session.SessionRestoreHandoff, bool) {
	rt.restoreMu.Lock()
	handoff, ok := rt.restores[attachID]
	if ok {
		delete(rt.restores, attachID)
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
	restoredTimeline, err := session.DecodeTimeline(conversation.Checkpoints)
	if err != nil {
		return err
	}
	restoredQueue, err := DecodeQueueState(conversation.Queue)
	if err != nil {
		return err
	}
	var adopted, outgoingCoordinator *coordinator
	if rt.Database != nil {
		adopted, err = rt.adoptCoordinator(conversation, handoff.LeaseToken(), restoredTimeline)
		if err != nil {
			return err
		}
	}
	rt.projMu.Lock()
	rt.Projector = restored
	rt.timeline = restoredTimeline
	rt.projMu.Unlock()
	// Replace the runtime's instruction queue state in place under q.mu so
	// rt.Queue keeps its pointer identity (preserving rt.hook.queue without
	// races) while pause flag and item states survive restore (decision 012).
	if rt.Queue == nil {
		rt.Queue = NewQueue()
	}
	restoredQueueSnapshot := rt.Queue.RestoreFrom(restoredQueue)
	rt.wireQueueNotifier()
	if rt.hook != nil {
		rt.hook.rememberNotice("")
	}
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
	rt.projMu.Lock()
	rt.subagentProjectors = nil
	rt.subagentProjectorOrder = nil
	rt.projMu.Unlock()
	rt.resetSpeedStats()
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
	rt.restoreLightSandboxExecutor(conversation.ID, conversation.Directory)
	rt.notifyQueueUpdate(restoredQueueSnapshot)
	return nil
}

func sessionSummaryOf(conversation db.ConversationSession) wire.SessionSummary {
	return wire.SessionSummary{
		ID: conversation.ID, Directory: conversation.Directory,
		Title: conversation.Title, Preview: conversation.Preview,
		Version: conversation.Version, UpdatedAt: conversation.UpdatedAt,
		Unread: conversation.Unread,
	}
}
