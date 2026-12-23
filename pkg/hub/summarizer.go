package hub

import (
	"log/slog"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// DefaultTitleSummarizeTimeout bounds one hub-side title summarization: a
// provider that hangs must not hold the runtime's title open forever.
const DefaultTitleSummarizeTimeout = 30 * time.Second

// defaultTitleRoute reports the daemon configuration's default provider route,
// the fallback for title summarization. ok is false when the configuration
// carries no usable default provider; the conversation's own model is then the
// only route left.
func defaultTitleRoute(cfg *config.Config) (*provider.ProviderConfig, string, bool) {
	if cfg == nil || cfg.DefaultProvider == "" {
		return nil, "", false
	}
	providerConfig, ok := cfg.Providers[cfg.DefaultProvider]
	if !ok || strings.TrimSpace(providerConfig.Model) == "" {
		return nil, "", false
	}
	return &providerConfig, providerConfig.Model, true
}

// titleRoute resolves the provider route for one title attempt: the
// conversation agent's active model first — the LLM that answers the session,
// exactly like the turn runner — then the daemon configuration's default
// provider as fallback. ok is false when neither route exists.
func (s *coordinator) titleRoute() (*provider.ProviderConfig, string, bool) {
	if s.agent != nil {
		if cfg, model := s.agent.ActiveProviderRoute(); cfg != nil && strings.TrimSpace(model) != "" {
			return cfg, model, true
		}
	}
	if s.defaultRoute != nil && strings.TrimSpace(s.defaultModel) != "" {
		return s.defaultRoute, s.defaultModel, true
	}
	return nil, "", false
}

// maybeSummarizeTitleLocked asks the hub-side summarizer for a title once, on
// the first save whose transcript carries a finalized turn. It records the
// attempt under the coordinator lock and runs the provider call off-lock, so
// neither the autosave path nor the lease waits on a model. A failed or timed
// attempt leaves the row title exactly as it was.
func (s *coordinator) maybeSummarizeTitleLocked(snapshot transcript.Snapshot) {
	if s.titleRequested || s.closed || s.closing || s.paused {
		return
	}
	if s.projector.runtime != nil && s.projector.runtime.IsPausedOrPausing() {
		return
	}
	if strings.TrimSpace(s.snapshot.Title) != "" {
		return
	}
	prompt := firstFinalizedPrompt(snapshot)
	if strings.TrimSpace(prompt) == "" {
		return
	}
	s.titleRequested = true
	go s.summarizeTitle(prompt)
}

// summarizeTitle resolves the summarization route (the conversation's own
// model, else the daemon default), runs one bounded summarization on it, and
// stores the result through the coordinator's own save-and-notify path.
func (s *coordinator) summarizeTitle(prompt string) {
	route, model, ok := s.titleRoute()
	if !ok {
		slog.Warn("hub title summarization skipped: no provider route", "session_id", s.sessionID)
		return
	}
	timeout := s.titleTimeout
	if timeout <= 0 {
		timeout = DefaultTitleSummarizeTimeout
	}
	type outcome struct {
		title string
		err   error
	}
	attempt := make(chan outcome, 1)
	summarize := agent.NewSessionTitleSummarizer(*route, model)
	go func() {
		title, err := summarize(prompt)
		attempt <- outcome{title: title, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-attempt:
		if result.err != nil {
			slog.Warn("hub title summarization failed", "session_id", s.sessionID, "error", result.err)
			return
		}
		title := strings.TrimSpace(result.title)
		if title == "" {
			return
		}
		s.setAutoTitle(title)
	case <-timer.C:
		slog.Warn("hub title summarization timed out", "session_id", s.sessionID, "timeout", timeout)
	}
}

// firstFinalizedPrompt reports the user prompt of the oldest turn the snapshot
// has finished (in any terminal state), or "" while no turn has finalized.
func firstFinalizedPrompt(snapshot transcript.Snapshot) string {
	for _, turn := range snapshot.Turns {
		switch turn.State {
		case transcript.StateRunning, transcript.StateStreaming:
			continue
		}
		for _, item := range snapshot.Items {
			if item.TurnID == turn.ID && item.Kind == transcript.KindUserMessage {
				return item.Text
			}
		}
	}
	return ""
}
