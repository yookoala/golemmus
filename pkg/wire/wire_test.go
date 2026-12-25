package wire

import (
	"encoding/json"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
)

func TestAuthResultProtocolVersionJSON(t *testing.T) {
	in := AuthResult{OK: true, ProtocolVersion: ProtocolVersion}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal AuthResult: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	if decoded["ok"] != true {
		t.Fatalf("ok = %v, want true", decoded["ok"])
	}
	if decoded["protocol_version"] != float64(ProtocolVersion) {
		t.Fatalf("protocol_version = %v, want %d", decoded["protocol_version"], ProtocolVersion)
	}

	var out AuthResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal AuthResult: %v", err)
	}
	if out != in {
		t.Fatalf("round-trip AuthResult = %+v, want %+v", out, in)
	}
}

func TestAuthResultOmitsZeroProtocolVersion(t *testing.T) {
	raw, err := json.Marshal(AuthResult{OK: true})
	if err != nil {
		t.Fatalf("marshal AuthResult: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	if _, exists := decoded["protocol_version"]; exists {
		t.Fatalf("expected protocol_version to be omitted when zero, got %s", string(raw))
	}
}

func TestSessionsTakeoverParamsJSON(t *testing.T) {
	if MethodSessionsTakeover != "sessions_takeover" {
		t.Fatalf("MethodSessionsTakeover = %q, want %q", MethodSessionsTakeover, "sessions_takeover")
	}
	in := SessionsTakeoverParams{SessionID: "sess-123"}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal SessionsTakeoverParams: %v", err)
	}
	var out SessionsTakeoverParams
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal SessionsTakeoverParams: %v", err)
	}
	if out.SessionID != "sess-123" {
		t.Fatalf("SessionID = %q, want %q", out.SessionID, "sess-123")
	}
}

func TestEventFrameOfUserPromptAuthorRoundTrip(t *testing.T) {
	ev := &agent.Event{
		Seq:        42,
		Kind:       agent.EventKindUserPrompt,
		TurnID:     "turn-1",
		AuthorID:   "alice",
		AuthorName: "Alice",
		Content:    "hello co-drivers",
		ModelState: &agent.ModelState{ModelID: "m1", ProviderName: "p1"},
	}
	frame := EventFrameOf(ev)
	if frame.Kind != agent.EventKindUserPrompt || frame.AuthorID != "alice" || frame.AuthorName != "Alice" {
		t.Fatalf("unexpected frame: %+v", frame)
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	var decoded EventFrame
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	roundTrip := EventOf(decoded)
	if roundTrip.Kind != agent.EventKindUserPrompt || roundTrip.AuthorID != "alice" || roundTrip.AuthorName != "Alice" || roundTrip.Content != "hello co-drivers" || roundTrip.TurnID != "turn-1" {
		t.Fatalf("roundTrip mismatch: %+v", roundTrip)
	}
}

func TestMultiUserWireTypesJSON(t *testing.T) {
	authParams := AuthParams{
		Token:       "tok",
		Username:    "alice",
		DisplayName: "Alice",
		ClientID:    "c-1",
		ClientKind:  "tui",
	}
	raw, err := json.Marshal(authParams)
	if err != nil {
		t.Fatalf("marshal AuthParams: %v", err)
	}
	var gotAuth AuthParams
	if err := json.Unmarshal(raw, &gotAuth); err != nil {
		t.Fatalf("unmarshal AuthParams: %v", err)
	}
	if gotAuth != authParams {
		t.Fatalf("AuthParams round-trip = %+v, want %+v", gotAuth, authParams)
	}

	presence := SessionPresenceParams{
		SessionID: "sess-1",
		Participants: []SessionParticipant{
			{UserID: "alice", DisplayName: "Alice", ClientID: "c-1", ClientKind: "tui", Role: "controller"},
		},
	}
	raw, err = json.Marshal(presence)
	if err != nil {
		t.Fatalf("marshal SessionPresenceParams: %v", err)
	}
	var gotPresence SessionPresenceParams
	if err := json.Unmarshal(raw, &gotPresence); err != nil {
		t.Fatalf("unmarshal SessionPresenceParams: %v", err)
	}
	if gotPresence.SessionID != "sess-1" || len(gotPresence.Participants) != 1 || gotPresence.Participants[0].DisplayName != "Alice" {
		t.Fatalf("SessionPresenceParams round-trip = %+v", gotPresence)
	}

	sendRes := SendResult{Accepted: true, Queued: true, TurnID: "t-1"}
	raw, err = json.Marshal(sendRes)
	if err != nil {
		t.Fatalf("marshal SendResult: %v", err)
	}
	var gotSend SendResult
	if err := json.Unmarshal(raw, &gotSend); err != nil {
		t.Fatalf("unmarshal SendResult: %v", err)
	}
	if gotSend != sendRes {
		t.Fatalf("SendResult round-trip = %+v, want %+v", gotSend, sendRes)
	}
}
