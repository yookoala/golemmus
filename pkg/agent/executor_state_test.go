package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

type testIdentityExecutor struct {
	*executor.LocalExecutor
	identity executor.Identity
	calls    int
}

func (e *testIdentityExecutor) Identity() executor.Identity { return e.identity }

func (e *testIdentityExecutor) ExecuteWorkspaceTool(context.Context, string, string) (tool.ToolExecutionResult, error) {
	e.calls++
	return tool.ToolExecutionResult{}, nil
}

func newTestRemoteExecutor(dir, id, label string) *testIdentityExecutor {
	return &testIdentityExecutor{
		LocalExecutor: executor.NewLocalExecutor(dir),
		identity:      executor.Identity{ID: id, Label: label, IsRemote: true, Host: "example.test", User: "tester", OS: "Linux", Arch: "amd64", WorkDir: dir},
	}
}

func TestAgentDefaultExecutorIsLocalAndSystemPromptOmitsRemotePassage(t *testing.T) {
	a := NewAgent()
	state := a.ActiveExecutorState()
	if state.ID != "local" || state.Label != "local" || state.IsRemote {
		t.Fatalf("default executor state = %+v, want local", state)
	}
	if strings.Contains(a.spec.ComposedSystemPrompt(), "<remote_executor>") {
		t.Fatal("local system prompt contains remote executor passage")
	}
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	for len(events) > 0 {
		event := <-events
		if event.Kind == EventKindExecutorState {
			if event.ExecutorState == nil || event.ExecutorState.ID != "local" || event.ExecutorState.IsRemote {
				t.Fatalf("initial executor event = %+v, want local", event.ExecutorState)
			}
			return
		}
	}
	t.Fatal("Subscribe() did not emit initial executor state")
}

func TestSwitchExecutorBeforePromptUpdatesSystemPromptWithoutHistoryNotice(t *testing.T) {
	a := NewAgent()
	localWorkDir := a.spec.LocalWorkDir()
	a.InitializeHistory()
	remote := newTestRemoteExecutor(t.TempDir(), "remote-1", "build host")
	if err := a.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(): %v", err)
	}
	state := a.ActiveExecutorState()
	if !state.IsRemote || state.ID != "remote-1" || a.spec.WorkDir() != remote.identity.WorkDir || a.spec.LocalWorkDir() != localWorkDir {
		t.Fatalf("active state = %+v, workdir = %q, local workdir = %q", state, a.spec.WorkDir(), a.spec.LocalWorkDir())
	}
	messages := a.sess.Messages()
	if len(messages) != 1 {
		t.Fatalf("pre-prompt switch added conversation messages: %d", len(messages))
	}
	text := messages[0].Parts[0].(llms.TextContent).Text
	for _, want := range []string{"<remote_executor>", "build host (Linux amd64", remote.identity.WorkDir, "golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill"} {
		if !strings.Contains(text, want) {
			t.Errorf("composed prompt does not contain %q", want)
		}
	}
}

func TestSwitchExecutorMidConversationAppendsSystemNoticeAndRoutesTools(t *testing.T) {
	a := NewAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	// Consume initial state events so the switch event is unambiguous.
	for {
		select {
		case <-events:
		default:
			goto initialEventsDrained
		}
	}
initialEventsDrained:
	a.InitializeHistory()
	a.sess.AppendUserPrompt("hello")
	remote := newTestRemoteExecutor(t.TempDir(), "remote-1", "build host")
	if err := a.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(remote): %v", err)
	}
	if a.tools.Executor() != remote {
		t.Fatal("workspace tool registry did not receive the remote executor")
	}
	messages := a.sess.Messages()
	if len(messages) != 3 {
		t.Fatalf("message count after mid-conversation switch = %d, want 3", len(messages))
	}
	notice := messages[2].Parts[0].(llms.TextContent).Text
	if !strings.Contains(notice, "Execution environment switched to build host (Linux amd64, working directory: "+remote.identity.WorkDir+")") {
		t.Fatalf("switch notice = %q", notice)
	}
	if !strings.Contains(a.spec.ComposedSystemPrompt(), "<remote_executor>") {
		t.Fatal("remote system prompt was not composed")
	}
	select {
	case event := <-events:
		if event.Kind != EventKindExecutorState || event.ExecutorState == nil || event.ExecutorState.ID != "remote-1" {
			t.Fatalf("executor switch event = %+v", event)
		}
	default:
		t.Fatal("executor state event was not emitted")
	}
	if err := a.SwitchExecutor(nil); err != nil {
		t.Fatalf("SwitchExecutor(local): %v", err)
	}
	if a.tools.Executor() != nil || strings.Contains(a.spec.ComposedSystemPrompt(), "<remote_executor>") {
		t.Fatal("switching local did not restore local tool and prompt state")
	}
	messages = a.sess.Messages()
	if len(messages) != 4 || !strings.Contains(messages[3].Parts[0].(llms.TextContent).Text, "switched to local (working directory:") {
		t.Fatalf("local switch notice/history = %#v", messages)
	}
}

