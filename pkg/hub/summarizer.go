package hub

import (
	"log/slog"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// DefaultTitleSummarizeTimeout bounds one hub-side title summarization: a
// provider that hangs must not hold the runtime's title open forever.
const DefaultTitleSummarizeTimeout = 30 * time.Second

// titleSummarizerFor builds the hub-side session title summarizer from the
// daemon configuration's default provider, exactly like the client used to
// build its own. A config without a usable default provider has no hub-side
// summarizer (nil), which leaves titles exactly where they are.
func titleSummarizerFor(cfg *config.Config) func(string) (string, error) {
	if cfg == nil || cfg.DefaultProvider == "" {
		return nil
	}
	providerConfig, ok := cfg.Providers[cfg.DefaultProvider]
	if !ok {
		return nil
	}
	return agent.NewSessionTitleSummarizer(providerConfig, providerConfig.Model)
}

// maybeSummarizeTitleLocked asks the hub-side summarizer for a title once, on
// the first save whose transcript carries a finalized turn. It records the
// attempt under the coordinator lock and runs the provider call off-lock, so
// neither the autosave path nor the lease waits on a model. A failed or timed
// attempt leaves the row title exactly as it was.
func (s *coordinator) maybeSummarizeTitleLocked(snapshot transcript.Snapshot) {
	if s.summarizer == nil || s.titleRequested || s.closed || s.paused {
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

// summarizeTitle runs one bounded summarization and stores the result through
// the coordinator's own save-and-notify path.
func (s *coordinator) summarizeTitle(prompt string) {
	timeout := s.titleTimeout
	if timeout <= 0 {
		timeout = DefaultTitleSummarizeTimeout
	}
	type outcome struct {
		title string
		err   error
	}
	attempt := make(chan outcome, 1)
	go func() {
		title, err := s.summarizer(prompt)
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
		s.SetTitle(title)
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
