package hub

// Queue RPC handlers and the queue_update fan-out: every queue mutation is a
// bounded, non-blocking RPC (decision 012 "Commands"), and each applied
// mutation also broadcasts a queue_update notification to every client
// attached to the runtime so TUI and WebUI render identically after
// (re)attach.

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/wire"
)

// queueRPCMethods are the queue RPCs: queue_list is read-only (no role gate
// beyond an attached session); the mutations require the controller so a
// viewer cannot drive the queue.
var queueRPCMethods = map[string]bool{
	wire.MethodQueueList:      true,
	wire.MethodQueueAdd:       true,
	wire.MethodQueueEdit:      true,
	wire.MethodQueueRemove:    true,
	wire.MethodQueueReorder:   true,
	wire.MethodQueueSetPaused: true,
	wire.MethodQueueSend:      true,
}

// handleQueueRPC applies one queue method against the runtime's queue and
// returns the resulting full state.
func (h *Hub) handleQueueRPC(c *conn, method string, request wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, fmt.Sprintf("%s: no attached session", method)
	}
	if runtime.Queue == nil {
		return nil, fmt.Sprintf("%s: no queue on this session", method)
	}
	var params wire.QueueUpdateResult
	switch method {
	case wire.MethodQueueList:
		return runtime.Queue.LastUpdate(), ""
	case wire.MethodQueueAdd:
		var p wire.QueueAddParams
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", method, err)
		}
		if _, err := runtime.Queue.Add(p.Text); err != nil {
			return nil, err.Error()
		}
	case wire.MethodQueueEdit:
		var p wire.QueueEditParams
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", method, err)
		}
		if err := runtime.Queue.Edit(p.ID, p.Text); err != nil {
			return nil, err.Error()
		}
	case wire.MethodQueueRemove:
		var p wire.QueueRemoveParams
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", method, err)
		}
		if err := runtime.Queue.Remove(p.ID); err != nil {
			return nil, err.Error()
		}
	case wire.MethodQueueReorder:
		var p wire.QueueReorderParams
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", method, err)
		}
		if err := runtime.Queue.Reorder(p.ID, p.To); err != nil {
			return nil, err.Error()
		}
	case wire.MethodQueueSetPaused:
		var p wire.QueueSetPausedParams
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", method, err)
		}
		runtime.Queue.SetPaused(p.Paused)
	case wire.MethodQueueSend:
		return h.handleQueueSend(c, request)
	default:
		return nil, fmt.Sprintf("unknown queue method %q", method)
	}
	params = runtime.Queue.LastUpdate()
	return wire.QueueUpdateResult(params), ""
}

// handleQueueSend performs the manual send of one queued item (plan §6,
// decision 012 "Rewind undo"): the item is claimed with MarkSending — binding
// SentMessageID/SentTurnID to the turn it is sent with, exactly as the
// auto-advance dispatcher binds its claims — and its text is submitted
// through the canonical user-prompt path, so the item enters history, the
// transcript, the journal, and the rewind timeline like any other prompt. A
// send failure demotes the claim back to todo so the item can retry.
//
// TurnID defaults to a freshly minted turn when the client did not supply
// one; clients that pre-mint (the TUI's submitPrompt does) should pass it so
// the binding and the transcript agree on one turn id.
func (h *Hub) handleQueueSend(c *conn, request wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "queue_send: no attached session"
	}
	if runtime.Queue == nil {
		return nil, "queue_send: no queue on this session"
	}
	var p wire.QueueSendParams
	if err := json.Unmarshal(request.Params, &p); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if p.ID == "" {
		return nil, fmt.Sprintf("invalid %s params: item id is required", request.Method)
	}
	if runtime.Agent == nil {
		return nil, "queue_send: runtime is not fully wired"
	}
	// MarkSending binds the claim's SentMessageID/SentTurnID (plan §6: manual
	// sends bind so rewind can demote the item); the claim is then sent
	// through the canonical user-prompt path — history, transcript, journal,
	// and the rewind timeline — exactly like an auto-advanced item.
	turnID := p.TurnID
	if turnID == "" {
		turnID = uuid.NewString()
	}
	claimed, err := runtime.Queue.MarkSending(p.ID, "user:"+turnID, turnID)
	if err != nil {
		return nil, err.Error()
	}
	if err := runtime.dispatchClaimed(runtime.Queue, claimed, turnID); err != nil {
		return nil, err.Error()
	}
	// dispatchClaimed → sendUserPrompt already commits the user message,
	// captures the pre-send rewind checkpoint, records the prompt on the
	// timeline, and notes the user input, exactly as an auto-advanced item
	// does — no duplicate recording here.
	return wire.QueueSendResult{Accepted: true, ItemID: claimed.ID, TurnID: turnID}, ""
}

// wireQueueNotifier registers the queue's mutation notifier: it broadcasts a
// queue_update notification to every attached client and triggers a session
// save so the queue (pause flag included) is persisted with the session. The
// notifier fires after queueMu is released, so the coordinator save — which
// re-encodes the queue — can re-take queueMu without deadlocking.
func (rt *Runtime) wireQueueNotifier() {
	if rt.Queue == nil {
		return
	}
	rt.Queue.SetNotifier(func(result wire.QueueUpdateResult) {
		if result.Items == nil {
			result.Items = []wire.QueueItemView{}
		}
		rt.notifyQueueUpdate(result)
		rt.coordinatorMu.Lock()
		coord := rt.coordinator
		rt.coordinatorMu.Unlock()
		if coord != nil {
			_ = coord.Save()
		}
	})
}

// notifyQueueUpdate fans a queue_update notification to every connection
// attached to this runtime.
func (rt *Runtime) notifyQueueUpdate(result wire.QueueUpdateResult) {
	if rt.hub == nil {
		return
	}
	params := wire.QueueUpdateParams{Paused: result.Paused, Items: result.Items}
	rt.hub.connMu.Lock()
	defer rt.hub.connMu.Unlock()
	for c := range rt.hub.conns {
		if c.attachesTo(rt) {
			c.notify(wire.NotifyQueueUpdate, params)
		}
	}
}
