package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sasha "github.com/sashabaranov/go-openai"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
	"gopkg.in/yaml.v3"
)

func TestOpenAICompactionRequestIsToolFreeAndTokenBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload sasha.ChatCompletionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if payload.MaxCompletionTokens != compactionSummaryTokenLimit {
			t.Errorf("max completion tokens = %d, want %d", payload.MaxCompletionTokens, compactionSummaryTokenLimit)
		}
		if len(payload.Tools) != 0 {
			t.Errorf("compaction request contains tools: %+v", payload.Tools)
		}
		if len(payload.Messages) != 2 || payload.Messages[0].Role != sasha.ChatMessageRoleSystem || payload.Messages[1].Role != sasha.ChatMessageRoleUser {
			t.Errorf("compaction messages = %+v", payload.Messages)
		}
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"choices":[{"message":{"role":"assistant","content":"summary"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	generator := openAICompactionGenerator{model: provider.NewCustomOpenAILLM("dummy", server.URL, "test")}
	summary, err := generator.Generate(context.Background(), "private compaction system", "source transcript")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "summary" {
		t.Fatalf("summary = %q", summary)
	}
}

func TestTurnRunnerExtractsOnlyFinalOutputAndDetectsInfiniteLoopAndContextDepletion(t *testing.T) {
	t.Run("final output excludes reasoning and intermediate tool generation", func(t *testing.T) {
		var requests atomic.Int32
		outcome, _, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) == 1 {
				writeTestCompletion(writer, map[string]any{
					"content":           "intermediate assistant text",
					"reasoning_content": "private thinking",
					"tool_calls":        []any{testCall("call-1", "read", `{"filename":"a"}`)},
				}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "final assistant text"}, "stop")
		}, &recordingReadTool{}, 0, nil)
		if outcome.Status != "success" || outcome.FinalOutput != "final assistant text" || outcome.Phase != TurnPhaseCompleted {
			t.Fatalf("outcome = %+v; want only final assistant text", outcome)
		}
	})

	t.Run("three identical calls stop before executing the third", func(t *testing.T) {
		var requests atomic.Int32
		stub := &recordingReadTool{}
		outcome, events, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, _ *http.Request) {
			id := fmt.Sprintf("call-%d", requests.Add(1))
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall(id, "read", `{"filename":"same"}`)}}, "tool_calls")
		}, stub, 0, nil)
		assertInfiniteLoopOutcome(t, outcome, events)
		if requests.Load() != 3 || len(stub.inputs) != 2 {
			t.Fatalf("requests=%d, executed tool calls=%d; want third repeated generation blocked", requests.Load(), len(stub.inputs))
		}
	})

	t.Run("subagent_inspect repeats are exempt", func(t *testing.T) {
		var requests atomic.Int32
		stub := outcomeTestTool{name: "subagent_inspect"}
		outcome, _, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) <= 3 {
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall(fmt.Sprintf("call-%d", requests.Load()), stub.name, `{"subagent_id":"child"}`)}}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "inspected"}, "stop")
		}, stub, 0, nil)
		if outcome.Status != "success" || outcome.FinalOutput != "inspected" || requests.Load() != 4 {
			t.Fatalf("outcome = %+v, requests = %d; subagent_inspect repeats should be allowed", outcome, requests.Load())
		}
	})

	t.Run("bash_inspect repeats are exempt", func(t *testing.T) {
		var requests atomic.Int32
		stub := outcomeTestTool{name: "bash_inspect"}
		outcome, _, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) <= 3 {
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall(fmt.Sprintf("call-%d", requests.Load()), stub.name, `{"job_id":"job-1"}`)}}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "inspected bash"}, "stop")
		}, stub, 0, nil)
		if outcome.Status != "success" || outcome.FinalOutput != "inspected bash" || requests.Load() != 4 {
			t.Fatalf("outcome = %+v, requests = %d; bash_inspect repeats should be allowed", outcome, requests.Load())
		}
	})

	t.Run("maximum tool generations stops the next generation", func(t *testing.T) {
		var requests atomic.Int32
		stub := &recordingReadTool{}
		outcome, events, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, _ *http.Request) {
			index := requests.Add(1)
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall(fmt.Sprintf("call-%d", index), "read", fmt.Sprintf(`{"filename":"file-%d"}`, index))}}, "tool_calls")
		}, stub, 2, nil)
		assertInfiniteLoopOutcome(t, outcome, events)
		if requests.Load() != 3 || len(stub.inputs) != 2 {
			t.Fatalf("requests=%d, executed tool calls=%d; want third tool generation blocked", requests.Load(), len(stub.inputs))
		}
	})

	t.Run("stop reason and context errors report depletion", func(t *testing.T) {
		tests := []struct {
			name    string
			handler http.HandlerFunc
		}{
			{name: "length", handler: func(writer http.ResponseWriter, _ *http.Request) {
				writeTestCompletion(writer, map[string]any{"content": "partial"}, "length")
			}},
		}
		for _, message := range []string{"context_length_exceeded", "maximum context length", "context window", "prompt is too long"} {
			message := message
			tests = append(tests, struct {
				name    string
				handler http.HandlerFunc
			}{name: message, handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(writer, `{"error":{"message":%q,"type":"invalid_request_error"}}`, message)
			}})
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				outcome, _, _ := runTurnWithOutcomeTest(t, test.handler, &recordingReadTool{}, 0, nil)
				if outcome.Status != "failure" || outcome.FailureCode != "context_window_deplete" || outcome.Phase != TurnPhaseFailed {
					t.Fatalf("outcome = %+v; want context-window depletion", outcome)
				}
			})
		}
	})

	t.Run("provider unavailability is preserved on generation failure", func(t *testing.T) {
		unavailable := make(chan struct{})
		monitor := outcomeTurnMonitor{phase: TurnPhaseProviderUnavailable, emitted: unavailable}
		outcome, _, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, request *http.Request) {
			<-unavailable
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(writer, `{"error":{"message":"generation failed"}}`)
		}, &recordingReadTool{}, 0, monitor)
		if outcome.Status != "failure" || outcome.FailureCode != "provider_unavailable" {
			t.Fatalf("outcome = %+v; want provider_unavailable", outcome)
		}
	})
}

