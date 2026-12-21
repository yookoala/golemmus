package hub

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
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

func shouldPersistSubagentEvent(ev *agent.SubagentEvent) bool {
	if ev == nil || strings.TrimSpace(ev.SubagentID) == "" {
		return false
	}
	if ev.Setup != nil {
		return true
	}
	switch ev.Status {
	case agent.SubagentStatusSucceeded, agent.SubagentStatusFailed, agent.SubagentStatusCanceled:
		return true
	}
	return false
}

func normalizePersistedSubagentStatus(status string) string {
	switch status {
	case "", string(agent.SubagentStatusRunning), string(agent.SubagentStatusWaitingForSubagent):
		return "incomplete"
	default:
		return status
	}
}

func (rt *Runtime) persistedSessionID() string {
	if rt == nil || rt.Database == nil {
		return ""
	}
	rt.coordinatorMu.Lock()
	defer rt.coordinatorMu.Unlock()
	if rt.coordinator == nil {
		return ""
	}
	return rt.coordinator.ID()
}

func (rt *Runtime) buildSubagentSessionRow(sessionID, subagentID string, meta *agent.SubagentSnapshotEntry, fallback *agent.SubagentEvent) (db.SubagentSession, bool) {
	subagentID = strings.TrimSpace(subagentID)
	if sessionID == "" || subagentID == "" {
		return db.SubagentSession{}, false
	}
	row := db.SubagentSession{
		SessionID:  sessionID,
		SubagentID: subagentID,
	}
	var setup *agent.SubagentSetup
	if meta != nil {
		row.ParentID = meta.ParentID
		row.Name = meta.Name
		row.ProviderName = meta.ProviderName
		row.ModelID = meta.ModelID
		row.Status = string(meta.Status)
		row.ExecutorID = meta.ExecutorID
		row.Background = meta.Background
		row.ElapsedSeconds = meta.ElapsedSeconds
		setup = meta.Setup
	} else if fallback != nil {
		row.ParentID = fallback.ParentID
		row.Name = fallback.Name
		row.ProviderName = fallback.ProviderName
		row.ModelID = fallback.ModelID
		row.Status = string(fallback.Status)
		row.ExecutorID = fallback.ExecutorID
		row.Background = fallback.Background
		setup = fallback.Setup
	}
	if setup != nil {
		if encoded, err := json.Marshal(setup); err == nil {
			row.Setup = encoded
		}
	}
	snap, ok := rt.subagentTranscript(subagentID)
	if !ok {
		snap = transcript.New().Snapshot()
	}
	encodedTranscript, err := json.Marshal(snap)
	if err != nil {
		return db.SubagentSession{}, false
	}
	row.Transcript = encodedTranscript
	return row, true
}

func (rt *Runtime) persistSubagent(subagentID string, ev *agent.SubagentEvent) {
	if rt.isClosed() {
		return
	}
	sessionID := rt.persistedSessionID()
	if sessionID == "" || rt.Database == nil {
		return
	}
	var meta *agent.SubagentSnapshotEntry
	if rt.Agent != nil {
		for _, entry := range rt.Agent.SubagentSnapshot() {
			if entry.ID == subagentID {
				copied := entry
				meta = &copied
				break
			}
		}
	}
	row, ok := rt.buildSubagentSessionRow(sessionID, subagentID, meta, ev)
	if !ok {
		return
	}
	if err := rt.Database.UpsertSubagentSession(row); err != nil {
		slog.Error("persist subagent session failed", "session_id", sessionID, "subagent_id", subagentID, "error", err)
	}
}

func (rt *Runtime) liveSubagentSessions(sessionID string) []db.SubagentSession {
	if rt == nil || sessionID == "" {
		return nil
	}
	var metas []agent.SubagentSnapshotEntry
	if rt.Agent != nil {
		metas = rt.Agent.SubagentSnapshot()
	}
	seen := make(map[string]bool, len(metas))
	rows := make([]db.SubagentSession, 0, len(metas))
	for _, entry := range metas {
		copied := entry
		if row, ok := rt.buildSubagentSessionRow(sessionID, entry.ID, &copied, nil); ok {
			rows = append(rows, row)
			seen[entry.ID] = true
		}
	}
	rt.projMu.Lock()
	extraIDs := make([]string, 0, len(rt.subagentProjectorOrder))
	for _, id := range rt.subagentProjectorOrder {
		if !seen[id] {
			extraIDs = append(extraIDs, id)
		}
	}
	rt.projMu.Unlock()
	for _, id := range extraIDs {
		if row, ok := rt.buildSubagentSessionRow(sessionID, id, nil, nil); ok {
			rows = append(rows, row)
		}
	}
	return rows
}

