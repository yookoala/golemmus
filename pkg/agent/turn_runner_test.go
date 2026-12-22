package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
)

type interceptEventPublisher struct {
	EventPublisher
	mu     sync.Mutex
	events []*Event
	onEmit func(*Event)
}

func (p *interceptEventPublisher) Emit(event *Event) {
	p.mu.Lock()
	if event != nil {
		copied := *event
		p.events = append(p.events, &copied)
	}
	cb := p.onEmit
	p.mu.Unlock()
	if cb != nil && event != nil {
		cb(event)
	}
	p.EventPublisher.Emit(event)
}

func (p *interceptEventPublisher) snapshot() []*Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Event, len(p.events))
	copy(out, p.events)
	return out
}

func messageText(m session.Message) string {
	var b strings.Builder
	for _, p := range m.Parts {
		if tp, ok := p.(session.TextPart); ok {
			b.WriteString(tp.Text)
		}
	}
	return b.String()
}

func TestTurnRunnerStreamingCancelReturnsCanceledAndPreservesPreCancelPartial(t *testing.T) {
	t.Run("blocked_stream", func(t *testing.T) {
		serverCanceled := make(chan struct{})
		serverRelease := make(chan struct{})
		defer close(serverRelease)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello \"}}]}\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				close(serverCanceled)
			case <-serverRelease:
			}
		}))
		defer server.Close()

		ag := NewAgent(
			WithAppConfig(&config.Config{
				DefaultProvider: "mock",
				Providers: map[string]provider.ProviderConfig{
					"mock": {Type: "openai", BaseURL: server.URL, Model: "test-model"},
				},
			}),
			WithUnfinishedToken("[UNFINISHED]"),
		)

		var terminateOnce sync.Once
		var cancelAt time.Time
		var cancelMu sync.Mutex
		interceptor := &interceptEventPublisher{
			EventPublisher: ag.events,
			onEmit: func(ev *Event) {
				if ev.Phase == TurnPhaseStreamingText {
					terminateOnce.Do(func() {
						go func() {
							time.Sleep(20 * time.Millisecond)
							cancelMu.Lock()
							cancelAt = time.Now()
							cancelMu.Unlock()
							ag.Terminate()
						}()
					})
				}
			},
		}
		ag.runner.SetEvents(interceptor)

		outcome := ag.runner.RunTurnWithOutcome(&Request{Kind: RequestKindUser, TurnID: "t-cancel-blocked", Content: "hi"})

		cancelMu.Lock()
		elapsed := time.Since(cancelAt)
		cancelMu.Unlock()
		if elapsed > 500*time.Millisecond {
			t.Fatalf("RunTurnWithOutcome took %s after Terminate(), want < 500ms", elapsed)
		}
		if outcome.Status != "failure" || outcome.FailureCode != "canceled" || outcome.Phase != TurnPhaseCanceled {
			t.Fatalf("outcome = %+v, want failure/canceled/TurnPhaseCanceled", outcome)
		}
		select {
		case <-serverCanceled:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("upstream SSE stream was not aborted promptly on Terminate()")
		}

		history, _, _ := ag.sess.Snapshot()
		if len(history) == 0 {
			t.Fatal("expected assistant partial message in session history")
		}
		last := history[len(history)-1]
		if last.Role != session.RoleAssistant {
			t.Fatalf("last history role = %q, want assistant", last.Role)
		}
		gotText := messageText(last)
		if gotText != "hello [UNFINISHED]" {
			t.Fatalf("saved partial assistant text = %q, want %q", gotText, "hello [UNFINISHED]")
		}

		var streamed []string
		for _, ev := range interceptor.snapshot() {
			if ev.Phase == TurnPhaseStreamingText {
				streamed = append(streamed, ev.Content)
			}
			if ev.End && ev.Phase != TurnPhaseCanceled {
				t.Fatalf("terminal event phase = %q, want %q", ev.Phase, TurnPhaseCanceled)
			}
		}
		if len(streamed) != 1 || streamed[0] != "hello " {
			t.Fatalf("streamed text events = %q, want [\"hello \"]", streamed)
		}
	})

	t.Run("buffered_burst_stops_post_cancel_deltas", func(t *testing.T) {
		var burst strings.Builder
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&burst, "data: {\"choices\":[{\"delta\":{\"content\":\"part-%d \"}}]}\n\n", i)
		}
		burst.WriteString("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		burst.WriteString("data: [DONE]\n\n")
		payload := burst.String()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, payload)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}))
		defer server.Close()

		ag := NewAgent(
			WithAppConfig(&config.Config{
				DefaultProvider: "mock",
				Providers: map[string]provider.ProviderConfig{
					"mock": {Type: "openai", BaseURL: server.URL, Model: "test-model"},
				},
			}),
			WithUnfinishedToken("[UNFINISHED]"),
		)

		var terminateOnce sync.Once
		interceptor := &interceptEventPublisher{
			EventPublisher: ag.events,
			onEmit: func(ev *Event) {
				if ev.Phase == TurnPhaseStreamingText {
					terminateOnce.Do(func() {
						ag.Terminate()
					})
				}
			},
		}
		ag.runner.SetEvents(interceptor)

		outcome := ag.runner.RunTurnWithOutcome(&Request{Kind: RequestKindUser, TurnID: "t-cancel-burst", Content: "hi"})
		if outcome.Status != "failure" || outcome.FailureCode != "canceled" || outcome.Phase != TurnPhaseCanceled {
			t.Fatalf("outcome = %+v, want failure/canceled/TurnPhaseCanceled", outcome)
		}

		var streamed []string
		for _, ev := range interceptor.snapshot() {
			if ev.Phase == TurnPhaseStreamingText {
				streamed = append(streamed, ev.Content)
			}
		}
		if len(streamed) != 1 || streamed[0] != "part-0 " {
			t.Fatalf("streamed text events = %q, want only [\"part-0 \"]", streamed)
		}

		history, _, _ := ag.sess.Snapshot()
		last := history[len(history)-1]
		if last.Role != session.RoleAssistant || messageText(last) != "part-0 [UNFINISHED]" {
			t.Fatalf("saved partial = (%q, %q), want (assistant, %q)", last.Role, messageText(last), "part-0 [UNFINISHED]")
		}
	})
}