type outcomeTestTool struct{ name string }

func (stub outcomeTestTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: stub.name}}
}
func (outcomeTestTool) Describe(context.Context, string) string  { return "test subagent inspection" }
func (outcomeTestTool) Use(context.Context, string) (any, error) { return "ok", nil }

type outcomeTurnMonitor struct {
	phase   TurnPhase
	emitted chan struct{}
}

func (monitor outcomeTurnMonitor) Monitor(_ context.Context, _ <-chan struct{}, _ *InferenceActivity, _ *provider.ProviderConfig, emit func(*Event)) {
	emit(&Event{Type: EventTypeOperation, Phase: monitor.phase})
	if monitor.emitted != nil {
		close(monitor.emitted)
	}
}

func runTurnWithOutcomeTest(t *testing.T, handler http.HandlerFunc, stub tool.Tool, maxToolGenerations int, monitor TurnMonitor) (TurnOutcome, []*Event, []session.Message) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := NewAgent(WithContext(ctx), WithTools(tool.NewRegistry(stub)), WithAppConfig(&config.Config{
		DefaultProvider: "test",
		Providers: map[string]provider.ProviderConfig{
			"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
		},
	}))
	if maxToolGenerations > 0 {
		a.runner.SetMaxToolGenerations(maxToolGenerations)
	}
	if monitor != nil {
		a.runner.SetMonitor(monitor)
	}
	a.InitializeHistory()
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	outcome := a.runner.RunTurnWithOutcome(&Request{Content: "Run the requested operation", TurnID: "outcome-test"})
	var events []*Event
	for {
		select {
		case event, ok := <-eventStream:
			if !ok {
				return outcome, events, a.sess.Messages()
			}
			if event.Kind == EventKindTurn {
				events = append(events, event)
			}
		default:
			return outcome, events, a.sess.Messages()
		}
	}
}

func assertInfiniteLoopOutcome(t *testing.T, outcome TurnOutcome, events []*Event) {
	t.Helper()
	if outcome.Status != "failure" || outcome.FailureCode != "infinite_loop" || outcome.Phase != TurnPhaseFailed || outcome.Error == "" {
		t.Fatalf("outcome = %+v; want infinite-loop failure", outcome)
	}
	for _, event := range events {
		if event.Type == EventTypeError && event.Phase == TurnPhaseFailed {
			return
		}
	}
	t.Fatalf("events = %+v; want EventTypeError in failed phase", events)
}

