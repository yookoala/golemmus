package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

func TestClassifyTurnPhaseExhaustive(t *testing.T) {
	defaults := DefaultStallPolicies()
	phases := AllTurnPhases()
	if len(phases) != 18 {
		t.Fatalf("AllTurnPhases() count = %d, want 18", len(phases))
	}
	seen := make(map[TurnPhase]bool, len(phases))
	for _, phase := range phases {
		if seen[phase] {
			t.Fatalf("duplicate TurnPhase %q in AllTurnPhases()", phase)
		}
		seen[phase] = true
		class := ClassifyTurnPhase(phase)
		policy, ok := defaults[class]
		if !ok {
			t.Fatalf("TurnPhase %q mapped to class %q with no default policy", phase, class)
		}
		if policy.Action == "" {
			t.Fatalf("class %q has empty StallAction", class)
		}
	}

	// Spot-check key classifications.
	if got := ClassifyTurnPhase(TurnPhaseEvaluatingContext); got != StallClassPrefill {
		t.Fatalf("EvaluatingContext = %q, want prefill", got)
	}
	if got := ClassifyTurnPhase(TurnPhaseStreamingText); got != StallClassStreaming {
		t.Fatalf("StreamingText = %q, want streaming", got)
	}
	if got := ClassifyTurnPhase(TurnPhaseExecutingTool); got != StallClassTool {
		t.Fatalf("ExecutingTool = %q, want tool", got)
	}
	if got := ClassifyTurnPhase(TurnPhaseWaitingForSubagent); got != StallClassWaitingChild {
		t.Fatalf("WaitingForSubagent = %q, want waiting_child", got)
	}
	if got := ClassifyTurnPhase(TurnPhaseCompleted); got != StallClassTerminal {
		t.Fatalf("Completed = %q, want terminal", got)
	}
	if got := DefaultSubagentWatchdogOptions().StallTerminateAfter; got != 0 {
		t.Fatalf("DefaultSubagentWatchdogOptions().StallTerminateAfter = %s, want 0", got)
	}
}

func TestToolStallActionValidationAndFailSafeParsing(t *testing.T) {
	if !ToolStallActionWait.Valid() || !ToolStallActionTerminate.Valid() {
		t.Fatal("wait and terminate must be valid")
	}
	if ToolStallAction("").Valid() || ToolStallAction("kill").Valid() {
		t.Fatal("unknown actions must be invalid")
	}

	// Valid wait with next_check_seconds clamped to [30s, 6m].
	v := parseToolStallVerdict(`{"action":"wait","reason":"go test compiling","next_check_seconds":10}`, 6*time.Minute)
	if v.Action != ToolStallActionWait || v.Reason != "go test compiling" || v.NextCheck != 30*time.Second {
		t.Fatalf("wait clamp low = %+v", v)
	}
	vHigh := parseToolStallVerdict("```json\n{\"action\":\"wait\",\"reason\":\"still building\",\"next_check_seconds\":9999}\n```", 6*time.Minute)
	if vHigh.Action != ToolStallActionWait || vHigh.NextCheck != 6*time.Minute {
		t.Fatalf("wait clamp high = %+v", vHigh)
	}

	// Valid terminate.
	vTerm := parseToolStallVerdict(`{"action":"terminate","reason":"blocked on [y/N] prompt"}`, 6*time.Minute)
	if vTerm.Action != ToolStallActionTerminate || vTerm.Reason != "blocked on [y/N] prompt" {
		t.Fatalf("terminate verdict = %+v", vTerm)
	}

	// Malformed / unknown / empty all fail-safe to wait.
	for _, bad := range []string{"", "not json", `{"action":"kill"}`, `{"action":123}`} {
		got := parseToolStallVerdict(bad, 6*time.Minute)
		if got.Action != ToolStallActionWait {
			t.Fatalf("parseToolStallVerdict(%q) = %+v, want fail-safe wait", bad, got)
		}
	}
}

