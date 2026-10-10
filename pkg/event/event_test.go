package event

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
)

func sampleEvent() *Event {
	expiresAt := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	return &Event{
		Kind:            EventKindSession,
		ActorID:         uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		ActorType:       ActorTypeAgent,
		TurnID:          "turn-1",
		GenerationID:    "generation-1",
		Sequence:        7,
		GenerationState: GenerationStateStarted,
		ToolCall:        &ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, Intent: "read", Result: "ok", State: ToolCallStateSucceeded},
		Command:         &CommandEvent{RequestID: "req-1", Name: CommandModel, Status: CommandStatusSucceeded, Code: "c", Message: "m"},
		Selection:       &SelectionRequest{Name: CommandSessions, Interaction: "single_select", CommandID: "req-1", Title: "Pick", Options: []SelectionOption{{ID: "o1", Label: "One", Selected: true}}, Continuation: json.RawMessage(`{"version":1}`), Cancellable: true},
		ModelState:      &ModelState{ProviderKey: "p", ProviderName: "Provider", ModelID: "model-x"},
		Session:         &session.Session{ID: "s1", Directory: "/tmp/s", CreatedAt: expiresAt.Add(-time.Hour), UpdatedAt: expiresAt, Version: session.Version, History: []byte("history"), Transcript: []byte("transcript"), Preview: "preview", LeaseExpiresAt: &expiresAt},
		Content:         "content",
		Type:            EventTypeText,
		End:             true,
		Phase:           TurnPhaseCompleted,
		Detail:          "detail",
		OccurredAt:      time.Date(2026, 10, 10, 11, 0, 0, 0, time.UTC),
	}
}

func TestEventJSONRoundTripPreservesEnvelopeAndPayloads(t *testing.T) {
	original := sampleEvent()
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	var decoded Event
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}
	if decoded.Kind != original.Kind || decoded.ActorID != original.ActorID || decoded.ActorType != original.ActorType {
		t.Fatalf("envelope attribution changed: %+v", decoded)
	}
	if decoded.TurnID != original.TurnID || decoded.GenerationID != original.GenerationID || decoded.Sequence != original.Sequence {
		t.Fatalf("correlation or sequence changed: %+v", decoded)
	}
	if decoded.GenerationState != original.GenerationState || decoded.Type != original.Type || decoded.End != original.End || decoded.Phase != original.Phase || decoded.Detail != original.Detail || decoded.Content != original.Content {
		t.Fatalf("turn fields changed: %+v", decoded)
	}
	if !decoded.OccurredAt.Equal(original.OccurredAt) {
		t.Fatalf("occurred-at changed: %v vs %v", decoded.OccurredAt, original.OccurredAt)
	}
	if *decoded.ToolCall != *original.ToolCall {
		t.Fatalf("tool call payload changed: %+v", decoded.ToolCall)
	}
	if *decoded.Command != *original.Command {
		t.Fatalf("command payload changed: %+v", decoded.Command)
	}
	if string(decoded.Selection.Continuation) != string(original.Selection.Continuation) || len(decoded.Selection.Options) != 1 || decoded.Selection.Options[0] != original.Selection.Options[0] {
		t.Fatalf("selection payload changed: %+v", decoded.Selection)
	}
	if *decoded.ModelState != *original.ModelState {
		t.Fatalf("model state payload changed: %+v", decoded.ModelState)
	}
	if decoded.Session.ID != original.Session.ID || string(decoded.Session.History) != string(original.Session.History) || string(decoded.Session.Transcript) != string(original.Session.Transcript) || !decoded.Session.UpdatedAt.Equal(original.Session.UpdatedAt) {
		t.Fatalf("session payload changed: %+v", decoded.Session)
	}
}

func TestEventJSONExcludesSessionHandoffCapability(t *testing.T) {
	type capability struct {
		SecretMarker string `json:"secret_marker"`
	}
	event := sampleEvent()
	event.SessionHandoff = &capability{SecretMarker: "lease-capability"}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event with capability: %v", err)
	}
	if strings.Contains(string(data), "SessionHandoff") || strings.Contains(string(data), "lease-capability") {
		t.Fatalf("wire payload carried the handoff capability: %s", data)
	}
	var decoded Event
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}
	if decoded.SessionHandoff != nil {
		t.Fatalf("decoded event carried a handoff capability: %v", decoded.SessionHandoff)
	}
}

func TestEventCloneIsolatesMutablePayloads(t *testing.T) {
	original := sampleEvent()
	copied := original.Clone()

	copied.ToolCall.Result = "mutated"
	copied.Command.Message = "mutated"
	copied.Selection.Options[0].Label = "mutated"
	copied.Selection.Continuation[0] = 'x'
	copied.ModelState.ModelID = "mutated"
	copied.Session.History[0] = 'x'
	copied.Content = "mutated"

	if original.ToolCall.Result != "ok" || original.Command.Message != "m" {
		t.Fatal("clone mutation leaked into the producer's event")
	}
	if original.Selection.Options[0].Label != "One" || string(original.Selection.Continuation) != `{"version":1}` {
		t.Fatalf("clone mutation leaked into selection payload: %+v", original.Selection)
	}
	if original.ModelState.ModelID != "model-x" || string(original.Session.History) != "history" || original.Content != "content" {
		t.Fatal("clone mutation leaked into shared payload")
	}
}

func TestEventCloneSharesHandoffCapabilityIdentity(t *testing.T) {
	type capability struct{ marker int }
	value := &capability{marker: 1}
	original := &Event{SessionHandoff: value}
	copied := original.Clone()
	if copied.SessionHandoff != original.SessionHandoff {
		t.Fatal("delivery copy must preserve the handoff capability pointer identity")
	}
}