func TestRunTurnAutoCompactsBeforeStartingGeneration(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		writeTestCompletion(writer, map[string]any{"content": "answer"}, "stop")
	}))
	defer server.Close()
	var appConfig config.Config
	configuration := fmt.Sprintf("default_provider: test\nproviders:\n  test:\n    type: openai\n    base_url: %s\n    api_key: dummy\n    model: test\nsession:\n  rules:\n    - match:\n        id: test\n        provider: test\n      compaction:\n        threshold: 1\n", server.URL)
	if err := yaml.Unmarshal([]byte(configuration), &appConfig); err != nil {
		t.Fatal(err)
	}
	compactor := &fixedConversationCompactor{result: session.CompactionResult{PriorContext: "prior summary", PostPromptWork: "recent summary"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := NewAgent(
		WithContext(ctx),
		WithAppConfig(&appConfig),
		WithConversationCompactor(compactor),
		WithTokenEstimator(func([]session.Message, []llms.Tool) int { return 100 }),
		WithTools(tool.NewRegistry()),
	)
	a.InitializeHistory()
	a.sess.InstallRestored([]session.Message{
		session.TextMessage(session.RoleSystem, "system"),
		session.TextMessage(session.RoleUser, "old prompt"),
		session.TextMessage(session.RoleAssistant, "old answer"),
	}, 2)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() {
		a.runner.RunTurn(&Request{Content: "new prompt", TurnID: "auto-turn"})
		close(done)
	}()
	var turnEvents []*Event
	for {
		select {
		case event := <-events:
			if event.Kind != EventKindTurn || event.TurnID != "auto-turn" {
				continue
			}
			turnEvents = append(turnEvents, event)
			if event.End {
				<-done
				goto finished
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for auto-compacted turn")
		}
	}
finished:
	if requests.Load() != 1 || len(compactor.input.BeforeLastUser) != 2 {
		t.Fatalf("generation/compaction did not run once: requests=%d input=%+v", requests.Load(), compactor.input)
	}
	compactedAt, startedAt := -1, -1
	for i, event := range turnEvents {
		if event.Phase == TurnPhaseCompacted {
			compactedAt = i
			if event.End {
				t.Fatal("automatic compaction ended the user turn")
			}
		}
		if event.Phase == TurnPhaseCompacting && event.End {
			t.Fatal("automatic compaction progress ended the user turn")
		}
		if event.GenerationState == GenerationStateStarted {
			startedAt = i
		}
	}
	if compactedAt < 0 || startedAt <= compactedAt {
		t.Fatalf("generation started before automatic compaction completed: %+v", turnEvents)
	}
}

func TestRunTurnAutoCompactsToolWorkBeforeFollowupGeneration(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("call-1", tool.NewReadFile().Info().Function.Name, `{"filename":"file.txt"}`)}}, "tool_calls")
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "done"}, "stop")
	}))
	defer server.Close()
	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(fmt.Sprintf("default_provider: test\nproviders:\n  test:\n    type: openai\n    base_url: %s\n    api_key: dummy\n    model: test\nsession:\n  rules:\n    - match:\n        id: test\n        provider: test\n      compaction:\n        threshold: 1\n", server.URL)), &appConfig); err != nil {
		t.Fatal(err)
	}
	readTool := &recordingReadTool{}
	compactor := &fixedConversationCompactor{result: session.CompactionResult{PriorContext: "prior summary", PostPromptWork: "recent summary"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := NewAgent(WithContext(ctx), WithAppConfig(&appConfig), WithConversationCompactor(compactor), WithTokenEstimator(func([]session.Message, []llms.Tool) int { return 100 }), WithTools(tool.NewRegistry(readTool)))
	a.InitializeHistory()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { a.runner.RunTurn(&Request{Content: "read the file", TurnID: "tool-auto-turn"}); close(done) }()
	var turnEvents []*Event
	for {
		select {
		case event := <-events:
			if event.Kind != EventKindTurn || event.TurnID != "tool-auto-turn" {
				continue
			}
			turnEvents = append(turnEvents, event)
			if event.End {
				<-done
				goto finished
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for follow-up generation")
		}
	}
finished:
	starts, compactions := []int{}, []int{}
	for index, event := range turnEvents {
		if event.GenerationState == GenerationStateStarted {
			starts = append(starts, index)
		}
		if event.Phase == TurnPhaseCompacted {
			compactions = append(compactions, index)
		}
	}
	if requests.Load() != 2 || len(readTool.inputs) != 1 || len(starts) != 2 || len(compactions) != 1 || compactions[0] <= starts[0] || compactions[0] >= starts[1] {
		t.Fatalf("tool work was not compacted between generations: requests=%d toolCalls=%d events=%+v", requests.Load(), len(readTool.inputs), turnEvents)
	}
	if len(compactor.input.AfterLastUser) != 2 || !hasToolParts(compactor.input.AfterLastUser[0]) || !hasToolParts(compactor.input.AfterLastUser[1]) {
		t.Fatalf("compactor did not receive the tool exchange: %+v", compactor.input.AfterLastUser)
	}
}

func TestRunTurnContinuesWhenAutoCompactionFails(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeTestCompletion(writer, map[string]any{"content": "answer"}, "stop")
	}))
	defer server.Close()
	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(fmt.Sprintf("default_provider: test\nproviders:\n  test:\n    type: openai\n    base_url: %s\n    api_key: dummy\n    model: test\nsession:\n  rules:\n    - match:\n        id: test\n        provider: test\n      compaction:\n        threshold: 1\n", server.URL)), &appConfig); err != nil {
		t.Fatal(err)
	}
	compactor := &fixedConversationCompactor{err: fmt.Errorf("summary service unavailable")}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := NewAgent(WithContext(ctx), WithAppConfig(&appConfig), WithConversationCompactor(compactor), WithTokenEstimator(func([]session.Message, []llms.Tool) int { return 100 }), WithTools(tool.NewRegistry()))
	a.InitializeHistory()
	a.sess.InstallRestored([]session.Message{
		session.TextMessage(session.RoleSystem, "system"),
		session.TextMessage(session.RoleUser, "old prompt"),
		session.TextMessage(session.RoleAssistant, "old answer"),
	}, 2)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { a.runner.RunTurn(&Request{Content: "new prompt", TurnID: "failed-auto-turn"}); close(done) }()
	var turnEvents []*Event
	for {
		select {
		case event := <-events:
			if event.Kind != EventKindTurn || event.TurnID != "failed-auto-turn" {
				continue
			}
			turnEvents = append(turnEvents, event)
			if event.End {
				<-done
				goto finished
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for turn after compaction failure")
		}
	}
finished:
	started, warning := false, false
	for _, event := range turnEvents {
		started = started || event.GenerationState == GenerationStateStarted
		warning = warning || strings.HasPrefix(event.Content, "[Auto-compaction skipped: ") && !event.End
	}
	if requests.Load() != 1 || !started || !warning || turnEvents[len(turnEvents)-1].Phase != TurnPhaseCompleted {
		t.Fatalf("failed auto-compaction did not fall back to generation: requests=%d events=%+v", requests.Load(), turnEvents)
	}
}

type cancelingConversationCompactor struct{ started chan struct{} }

func (c cancelingConversationCompactor) Compact(ctx context.Context, _ session.CompactionInput) (session.CompactionResult, error) {
	close(c.started)
	<-ctx.Done()
	return session.CompactionResult{}, ctx.Err()
}

func TestRunTurnCancellationDuringAutoCompactionEndsTurnWithoutGeneration(t *testing.T) {
	var appConfig config.Config
	if err := yaml.Unmarshal([]byte("default_provider: test\nproviders:\n  test:\n    type: openai\n    base_url: http://127.0.0.1:1\n    model: test\nsession:\n  rules:\n    - match:\n        id: test\n        provider: test\n      compaction:\n        threshold: 1\n"), &appConfig); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	compactor := cancelingConversationCompactor{started: make(chan struct{})}
	a := NewAgent(WithContext(ctx), WithAppConfig(&appConfig), WithConversationCompactor(compactor), WithTokenEstimator(func([]session.Message, []llms.Tool) int { return 100 }), WithTools(tool.NewRegistry()))
	a.InitializeHistory()
	a.sess.InstallRestored([]session.Message{
		session.TextMessage(session.RoleSystem, "system"),
		session.TextMessage(session.RoleUser, "old prompt"),
		session.TextMessage(session.RoleAssistant, "old answer"),
	}, 2)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { a.runner.RunTurn(&Request{Content: "new prompt", TurnID: "canceled-auto-turn"}); close(done) }()
	select {
	case <-compactor.started:
		a.Terminate()
	case <-ctx.Done():
		t.Fatal("auto-compactor was not started")
	}
	var terminal *Event
	for terminal == nil {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn && event.TurnID == "canceled-auto-turn" && event.End {
				terminal = event
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for cancellation event")
		}
	}
	<-done
	if terminal.Phase != TurnPhaseCanceled || terminal.Detail != "context canceled" {
		t.Fatalf("canceled auto-compaction terminal event = %+v", terminal)
	}
	for {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn && event.TurnID == "canceled-auto-turn" && event.GenerationState == GenerationStateStarted {
				t.Fatal("generation started after cancellation during auto-compaction")
			}
		default:
			return
		}
	}
}

type recordingReadTool struct {
	inputs         []string
	describeInputs []string
	fail           bool
	started        chan struct{}
}

func (stub *recordingReadTool) Info() llms.Tool {
	return tool.NewReadFile().Info()
}