func TestDefaultSubagentWatchdogDoesNotKillQuietToolOrSlowPrefill(t *testing.T) {
	parent := NewAgent(WithSubagentWatchdogOptions(SubagentWatchdogOptions{
		MaxDepth:            2,
		StallWarningAfter:   30 * time.Millisecond,
		StallTerminateAfter: 0, // new default
	}))

	for _, phase := range []TurnPhase{TurnPhaseEvaluatingContext, TurnPhaseExecutingTool} {
		t.Run(string(phase), func(t *testing.T) {
			rec := &subagentRecord{
				id:             "sub-" + string(phase),
				status:         SubagentStatusRunning,
				phase:          phase,
				lastActivityAt: time.Now().Add(-5 * time.Second),
				done:           make(chan struct{}),
			}
			doneWatch := make(chan struct{})
			go func() {
				defer close(doneWatch)
				parent.subagents.watchSubagent(rec, rec.done)
			}()
			time.Sleep(80 * time.Millisecond)
			parent.subagents.mu.RLock()
			status := rec.status
			parent.subagents.mu.RUnlock()
			close(rec.done)
			<-doneWatch
			if status != SubagentStatusRunning {
				t.Fatalf("phase %q was killed by default watchdog: status=%q", phase, status)
			}
		})
	}
}

func TestMidStreamSilenceCancelsHungRequestNotPrefill(t *testing.T) {
	t.Run("slow_prefill_not_canceled", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Prefill delay > streaming timeout (140ms > 60ms): must NOT be canceled!
			select {
			case <-time.After(140 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"prefill ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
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
					WarnAfter:  30 * time.Millisecond,
					CheckAfter: 60 * time.Millisecond,
					Action:     StallActionCancelRequest,
				},
			}),
		)
		outcome := ag.runner.RunTurnWithOutcome(&Request{Kind: RequestKindUser, TurnID: "t-prefill", Content: "hi"})
		if outcome.Status != "success" || !strings.Contains(outcome.FinalOutput, "prefill ok") {
			t.Fatalf("slow prefill should succeed, got %+v", outcome)
		}
	})

	t.Run("mid_stream_freeze_cancels_only_hung_request", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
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
					CheckAfter: 70 * time.Millisecond,
					Action:     StallActionCancelRequest,
				},
			}),
		)
		outcome := ag.runner.RunTurnWithOutcome(&Request{Kind: RequestKindUser, TurnID: "t-freeze", Content: "hi"})
		if outcome.Status != "failure" || outcome.FailureCode != "stream_stalled" || !strings.Contains(outcome.Error, "model stream stalled") {
			t.Fatalf("mid-stream freeze outcome = %+v, want failure/stream_stalled", outcome)
		}
	})
}

type funcToolStallChecker struct {
	fn func(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error)
}

func (f funcToolStallChecker) Check(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error) {
	return f.fn(ctx, req)
}

