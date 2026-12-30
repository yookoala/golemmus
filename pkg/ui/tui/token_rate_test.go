package tui

import (
	"math"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestTokenRateTrackerWarmupExclusionAndMultiGenAverage(t *testing.T) {
	var tr TokenRateTracker
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	// 1. Chunk #1 at t0: warm-up guard suppresses instant spike.
	tr.RecordChunk("gen-1", "abcd", t0) // 1 token
	if rate, ok := tr.LiveTPS(t0); ok {
		t.Fatalf("chunk #1 at 0ms should not report LiveTPS, got %.2f", rate)
	}
	if rate, ok := tr.LiveTPS(t0.Add(100 * time.Millisecond)); ok {
		t.Fatalf("chunk #1 at 100ms should not report LiveTPS, got %.2f", rate)
	}

	// 2. After 500ms with 20 tokens (80 bytes) -> 40.0 tok/s live.
	tr.RecordChunk("gen-1", strings.Repeat("x", 76), t0.Add(500*time.Millisecond))
	live, ok := tr.LiveTPS(t0.Add(500 * time.Millisecond))
	if !ok || math.Abs(live-40.0) > 0.1 {
		t.Fatalf("LiveTPS at 500ms = (%.2f, %t), want (~40.0, true)", live, ok)
	}

	// 3. Finish gen-1 at 1.0s with 40 total tokens (160 bytes) -> 40.0 tok/s.
	tr.RecordChunk("gen-1", strings.Repeat("y", 80), t0.Add(1*time.Second))
	tr.FinishGeneration(t0.Add(1 * time.Second))
	last, ok := tr.LastTPS()
	if !ok || math.Abs(last-40.0) > 0.1 {
		t.Fatalf("LastTPS after gen-1 = (%.2f, %t), want (~40.0, true)", last, ok)
	}

	// 4. Simulate 30 seconds of tool execution / user idle gap -> must NOT depress avg.
	tGen2 := t0.Add(31 * time.Second)
	tr.RecordChunk("gen-2", strings.Repeat("a", 120), tGen2)                       // 30 tok
	tr.RecordChunk("gen-2", strings.Repeat("b", 120), tGen2.Add(1*time.Second))   // +30 = 60 tok in 1s -> 60.0 tok/s
	tr.FinishGeneration(tGen2.Add(1 * time.Second))

	last2, ok := tr.LastTPS()
	if !ok || math.Abs(last2-60.0) > 0.1 {
		t.Fatalf("LastTPS after gen-2 = (%.2f, %t), want (~60.0, true)", last2, ok)
	}
	// Combined: 100 tokens over 2.0s streaming = 50.0 tok/s avg (30s idle excluded).
	avg, ok := tr.AvgTPS()
	if !ok || math.Abs(avg-50.0) > 0.1 {
		t.Fatalf("AvgTPS = (%.2f, %t), want (~50.0, true)", avg, ok)
	}
	summary := tr.Summary()
	if summary.Generations != 2 || math.Abs(summary.StreamingSeconds-2.0) > 0.05 {
		t.Fatalf("Summary = %+v, want 2 gens / 2.0s", summary)
	}

	// 5. Micro-generation (<100ms / <2 tok) is ignored safely without NaN/Inf.
	tr.RecordChunk("gen-micro", "a", tGen2.Add(5*time.Second))
	tr.FinishGeneration(tGen2.Add(5*time.Second + 10*time.Millisecond))
	if sum2 := tr.Summary(); sum2.Generations != 2 {
		t.Fatalf("micro-generation should be ignored, got %+v", sum2)
	}

	// 6. Reset clears everything.
	tr.Reset()
	if _, ok := tr.LiveTPS(tGen2.Add(6 * time.Second)); ok {
		t.Fatal("LiveTPS should be false after Reset")
	}
	if _, ok := tr.LastTPS(); ok {
		t.Fatal("LastTPS should be false after Reset")
	}
	if _, ok := tr.AvgTPS(); ok {
		t.Fatal("AvgTPS should be false after Reset")
	}
}

func TestTokenRateForegroundVsBackgroundSubagentAndUI(t *testing.T) {
	primaryID := uuid.New()
	fgSub := uuid.New().String()
	bgSub := uuid.New().String()
	baseTime := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	now := baseTime

	model := NewBasicStateModel()
	model.nowFunc = func() time.Time { return now }
	model.ProviderName = "openai"
	model.ModelID = "gpt-5"
	model.ExecutorLabel = "local"
	model.Receiving = true
	model.statusActive = true
	model.StatusText = "Generating"
	model.TokenPeekVisible = true
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	model = updated.(BasicStateModel)

	// Register one foreground subagent and one background subagent.
	model.Subagents = []*SubagentTabState{
		{ID: fgSub, ParentID: primaryID.String(), Background: false, Status: agent.SubagentStatusRunning, Conversation: component.NewConversationModel()},
		{ID: bgSub, ParentID: primaryID.String(), Background: true, Status: agent.SubagentStatusRunning, Conversation: component.NewConversationModel()},
	}

	// Background subagent streaming must NOT affect primary RateTracker.
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "bg-1", GenerationID: "bg-gen-1", SubagentID: bgSub, ParentActorID: primaryID,
		Phase: agent.TurnPhaseStreamingText, Content: strings.Repeat("z", 200), OccurredAt: baseTime,
	}})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "bg-1", GenerationID: "bg-gen-1", SubagentID: bgSub, ParentActorID: primaryID,
		Phase: agent.TurnPhaseStreamingText, Content: strings.Repeat("z", 200), OccurredAt: baseTime.Add(1 * time.Second),
	}})
	model = updated.(BasicStateModel)
	if _, ok := model.RateTracker.LiveTPS(baseTime.Add(1 * time.Second)); ok {
		t.Fatal("background subagent leaked into primary LiveTPS")
	}

	// Foreground subagent streaming updates primary live tok/s and status bar!
	now = baseTime.Add(2 * time.Second)
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "fg-1", GenerationID: "fg-gen-1", SubagentID: fgSub, ParentActorID: primaryID,
		Phase: agent.TurnPhaseStreamingText, Content: strings.Repeat("a", 80), OccurredAt: now,
	}})
	model = updated.(BasicStateModel)
	now = baseTime.Add(3 * time.Second)
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "fg-1", GenerationID: "fg-gen-1", SubagentID: fgSub, ParentActorID: primaryID,
		Phase: agent.TurnPhaseStreamingText, Content: strings.Repeat("b", 120), OccurredAt: now,
	}})
	model = updated.(BasicStateModel)
	model.statusActive = true

	statusBar := ansi.Strip(model.activeStatusBarView(100))
	if !strings.Contains(statusBar, "50.0 tok/s") {
		t.Fatalf("activeStatusBarView missing live tok/s: %q", statusBar)
	}

	// Finish foreground subagent generation -> /status shows persistent avg while footer stays minimal.
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "fg-1", GenerationID: "fg-gen-1", SubagentID: fgSub, ParentActorID: primaryID,
		Phase: agent.TurnPhaseCompleted, OccurredAt: now, End: true,
	}})
	model = updated.(BasicStateModel)

	statusNotice := model.formatSessionStatusNotice()
	if !strings.Contains(statusNotice, "50.0 tok/s avg") {
		t.Fatalf("/status missing tok/s avg: %q", statusNotice)
	}
	wideFooter := strings.TrimSpace(ansi.Strip(model.footerBarView(110)))
	if wideFooter != "gpt-5 · 2 subagents" {
		t.Fatalf("minimal footer = %q, want %q", wideFooter, "gpt-5 · 2 subagents")
	}

	// Rewind resets RateTracker.
	model, _ = model.handleRewindExecuted(rewindExecutedMsg{
		result: wire.RewindExecuteResult{IsHead: true},
	})
	if _, ok := model.RateTracker.AvgTPS(); ok {
		t.Fatal("RateTracker was not reset after rewind")
	}
}

