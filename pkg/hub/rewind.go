package hub

import (
	"encoding/json"
	"fmt"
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
	return wire.RewindTimelineResult{
		Entries:    out,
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
	switch params.Mode {
	case "rewind":
		if !tl.CanRewindTo(params.TargetID) {
			return nil, fmt.Sprintf("rewind target %q is not an earlier prompt", params.TargetID)
		}
	case "fast-forward":
		if !tl.CanFastForwardTo(params.TargetID) {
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
	runtime.Agent.Terminate()
	runtime.waitForTurnIdle(500 * time.Millisecond)

	var targetHistory, targetTranscript []byte
	var prompt string
	var isHead bool
	if params.Mode == "rewind" {
		entry, rewindErr := tl.RewindTo(params.TargetID, headHistory, headTranscript)
		if rewindErr != nil {
			return nil, rewindErr.Error()
		}
		targetHistory, targetTranscript, prompt = entry.History, entry.Transcript, entry.Prompt
	} else {
		var ffErr error
		targetHistory, targetTranscript, prompt, isHead, ffErr = tl.FastForwardTo(params.TargetID)
		if ffErr != nil {
			return nil, ffErr.Error()
		}
	}

	var restoredSnap transcript.Snapshot
	if len(targetTranscript) > 0 {
		if err := json.Unmarshal(targetTranscript, &restoredSnap); err != nil {
			return nil, fmt.Sprintf("rewind_execute: decode target transcript: %v", err)
		}
	}
	normalized, err := transcript.NormalizeInterrupted(restoredSnap)
	if err != nil {
		return nil, fmt.Sprintf("rewind_execute: normalize target transcript: %v", err)
	}
	restoredProjector, err := projector.Restore(normalized)
	if err != nil {
		return nil, fmt.Sprintf("rewind_execute: restore projector: %v", err)
	}

	if err := runtime.Agent.RestoreHistory(targetHistory); err != nil {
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

	runtime.coordinatorMu.Lock()
	coord := runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coord != nil {
		coord.RebindTranscript()
		_ = coord.Save()
	}

	if h.sup != nil {
		h.sup.reconcileRuntime(runtime)
	}
	runtime.notifyTranscriptReset(c, params.Mode)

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