func TestBashManagerToolStallChecker(t *testing.T) {
	newTestBashAgent := func(checker ToolStallChecker, checkAfter time.Duration) *Agent {
		return NewAgent(
			WithToolStallChecker(checker),
			WithStallPolicies(map[StallClass]StallPolicy{
				StallClassTool: {
					WarnAfter:        checkAfter,
					CheckAfter:       checkAfter,
					MaxCheckInterval: 500 * time.Millisecond,
					Action:           StallActionCheckTool,
				},
			}),
		)
	}

	t.Run("wait_verdict_keeps_running_and_succeeds", func(t *testing.T) {
		var checks atomic.Int32
		ag := newTestBashAgent(funcToolStallChecker{
			fn: func(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error) {
				checks.Add(1)
				return ToolStallVerdict{Action: ToolStallActionWait, Reason: "still working"}, nil
			},
		}, 50*time.Millisecond)
		defer ag.bashJobs.Close()

		res, err := ag.bashJobs.Start(context.Background(), "call-wait", "sleep 0.18 && echo done-ok", "wait test", false, "")
		if err != nil {
			t.Fatalf("Start unexpected err: %v", err)
		}
		sr, ok := res.(tool.SuccessResponse)
		if !ok || !strings.Contains(sr.Stdout, "done-ok") {
			t.Fatalf("res = %#v, want SuccessResponse containing done-ok", res)
		}
		if checks.Load() < 1 {
			t.Fatalf("expected at least 1 stall check, got %d", checks.Load())
		}
	})

	t.Run("terminate_verdict_kills_only_bash_and_returns_recoverable_error", func(t *testing.T) {
		ag := newTestBashAgent(funcToolStallChecker{
			fn: func(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error) {
				return ToolStallVerdict{Action: ToolStallActionTerminate, Reason: "blocked on [y/N] prompt"}, nil
			},
		}, 50*time.Millisecond)
		defer ag.bashJobs.Close()

		_, err := ag.bashJobs.Start(context.Background(), "call-term", "echo 'Continue? [y/N]' && sleep 10", "stuck prompt", false, "")
		var errResp tool.ErrorResponse
		if !errors.As(err, &errResp) {
			t.Fatalf("err = %T (%v), want tool.ErrorResponse", err, err)
		}
		if !strings.Contains(errResp.Message, "bash command terminated as stalled: blocked on [y/N] prompt") {
			t.Fatalf("ErrorResponse.Message = %q", errResp.Message)
		}
		if !strings.Contains(errResp.Stdout, "Continue? [y/N]") {
			t.Fatalf("ErrorResponse.Stdout = %q, want partial output", errResp.Stdout)
		}
	})

	t.Run("race_discard_when_command_finishes_while_checker_in_flight", func(t *testing.T) {
		checkerStarted := make(chan struct{}, 1)
		checkerCanceled := make(chan struct{}, 1)
		ag := newTestBashAgent(funcToolStallChecker{
			fn: func(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error) {
				select {
				case checkerStarted <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case checkerCanceled <- struct{}{}:
				default:
				}
				return ToolStallVerdict{Action: ToolStallActionTerminate, Reason: "late verdict"}, nil
			},
		}, 40*time.Millisecond)
		defer ag.bashJobs.Close()

		res, err := ag.bashJobs.Start(context.Background(), "call-race", "sleep 0.2 && echo finished-first", "race test", false, "")
		if err != nil {
			t.Fatalf("command should succeed when finishing during check, got err: %v", err)
		}
		sr, ok := res.(tool.SuccessResponse)
		if !ok || !strings.Contains(sr.Stdout, "finished-first") {
			t.Fatalf("res = %#v, want finished-first", res)
		}
		select {
		case <-checkerStarted:
			select {
			case <-checkerCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight checker context was not canceled on completion")
			}
		default:
		}
	})

	t.Run("checker_error_and_malformed_verdict_fail_safe_to_wait", func(t *testing.T) {
		var calls atomic.Int32
		ag := newTestBashAgent(funcToolStallChecker{
			fn: func(ctx context.Context, req ToolStallCheckRequest) (ToolStallVerdict, error) {
				if calls.Add(1) == 1 {
					return ToolStallVerdict{Action: ToolStallActionTerminate}, errors.New("judge boom")
				}
				return ToolStallVerdict{Action: ToolStallAction("bogus")}, nil
			},
		}, 40*time.Millisecond)
		defer ag.bashJobs.Close()

		res, err := ag.bashJobs.Start(context.Background(), "call-failsafe", "sleep 0.16 && echo safe-ok", "failsafe test", false, "")
		if err != nil {
			t.Fatalf("expected fail-safe wait to allow completion, got err: %v", err)
		}
		if sr, ok := res.(tool.SuccessResponse); !ok || !strings.Contains(sr.Stdout, "safe-ok") {
			t.Fatalf("res = %#v, want safe-ok", res)
		}
	})
}

type fakeJudgeModel struct {
	response  string
	seenMsgs  []llms.MessageContent
}

func (f *fakeJudgeModel) GenerateContent(_ context.Context, messages []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	f.seenMsgs = append([]llms.MessageContent(nil), messages...)
	return &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: f.response}},
	}, nil
}

func (f *fakeJudgeModel) Call(context.Context, string, ...llms.CallOption) (string, error) {
	return "", nil
}

func TestLLMToolStallCheckerStatelessAndBounded(t *testing.T) {
	fake := &fakeJudgeModel{response: `{"action":"wait","reason":"building packages","next_check_seconds":120}`}
	checker := NewLLMToolStallChecker(func(context.Context) (llms.Model, error) { return fake, nil }, 6*time.Minute)

	verdict, err := checker.Check(context.Background(), ToolStallCheckRequest{
		ToolName:        "bash",
		Command:         "go test ./...",
		Description:     "Run tests",
		Elapsed:         2 * time.Minute,
		IdleSinceOutput: 90 * time.Second,
		StdoutTail:      strings.Repeat("line\n", 200),
		StderrTail:      "",
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if verdict.Action != ToolStallActionWait || verdict.NextCheck != 2*time.Minute {
		t.Fatalf("verdict = %+v", verdict)
	}
	if len(fake.seenMsgs) != 2 {
		t.Fatalf("stateless judge sent %d messages, want 2 (system + user)", len(fake.seenMsgs))
	}
}
