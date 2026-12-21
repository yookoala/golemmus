package session

import (
	"reflect"
	"testing"
)

func TestPrepareMessagesForModelPoliciesAndImmutability(t *testing.T) {
	original := []Message{
		TextMessage(RoleSystem, "sys"),
		TextMessage(RoleUser, "turn 1"),
		{
			Role: RoleAssistant,
			Parts: []Part{
				ReasoningPart{Text: "turn 1 thinking", Provider: "p1", Model: "m1"},
				TextPart{Text: "turn 1 answer"},
			},
		},
		TextMessage(RoleUser, "turn 2"), // lastUserIndex = 3
		{
			Role: RoleAssistant,
			Parts: []Part{
				ReasoningPart{Text: "turn 2 tool thinking", Provider: "p1", Model: "m1"},
				ToolCallPart{ID: "call-1", Type: "function", Name: "read", Arguments: "{}"},
			},
		},
		{
			Role:  RoleTool,
			Parts: []Part{ToolResultPart{ToolCallID: "call-1", Name: "read", Content: "ok"}},
		},
		{
			Role: RoleAssistant,
			Parts: []Part{
				ReasoningPart{Text: "other model thinking", Provider: "p1", Model: "m2"},
				TextPart{Text: "partial"},
			},
		},
	}
	snapshotBefore := CloneMessages(original)

	// 1. full-history: keeps matching (p1, m1) across turns, strips mismatched (p1, m2)
	full := PrepareMessagesForModel(original, 3, ReasoningRetentionFullHistory, "p1", "m1")
	if got := countReasoningParts(full[2]); got != 1 {
		t.Fatalf("full-history turn 1 reasoning count = %d, want 1", got)
	}
	if got := countReasoningParts(full[4]); got != 1 {
		t.Fatalf("full-history turn 2 reasoning count = %d, want 1", got)
	}
	if got := countReasoningParts(full[6]); got != 0 {
		t.Fatalf("full-history mismatched model reasoning count = %d, want 0", got)
	}

	// 2. intra-turn-only: strips turn 1 reasoning, keeps turn 2 matching reasoning, strips mismatched
	intra := PrepareMessagesForModel(original, 3, ReasoningRetentionIntraTurnOnly, "p1", "m1")
	if got := countReasoningParts(intra[2]); got != 0 {
		t.Fatalf("intra-turn-only turn 1 reasoning count = %d, want 0", got)
	}
	if got := countReasoningParts(intra[4]); got != 1 {
		t.Fatalf("intra-turn-only turn 2 reasoning count = %d, want 1", got)
	}
	if got := countReasoningParts(intra[6]); got != 0 {
		t.Fatalf("intra-turn-only mismatched model reasoning count = %d, want 0", got)
	}

	// 3. discarded: strips all reasoning
	discarded := PrepareMessagesForModel(original, 3, ReasoningRetentionDiscarded, "p1", "m1")
	for i, m := range discarded {
		if got := countReasoningParts(m); got != 0 {
			t.Fatalf("discarded msg %d reasoning count = %d, want 0", i, got)
		}
	}

	// 4. cross-provider switch: strips reasoning from p1 when active provider is p2
	switchedProvider := PrepareMessagesForModel(original, 3, ReasoningRetentionFullHistory, "p2", "m1")
	for i, m := range switchedProvider {
		if got := countReasoningParts(m); got != 0 {
			t.Fatalf("cross-provider msg %d reasoning count = %d, want 0", i, got)
		}
	}

	// 5. original slice was never mutated
	if !reflect.DeepEqual(original, snapshotBefore) {
		t.Fatalf("PrepareMessagesForModel mutated original slice")
	}
}

func TestStripReasoningOmitsReasoningOnlyMessages(t *testing.T) {
	msgs := []Message{
		TextMessage(RoleUser, "hi"),
		{Role: RoleAssistant, Parts: []Part{ReasoningPart{Text: "only thinking"}}},
		{Role: RoleAssistant, Parts: []Part{ReasoningPart{Text: "thinking"}, TextPart{Text: "hello"}}},
	}
	stripped := StripReasoning(msgs)
	if len(stripped) != 2 {
		t.Fatalf("len(stripped) = %d, want 2", len(stripped))
	}
	if len(stripped[1].Parts) != 1 || stripped[1].Parts[0].(TextPart).Text != "hello" {
		t.Fatalf("stripped[1] = %#v", stripped[1])
	}
}

func TestEncodeDecodeHistoryRoundTripWithReasoningAndThoughtSignature(t *testing.T) {
	msgs := []Message{
		TextMessage(RoleSystem, "sys"),
		TextMessage(RoleUser, "ask"),
		{
			Role: RoleAssistant,
			Parts: []Part{
				ReasoningPart{
					Text:      "step by step",
					Signature: "sig-123",
					Redacted:  false,
					Provider:  "openai",
					Model:     "o3-mini",
				},
				TextPart{Text: "calling tool"},
				ToolCallPart{
					ID:               "call-1",
					Type:             "function",
					Name:             "read",
					Arguments:        `{"path":"a.go"}`,
					ThoughtSignature: "gemini-tsig",
				},
			},
		},
		{
			Role:  RoleTool,
			Parts: []Part{ToolResultPart{ToolCallID: "call-1", Name: "read", Content: "package a"}},
		},
	}

	encoded, err := EncodeHistory(msgs, 1)
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	decoded, lastUserIndex, err := DecodeHistory(encoded)
	if err != nil {
		t.Fatalf("DecodeHistory: %v", err)
	}
	if lastUserIndex != 1 {
		t.Fatalf("lastUserIndex = %d, want 1", lastUserIndex)
	}
	if !reflect.DeepEqual(decoded, msgs) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", decoded, msgs)
	}
}

func TestDecodeLegacyV1HistorySnapshotWithoutReasoning(t *testing.T) {
	legacyJSON := []byte(`{
		"version": 1,
		"last_user_index": 1,
		"messages": [
			{"role": "system", "parts": [{"type": "text", "text": "sys"}]},
			{"role": "human", "parts": [{"type": "text", "text": "hello"}]},
			{"role": "ai", "parts": [
				{"type": "text", "text": "let me check"},
				{"type": "tool_call", "id": "c1", "tool_type": "function", "name": "read", "arguments": "{}"}
			]},
			{"role": "tool", "parts": [
				{"type": "tool_result", "tool_call_id": "c1", "name": "read", "content": "done"}
			]}
		]
	}`)

	msgs, lastUserIndex, err := DecodeHistory(legacyJSON)
	if err != nil {
		t.Fatalf("DecodeHistory legacy v1 failed: %v", err)
	}
	if lastUserIndex != 1 || len(msgs) != 4 {
		t.Fatalf("got lastUserIndex=%d len=%d, want 1 and 4", lastUserIndex, len(msgs))
	}
	if msgs[2].Parts[1].(ToolCallPart).Name != "read" {
		t.Fatalf("unexpected tool call part: %#v", msgs[2].Parts[1])
	}
}

func countReasoningParts(m Message) int {
	n := 0
	for _, p := range m.Parts {
		if _, ok := p.(ReasoningPart); ok {
			n++
		}
	}
	return n
}
