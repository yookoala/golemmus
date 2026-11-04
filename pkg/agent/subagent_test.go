package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

type subagentTestChatMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
}

type subagentTestChatRequest struct {
	Model    string                    `json:"model"`
	Messages []subagentTestChatMessage `json:"messages"`
}

type subagentTestChildStart struct {
	model, systemPrompt, task string
}

type subagentTestPermissionSnapshot struct {
	task               string
	canUseShell        bool
	canDeleteFiles     bool
	profileName        string
	parentSecurityName string
}

func TestSpawnSubagentAsyncInheritanceProfileAndCompletionNotification(t *testing.T) {
	starts := make(chan subagentTestChildStart, 2)
	releaseChildren := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseChildren) }) }
	wakeupResults := make(chan SubagentResult, 2)
	wakeupMessages := make(chan string, 2)
	var parentGenerations atomic.Int32
	var profileRequestSeen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser, systemPrompt := "", ""
		for _, message := range payload.Messages {
			if message.Role == "system" {
				systemPrompt = message.Content
			}
			if message.Role == "user" {
				latestUser = message.Content
			}
		}

		switch {
		case latestUser == "Spawn two independent tasks":
			if parentGenerations.Add(1) == 1 {
				inheritCall := testCall("spawn-inherit", "spawn_subagent", `{"prompt":"INHERIT_TASK","background":true}`)
				inheritCall["index"] = 1
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{
					testCall("spawn-profile", "spawn_subagent", `{"prompt":"PROFILE_TASK","agent":"worker","system_prompt":"Custom child instructions","model":"test/alternate","permissions":[{"action":"bash","resource":"*","effect":"allow"}],"background":true}`),
					inheritCall,
				}}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "Parent is waiting"}, "stop")
			return
		case latestUser == "PROFILE_TASK" || latestUser == "INHERIT_TASK":
			if !hasToolResponse(payload.Messages, "child_probe") {
				starts <- subagentTestChildStart{model: payload.Model, systemPrompt: systemPrompt, task: latestUser}
				<-releaseChildren
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{
					testCall("probe-"+strings.ToLower(latestUser), "child_probe", fmt.Sprintf(`{"task":%q}`, latestUser)),
				}}, "tool_calls")
				return
			}
			output := "FINAL_INHERIT_OUTPUT"
			if latestUser == "PROFILE_TASK" {
				profileRequestSeen.Store(true)
				output = "FINAL_PROFILE_OUTPUT"
			}
			writeTestCompletion(writer, map[string]any{"content": output}, "stop")
			return
		case latestUser == "Follow-up prompt while children run":
			writeTestCompletion(writer, map[string]any{"content": "Follow-up accepted"}, "stop")
			return
		default:
			_, resultJSON, found := strings.Cut(latestUser, "Result (JSON):\n")
			var result SubagentResult
			if found && json.Unmarshal([]byte(resultJSON), &result) == nil && result.SubagentID != "" {
				wakeupMessages <- latestUser
				wakeupResults <- result
				writeTestCompletion(writer, map[string]any{"content": "Parent acknowledged subagent result"}, "stop")
				return
			}
			http.Error(writer, "unexpected model request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	defer release()

	profiles := t.TempDir()
	profile := "---\ndescription: worker profile\nmodel: test/profile-model\npermissions:\n  - action: bash\n    resource: '*'\n    effect: deny\n---\nProfile system prompt"
	if err := os.WriteFile(filepath.Join(profiles, "worker.md"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	database, err := db.InitDB(filepath.Join(t.TempDir(), "subagent.db"))
	if err != nil {
		t.Fatal(err)
	}

	permissions := make(chan subagentTestPermissionSnapshot, 2)
	root, cancel := newSubagentTestAgent(t, server.URL, profiles, database, permissions)
	defer cancel()
	rootEvents, unsubscribe := root.Subscribe()
	defer unsubscribe()
	defer root.Exit()

	events := make(chan *Event, 256)
	go func() {
		for event := range rootEvents {
			events <- event
		}
	}()
	go root.Run()
	if err := root.Send(&Request{Content: "Spawn two independent tasks", TurnID: "parent-turn"}); err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	lifecycle := map[string]map[SubagentStatus]bool{}
	recordLifecycle := func(event *Event) {
		if event == nil || event.Kind != EventKindSubagent || event.Subagent == nil {
			return
		}
		id := event.Subagent.SubagentID
		if lifecycle[id] == nil {
			lifecycle[id] = make(map[SubagentStatus]bool)
		}
		lifecycle[id][event.Subagent.Status] = true
	}
	spawned := 0
	for spawned < 2 {
		select {
		case event := <-events:
			recordLifecycle(event)
			if event != nil && event.ToolCall != nil && event.ToolCall.Name == "spawn_subagent" && event.ToolCall.State == ToolCallStateSucceeded {
				var response map[string]any
				if err := json.Unmarshal([]byte(event.ToolCall.Result), &response); err != nil {
					t.Fatalf("spawn_subagent response %q is invalid JSON: %v", event.ToolCall.Result, err)
				}
				if response["status"] != "spawned" || response["subagent_id"] == "" || response["background"] != true || !strings.Contains(fmt.Sprint(response["message"]), "notified automatically") {
					t.Fatalf("spawn_subagent response = %+v, want immediate spawned status and ID", response)
				}
				spawned++
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("received %d spawned tool responses, want 2", spawned)
		}
	}

	started := map[string]subagentTestChildStart{}
	for len(started) < 2 {
		select {
		case child := <-starts:
			started[child.task] = child
		case <-time.After(5 * time.Second):
			t.Fatalf("received %d child model requests, want both asynchronous children", len(started))
		}
	}
	profileStart := started["PROFILE_TASK"]
	if profileStart.model != "alternate" {
		t.Errorf("profile child model = %q, want params.model override %q", profileStart.model, "alternate")
	}
	if !strings.Contains(profileStart.systemPrompt, "Profile system prompt") || !strings.Contains(profileStart.systemPrompt, "Custom child instructions") {
		t.Errorf("profile child system prompt = %q, want profile prompt plus custom instructions", profileStart.systemPrompt)
	}
	inheritStart := started["INHERIT_TASK"]
	if inheritStart.model != "parent" {
		t.Errorf("unconfigured child model = %q, want inherited parent model %q", inheritStart.model, "parent")
	}
	if !strings.Contains(inheritStart.systemPrompt, "Parent system prompt") {
		t.Errorf("unconfigured child system prompt = %q, want inherited parent prompt", inheritStart.systemPrompt)
	}

	parentEnded := false
	for !parentEnded {
		select {
		case event := <-events:
			recordLifecycle(event)
			if event != nil && event.TurnID == "parent-turn" && event.End {
				if event.Phase != TurnPhaseCompleted {
					t.Fatalf("primary turn ended in phase %q, want %q", event.Phase, TurnPhaseCompleted)
				}
				parentEnded = true
			}
		case <-time.After(5 * time.Second):
			t.Fatal("primary turn did not end while spawned children were still running")
		}
	}
	if !root.subagents.HasActiveChildren() {
		t.Fatal("spawned subagents completed before the primary turn ended")
	}
	if err := root.Send(&Request{Content: "Follow-up prompt while children run", TurnID: "follow-up-turn"}); err != nil {
		t.Fatalf("Send() follow-up prompt error = %v", err)
	}
	followUpEnded := false
	for !followUpEnded {
		select {
		case event := <-events:
			recordLifecycle(event)
			if event != nil && event.TurnID == "follow-up-turn" && event.End {
				followUpEnded = true
			}
		case <-time.After(5 * time.Second):
			t.Fatal("primary agent did not handle a follow-up prompt while subagents were running")
		}
	}
	release()

	childTurnSubagents := make(map[string]bool)
	results := map[string]SubagentResult{}
	parentWakeups := 0
	wakeupNotices := 0
	wakeupMessageCount := 0
	deadline := time.After(8 * time.Second)
	for len(results) < 2 || parentWakeups < 2 || wakeupNotices < 2 || wakeupMessageCount < 2 || len(childTurnSubagents) < 2 || !profileRequestSeen.Load() {
		select {
		case event := <-events:
			if event == nil {
				continue
			}
			recordLifecycle(event)
			if event.SubagentID != "" && event.ParentActorID != root.spec.ID() {
				t.Errorf("child event parent actor = %s, want %s", event.ParentActorID, root.spec.ID())
			}
			if event.SubagentID != "" && event.Kind == EventKindTurn {
				childTurnSubagents[event.SubagentID] = true
				if event.End {
					t.Error("forwarded child turn event ended the primary turn")
				}
			}
			if event.Kind == EventKindSubagent && event.Subagent != nil {
				id := event.Subagent.SubagentID
				if event.Subagent.Result != nil {
					results[id] = *event.Subagent.Result
				}
			}
			if event.Kind == EventKindTurn && event.Type == EventTypeOperation && strings.HasPrefix(event.Content, "[Subagent ") && strings.Contains(event.Content, " completed (") {
				wakeupNotices++
			}
		case result := <-wakeupResults:
			parentWakeups++
			if result.Status != "success" {
				t.Errorf("parent wakeup status = %q, want success", result.Status)
			}
			if result.Output != "FINAL_PROFILE_OUTPUT" && result.Output != "FINAL_INHERIT_OUTPUT" {
				t.Errorf("parent wakeup output = %q, want only a child's final assistant output", result.Output)
			}
			if strings.Contains(result.Output, "INTERMEDIATE TOOL CONTENT") || strings.Contains(result.Output, "thinking") {
				t.Errorf("parent wakeup leaked non-final child content: %q", result.Output)
			}
		case message := <-wakeupMessages:
			wakeupMessageCount++
			if !strings.Contains(message, " completed (succeeded)]\nResult (JSON):\n{") {
				t.Errorf("parent wakeup message = %q, want clear completion notice followed by JSON result", message)
			}
		case <-deadline:
			t.Fatalf("timed out: got %d terminal results and %d parent wakeups", len(results), parentWakeups)
		}
	}

	if len(results) != 2 {
		t.Fatalf("terminal child results = %d, want 2", len(results))
	}
	if wakeupNotices != 2 {
		t.Errorf("visible parent wakeup operation notices = %d, want 2", wakeupNotices)
	}
	for id, statusEvents := range lifecycle {
		if !statusEvents[SubagentStatusRunning] || !statusEvents[SubagentStatusSucceeded] {
			t.Errorf("subagent %s lifecycle = %v, want running and succeeded", id, statusEvents)
		}
	}
	if len(lifecycle) != 2 {
		t.Errorf("subagent lifecycle event streams = %d, want 2", len(lifecycle))
	}
	for id, result := range results {
		if result.Status != "success" || (result.Output != "FINAL_PROFILE_OUTPUT" && result.Output != "FINAL_INHERIT_OUTPUT") {
			t.Errorf("subagent %s terminal result = %+v, want success with final output only", id, result)
		}
	}

	permissionByTask := map[string]subagentTestPermissionSnapshot{}
	for len(permissionByTask) < 2 {
		select {
		case snapshot := <-permissions:
			permissionByTask[snapshot.task] = snapshot
		case <-time.After(2 * time.Second):
			t.Fatalf("received %d child permission probes, want 2", len(permissionByTask))
		}
	}
	profilePermissions := permissionByTask["PROFILE_TASK"]
	if profilePermissions.canUseShell || profilePermissions.canDeleteFiles || profilePermissions.profileName != "worker" {
		t.Errorf("profile permission snapshot = %+v, want profile deny, parent deny, and worker context", profilePermissions)
	}
	inheritPermissions := permissionByTask["INHERIT_TASK"]
	if !inheritPermissions.canUseShell || inheritPermissions.canDeleteFiles {
		t.Errorf("inherited permission snapshot = %+v, want parent permissions only", inheritPermissions)
	}
	if choice, err := database.GetLastChoice("model"); err != nil || choice != nil {
		t.Errorf("subagent model selection persisted a parent model choice: choice=%+v error=%v", choice, err)
	}
}

func TestSpawnSubagentDefaultsToForegroundAndReturnsResultWithoutWakeup(t *testing.T) {
	runSubagentModeTest(t, false, false)
}

func TestSpawnSubagentBackgroundYieldsUntilCompletionWakeup(t *testing.T) {
	runSubagentModeTest(t, true, false)
}

func TestBackgroundSubagentsDetachesForegroundSpawn(t *testing.T) {
	runSubagentModeTest(t, false, true)
}

func runSubagentModeTest(t *testing.T, background, detach bool) {
	t.Helper()
	childStarted := make(chan struct{}, 1)
	releaseChild := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseChild) }) }
	var parentGenerations atomic.Int32
	var wakeupRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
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
		case latestUser == "start child":
			parentGenerations.Add(1)
			if !hasToolResponse(payload.Messages, "spawn_subagent") {
				args := `{"prompt":"child task"}`
				if background {
					args = `{"prompt":"child task","background":true}`
				}
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("spawn", "spawn_subagent", args)}}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "parent consumed child result"}, "stop")
		case latestUser == "child task":
			childStarted <- struct{}{}
			<-releaseChild
			writeTestCompletion(writer, map[string]any{"content": "child final output"}, "stop")
		case strings.HasPrefix(latestUser, "[Subagent "):
			wakeupRequests.Add(1)
			writeTestCompletion(writer, map[string]any{"content": "parent handled wakeup"}, "stop")
		default:
			http.Error(writer, "unexpected model request for "+latestUser, http.StatusBadRequest)
		}
	}))
	defer server.Close()
	defer release()

	database, err := db.InitDB(filepath.Join(t.TempDir(), "subagent-mode.db"))
	if err != nil {
		t.Fatal(err)
	}
	permissions := make(chan subagentTestPermissionSnapshot, 1)
	root, cancel := newSubagentTestAgent(t, server.URL, t.TempDir(), database, permissions)
	defer cancel()
	defer root.Exit()
	eventsCh, unsubscribe := root.Subscribe()
	defer unsubscribe()
	events := make(chan *Event, 256)
	go func() {
		for event := range eventsCh {
			events <- event
		}
	}()
	go root.Run()
	if err := root.Send(&Request{Content: "start child", TurnID: "parent-turn"}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-childStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("child did not start")
	}
	if parentGenerations.Load() != 1 {
		t.Fatalf("parent generated %d times while child was blocked, want exactly once", parentGenerations.Load())
	}
	if detach {
		if !root.BackgroundSubagents() {
			t.Fatal("BackgroundSubagents() returned false for an active foreground child")
		}
	}

	if background || detach {
		waitForTurnEnd(t, events, "parent-turn")
		if parentGenerations.Load() != 1 {
			t.Fatalf("parent performed extra generation before child completion: %d", parentGenerations.Load())
		}
		lastMsg, err := root.Peek()
		if err != nil || lastMsg.Role != llms.ChatMessageTypeAI {
			t.Fatalf("expected parent history to end on synthetic AI message after hard yield, got %+v (err=%v)", lastMsg, err)
		}
	} else {
		select {
		case event := <-events:
			if event != nil && event.ToolCall != nil && event.ToolCall.Name == "spawn_subagent" && event.ToolCall.State == ToolCallStateSucceeded {
				t.Fatalf("foreground spawn returned before child completion: %s", event.ToolCall.Result)
			}
		case <-time.After(100 * time.Millisecond):
		}
		if parentGenerations.Load() != 1 {
			t.Fatalf("parent generated %d times before foreground child completed, want exactly once", parentGenerations.Load())
		}
	}

	release()
	if background || detach {
		deadline := time.After(5 * time.Second)
		for wakeupRequests.Load() == 0 {
			select {
			case <-deadline:
				t.Fatal("background child completion did not wake the parent")
			case <-time.After(10 * time.Millisecond):
			}
		}
	} else {
		gotResult := false
		deadline := time.After(5 * time.Second)
		for !gotResult {
			select {
			case event := <-events:
				if event == nil || event.ToolCall == nil || event.ToolCall.Name != "spawn_subagent" || event.ToolCall.State != ToolCallStateSucceeded {
					continue
				}
				var result SubagentResult
				if err := json.Unmarshal([]byte(event.ToolCall.Result), &result); err != nil {
					t.Fatalf("foreground result is invalid JSON %q: %v", event.ToolCall.Result, err)
				}
				if result.Status != "success" || result.Output != "child final output" {
					t.Fatalf("foreground tool result = %+v, want completed child result", result)
				}
				gotResult = true
			case <-deadline:
				t.Fatal("foreground spawn did not return the child result")
			}
		}
		waitForTurnEnd(t, events, "parent-turn")
		time.Sleep(100 * time.Millisecond)
		if wakeupRequests.Load() != 0 {
			t.Fatalf("foreground child queued %d duplicate wakeups", wakeupRequests.Load())
		}
		if parentGenerations.Load() != 2 {
			t.Fatalf("parent generations = %d, want initial and result-consuming generations", parentGenerations.Load())
		}
	}
}

