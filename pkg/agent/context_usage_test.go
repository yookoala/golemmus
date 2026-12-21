package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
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
		messages []session.Message
		tools    []llms.Tool
	}{
		{
			name:     "empty_nil_tools",
			messages: nil,
			tools:    nil,
		},
		{
			name:     "empty_slice_tools",
			messages: []session.Message{},
			tools:    []llms.Tool{},
		},
		{
			name: "full_conversation_with_tools_and_reasoning",
			messages: []session.Message{
				session.TextMessage(session.RoleSystem, "You are a helpful coding assistant."),
				session.TextMessage(session.RoleUser, "Please inspect main.go"),
				{
					Role: session.RoleAssistant,
					Parts: []session.Part{
						session.ReasoningPart{Text: "I should read main.go first.", Provider: "p1", Model: "m1"},
						session.TextPart{Text: "Let me read main.go."},
						session.ToolCallPart{
							ID:        "call-1",
							Type:      "function",
							Name:      "read_file",
							Arguments: `{"path":"main.go"}`,
						},
					},
				},
				{
					Role: session.RoleTool,
					Parts: []session.Part{
						session.ToolResultPart{
							ToolCallID: "call-1",
							Name:       "read_file",
							Content:    "package main\nfunc main() {}\n",
						},
					},
				},
				session.TextMessage(session.RoleAssistant, "Here is what main.go contains."),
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
			sum := got.SystemTokens + got.ToolSchemaTokens + got.UserTokens + got.AssistantTokens + got.ReasoningTokens + got.ToolIOTokens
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
	if full.SystemTokens == 0 || full.ToolSchemaTokens == 0 || full.UserTokens == 0 || full.AssistantTokens == 0 || full.ReasoningTokens == 0 || full.ToolIOTokens == 0 {
		t.Fatalf("expected all 6 category buckets populated: %+v", full)
	}
	if full.UserCount != 1 || full.AssistantCount != 2 || full.ToolCallCount != 1 {
		t.Fatalf("unexpected counts: user=%d assistant=%d toolCalls=%d", full.UserCount, full.AssistantCount, full.ToolCallCount)
	}
}

func TestEstimateContextUsageForPolicyRespectsRetentionAndModel(t *testing.T) {
	messages := []session.Message{
		session.TextMessage(session.RoleSystem, "sys"),
		session.TextMessage(session.RoleUser, "turn 1"),
		{
			Role: session.RoleAssistant,
			Parts: []session.Part{
				session.ReasoningPart{Text: "turn 1 reasoning tokens here", Provider: "p1", Model: "m1"},
				session.TextPart{Text: "turn 1 answer"},
			},
		},
		session.TextMessage(session.RoleUser, "turn 2"), // lastUserIndex = 3
		{
			Role: session.RoleAssistant,
			Parts: []session.Part{
				session.ReasoningPart{Text: "turn 2 reasoning", Provider: "p1", Model: "m1"},
				session.TextPart{Text: "turn 2 answer"},
			},
		},
	}

	full := EstimateContextUsageForPolicy(messages, nil, 3, provider.ReasoningRetentionFullHistory, "p1", "m1")
	intra := EstimateContextUsageForPolicy(messages, nil, 3, provider.ReasoningRetentionIntraTurnOnly, "p1", "m1")
	discarded := EstimateContextUsageForPolicy(messages, nil, 3, provider.ReasoningRetentionDiscarded, "p1", "m1")
	otherModel := EstimateContextUsageForPolicy(messages, nil, 3, provider.ReasoningRetentionFullHistory, "p1", "m2")

	if discarded.ReasoningTokens != 0 {
		t.Fatalf("discarded ReasoningTokens = %d, want 0", discarded.ReasoningTokens)
	}
	if otherModel.ReasoningTokens != 0 {
		t.Fatalf("otherModel ReasoningTokens = %d, want 0", otherModel.ReasoningTokens)
	}
	if intra.ReasoningTokens <= 0 || intra.ReasoningTokens >= full.ReasoningTokens {
		t.Fatalf("expected 0 < intra(%d) < full(%d)", intra.ReasoningTokens, full.ReasoningTokens)
	}
	for _, snap := range []ContextUsageSnapshot{full, intra, discarded, otherModel} {
		sum := snap.SystemTokens + snap.ToolSchemaTokens + snap.UserTokens + snap.AssistantTokens + snap.ReasoningTokens + snap.ToolIOTokens
		if sum != snap.TotalTokens {
			t.Fatalf("6-bucket sum %d != TotalTokens %d", sum, snap.TotalTokens)
		}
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
			sum := usage.SystemTokens + usage.ToolSchemaTokens + usage.UserTokens + usage.AssistantTokens + usage.ReasoningTokens + usage.ToolIOTokens
			if sum != usage.TotalTokens {
				t.Errorf("category sum %d != TotalTokens %d", sum, usage.TotalTokens)
			}
		}
	}()
	wg.Wait()
}
