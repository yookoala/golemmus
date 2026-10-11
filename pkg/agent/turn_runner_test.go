package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

// The turn-runner tests drive RunTurn directly: a scripted generation seam
// replaces the provider adapter, the real history owner records the conversation,
// a controlled registry supplies the tools, and a hub-backed scoped emitter is the
// event sink. No Agent, no request channel, and no operation controller is
// involved, which is what keeps the one-turn boundary testable on its own.

// scriptedGenerator is the injected generation seam. It answers one generation per
// call and drives the streaming option the way the provider adapter does, so
// streamed text, reasoning, and tool arguments stay distinct through the runner.
type scriptedGenerator struct {
	respond func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error)

	mu         sync.Mutex
	calls      int
	histories  [][]llms.MessageContent
	offered    [][]llms.Tool
	generation []context.Context
}

func (g *scriptedGenerator) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	opts := &llms.CallOptions{}
	for _, option := range options {
		option(opts)
	}
	g.mu.Lock()
	g.calls++
	call := g.calls
	g.histories = append(g.histories, messages)
	g.offered = append(g.offered, opts.Tools)
	g.generation = append(g.generation, ctx)
	g.mu.Unlock()
	return g.respond(ctx, call, opts)
}

func (g *scriptedGenerator) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// askedHistory returns the history the given generation was asked to continue.
func (g *scriptedGenerator) askedHistory(call int) []llms.MessageContent {
	g.mu.Lock()
	defer g.mu.Unlock()
	if call < 1 || call > len(g.histories) {
		return nil
	}
	return g.histories[call-1]
}

// askedTools reports the tools one generation was offered: they must come from the
// same registry the runner dispatches from.
func (g *scriptedGenerator) askedTools(call int) []llms.Tool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if call < 1 || call > len(g.offered) {
		return nil
	}
	return g.offered[call-1]
}

// roundContexts reports the context each round generated on, so a test can assert
// the runner released every derivation it made.
func (g *scriptedGenerator) roundContexts() []context.Context {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]context.Context(nil), g.generation...)
}

func scriptedCompletion(content, stopReason string, toolCalls ...llms.ToolCall) *llms.ContentResponse {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{
		Content:    content,
		StopReason: stopReason,
		ToolCalls:  toolCalls,
	}}}
}

func scriptedToolCall(id, name, arguments string) llms.ToolCall {
	return llms.ToolCall{ID: id, Type: "function", FunctionCall: &llms.FunctionCall{Name: name, Arguments: arguments}}
}

// streamChunk is one streamed piece of one content type.
type streamChunk struct {
	kind StreamContentType
	text string
}

func streamedText(text string) streamChunk      { return streamChunk{StreamContentTypeText, text} }
func streamedReasoning(text string) streamChunk { return streamChunk{StreamContentTypeReasoning, text} }
func streamedArguments(text string) streamChunk { return streamChunk{StreamContentTypeToolCall, text} }

// streamChunks hands the generation's streaming function the chunks a provider
// would have streamed for it.
func streamChunks(ctx context.Context, opts *llms.CallOptions, chunks ...streamChunk) error {
	if opts.StreamingFunc == nil {
		return nil
	}
	for _, chunk := range chunks {
		meta := context.WithValue(ctx, StreamContextKey, chunk.kind)
		if err := opts.StreamingFunc(meta, []byte(chunk.text)); err != nil {
			return err
		}
	}
	return nil
}

// turnTestLifecycle is the provider seam the harness's monitor runtime resolves.
// Generation never reaches it: only an idle monitor probe does, and the test names
// how long that probe takes so the runner's monitor join is observable.
type turnTestLifecycle struct {
	pingCalls atomic.Int32
	pingDelay time.Duration
	pingDone  chan struct{}
	pingOnce  sync.Once
}

func (l *turnTestLifecycle) ProviderType(provider.ProviderConfig) (provider.ProviderType, error) {
	return nil, errors.New("turn runner test registers no provider type")
}

func (l *turnTestLifecycle) LoadModel(provider.ProviderConfig, string) error { return nil }

func (l *turnTestLifecycle) UnloadModel(provider.ProviderConfig, string) error { return nil }

func (l *turnTestLifecycle) Ping(provider.ProviderConfig) error {
	l.pingCalls.Add(1)
	if l.pingDelay > 0 {
		time.Sleep(l.pingDelay)
	}
	l.pingOnce.Do(func() { close(l.pingDone) })
	return nil
}

// cancelingReadTool is a tool that succeeds and then cancels the operation. It is
// how a test makes the between-round cancellation check deterministic instead of
// racing a timer against the loop.
type cancelingReadTool struct {
	cancel func()
}

func (stub *cancelingReadTool) Info() llms.Tool { return tool.NewReadFile().Info() }

func (stub *cancelingReadTool) Describe(ctx context.Context, input string) string {
	return tool.NewReadFile().Describe(ctx, input)
}

func (stub *cancelingReadTool) Use(ctx context.Context, input string) (any, error) {
	if stub.cancel != nil {
		stub.cancel()
	}
	return "file contents", nil
}