func (stub *recordingReadTool) Describe(ctx context.Context, input string) string {
	stub.describeInputs = append(stub.describeInputs, input)
	return tool.NewReadFile().Describe(ctx, input)
}

func (stub *recordingReadTool) Use(ctx context.Context, input string) (any, error) {
	stub.inputs = append(stub.inputs, input)
	if stub.started != nil {
		close(stub.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if stub.fail {
		return nil, tool.ErrorResponse{Message: "file not found"}
	}
	return "file contents", nil
}

func writeTestCompletion(writer http.ResponseWriter, delta map[string]any, reason string) {
	writer.Header().Set("Content-Type", "text/event-stream")
	encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": reason}}})
	fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", encoded)
}

func testCall(id, name, arguments string) map[string]any {
	return map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
}

func runTestAgentTurn(t *testing.T, handler http.HandlerFunc, stub tool.Tool, onEvent func(*Agent, *Event), requestedTurnID ...string) ([]*Event, []session.Message, string) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var logs bytes.Buffer
	a := NewAgent(WithContext(ctx), WithTools(tool.NewRegistry(stub)),
		WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))),
		WithAppConfig(&config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
			"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
		}}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { defer close(done); a.Run() }()
	defer func() {
		cancel()
		a.Exit()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("agent failed to stop")
		}
	}()
	turnID := ""
	if len(requestedTurnID) > 0 {
		turnID = requestedTurnID[0]
	}
	if err := a.Send(&Request{Content: "Read the requested files", TurnID: turnID}); err != nil {
		t.Fatal(err)
	}
	var events []*Event
	for {
		select {
		case event := <-eventStream:
			if event.Kind != EventKindTurn {
				continue
			}
			events = append(events, event)
			if onEvent != nil {
				onEvent(a, event)
			}
			if event.End {
				return events, a.sess.Messages(), logs.String()
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for turn completion")
		}
	}
}

func TestAgentReplaysOnlyTextAndAllStructuredCalls(t *testing.T) {
	stub := &recordingReadTool{}
	var requests atomic.Int32
	var replay sasha.ChatCompletionRequest
	events, _, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			second := testCall("call_b", "read", `{"filename":"b"}`)
			second["index"] = 1
			writeTestCompletion(writer, map[string]any{"content": "Reading files.", "reasoning_content": "private thought", "tool_calls": []any{
				testCall("call_a", "read", `{"filename":"a"}`), second,
			}}, "tool_calls")
			return
		}
		if err := json.NewDecoder(request.Body).Decode(&replay); err != nil {
			t.Error(err)
		}
		writeTestCompletion(writer, map[string]any{"content": "Done."}, "stop")
	}, stub, nil, "caller-turn")
	if events[len(events)-1].Phase != TurnPhaseCompleted || len(stub.inputs) != 2 {
		t.Fatalf("calls=%v, events=%+v", stub.inputs, events)
	}
	if len(replay.Messages) != 5 {
		t.Fatalf("expected system, user, assistant, and two results: %+v", replay.Messages)
	}
	assistant := replay.Messages[2]
	if assistant.Content != "Reading files." || len(assistant.ToolCalls) != 2 || assistant.ReasoningContent != "private thought" {
		t.Fatalf("unexpected assistant replay history: %+v", assistant)
	}
	for index, id := range []string{"call_a", "call_b"} {
		if replay.Messages[index+3].Role != "tool" || replay.Messages[index+3].ToolCallID != id {
			t.Fatalf("unmatched tool result: %+v", replay.Messages[index+3])
		}
	}
	assertStructuredToolLifecycle(t, events, map[string]string{
		"call_a": `{"filename":"a"}`,
		"call_b": `{"filename":"b"}`,
	})

	generations := make(map[string]map[GenerationState]int)
	endEvents := 0
	for _, event := range events {
		if event.TurnID != "caller-turn" {
			t.Errorf("event turn ID = %q, want caller-turn: %+v", event.TurnID, event)
		}
		if event.GenerationID != "" && event.GenerationState != "" {
			if generations[event.GenerationID] == nil {
				generations[event.GenerationID] = make(map[GenerationState]int)
			}
			generations[event.GenerationID][event.GenerationState]++
		}
		if event.End {
			endEvents++
		}
	}
	if len(generations) != 2 || endEvents != 1 {
		t.Fatalf("generation/turn lifecycle = %+v, end events=%d", generations, endEvents)
	}
	for generationID, states := range generations {
		if states[GenerationStateStarted] != 1 || states[GenerationStateSucceeded] != 1 {
			t.Errorf("generation %q lifecycle = %+v", generationID, states)
		}
	}
}

func TestTurnRunnerFiltersToolSchemasForActiveAgent(t *testing.T) {
	var names []string
	var namesMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload sasha.ChatCompletionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		for _, function := range payload.Tools {
			if function.Function != nil {
				namesMu.Lock()
				names = append(names, function.Function.Name)
				namesMu.Unlock()
			}
		}
		writeTestCompletion(writer, map[string]any{"content": "Done."}, "stop")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := NewAgent(WithContext(ctx), WithAppConfig(&config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
		"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
	}}))
	if err := a.ApplyAgentProfile(&AgentProfile{Name: "planner", Permissions: []tool.PermissionRule{
		{Action: "*", Resource: "*", Effect: tool.EffectDeny},
		{Action: "read", Resource: "**", Effect: tool.EffectAllow},
	}}); err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { defer close(done); a.Run() }()
	defer func() {
		cancel()
		_ = a.Exit()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("agent failed to stop")
		}
	}()
	if err := a.Send(&Request{Content: "Do the work"}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn && event.End {
				goto complete
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for filtered turn")
		}
	}
complete:
	namesMu.Lock()
	defer namesMu.Unlock()
	want := map[string]bool{"read": true, "glob_search": true, "grep": true, "find": true, "golemmus_models": true, "golemmus_agents": true, "golemmus_agents_md": true}
	if len(names) != len(want) {
		t.Fatalf("tool schemas = %v, want read and local harness inspection tools", names)
	}
	for _, name := range names {
		if !want[name] {
			t.Errorf("disallowed tool schema exposed: %s", name)
		}
	}
}

