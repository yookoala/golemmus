package tui

import (
	"math"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

const (
	tokenRateWarmupDuration     = 500 * time.Millisecond
	tokenRateFastWarmupDuration = 250 * time.Millisecond
	tokenRateFastWarmupTokens   = 8.0
	tokenRateMinGenDuration     = 100 * time.Millisecond
	tokenRateMinGenTokens       = 2.0
	tokenRateMaxFinishTail      = 500 * time.Millisecond
)

// TokenRateTracker tracks active streaming token generation throughput (tok/s)
// for a conversation while excluding prefill/TTFT wait, tool execution, and
// user idle gaps.
type TokenRateTracker struct {
	active        bool
	activeGenID   string
	activeStart   time.Time
	activeLast    time.Time
	activeBytes   int
	lastTPS       float64
	hasLast       bool
	totalTokens   float64
	totalDuration time.Duration
	generations   int
}

// RecordChunk records one non-empty streamed token chunk for genID at timestamp at.
func (t *TokenRateTracker) RecordChunk(genID, content string, at time.Time) {
	if t == nil || content == "" {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	if t.active && genID != "" && t.activeGenID != "" && genID != t.activeGenID {
		t.FinishGeneration(t.activeLast)
	}
	if !t.active {
		t.active = true
		t.activeGenID = genID
		t.activeStart = at
		t.activeLast = at
		t.activeBytes = 0
	} else if at.After(t.activeLast) {
		t.activeLast = at
	}
	if t.activeGenID == "" && genID != "" {
		t.activeGenID = genID
	}
	t.activeBytes += len(content)
}

// FinishGeneration closes the active streaming window (if any) and folds its
// duration and estimated tokens into the conversation totals.
func (t *TokenRateTracker) FinishGeneration(at time.Time) {
	if t == nil || !t.active {
		return
	}
	end := t.activeLast
	if !at.IsZero() && at.After(end) && at.Sub(end) <= tokenRateMaxFinishTail {
		end = at
	}
	elapsed := end.Sub(t.activeStart)
	tokens := float64(t.activeBytes) / 4.0
	if elapsed >= tokenRateMinGenDuration && tokens >= tokenRateMinGenTokens {
		sec := elapsed.Seconds()
		if sec > 0 {
			rate := tokens / sec
			if !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate > 0 {
				t.lastTPS = rate
				t.hasLast = true
				t.totalTokens += tokens
				t.totalDuration += elapsed
				t.generations++
			}
		}
	}
	t.active = false
	t.activeGenID = ""
	t.activeStart = time.Time{}
	t.activeLast = time.Time{}
	t.activeBytes = 0
}

// LiveTPS returns the active generation's streaming speed once the warm-up
// guard is satisfied (elapsed >= 500ms, or >= 8 tokens and elapsed >= 250ms).
func (t *TokenRateTracker) LiveTPS(now time.Time) (float64, bool) {
	if t == nil || !t.active || t.activeBytes <= 0 {
		return 0, false
	}
	end := t.activeLast
	if !now.IsZero() && now.After(end) {
		end = now
	}
	elapsed := end.Sub(t.activeStart)
	tokens := float64(t.activeBytes) / 4.0
	warmed := elapsed >= tokenRateWarmupDuration || (tokens >= tokenRateFastWarmupTokens && elapsed >= tokenRateFastWarmupDuration)
	if !warmed {
		return 0, false
	}
	sec := elapsed.Seconds()
	if sec <= 0 {
		return 0, false
	}
	rate := tokens / sec
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return 0, false
	}
	return rate, true
}

// LastTPS returns the frozen speed of the most recently completed generation.
func (t *TokenRateTracker) LastTPS() (float64, bool) {
	if t == nil || !t.hasLast || t.lastTPS <= 0 || math.IsNaN(t.lastTPS) || math.IsInf(t.lastTPS, 0) {
		return 0, false
	}
	return t.lastTPS, true
}

// AvgTPS returns the conversation-wide average tokens/sec across all completed
// generations (plus the active generation once warmed up >= 500ms).
func (t *TokenRateTracker) AvgTPS() (float64, bool) {
	if t == nil {
		return 0, false
	}
	totalTok := t.totalTokens
	totalDur := t.totalDuration
	if t.active && t.activeBytes > 0 {
		if activeElapsed := t.activeLast.Sub(t.activeStart); activeElapsed >= tokenRateWarmupDuration {
			totalTok += float64(t.activeBytes) / 4.0
			totalDur += activeElapsed
		}
	}
	sec := totalDur.Seconds()
	if sec <= 0 || totalTok <= 0 {
		return 0, false
	}
	rate := totalTok / sec
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return 0, false
	}
	return rate, true
}

// Summary builds a snapshot suitable for rendering inside ContextPanelCompModel.
func (t *TokenRateTracker) Summary() component.ContextSpeedStats {
	if t == nil {
		return component.ContextSpeedStats{}
	}
	last, _ := t.LastTPS()
	avg, _ := t.AvgTPS()
	gens := t.generations
	dur := t.totalDuration
	if t.active && t.activeBytes > 0 {
		if activeElapsed := t.activeLast.Sub(t.activeStart); activeElapsed >= tokenRateWarmupDuration {
			gens++
			dur += activeElapsed
		}
	}
	return component.ContextSpeedStats{
		LastTPS:          last,
		AvgTPS:           avg,
		Generations:      gens,
		StreamingSeconds: dur.Seconds(),
	}
}

// Reset clears all tracked active and cumulative streaming speed state.
func (t *TokenRateTracker) Reset() {
	if t == nil {
		return
	}
	*t = TokenRateTracker{}
}

func isTokenRateFinishEvent(ev *agent.Event) bool {
	if ev == nil {
		return false
	}
	if ev.End {
		return true
	}
	switch ev.Phase {
	case agent.TurnPhaseExecutingTool,
		agent.TurnPhaseCompleted,
		agent.TurnPhaseFailed,
		agent.TurnPhaseCanceled,
		agent.TurnPhaseWaitingForSubagent:
		return true
	default:
		return false
	}
}
