package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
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
