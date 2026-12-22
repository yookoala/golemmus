package hub

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestRuntimeRecordSpeedStatsStreamingPauseAndSubagents(t *testing.T) {
	rt := NewRuntime(nil)
	events := make(chan *agent.Event, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.record(events)
	}()

	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// 1. Main streaming generation: 40 tokens (160 bytes) over 1.0s => 40.0 tok/s.
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("a", 80), // 20 tok
		OccurredAt:   t0,
	}
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("b", 80), // +20 = 40 tok in 1s -> 40 tok/s
		OccurredAt:   t0.Add(1 * time.Second),
	}

	// 2. Pause while streaming -> freezes LiveTPS to 0 and preserves AvgTPS (~40).
	events <- &agent.Event{
		Kind:        agent.EventKindPause,
		PauseStatus: &agent.PauseStatus{State: agent.PauseStatePaused},
		OccurredAt:  t0.Add(1 * time.Second),
	}

	// 3. Background subagent streaming must NOT pollute mainRate.
	events <- &agent.Event{
		Kind:       agent.EventKindSubagent,
		Subagent:   &agent.SubagentEvent{SubagentID: "sub-bg", Background: true, Status: agent.SubagentStatusRunning},
		OccurredAt: t0.Add(5 * time.Second),
	}
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "sub-bg-t1",
		GenerationID: "sub-bg-g1",
		SubagentID:   "sub-bg",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("z", 400),
		OccurredAt:   t0.Add(5 * time.Second),
	}
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "sub-bg-t1",
		GenerationID: "sub-bg-g1",
		SubagentID:   "sub-bg",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("z", 400),
		OccurredAt:   t0.Add(6 * time.Second),
	}

	// 4. Foreground subagent streaming updates both subagentRates and mainRate,
	//    and transitioning to background finalizes its mainRate contribution.
	events <- &agent.Event{
		Kind:       agent.EventKindSubagent,
		Subagent:   &agent.SubagentEvent{SubagentID: "sub-fg", Background: false, Status: agent.SubagentStatusRunning},
		OccurredAt: t0.Add(10 * time.Second),
	}
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "sub-fg-t1",
		GenerationID: "sub-fg-g1",
		SubagentID:   "sub-fg",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("f", 120), // 30 tok
		OccurredAt:   t0.Add(10 * time.Second),
	}
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "sub-fg-t1",
		GenerationID: "sub-fg-g1",
		SubagentID:   "sub-fg",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("f", 120), // +30 = 60 tok in 1s -> 60 tok/s
		OccurredAt:   t0.Add(11 * time.Second),
	}
	// Transition sub-fg to background -> finalizes mainRate contribution (40 + 60 = 100 tok over 2s = 50 tok/s avg).
	events <- &agent.Event{
		Kind:       agent.EventKindSubagent,
		Subagent:   &agent.SubagentEvent{SubagentID: "sub-fg", Background: true, Status: agent.SubagentStatusRunning},
		OccurredAt: t0.Add(11 * time.Second),
	}
	// Further streaming from now-background sub-fg must NOT affect mainRate.
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "sub-fg-t1",
		GenerationID: "sub-fg-g2",
		SubagentID:   "sub-fg",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("q", 800),
		OccurredAt:   t0.Add(12 * time.Second),
	}
	events <- &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "sub-fg-t1",
		GenerationID: "sub-fg-g2",
		SubagentID:   "sub-fg",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("q", 800),
		OccurredAt:   t0.Add(13 * time.Second),
	}

	close(events)
	<-done

	rt.Journal.mu.Lock()
	frames := append([]wire.EventFrame(nil), rt.Journal.frames[:rt.Journal.count]...)
	rt.Journal.mu.Unlock()
	if len(frames) < 3 {
		t.Fatalf("expected journaled frames, got %d", len(frames))
	}

	// Frame 1 (second main chunk at t0+1s): LiveTPS ~ 40.0, AvgTPS ~ 40.0.
	fStream := frames[1]
	if fStream.SpeedStats == nil || math.Abs(fStream.SpeedStats.LiveTPS-40.0) > 0.1 || math.Abs(fStream.SpeedStats.AvgTPS-40.0) > 0.1 {
		t.Fatalf("second main stream frame SpeedStats = %+v, want LiveTPS~40 AvgTPS~40", fStream.SpeedStats)
	}

	// Frame 2 (pause frame): LiveTPS == 0, AvgTPS ~ 40.0, LastTPS ~ 40.0.
	fPause := frames[2]
	if fPause.SpeedStats == nil || fPause.SpeedStats.LiveTPS != 0 || math.Abs(fPause.SpeedStats.AvgTPS-40.0) > 0.1 {
		t.Fatalf("pause frame SpeedStats = %+v, want LiveTPS=0 AvgTPS~40", fPause.SpeedStats)
	}

	// Final runtime main SpeedStats: gen-1 (40 tok / 1s) + foreground sub-fg (60 tok / 1s) = 50.0 tok/s avg, 2 generations.
	// Neither sub-bg nor post-background sub-fg-g2 polluted mainRate.
	finalStats := rt.SpeedStats()
	if finalStats.LiveTPS != 0 {
		t.Fatalf("expected final LiveTPS=0, got %+v", finalStats)
	}
	if math.Abs(finalStats.AvgTPS-50.0) > 0.1 || finalStats.Generations != 2 || math.Abs(finalStats.StreamingSeconds-2.0) > 0.05 {
		t.Fatalf("final main SpeedStats = %+v, want Avg~50 Gen=2 Sec~2.0", finalStats)
	}
}