func waitForTurnEnd(t *testing.T, events <-chan *Event, turnID string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event := <-events:
			if event != nil && event.TurnID == turnID && event.End {
				if event.Phase != TurnPhaseCompleted {
					t.Fatalf("turn %q ended in phase %q, want completed", turnID, event.Phase)
				}
				return
			}
		case <-deadline:
			t.Fatalf("turn %q did not end", turnID)
		}
	}
}

func TestSpawnSubagentToolExposesBackgroundOption(t *testing.T) {
	parameters, ok := spawnSubagentTool{}.Info().Function.Parameters.(map[string]any)
	if !ok {
		t.Fatalf("spawn_subagent parameters have type %T, want map", spawnSubagentTool{}.Info().Function.Parameters)
	}
	properties := parameters["properties"].(map[string]any)
	background, ok := properties["background"].(map[string]any)
	if !ok || background["type"] != "boolean" {
		t.Fatalf("background schema = %#v, want boolean property", properties["background"])
	}
}

func TestParentTerminationCascadesToActiveSubagents(t *testing.T) {
	for _, terminate := range []struct {
		name string
		run  func(*Agent)
	}{
		{name: "terminate", run: func(parent *Agent) { parent.Terminate() }},
		{name: "exit", run: func(parent *Agent) { _ = parent.Exit() }},
	} {
		t.Run(terminate.name, func(t *testing.T) {
			parent := NewAgent()
			childContext, cancelChild := context.WithCancel(context.Background())
			child := NewAgent(WithContext(childContext), WithActorType(ActorTypeSubAgent))
			record := &subagentRecord{
				id: "active-child", status: SubagentStatusRunning, agent: child, cancel: cancelChild,
			}
			parent.subagents.mu.Lock()
			parent.subagents.records[record.id] = record
			parent.subagents.mu.Unlock()

			terminate.run(parent)
			select {
			case <-child.gate.Done():
			case <-time.After(time.Second):
				t.Fatal("parent termination did not exit the active child")
			}
			select {
			case <-childContext.Done():
			case <-time.After(time.Second):
				t.Fatal("parent termination did not cancel the active child context")
			}
		})
	}
}

