package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/tmc/langchaingo/llms"
)

func TestEstimateContextUsageInvariant(t *testing.T) {
	tools := []llms.Tool{
		{
			Type: "function",
			Function: &llms.FunctionDefinition{
				Name:        "read_file",
				Description: "Read a file from disk",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
				},
			},
		},
		{
			Type: "function",
			Function: &llms.FunctionDefinition{
				Name:        "bash",
				Description: "Run a shell command",
			},
		},
	}

	cases := []struct {
		name     string
		messages []llms.MessageContent
		tools    []llms.Tool
	}{
		{
			name:     "empty_nil_tools",
			messages: nil,
			tools:    nil,
		},
		{
			name:     "empty_slice_tools",
			messages: []llms.MessageContent{},
			tools:    []llms.Tool{},
		},
		{
			name: "full_conversation_with_tools",
			messages: []llms.MessageContent{
				llms.TextParts(llms.ChatMessageTypeSystem, "You are a helpful coding assistant."),
				llms.TextParts(llms.ChatMessageTypeHuman, "Please inspect main.go"),
				{
					Role: llms.ChatMessageTypeAI,
					Parts: []llms.ContentPart{
						llms.TextContent{Text: "Let me read main.go."},
						llms.ToolCall{
							ID:   "call-1",
							Type: "function",
							FunctionCall: &llms.FunctionCall{
								Name:      "read_file",
								Arguments: `{"path":"main.go"}`,
							},
						},
					},
				},
				{
					Role: llms.ChatMessageTypeTool,
					Parts: []llms.ContentPart{
						llms.ToolCallResponse{
							ToolCallID: "call-1",
							Name:       "read_file",
							Content:    "package main\nfunc main() {}\n",
						},
					},
				},
				llms.TextParts(llms.ChatMessageTypeAI, "Here is what main.go contains."),
				llms.TextParts(llms.ChatMessageTypeGeneric, "Generic note"),
			},
			tools: tools,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantTotal := EstimateTokens(tc.messages, tc.tools)
			got := EstimateContextUsage(tc.messages, tc.tools)
			if got.TotalTokens != wantTotal {
				t.Fatalf("TotalTokens = %d, want EstimateTokens = %d", got.TotalTokens, wantTotal)
			}
			sum := got.SystemTokens + got.ToolSchemaTokens + got.UserTokens + got.AssistantTokens + got.ToolIOTokens
			if sum != got.TotalTokens {
				t.Fatalf("category sum = %d != TotalTokens = %d (snap=%+v)", sum, got.TotalTokens, got)
			}
			if !got.Estimated {
				t.Fatal("Estimated = false, want true")
			}
			if got.MessageCount != len(tc.messages) {
				t.Fatalf("MessageCount = %d, want %d", got.MessageCount, len(tc.messages))
			}
			if got.ToolSchemaCount != len(tc.tools) {
				t.Fatalf("ToolSchemaCount = %d, want %d", got.ToolSchemaCount, len(tc.tools))
			}
		})
	}

	full := EstimateContextUsage(cases[2].messages, cases[2].tools)
	if full.SystemTokens == 0 || full.ToolSchemaTokens == 0 || full.UserTokens == 0 || full.AssistantTokens == 0 || full.ToolIOTokens == 0 {
		t.Fatalf("expected all category buckets populated: %+v", full)
	}
	if full.UserCount != 1 || full.AssistantCount != 2 || full.ToolCallCount != 1 {
		t.Fatalf("unexpected counts: user=%d assistant=%d toolCalls=%d", full.UserCount, full.AssistantCount, full.ToolCallCount)
	}
}

func TestAgentContextUsageConcurrentWhileRunning(t *testing.T) {
	ag := NewAgent(WithSystemPrompt("You are a race-free test assistant."))
	ag.sess.AppendUserPrompt("hello world")

	var wg sync.WaitGroup
	// Mutate session messages concurrently while polling ContextUsage.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			ag.sess.AppendUserPrompt("concurrent prompt")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			usage := ag.ContextUsage(context.Background())
			if !usage.Estimated {
				t.Errorf("usage.Estimated = false")
			}
			if usage.TotalTokens <= 0 {
				t.Errorf("usage.TotalTokens = %d, want > 0", usage.TotalTokens)
			}
			sum := usage.SystemTokens + usage.ToolSchemaTokens + usage.UserTokens + usage.AssistantTokens + usage.ToolIOTokens
			if sum != usage.TotalTokens {
				t.Errorf("category sum %d != TotalTokens %d", sum, usage.TotalTokens)
			}
		}
	}()
	wg.Wait()
}