func TestTurnRunnerStreamStallWatchdogStillClassifiesAsStreamStalled(t *testing.T) {
	serverCanceled := make(chan struct{})
	serverRelease := make(chan struct{})
	defer close(serverRelease)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			close(serverCanceled)
		case <-serverRelease:
		}
	}))
	defer server.Close()

	ag := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "mock",
			Providers: map[string]provider.ProviderConfig{
				"mock": {Type: "openai", BaseURL: server.URL, Model: "test-model"},
			},
		}),
		WithStallPolicies(map[StallClass]StallPolicy{
			StallClassStreaming: {
				WarnAfter:  20 * time.Millisecond,
				CheckAfter: 60 * time.Millisecond,
				Action:     StallActionCancelRequest,
			},
		}),
	)

	outcome := ag.runner.RunTurnWithOutcome(&Request{Kind: RequestKindUser, TurnID: "t-stall", Content: "hi"})
	if outcome.Status != "failure" || outcome.FailureCode != "stream_stalled" || outcome.Phase != TurnPhaseFailed {
		t.Fatalf("outcome = %+v, want failure/stream_stalled/TurnPhaseFailed", outcome)
	}
	if !strings.Contains(outcome.Error, "model stream stalled") {
		t.Fatalf("outcome.Error = %q, want to contain \"model stream stalled\"", outcome.Error)
	}
	select {
	case <-serverCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("upstream SSE stream was not aborted promptly when stream-stall watchdog fired")
	}
}
