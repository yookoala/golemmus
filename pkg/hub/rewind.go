package hub

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

func (rt *Runtime) currentTimeline() *session.Timeline {
	rt.projMu.Lock()
	defer rt.projMu.Unlock()
	return rt.timeline
}

// timelineEntriesByTurn returns the timeline's prompt entries whose TurnID
// matches, so a client may address a checkpoint by the "user:"+turnID
// message key the rewind-timeline listing exposes (handleRewindTimeline) in
// addition to the raw checkpoint id.
func timelineEntriesByTurn(tl *session.Timeline, turnID string) []session.TimelineEntry {
	entries, _, _ := tl.Entries()
	var out []session.TimelineEntry
	for _, entry := range entries {
		if entry.Kind == session.CheckpointKindPrompt && entry.TurnID == turnID {
			out = append(out, entry)
		}
	}
	return out
}

func (h *Hub) handleRewindTimeline(c *conn, _ wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "rewind_timeline: no attached session"
	}
	entries, pos, hasForward := runtime.currentTimeline().Entries()
	out := make([]wire.RewindEntry, len(entries))
	for i, e := range entries {
		itemID := ""
		if e.Kind == session.CheckpointKindPrompt && e.TurnID != "" {
			itemID = "user:" + e.TurnID
		}
		out[i] = wire.RewindEntry{
			ID:     e.ID,
			Kind:   e.Kind,
			Prompt: e.Prompt,
			TurnID: e.TurnID,
			ItemID: itemID,
		}
	}
	// Queued items are never checkpoints (decision 012: the queue exists
	// outside the timeline); they ride along in a separate section the
	// picker renders as non-selectable. The picker keys the section on the
	// "queued" kind.
	var queued []wire.RewindEntry
	if runtime.Queue != nil {
		for _, item := range runtime.Queue.List() {
			switch item.State {
			case wire.ItemStateTodo, wire.ItemStateDoing, wire.ItemStatePendingUser:
				queued = append(queued, wire.RewindEntry{
					ID:     item.ID,
					Kind:   wire.RewindEntryKindQueued,
					Prompt: item.Text,
				})
			}
		}
	}
	return wire.RewindTimelineResult{
		Entries:    out,
		Queued:     queued,
		Position:   pos,
		HasForward: hasForward,
	}, ""
}

func (h *Hub) handleRewindPreview(c *conn, _ wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "rewind_preview: no attached session"
	}
	runtime.projMu.Lock()
	snap := runtime.Projector.Snapshot()
	runtime.projMu.Unlock()
	currentData, err := json.Marshal(snap)
	if err != nil {
		return nil, fmt.Sprintf("rewind_preview: encode transcript: %v", err)
	}
	previewData := runtime.currentTimeline().PreviewTranscript(currentData)
	return wire.RewindPreviewResult{Transcript: previewData}, ""
}

