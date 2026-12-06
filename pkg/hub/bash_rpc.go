package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func bashJobToWire(snap agent.BashJobSnapshot) wire.BashJobState {
	out := wire.BashJobState{
		JobID:       snap.JobID,
		CallID:      snap.CallID,
		Command:     snap.Command,
		Description: snap.Description,
		Background:  snap.Background,
		State:       snap.State,
		Error:       snap.Error,
		StartedAt:   snap.StartedAt,
		Truncated:   snap.Truncated,
	}
	if snap.ExitCode != nil {
		code := *snap.ExitCode
		out.ExitCode = &code
	}
	if snap.FinishedAt != nil {
		ft := *snap.FinishedAt
		out.FinishedAt = &ft
	}
	if len(snap.Chunks) > 0 {
		out.Chunks = make([]agent.BashEventChunk, len(snap.Chunks))
		copy(out.Chunks, snap.Chunks)
	}
	return out
}

// handleBashJobsState returns the current bash job snapshots for the target
// session so attaching controllers and viewers can seed live bash state.
func (h *Hub) handleBashJobsState(c *conn, request wire.Request) (any, string) {
	var params wire.BashJobsStateParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	mgr := runtime.Agent.BashJobs()
	if mgr == nil {
		return wire.BashJobsStateResult{}, ""
	}
	snaps := mgr.List()
	jobs := make([]wire.BashJobState, 0, len(snaps))
	for _, s := range snaps {
		jobs = append(jobs, bashJobToWire(s))
	}
	return wire.BashJobsStateResult{Jobs: jobs}, ""
}

// handleBashJobInspect returns full metadata and buffered chunks for one bash
// job identified by job_id or call_id. Allowed for both controllers and viewers.
func (h *Hub) handleBashJobInspect(c *conn, request wire.Request) (any, string) {
	var params wire.BashJobInspectParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	key := strings.TrimSpace(params.JobID)
	if key == "" {
		key = strings.TrimSpace(params.CallID)
	}
	if key == "" {
		return nil, fmt.Sprintf("%s: job_id or call_id is required", request.Method)
	}
	mgr := runtime.Agent.BashJobs()
	if mgr == nil {
		return nil, fmt.Sprintf("%s: bash job %q not found", request.Method, key)
	}
	snap, ok := mgr.Inspect(key)
	if !ok {
		return nil, fmt.Sprintf("%s: bash job %q not found", request.Method, key)
	}
	return wire.BashJobInspectResult{Job: bashJobToWire(snap)}, ""
}

// handleBashJobTerminate terminates a running bash job on the attached session.
// Mutating RPC: requires controller role.
func (h *Hub) handleBashJobTerminate(c *conn, request wire.Request) (any, string) {
	var params wire.BashJobTerminateParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, fmt.Sprintf("%s: no attached session", request.Method)
	}
	key := strings.TrimSpace(params.JobID)
	if key == "" {
		key = strings.TrimSpace(params.CallID)
	}
	if key == "" {
		return nil, fmt.Sprintf("%s: job_id or call_id is required", request.Method)
	}
	mgr := runtime.Agent.BashJobs()
	if mgr == nil {
		return nil, fmt.Sprintf("%s: bash job %q not found", request.Method, key)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mgr.Terminate(ctx, key); err != nil {
		return nil, fmt.Sprintf("%s: %v", request.Method, err)
	}
	return struct{}{}, ""
}

// handleBackgroundBash detaches the active foreground bash job on the attached
// session so it continues running in the background. Mutating RPC: controller only.
func (h *Hub) handleBackgroundBash(c *conn, request wire.Request) (any, string) {
	_ = request
	runtime := c.attachedRuntime()
	if runtime == nil {
		return wire.BackgroundBashResult{}, ""
	}
	return wire.BackgroundBashResult{Backgrounded: runtime.Agent.BackgroundBash()}, ""
}
