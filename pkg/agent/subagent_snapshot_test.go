package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

func snapshotTestParent(t *testing.T, serverURL string) *Agent {
	t.Helper()
	parent := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: serverURL, APIKey: "dummy", Model: "model", Models: []string{"model"}},
			},
		}),
		WithTools(tool.NewRegistry()),
	)
	go parent.Run()
	t.Cleanup(func() { _ = parent.Exit() })
	return parent
}

func snapshotTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "snapshot child done"}, "stop")
	}))
}

// TestSubagentSnapshotBounded pins that SubagentSnapshot reports at most
// SubagentSnapshotLimit records, only for actually spawned children, in a
// deterministic order, and carries each child's observable state.
func TestSubagentSnapshotBounded(t *testing.T) {
	server := snapshotTestServer(t)
	defer server.Close()
	parent := snapshotTestParent(t, server.URL)

	spawned := make(map[string]bool, SubagentSnapshotLimit+3)
	for index := 0; index < SubagentSnapshotLimit+3; index++ {
		raw, err := parent.subagents.Spawn(context.Background(), SpawnSubagentParams{
			Prompt: "snapshot task", Model: "test/model", Background: true,
		})
		if err != nil {
			t.Fatalf("spawn %d: %v", index, err)
		}
		response, ok := raw.(SpawnSubagentResponse)
		if !ok {
			t.Fatalf("spawn %d returned %T, want SpawnSubagentResponse", index, raw)
		}
		spawned[response.SubagentID] = true
	}

	time.Sleep(20 * time.Millisecond)
	snapshot := parent.SubagentSnapshot()
	if len(snapshot) != SubagentSnapshotLimit {
		t.Fatalf("snapshot size = %d, want the bound %d", len(snapshot), SubagentSnapshotLimit)
	}
	for _, entry := range snapshot {
		if !spawned[entry.ID] {
			t.Fatalf("snapshot reports unknown subagent %q", entry.ID)
		}
		if entry.Name == "" {
			t.Fatalf("snapshot entry %q has no name", entry.ID)
		}
		if entry.ElapsedSeconds < 0.01 {
			t.Fatalf("snapshot entry %q elapsed = %v, want time since spawn", entry.ID, entry.ElapsedSeconds)
		}
		if entry.ParentID != parent.spec.ID().String() {
			t.Fatalf("snapshot entry %q parent = %q, want the spawning agent %q", entry.ID, entry.ParentID, parent.spec.ID())
		}
	}

	// The order is stable across calls so consumers can dedupe by index.
	second := parent.SubagentSnapshot()
	if len(second) != len(snapshot) {
		t.Fatalf("second snapshot size = %d, want %d", len(second), len(snapshot))
	}
	for index := range snapshot {
		if snapshot[index].ID != second[index].ID {
			t.Fatalf("snapshot order shifted at %d: %q then %q", index, snapshot[index].ID, second[index].ID)
		}
	}
}

// TestSubagentSnapshotDepthFirstNested pins that nested descendants appear
// immediately after their parent (depth-first) and carry the parent link.
func TestSubagentSnapshotDepthFirstNested(t *testing.T) {
	server := snapshotTestServer(t)
	defer server.Close()
	parent := snapshotTestParent(t, server.URL)

	firstRaw, err := parent.subagents.Spawn(context.Background(), SpawnSubagentParams{
		Prompt: "snapshot parent task", Model: "test/model", Background: true,
	})
	if err != nil {
		t.Fatalf("spawn parent task: %v", err)
	}
	first, ok := firstRaw.(SpawnSubagentResponse)
	if !ok {
		t.Fatalf("spawn returned %T, want SpawnSubagentResponse", firstRaw)
	}
	parent.subagents.mu.RLock()
	record := parent.subagents.records[first.SubagentID]
	parent.subagents.mu.RUnlock()
	if record == nil || record.agent == nil {
		t.Fatal("spawned record is missing its child agent")
	}
	grandRaw, err := record.agent.subagents.Spawn(context.Background(), SpawnSubagentParams{
		Prompt: "snapshot grandchild task", Model: "test/model", Background: true,
	})
	if err != nil {
		t.Fatalf("spawn grandchild: %v", err)
	}
	grand, ok := grandRaw.(SpawnSubagentResponse)
	if !ok {
		t.Fatalf("grandchild spawn returned %T, want SpawnSubagentResponse", grandRaw)
	}
	// SubagentEvent.ParentID names the parent *agent* (its actor id), and the
	// snapshot reports the same parent link so a seeded tab and a streamed
	// lifecycle event describe the same tree.
	childAgentID := record.agent.spec.ID().String()

	snapshot := parent.SubagentSnapshot()
	positions := make(map[string]int, len(snapshot))
	for index, entry := range snapshot {
		positions[entry.ID] = index
	}
	parentIndex, ok := positions[first.SubagentID]
	if !ok {
		t.Fatalf("snapshot omits the direct child %s: %+v", first.SubagentID, snapshot)
	}
	grandIndex, ok := positions[grand.SubagentID]
	if !ok {
		t.Fatalf("snapshot omits the nested grandchild %s: %+v", grand.SubagentID, snapshot)
	}
	if grandIndex != parentIndex+1 {
		t.Fatalf("grandchild %s at index %d, want immediately after parent %s at %d (depth-first)",
			grand.SubagentID, grandIndex, first.SubagentID, parentIndex)
	}
	if snapshot[grandIndex].ParentID != childAgentID {
		t.Fatalf("grandchild parent = %q, want the child agent %q", snapshot[grandIndex].ParentID, childAgentID)
	}
}