func assertStructuredToolLifecycle(t *testing.T, events []*Event, wantArguments map[string]string) {
	t.Helper()
	starts := make(map[string]ToolCallEvent)
	finishes := make(map[string]ToolCallEvent)
	for _, event := range events {
		if event.ToolCall == nil {
			continue
		}
		toolCall := *event.ToolCall
		switch toolCall.State {
		case ToolCallStateStarted:
			starts[toolCall.CallID] = toolCall
		case ToolCallStateSucceeded, ToolCallStateFailed, ToolCallStateCanceled, ToolCallStateIncomplete:
			finishes[toolCall.CallID] = toolCall
			if event.Content != "" {
				t.Errorf("structured tool outcome leaked as legacy visible content: %+v", event)
			}
		default:
			t.Errorf("unexpected tool-call state %q", toolCall.State)
		}
	}
	if len(starts) != len(wantArguments) || len(finishes) != len(wantArguments) {
		t.Fatalf("tool lifecycle starts=%+v finishes=%+v", starts, finishes)
	}
	for callID, arguments := range wantArguments {
		filename := map[string]string{"call_a": "a", "call_b": "b"}[callID]
		wantIntent := fmt.Sprintf("Read file %q", filename)
		if starts[callID].Name != "read" || starts[callID].Arguments != arguments || starts[callID].Intent != wantIntent {
			t.Errorf("tool %q start metadata = %+v", callID, starts[callID])
		}
		if finishes[callID].State != ToolCallStateSucceeded || finishes[callID].Result != "file contents" || finishes[callID].Error != "" || finishes[callID].Intent != starts[callID].Intent {
			t.Errorf("tool %q result metadata = %+v", callID, finishes[callID])
		}
	}
}

func TestAgentBoundsMalformedCallRecovery(t *testing.T) {
	tests := []struct {
		name   string
		delta  map[string]any
		reason string
		want   string
	}{
		{"missing name", map[string]any{"tool_calls": []any{testCall("call_a", "", `{}`)}}, "tool_calls", "missing a function name"},
		{"missing ID", map[string]any{"tool_calls": []any{testCall("", "read", `{}`)}}, "tool_calls", "missing or duplicate"},
		{"duplicate ID", map[string]any{"tool_calls": []any{testCall("same", "read", `{}`), map[string]any{"index": 1, "id": "same", "type": "function", "function": map[string]any{"name": "read", "arguments": `{}`}}}}, "tool_calls", "missing or duplicate"},
		{"unknown tool", map[string]any{"tool_calls": []any{testCall("call_a", "unknown", `{}`)}}, "tool_calls", "unknown tool"},
		{"partial arguments", map[string]any{"tool_calls": []any{testCall("call_a", "read", `{"filename":`)}}, "tool_calls", "complete JSON object"},
		{"no calls", map[string]any{}, "tool_calls", "no structured calls"},
		{"bare arguments", map[string]any{"content": `{"filename":"docs/PLOT-01.md"}`}, "stop", "ordinary text"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stub := &recordingReadTool{}
			var requests atomic.Int32
			events, history, logs := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				writeTestCompletion(writer, test.delta, test.reason)
			}, stub, nil)
			last := events[len(events)-1]
			if requests.Load() != 3 || len(stub.inputs) != 0 || len(stub.describeInputs) != 0 || last.Phase != TurnPhaseFailed || !strings.Contains(last.Content, test.want) || !strings.Contains(logs, "Invalid model tool call") {
				t.Fatalf("requests=%d, inputs=%v, describe inputs=%v, last=%+v, logs=%s", requests.Load(), stub.inputs, stub.describeInputs, last, logs)
			}
			for _, message := range history {
				if message.Role == session.RoleAssistant || message.Role == session.RoleTool {
					t.Fatalf("invalid call entered history: %+v", message)
				}
			}
			for _, event := range events {
				if event.ToolCall != nil {
					t.Fatalf("malformed call emitted validated tool metadata: %+v", event.ToolCall)
				}
			}
		})
	}
}

func TestAgentRecoversAndNormalizesToolName(t *testing.T) {
	stub := &recordingReadTool{}
	var requests atomic.Int32
	events, _, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		switch requests.Add(1) {
		case 1:
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("bad", "", `{}`)}}, "tool_calls")
		case 2:
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("good", "READ", `{"filename":"a"}`)}}, "tool_calls")
		default:
			writeTestCompletion(writer, map[string]any{"content": "Done."}, "stop")
		}
	}, stub, nil)
	if len(stub.inputs) != 1 || len(stub.describeInputs) != 1 || stub.describeInputs[0] != `{"filename":"a"}` || events[len(events)-1].Phase != TurnPhaseCompleted {
		t.Fatalf("failed to recover: inputs=%v, events=%+v", stub.inputs, events)
	}
}

func TestAgentRejectsTruncatedCalls(t *testing.T) {
	for _, reason := range []string{"length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			stub := &recordingReadTool{}
			events, history, logs := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("call_a", "read", `{"filename":"a"}`)}}, reason)
			}, stub, nil)
			if len(stub.inputs) != 0 || len(stub.describeInputs) != 0 || len(history) != 2 || events[len(events)-1].Phase != TurnPhaseFailed || !strings.Contains(logs, reason) {
				t.Fatalf("truncated call was accepted: inputs=%v, describe inputs=%v, history=%+v", stub.inputs, stub.describeInputs, history)
			}
		})
	}
}

