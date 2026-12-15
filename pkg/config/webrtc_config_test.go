package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHubWebRTCConfigYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := `
default_provider: p1
providers:
  p1:
    base_url: https://example.com
    api_key: k
    model: m
hub:
  token: tok
  webrtc:
    hub_id: "hub-abc-123"
    signal_url: "wss://signal.example.com/ws"
    ice_servers:
      - urls:
          - "stun:stun.l.google.com:19302"
      - urls:
          - "turns:turn.example.com:443?transport=tcp"
        username: "u1"
        credential: "c1"
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Hub.WebRTC.HubID != "hub-abc-123" {
		t.Fatalf("HubID = %q, want hub-abc-123", cfg.Hub.WebRTC.HubID)
	}
	if cfg.Hub.WebRTC.SignalURL != "wss://signal.example.com/ws" {
		t.Fatalf("SignalURL = %q, want wss://signal.example.com/ws", cfg.Hub.WebRTC.SignalURL)
	}
	if len(cfg.Hub.WebRTC.ICEServers) != 2 {
		t.Fatalf("len(ICEServers) = %d, want 2", len(cfg.Hub.WebRTC.ICEServers))
	}
	if cfg.Hub.WebRTC.ICEServers[1].Username != "u1" || cfg.Hub.WebRTC.ICEServers[1].Credential != "c1" {
		t.Fatalf("TURN credentials mismatch: %+v", cfg.Hub.WebRTC.ICEServers[1])
	}
}
