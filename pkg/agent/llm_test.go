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
	"sync/atomic"
	"testing"
	"time"

	sasha "github.com/sashabaranov/go-openai"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

func TestStreamAssemblesAllCallsAndContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"choices":[{"delta":{"content":"Reading.","reasoning_content":"private reasoning","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_","arguments":"{\"filename\":"}},{"index":1,"id":"call_b","type":"function","function":{"name":"read_file","arguments":"{\"filename\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"b\"}"}},{"index":0,"function":{"name":"file","arguments":"\"a\"}"}}]},"finish_reason":"tool_calls"}]}`,
		} {
			fmt.Fprintf(writer, "data: %s\n\n", chunk)
		}
		fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()
	var text, reasoning string
	var metadata []StreamToolCallInfo
	response, err := NewCustomOpenAILLM("dummy", server.URL, "test").GenerateContent(context.Background(), nil,
		llms.WithStreamingFunc(func(ctx context.Context, chunk []byte) error {
			switch ctx.Value(StreamContextKey) {
			case StreamContentTypeText:
				text += string(chunk)
			case StreamContentTypeReasoning:
				reasoning += string(chunk)
			case StreamContentTypeToolCall:
				metadata = append(metadata, ctx.Value(StreamToolCallKey).(StreamToolCallInfo))
			}
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	choice := response.Choices[0]
	if choice.Content != "Reading." || text != choice.Content || reasoning != "private reasoning" || choice.StopReason != "tool_calls" {
		t.Fatalf("incorrect response: %+v, text=%q, reasoning=%q", choice, text, reasoning)
	}
	if len(choice.ToolCalls) != 2 || len(metadata) != 4 {
		t.Fatalf("lost streamed calls: %+v, metadata=%+v", choice.ToolCalls, metadata)
	}
	for index, filename := range []string{"a", "b"} {
		call := choice.ToolCalls[index]
		if call.FunctionCall.Name != "read_file" || call.FunctionCall.Arguments != fmt.Sprintf(`{"filename":%q}`, filename) {
			t.Fatalf("incorrect call: %+v", call)
		}
	}
}

func TestStreamRejectsMissingFinishReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	_, err := NewCustomOpenAILLM("dummy", server.URL, "test").GenerateContent(context.Background(), nil,
		llms.WithStreamingFunc(func(context.Context, []byte) error { return nil }))
	if err == nil || !strings.Contains(err.Error(), "finish reason") {
		t.Fatalf("expected incomplete stream error, got %v", err)
	}
}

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
	generator := openAICompactionGenerator{model: NewCustomOpenAILLM("dummy", server.URL, "test")}
	summary, err := generator.Generate(context.Background(), "private compaction system", "source transcript")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "summary" {
		t.Fatalf("summary = %q", summary)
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

func runTestAgentTurn(t *testing.T, handler http.HandlerFunc, stub tool.Tool, onEvent func(*Agent, *Event), requestedTurnID ...string) ([]*Event, []llms.MessageContent, string) {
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
				return events, a.messages, logs.String()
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
			second := testCall("call_b", "read_file", `{"filename":"b"}`)
			second["index"] = 1
			writeTestCompletion(writer, map[string]any{"content": "Reading files.", "reasoning_content": "private thought", "tool_calls": []any{
				testCall("call_a", "read_file", `{"filename":"a"}`), second,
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
	if assistant.Content != "Reading files." || len(assistant.ToolCalls) != 2 || assistant.ReasoningContent != "" {
		t.Fatalf("contaminated assistant history: %+v", assistant)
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
		if starts[callID].Name != "read_file" || starts[callID].Arguments != arguments || starts[callID].Intent != wantIntent {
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
		{"missing ID", map[string]any{"tool_calls": []any{testCall("", "read_file", `{}`)}}, "tool_calls", "missing or duplicate"},
		{"duplicate ID", map[string]any{"tool_calls": []any{testCall("same", "read_file", `{}`), map[string]any{"index": 1, "id": "same", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{}`}}}}, "tool_calls", "missing or duplicate"},
		{"unknown tool", map[string]any{"tool_calls": []any{testCall("call_a", "unknown", `{}`)}}, "tool_calls", "unknown tool"},
		{"partial arguments", map[string]any{"tool_calls": []any{testCall("call_a", "read_file", `{"filename":`)}}, "tool_calls", "complete JSON object"},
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
				if message.Role == llms.ChatMessageTypeAI || message.Role == llms.ChatMessageTypeTool {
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
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("good", "READ_FILE", `{"filename":"a"}`)}}, "tool_calls")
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
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("call_a", "read_file", `{"filename":"a"}`)}}, reason)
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
		id := fmt.Sprintf("call_%d", requests.Add(1))
		writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall(id, "read_file", `{"filename":"missing"}`)}}, "tool_calls")
	}, stub, nil)
	var structuredFailures int
	for _, event := range events {
		if event.ToolCall != nil && event.ToolCall.State == ToolCallStateFailed && event.ToolCall.Error == "file not found" && strings.Contains(event.ToolCall.Result, "file not found") {
			structuredFailures++
			if event.Content != "" || event.ToolCall.Intent != `Read file "missing"` {
				t.Errorf("tool failure duplicated or lost intent: %+v", event)
			}
		}
	}
	if structuredFailures != 3 || len(stub.inputs) != 3 || len(stub.describeInputs) != 3 || events[len(events)-1].Phase != TurnPhaseFailed || !strings.Contains(logs, "Tool execution failed") {
		t.Fatalf("tool errors not handled: structured=%d calls=%v descriptions=%v logs=%s", structuredFailures, stub.inputs, stub.describeInputs, logs)
	}
	result := history[len(history)-1].Parts[0].(llms.ToolCallResponse)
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
		fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"private thought\",\"content\":\"partial text\",\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"filename\\\":\"}}]}}]}\n\n")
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
	last := history[len(history)-1].Parts[0].(llms.TextContent).Text
	if last != "partial text[UNFINISHED]" {
		t.Fatalf("contaminated cancellation history: %q", last)
	}
}

func TestAgentCancellationDuringToolSkipsRemainingCalls(t *testing.T) {
	stub := &recordingReadTool{started: make(chan struct{})}
	events, history, _ := runTestAgentTurn(t, func(writer http.ResponseWriter, request *http.Request) {
		second := testCall("call_b", "read_file", `{"filename":"b"}`)
		second["index"] = 1
		writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("call_a", "read_file", `{"filename":"a"}`), second}}, "tool_calls")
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
		result := message.Parts[0].(llms.ToolCallResponse)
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
