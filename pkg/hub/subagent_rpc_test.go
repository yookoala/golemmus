package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

func decodeSubagentsState(t *testing.T, frame rawWireFrame) wire.SubagentsStateResult {
	t.Helper()
	var result wire.SubagentsStateResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode subagents_state result: %v", err)
	}
	return result
}

func decodeSubagentInspect(t *testing.T, frame rawWireFrame) wire.SubagentInspectResult {
	t.Helper()
	var result wire.SubagentInspectResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode subagent_inspect result: %v", err)
	}
	return result
}

// TestSubagentSnapshotForViewerSeed drives a supervised hub whose agent spawns
// a background subagent and asserts the subagents_state RPC answers with the
// hub-side snapshot a viewer attach would seed its tabs from: the live child's
// id, description, state, background flag, and elapsed time.
func TestSubagentSnapshotForViewerSeed(t *testing.T) {
	releaseChild := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseChild) }) }
	defer release()

	var parentSpawns sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				latestUser = message.Content
			}
		}
		switch {
		case latestUser == "seed a background subagent":
			if _, seen := parentSpawns.LoadOrStore("spawn", true); !seen {
				writeExecutorCompletion(writer, map[string]any{
					"tool_calls": []any{executorTestCall("seed-spawn", "spawn_subagent", `{"prompt":"SEED_CHILD","background":true}`)},
				}, "tool_calls")
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "seed parent continues"}, "stop")
		case latestUser == "SEED_CHILD":
			<-releaseChild
			writeExecutorCompletion(writer, map[string]any{"content": "seed child done"}, "stop")
		default:
			writeExecutorCompletion(writer, map[string]any{"content": "seed default done"}, "stop")
		}
	}))
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, client, "seed-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	runtime := h.sup.runtimeFor(created.SessionID)
	mustRPC(t, client, "seed-send", wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "seed a background subagent", TurnID: "seed-turn"}})
	if !waitForActiveSubagents(t, runtime, 15*time.Second) {
		t.Fatal("the background subagent never became active")
	}

	agentSnapshot := runtime.Agent.SubagentSnapshot()
	if len(agentSnapshot) == 0 {
		t.Fatal("agent.SubagentSnapshot reports no children while one is running")
	}
	childID := agentSnapshot[0].ID

	result := decodeSubagentsState(t, mustRPC(t, client, "seed-state", wire.MethodSubagentsState, wire.SubagentsStateParams{}))
	if len(result.Subagents) != 1 {
		t.Fatalf("subagents_state reports %+v, want exactly the running child", result.Subagents)
	}
	summary := result.Subagents[0]
	if summary.ID != childID {
		t.Fatalf("subagents_state id = %q, want the spawned child %q", summary.ID, childID)
	}
	if summary.Description == "" {
		t.Fatalf("subagents_state description is empty: %+v", summary)
	}
	if summary.State != string(agent.SubagentStatusRunning) {
		t.Fatalf("subagents_state state = %q, want %q", summary.State, agent.SubagentStatusRunning)
	}
	if !summary.Background {
		t.Fatalf("subagents_state background = false, want true: %+v", summary)
	}
	if summary.ElapsedSeconds < 0 {
		t.Fatalf("subagents_state elapsed = %v, want a non-negative age", summary.ElapsedSeconds)
	}

	// A named session resolves the same runtime for a cross-directory viewer.
	if sessionID := runtime.SessionID(); sessionID != "" {
		named := decodeSubagentsState(t, mustRPC(t, client, "seed-state-named", wire.MethodSubagentsState, wire.SubagentsStateParams{SessionID: sessionID}))
		if len(named.Subagents) != 1 || named.Subagents[0].ID != childID {
			t.Fatalf("named subagents_state = %+v, want the same child view", named.Subagents)
		}
	}

	// Let the held-back child finish before the deferred server.Close: the
	// child's HTTP handler is parked on releaseChild, and closing the server
	// first would wait for it forever.
	release()
}

