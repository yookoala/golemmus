package agent

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestTokenRateTrackerSnapshotAndLifecycle(t *testing.T) {
	var tr TokenRateTracker
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	// Initial empty snapshot is zero.
	if snap := tr.Snapshot(t0); !snap.IsZero() {
		t.Fatalf("expected zero snapshot before any chunks, got %+v", snap)
	}

	// Chunk #1 at t0: warm-up guard suppresses instant spike.
	tr.RecordChunk("gen-1", "abcd", t0) // 1 token
	if snap := tr.Snapshot(t0.Add(100 * time.Millisecond)); snap.LiveTPS != 0 {
		t.Fatalf("expected LiveTPS=0 during warmup, got %+v", snap)
	}

	// Fast warm-up: >= 8 tokens (32 bytes) and >= 250ms.
	tr.RecordChunk("gen-1", strings.Repeat("x", 36), t0.Add(250*time.Millisecond)) // total 10 tokens in 250ms = 40 tok/s
	fastSnap := tr.Snapshot(t0.Add(250 * time.Millisecond))
	if math.Abs(fastSnap.LiveTPS-40.0) > 0.1 {
		t.Fatalf("fast warm-up LiveTPS = %.2f, want ~40.0", fastSnap.LiveTPS)
	}
	if fastSnap.AvgTPS != 0 || fastSnap.Generations != 0 {
		t.Fatalf("AvgTPS/Generations should wait for 500ms warmup, got %+v", fastSnap)
	}

	// After 500ms with 20 tokens (80 bytes) -> 40.0 tok/s live and avg.
	tr.RecordChunk("gen-1", strings.Repeat("x", 40), t0.Add(500*time.Millisecond))
	warmSnap := tr.Snapshot(t0.Add(500 * time.Millisecond))
	if math.Abs(warmSnap.LiveTPS-40.0) > 0.1 || math.Abs(warmSnap.AvgTPS-40.0) > 0.1 || warmSnap.Generations != 1 {
		t.Fatalf("warm snapshot = %+v, want LiveTPS~40 AvgTPS~40 Generations=1", warmSnap)
	}

	// Finish gen-1 at 1.0s with 40 total tokens (160 bytes) -> 40.0 tok/s.
	tr.RecordChunk("gen-1", strings.Repeat("y", 80), t0.Add(1*time.Second))
	tr.FinishGeneration(t0.Add(1 * time.Second))
	doneSnap := tr.Snapshot(t0.Add(1 * time.Second))
	if doneSnap.LiveTPS != 0 {
		t.Fatalf("expected LiveTPS=0 after FinishGeneration, got %+v", doneSnap)
	}
	if math.Abs(doneSnap.LastTPS-40.0) > 0.1 || math.Abs(doneSnap.AvgTPS-40.0) > 0.1 || doneSnap.Generations != 1 || math.Abs(doneSnap.StreamingSeconds-1.0) > 0.05 {
		t.Fatalf("post-finish snapshot = %+v, want LastTPS~40 AvgTPS~40 Gen=1 Sec~1.0", doneSnap)
	}

	// Idle gap of 30s does not depress average for gen-2.
	tGen2 := t0.Add(31 * time.Second)
	tr.RecordChunk("gen-2", strings.Repeat("a", 120), tGen2)
	tr.RecordChunk("gen-2", strings.Repeat("b", 120), tGen2.Add(1*time.Second))
	tr.FinishGeneration(tGen2.Add(1 * time.Second))
	snap2 := tr.Snapshot(tGen2.Add(1 * time.Second))
	if math.Abs(snap2.LastTPS-60.0) > 0.1 || math.Abs(snap2.AvgTPS-50.0) > 0.1 || snap2.Generations != 2 || math.Abs(snap2.StreamingSeconds-2.0) > 0.05 {
		t.Fatalf("gen-2 snapshot = %+v, want Last~60 Avg~50 Gen=2 Sec~2.0", snap2)
	}

	// Reset clears everything.
	tr.Reset()
	if snap := tr.Snapshot(tGen2.Add(2 * time.Second)); !snap.IsZero() {
		t.Fatalf("expected zero snapshot after Reset, got %+v", snap)
	}
}

func TestIsTokenRateFinishEvent(t *testing.T) {
	if IsTokenRateFinishEvent(nil) {
		t.Fatal("nil event should not be finish event")
	}
	if !IsTokenRateFinishEvent(&Event{End: true}) {
		t.Fatal("End=true should be finish event")
	}
	finishPhases := []TurnPhase{
		TurnPhaseExecutingTool,
		TurnPhaseCompleted,
		TurnPhaseFailed,
		TurnPhaseCanceled,
		TurnPhaseWaitingForSubagent,
	}
	for _, phase := range finishPhases {
		if !IsTokenRateFinishEvent(&Event{Phase: phase}) {
			t.Fatalf("phase %q should be finish event", phase)
		}
	}
	if IsTokenRateFinishEvent(&Event{Phase: TurnPhaseStreamingText, Content: "hi"}) {
		t.Fatal("streaming text should not be finish event")
	}
}

func TestSpeedStatsClone(t *testing.T) {
	var nilStats *SpeedStats
	if nilStats.Clone() != nil {
		t.Fatal("nil Clone should return nil")
	}
	orig := &SpeedStats{LiveTPS: 32.5, LastTPS: 30.0, AvgTPS: 31.2, Generations: 3, StreamingSeconds: 12.4}
	cp := orig.Clone()
	if cp == orig {
		t.Fatal("Clone returned same pointer")
	}
	if *cp != *orig {
		t.Fatalf("Clone mismatch: got %+v want %+v", *cp, *orig)
	}
	cp.LiveTPS = 99
	if orig.LiveTPS != 32.5 {
		t.Fatal("mutating clone affected original")
	}
}