func TestSwitchExecutorRejectedWhileSubagentIsRunning(t *testing.T) {
	parent := NewAgent()
	child := NewAgent()
	parent.subagents.mu.Lock()
	parent.subagents.records["running-child"] = &subagentRecord{
		id: "running-child", status: SubagentStatusSucceeded, agent: child, manager: parent.subagents,
	}
	child.subagents.mu.Lock()
	child.subagents.records["running-grandchild"] = &subagentRecord{
		id: "running-grandchild", status: SubagentStatusRunning, manager: child.subagents,
	}
	child.subagents.mu.Unlock()
	parent.subagents.mu.Unlock()

	before := parent.ActiveExecutorState()
	if err := parent.SwitchExecutor(newTestRemoteExecutor(t.TempDir(), "remote-1", "remote")); err != ErrSubagentsRunning {
		t.Fatalf("SwitchExecutor() error = %v, want ErrSubagentsRunning", err)
	}
	if after := parent.ActiveExecutorState(); after != before {
		t.Fatalf("executor changed despite active descendant: before=%+v after=%+v", before, after)
	}
}

func TestSubagentInheritsParentExecutorAndDetachesOnSwitchUntilReattached(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "child completed"}, "stop")
	}))
	defer server.Close()
	parent := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: server.URL, APIKey: "dummy", Model: "model", Models: []string{"model"}},
			},
		}),
		WithTools(tool.NewRegistry()),
	)
	remote := newTestRemoteExecutor(t.TempDir(), "remote-1", "remote")
	if err := parent.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(remote): %v", err)
	}
	parentEvents, unsubscribe := parent.Subscribe()
	defer unsubscribe()
	for {
		select {
		case <-parentEvents:
		default:
			goto initialParentEventsDrained
		}
	}
initialParentEventsDrained:
	_, err := parent.subagents.Spawn(context.Background(), SpawnSubagentParams{Prompt: "finish this", Model: "test/model"})
	if err != nil {
		t.Fatalf("Spawn(): %v", err)
	}
	parent.subagents.mu.RLock()
	var record *subagentRecord
	for _, candidate := range parent.subagents.records {
		record = candidate
		break
	}
	parent.subagents.mu.RUnlock()
	if record == nil {
		t.Fatal("spawn did not retain subagent record")
	}
	var spawnEvent *SubagentEvent
	for len(parentEvents) > 0 {
		event := <-parentEvents
		if event.Kind == EventKindSubagent && event.Subagent != nil && event.Subagent.SubagentID == record.id {
			spawnEvent = event.Subagent
			break
		}
	}
	if spawnEvent == nil || spawnEvent.ExecutorID != "remote-1" {
		t.Fatalf("spawn event = %+v, want executor ID remote-1", spawnEvent)
	}
	if record.executorID != "remote-1" || record.agent.ActiveExecutor() != remote || record.agent.tools.Executor() != remote || record.agent.spec.WorkDir() != remote.identity.WorkDir {
		t.Fatalf("subagent executor inheritance failed: executorID=%q state=%+v workdir=%q", record.executorID, record.agent.ActiveExecutorState(), record.agent.spec.WorkDir())
	}
	for _, name := range []string{"golemmus_models", "golemmus_agents", "golemmus_agents_md"} {
		registered, ok := record.agent.tools.Get(name)
		if !ok {
			t.Errorf("subagent is missing local tool %q", name)
			continue
		}
		switch localTool := registered.(type) {
		case *golemmusModelsTool:
			if localTool.agent != record.agent {
				t.Errorf("%s is still bound to the parent agent", name)
			}
		case *golemmusAgentsTool:
			if localTool.agent != record.agent {
				t.Errorf("%s is still bound to the parent agent", name)
			}
		case *golemmusAgentsMDTool:
			if localTool.agent != record.agent {
				t.Errorf("%s is still bound to the parent agent", name)
			}
		default:
			t.Errorf("%s has unexpected binding type %T", name, registered)
		}
	}
	health, err := parent.subagents.Inspect(record.id, 4)
	if err != nil {
		t.Fatalf("Inspect() on bound executor: %v", err)
	}
	if health.ExecutorID != "remote-1" {
		t.Fatalf("SubagentHealth.ExecutorID = %q, want remote-1", health.ExecutorID)
	}
	if err := parent.SwitchExecutor(nil); err != nil {
		t.Fatalf("SwitchExecutor(local): %v", err)
	}
	if _, err := parent.subagents.Inspect(record.id, 4); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("Inspect() on a different executor error = %v, want detached error", err)
	}
	if err := parent.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(remote reattach): %v", err)
	}
	if _, err := parent.subagents.Inspect(record.id, 4); err != nil {
		t.Fatalf("Inspect() after reattaching executor: %v", err)
	}
}