// TestSubagentInspectWindowed pins the subagent_inspect surface: stamped child
// events accumulate into a runtime-owned per-subagent projector (never the
// main transcript), and inspect cuts windowed pages through the same
// windowFor rules as transcript_tail, with the typed subagent_unavailable
// refusal for ids the runtime never saw.
func TestSubagentInspectWindowed(t *testing.T) {
	server := streamingMockServer(t, "inspect child answer")
	defer server.Close()
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	stamp := func(turnID, text string) *agent.Event {
		return &agent.Event{
			Kind: agent.EventKindTurn, TurnID: turnID, SubagentID: "child-1",
			Phase: agent.TurnPhaseStreamingText, Content: text,
		}
	}
	rt.projMu.Lock()
	rt.projectEventLocked(stamp("child-turn-a", "child alpha"))
	rt.projectEventLocked(stamp("child-turn-b", "child beta"))
	rt.projMu.Unlock()

	// Stamped child events must not touch the canonical transcript.
	if items := rt.Projector.Snapshot().Items; len(items) != 0 {
		t.Fatalf("main transcript absorbed stamped child events: %+v", items)
	}

	client := dialRawHub(t, h)
	mustRPC(t, client, "insp-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()})
	full := decodeSubagentInspect(t, mustRPC(t, client, "insp-full", wire.MethodSubagentInspect, wire.SubagentInspectParams{SubagentID: "child-1"}))
	if full.TotalItems != 2 || len(full.Window.Items) != 2 {
		t.Fatalf("full subagent window = %d items (%+v), want the 2 fed child items", full.TotalItems, full.Window.Items)
	}
	// windowFor always reports the page's oldest id as the ready cursor; a
	// full default page simply has nothing older to walk to.
	if full.HasMore {
		t.Fatalf("default window reports paging on a 2-item transcript: %+v", full)
	}

	page := decodeSubagentInspect(t, mustRPC(t, client, "insp-page", wire.MethodSubagentInspect, wire.SubagentInspectParams{SubagentID: "child-1", Limit: 1}))
	if len(page.Window.Items) != 1 || !page.HasMore || page.OldestItemID == "" {
		t.Fatalf("limited subagent page = %+v, want one item + a cursor into the older item", page)
	}
	older := decodeSubagentInspect(t, mustRPC(t, client, "insp-older", wire.MethodSubagentInspect, wire.SubagentInspectParams{
		SubagentID: "child-1", Limit: 1, BeforeItemID: page.OldestItemID,
	}))
	if len(older.Window.Items) != 1 || older.HasMore {
		t.Fatalf("older subagent page = %+v, want the last older item with no further history", older)
	}
	if older.Window.Items[0].ID == page.Window.Items[0].ID {
		t.Fatalf("cursor walk returned the same item %s twice", older.Window.Items[0].ID)
	}

	failure := rpcRoundTrip(t, client, "insp-missing", wire.MethodSubagentInspect, wire.SubagentInspectParams{SubagentID: "never-seen"})
	if !strings.Contains(failure.Error, subagentUnavailableReason) {
		t.Fatalf("unknown subagent inspect = %q, want the typed %s refusal", failure.Error, subagentUnavailableReason)
	}

	// subagents_state on a runtime without children answers with an empty
	// list, and inspect on the same empty projector set refuses typed.
	state := decodeSubagentsState(t, mustRPC(t, client, "insp-state", wire.MethodSubagentsState, wire.SubagentsStateParams{}))
	if len(state.Subagents) != 0 {
		t.Fatalf("subagents_state without children = %+v, want empty", state.Subagents)
	}
}

func TestHubSubagentInspectIncludesSetup(t *testing.T) {
	server := streamingMockServer(t, "setup child answer")
	defer server.Close()
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		_ = a.Exit()
	}()

	rt.projMu.Lock()
	rt.projectEventLocked(&agent.Event{
		Kind:       agent.EventKindSubagent,
		SubagentID: "child-setup-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "child-setup-1",
			Name:       "researcher",
			Status:     agent.SubagentStatusRunning,
			Background: true,
			Setup: &agent.SubagentSetup{
				ProfileName:  "researcher",
				ModelID:      "gpt-5",
				ProviderName: "OpenAI",
				ContextSize:  128000,
				Prompt:       "Inspect workspace",
				AllowedTools: []string{"glob", "read"},
				Background:   true,
				ExecutorID:   "local",
			},
		},
	})
	rt.projMu.Unlock()

	if len(rt.Projector.Snapshot().Items) != 0 {
		t.Fatalf("main transcript should not receive subagent setup: %+v", rt.Projector.Snapshot().Items)
	}

	client := dialRawHub(t, h)
	mustRPC(t, client, "attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()})
	res := decodeSubagentInspect(t, mustRPC(t, client, "inspect", wire.MethodSubagentInspect, wire.SubagentInspectParams{SubagentID: "child-setup-1"}))
	if len(res.Window.Items) != 1 || res.Window.Items[0].Kind != transcript.KindSubagentSetup {
		t.Fatalf("subagent_inspect items = %+v, want single KindSubagentSetup", res.Window.Items)
	}
	if res.Window.Items[0].SubagentSetup == nil || res.Window.Items[0].SubagentSetup.Prompt != "Inspect workspace" {
		t.Fatalf("subagent_inspect setup = %+v", res.Window.Items[0].SubagentSetup)
	}
}

