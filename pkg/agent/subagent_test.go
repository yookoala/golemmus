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
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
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
				inheritCall := testCall("spawn-inherit", "subagent_spawn", `{"prompt":"INHERIT_TASK","background":true}`)
				inheritCall["index"] = 1
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{
					testCall("spawn-profile", "subagent_spawn", `{"prompt":"PROFILE_TASK","agent":"worker","system_prompt":"Custom child instructions","model":"test/alternate","permissions":[{"action":"bash","resource":"*","effect":"allow"}],"background":true}`),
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
			if event != nil && event.ToolCall != nil && event.ToolCall.Name == "subagent_spawn" && event.ToolCall.State == ToolCallStateSucceeded {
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
			if !hasToolResponse(payload.Messages, "subagent_spawn") {
				args := `{"prompt":"child task"}`
				if background {
					args = `{"prompt":"child task","background":true}`
				}
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{testCall("spawn", "subagent_spawn", args)}}, "tool_calls")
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
		if err != nil || lastMsg.Role != session.RoleAssistant {
			t.Fatalf("expected parent history to end on synthetic AI message after hard yield, got %+v (err=%v)", lastMsg, err)
		}
	} else {
		select {
		case event := <-events:
			if event != nil && event.ToolCall != nil && event.ToolCall.Name == "subagent_spawn" && event.ToolCall.State == ToolCallStateSucceeded {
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
				if event == nil || event.ToolCall == nil || event.ToolCall.Name != "subagent_spawn" || event.ToolCall.State != ToolCallStateSucceeded {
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

func TestSpawnSubagentToolSchemaAndDescribe(t *testing.T) {
	parameters, ok := spawnSubagentTool{}.Info().Function.Parameters.(map[string]any)
	if !ok {
		t.Fatalf("spawn_subagent parameters have type %T, want map", spawnSubagentTool{}.Info().Function.Parameters)
	}
	properties := parameters["properties"].(map[string]any)
	desc, ok := properties["description"].(map[string]any)
	if !ok || desc["type"] != "string" {
		t.Fatalf("description schema = %#v, want string property", properties["description"])
	}
	required, ok := parameters["required"].([]string)
	if !ok || len(required) != 1 || required[0] != "prompt" {
		t.Fatalf("required = %#v, want [prompt]", parameters["required"])
	}

	tool := spawnSubagentTool{}
	longDesc := strings.Repeat("word ", 25) // 125 chars -> truncated to 80 runes ending in …
	cases := []struct {
		name         string
		input        string
		want         string
		mustNotHave  []string
		maxRunes     int
		mustEndEllip bool
	}{
		{
			name:        "description with profile omits prompt",
			input:       `{"prompt":"SECRET_LONG_PROMPT","description":"Review hub locking","agent":"worker"}`,
			want:        "Spawn subagent (worker): Review hub locking",
			mustNotHave: []string{"SECRET_LONG_PROMPT"},
		},
		{
			name:        "background with description and default profile",
			input:       `{"prompt":"run tests","description":"Run unit tests","background":true}`,
			want:        "Spawn background subagent (default profile): Run unit tests",
			mustNotHave: []string{"run tests"},
		},
		{
			name:        "multiline whitespace in description is collapsed",
			input:       `{"prompt":"p","description":"  Audit\n\tconcurrency   locks  ","agent":"reviewer"}`,
			want:        "Spawn subagent (reviewer): Audit concurrency locks",
		},
		{
			name:         "overlong description is truncated to 80 runes",
			input:        `{"prompt":"p","description":"` + longDesc + `","agent":"worker"}`,
			maxRunes:     len([]rune("Spawn subagent (worker): ")) + 80,
			mustEndEllip: true,
		},
		{
			name:        "fallback without description never embeds prompt or system_prompt",
			input:       `{"prompt":"LONG_PROMPT_BODY","system_prompt":"LONG_SYSTEM_PROMPT","agent":"researcher"}`,
			want:        "Spawn subagent (researcher)",
			mustNotHave: []string{"LONG_PROMPT_BODY", "LONG_SYSTEM_PROMPT"},
		},
		{
			name:        "fallback background without description or agent",
			input:       `{"prompt":"LONG_PROMPT_BODY","background":true}`,
			want:        "Spawn background subagent (default profile)",
			mustNotHave: []string{"LONG_PROMPT_BODY"},
		},
		{
			name:  "invalid or empty prompt",
			input: `{"prompt":"   "}`,
			want:  "Spawn a subagent without a valid task prompt",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tool.Describe(context.Background(), tc.input)
			if tc.want != "" && got != tc.want {
				t.Fatalf("Describe() = %q, want %q", got, tc.want)
			}
			for _, forbidden := range tc.mustNotHave {
				if strings.Contains(got, forbidden) {
					t.Fatalf("Describe() = %q, must not contain %q", got, forbidden)
				}
			}
			if tc.maxRunes > 0 && len([]rune(got)) > tc.maxRunes {
				t.Fatalf("Describe() rune len = %d, want <= %d (%q)", len([]rune(got)), tc.maxRunes, got)
			}
			if tc.mustEndEllip && !strings.HasSuffix(got, "…") {
				t.Fatalf("Describe() = %q, want trailing ellipsis", got)
			}
		})
	}
}

func TestSubagentInspectionAndTerminationToolsAreRegistered(t *testing.T) {
	agent := NewAgent()
	for _, name := range []string{"subagent_spawn", "subagent_send", "subagent_inspect", "subagent_terminate"} {
		if _, ok := agent.tools.Get(name); !ok {
			t.Errorf("subagent tool %q is not registered", name)
		}
	}
	defaults := DefaultSubagentWatchdogOptions()
	if defaults.MaxDepth != 3 || defaults.StallWarningAfter != 30*time.Second || defaults.StallTerminateAfter != 0 {
		t.Fatalf("default watchdog options = %+v", defaults)
	}
}

func TestInspectSubagentReportsLiveConversationThinkingAndLastTokenTime(t *testing.T) {
	parent := NewAgent()
	child := NewAgent(WithActorType(ActorTypeSubAgent))
	child.sess.Append(session.TextMessage(session.RoleUser, "latest request"))
	child.sess.Append(session.TextMessage(session.RoleAssistant, "partial answer"))
	record := &subagentRecord{
		id: "inspect-child", name: "worker", model: ModelState{ProviderKey: "test", ModelID: "small"},
		status: SubagentStatusRunning, agent: child, manager: parent.subagents, lastActivityAt: time.Now().Add(-time.Minute),
	}
	child.subagentRecord = record
	parent.subagents.mu.Lock()
	parent.subagents.records[record.id] = record
	parent.subagents.mu.Unlock()
	publisher := &subagentEventPublisher{parent: parent.events, subagentID: record.id, record: record}
	publisher.SetContext("inspect-turn", "generation")
	publisher.Emit(&Event{Type: EventTypeReasoning, Phase: TurnPhaseStreamingReasoning, Content: "thinking chunk"})

	health, err := parent.subagents.Inspect(record.id, 4)
	if err != nil {
		t.Fatal(err)
	}
	if health.SubagentID != record.id || health.Status != SubagentStatusRunning || health.Phase != TurnPhaseStreamingReasoning {
		t.Fatalf("inspection identity/state = %+v", health)
	}
	if health.LastTokenAt == nil || time.Since(*health.LastTokenAt) > time.Second {
		t.Fatalf("last token time = %v, want a recent timestamp", health.LastTokenAt)
	}
	if !strings.Contains(health.RecentThinking, "thinking chunk") {
		t.Fatalf("recent thinking = %q, want streamed reasoning", health.RecentThinking)
	}
	if len(health.RecentMessages) != 2 || !strings.Contains(health.RecentMessages[0], "latest request") || !strings.Contains(health.RecentMessages[1], "partial answer") {
		t.Fatalf("recent messages = %#v, want the latest user and assistant messages", health.RecentMessages)
	}
	record.activityMu.RLock()
	lastActivityAt := record.lastActivityAt
	record.activityMu.RUnlock()
	if health.EffectiveLastActivityAt.Before(lastActivityAt) || health.IdleDuration == "" {
		t.Fatalf("effective activity/idle = %v/%q", health.EffectiveLastActivityAt, health.IdleDuration)
	}
}

func TestTerminateSubagentCancelsDescendantsAndReturnsCanceledResult(t *testing.T) {
	root := NewAgent()
	middleContext, cancelMiddle := context.WithCancel(context.Background())
	middle := NewAgent(WithContext(middleContext), WithActorType(ActorTypeSubAgent))
	middleRecord := &subagentRecord{
		id: "terminate-middle", name: "middle", status: SubagentStatusRunning,
		agent: middle, cancel: cancelMiddle, done: make(chan struct{}), manager: root.subagents,
		lastActivityAt: time.Now(),
	}
	middle.subagentRecord = middleRecord
	root.subagents.mu.Lock()
	root.subagents.records[middleRecord.id] = middleRecord
	root.subagents.mu.Unlock()

	grandchildContext, cancelGrandchild := context.WithCancel(context.Background())
	grandchild := NewAgent(WithContext(grandchildContext), WithActorType(ActorTypeSubAgent))
	grandchildRecord := &subagentRecord{
		id: "terminate-grandchild", name: "grandchild", status: SubagentStatusRunning,
		agent: grandchild, cancel: cancelGrandchild, done: make(chan struct{}), manager: middle.subagents,
		lastActivityAt: time.Now(),
	}
	grandchild.subagentRecord = grandchildRecord
	middle.subagents.mu.Lock()
	middle.subagents.records[grandchildRecord.id] = grandchildRecord
	middle.subagents.mu.Unlock()

	result, err := root.subagents.Terminate(middleRecord.id, "requested stop")
	if err != nil {
		t.Fatal(err)
	}
	if result.SubagentID != middleRecord.id || result.Status != "failure" || result.FailureCode != "canceled" || result.Error != "requested stop" {
		t.Fatalf("terminate result = %+v, want canceled failure with the supplied reason", result)
	}
	if middleRecord.status != SubagentStatusCanceled || grandchildRecord.status != SubagentStatusCanceled {
		t.Fatalf("terminated statuses = middle:%s grandchild:%s", middleRecord.status, grandchildRecord.status)
	}
	select {
	case <-middleContext.Done():
	default:
		t.Fatal("middle context was not canceled")
	}
	select {
	case <-grandchildContext.Done():
	default:
		t.Fatal("grandchild context was not canceled")
	}
}

func TestNestedSubagentAntiStallBubblesChildActivityAndAutoTerminatesStalledGrandchild(t *testing.T) {
	grandchildStarted := make(chan struct{}, 1)
	middleStarted := make(chan struct{}, 1)
	continueMiddle := make(chan struct{})
	var middleGenerations atomic.Int32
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
		switch latestUser {
		case "middle task":
			if middleGenerations.Add(1) == 1 {
				middleStarted <- struct{}{}
				select {
				case <-continueMiddle:
				case <-request.Context().Done():
					return
				}
			}
			if !hasToolResponse(payload.Messages, "subagent_spawn") {
				writeTestCompletion(writer, map[string]any{"tool_calls": []any{
					testCall("spawn-grandchild", "subagent_spawn", `{"prompt":"grandchild task","background":true}`),
				}}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "middle finished"}, "stop")
		case "grandchild task":
			select {
			case grandchildStarted <- struct{}{}:
			default:
			}
			<-request.Context().Done()
		default:
			if strings.HasPrefix(latestUser, "[Subagent ") {
				writeTestCompletion(writer, map[string]any{"content": "middle consumed stalled child result"}, "stop")
				return
			}
			http.Error(writer, "unexpected model request for "+latestUser, http.StatusBadRequest)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	options := SubagentWatchdogOptions{MaxDepth: 3, StallWarningAfter: time.Second, StallTerminateAfter: 3 * time.Second}
	root := NewAgent(
		WithContext(ctx),
		WithAppConfig(&config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
			"test": {BaseURL: server.URL, APIKey: "dummy", Model: "parent", Models: []string{"parent"}},
		}}),
		WithSubagentWatchdogOptions(options),
	)
	defer root.Exit()

	spawnResult := make(chan any, 1)
	spawnError := make(chan error, 1)
	go func() {
		result, err := root.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "middle task"})
		if err != nil {
			spawnError <- err
			return
		}
		spawnResult <- result
	}()

	var middle *subagentRecord
	deadline := time.After(3 * time.Second)
	for middle == nil {
		root.subagents.mu.RLock()
		for _, record := range root.subagents.records {
			middle = record
			break
		}
		root.subagents.mu.RUnlock()
		if middle != nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("middle subagent was not registered")
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case <-middleStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("middle subagent inference did not start")
	}
	// Give the middle agent a shorter child watchdog while keeping its own
	// watchdog long enough to prove the descendant keeps the parent alive.
	middle.agent.subagents.watchdog = SubagentWatchdogOptions{
		MaxDepth: 3, StallWarningAfter: 500 * time.Millisecond, StallTerminateAfter: 900 * time.Millisecond,
	}
	close(continueMiddle)
	select {
	case <-grandchildStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("grandchild inference did not start")
	}

	var grandchild *subagentRecord
	deadline = time.After(3 * time.Second)
	for grandchild == nil {
		middle.agent.subagents.mu.RLock()
		for _, record := range middle.agent.subagents.records {
			grandchild = record
			break
		}
		middle.agent.subagents.mu.RUnlock()
		if grandchild != nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("grandchild subagent was not registered")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Simulate a provider activity chunk after the parent has entered its wait.
	grandchild.agent.events.Emit(&Event{Type: EventTypeText, Phase: TurnPhaseStreamingText, Content: "still working"})
	childActivityAt := grandchild.EffectiveLastActivityAt()
	time.Sleep(300 * time.Millisecond)
	middle.activityMu.RLock()
	middleActivityAt := middle.lastActivityAt
	middle.activityMu.RUnlock()
	if middleActivityAt.Before(childActivityAt) {
		t.Fatalf("middle activity %v did not bubble from grandchild activity %v", middleActivityAt, childActivityAt)
	}
	middleHealth, err := root.subagents.Inspect(middle.id, 4)
	if err != nil {
		t.Fatal(err)
	}
	if middleHealth.EffectiveLastActivityAt.Before(childActivityAt) {
		t.Fatalf("middle effective activity %v did not include grandchild activity %v", middleHealth.EffectiveLastActivityAt, childActivityAt)
	}
	for _, warning := range middleHealth.HealthWarnings {
		if warning == "no_recent_activity" {
			t.Fatalf("middle was marked stalled despite grandchild activity: %+v", middleHealth)
		}
	}

	select {
	case err := <-spawnError:
		t.Fatalf("foreground middle spawn failed: %v", err)
	case result := <-spawnResult:
		resultValue, ok := result.(*SubagentResult)
		if !ok || resultValue.Status != "success" {
			t.Fatalf("middle result = %#v, want successful completion after child termination", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("middle subagent did not finish after stalled grandchild termination")
	}

	health, err := root.subagents.Inspect(grandchild.id, 4)
	if err != nil {
		t.Fatal(err)
	}
	if health.Status != SubagentStatusFailed || health.Result == nil || health.Result.FailureCode != "stalled" || health.Result.Error != "subagent stalled with no activity" {
		t.Fatalf("grandchild health/result = %+v, want auto-terminated stalled failure", health)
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

func TestSubagentInheritsLightSandboxExecutorAndMountedAllowedPaths(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	roCfg := filepath.Join(outsideDir, "app.conf")
	if err := os.WriteFile(roCfg, []byte("secret-config-data"), 0644); err != nil {
		t.Fatal(err)
	}

	var childReadOutput string
	var childWriteOutput string
	var step int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		step++
		switch step {
		case 1:
			args, _ := json.Marshal(map[string]string{"filename": roCfg})
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{
				testCall("sub_read", "read", string(args)),
			}}, "tool_calls")
		case 2:
			for _, msg := range payload.Messages {
				if msg.Role == "tool" && msg.ToolCallID == "sub_read" {
					childReadOutput = msg.Content
				}
			}
			args, _ := json.Marshal(map[string]string{"filename": roCfg, "content": "mutated"})
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{
				testCall("sub_write", "write_file", string(args)),
			}}, "tool_calls")
		default:
			for _, msg := range payload.Messages {
				if msg.Role == "tool" && msg.ToolCallID == "sub_write" {
					childWriteOutput = msg.Content
				}
			}
			writeTestCompletion(writer, map[string]any{"content": "subagent finished check"}, "stop")
		}
	}))
	defer server.Close()

	profileDir := t.TempDir()
	profileYAML := "---\ndescription: Inspects mounted files\npermissions:\n  - action: read\n    resource: \"**\"\n    effect: allow\n  - action: write\n    resource: \"**\"\n    effect: allow\n---\nInspect files."
	if err := os.WriteFile(filepath.Join(profileDir, "inspector.md"), []byte(profileYAML), 0644); err != nil {
		t.Fatal(err)
	}

	parent := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: server.URL, APIKey: "dummy", Model: "model", Models: []string{"model"}},
			},
		}),
	)
	parent.spec.SetAgentDirs([]string{profileDir})

	sandbox := newTestSandboxExecutor(
		workDir, "sandbox-sub", "Go Sandbox", "image", "golang:1.26",
		[]executor.MountSpec{
			{Path: workDir, ReadOnly: false},
			{Path: roCfg, ReadOnly: true},
		},
	)
	if err := parent.SwitchExecutor(sandbox); err != nil {
		t.Fatalf("SwitchExecutor: %v", err)
	}

	rawRes, err := parent.subagents.Spawn(context.Background(), SpawnSubagentParams{
		Prompt: "read and attempt to write mounted config",
		Agent:  "inspector",
		Model:  "test/model",
	})
	if err != nil {
		t.Fatalf("Spawn(): %v", err)
	}
	res, ok := rawRes.(*SubagentResult)
	if !ok || res.Status != "success" {
		t.Fatalf("unexpected subagent result: %#v", rawRes)
	}
	if sandbox.calls < 2 {
		t.Fatalf("expected child workspace tools to execute via parent Light Sandbox executor, got %d calls", sandbox.calls)
	}
	if !strings.Contains(childReadOutput, "secret-config-data") {
		t.Fatalf("subagent read of mounted file outside WorkDir failed: %q", childReadOutput)
	}
	if !strings.Contains(strings.ToLower(childWriteOutput), "read-only") && !strings.Contains(strings.ToLower(childWriteOutput), "not permitted") {
		t.Fatalf("subagent write_file on read-only mount was not rejected: %q", childWriteOutput)
	}
	data, err := os.ReadFile(roCfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "secret-config-data" {
		t.Fatalf("read-only mounted file was modified: %q", string(data))
	}
	if sandbox.closedCount != 0 {
		t.Fatalf("subagent completion/cleanup unexpectedly closed parent sandbox executor (closedCount=%d)", sandbox.closedCount)
	}
}

