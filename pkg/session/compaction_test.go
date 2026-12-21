package session

import "testing"

func TestSegmentAndAssembleConversationPreservesLatestPrompt(t *testing.T) {
	originalSystem := TextMessage(RoleSystem, "original system")
	firstPrompt := TextMessage(RoleUser, "first request")
	assistant := TextMessage(RoleAssistant, "earlier work")
	lastPrompt := Message{Role: RoleUser, Parts: []Part{TextPart{Text: "  exact\nrequest  "}}}
	recovery := TextMessage(RoleUser, "internal correction; not the user prompt")
	messages := []Message{originalSystem, firstPrompt, assistant, lastPrompt, recovery}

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
	if got[0].Parts[0].(TextPart).Text != "original system" || got[1].Role != RoleSystem || got[1].Parts[0].(TextPart).Text != "prior summary" {
		t.Fatalf("system messages changed: %+v", got[:2])
	}
	if got[2].Role != lastPrompt.Role || got[2].Parts[0].(TextPart).Text != "  exact\nrequest  " {
		t.Fatalf("latest prompt changed: %+v", got[2])
	}
	if got[3].Role != RoleAssistant || got[3].Parts[0].(TextPart).Text != "work summary" {
		t.Fatalf("post-prompt summary role/content = %+v", got[3])
	}
}

func TestCompactionClonesNestedMessageData(t *testing.T) {
	call := ToolCallPart{ID: "call", Type: "function", Name: "read_file", Arguments: "{}"}
	messages := []Message{{Role: RoleAssistant, Parts: []Part{call}}}
	cloned := CloneMessages(messages)
	clonedCall := cloned[0].Parts[0].(ToolCallPart)
	clonedCall.Name = "changed"
	cloned[0].Parts[0] = clonedCall
	if messages[0].Parts[0].(ToolCallPart).Name != "read_file" {
		t.Fatal("cloned input shares nested tool-call state")
	}
}

func TestAssembleCompactedHistoryAllowsEmptySegments(t *testing.T) {
	system := TextMessage(RoleSystem, "system")
	prompt := TextMessage(RoleUser, "last prompt")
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
		TextMessage(RoleSystem, "system"),
		CompactionInput{
			BeforeLastUser: []Message{TextMessage(RoleAssistant, "earlier")},
			LastUser:       TextMessage(RoleUser, "prompt"),
		},
		CompactionResult{},
	)
	if err == nil {
		t.Fatal("expected empty summary validation error")
	}
}

func TestAssembleCompactedHistoryRejectsWhitespaceSummary(t *testing.T) {
	_, _, err := AssembleCompactedHistory(
		TextMessage(RoleSystem, "system"),
		CompactionInput{
			AfterLastUser: []Message{TextMessage(RoleAssistant, "work")},
			LastUser:      TextMessage(RoleUser, "prompt"),
		},
		CompactionResult{PostPromptWork: " \n\t "},
	)
	if err == nil {
		t.Fatal("expected whitespace-only summary validation error")
	}
}
