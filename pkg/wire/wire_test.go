package wire

import (
	"encoding/json"
	"testing"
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