func TestHubTargetedSubagentControlRPCs(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }

	var parentSpawns sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				latestUser = message.Content
			}
		}
		switch {
		case latestUser == "spawn foreground child":
			if _, seen := parentSpawns.LoadOrStore("spawn", true); !seen {
				writeExecutorCompletion(writer, map[string]any{
					"tool_calls": []any{executorTestCall("fg-spawn", "spawn_subagent", `{"prompt":"FG_CHILD_TASK","description":"fg task","background":false}`)},
				}, "tool_calls")
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "parent resumed"}, "stop")
		case latestUser == "FG_CHILD_TASK":
			select {
			case <-release:
			case <-request.Context().Done():
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "child finished"}, "stop")
		default:
			writeExecutorCompletion(writer, map[string]any{"content": "default"}, "stop")
		}
	}))
	defer server.Close()
	defer releaseAll()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "ctrl-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	rt := h.sup.runtimeFor(created.SessionID)

	mustRPC(t, controller, "ctrl-send", wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "spawn foreground child", TurnID: "fg-turn"}})
	if !waitForActiveSubagents(t, rt, 10*time.Second) {
		t.Fatal("foreground subagent never became active")
	}
	snap := rt.Agent.SubagentSnapshot()
	if len(snap) == 0 {
		t.Fatal("SubagentSnapshot empty")
	}
	childID := snap[0].ID

	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "view-attach", wire.MethodSessionsView, wire.SessionsAttachParams{SessionID: created.SessionID})

	// Viewer must be refused for both targeted control RPCs.
	if frame := rpcRoundTrip(t, viewer, "view-bg", wire.MethodBackgroundSubagent, wire.BackgroundSubagentParams{SubagentID: childID}); frame.Error == "" {
		t.Fatalf("viewer background_subagent succeeded unexpectedly: %+v", frame)
	}
	if frame := rpcRoundTrip(t, viewer, "view-term", wire.MethodTerminateSubagent, wire.TerminateSubagentParams{SubagentID: childID, Reason: "no"}); frame.Error == "" {
		t.Fatalf("viewer terminate_subagent succeeded unexpectedly: %+v", frame)
	}

	// Controller can background the targeted subagent.
	bgFrame := mustRPC(t, controller, "ctrl-bg", wire.MethodBackgroundSubagent, wire.BackgroundSubagentParams{SubagentID: childID})
	var bgRes wire.BackgroundSubagentResult
	if err := json.Unmarshal(bgFrame.Result, &bgRes); err != nil {
		t.Fatalf("decode background_subagent result: %v", err)
	}
	if !bgRes.Backgrounded {
		t.Fatalf("background_subagent result = %+v, want Backgrounded=true", bgRes)
	}

	// subagents_state reflects Background=true and non-nil Setup.
	state := decodeSubagentsState(t, mustRPC(t, controller, "ctrl-state", wire.MethodSubagentsState, wire.SubagentsStateParams{}))
	if len(state.Subagents) != 1 || !state.Subagents[0].Background || state.Subagents[0].Setup == nil || state.Subagents[0].Setup.Prompt != "FG_CHILD_TASK" {
		t.Fatalf("subagents_state after background = %+v", state.Subagents)
	}

	// Controller can terminate the targeted subagent.
	termFrame := mustRPC(t, controller, "ctrl-term", wire.MethodTerminateSubagent, wire.TerminateSubagentParams{SubagentID: childID, Reason: "terminated by controller"})
	var termRes wire.TerminateSubagentResult
	if err := json.Unmarshal(termFrame.Result, &termRes); err != nil {
		t.Fatalf("decode terminate_subagent result: %v", err)
	}
	if termRes.Result.SubagentID != childID || termRes.Result.FailureCode != "canceled" {
		t.Fatalf("terminate_subagent result = %+v", termRes)
	}
}