func TestAgentReportsAndBoundsToolErrors(t *testing.T) {
	stub := &recordingReadTool{fail: true}
	var requests atomic.Int32
	events, history, logs := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		attempt := requests.Add(1)
		id := fmt.Sprintf("call_%d", attempt)
		writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall(id, "read", fmt.Sprintf(`{"filename":"missing-%d"}`, attempt))}}, "tool_calls")
	}, stub, nil)
	var structuredFailures int
	for _, event := range events {
		if event.ToolCall != nil && event.ToolCall.State == ToolCallStateFailed && event.ToolCall.Error == "file not found" && strings.Contains(event.ToolCall.Result, "file not found") {
			structuredFailures++
			if event.Content != "" || event.ToolCall.Intent != fmt.Sprintf(`Read file "missing-%d"`, structuredFailures) {
				t.Errorf("tool failure duplicated or lost intent: %+v", event)
			}
		}
	}
	if structuredFailures != 3 || len(stub.inputs) != 3 || len(stub.describeInputs) != 3 || events[len(events)-1].Phase != TurnPhaseFailed || !strings.Contains(logs, "Tool execution failed") {
		t.Fatalf("tool errors not handled: structured=%d calls=%v descriptions=%v logs=%s", structuredFailures, stub.inputs, stub.describeInputs, logs)
	}
	result := history[len(history)-1].Parts[0].(session.ToolResultPart)
	if !strings.Contains(result.Content, "file not found") {
		t.Fatalf("missing error feedback: %+v", result)
	}
}

func TestAgentLeavesOrdinaryJSONAnswersUntouched(t *testing.T) {
	stub := &recordingReadTool{}
	events, _, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		writeTestCompletion(writer, map[string]any{"content": `{"answer":42}`}, "stop")
	}, stub, nil)
	if events[len(events)-1].Phase != TurnPhaseCompleted {
		t.Fatal("ordinary JSON was mistaken for a tool call")
	}
}

func TestAgentCancellationDoesNotReplayArgumentsOrReasoning(t *testing.T) {
	stub := &recordingReadTool{}
	events, history, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"private thought\",\"content\":\"partial text\",\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"filename\\\":\"}}]}}]}\n\n")
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	}, stub, func(a *Agent, event *Event) {
		if event.Type == EventTypeText && event.Content == "partial text" {
			a.Terminate()
		}
	})
	if events[len(events)-1].Phase != TurnPhaseCanceled || len(stub.inputs) != 0 {
		t.Fatalf("cancellation failed: %+v", events)
	}
	last := history[len(history)-1].Parts[0].(session.TextPart).Text
	if last != "partial text[UNFINISHED]" {
		t.Fatalf("contaminated cancellation history: %q", last)
	}
}

func TestAgentCancellationDuringToolSkipsRemainingCalls(t *testing.T) {
	stub := &recordingReadTool{started: make(chan struct{})}
	events, history, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		second := testCall("call_b", "read", `{"filename":"b"}`)
		second["index"] = 1
		writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("call_a", "read", `{"filename":"a"}`), second}}, "tool_calls")
	}, stub, func(a *Agent, event *Event) {
		if event.Phase == TurnPhaseExecutingTool && event.ToolCall != nil && event.ToolCall.State == ToolCallStateStarted && event.ToolCall.CallID == "call_a" {
			select {
			case <-stub.started:
				a.Terminate()
			case <-time.After(time.Second):
				t.Error("tool did not start")
				a.Terminate()
			}
		}
	})
	if len(stub.inputs) != 1 || events[len(events)-1].Phase != TurnPhaseCanceled || len(history) != 5 {
		t.Fatalf("canceled batch executed remaining calls: inputs=%v, history=%+v", stub.inputs, history)
	}
	var startedIntent, canceledIntent string
	for _, event := range events {
		if event.ToolCall == nil || event.ToolCall.CallID != "call_a" {
			continue
		}
		switch event.ToolCall.State {
		case ToolCallStateStarted:
			startedIntent = event.ToolCall.Intent
		case ToolCallStateCanceled:
			canceledIntent = event.ToolCall.Intent
		}
	}
	if startedIntent != `Read file "a"` || canceledIntent != startedIntent {
		t.Fatalf("canceled tool intent changed: started=%q canceled=%q", startedIntent, canceledIntent)
	}
	for _, message := range history[3:] {
		result := message.Parts[0].(session.ToolResultPart)
		if !strings.Contains(result.Content, "context canceled") {
			t.Fatalf("missing cancellation result: %+v", result)
		}
	}
}

func TestModelSwitchWaitsUntilActiveTurnCompletes(t *testing.T) {
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch requestCount.Add(1) {
		case 1:
			close(firstStarted)
			<-release
		case 2:
			close(secondStarted)
		}
		writeTestCompletion(writer, map[string]any{"content": "turn complete"}, "stop")
	}))
	defer server.Close()
	releaseTurn := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	defer releaseTurn()
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", BaseURL: server.URL, APIKey: "dummy", Model: "model-a", Models: []string{"model-a"}},
			"provider-b": {Name: "Provider B", BaseURL: server.URL, APIKey: "dummy", Model: "model-b", Models: []string{"model-b"}},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := NewAgent(WithContext(ctx), WithAppConfig(appConfig))
	a.chRequests = make(chan *Request, 1)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Run()
	}()
	defer func() {
		cancel()
		_ = a.Exit()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("agent did not stop")
		}
	}()

	if err := a.Send(&Request{Content: "hold this turn"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("model request did not start")
	}
	if err := a.Send(&Request{Content: "queued after the switch"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(&Request{
		Kind:    RequestKindCommand,
		Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-b", "model-b"}},
	}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case event := <-events:
			if event.Kind == EventKindCommand && event.Command != nil && event.Command.Status == CommandStatusPending {
				goto switchQueued
			}
		case <-time.After(time.Second):
			t.Fatal("model switch was not queued behind the active turn")
		}
	}

switchQueued:
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a" {
		t.Fatalf("model changed before the active turn completed: %+v", state)
	}
	releaseTurn()
	turnEnds := 0
	modelChanged := false
	secondTurnStarted := false
	for turnEnds < 2 || !modelChanged || !secondTurnStarted {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn && event.End {
				turnEnds++
			}
			if event.Kind == EventKindModelState && event.ModelState != nil && event.ModelState.ProviderKey == "provider-b" && event.ModelState.ModelID == "model-b" {
				modelChanged = true
				if turnEnds == 0 {
					t.Fatal("model state changed before the turn-end event")
				}
			}
		case <-secondStarted:
			secondTurnStarted = true
			secondStarted = nil
			if state := a.ActiveModelState(); state.ProviderKey != "provider-b" || state.ModelID != "model-b" {
				t.Fatalf("queued turn started before the pending switch: %+v", state)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("turn/switch did not finish: turnEnds=%d modelChanged=%t secondStarted=%t", turnEnds, modelChanged, secondTurnStarted)
		}
	}
}