func TestSubagentSetupCapture(t *testing.T) {
	server := snapshotTestServer(t)
	defer server.Close()
	parent := snapshotTestParent(t, server.URL)

	events, unsubscribe := parent.Subscribe()
	defer unsubscribe()

	raw, err := parent.subagents.Spawn(context.Background(), SpawnSubagentParams{
		Prompt:      "audit pkg/agent for issues",
		Description: "Audit agent package",
		Model:       "test/model",
		Background:  true,
		Permissions: []tool.PermissionRule{
			{Action: "read", Resource: "pkg/**", Effect: tool.EffectAllow},
			{Action: "bash", Resource: "*", Effect: tool.EffectDeny},
		},
	})
	if err != nil {
		t.Fatalf("spawn subagent: %v", err)
	}
	resp, ok := raw.(SpawnSubagentResponse)
	if !ok {
		t.Fatalf("spawn returned %T, want SpawnSubagentResponse", raw)
	}

	var spawnEvent *SubagentEvent
	deadline := time.After(2 * time.Second)
	for spawnEvent == nil {
		select {
		case ev := <-events:
			if ev != nil && ev.Kind == EventKindSubagent && ev.Subagent != nil && ev.Subagent.SubagentID == resp.SubagentID && ev.Subagent.Setup != nil {
				spawnEvent = ev.Subagent
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial SubagentEvent with Setup")
		}
	}

	if !spawnEvent.Background {
		t.Fatalf("spawnEvent.Background = false, want true")
	}
	setup := spawnEvent.Setup
	if setup.Prompt != "audit pkg/agent for issues" || setup.TaskDescription != "Audit agent package" {
		t.Fatalf("setup prompt/task = %+v", setup)
	}
	if setup.ModelID != "model" || setup.ProviderKey != "test" {
		t.Fatalf("setup model/provider = %+v", setup)
	}
	if !setup.Background {
		t.Fatalf("setup.Background = false, want true")
	}
	if len(setup.AllowedTools) == 0 {
		t.Fatalf("setup.AllowedTools is empty, want registered child tools")
	}
	for i := 1; i < len(setup.AllowedTools); i++ {
		if setup.AllowedTools[i-1] > setup.AllowedTools[i] {
			t.Fatalf("setup.AllowedTools not sorted: %v", setup.AllowedTools)
		}
	}
	if len(setup.Permissions) != 2 || setup.Permissions[0] != "allow read(pkg/**)" || setup.Permissions[1] != "deny bash(*)" {
		t.Fatalf("setup.Permissions = %v, want formatted allow/deny rules", setup.Permissions)
	}

	snapshot := parent.SubagentSnapshot()
	var found *SubagentSnapshotEntry
	for i := range snapshot {
		if snapshot[i].ID == resp.SubagentID {
			found = &snapshot[i]
			break
		}
	}
	if found == nil || found.Setup == nil {
		t.Fatalf("snapshot missing setup for %s: %+v", resp.SubagentID, snapshot)
	}
	if found.Setup.Prompt != setup.Prompt || found.Setup.TaskDescription != setup.TaskDescription || !found.Background {
		t.Fatalf("snapshot entry setup mismatch: %+v", found)
	}
}

func TestSubagentTargetedBackgroundAndTerminate(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-request.Context().Done():
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "done"}, "stop")
	}))
	defer server.Close()
	defer close(release)
	parent := snapshotTestParent(t, server.URL)

	events, unsubscribe := parent.Subscribe()
	defer unsubscribe()

	spawnDone := make(chan any, 1)
	spawnErr := make(chan error, 1)
	go func() {
		raw, err := parent.subagents.Spawn(context.Background(), SpawnSubagentParams{
			Prompt: "long foreground task", Model: "test/model", Background: false,
		})
		if err != nil {
			spawnErr <- err
			return
		}
		spawnDone <- raw
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subagent HTTP call")
	}

	var childID string
	deadline := time.After(2 * time.Second)
	for childID == "" {
		if snap := parent.SubagentSnapshot(); len(snap) > 0 {
			childID = snap[0].ID
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for subagent snapshot entry")
		case <-time.After(10 * time.Millisecond):
		}
	}

	if !parent.BackgroundSubagent(childID) {
		t.Fatalf("BackgroundSubagent(%q) = false, want true", childID)
	}
	if parent.BackgroundSubagent(childID) {
		t.Fatalf("second BackgroundSubagent(%q) = true, want false", childID)
	}

	select {
	case err := <-spawnErr:
		t.Fatalf("foreground Spawn returned error after backgrounding: %v", err)
	case raw := <-spawnDone:
		resp, ok := raw.(SpawnSubagentResponse)
		if !ok || !resp.Background || resp.SubagentID != childID {
			t.Fatalf("Spawn after background = %#v, want SpawnSubagentResponse{SubagentID:%q, Background:true}", raw, childID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for foreground Spawn to return after BackgroundSubagent")
	}

	// Verify a SubagentEvent with Background: true was emitted.
	sawBgEvent := false
	evDeadline := time.After(2 * time.Second)
	for !sawBgEvent {
		select {
		case ev := <-events:
			if ev != nil && ev.Kind == EventKindSubagent && ev.Subagent != nil && ev.Subagent.SubagentID == childID && ev.Subagent.Background {
				sawBgEvent = true
			}
		case <-evDeadline:
			t.Fatal("timed out waiting for SubagentEvent with Background=true")
		}
	}

	res, err := parent.TerminateSubagent(childID, "stopped by user")
	if err != nil {
		t.Fatalf("TerminateSubagent: %v", err)
	}
	if res.SubagentID != childID || res.FailureCode != "canceled" || res.Error != "stopped by user" {
		t.Fatalf("TerminateSubagent result = %+v", res)
	}
}