func (rt *Runtime) persistAllSubagents() {
	rt.persistAllSubagentsForSession(rt.persistedSessionID())
}

func (rt *Runtime) persistAllSubagentsForSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if rt == nil || rt.isClosed() || rt.Database == nil || sessionID == "" {
		return
	}
	for _, row := range rt.liveSubagentSessions(sessionID) {
		if err := rt.Database.UpsertSubagentSession(row); err != nil {
			slog.Error("persist subagent session failed", "session_id", sessionID, "subagent_id", row.SubagentID, "error", err)
		}
	}
}

// handleSubagentsState reports the target runtime's subagent tree merged with
// persisted subagent rows from SQLite: live entries override persisted rows by
// SubagentID, and persisted rows left in a running state after a restart are
// normalized to "incomplete".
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
	liveByID := make(map[string]wire.SubagentSummary, len(reported))
	liveOrder := make([]string, 0, len(reported))
	for _, entry := range reported {
		liveByID[entry.ID] = wire.SubagentSummary{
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
		}
		liveOrder = append(liveOrder, entry.ID)
	}

	summaries := make([]wire.SubagentSummary, 0, len(reported))
	emitted := make(map[string]bool, len(reported))

	sessionID := runtime.persistedSessionID()
	if sessionID == "" {
		sessionID = strings.TrimSpace(params.SessionID)
	}
	if sessionID == "" {
		sessionID = runtime.SessionID()
	}
	database := runtime.Database
	if database == nil && h.sup != nil {
		database = h.sup.database()
	}
	if database != nil && sessionID != "" {
		if persisted, err := database.ListSubagentSessions(sessionID); err == nil {
			for _, row := range persisted {
				if live, ok := liveByID[row.SubagentID]; ok {
					summaries = append(summaries, live)
					emitted[row.SubagentID] = true
					continue
				}
				var setup *agent.SubagentSetup
				if len(row.Setup) > 0 {
					var decoded agent.SubagentSetup
					if err := json.Unmarshal(row.Setup, &decoded); err == nil {
						setup = &decoded
					}
				}
				summaries = append(summaries, wire.SubagentSummary{
					ID:             row.SubagentID,
					ParentID:       row.ParentID,
					Description:    row.Name,
					ProviderName:   row.ProviderName,
					ModelLabel:     row.ModelID,
					State:          normalizePersistedSubagentStatus(row.Status),
					ExecutorID:     row.ExecutorID,
					ElapsedSeconds: row.ElapsedSeconds,
					Background:     row.Background,
					Setup:          setup,
				})
				emitted[row.SubagentID] = true
			}
		}
	}
	for _, id := range liveOrder {
		if !emitted[id] {
			summaries = append(summaries, liveByID[id])
		}
	}
	return wire.SubagentsStateResult{Subagents: summaries}, ""
}

// handleSubagentInspect cuts one windowed page out of the transcript a subagent
// accumulated on the target runtime (falling back to persisted SQLite rows when
// the subagent is not in memory), through the same windowFor rules
// transcript_tail uses.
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
		database := runtime.Database
		if database == nil && h.sup != nil {
			database = h.sup.database()
		}
		sessionID := runtime.persistedSessionID()
		if sessionID == "" {
			sessionID = strings.TrimSpace(params.SessionID)
		}
		if sessionID == "" {
			sessionID = runtime.SessionID()
		}
		if database != nil && sessionID != "" {
			if row, err := database.GetSubagentSession(sessionID, params.SubagentID); err == nil && len(row.Transcript) > 0 {
				var decoded transcript.Snapshot
				if err := json.Unmarshal(row.Transcript, &decoded); err == nil && decoded.Validate() == nil {
					snapshot = decoded
					found = true
				}
			}
		}
	}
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
