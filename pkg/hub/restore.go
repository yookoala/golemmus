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

// handlePrepareRestore acquires the agent's operation gate, leases the
// conversation session through the sessions manager, and registers the
// pending handoff under a fresh attach ID. The result carries the durable
// baseline (session summary plus normalized transcript) the client views
// while deciding.
func (h *Hub) handlePrepareRestore(request wire.Request) (any, string) {
	var params wire.PrepareRestoreParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.ID == "" {
		return nil, "prepare_restore requires a session id"
	}
	handoff, err := h.rt.Agent.PrepareSessionRestore(params.ID)
	if err != nil {
		return nil, err.Error()
	}
	attachID := uuid.NewString()
	h.restoreMu.Lock()
	if h.restores == nil {
		h.restores = make(map[string]*session.SessionRestoreHandoff)
	}
	h.restores[attachID] = handoff
	h.restoreMu.Unlock()
	conversation := handoff.Session()
	window, totalItems, err := h.baselineWindow(handoff.Transcript())
	if err != nil {
		return nil, err.Error()
	}
	return wire.PrepareRestoreResult{
		AttachID:   attachID,
		Session:    sessionSummaryOf(conversation),
		Window:     window,
		TotalItems: totalItems,
		AttachSeq:  h.rt.Journal.lastSeq(),
	}, ""
}

// handleRestoreCommit acknowledges a pending handoff: the lease is
// re-validated, the canonical projector and persistence coordinator swap to
// the restored session, and the restored history is installed into the
// agent session.
func (h *Hub) handleRestoreCommit(request wire.Request) (any, string) {
	var params wire.RestoreCommitParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	handoff, ok := h.takeRestore(params.AttachID)
	if !ok {
		return nil, fmt.Sprintf("unknown restore attach id %q", params.AttachID)
	}
	if err := handoff.Commit(func() error { return h.installRestore(handoff) }); err != nil {
		return nil, err.Error()
	}
	// The commit reply carries the restored baseline window (handoff
	// transcripts are already normalized) so an interactive /sessions
	// restore can rebuild the client conversation view from the same tail
	// the hub installed, while attach_seq marks the journal position the
	// client's event stream continues from.
	window, totalItems, err := h.baselineWindow(handoff.Transcript())
	if err != nil {
		return nil, err.Error()
	}
	return wire.PrepareRestoreResult{
		AttachID:   params.AttachID,
		Session:    sessionSummaryOf(handoff.Session()),
		Window:     window,
		TotalItems: totalItems,
		AttachSeq:  h.rt.Journal.lastSeq(),
	}, ""
}

// handleRestoreReject refuses a pending handoff and releases its lease.
func (h *Hub) handleRestoreReject(request wire.Request) (any, string) {
	var params wire.RestoreRejectParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if !h.rejectRestore(params.AttachID, restoreRejectReason(params.Reason)) {
		return nil, fmt.Sprintf("unknown restore attach id %q", params.AttachID)
	}
	return map[string]bool{"rejected": true}, ""
}

func restoreRejectReason(reason string) error {
	if reason == "" {
		return errors.New("restore rejected by client")
	}
	return errors.New(reason)
}

func (h *Hub) takeRestore(attachID string) (*session.SessionRestoreHandoff, bool) {
	h.restoreMu.Lock()
	defer h.restoreMu.Unlock()
	handoff, ok := h.restores[attachID]
	if ok {
		delete(h.restores, attachID)
	}
	return handoff, ok
}

// rejectRestore resolves a pending (or already resolved) handoff with a
// rejection and releases its lease.
func (h *Hub) rejectRestore(attachID string, reason error) bool {
	h.restoreMu.Lock()
	handoff, ok := h.restores[attachID]
	if ok {
		delete(h.restores, attachID)
	}
	h.restoreMu.Unlock()
	if !ok {
		return false
	}
	handoff.Reject(reason)
	return true
}

// installRestore runs inside the handoff commit while its lease is
// re-validated. Ordering matters: the canonical projector is swapped to the
// restored transcript before the adopted coordinator starts observing, so
// the restored row is only ever written from restored state — never from
// the outgoing projector. The outgoing coordinator is saved and its lease
// released after the swap freezes its transcript subscription.
func (h *Hub) installRestore(handoff *session.SessionRestoreHandoff) error {
	restored, err := projector.Restore(handoff.Transcript())
	if err != nil {
		return err
	}
	conversation := handoff.Session()
	var adopted, outgoingCoordinator *coordinator
	if h.rt.Database != nil {
		adopted, err = adoptCoordinator(h, conversation, handoff.LeaseToken())
		if err != nil {
			return err
		}
	}
	h.projMu.Lock()
	h.rt.Projector = restored
	h.projMu.Unlock()
	h.coordinatorMu.Lock()
	outgoingCoordinator = h.coordinator
	h.coordinator = adopted
	h.coordinatorMu.Unlock()
	if outgoingCoordinator != nil {
		if err := outgoingCoordinator.Close(); err != nil {
			h.persistenceErr = err
		}
	}
	if adopted != nil {
		adopted.Observe()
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