func TestHubSubagentPersistenceAndReloadAfterRestart(t *testing.T) {
	var parentSpawns sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				latestUser = message.Content
			}
		}
		switch {
		case latestUser == "spawn persisted child":
			if _, seen := parentSpawns.LoadOrStore("spawn", true); !seen {
				writeExecutorCompletion(writer, map[string]any{
					"tool_calls": []any{executorTestCall("persist-spawn", "spawn_subagent", `{"prompt":"PERSIST_CHILD_TASK","description":"persist task","background":false}`)},
				}, "tool_calls")
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "parent done"}, "stop")
		case latestUser == "PERSIST_CHILD_TASK":
			writeExecutorCompletion(writer, map[string]any{"content": "persisted child finished"}, "stop")
		default:
			writeExecutorCompletion(writer, map[string]any{"content": "default"}, "stop")
		}
	}))
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// 1. First hub runs a session with a subagent to completion, then shuts down.
	h1, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub 1: %v", err)
	}
	c1 := dialRawHub(t, h1)
	created := decodeAttachResult(t, mustRPC(t, c1, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	mustRPC(t, c1, "send", wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "spawn persisted child", TurnID: "turn-1"}})

	deadline := time.Now().Add(10 * time.Second)
	var childID string
	for time.Now().Before(deadline) {
		rows, err := database.ListSubagentSessions(created.SessionID)
		if err == nil && len(rows) > 0 && rows[0].Status == string(agent.SubagentStatusSucceeded) {
			childID = rows[0].SubagentID
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childID == "" {
		rows, _ := database.ListSubagentSessions(created.SessionID)
		t.Fatalf("subagent was not persisted as succeeded in DB: %+v", rows)
	}
	h1.Close()

	// Also insert a crashed "running" persisted subagent row to verify restart normalization.
	crashedSnap, _ := json.Marshal(transcript.New().Snapshot())
	if err := database.UpsertSubagentSession(db.SubagentSession{
		SessionID:  created.SessionID,
		SubagentID: "sub-crashed",
		Name:       "crashed worker",
		Status:     string(agent.SubagentStatusRunning),
		Transcript: crashedSnap,
	}); err != nil {
		t.Fatalf("upsert crashed subagent: %v", err)
	}

	// 2. Second hub (fresh in-memory state) resumes the same session from SQLite.
	h2, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub 2: %v", err)
	}
	defer h2.Close()

	c2 := dialRawHub(t, h2)
	attachRes := decodeAttachResult(t, mustRPC(t, c2, "attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: created.SessionID}))
	if attachRes.AttachID != "" {
		mustRPC(t, c2, "commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attachRes.AttachID})
	}

	state := decodeSubagentsState(t, mustRPC(t, c2, "state", wire.MethodSubagentsState, wire.SubagentsStateParams{}))
	if len(state.Subagents) != 2 {
		t.Fatalf("resumed subagents_state count = %d, want 2: %+v", len(state.Subagents), state.Subagents)
	}
	byID := make(map[string]wire.SubagentSummary, len(state.Subagents))
	for _, s := range state.Subagents {
		byID[s.ID] = s
	}
	if got := byID[childID]; got.State != "succeeded" || got.Setup == nil || got.Setup.Prompt != "PERSIST_CHILD_TASK" {
		t.Fatalf("resumed succeeded subagent mismatch: %+v", got)
	}
	if got := byID["sub-crashed"]; got.State != "incomplete" {
		t.Fatalf("crashed persisted subagent state = %q, want incomplete", got.State)
	}

	// 3. subagent_inspect on the resumed hub loads the persisted transcript from SQLite.
	inspectRes := decodeSubagentInspect(t, mustRPC(t, c2, "inspect", wire.MethodSubagentInspect, wire.SubagentInspectParams{SubagentID: childID}))
	foundAnswer := false
	foundSetup := false
	for _, item := range inspectRes.Window.Items {
		if item.Kind == transcript.KindSubagentSetup {
			foundSetup = true
		}
		if item.Kind == transcript.KindAssistantText && strings.Contains(item.Text, "persisted child finished") {
			foundAnswer = true
		}
	}
	if !foundSetup || !foundAnswer {
		t.Fatalf("resumed subagent_inspect missing setup=%v or answer=%v: %+v", foundSetup, foundAnswer, inspectRes.Window.Items)
	}
}

func TestHubCoordinatorClosePersistsInFlightSubagentWithoutRestoreLeak(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Create two sessions: session A (outgoing) and session B (restore target).
	sessA := createConversationRow(t, database, directory, "session A prompt")
	sessB := createConversationRow(t, database, directory, "session B prompt")

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	c := dialRawHub(t, h)
	attachA := decodeAttachResult(t, mustRPC(t, c, "attach-a", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessA.ID}))
	if attachA.AttachID != "" {
		mustRPC(t, c, "commit-a", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attachA.AttachID})
	}
	rt := h.sup.runtimeFor(sessA.ID)
	if rt == nil {
		t.Fatal("missing runtime for session A")
	}

	// Project an in-flight (unterminated) subagent turn directly into rt.subagentProjectors without a terminal event.
	rt.projMu.Lock()
	rt.projectEventLocked(&agent.Event{
		Kind:       agent.EventKindTurn,
		TurnID:     "sub-turn-1",
		SubagentID: "sub-inflight-1",
		Content:    "in-flight partial answer",
	})
	rt.projMu.Unlock()

	// Closing the hub/runtime must persist the in-flight subagent to sessA.ID (NOT empty / NOT sessB.ID).
	h.Close()

	rowsA, err := database.ListSubagentSessions(sessA.ID)
	if err != nil {
		t.Fatalf("ListSubagentSessions A: %v", err)
	}
	if len(rowsA) != 1 || rowsA[0].SubagentID != "sub-inflight-1" {
		t.Fatalf("expected in-flight subagent persisted on close under session A, got %+v", rowsA)
	}
	rowsB, err := database.ListSubagentSessions(sessB.ID)
	if err != nil {
		t.Fatalf("ListSubagentSessions B: %v", err)
	}
	if len(rowsB) != 0 {
		t.Fatalf("session B should have 0 leaked subagents, got %+v", rowsB)
	}
}
