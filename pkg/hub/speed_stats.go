package hub

import (
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
)

func isStreamingTokenEvent(event *agent.Event) bool {
	if event == nil || event.Content == "" {
		return false
	}
	switch event.Phase {
	case agent.TurnPhaseStreamingText,
		agent.TurnPhaseStreamingReasoning,
		agent.TurnPhaseStreamingToolCall:
		return true
	default:
		return false
	}
}

// recordSpeedStats updates hub-owned token rate trackers using strictly the
// hub's own event/wall clock and returns a wire-safe SpeedStats snapshot for
// turn/pause events (nil for other event kinds).
func (rt *Runtime) recordSpeedStats(event *agent.Event) *agent.SpeedStats {
	if rt == nil || event == nil {
		return nil
	}
	eventTime := event.OccurredAt
	if eventTime.IsZero() {
		eventTime = time.Now()
	}

	rt.rateMu.Lock()
	defer rt.rateMu.Unlock()

	switch event.Kind {
	case agent.EventKindPause:
		if event.PauseStatus == nil || event.PauseStatus.State != agent.PauseStatePaused {
			return nil
		}
		if event.SubagentID == "" {
			rt.mainRate.FinishGeneration(eventTime)
			for _, sub := range rt.subagentRates {
				if sub != nil {
					sub.FinishGeneration(eventTime)
				}
			}
			snap := rt.mainRate.Snapshot(eventTime)
			return &snap
		}
		if sub := rt.subagentRates[event.SubagentID]; sub != nil {
			sub.FinishGeneration(eventTime)
			snap := sub.Snapshot(eventTime)
			return &snap
		}
		snap := agent.SpeedStats{}
		return &snap

	case agent.EventKindSubagent:
		if event.Subagent == nil || event.Subagent.SubagentID == "" {
			return nil
		}
		subID := event.Subagent.SubagentID
		if rt.subagentBg == nil {
			rt.subagentBg = make(map[string]bool)
		}
		prevBg := rt.subagentBg[subID]
		rt.subagentBg[subID] = event.Subagent.Background
		if !prevBg && event.Subagent.Background && strings.HasPrefix(rt.mainRate.ActiveGenID(), "sub:"+subID+":") {
			rt.mainRate.FinishGeneration(eventTime)
		}
		return nil

	case "", agent.EventKindTurn:
		if event.SubagentID == "" {
			if isStreamingTokenEvent(event) {
				rt.mainRate.RecordChunk(event.GenerationID, event.Content, eventTime)
			} else if agent.IsTokenRateFinishEvent(event) {
				rt.mainRate.FinishGeneration(eventTime)
			}
			snap := rt.mainRate.Snapshot(eventTime)
			return &snap
		}
		subID := event.SubagentID
		if rt.subagentRates == nil {
			rt.subagentRates = make(map[string]*agent.TokenRateTracker)
		}
		sub := rt.subagentRates[subID]
		if sub == nil {
			sub = &agent.TokenRateTracker{}
			rt.subagentRates[subID] = sub
		}
		isBg := rt.subagentBg[subID]
		if isStreamingTokenEvent(event) {
			sub.RecordChunk(event.GenerationID, event.Content, eventTime)
			if !isBg {
				rt.mainRate.RecordChunk("sub:"+subID+":"+event.GenerationID, event.Content, eventTime)
			}
		} else if agent.IsTokenRateFinishEvent(event) {
			sub.FinishGeneration(eventTime)
			if !isBg {
				rt.mainRate.FinishGeneration(eventTime)
			}
		}
		snap := sub.Snapshot(eventTime)
		return &snap

	default:
		return nil
	}
}

// SpeedStats returns a snapshot of the runtime's hub-owned main token speed
// statistics evaluated on the hub's own clock.
func (rt *Runtime) SpeedStats() agent.SpeedStats {
	if rt == nil {
		return agent.SpeedStats{}
	}
	rt.rateMu.Lock()
	defer rt.rateMu.Unlock()
	return rt.mainRate.Snapshot(time.Now())
}

// speedStatsPtr returns a wire-safe pointer to the runtime's current
// SpeedStats, or nil when no speed stats have been recorded yet.
func (rt *Runtime) speedStatsPtr() *agent.SpeedStats {
	snap := rt.SpeedStats()
	if snap.IsZero() {
		return nil
	}
	return &snap
}

// resetSpeedStats clears all hub-owned token rate tracking state for this
// runtime (used on rewind and cold restore).
func (rt *Runtime) resetSpeedStats() {
	if rt == nil {
		return
	}
	rt.rateMu.Lock()
	defer rt.rateMu.Unlock()
	rt.mainRate.Reset()
	rt.subagentRates = nil
	rt.subagentBg = nil
}