func TestHubSpeedStatsAttachContextUsageAndRewindReset(t *testing.T) {
	server := streamingMockServer(t, "mock reply")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	ag := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithSystemPrompt("hub speed stats test"),
	)
	go ag.Run()
	rt, err := NewRuntimeWithPersistence(ag, database, directory)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer h.Close()

	// Seed hub-owned speed stats on the warm runtime (using hub timestamps).
	t0 := time.Now().Add(-5 * time.Second)
	rt.recordSpeedStats(&agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("x", 100), // 25 tok
		OccurredAt:   t0,
	})
	rt.recordSpeedStats(&agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("y", 100), // +25 = 50 tok in 1s
		OccurredAt:   t0.Add(1 * time.Second),
	})
	rt.recordSpeedStats(&agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Phase:        agent.TurnPhaseCompleted,
		End:          true,
		OccurredAt:   t0.Add(1 * time.Second),
	})

	// 1. sessions_attach returns preserved SpeedStats.
	ctrl := dialRawHub(t, h)
	defer ctrl.conn.Close()
	attachResp := rawCall(t, ctrl, wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()})
	if attachResp.Error != "" {
		t.Fatalf("sessions_attach error: %s", attachResp.Error)
	}
	var attachRes wire.SessionsAttachResult
	if err := json.Unmarshal(attachResp.Result, &attachRes); err != nil {
		t.Fatalf("unmarshal sessions_attach: %v", err)
	}
	if attachRes.SpeedStats == nil || math.Abs(attachRes.SpeedStats.AvgTPS-50.0) > 0.1 || attachRes.SpeedStats.Generations != 1 {
		t.Fatalf("attach SpeedStats = %+v, want AvgTPS~50 Generations=1", attachRes.SpeedStats)
	}

	// 2. sessions_view also returns preserved SpeedStats.
	viewer := dialRawHub(t, h)
	defer viewer.conn.Close()
	viewResp := rawCall(t, viewer, wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: rt.SessionID()})
	if viewResp.Error != "" {
		t.Fatalf("sessions_view error: %s", viewResp.Error)
	}
	var viewRes wire.SessionsAttachResult
	if err := json.Unmarshal(viewResp.Result, &viewRes); err != nil {
		t.Fatalf("unmarshal sessions_view: %v", err)
	}
	if viewRes.SpeedStats == nil || math.Abs(viewRes.SpeedStats.AvgTPS-50.0) > 0.1 {
		t.Fatalf("view SpeedStats = %+v, want AvgTPS~50", viewRes.SpeedStats)
	}

	// 3. context_usage returns preserved SpeedStats.
	ctxResp := rawCall(t, ctrl, wire.MethodContextUsage, wire.ContextUsageParams{})
	if ctxResp.Error != "" {
		t.Fatalf("context_usage error: %s", ctxResp.Error)
	}
	var ctxRes wire.ContextUsageResult
	if err := json.Unmarshal(ctxResp.Result, &ctxRes); err != nil {
		t.Fatalf("unmarshal context_usage: %v", err)
	}
	if ctxRes.SpeedStats == nil || math.Abs(ctxRes.SpeedStats.AvgTPS-50.0) > 0.1 || ctxRes.SpeedStats.Generations != 1 {
		t.Fatalf("context_usage SpeedStats = %+v, want AvgTPS~50 Generations=1", ctxRes.SpeedStats)
	}

	// 4. Rewind resets speed stats cleanly.
	histBytes, err := rt.Agent.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	rt.projMu.Lock()
	snapBytes, err := json.Marshal(rt.Projector.Snapshot())
	rt.projMu.Unlock()
	if err != nil {
		t.Fatalf("Marshal snapshot: %v", err)
	}
	cpID := rt.currentTimeline().RecordPrompt("turn-1", "hello", histBytes, snapBytes)
	rwResp := rawCall(t, ctrl, wire.MethodRewindExecute, wire.RewindExecuteParams{
		TargetID: cpID,
		Mode:     "rewind",
	})
	if rwResp.Error != "" {
		t.Fatalf("rewind_execute error: %s", rwResp.Error)
	}
	if !rt.SpeedStats().IsZero() {
		t.Fatalf("expected zero SpeedStats after rewind, got %+v", rt.SpeedStats())
	}
	ctxAfter := rawCall(t, ctrl, wire.MethodContextUsage, wire.ContextUsageParams{})
	if ctxAfter.Error != "" {
		t.Fatalf("context_usage after rewind error: %s", ctxAfter.Error)
	}
	var ctxAfterRes wire.ContextUsageResult
	if err := json.Unmarshal(ctxAfter.Result, &ctxAfterRes); err != nil {
		t.Fatalf("unmarshal context_usage after rewind: %v", err)
	}
	if ctxAfterRes.SpeedStats != nil {
		t.Fatalf("expected nil SpeedStats after rewind, got %+v", ctxAfterRes.SpeedStats)
	}
	_ = session.CheckpointKindPrompt
}