// handleRewindExecute performs one rewind or fast-forward. Rewind applies the
// decision-012 queue rules (plan §7): every item sent with the turn whose
// prompt the rewind restores returns to todo — Doing items demote (counter
// reset, ActionRewindDemote) and Done items revert (ActionRewindRevertDone).
// The rewound turn's identity is the target checkpoint's own TurnID: rewind
// restores the state right before that prompt, so the prompt the user is
// asked to re-send is the turn's, and any queue item bound to it (manual or
// auto-advanced sends key SentTurnID to the send's turn id) has just been
// undone by the rewind.
func (h *Hub) handleRewindExecute(c *conn, request wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "rewind_execute: no attached session"
	}
	var params wire.RewindExecuteParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	tl := runtime.currentTimeline()
	// The picker's entries carry both the raw checkpoint id and the
	// "user:"+turnID message key (handleRewindTimeline sets ItemID to
	// "user:"+TurnID); accept either spelling so a client may target by
	// either. Normalise to the raw entry id the timeline indexes by.
	targetID := params.TargetID
	if strings.HasPrefix(targetID, "user:") {
		turnID := strings.TrimPrefix(targetID, "user:")
		for _, entry := range timelineEntriesByTurn(tl, turnID) {
			targetID = entry.ID
			break
		}
	}
	switch params.Mode {
	case "rewind":
		if !tl.CanRewindTo(targetID) {
			return nil, fmt.Sprintf("rewind target %q is not an earlier prompt", params.TargetID)
		}
	case "fast-forward":
		if !tl.CanFastForwardTo(targetID) {
			return nil, fmt.Sprintf("fast-forward target %q is not a later checkpoint", params.TargetID)
		}
	default:
		return nil, fmt.Sprintf("invalid rewind mode %q", params.Mode)
	}

	// Capture current head state before stopping/mutating in case this is the
	// first rewind from Head.
	headHistory, err := runtime.Agent.EncodeHistory()
	if err != nil {
		return nil, fmt.Sprintf("rewind_execute: encode head history: %v", err)
	}
	runtime.projMu.Lock()
	headSnap := runtime.Projector.Snapshot()
	runtime.projMu.Unlock()
	headTranscript, err := json.Marshal(headSnap)
	if err != nil {
		return nil, fmt.Sprintf("rewind_execute: encode head transcript: %v", err)
	}

	// Stop any active turn and all spawned subagents, then wait briefly for
	// the active turn to settle so late events do not leak into the restored state.
	// Never hold sendMu across blocking waits.
	runtime.Agent.Terminate()
	runtime.waitForTurnIdle(500 * time.Millisecond)

	runtime.sendMu.Lock()
	// Collect every prompt turn id undone by this rewind (entries[targetIdx:prevPos])
	// before mutating the timeline so multi-turn rewinds revert every done/doing
	// queue item sent in the undone range (decision 012 rule 3).
	var undoneTurnIDs []string
	if params.Mode == "rewind" {
		entries, prevPos, _ := tl.Entries()
		targetIdx := -1
		for i := range entries {
			if entries[i].ID == targetID {
				targetIdx = i
				break
			}
		}
		if targetIdx >= 0 && targetIdx < prevPos {
			for i := targetIdx; i < prevPos; i++ {
				if entries[i].Kind == session.CheckpointKindPrompt && entries[i].TurnID != "" {
					undoneTurnIDs = append(undoneTurnIDs, entries[i].TurnID)
				}
			}
		}
	}

	var targetHistory, targetTranscript []byte
	var prompt string
	var isHead bool
	if params.Mode == "rewind" {
		entry, rewindErr := tl.RewindTo(targetID, headHistory, headTranscript)
		if rewindErr != nil {
			runtime.sendMu.Unlock()
			return nil, rewindErr.Error()
		}
		targetHistory, targetTranscript, prompt = entry.History, entry.Transcript, entry.Prompt
		if len(undoneTurnIDs) == 0 && entry.TurnID != "" {
			undoneTurnIDs = []string{entry.TurnID}
		}
	} else {
		var ffErr error
		targetHistory, targetTranscript, prompt, isHead, ffErr = tl.FastForwardTo(targetID)
		if ffErr != nil {
			runtime.sendMu.Unlock()
			return nil, ffErr.Error()
		}
	}

	var restoredSnap transcript.Snapshot
	if len(targetTranscript) > 0 {
		if err := json.Unmarshal(targetTranscript, &restoredSnap); err != nil {
			runtime.sendMu.Unlock()
			return nil, fmt.Sprintf("rewind_execute: decode target transcript: %v", err)
		}
	}
	normalized, err := transcript.NormalizeInterrupted(restoredSnap)
	if err != nil {
		runtime.sendMu.Unlock()
		return nil, fmt.Sprintf("rewind_execute: normalize target transcript: %v", err)
	}
	restoredProjector, err := projector.Restore(normalized)
	if err != nil {
		runtime.sendMu.Unlock()
		return nil, fmt.Sprintf("rewind_execute: restore projector: %v", err)
	}

	if err := runtime.Agent.RestoreHistory(targetHistory); err != nil {
		runtime.sendMu.Unlock()
		return nil, fmt.Sprintf("rewind_execute: restore history: %v", err)
	}
	runtime.Agent.RefreshSystemPrompt()

	runtime.projMu.Lock()
	runtime.Projector = restoredProjector
	runtime.subagentProjectors = nil
	runtime.subagentProjectorOrder = nil
	runtime.projMu.Unlock()

	runtime.turnMu.Lock()
	runtime.activeTurnID = ""
	runtime.turnMu.Unlock()
	runtime.resetSpeedStats()
	if runtime.Journal != nil {
		runtime.Journal.clearActiveTurn()
	}

	// Decision 012 rule 3 / plan §7: the rewind undid every prompt turn in
	// entries[targetIdx:prevPos], so all queue items sent with those turns
	// return to todo. Fast-forward never applies the rules.
	if len(undoneTurnIDs) > 0 && runtime.Queue != nil {
		runtime.Queue.RewindUndoTurns(undoneTurnIDs)
	}

	runtime.coordinatorMu.Lock()
	coord := runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coord != nil {
		coord.RebindTranscript()
		_ = coord.Save()
	}
	runtime.sendMu.Unlock()

	if h.sup != nil {
		h.sup.reconcileRuntime(runtime)
	}
	runtime.notifyTranscriptReset(c, params.Mode)
	if params.Mode == "fast-forward" {
		runtime.emitMultiUserNotice(c, "fast-forwarded the session")
	} else {
		runtime.emitMultiUserNotice(c, "rewound the session")
	}

	window, totalItems, err := baselineWindow(normalized)
	if err != nil {
		return nil, fmt.Sprintf("rewind_execute: baseline window: %v", err)
	}
	return wire.RewindExecuteResult{
		Prompt:     prompt,
		IsHead:     isHead,
		Window:     window,
		TotalItems: totalItems,
		AttachSeq:  runtime.Journal.lastSeq(),
	}, ""
}

func (rt *Runtime) waitForTurnIdle(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rt.turnMu.Lock()
		active := rt.activeTurnID
		rt.turnMu.Unlock()
		if active == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (rt *Runtime) notifyTranscriptReset(exclude *conn, reason string) {
	if rt.hub == nil {
		return
	}
	params := wire.TranscriptResetParams{
		SessionID: rt.SessionID(),
		Reason:    reason,
	}
	rt.hub.connMu.Lock()
	defer rt.hub.connMu.Unlock()
	for c := range rt.hub.conns {
		if c != exclude && c.attachesTo(rt) {
			c.notify(wire.NotifyTranscriptReset, params)
		}
	}
}
