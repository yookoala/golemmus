package hub

// Queue RPC handlers and the queue_update fan-out: every queue mutation is a
// bounded, non-blocking RPC (decision 012 "Commands"), and each applied
// mutation also broadcasts a queue_update notification to every client
// attached to the runtime so TUI and WebUI render identically after
// (re)attach.

import (
	"encoding/json"
	"fmt"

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
	default:
		return nil, fmt.Sprintf("unknown queue method %q", method)
	}
	params = runtime.Queue.LastUpdate()
	return wire.QueueUpdateResult(params), ""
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