// turnHarness is one turn runner built for a test.
type turnHarness struct {
	runner    *TurnRunner
	history   *ConversationHistory
	generator *scriptedGenerator
	lifecycle *turnTestLifecycle
	logs      *bytes.Buffer
	sink      EventSink
	stream    <-chan *Event

	unsubscribe func()
	input       TurnInput

	// operationCtx and cancelOperation are the caller-acquired operation context
	// and its cancel path. The runner is handed a context and never owns one, so
	// this harness is the caller that owns the boundary the tests cancel through.
	operationCtx    context.Context
	cancelOperation context.CancelFunc
}

func newTurnHarness(t *testing.T, respond func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error), tools ...tool.Tool) *turnHarness {
	t.Helper()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	generator := &scriptedGenerator{respond: respond}
	lifecycle := &turnTestLifecycle{pingDone: make(chan struct{})}
	runner := newTurnRunner(newActivityMonitor(lifecycle), func(modelRuntimeSnapshot) ContentGenerator {
		return generator
	}, logger)

	history := newConversationHistory()
	history.Initialize(AgentDefinition{SystemPrompt: "test system prompt"})
	history.AppendUserPrompt("do the requested work")

	hub := newEventHub(make(chan int), logger)
	stream, unsubscribe := hub.subscribe(nil)
	sink := EventSink{hub: hub, actorID: uuid.New(), actorType: ActorTypeAgent, turnID: "turn-one"}

	providerConfig := provider.ProviderConfig{BaseURL: "http://127.0.0.1:1/v1", APIKey: "dummy", Model: "test"}
	return &turnHarness{
		runner:      runner,
		history:     history,
		generator:   generator,
		lifecycle:   lifecycle,
		logs:        logs,
		sink:        sink,
		stream:      stream,
		unsubscribe: unsubscribe,
		input: TurnInput{
			TurnID:  "turn-one",
			Model:   modelRuntimeSnapshot{ProviderKey: "test", ProviderCfg: &providerConfig, ModelID: "test"},
			History: history,
			Tools:   tool.NewRegistry(tools...),
			Policy:  TurnPolicy{UnfinishedToken: "[UNFINISHED]", Monitor: DefaultTurnMonitorOptions()},
		},
	}
}

// startTurn runs one turn in the background so a test can act on its events while
// it runs, and reports the turn's completion on the returned channel. The harness
// keeps the cancel path of the operation context it built, which is the only way a
// test cancels a whole turn.
func (h *turnHarness) startTurn(t *testing.T) <-chan TurnResult {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.operationCtx = ctx
	h.cancelOperation = cancel
	results := make(chan TurnResult, 1)
	go func() {
		result, err := h.runner.RunTurn(ctx, h.input, h.sink)
		if err != nil {
			t.Errorf("turn runner refused a valid turn: %v", err)
		}
		results <- result
	}()
	return results
}

// finishTurn joins a started turn with a deadline, so a runner that never finishes
// fails the test instead of hanging it.
func (h *turnHarness) finishTurn(t *testing.T, results <-chan TurnResult) TurnResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("turn runner did not finish the turn")
		return TurnResult{}
	}
}

// runTurn runs one turn to completion and returns its result.
func (h *turnHarness) runTurn(t *testing.T) TurnResult {
	t.Helper()
	return h.finishTurn(t, h.startTurn(t))
}

// nextTurnEvent waits for the next turn event the sink delivered. A nil result
// reports that the sink closed.
func (h *turnHarness) nextTurnEvent(t *testing.T) *Event {
	t.Helper()
	for {
		select {
		case event, ok := <-h.stream:
			if !ok {
				return nil
			}
			if event.Kind != EventKindTurn {
				continue
			}
			if event.TurnID != "turn-one" {
				t.Fatalf("event attributed to another turn: %+v", event)
			}
			return event
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for a turn event")
			return nil
		}
	}
}

// collectTurnEvents appends the turn's events to the caller's list, up to and
// including its terminal event, and then reads one past that event: a turn has
// exactly one terminal event, so anything the sink still delivers for the turn is a
// second one.
func (h *turnHarness) collectTurnEvents(t *testing.T, events []*Event) []*Event {
	t.Helper()
	for {
		event := h.nextTurnEvent(t)
		if event == nil {
			t.Fatalf("event sink closed before the turn ended: %d events seen", len(events))
		}
		events = append(events, event)
		if event.End {
			break
		}
	}
	h.assertSinkQuiet(t)
	return events
}

// assertSinkQuiet reads one past the turn's terminal event. A completion path
// publishes its terminal event and any second one synchronously, one after the
// other, so a short bounded wait that sees no further turn event is enough to catch
// a duplicate; a sink that closed is the normal end of delivery, and events that
// belong to something other than this turn are not this turn's second terminal
// event.
func (h *turnHarness) assertSinkQuiet(t *testing.T) {
	t.Helper()
	quiet := time.After(100 * time.Millisecond)
	for {
		select {
		case event, ok := <-h.stream:
			if !ok {
				return
			}
			if event.Kind != EventKindTurn {
				continue
			}
			t.Fatalf("the turn published a second turn event after its terminal event: %+v", event)
		case <-quiet:
			return
		}
	}
}

