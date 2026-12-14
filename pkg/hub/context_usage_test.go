package hub

import (
	"encoding/json"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubContextUsageRPC(t *testing.T) {
	server := streamingMockServer(t, "mock reply")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	ag := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithSystemPrompt("hub context usage system prompt"),
	)
	go ag.Run()
	rt, err := NewRuntimeWithPersistence(ag, database, directory)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	ctrl := dialRawHub(t, h)
	defer ctrl.conn.Close()

	// Unattached connection receives a clean error.
	if unattached := rawCall(t, ctrl, wire.MethodContextUsage, wire.ContextUsageParams{}); unattached.Error == "" {
		t.Fatal("expected unattached context_usage to return an error")
	}

	if attachResp := rawCall(t, ctrl, wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()}); attachResp.Error != "" {
		t.Fatalf("controller attach: %s", attachResp.Error)
	}

	// Controller gets a valid context usage snapshot.
	resp := rawCall(t, ctrl, wire.MethodContextUsage, wire.ContextUsageParams{})
	if resp.Error != "" {
		t.Fatalf("controller context_usage error: %s", resp.Error)
	}
	var res wire.ContextUsageResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal context_usage result: %v", err)
	}
	if !res.Usage.Estimated || res.Usage.SystemTokens <= 0 || res.Usage.TotalTokens <= 0 {
		t.Fatalf("unexpected context usage snapshot: %+v", res.Usage)
	}

	// Read-only viewer is also allowed to call context_usage.
	viewer := dialRawHub(t, h)
	defer viewer.conn.Close()
	if vAttach := rawCall(t, viewer, wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: rt.SessionID()}); vAttach.Error != "" {
		t.Fatalf("viewer attach: %s", vAttach.Error)
	}
	vResp := rawCall(t, viewer, wire.MethodContextUsage, nil)
	if vResp.Error != "" {
		t.Fatalf("viewer context_usage error: %s", vResp.Error)
	}
	var vRes wire.ContextUsageResult
	if err := json.Unmarshal(vResp.Result, &vRes); err != nil {
		t.Fatalf("unmarshal viewer context_usage result: %v", err)
	}
	if vRes.Usage.TotalTokens != res.Usage.TotalTokens {
		t.Fatalf("viewer TotalTokens = %d, want %d", vRes.Usage.TotalTokens, res.Usage.TotalTokens)
	}
}