func TestTurnEmitsSendingEvaluatingAndToolCallNamePhases(t *testing.T) {
	stub := &recordingReadTool{}
	var calls atomic.Int32
	events, _, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			writer.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"\"}}]}}]}\n\n")
			fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"filename\\\":\\\"a\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(writer, "data: [DONE]\n\n")
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "done"}, "stop")
	}, stub, nil)

	var sendingDetails, evalDetails, toolStreamDetails []string
	for _, ev := range events {
		switch ev.Phase {
		case TurnPhaseSendingRequest:
			sendingDetails = append(sendingDetails, ev.Detail)
		case TurnPhaseEvaluatingContext:
			evalDetails = append(evalDetails, ev.Detail)
		case TurnPhaseStreamingToolCall:
			toolStreamDetails = append(toolStreamDetails, ev.Detail)
		}
	}
	if len(sendingDetails) != 2 {
		t.Fatalf("TurnPhaseSendingRequest details = %v, want 2 (prompt then tool result)", sendingDetails)
	}
	if !strings.HasPrefix(sendingDetails[0], "prompt") {
		t.Fatalf("first sending detail = %q, want prompt...", sendingDetails[0])
	}
	if !strings.HasPrefix(sendingDetails[1], "tool result") {
		t.Fatalf("second sending detail = %q, want tool result...", sendingDetails[1])
	}
	if len(evalDetails) != 2 || !strings.HasSuffix(evalDetails[0], " tok") || !strings.HasSuffix(evalDetails[1], " tok") {
		t.Fatalf("TurnPhaseEvaluatingContext details = %v, want 2 token counts", evalDetails)
	}
	if len(toolStreamDetails) < 2 || toolStreamDetails[0] != "read" || toolStreamDetails[1] != "read" {
		t.Fatalf("TurnPhaseStreamingToolCall details = %v, want tool name 'read' on all deltas", toolStreamDetails)
	}
}

func TestRunTurnMaxToolGenerationsDefaultUnlimitedAndConfigurable(t *testing.T) {
	t.Run("default unlimited allows more than 25 distinct tool generations", func(t *testing.T) {
		stub := &recordingReadTool{}
		var round atomic.Int32
		outcome, _, _ := runTurnWithOutcomeTest(t, func(writer http.ResponseWriter, request *http.Request) {
			n := int(round.Add(1))
			if n <= 30 {
				writeTestCompletion(writer, map[string]any{
					"tool_calls": []any{testCall(fmt.Sprintf("call-%d", n), "read", fmt.Sprintf(`{"filename":"file-%d"}`, n))},
				}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "done after 30 rounds"}, "stop")
		}, stub, 0, nil)
		if outcome.Status != "success" || outcome.Phase != TurnPhaseCompleted {
			t.Fatalf("outcome = %+v, want success after 30 tool generations", outcome)
		}
		if got := int(round.Load()); got != 31 {
			t.Fatalf("rounds = %d, want 31", got)
		}
	})

	t.Run("configured session.max_tool_generations enforces cap", func(t *testing.T) {
		stub := &recordingReadTool{}
		var round atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			n := int(round.Add(1))
			writeTestCompletion(writer, map[string]any{
				"tool_calls": []any{testCall(fmt.Sprintf("call-%d", n), "read", fmt.Sprintf(`{"filename":"file-%d"}`, n))},
			}, "tool_calls")
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a := NewAgent(WithContext(ctx), WithTools(tool.NewRegistry(stub)), WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
			},
			Session: config.SessionConfig{MaxToolGenerations: 2},
		}))
		a.InitializeHistory()
		eventStream, unsubscribe := a.Subscribe()
		defer unsubscribe()
		outcome := a.runner.RunTurnWithOutcome(&Request{Content: "Loop", TurnID: "cap-test"})
		var events []*Event
		for {
			select {
			case ev, ok := <-eventStream:
				if !ok {
					goto done
				}
				if ev.Kind == EventKindTurn {
					events = append(events, ev)
				}
			default:
				goto done
			}
		}
	done:
		assertInfiniteLoopOutcome(t, outcome, events)
		if !strings.Contains(outcome.Error, "tool generation limit exceeded (2)") {
			t.Fatalf("outcome.Error = %q, want tool generation limit exceeded (2)", outcome.Error)
		}
	})
}