// assertOneTerminalEvent pins the turn's one root terminal outcome: exactly one
// event ends the turn, and nothing follows it. collectTurnEvents supplies the second
// half of that by reading one past the terminal event before it returns.
func assertOneTerminalEvent(t *testing.T, events []*Event) *Event {
	t.Helper()
	terminal := 0
	for index, event := range events {
		if !event.End {
			continue
		}
		terminal++
		if index != len(events)-1 {
			t.Fatalf("the turn published events after its terminal event: %+v", events[index+1:])
		}
	}
	if terminal != 1 {
		t.Fatalf("the turn published %d terminal events, want exactly 1: %+v", terminal, events)
	}
	return events[len(events)-1]
}

// generationStates reports each generation's own outcome as the events reported it.
func generationStates(events []*Event) map[string]GenerationState {
	states := make(map[string]GenerationState)
	for _, event := range events {
		if event.GenerationID == "" || event.GenerationState == "" {
			continue
		}
		states[event.GenerationID] = event.GenerationState
	}
	return states
}

// describeTurnEvents renders the events a turn published in the order they arrived,
// so a failure message says what the turn actually published instead of a list of
// pointers.
func describeTurnEvents(events []*Event) string {
	descriptions := make([]string, 0, len(events))
	for _, event := range events {
		descriptions = append(descriptions, fmt.Sprintf("%s phase=%s end=%v", event.Type, event.Phase, event.End))
	}
	return strings.Join(descriptions, ", ")
}

func TestTurnRunnerCompletesOneTurnAndReportsItsResult(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		if err := streamChunks(ctx, opts, streamedReasoning("private reasoning"), streamedText("final answer")); err != nil {
			return nil, err
		}
		return scriptedCompletion("final answer", "stop"), nil
	}, stub)
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	if result.TurnID != "turn-one" || result.Outcome != TurnOutcomeCompleted || result.Text != "final answer" {
		t.Fatalf("turn result = %+v", result)
	}
	if result.Detail != "" || result.Phase != TurnPhaseCompleted {
		t.Fatalf("a completed turn reported %+v", result)
	}
	if len(result.Generations) != 1 || result.Generations[0].State != GenerationStateSucceeded {
		t.Fatalf("generation outcomes = %+v", result.Generations)
	}
	terminal := assertOneTerminalEvent(t, events)
	if terminal.Phase != TurnPhaseCompleted || terminal.Content != "" || terminal.GenerationState != "" {
		t.Fatalf("terminal event = %+v", terminal)
	}
	if strings.Contains(result.Text, "private reasoning") {
		t.Fatalf("the result text carried streamed reasoning: %q", result.Text)
	}
	history, err := h.history.Messages()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 || history[2].Role != llms.ChatMessageTypeAI {
		t.Fatalf("history after a completed turn = %+v", history)
	}
	if history[2].Parts[0].(llms.TextContent).Text != "final answer" {
		t.Fatalf("assistant history = %+v", history[2])
	}
	if len(h.generator.askedTools(1)) == 0 {
		t.Fatal("the generation was offered no tools from the turn's registry")
	}
}

func TestTurnRunnerRecordsEachGenerationOutcomeSeparately(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		switch call {
		case 1:
			return scriptedCompletion("", "tool_calls", scriptedToolCall("bad", "", `{}`)), nil
		case 2:
			if err := streamChunks(ctx, opts, streamedArguments(`{"filename":"a"}`)); err != nil {
				return nil, err
			}
			return scriptedCompletion("working", "tool_calls", scriptedToolCall("call_a", "read", `{"filename":"a"}`)), nil
		default:
			return scriptedCompletion("done", "stop"), nil
		}
	}, stub)
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeCompleted || result.Text != "done" {
		t.Fatalf("turn result = %+v", result)
	}
	if len(result.Generations) != 3 {
		t.Fatalf("generations = %+v", result.Generations)
	}
	want := []GenerationState{GenerationStateFailed, GenerationStateSucceeded, GenerationStateSucceeded}
	for index, state := range want {
		if result.Generations[index].State != state {
			t.Fatalf("generation %d state = %q, want %q: %+v", index+1, result.Generations[index].State, state, result.Generations)
		}
	}
	if states := generationStates(events); len(states) != 3 {
		t.Fatalf("generation states reported by the events = %+v", states)
	}
	corrections := 0
	for _, event := range events {
		if event.Type == EventTypeError && strings.Contains(event.Content, "requesting correction 1/2") {
			if event.End {
				t.Fatalf("a correction event ended the turn: %+v", event)
			}
			corrections++
		}
	}
	if corrections != 1 {
		t.Fatalf("correction events = %d, want 1: %+v", corrections, events)
	}
	if len(stub.inputs) != 1 {
		t.Fatalf("the corrected round ran the wrong number of tools: %v", stub.inputs)
	}
	history, _ := h.history.Messages()
	if len(history) != 6 {
		t.Fatalf("history after a corrected turn = %+v", history)
	}
	if history[2].Role != llms.ChatMessageTypeHuman || !strings.Contains(history[2].Parts[0].(llms.TextContent).Text, "Your previous response could not be used") {
		t.Fatalf("the correction prompt is missing: %+v", history[2])
	}
}

