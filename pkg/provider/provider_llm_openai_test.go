package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
)

func TestStreamAssemblesAllCallsAndContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"choices":[{"delta":{"content":"Reading.","reasoning_content":"private reasoning","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"re","arguments":"{\"filename\":"}},{"index":1,"id":"call_b","type":"function","function":{"name":"read","arguments":"{\"filename\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"b\"}"}},{"index":0,"function":{"name":"ad","arguments":"\"a\"}"}}]},"finish_reason":"tool_calls"}]}`,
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
		if call.FunctionCall.Name != "read" || call.FunctionCall.Arguments != fmt.Sprintf(`{"filename":%q}`, filename) {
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

func TestNewCustomOpenAILLMAttachesHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		got = request.Header.Clone()
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	llm := NewCustomOpenAILLM("dummy", server.URL, "test",
		map[string]string{"Editor-Version": "vscode/1.87.2"},
		map[string]string{"Editor-Version": "vscode/1.90.0", "Copilot-Integration-Id": "vscode-chat"},
	)
	if _, err := llm.GenerateContent(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got.Get("Editor-Version") != "vscode/1.90.0" {
		t.Errorf("Editor-Version = %q, want the later header map to win", got.Get("Editor-Version"))
	}
	if got.Get("Copilot-Integration-Id") != "vscode-chat" {
		t.Errorf("Copilot-Integration-Id = %q, want vscode-chat", got.Get("Copilot-Integration-Id"))
	}
	if got.Get("Authorization") != "Bearer dummy" {
		t.Errorf("Authorization = %q, want the usual bearer auth", got.Get("Authorization"))
	}

	// Without headers the transport stays untouched.
	plain := NewCustomOpenAILLM("dummy", server.URL, "test")
	if _, err := plain.GenerateContent(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got.Get("Editor-Version") != "" {
		t.Errorf("Editor-Version = %q, want absent for a headerless client", got.Get("Editor-Version"))
	}
}

func TestRequestProgressReportsSendingThenWaitingResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()

	type progressEvent struct {
		stage RequestStage
		bytes int64
	}
	var events []progressEvent
	ctx := WithRequestProgress(context.Background(), func(stage RequestStage, contentBytes int64) {
		events = append(events, progressEvent{stage: stage, bytes: contentBytes})
	})

	_, err := NewCustomOpenAILLM("dummy", server.URL, "test").GenerateContent(ctx, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, "hello world"),
	}, llms.WithStreamingFunc(func(context.Context, []byte) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("progress events = %+v, want 2 (Sending then WaitingResponse)", events)
	}
	if events[0].stage != RequestStageSending || events[0].bytes <= 0 {
		t.Fatalf("first event = %+v, want Sending with positive bytes", events[0])
	}
	if events[1].stage != RequestStageWaitingResponse {
		t.Fatalf("second event = %+v, want WaitingResponse", events[1])
	}
}

func TestStreamEmitsToolNameBeforeArgumentsArrive(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"a.txt\"}"}}]},"finish_reason":"tool_calls"}]}`,
		} {
			fmt.Fprintf(writer, "data: %s\n\n", chunk)
		}
		fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()

	type observed struct {
		info  StreamToolCallInfo
		chunk string
	}
	var got []observed
	_, err := NewCustomOpenAILLM("dummy", server.URL, "test").GenerateContent(context.Background(), nil,
		llms.WithStreamingFunc(func(ctx context.Context, chunk []byte) error {
			if ctx.Value(StreamContextKey) == StreamContentTypeToolCall {
				got = append(got, observed{
					info:  ctx.Value(StreamToolCallKey).(StreamToolCallInfo),
					chunk: string(chunk),
				})
			}
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("observed tool-call stream frames = %+v, want 2", got)
	}
	if got[0].info.Name != "write_file" || got[0].chunk != "" {
		t.Fatalf("first frame = %+v, want name=write_file with empty chunk", got[0])
	}
	if got[1].info.Name != "write_file" || got[1].chunk != `{"path":"a.txt"}` {
		t.Fatalf("second frame = %+v, want name=write_file with args chunk", got[1])
	}
}

func TestGenerateChatSerializesReasoningContentWhenPresentAndOmitsWhenEmpty(t *testing.T) {
	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var err error
		capturedBody, err = io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"choices":[{"message":{"role":"assistant","content":"done","reasoning_content":"fresh thought"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	msgs := []session.Message{
		session.TextMessage(session.RoleSystem, "sys"),
		session.TextMessage(session.RoleUser, "q1"),
		{
			Role: session.RoleAssistant,
			Parts: []session.Part{
				session.ReasoningPart{Text: "first thought", Provider: "p", Model: "m"},
				session.TextPart{Text: "a1"},
			},
		},
		session.TextMessage(session.RoleUser, "q2"),
		{
			Role: session.RoleAssistant,
			Parts: []session.Part{
				session.TextPart{Text: "a2 without reasoning"},
			},
		},
	}

	resp, err := NewCustomOpenAILLM("dummy", server.URL, "m").GenerateChat(context.Background(), msgs)
	if err != nil {
		t.Fatalf("GenerateChat: %v", err)
	}
	if resp == nil || len(resp.Choices) != 1 || resp.Choices[0].ReasoningContent != "fresh thought" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	var payload struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if len(payload.Messages) != 5 {
		t.Fatalf("len(messages) = %d, want 5", len(payload.Messages))
	}
	if got := payload.Messages[2]["reasoning_content"]; got != "first thought" {
		t.Fatalf("assistant[2].reasoning_content = %#v, want %q", got, "first thought")
	}
	if _, exists := payload.Messages[4]["reasoning_content"]; exists {
		t.Fatalf("assistant[4] unexpectedly included reasoning_content: %#v", payload.Messages[4])
	}
}

func TestProviderConfigResolveReasoningRetention(t *testing.T) {
	// Default when unset
	cfg := ProviderConfig{Type: "openai"}
	got, err := cfg.ResolveReasoningRetention("m1")
	if err != nil || got != ReasoningRetentionFullHistory {
		t.Fatalf("default = (%q, %v), want (%q, nil)", got, err, ReasoningRetentionFullHistory)
	}

	// Provider override
	cfg.ReasoningRetention = "intra-turn-only"
	got, err = cfg.ResolveReasoningRetention("m1")
	if err != nil || got != ReasoningRetentionIntraTurnOnly {
		t.Fatalf("provider override = (%q, %v), want (%q, nil)", got, err, ReasoningRetentionIntraTurnOnly)
	}

	// Model override beats provider override
	cfg.ModelOptions = map[string]ModelOptionConfig{
		"m1": {ReasoningRetention: "discarded"},
		"m2": {ReasoningRetention: "full-history"},
	}
	got, err = cfg.ResolveReasoningRetention("m1")
	if err != nil || got != ReasoningRetentionDiscarded {
		t.Fatalf("model override m1 = (%q, %v), want (%q, nil)", got, err, ReasoningRetentionDiscarded)
	}
	got, err = cfg.ResolveReasoningRetention("m2")
	if err != nil || got != ReasoningRetentionFullHistory {
		t.Fatalf("model override m2 = (%q, %v), want (%q, nil)", got, err, ReasoningRetentionFullHistory)
	}
	got, err = cfg.ResolveReasoningRetention("m3")
	if err != nil || got != ReasoningRetentionIntraTurnOnly {
		t.Fatalf("fallback to provider for m3 = (%q, %v), want (%q, nil)", got, err, ReasoningRetentionIntraTurnOnly)
	}

	// Invalid value rejected
	cfg.ModelOptions["bad"] = ModelOptionConfig{ReasoningRetention: "never"}
	if _, err := cfg.ResolveReasoningRetention("bad"); err == nil {
		t.Fatal("expected error for invalid model reasoning_retention")
	}
	if err := cfg.ValidateReasoningRetention(); err == nil {
		t.Fatal("expected ValidateReasoningRetention error for invalid model option")
	}
}

func TestGenerateChatStreamCancelUnblocksBlockedRecv(t *testing.T) {
	serverCanceled := make(chan struct{})
	serverRelease := make(chan struct{})
	defer close(serverRelease)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-request.Context().Done():
			close(serverCanceled)
		case <-serverRelease:
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotFirstChunk := make(chan struct{}, 1)
	var cancelAt atomic.Int64
	go func() {
		<-gotFirstChunk
		// Give GenerateChat time to re-enter stream.Recv() and block on the network.
		time.Sleep(20 * time.Millisecond)
		cancelAt.Store(time.Now().UnixNano())
		cancel()
	}()

	var chunks []string
	_, err := NewCustomOpenAILLM("dummy", server.URL, "test").GenerateChat(ctx, []session.Message{
		session.TextMessage(session.RoleUser, "hello"),
	}, llms.WithStreamingFunc(func(_ context.Context, chunk []byte) error {
		chunks = append(chunks, string(chunk))
		select {
		case gotFirstChunk <- struct{}{}:
		default:
		}
		return nil
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GenerateChat err = %v, want context.Canceled", err)
	}
	elapsed := time.Since(time.Unix(0, cancelAt.Load()))
	if elapsed > 500*time.Millisecond {
		t.Fatalf("GenerateChat took %s after cancel, want < 500ms", elapsed)
	}
	if len(chunks) != 1 || chunks[0] != "first" {
		t.Fatalf("chunks = %q, want [\"first\"]", chunks)
	}
	select {
	case <-serverCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("server request context was not canceled promptly after client cancel")
	}
}

func TestGenerateChatStreamCancelDropsBufferedSSEChunks(t *testing.T) {
	var burst strings.Builder
	for i := 0; i < 64; i++ {
		fmt.Fprintf(&burst, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk-%d\"}}]}\n\n", i)
	}
	burst.WriteString("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	burst.WriteString("data: [DONE]\n\n")
	payload := burst.String()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, payload)
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls int
	var received []string
	_, err := NewCustomOpenAILLM("dummy", server.URL, "test").GenerateChat(ctx, []session.Message{
		session.TextMessage(session.RoleUser, "hello"),
	}, llms.WithStreamingFunc(func(_ context.Context, chunk []byte) error {
		calls++
		received = append(received, string(chunk))
		if calls == 1 {
			cancel()
		}
		// Return nil so GenerateChat's own ctx.Err() checks must stop buffered emission.
		return nil
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GenerateChat err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("StreamingFunc calls = %d (received=%q), want 1 (zero buffered chunks emitted after cancel)", calls, received)
	}
}