func hasToolResponse(messages []subagentTestChatMessage, toolName string) bool {
	for _, message := range messages {
		if message.Role == "tool" && message.Name == toolName {
			return true
		}
	}
	return false
}

type subagentProbeTool struct {
	permissions chan<- subagentTestPermissionSnapshot
}

func (subagentProbeTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: "child_probe"}}
}

func (subagentProbeTool) Describe(context.Context, string) string {
	return "record the child security context"
}

func (stub subagentProbeTool) Use(ctx context.Context, input string) (any, error) {
	var args struct {
		Task string `json:"task"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return nil, err
	}
	security := tool.SecurityContextFrom(ctx)
	parentName := ""
	if security != nil && security.Parent != nil {
		parentName = security.Parent.AgentName
	}
	stub.permissions <- subagentTestPermissionSnapshot{
		task: args.Task, canUseShell: tool.CanUseTool(ctx, "bash"),
		canDeleteFiles: tool.CanUseTool(ctx, "delete_file"),
		profileName: func() string {
			if security == nil {
				return ""
			}
			return security.AgentName
		}(),
		parentSecurityName: parentName,
	}
	return "INTERMEDIATE TOOL CONTENT must not appear in the parent result", nil
}

func newSubagentTestAgent(t *testing.T, baseURL, profileDir string, database *db.DB, permissions chan<- subagentTestPermissionSnapshot) (*Agent, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	a := NewAgent(
		WithContext(ctx),
		WithSystemPrompt("Parent system prompt"),
		WithTools(tool.NewRegistry(subagentProbeTool{permissions: permissions})),
		WithDB(database),
		WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: baseURL, APIKey: "dummy", Model: "parent", Models: []string{"parent", "alternate", "profile-model"}},
			},
		}),
	)
	a.spec.SetAgentDirs([]string{profileDir})
	a.spec.SetAgentProfile("parent", "", &tool.SecurityContext{
		AgentName: "parent",
		Rules:     []tool.PermissionRule{{Action: "delete_file", Resource: "*", Effect: tool.EffectDeny}},
	})
	return a, cancel
}