func TestTurnRunnerStopsAtTheCorrectionLimit(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("", "tool_calls", scriptedToolCall("bad", "", `{}`)), nil
	}, stub)
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	terminal := assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeFailed || !strings.Contains(terminal.Content, "correction limit reached") {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if h.generator.callCount() != 3 {
		t.Fatalf("the correction limit allowed %d generations, want 3", h.generator.callCount())
	}
	if len(result.Generations) != 3 {
		t.Fatalf("generations = %+v", result.Generations)
	}
	for _, generation := range result.Generations {
		if generation.State != GenerationStateFailed {
			t.Fatalf("a corrected generation reported %+v", generation)
		}
	}
	if len(stub.inputs) != 0 || len(stub.describeInputs) != 0 {
		t.Fatalf("an invalid call executed tools: %v", stub.inputs)
	}
	if !strings.Contains(h.logs.String(), "Invalid model tool call") {
		t.Fatalf("the correction attempts were not reported: %s", h.logs.String())
	}
	if terminal.GenerationState != GenerationStateFailed {
		t.Fatalf("terminal generation state = %q", terminal.GenerationState)
	}
	history, _ := h.history.Messages()
	for _, message := range history {
		if message.Role == llms.ChatMessageTypeAI || message.Role == llms.ChatMessageTypeTool {
			t.Fatalf("an invalid call entered history: %+v", history)
		}
	}
}

func TestTurnRunnerKeepsToolProtocolAndRecordsEveryResult(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		switch call {
		case 1:
			if err := streamChunks(ctx, opts,
				streamedText("reading both."),
				streamedArguments(`{"filename":"a"}`),
				streamedArguments(`{"filename":"b"}`),
			); err != nil {
				return nil, err
			}
			return scriptedCompletion("reading both.", "tool_calls",
				scriptedToolCall("call_a", "read", `{"filename":"a"}`),
				scriptedToolCall("call_b", "read", `{"filename":"b"}`),
			), nil
		default:
			return scriptedCompletion("both read", "stop"), nil
		}
	}, stub)
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeCompleted || result.Text != "both read" {
		t.Fatalf("turn result = %+v", result)
	}
	if strings.Contains(result.Text, "filename") {
		t.Fatalf("the result text carried tool arguments: %q", result.Text)
	}
	if len(stub.inputs) != 2 || stub.inputs[0] != `{"filename":"a"}` || stub.inputs[1] != `{"filename":"b"}` {
		t.Fatalf("the tools did not run in call order: %v", stub.inputs)
	}

	// The second generation is asked to continue the conversation the first round
	// left: system, user, one assistant message holding both calls, then both
	// results in call order.
	asked := h.generator.askedHistory(2)
	if len(asked) != 5 {
		t.Fatalf("the second generation's history = %+v", asked)
	}
	if asked[2].Role != llms.ChatMessageTypeAI || len(asked[2].Parts) != 3 {
		t.Fatalf("the assistant message did not carry every call before execution: %+v", asked[2])
	}
	for index, id := range []string{"call_a", "call_b"} {
		message := asked[index+3]
		if message.Role != llms.ChatMessageTypeTool {
			t.Fatalf("tool result %d has the wrong role: %+v", index+1, message)
		}
		response := message.Parts[0].(llms.ToolCallResponse)
		if response.ToolCallID != id || response.Name != "read" || response.Content != "file contents" {
			t.Fatalf("unmatched tool result: %+v", response)
		}
	}

	starts, finishes := 0, 0
	for _, event := range events {
		if event.ToolCall == nil {
			continue
		}
		switch event.ToolCall.State {
		case ToolCallStateStarted:
			starts++
		case ToolCallStateSucceeded:
			finishes++
			if event.ToolCall.Result != "file contents" || event.Content != "" {
				t.Fatalf("a tool result leaked as visible content: %+v", event)
			}
		default:
			t.Fatalf("unexpected tool state: %+v", event.ToolCall)
		}
	}
	if starts != 2 || finishes != 2 {
		t.Fatalf("tool lifecycle starts=%d finishes=%d", starts, finishes)
	}
}

func TestTurnRunnerReportsAnIncompleteGenerationWithoutRunningTools(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		if err := streamChunks(ctx, opts, streamedText("cut off"), streamedArguments(`{"filename":"a"`)); err != nil {
			return nil, err
		}
		return scriptedCompletion("cut off", "length", scriptedToolCall("call_a", "read", `{"filename":"a"`)), nil
	}, stub)
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	terminal := assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeIncomplete || terminal.GenerationState != GenerationStateIncomplete {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if len(stub.inputs) != 0 || len(stub.describeInputs) != 0 {
		t.Fatalf("an incomplete generation executed tools: %v", stub.inputs)
	}
	history, _ := h.history.Messages()
	if len(history) != 2 {
		t.Fatalf("an incomplete generation entered history: %+v", history)
	}
	if result.Text != "" {
		t.Fatalf("an incomplete turn reported answer text: %q", result.Text)
	}
	for _, event := range events {
		if event.ToolCall != nil {
			t.Fatalf("an incomplete generation published tool metadata: %+v", event.ToolCall)
		}
	}
}