func TestHubSpeedStatsClockSkewRegressionAndAttachPreservation(t *testing.T) {
	model := NewBasicStateModel()
	model.ProviderName = "openai"
	model.ModelID = "gpt-5"
	model.ExecutorLabel = "remote"
	model.Receiving = true
	model.statusActive = true
	model.StatusText = "Streaming"
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 110, Height: 24})
	model = updated.(BasicStateModel)

	// Simulate a remote hub whose wall clock is 30s BEHIND the local machine.
	// Local RateTracker would inflate elapsed by ~30s and drag LiveTPS down to ~1 tok/s,
	// and using remote OccurredAt for LastActivity would report "Active · 30s".
	remoteNow := time.Now().Add(-30 * time.Second)

	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-remote",
		GenerationID: "gen-remote",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("a", 60),
		OccurredAt:   remoteNow,
		SpeedStats:   &agent.SpeedStats{}, // warming up on hub
	}})
	model = updated.(BasicStateModel)

	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-remote",
		GenerationID: "gen-remote",
		Phase:        agent.TurnPhaseStreamingText,
		Content:      strings.Repeat("b", 60),
		OccurredAt:   remoteNow.Add(1 * time.Second),
		SpeedStats: &agent.SpeedStats{
			LiveTPS:          30.0,
			AvgTPS:           30.0,
			Generations:      1,
			StreamingSeconds: 1.0,
		},
	}})
	model = updated.(BasicStateModel)
	model.statusActive = true

	// 1. Active status bar must render hub's accurate 30.0 tok/s (not clock-skewed local rate).
	statusBar := ansi.Strip(model.activeStatusBarView(110))
	if !strings.Contains(statusBar, "30.0 tok/s") {
		t.Fatalf("activeStatusBarView did not use hub LiveTPS under 30s clock skew: %q", statusBar)
	}

	// 2. /status must render hub's accurate 30.0 tok/s avg.
	statusNotice := model.formatSessionStatusNotice()
	if !strings.Contains(statusNotice, "30.0 tok/s avg") {
		t.Fatalf("/status did not use hub AvgTPS under 30s clock skew: %q", statusNotice)
	}

	// 3. LastActivity must use local receipt time, not 30s-skewed remote OccurredAt.
	elapsed := time.Since(model.LastActivity)
	if elapsed < 0 || elapsed > 5*time.Second {
		t.Fatalf("LastActivity was skewed by remote clock: elapsed=%v (LastActivity=%v)", elapsed, model.LastActivity)
	}

	// 4. Pausing hides LiveTPS while preserving AvgTPS.
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind:        agent.EventKindPause,
		PauseStatus: &agent.PauseStatus{State: agent.PauseStatePaused},
		OccurredAt:  remoteNow.Add(2 * time.Second),
		SpeedStats: &agent.SpeedStats{
			LiveTPS:          0,
			LastTPS:          30.0,
			AvgTPS:           30.0,
			Generations:      1,
			StreamingSeconds: 1.0,
		},
	}})
	model = updated.(BasicStateModel)
	pausedBar := ansi.Strip(model.activeStatusBarView(110))
	if strings.Contains(pausedBar, "tok/s") {
		t.Fatalf("paused status bar should not show LiveTPS: %q", pausedBar)
	}

	// 5. Re-attaching a session via applyAttachedSession preserves hub speed stats.
	_, err := model.applyAttachedSession(wire.SessionsAttachResult{
		SessionID: "sess-reattach",
		Role:      "controller",
		SpeedStats: &agent.SpeedStats{
			LastTPS:          42.0,
			AvgTPS:           38.5,
			Generations:      4,
			StreamingSeconds: 12.5,
		},
	}, wire.Window{}, false, component.SessionBrowserRow{ID: "sess-reattach"})
	if err != nil {
		t.Fatalf("applyAttachedSession: %v", err)
	}
	reattachStatus := model.formatSessionStatusNotice()
	if !strings.Contains(reattachStatus, "38.5 tok/s avg") {
		t.Fatalf("re-attached /status did not preserve hub AvgTPS: %q", reattachStatus)
	}
	// Context panel also receives preserved hub stats.
	updated, _ = model.Update(contextUsageLoadedMsg{
		usage: agent.ContextUsageSnapshot{Estimated: true, TotalTokens: 1000},
	})
	model = updated.(BasicStateModel)
	if math.Abs(model.ContextPanel.SpeedStats.AvgTPS-38.5) > 0.01 ||
		math.Abs(model.ContextPanel.SpeedStats.LastTPS-42.0) > 0.01 ||
		model.ContextPanel.SpeedStats.Generations != 4 ||
		math.Abs(model.ContextPanel.SpeedStats.StreamingSeconds-12.5) > 0.01 {
		t.Fatalf("ContextPanel.SpeedStats = %+v, want preserved hub stats", model.ContextPanel.SpeedStats)
	}

	// Rewind clears HubSpeedStats.
	model, _ = model.handleRewindExecuted(rewindExecutedMsg{
		result: wire.RewindExecuteResult{IsHead: true},
	})
	if model.HubSpeedStats != nil {
		t.Fatalf("expected HubSpeedStats=nil after rewind, got %+v", model.HubSpeedStats)
	}
}