func TestAgentReasoningRetentionPoliciesAndModelSwitch(t *testing.T) {
	runTwoTurns := func(t *testing.T, retention string) (turn1Replay, turn2Replay sasha.ChatCompletionRequest, turn1Outcome TurnOutcome, hist []session.Message) {
		t.Helper()
		var reqNum atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodPost {
				http.NotFound(writer, request)
				return
			}
			var captured sasha.ChatCompletionRequest
			if err := json.NewDecoder(request.Body).Decode(&captured); err != nil {
				t.Errorf("decode request: %v", err)
			}
			switch reqNum.Add(1) {
			case 1:
				writeTestCompletion(writer, map[string]any{
					"content":           "calling read",
					"reasoning_content": "turn1-tool-thought",
					"tool_calls":        []any{testCall("c1", "read", `{"filename":"a"}`)},
				}, "tool_calls")
			case 2:
				turn1Replay = captured
				writeTestCompletion(writer, map[string]any{
					"content":           "turn1-answer",
					"reasoning_content": "turn1-final-thought",
				}, "stop")
			case 3:
				turn2Replay = captured
				writeTestCompletion(writer, map[string]any{
					"content":           "turn2-answer",
					"reasoning_content": "turn2-final-thought",
				}, "stop")
			default:
				t.Errorf("unexpected request %d", reqNum.Load())
			}
		}))
		defer server.Close()

		appConfig := &config.Config{
			DefaultProvider: "p1",
			Providers: map[string]provider.ProviderConfig{
				"p1": {
					Type:               "openai",
					BaseURL:            server.URL + "/v1",
					APIKey:             "dummy",
					Model:              "m1",
					Models:             []string{"m1", "m2"},
					ReasoningRetention: retention,
				},
			},
		}
		a := NewAgent(
			WithContext(context.Background()),
			WithAppConfig(appConfig),
			WithTools(tool.NewRegistry(&recordingReadTool{})),
		)
		a.InitializeHistory()
		turn1Outcome = a.runner.RunTurnWithOutcome(&Request{Content: "first question", TurnID: "t1"})
		if turn1Outcome.Status != "success" {
			t.Fatalf("turn 1 failed: %+v", turn1Outcome)
		}
		if turn1Outcome.FinalOutput != "turn1-answer" {
			t.Fatalf("FinalOutput = %q, want %q (must never leak reasoning)", turn1Outcome.FinalOutput, "turn1-answer")
		}
		turn2Outcome := a.runner.RunTurnWithOutcome(&Request{Content: "second question", TurnID: "t2"})
		if turn2Outcome.Status != "success" {
			t.Fatalf("turn 2 failed: %+v", turn2Outcome)
		}
		var err error
		hist, err = a.GetHistory()
		if err != nil {
			t.Fatalf("GetHistory: %v", err)
		}
		return
	}

	t.Run("full-history", func(t *testing.T) {
		t1, t2, _, _ := runTwoTurns(t, "full-history")
		if t1.Messages[2].ReasoningContent != "turn1-tool-thought" {
			t.Fatalf("turn 1 intra-turn replay reasoning = %q, want %q", t1.Messages[2].ReasoningContent, "turn1-tool-thought")
		}
		if t2.Messages[2].ReasoningContent != "turn1-tool-thought" || t2.Messages[4].ReasoningContent != "turn1-final-thought" {
			t.Fatalf("turn 2 full-history replay reasoning = (%q, %q)", t2.Messages[2].ReasoningContent, t2.Messages[4].ReasoningContent)
		}
	})

	t.Run("intra-turn-only", func(t *testing.T) {
		t1, t2, _, _ := runTwoTurns(t, "intra-turn-only")
		if t1.Messages[2].ReasoningContent != "turn1-tool-thought" {
			t.Fatalf("intra-turn-only did not replay within turn 1: %q", t1.Messages[2].ReasoningContent)
		}
		if t2.Messages[2].ReasoningContent != "" || t2.Messages[4].ReasoningContent != "" {
			t.Fatalf("intra-turn-only leaked previous turn reasoning into turn 2: (%q, %q)", t2.Messages[2].ReasoningContent, t2.Messages[4].ReasoningContent)
		}
	})

	t.Run("discarded", func(t *testing.T) {
		t1, t2, _, hist := runTwoTurns(t, "discarded")
		if t1.Messages[2].ReasoningContent != "" {
			t.Fatalf("discarded replayed reasoning in turn 1: %q", t1.Messages[2].ReasoningContent)
		}
		if t2.Messages[2].ReasoningContent != "" || t2.Messages[4].ReasoningContent != "" {
			t.Fatalf("discarded replayed reasoning in turn 2: (%q, %q)", t2.Messages[2].ReasoningContent, t2.Messages[4].ReasoningContent)
		}
		for i, m := range hist {
			for _, p := range m.Parts {
				if _, ok := p.(session.ReasoningPart); ok {
					t.Fatalf("discarded stored ReasoningPart in history[%d]", i)
				}
			}
		}
	})

	t.Run("cross-model-switch", func(t *testing.T) {
		var capturedReqs []sasha.ChatCompletionRequest
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodPost {
				http.NotFound(writer, request)
				return
			}
			var captured sasha.ChatCompletionRequest
			if err := json.NewDecoder(request.Body).Decode(&captured); err != nil {
				t.Errorf("decode request: %v", err)
			}
			capturedReqs = append(capturedReqs, captured)
			writeTestCompletion(writer, map[string]any{
				"content":           "ok",
				"reasoning_content": "thought-" + captured.Model,
			}, "stop")
		}))
		defer server.Close()

		appConfig := &config.Config{
			DefaultProvider: "p1",
			Providers: map[string]provider.ProviderConfig{
				"p1": {
					Type:    "openai",
					BaseURL: server.URL + "/v1",
					APIKey:  "dummy",
					Model:   "m1",
					Models:  []string{"m1", "m2"},
				},
			},
		}
		a := NewAgent(WithContext(context.Background()), WithAppConfig(appConfig), WithTools(tool.NewRegistry()))
		a.InitializeHistory()
		// Turn 1 on m1
		if out := a.runner.RunTurnWithOutcome(&Request{Content: "q1", TurnID: "t1"}); out.Status != "success" {
			t.Fatalf("turn 1 failed: %+v", out)
		}
		// Switch to m2 -> m1's reasoning must NOT be sent
		if err := a.modelRegistry.switchActiveModel("p1", "m2"); err != nil {
			t.Fatalf("switch to m2: %v", err)
		}
		if out := a.runner.RunTurnWithOutcome(&Request{Content: "q2", TurnID: "t2"}); out.Status != "success" {
			t.Fatalf("turn 2 failed: %+v", out)
		}
		if got := capturedReqs[1].Messages[2].ReasoningContent; got != "" {
			t.Fatalf("m2 received m1 reasoning_content: %q", got)
		}
		// Switch back to m1 -> m1's reasoning IS replayed, m2's is NOT
		if err := a.modelRegistry.switchActiveModel("p1", "m1"); err != nil {
			t.Fatalf("switch back to m1: %v", err)
		}
		if out := a.runner.RunTurnWithOutcome(&Request{Content: "q3", TurnID: "t3"}); out.Status != "success" {
			t.Fatalf("turn 3 failed: %+v", out)
		}
		if got := capturedReqs[2].Messages[2].ReasoningContent; got != "thought-m1" {
			t.Fatalf("m1 turn 3 reasoning_content for msg 2 = %q, want %q", got, "thought-m1")
		}
		if got := capturedReqs[2].Messages[4].ReasoningContent; got != "" {
			t.Fatalf("m1 turn 3 received m2 reasoning_content for msg 4: %q", got)
		}
	})
}
