package tui

import (
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// TokenRateTracker tracks active streaming token generation throughput (tok/s)
// for a conversation as a local fallback for non-hub/in-process sessions.
// Hub-connected sessions prefer hub-computed agent.SpeedStats.
type TokenRateTracker struct {
	agent.TokenRateTracker
}

// Summary builds a snapshot suitable for rendering inside ContextPanelCompModel.
func (t *TokenRateTracker) Summary() component.ContextSpeedStats {
	if t == nil {
		return component.ContextSpeedStats{}
	}
	return contextSpeedStatsFromAgent(t.Snapshot(time.Time{}))
}

func contextSpeedStatsFromAgent(s agent.SpeedStats) component.ContextSpeedStats {
	return component.ContextSpeedStats{
		LastTPS:          s.LastTPS,
		AvgTPS:           s.AvgTPS,
		Generations:      s.Generations,
		StreamingSeconds: s.StreamingSeconds,
	}
}

func isTokenRateFinishEvent(ev *agent.Event) bool {
	return agent.IsTokenRateFinishEvent(ev)
}
