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

	// Finish foreground subagent generation -> footer bar shows persistent avg.
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "fg-1", GenerationID: "fg-gen-1", SubagentID: fgSub, ParentActorID: primaryID,
		Phase: agent.TurnPhaseCompleted, OccurredAt: now, End: true,
	}})
	model = updated.(BasicStateModel)

	wideFooter := ansi.Strip(model.footerBarView(110))
	if !strings.Contains(wideFooter, "50.0 tok/s avg") {
		t.Fatalf("wide footer missing tok/s avg: %q", wideFooter)
	}
	narrowFooter := ansi.Strip(model.footerBarView(60))
	if !strings.Contains(narrowFooter, "50.0 t/s") {
		t.Fatalf("narrow footer missing compact t/s: %q", narrowFooter)
	}

	// Rewind resets RateTracker.
	model, _ = model.handleRewindExecuted(rewindExecutedMsg{
		result: wire.RewindExecuteResult{IsHead: true},
	})
	if _, ok := model.RateTracker.AvgTPS(); ok {
		t.Fatal("RateTracker was not reset after rewind")
	}
}