func newTestParentForSubagentSend(t *testing.T, handler http.HandlerFunc) (*Agent, func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	appCfg := &config.Config{
		DefaultProvider: "test",
		Providers: map[string]provider.ProviderConfig{
			"test": {
				Name:    "Test",
				BaseURL: server.URL,
				APIKey:  "test-key",
				Model:   "small",
				Models:  []string{"small"},
			},
		},
	}
	parent := NewAgent(
		WithContext(context.Background()),
		WithAppConfig(appCfg),
	)
	go parent.Run()
	cleanup := func() {
		_ = parent.Exit()
		server.Close()
	}
	return parent, cleanup
}

func TestSubagentSendForegroundContinuesWithPreservedHistory(t *testing.T) {
	var mu sync.Mutex
	var requests []subagentTestChatRequest
	parent, cleanup := newTestParentForSubagentSend(t, func(w http.ResponseWriter, r *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, payload)
		mu.Unlock()
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		switch latestUser {
		case "TURN_1_PROMPT":
			writeTestCompletion(w, map[string]any{"content": "TURN_1_ANSWER"}, "stop")
		case "TURN_2_PROMPT":
			writeTestCompletion(w, map[string]any{"content": "TURN_2_ANSWER"}, "stop")
		default:
			writeTestCompletion(w, map[string]any{"content": "UNEXPECTED: " + latestUser}, "stop")
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rawFirst, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{
		Prompt:     "TURN_1_PROMPT",
		Background: false,
	})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	firstRes, ok := rawFirst.(*SubagentResult)
	if !ok || firstRes.Status != "success" || firstRes.Output != "TURN_1_ANSWER" {
		t.Fatalf("first result = %#v, want TURN_1_ANSWER success", rawFirst)
	}
	if parent.subagents.HasActiveSubagents() {
		t.Fatal("HasActiveSubagents() = true while subagent is idle between turns")
	}

	rawSecond, err := parent.subagents.Send(ctx, SendSubagentParams{
		SubagentID: firstRes.SubagentID,
		Prompt:     "TURN_2_PROMPT",
		Background: false,
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	secondRes, ok := rawSecond.(*SubagentResult)
	if !ok || secondRes.Status != "success" || secondRes.Output != "TURN_2_ANSWER" {
		t.Fatalf("second result = %#v, want TURN_2_ANSWER success", rawSecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("LLM requests = %d, want 2", len(requests))
	}
	var rolesAndContent []string
	for _, m := range requests[1].Messages {
		if m.Role == "system" {
			continue
		}
		rolesAndContent = append(rolesAndContent, m.Role+":"+m.Content)
	}
	want := []string{"user:TURN_1_PROMPT", "assistant:TURN_1_ANSWER", "user:TURN_2_PROMPT"}
	if strings.Join(rolesAndContent, "|") != strings.Join(want, "|") {
		t.Fatalf("second turn history = %v, want %v", rolesAndContent, want)
	}
}

func TestSubagentSendBackgroundNotifiesParentOnCompletion(t *testing.T) {
	releaseTurn2 := make(chan struct{})
	turn2Started := make(chan struct{}, 1)
	wakeupReceived := make(chan string, 1)

	parent, cleanup := newTestParentForSubagentSend(t, func(w http.ResponseWriter, r *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		switch {
		case latestUser == "BG_TURN_1":
			writeTestCompletion(w, map[string]any{"content": "BG_ANS_1"}, "stop")
		case latestUser == "BG_TURN_2":
			select {
			case turn2Started <- struct{}{}:
			default:
			}
			<-releaseTurn2
			writeTestCompletion(w, map[string]any{"content": "BG_ANS_2"}, "stop")
		case strings.Contains(latestUser, "completed (succeeded)") && strings.Contains(latestUser, "BG_ANS_2"):
			select {
			case wakeupReceived <- latestUser:
			default:
			}
			writeTestCompletion(w, map[string]any{"content": "Parent acknowledged follow-up"}, "stop")
		default:
			writeTestCompletion(w, map[string]any{"content": "ok"}, "stop")
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rawFirst, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "BG_TURN_1", Background: false})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	subID := rawFirst.(*SubagentResult).SubagentID

	rawSend, err := parent.subagents.Send(ctx, SendSubagentParams{
		SubagentID: subID,
		Prompt:     "BG_TURN_2",
		Background: true,
	})
	if err != nil {
		t.Fatalf("Send(background=true) error = %v", err)
	}
	sendResp, ok := rawSend.(SendSubagentResponse)
	if !ok || sendResp.Status != "sent" || !sendResp.Background || sendResp.SubagentID != subID {
		t.Fatalf("Send(background=true) = %#v, want sent/background response", rawSend)
	}

	select {
	case <-turn2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background follow-up turn to start")
	}
	close(releaseTurn2)

	select {
	case msg := <-wakeupReceived:
		if !strings.Contains(msg, subID) || !strings.Contains(msg, "BG_ANS_2") {
			t.Fatalf("unexpected wakeup message: %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for parent completion notification after background subagent_send")
	}
}

func TestSubagentSendContinuesFailedSubagent(t *testing.T) {
	var attempts atomic.Int32
	parent, cleanup := newTestParentForSubagentSend(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "temporary upstream failure", http.StatusInternalServerError)
			return
		}
		writeTestCompletion(w, map[string]any{"content": "RECOVERED_ANSWER"}, "stop")
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rawFirst, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "FAIL_FIRST", Background: false})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	firstRes := rawFirst.(*SubagentResult)
	if firstRes.Status != "failure" {
		t.Fatalf("first status = %q, want failure", firstRes.Status)
	}

	rawSecond, err := parent.subagents.Send(ctx, SendSubagentParams{
		SubagentID: firstRes.SubagentID,
		Prompt:     "TRY_AGAIN",
		Background: false,
	})
	if err != nil {
		t.Fatalf("Send() on failed subagent error = %v", err)
	}
	secondRes := rawSecond.(*SubagentResult)
	if secondRes.Status != "success" || secondRes.Output != "RECOVERED_ANSWER" {
		t.Fatalf("second result = %#v, want RECOVERED_ANSWER success", secondRes)
	}
}

func TestSubagentSendValidationAndLifecycleErrors(t *testing.T) {
	releaseRunning := make(chan struct{})
	runningStarted := make(chan struct{}, 1)
	parent, cleanup := newTestParentForSubagentSend(t, func(w http.ResponseWriter, r *http.Request) {
		var payload subagentTestChatRequest
		_ = json.NewDecoder(r.Body).Decode(&payload)
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		if latestUser == "BLOCK_RUNNING" {
			select {
			case runningStarted <- struct{}{}:
			default:
			}
			<-releaseRunning
		}
		writeTestCompletion(w, map[string]any{"content": "done"}, "stop")
	})
	defer func() {
		select {
		case <-releaseRunning:
		default:
			close(releaseRunning)
		}
		cleanup()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Unknown subagent ID.
	if _, err := parent.subagents.Send(ctx, SendSubagentParams{SubagentID: "missing-id", Prompt: "hello"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Send(unknown) err = %v, want not found", err)
	}

	// 2. Currently running subagent.
	rawBG, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "BLOCK_RUNNING", Background: true})
	if err != nil {
		t.Fatalf("Spawn(background) error = %v", err)
	}
	runningID := rawBG.(SpawnSubagentResponse).SubagentID
	<-runningStarted
	if _, err := parent.subagents.Send(ctx, SendSubagentParams{SubagentID: runningID, Prompt: "interrupt"}); err == nil || !strings.Contains(err.Error(), "currently running") {
		t.Fatalf("Send(running) err = %v, want currently running error", err)
	}

	// 3. Terminated (canceled) subagent.
	if _, err := parent.subagents.Terminate(runningID, "done testing"); err != nil {
		t.Fatalf("Terminate() error = %v", err)
	}
	if _, err := parent.subagents.Send(ctx, SendSubagentParams{SubagentID: runningID, Prompt: "revive"}); err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Fatalf("Send(terminated) err = %v, want terminated error", err)
	}

	// 4. Executor mismatch.
	rawIdle, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "QUICK_IDLE", Background: false})
	if err != nil {
		t.Fatalf("Spawn(idle) error = %v", err)
	}
	idleID := rawIdle.(*SubagentResult).SubagentID
	rec := parent.subagents.findSubagent(idleID)
	rec.executorID = "other-executor"
	if _, err := parent.subagents.Send(ctx, SendSubagentParams{SubagentID: idleID, Prompt: "hello"}); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("Send(executor mismatch) err = %v, want detached error", err)
	}
	rec.executorID = parent.ActiveExecutorState().ID

	// 5. Terminate an already idle subagent: returns result and prevents further Send.
	termRes, err := parent.subagents.Terminate(idleID, "cleanup idle")
	if err != nil {
		t.Fatalf("Terminate(idle) error = %v", err)
	}
	if termRes.SubagentID != idleID {
		t.Fatalf("Terminate(idle) result = %+v", termRes)
	}
	if _, err := parent.subagents.Send(ctx, SendSubagentParams{SubagentID: idleID, Prompt: "after idle terminate"}); err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Fatalf("Send(after idle terminate) err = %v, want terminated error", err)
	}
}