func TestTurnRunnerReportsAGenerationFailureAsAFailedTurn(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return nil, errors.New("provider refused the request")
	})
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	terminal := assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeFailed || result.Phase != TurnPhaseFailed {
		t.Fatalf("turn result = %+v", result)
	}
	if result.Detail != "provider refused the request" || terminal.Content != "[Error: provider refused the request]" {
		t.Fatalf("the failure was not reported: result=%+v terminal=%+v", result, terminal)
	}
	if result.Text != "" || terminal.GenerationState != GenerationStateFailed {
		t.Fatalf("a failed turn reported %+v / %+v", result, terminal)
	}
	if len(result.Generations) != 1 || result.Generations[0].State != GenerationStateFailed {
		t.Fatalf("generations = %+v", result.Generations)
	}
}

func TestTurnRunnerReportsNoChoicesAsAFailedTurn(t *testing.T) {
	completions := []struct {
		name       string
		completion *llms.ContentResponse
	}{
		{"a generation that returned nothing", nil},
		{"a generation with no choices", &llms.ContentResponse{}},
		{"a generation with a nil choice", &llms.ContentResponse{Choices: []*llms.ContentChoice{nil}}},
	}
	for _, test := range completions {
		t.Run(test.name, func(t *testing.T) {
			h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
				return test.completion, nil
			})
			result := h.runTurn(t)
			terminal := assertOneTerminalEvent(t, h.collectTurnEvents(t, nil))

			if result.Outcome != TurnOutcomeFailed || terminal.GenerationState != GenerationStateFailed {
				t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
			}
			if terminal.Type != EventTypeText || terminal.Content != "[Error: model returned no choices]" {
				t.Fatalf("terminal event = %+v", terminal)
			}
			if result.Text != "" || result.Detail != "model returned no choices" {
				t.Fatalf("a turn that never answered reported %+v", result)
			}
		})
	}
}

func TestTurnRunnerReportsAnUnconfiguredModelAsAFailedTurn(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("unused", "stop"), nil
	})
	h.input.Model.ProviderCfg = nil
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	terminal := assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeFailed || terminal.GenerationState != GenerationStateFailed {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if h.generator.callCount() != 0 {
		t.Fatal("a turn with no provider configuration asked a generator to run")
	}
}

func TestTurnRunnerLabelsPartialTextWhenInferenceIsCanceled(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		if err := streamChunks(ctx, opts,
			streamedReasoning("private reasoning"),
			streamedText("partial answer"),
			streamedArguments(`{"filename":"a"}`),
		); err != nil {
			return nil, err
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	results := h.startTurn(t)

	// Read until the partial text has streamed, then cancel the operation the whole
	// turn is running on.
	var events []*Event
	for {
		event := h.nextTurnEvent(t)
		if event == nil {
			t.Fatal("the sink closed during the canceled generation")
		}
		events = append(events, event)
		if event.Type == EventTypeText && event.Content == "partial answer" {
			break
		}
	}
	h.cancelOperation()

	result := h.finishTurn(t, results)
	events = h.collectTurnEvents(t, events)
	terminal := assertOneTerminalEvent(t, events)

	if result.Outcome != TurnOutcomeCanceled || terminal.Phase != TurnPhaseCanceled {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if result.Text != "partial answer[UNFINISHED]" {
		t.Fatalf("canceled turn text = %q", result.Text)
	}
	if strings.Contains(result.Text, "private reasoning") || strings.Contains(result.Text, "filename") {
		t.Fatalf("the canceled turn's text was contaminated: %q", result.Text)
	}
	if terminal.GenerationState != GenerationStateCanceled {
		t.Fatalf("terminal generation state = %q", terminal.GenerationState)
	}
	history, _ := h.history.Messages()
	last := history[len(history)-1].Parts[0].(llms.TextContent).Text
	if last != "partial answer[UNFINISHED]" {
		t.Fatalf("canceled history = %q", last)
	}
}

func TestTurnRunnerCancelsDuringToolExecutionAndAnswersEveryCall(t *testing.T) {
	stub := &recordingReadTool{started: make(chan struct{})}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("working", "tool_calls",
			scriptedToolCall("call_a", "read", `{"filename":"a"}`),
			scriptedToolCall("call_b", "read", `{"filename":"b"}`),
		), nil
	}, stub)
	results := h.startTurn(t)

	// Cancel the whole operation while the first tool is running.
	select {
	case <-stub.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the tool never started")
	}
	h.cancelOperation()

	result := h.finishTurn(t, results)
	events := h.collectTurnEvents(t, nil)
	terminal := assertOneTerminalEvent(t, events)

	if result.Outcome != TurnOutcomeCanceled || terminal.Phase != TurnPhaseCanceled {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if len(stub.inputs) != 1 {
		t.Fatalf("a canceled turn ran the remaining calls: %v", stub.inputs)
	}
	// The generation itself succeeded: its response was complete. The turn ended
	// canceled, and the two outcomes stay distinct.
	if len(result.Generations) != 1 || result.Generations[0].State != GenerationStateSucceeded {
		t.Fatalf("generation outcomes = %+v", result.Generations)
	}
	if len(h.generator.askedHistory(1)) != 2 {
		t.Fatalf("the generation's history = %+v", h.generator.askedHistory(1))
	}
	history, _ := h.history.Messages()
	if len(history) != 5 {
		t.Fatalf("history after a canceled tool batch = %+v", history)
	}
	for index, id := range []string{"call_a", "call_b"} {
		response := history[index+3].Parts[0].(llms.ToolCallResponse)
		if response.ToolCallID != id {
			t.Fatalf("tool result %d does not match its call: %+v", index+1, response)
		}
		if !strings.Contains(response.Content, "context canceled") {
			t.Fatalf("tool result %d does not report the cancellation: %+v", index+1, response)
		}
	}
}

func TestTurnRunnerChecksCancellationBetweenRounds(t *testing.T) {
	stub := &cancelingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("working", "tool_calls", scriptedToolCall("call_a", "read", `{"filename":"a"}`)), nil
	}, stub)
	// The tool succeeds and then cancels the operation, so only the check between
	// rounds can end this turn: no further generation is asked for.
	stub.cancel = func() { h.cancelOperation() }
	results := h.startTurn(t)
	result := h.finishTurn(t, results)
	events := h.collectTurnEvents(t, nil)

	terminal := assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeCanceled || terminal.Phase != TurnPhaseCanceled {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if h.generator.callCount() != 1 {
		t.Fatalf("a canceled turn started another generation: %d calls", h.generator.callCount())
	}
	for _, event := range events {
		if event.Phase == TurnPhaseWaitingForModel {
			t.Fatalf("a canceled turn asked the provider for another round: %+v", event)
		}
	}
}

