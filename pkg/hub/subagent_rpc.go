package hub

import (
	"encoding/json"
	"fmt"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// subagentUnavailableReason is the typed subagent_inspect refusal for a
// subagent id this runtime holds no transcript for — an id it never stamped,
// or one whose transcript was truncated out of the runtime's bounded set.
const subagentUnavailableReason = "subagent_unavailable"

// maxSubagentProjectors bounds how many per-subagent transcripts one runtime
// accumulates. Past the cap the oldest accumulated transcript is dropped,
// matching agent.SubagentSnapshotLimit's oldest-first truncation.
const maxSubagentProjectors = agent.SubagentSnapshotLimit

func (rt *Runtime) ensureSubagentProjectorLocked(subagentID string) *projector.Projector {
	if subagentID == "" {
		return nil
	}
	if rt.subagentProjectors == nil {
		rt.subagentProjectors = make(map[string]*projector.Projector)
	}
	target := rt.subagentProjectors[subagentID]
	if target == nil {
		if len(rt.subagentProjectors) >= maxSubagentProjectors && len(rt.subagentProjectorOrder) > 0 {
			oldest := rt.subagentProjectorOrder[0]
			rt.subagentProjectorOrder = rt.subagentProjectorOrder[1:]
			delete(rt.subagentProjectors, oldest)
		}
		target = projector.New()
		rt.subagentProjectors[subagentID] = target
		rt.subagentProjectorOrder = append(rt.subagentProjectorOrder, subagentID)
	}
	return target
}

func (rt *Runtime) projectSubagentSetupLocked(subagentID string, setup *agent.SubagentSetup) {
	if subagentID == "" || setup == nil {
		return
	}
	target := rt.ensureSubagentProjectorLocked(subagentID)
	if target != nil {
		target.EnsureSubagentSetup(setup)
	}
}

// projectSubagentEventLocked accumulates one stamped child event into the
// transcript this runtime owns for that subagent id. Child events arrive on the
// parent bus already stamped by subagentEventPublisher, and a child agent keeps
// only LLM messages of its own, so this is the only place the hub can follow a
// subagent's conversation. Guarded by projMu along with the canonical
// projector.
func (rt *Runtime) projectSubagentEventLocked(event *agent.Event) {
	if event.Kind != "" && event.Kind != agent.EventKindTurn && event.Kind != agent.EventKindCommand {
		return
	}
	target := rt.ensureSubagentProjectorLocked(event.SubagentID)
	if target == nil {
		return
	}
	if event.Kind == agent.EventKindCommand {
		if event.Command == nil {
			return
		}
		target.AppendCommandNotice(event)
		return
	}
	if err := target.Apply(event); err != nil {
		target.AppendErrorForTurn(event.TurnID, err)
	}
}

// subagentTranscript reports the transcript one subagent id accumulated on this
// runtime, and whether the runtime holds one at all.
func (rt *Runtime) subagentTranscript(subagentID string) (transcript.Snapshot, bool) {
	rt.projMu.Lock()
	defer rt.projMu.Unlock()
	owned := rt.subagentProjectors[subagentID]
	if owned == nil {
		return transcript.Snapshot{}, false
	}
	return owned.Snapshot(), true
}

// handleSubagentsState reports the target runtime's subagent tree from the
// agent's own records: the snapshot a viewer seeds its subagent tabs from when
// it joins a session whose children started before it arrived. A viewer, a
// controller, and an unattached connection all get the same report.
func (h *Hub) handleSubagentsState(c *conn, request wire.Request) (any, string) {
	var params wire.SubagentsStateParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	reported := runtime.Agent.SubagentSnapshot()
	summaries := make([]wire.SubagentSummary, 0, len(reported))
	for _, entry := range reported {
		summaries = append(summaries, wire.SubagentSummary{
			ID:             entry.ID,
			ParentID:       entry.ParentID,
			Description:    entry.Name,
			ProviderName:   entry.ProviderName,
			ModelLabel:     entry.ModelID,
			State:          string(entry.Status),
			ExecutorID:     entry.ExecutorID,
			ElapsedSeconds: entry.ElapsedSeconds,
			Background:     entry.Background,
			Setup:          entry.Setup,
		})
	}
	return wire.SubagentsStateResult{Subagents: summaries}, ""
}

// handleSubagentInspect cuts one windowed page out of the transcript a subagent
// accumulated on the target runtime, through the same windowFor rules
// transcript_tail uses: default and bounded limits, stable item-id cursors
// walking older, and the turns and generations the page references. An id with
// no transcript on the runtime is the typed subagent_unavailable refusal.
func (h *Hub) handleSubagentInspect(c *conn, request wire.Request) (any, string) {
	var params wire.SubagentInspectParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, fmt.Sprintf("%s: %s", request.Method, reason)
	}
	snapshot, found := runtime.subagentTranscript(params.SubagentID)
	if !found {
		return nil, fmt.Sprintf("%s: %s: no transcript for subagent %q", request.Method, subagentUnavailableReason, params.SubagentID)
	}
	page, err := windowFor(snapshot, params.Limit, params.BeforeItemID)
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", request.Method, err)
	}
	return wire.SubagentInspectResult{
		SubagentID:   params.SubagentID,
		Window:       page.Window,
		OldestItemID: page.OldestItemID,
		HasMore:      page.HasMore,
		TotalItems:   page.TotalItems,
	}, ""
}

// handleTerminateSubagent cancels one specific subagent (and its active
// descendants) on the attached session. Controller-only.
func (h *Hub) handleTerminateSubagent(c *conn, request wire.Request) (any, string) {
	var params wire.TerminateSubagentParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SubagentID == "" {
		return nil, fmt.Sprintf("%s: subagent_id is required", request.Method)
	}
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, fmt.Sprintf("%s: no attached session", request.Method)
	}
	result, err := runtime.Agent.TerminateSubagent(params.SubagentID, params.Reason)
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", request.Method, err)
	}
	return wire.TerminateSubagentResult{Result: result}, ""
}

// handleBackgroundSubagent detaches one specific active foreground subagent on
// the attached session. Controller-only.
func (h *Hub) handleBackgroundSubagent(c *conn, request wire.Request) (any, string) {
	var params wire.BackgroundSubagentParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SubagentID == "" {
		return nil, fmt.Sprintf("%s: subagent_id is required", request.Method)
	}
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, fmt.Sprintf("%s: no attached session", request.Method)
	}
	return wire.BackgroundSubagentResult{Backgrounded: runtime.Agent.BackgroundSubagent(params.SubagentID)}, ""
}
