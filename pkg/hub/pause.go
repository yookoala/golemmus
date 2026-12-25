package hub

import (
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func (h *Hub) handlePause(c *conn) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "pause: no attached session"
	}
	status := runtime.Pause()
	runtime.emitMultiUserNotice(c, "paused the session")
	return status, ""
}

func (h *Hub) handleUnpause(c *conn) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "unpause: no attached session"
	}
	status := runtime.Unpause()
	runtime.emitMultiUserNotice(c, "unpaused the session")
	return status, ""
}

// Pause requests opportunistic pause on the runtime's agent and flushes
// persistence if the runtime settles immediately into paused.
func (rt *Runtime) Pause() agent.PauseStatus {
	if rt == nil || rt.Agent == nil {
		return agent.PauseStatus{State: agent.PauseStateActive}
	}
	status := rt.Agent.Pause()
	if status.State == agent.PauseStatePaused {
		rt.coordinatorMu.Lock()
		coord := rt.coordinator
		rt.coordinatorMu.Unlock()
		if coord != nil {
			_ = coord.Save()
		}
	}
	rt.notifyPauseStatus(status)
	return status
}

// Unpause resumes the runtime's agent from opportunistic pause and re-evaluates
// any deferred turnHook idle boundary.
func (rt *Runtime) Unpause() agent.PauseStatus {
	if rt == nil || rt.Agent == nil {
		return agent.PauseStatus{State: agent.PauseStateActive}
	}
	status := rt.Agent.Unpause()
	rt.notifyPauseStatus(status)
	if rt.hook != nil {
		rt.hook.onUnpause()
	}
	return status
}

// PauseStatus returns the runtime's current opportunistic pause status.
func (rt *Runtime) PauseStatus() agent.PauseStatus {
	if rt == nil || rt.Agent == nil {
		return agent.PauseStatus{State: agent.PauseStateActive}
	}
	return rt.Agent.PauseStatus()
}

// IsPausedOrPausing reports whether the runtime is currently pausing or paused.
func (rt *Runtime) IsPausedOrPausing() bool {
	if rt == nil || rt.Agent == nil {
		return false
	}
	return rt.Agent.IsPausedOrPausing()
}

func (rt *Runtime) notifyPauseStatus(ps agent.PauseStatus) {
	status := wire.SessionStatus{
		PauseState:    string(ps.State),
		PauseBlockers: ps.Blockers,
	}
	rt.coordinatorMu.Lock()
	coord := rt.coordinator
	rt.coordinatorMu.Unlock()
	if coord != nil {
		coord.mu.Lock()
		if coord.saveErr != nil {
			status.Error = coord.saveErr.Error()
		}
		if coord.leaseErr != nil && status.Error == "" {
			status.Error = coord.leaseErr.Error()
		}
		status.OwnershipLost = coord.lostLease
		status.Title = coord.snapshot.Title
		coord.mu.Unlock()
	}
	rt.notifySessionStatus(status)
}