func TestSubagentSendForegroundCanBeBackgroundedMidTurn(t *testing.T) {
	turn2Started := make(chan struct{}, 1)
	releaseTurn2 := make(chan struct{})
	parentNotified := make(chan struct{}, 1)

	parent, cleanup := newTestParentForSubagentSend(t, func(w http.ResponseWriter, r *http.Request) {
		var payload subagentTestChatRequest
		_ = json.NewDecoder(r.Body).Decode(&payload)
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		switch {
		case latestUser == "DETACH_TURN_1":
			writeTestCompletion(w, map[string]any{"content": "DETACH_ANS_1"}, "stop")
		case latestUser == "DETACH_TURN_2":
			select {
			case turn2Started <- struct{}{}:
			default:
			}
			<-releaseTurn2
			writeTestCompletion(w, map[string]any{"content": "DETACH_ANS_2"}, "stop")
		case strings.Contains(latestUser, "DETACH_ANS_2"):
			select {
			case parentNotified <- struct{}{}:
			default:
			}
			writeTestCompletion(w, map[string]any{"content": "ack"}, "stop")
		default:
			writeTestCompletion(w, map[string]any{"content": "ok"}, "stop")
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rawFirst, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "DETACH_TURN_1", Background: false})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	subID := rawFirst.(*SubagentResult).SubagentID

	type sendOutcome struct {
		res any
		err error
	}
	doneCh := make(chan sendOutcome, 1)
	go func() {
		res, err := parent.subagents.Send(ctx, SendSubagentParams{
			SubagentID: subID,
			Prompt:     "DETACH_TURN_2",
			Background: false,
		})
		doneCh <- sendOutcome{res: res, err: err}
	}()

	select {
	case <-turn2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DETACH_TURN_2 to start")
	}

	if !parent.BackgroundSubagent(subID) {
		t.Fatal("BackgroundSubagent() = false, want true")
	}

	select {
	case out := <-doneCh:
		if out.err != nil {
			t.Fatalf("Send() returned error after backgrounding: %v", out.err)
		}
		resp, ok := out.res.(SendSubagentResponse)
		if !ok || resp.Status != "sent" || !resp.Background {
			t.Fatalf("Send() after backgrounding = %#v, want sent/background", out.res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("foreground Send() did not return after BackgroundSubagent()")
	}

	close(releaseTurn2)
	select {
	case <-parentNotified:
	case <-time.After(5 * time.Second):
		t.Fatal("parent was not notified when backgrounded subagent_send completed")
	}
}

func TestSubagentTerminateAllReapsIdleSubagents(t *testing.T) {
	parent, cleanup := newTestParentForSubagentSend(t, func(w http.ResponseWriter, r *http.Request) {
		writeTestCompletion(w, map[string]any{"content": "IDLE_DONE"}, "stop")
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rawFirst, err := parent.subagents.Spawn(ctx, SpawnSubagentParams{Prompt: "GO_IDLE", Background: false})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	subID := rawFirst.(*SubagentResult).SubagentID
	rec := parent.subagents.findSubagent(subID)
	if rec == nil || rec.agent == nil {
		t.Fatal("expected subagent record")
	}

	parent.subagents.TerminateAll()

	select {
	case <-rec.agent.gate.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("idle subagent gate.Done() was not closed by TerminateAll()")
	}

	parent.subagents.mu.RLock()
	status := rec.status
	result := rec.result
	terminated := rec.terminated
	parent.subagents.mu.RUnlock()
	if !terminated {
		t.Fatal("record.terminated = false after TerminateAll()")
	}
	if status != SubagentStatusSucceeded || result == nil || result.Output != "IDLE_DONE" {
		t.Fatalf("TerminateAll() clobbered completed idle result: status=%q result=%+v", status, result)
	}
	if _, err := parent.subagents.Send(ctx, SendSubagentParams{SubagentID: subID, Prompt: "too late"}); err == nil {
		t.Fatal("Send() succeeded after TerminateAll(), want error")
	}
}
