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
