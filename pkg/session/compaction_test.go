package session

import (
	"testing"

	"github.com/tmc/langchaingo/llms"
)

func TestSegmentAndAssembleConversationPreservesLatestPrompt(t *testing.T) {
	originalSystem := llms.TextParts(llms.ChatMessageTypeSystem, "original system")
	firstPrompt := llms.TextParts(llms.ChatMessageTypeHuman, "first request")
	assistant := llms.TextParts(llms.ChatMessageTypeAI, "earlier work")
	lastPrompt := llms.MessageContent{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "  exact\nrequest  "}}}
	recovery := llms.TextParts(llms.ChatMessageTypeHuman, "internal correction; not the user prompt")
	messages := []llms.MessageContent{originalSystem, firstPrompt, assistant, lastPrompt, recovery}

	system, input, err := SegmentConversation(messages, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(input.BeforeLastUser) != 2 || len(input.AfterLastUser) != 1 {
		t.Fatalf("segments = before %d, after %d", len(input.BeforeLastUser), len(input.AfterLastUser))
	}
	result := CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}
	got, promptIndex, err := AssembleCompactedHistory(system, input, result)
	if err != nil {
		t.Fatal(err)
	}
	if promptIndex != 2 || len(got) != 4 {
		t.Fatalf("compacted history length/index = %d/%d", len(got), promptIndex)
	}
	if got[0].Parts[0].(llms.TextContent).Text != "original system" || got[1].Role != llms.ChatMessageTypeSystem || got[1].Parts[0].(llms.TextContent).Text != "prior summary" {
		t.Fatalf("system messages changed: %+v", got[:2])
	}
	if got[2].Role != lastPrompt.Role || got[2].Parts[0].(llms.TextContent).Text != "  exact\nrequest  " {
		t.Fatalf("latest prompt changed: %+v", got[2])
	}
	if got[3].Role != llms.ChatMessageTypeAI || got[3].Parts[0].(llms.TextContent).Text != "work summary" {
		t.Fatalf("post-prompt summary role/content = %+v", got[3])
	}
}

func TestCompactionClonesNestedMessageData(t *testing.T) {
	call := llms.ToolCall{ID: "call", FunctionCall: &llms.FunctionCall{Name: "read_file", Arguments: "{}"}}
	messages := []llms.MessageContent{{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{call}}}
	cloned := CloneMessages(messages)
	clonedCall := cloned[0].Parts[0].(llms.ToolCall)
	clonedCall.FunctionCall.Name = "changed"
	cloned[0].Parts[0] = clonedCall
	if messages[0].Parts[0].(llms.ToolCall).FunctionCall.Name != "read_file" {
		t.Fatal("cloned input shares nested tool-call state")
	}
}

func TestAssembleCompactedHistoryAllowsEmptySegments(t *testing.T) {
	system := llms.TextParts(llms.ChatMessageTypeSystem, "system")
	prompt := llms.TextParts(llms.ChatMessageTypeHuman, "last prompt")
	history, index, err := AssembleCompactedHistory(system, CompactionInput{LastUser: prompt}, CompactionResult{})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || index != 1 {
		t.Fatalf("history/index = %d/%d, want 2/1", len(history), index)
	}
}

func TestAssembleCompactedHistoryRejectsMissingSummary(t *testing.T) {
	_, _, err := AssembleCompactedHistory(
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		CompactionInput{
			BeforeLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "earlier")},
			LastUser:       llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
		},
		CompactionResult{},
	)
	if err == nil {
		t.Fatal("expected empty summary validation error")
	}
}

func TestAssembleCompactedHistoryRejectsWhitespaceSummary(t *testing.T) {
	_, _, err := AssembleCompactedHistory(
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		CompactionInput{
			AfterLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "work")},
			LastUser:      llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
		},
		CompactionResult{PostPromptWork: " \n\t "},
	)
	if err == nil {
		t.Fatal("expected whitespace-only summary validation error")
	}
}