func TestTurnRunnerStopsAfterRepeatedToolFailures(t *testing.T) {
	stub := &recordingReadTool{fail: true}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("", "tool_calls", scriptedToolCall(fmt.Sprintf("call_%d", call), "read", `{"filename":"missing"}`)), nil
	}, stub)
	result := h.runTurn(t)
	events := h.collectTurnEvents(t, nil)

	terminal := assertOneTerminalEvent(t, events)
	if result.Outcome != TurnOutcomeFailed || !strings.Contains(terminal.Content, "three consecutive responses") {
		t.Fatalf("turn result = %+v, terminal = %+v", result, terminal)
	}
	if h.generator.callCount() != 3 {
		t.Fatalf("the tool failure limit allowed %d generations, want 3", h.generator.callCount())
	}
	if len(result.Generations) != 3 {
		t.Fatalf("generations = %+v", result.Generations)
	}
	for _, generation := range result.Generations {
		if generation.State != GenerationStateSucceeded {
			t.Fatalf("a round whose tools failed changed its generation outcome: %+v", generation)
		}
	}
	history, _ := h.history.Messages()
	if len(history) != 8 {
		t.Fatalf("every failing round must leave its call and its result: %+v", history)
	}
	if !strings.Contains(h.logs.String(), "Tool recovery limit reached") {
		t.Fatalf("the tool failure limit was not reported: %s", h.logs.String())
	}
}

func TestTurnRunnerCompletesWhenItsEventObserverIsClosed(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		var chunks []streamChunk
		for index := 0; index < 200; index++ {
			chunks = append(chunks, streamedText(fmt.Sprintf("chunk %d ", index)))
		}
		if err := streamChunks(ctx, opts, chunks...); err != nil {
			return nil, err
		}
		return scriptedCompletion("long answer", "stop"), nil
	})
	// The subscriber is never read, so the hub's bounded queue overflows and closes
	// that observer mid-turn. The turn's result must not depend on observation.
	result := h.runTurn(t)

	if result.Outcome != TurnOutcomeCompleted || result.Text != "long answer" {
		t.Fatalf("turn result after a closed observer = %+v", result)
	}
	delivered, terminals := 0, 0
	for event := range h.stream {
		delivered++
		if event.End {
			terminals++
		}
	}
	if terminals != 0 {
		t.Fatalf("the closed observer was still handed the turn's terminal event")
	}
	if delivered >= 200 {
		t.Fatalf("the overflowing observer kept receiving: %d events delivered", delivered)
	}
}

func TestTurnRunnerJoinsItsOwnWorkWithoutAnEventReceiver(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		// No activity is recorded, so the idle monitor starts a provider probe
		// while this generation is still running.
		<-ctx.Done()
		return nil, ctx.Err()
	})
	h.unsubscribe()
	h.input.Policy.Monitor = TurnMonitorOptions{
		IdleWarningAfter:    10 * time.Millisecond,
		PingDelayAfterIdle:  0,
		MinimumPingInterval: time.Millisecond,
	}
	// The probe outlives the cancellation, so the runner's join is what holds the
	// turn open: canceling while the probe is in flight proves the join happened.
	h.lifecycle.pingDelay = 200 * time.Millisecond

	results := h.startTurn(t)
	go func() {
		time.Sleep(60 * time.Millisecond)
		h.cancelOperation()
	}()
	result := h.finishTurn(t, results)

	if result.Outcome != TurnOutcomeCanceled {
		t.Fatalf("turn result = %+v", result)
	}
	if h.lifecycle.pingCalls.Load() == 0 {
		t.Fatal("the turn started no monitor probe to join")
	}
	select {
	case <-h.lifecycle.pingDone:
	case <-time.After(time.Second):
		t.Fatal("the turn returned while its monitor's provider probe was still running")
	}
}

func TestTurnRunnerReleasesEveryRoundContextAndKeepsTheOperationInstalled(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		if call == 1 {
			return scriptedCompletion("working", "tool_calls", scriptedToolCall("call_a", "read", `{"filename":"a"}`)), nil
		}
		return scriptedCompletion("done", "stop"), nil
	}, stub)
	result := h.runTurn(t)
	assertOneTerminalEvent(t, h.collectTurnEvents(t, nil))

	if h.operationCtx.Err() != nil {
		t.Fatalf("the runner canceled the caller's operation context: %v", h.operationCtx.Err())
	}
	contexts := h.generator.roundContexts()
	if len(contexts) != 2 {
		t.Fatalf("round contexts = %d, want 2", len(contexts))
	}
	for index, ctx := range contexts {
		if ctx.Err() == nil {
			t.Fatalf("round %d left its generation context running", index+1)
		}
	}
	if result.Outcome != TurnOutcomeCompleted {
		t.Fatalf("turn result = %+v", result)
	}
}

func TestTurnRunnerRefusesAnIncompleteTurnInput(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("unused", "stop"), nil
	})
	tests := []struct {
		name  string
		input TurnInput
	}{
		{"no turn ID", TurnInput{Model: h.input.Model, History: h.input.History, Tools: h.input.Tools}},
		{"no history", TurnInput{TurnID: "turn-one", Model: h.input.Model, Tools: h.input.Tools}},
		{"no tools", TurnInput{TurnID: "turn-one", Model: h.input.Model, History: h.input.History}},
		{"a monitor policy it cannot drive", TurnInput{
			TurnID:  "turn-one",
			Model:   h.input.Model,
			History: h.input.History,
			Tools:   h.input.Tools,
			Policy:  TurnPolicy{UnfinishedToken: "[UNFINISHED]", Monitor: TurnMonitorOptions{IdleWarningAfter: 0, MinimumPingInterval: 0}},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := h.runner.RunTurn(context.Background(), test.input, h.sink)
			if err == nil {
				t.Fatalf("the runner accepted an input with %s: %+v", test.name, result)
			}
			if result.Outcome != "" || result.TurnID != "" {
				t.Fatalf("a turn that never ran reported %+v", result)
			}
			select {
			case event := <-h.stream:
				t.Fatalf("a refused turn published an event: %+v", event)
			default:
			}
		})
	}
}

// TestAgentIntakeEndsATurnTheRunnerRefused pins the intake half of the
// terminal-event contract. RunTurn publishes nothing when it refuses a turn, so the
// intake publishes the one terminal event of the turn it was asked to run: an
// observer that named a turn and never sees it end keeps that turn open forever. The
// intake also has to release the operation boundary it took for the refused turn,
// which is what lets the second turn run at all and lets Run finish its cleanup.
func TestAgentIntakeEndsATurnTheRunnerRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var logs bytes.Buffer
	a := NewAgent(WithContext(ctx), WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
	// Monitor timings out of range are a wiring mistake the runner can only refuse:
	// it cannot watch its own generations with them. Reaching the refusal through the
	// definition keeps the real intake on the path the test pins.
	a.updateDefinition(func(definition *AgentDefinition) {
		definition.Monitor = TurnMonitorOptions{}
	})
	stream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { defer close(done); a.Run() }()

	for _, turnID := range []string{"refused-turn-one", "refused-turn-two"} {
		if err := a.Send(&Request{Content: "a turn the runner refuses", TurnID: turnID}); err != nil {
			t.Fatal(err)
		}
		var events []*Event
	waitForTerminal:
		for {
			select {
			case event := <-stream:
				if event.Kind != EventKindTurn {
					continue
				}
				if event.TurnID != turnID {
					t.Fatalf("the intake published an event for another turn: %+v", event)
				}
				events = append(events, event)
				if event.End {
					break waitForTerminal
				}
			case <-ctx.Done():
				t.Fatalf("the intake published no terminal event for %s: %s", turnID, describeTurnEvents(events))
			}
		}
		if len(events) != 1 {
			t.Fatalf("the refused turn %s published %d events, want its one terminal event only: %s", turnID, len(events), describeTurnEvents(events))
		}
		terminal := events[0]
		if terminal.Type != EventTypeError || terminal.Phase != TurnPhaseFailed || !terminal.End {
			t.Fatalf("the refused turn %s ended with %+v", turnID, terminal)
		}
		if !strings.HasPrefix(terminal.Content, "[Turn failed: ") || terminal.Detail == "" {
			t.Fatalf("the refused turn %s reported %+v", turnID, terminal)
		}
	}

	// Nothing else was published for either refused turn.
	quiet := time.After(100 * time.Millisecond)
drain:
	for {
		select {
		case event, ok := <-stream:
			if !ok {
				break drain
			}
			if event.Kind == EventKindTurn {
				t.Fatalf("the intake published an extra turn event after the refused turns: %+v", event)
			}
		case <-quiet:
			break drain
		}
	}

	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the intake never finished cleanup after a refused turn: it still holds the operation boundary")
	}
	if count := strings.Count(logs.String(), "Turn could not run"); count != 2 {
		t.Fatalf("the intake reported %d refused turns, want 2: %s", count, logs.String())
	}
}

func TestTurnRunnerReportsTheLastCommittedAssistantTextWhenALaterGenerationAddsNothing(t *testing.T) {
	stub := &recordingReadTool{}
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		if call == 1 {
			if err := streamChunks(ctx, opts, streamedText("reading the file")); err != nil {
				return nil, err
			}
			return scriptedCompletion("reading the file", "tool_calls", scriptedToolCall("call_a", "read", `{"filename":"a"}`)), nil
		}
		// A provider that answers the tool result with no content and no tool call:
		// the turn is over, and the text its result reports is the one the turn last
		// committed, not an empty answer.
		return scriptedCompletion("", "stop"), nil
	}, stub)
	result := h.runTurn(t)
	terminal := assertOneTerminalEvent(t, h.collectTurnEvents(t, nil))

	if result.Outcome != TurnOutcomeCompleted || result.Text != "reading the file" {
		t.Fatalf("turn result = %+v", result)
	}
	if terminal.Type != EventTypeOperation || terminal.Content != "" || terminal.Phase != TurnPhaseCompleted {
		t.Fatalf("the terminal event of an empty final answer = %+v", terminal)
	}
	// The empty answer committed nothing: the conversation is still the one the
	// tool round left.
	messages, _, _ := h.history.Snapshot()
	if len(messages) != 4 {
		t.Fatalf("the turn committed %d messages, want system, user, assistant, tool result: %+v", len(messages), messages)
	}
	if messages[2].Role != llms.ChatMessageTypeAI || len(messages[2].Parts) != 2 {
		t.Fatalf("the committed assistant message = %+v", messages[2])
	}
	if text, ok := messages[2].Parts[0].(llms.TextContent); !ok || text.Text != "reading the file" {
		t.Fatalf("the committed assistant text = %+v", messages[2].Parts[0])
	}
}

// TestTurnRunnerCompletionPathRefusesASecondTerminalOutcome drives the completion
// path twice on one turn execution. The round loop stops at the first completion, so
// only a broken caller can complete a turn twice, and what it tries to complete with
// must not reach the result or the event stream.
func TestTurnRunnerCompletionPathRefusesASecondTerminalOutcome(t *testing.T) {
	h := newTurnHarness(t, func(ctx context.Context, call int, opts *llms.CallOptions) (*llms.ContentResponse, error) {
		return scriptedCompletion("unused", "stop"), nil
	})
	turn := &turnExecution{
		runner: h.runner,
		input:  h.input,
		sink:   h.sink,
		result: TurnResult{TurnID: h.input.TurnID},
	}
	first := turn.complete(turn.beginGeneration(), turnTerminal{
		outcome:   TurnOutcomeCompleted,
		eventType: EventTypeOperation,
		phase:     TurnPhaseCompleted,
	})
	second := turn.complete(turn.beginGeneration(), turnTerminal{
		outcome:         TurnOutcomeFailed,
		eventType:       EventTypeError,
		content:         "[Turn failed: a second completion]",
		phase:           TurnPhaseFailed,
		detail:          "a second completion",
		generationState: GenerationStateFailed,
	})
	if first != roundEnded || second != roundEnded {
		t.Fatalf("completion results = %v then %v", first, second)
	}

	terminal := assertOneTerminalEvent(t, h.collectTurnEvents(t, nil))
	if terminal.Type != EventTypeOperation || terminal.Phase != TurnPhaseCompleted {
		t.Fatalf("the refused completion replaced the turn's terminal event: %+v", terminal)
	}
	if turn.result.Outcome != TurnOutcomeCompleted || turn.result.Phase != TurnPhaseCompleted || turn.result.Detail != "" {
		t.Fatalf("the refused completion overwrote the turn result: %+v", turn.result)
	}
	if len(turn.result.Generations) != 2 || turn.result.Generations[1].State != "" {
		t.Fatalf("the refused completion recorded a generation: %+v", turn.result.Generations)
	}
	if !strings.Contains(h.logs.String(), "Turn completed more than once") {
		t.Fatalf("the refused completion was not reported: %s", h.logs.String())
	}
}
