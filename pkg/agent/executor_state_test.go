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
	identity    executor.Identity
	calls       int
	closedCount int
	onExec      func(ctx context.Context, name, input string) (tool.ToolExecutionResult, error)
}

func (e *testIdentityExecutor) Identity() executor.Identity {
	id := e.identity
	id.Mounts = append([]executor.MountSpec(nil), e.identity.Mounts...)
	return id
}

func (e *testIdentityExecutor) ExecuteWorkspaceTool(ctx context.Context, name, input string) (tool.ToolExecutionResult, error) {
	e.calls++
	if e.onExec != nil {
		return e.onExec(ctx, name, input)
	}
	return e.LocalExecutor.ExecuteWorkspaceTool(ctx, name, input)
}

func (e *testIdentityExecutor) Close() error {
	e.closedCount++
	return nil
}

func newTestRemoteExecutor(dir, id, label string) *testIdentityExecutor {
	return &testIdentityExecutor{
		LocalExecutor: executor.NewLocalExecutor(dir),
		identity:      executor.Identity{ID: id, Label: label, Kind: executor.KindRemote, IsRemote: true, Host: "example.test", User: "tester", OS: "Linux", Arch: "amd64", WorkDir: dir},
	}
}

func newTestSandboxExecutor(dir, id, label, sourceType, source string, mounts []executor.MountSpec) *testIdentityExecutor {
	return &testIdentityExecutor{
		LocalExecutor: executor.NewLocalExecutor(dir),
		identity: executor.Identity{
			ID:         id,
			Label:      label,
			Kind:       executor.KindLightSandbox,
			IsRemote:   false,
			OS:         "linux",
			Arch:       "amd64",
			WorkDir:    dir,
			SourceType: sourceType,
			Source:     source,
			Mounts:     append([]executor.MountSpec(nil), mounts...),
		},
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

func TestSwitchExecutorBeforePromptUpdatesSystemPromptAndAppendsSwitchNotice(t *testing.T) {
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
	if len(messages) != 2 {
		t.Fatalf("pre-prompt switch message count = %d, want 2 (system prompt + switch notice)", len(messages))
	}
	text := messages[0].Parts[0].(llms.TextContent).Text
	for _, want := range []string{"<remote_executor>", "build host (Linux amd64", remote.identity.WorkDir, "golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill"} {
		if !strings.Contains(text, want) {
			t.Errorf("composed prompt does not contain %q", want)
		}
	}
	if messages[1].Role != llms.ChatMessageTypeSystem {
		t.Fatalf("messages[1].Role = %q, want system", messages[1].Role)
	}
	switchNotice := messages[1].Parts[0].(llms.TextContent).Text
	if !strings.Contains(switchNotice, "Execution environment switched to build host") {
		t.Fatalf("pre-prompt switch notice = %q", switchNotice)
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

func TestSwitchLightSandboxExecutorSystemPromptCloseAndExitTeardown(t *testing.T) {
	a := NewAgent()
	a.InitializeHistory()

	workDirA := t.TempDir()
	sandboxA := newTestSandboxExecutor(
		workDirA, "sandbox-a", "Go Alpha", "image", "docker.io/library/golang:1.26",
		[]executor.MountSpec{{Path: workDirA}},
	)
	if err := a.SwitchExecutor(sandboxA); err != nil {
		t.Fatalf("SwitchExecutor(sandboxA): %v", err)
	}
	if a.tools.Executor() != sandboxA {
		t.Fatal("tools registry was not bound to sandboxA")
	}

	workDirB := t.TempDir()
	roCfgPath := t.TempDir() + "/config.json"
	mountsB := []executor.MountSpec{
		{Path: workDirB, ReadOnly: false},
		{Path: roCfgPath, ReadOnly: true},
	}
	sandboxB := newTestSandboxExecutor(
		workDirB, "sandbox-b", "Go Beta", "containerfile", "/etc/containers/Containerfile.dev",
		mountsB,
	)
	if err := a.SwitchExecutor(sandboxB); err != nil {
		t.Fatalf("SwitchExecutor(sandboxB): %v", err)
	}
	if sandboxA.closedCount != 1 {
		t.Fatalf("sandboxA.closedCount = %d after switch, want 1", sandboxA.closedCount)
	}
	if sandboxB.closedCount != 0 {
		t.Fatalf("sandboxB.closedCount = %d while active, want 0", sandboxB.closedCount)
	}

	stateB := a.ActiveExecutorState()
	// Compile-time & runtime check that ExecutorState remains Go comparable.
	if stateB != a.ActiveExecutorState() {
		t.Fatal("ExecutorState equality check failed")
	}
	if stateB.Kind != executor.KindLightSandbox || stateB.SourceType != "containerfile" || stateB.Source != "/etc/containers/Containerfile.dev" {
		t.Fatalf("unexpected sandbox ExecutorState: %+v", stateB)
	}
	if gotMounts := stateB.Mounts(); len(gotMounts) != 2 || !gotMounts[1].ReadOnly || gotMounts[1].Path != roCfgPath {
		t.Fatalf("stateB.Mounts() = %+v, want %+v", gotMounts, mountsB)
	}

	prompt := a.spec.ComposedSystemPrompt()
	for _, want := range []string{
		"<light_sandbox_executor>",
		"Go Beta",
		"/etc/containers/Containerfile.dev",
		workDirB,
		roCfgPath + " (ro)",
		"</light_sandbox_executor>",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("ComposedSystemPrompt() missing %q:\n%s", want, prompt)
		}
	}

	messages := a.sess.Messages()
	lastMsg := messages[len(messages)-1].Parts[0].(llms.TextContent).Text
	for _, want := range []string{"Go Beta", "/etc/containers/Containerfile.dev", workDirB, roCfgPath + " (ro)"} {
		if !strings.Contains(lastMsg, want) {
			t.Errorf("history switch notice missing %q: %q", want, lastMsg)
		}
	}
	tuiNotice := FormatExecutorSwitchTranscriptNotice(stateB)
	for _, want := range []string{"Go Beta", "/etc/containers/Containerfile.dev", workDirB, roCfgPath + " (ro)"} {
		if !strings.Contains(tuiNotice, want) {
			t.Errorf("FormatExecutorSwitchTranscriptNotice missing %q: %q", want, tuiNotice)
		}
	}

	// Terminate() (Ctrl+C turn interrupt) MUST NOT close the active sandbox executor.
	a.Terminate()
	if sandboxB.closedCount != 0 {
		t.Fatalf("sandboxB.closedCount = %d after Terminate(), want 0", sandboxB.closedCount)
	}

	// Exit() (app shutdown) MUST close the active sandbox executor.
	if err := a.Exit(); err != nil {
		t.Fatalf("Exit(): %v", err)
	}
	if sandboxB.closedCount != 1 {
		t.Fatalf("sandboxB.closedCount = %d after Exit(), want 1", sandboxB.closedCount)
	}

	// Verify switching an executor whose empty WorkDir causes executorWithIdentity
	// wrapping never panics on interface comparison and does not self-close when re-applied.
	a2 := NewAgent()
	a2.InitializeHistory()
	emptyWorkDirSandbox := newTestSandboxExecutor(
		"", "sandbox-wrap", "", "image", "alpine:3.21",
		[]executor.MountSpec{{Path: a2.spec.LocalWorkDir(), ReadOnly: false}},
	)
	if err := a2.SwitchExecutor(emptyWorkDirSandbox); err != nil {
		t.Fatalf("SwitchExecutor(wrapped): %v", err)
	}
	if err := a2.SwitchExecutor(emptyWorkDirSandbox); err != nil {
		t.Fatalf("SwitchExecutor(same wrapped underlying): %v", err)
	}
	if emptyWorkDirSandbox.closedCount != 0 {
		t.Fatalf("re-switching same underlying executor closed it: closedCount=%d", emptyWorkDirSandbox.closedCount)
	}
	if err := a2.SwitchExecutor(nil); err != nil {
		t.Fatalf("SwitchExecutor(nil after wrapped): %v", err)
	}
	if emptyWorkDirSandbox.closedCount != 1 {
		t.Fatalf("switching away from wrapped executor closedCount=%d, want 1", emptyWorkDirSandbox.closedCount)
	}
}

func TestRestoreExecutorSetsPromptAndRoutingWithoutAppendingDuplicateHistory(t *testing.T) {
	original := NewAgent()
	original.InitializeHistory()
	workDir := t.TempDir()
	roPath := t.TempDir() + "/settings.toml"
	sandbox := newTestSandboxExecutor(
		workDir, "sandbox-restore", "Saved Sandbox", "image", "golang:1.26",
		[]executor.MountSpec{{Path: workDir}, {Path: roPath, ReadOnly: true}},
	)
	if err := original.SwitchExecutor(sandbox); err != nil {
		t.Fatalf("SwitchExecutor: %v", err)
	}
	original.sess.AppendUserPrompt("build the binary")
	encoded, err := original.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	wantCount := len(original.sess.Messages())

	restored := NewAgent()
	events, unsubscribe := restored.Subscribe()
	defer unsubscribe()
	for len(events) > 0 {
		<-events
	}
	if err := restored.RestoreHistory(encoded); err != nil {
		t.Fatalf("RestoreHistory: %v", err)
	}
	restoredSandbox := newTestSandboxExecutor(
		workDir, "sandbox-restore", "Saved Sandbox", "image", "golang:1.26",
		[]executor.MountSpec{{Path: workDir}, {Path: roPath, ReadOnly: true}},
	)
	if err := restored.RestoreExecutor(restoredSandbox); err != nil {
		t.Fatalf("RestoreExecutor: %v", err)
	}
	if restored.tools.Executor() != restoredSandbox {
		t.Fatal("RestoreExecutor did not bind workspace tools to restoredSandbox")
	}
	if !strings.Contains(restored.spec.ComposedSystemPrompt(), "<light_sandbox_executor>") {
		t.Fatal("RestoreExecutor did not update ComposedSystemPrompt with <light_sandbox_executor>")
	}
	if got := len(restored.sess.Messages()); got != wantCount {
		t.Fatalf("len(restored.sess.Messages()) = %d, want %d (no duplicate switch notice)", got, wantCount)
	}
	select {
	case ev := <-events:
		t.Fatalf("RestoreExecutor unexpectedly emitted event: %+v", ev)
	default:
	}
}

func TestTurnRunnerFlushesSandboxRestartNoticeAfterAllToolCallResponses(t *testing.T) {
	var generation int
	var secondGenMessages []subagentTestChatMessage
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		generation++
		if generation == 1 {
			call1 := testCall("call_1", "read", `{"filename":"a.txt"}`)
			call2 := testCall("call_2", "read", `{"filename":"b.txt"}`)
			call2["index"] = 1
			writeTestCompletion(writer, map[string]any{"tool_calls": []any{call1, call2}}, "tool_calls")
			return
		}
		secondGenMessages = payload.Messages
		writeTestCompletion(writer, map[string]any{"content": "both files read after restart"}, "stop")
	}))
	defer server.Close()

	workDir := t.TempDir()
	a := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: server.URL, APIKey: "dummy", Model: "model", Models: []string{"model"}},
			},
		}),
	)
	hooks := a.SandboxRestartHooks("sandbox-restart-1", "Go Dev")
	mounts := []executor.MountSpec{{Path: workDir}, {Path: workDir + "/ro.cfg", ReadOnly: true}}
	sandbox := newTestSandboxExecutor(workDir, "sandbox-1", "Go Dev", "image", "golang:1.26", mounts)
	callCount := 0
	sandbox.onExec = func(ctx context.Context, name, input string) (tool.ToolExecutionResult, error) {
		callCount++
		if callCount == 1 {
			hooks.OnRestarting("Sandbox container ended; restarting Go Dev...")
			hooks.OnRestarted("WARN: layer cached", sandbox.Identity())
		}
		return tool.ToolExecutionResult{Status: "success", Raw: "file-content"}, nil
	}

	a.InitializeHistory()
	if err := a.RestoreExecutor(sandbox); err != nil {
		t.Fatalf("RestoreExecutor: %v", err)
	}
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	for len(events) > 0 {
		<-events
	}

	outcome := a.runner.RunTurnWithOutcome(&Request{Kind: RequestKindUser, Content: "read both files", TurnID: "turn-restart"})
	if outcome.Status != "success" {
		t.Fatalf("RunTurnWithOutcome failed: %+v", outcome)
	}

	var statusStates []SandboxStatusState
	for len(events) > 0 {
		ev := <-events
		if ev.Kind == EventKindSandboxStatus && ev.SandboxStatus != nil {
			statusStates = append(statusStates, ev.SandboxStatus.State)
		}
	}
	if len(statusStates) != 2 || statusStates[0] != SandboxStateRunning || statusStates[1] != SandboxStateSucceeded {
		t.Fatalf("sandbox status events = %+v, want [running succeeded]", statusStates)
	}

	// Verify strict message ordering before the 2nd LLM call:
	// [System(prompt), Human, AI(call_1, call_2), Tool(call_1), Tool(call_2), System(sandbox restarted...)]
	if len(secondGenMessages) != 6 {
		t.Fatalf("2nd LLM call saw %d messages, want 6: %+v", len(secondGenMessages), secondGenMessages)
	}
	wantRoles := []string{"system", "user", "assistant", "tool", "tool", "system"}
	for idx, wantRole := range wantRoles {
		if secondGenMessages[idx].Role != wantRole {
			t.Fatalf("2nd LLM call message[%d].Role = %q, want %q (%+v)", idx, secondGenMessages[idx].Role, wantRole, secondGenMessages)
		}
	}
	if secondGenMessages[3].ToolCallID != "call_1" || secondGenMessages[4].ToolCallID != "call_2" {
		t.Fatalf("tool call IDs out of order: %q, %q", secondGenMessages[3].ToolCallID, secondGenMessages[4].ToolCallID)
	}
	if !strings.Contains(strings.ToLower(secondGenMessages[5].Content), "restarted") {
		t.Fatalf("restart system notice = %q, want restarted message", secondGenMessages[5].Content)
	}

	// Also verify a.sess.Messages() matches [System, Human, AI, Tool(1), Tool(2), System(restart), AI(final)].
	sessMsgs := a.sess.Messages()
	if len(sessMsgs) != 7 ||
		sessMsgs[0].Role != llms.ChatMessageTypeSystem ||
		sessMsgs[1].Role != llms.ChatMessageTypeHuman ||
		sessMsgs[2].Role != llms.ChatMessageTypeAI ||
		sessMsgs[3].Role != llms.ChatMessageTypeTool ||
		sessMsgs[4].Role != llms.ChatMessageTypeTool ||
		sessMsgs[5].Role != llms.ChatMessageTypeSystem ||
		sessMsgs[6].Role != llms.ChatMessageTypeAI {
		t.Fatalf("unexpected session message sequence: %+v", sessMsgs)
	}
}

func TestLightSandboxSwitchNoticesAvoidDuplicateLabel(t *testing.T) {
	workDir := t.TempDir()
	mountsJSON := encodeMountsJSON([]executor.MountSpec{{Path: workDir}})

	// Profile label already ends with "(Light Sandbox)".
	profileState := ExecutorState{
		ID:         "sb-1",
		Label:      "Go Development (Light Sandbox)",
		Kind:       executor.KindLightSandbox,
		WorkDir:    workDir,
		SourceType: "image",
		Source:     "ghcr.io/org/go-dev:latest",
		MountsJSON: mountsJSON,
	}
	tuiProfileNotice := FormatExecutorSwitchTranscriptNotice(profileState)
	if strings.Count(tuiProfileNotice, "Light Sandbox") != 1 {
		t.Fatalf("FormatExecutorSwitchTranscriptNotice repeated Light Sandbox: %q", tuiProfileNotice)
	}
	if !strings.Contains(tuiProfileNotice, "Go Development (Light Sandbox) (source: ghcr.io/org/go-dev:latest") {
		t.Fatalf("FormatExecutorSwitchTranscriptNotice = %q", tuiProfileNotice)
	}
	sysProfileNotice := executorSwitchNotice(profileState)
	if strings.Count(sysProfileNotice, "Light Sandbox") != 1 {
		t.Fatalf("executorSwitchNotice repeated Light Sandbox: %q", sysProfileNotice)
	}
	if !strings.Contains(sysProfileNotice, "Execution environment switched to Go Development (Light Sandbox) (source: ghcr.io/org/go-dev:latest") {
		t.Fatalf("executorSwitchNotice = %q", sysProfileNotice)
	}

	// Custom label without "(Light Sandbox)" retains the indicator.
	customState := profileState
	customState.Label = "Go Beta"
	tuiCustomNotice := FormatExecutorSwitchTranscriptNotice(customState)
	if !strings.Contains(tuiCustomNotice, "Go Beta (Light Sandbox — source: ghcr.io/org/go-dev:latest") {
		t.Fatalf("FormatExecutorSwitchTranscriptNotice(custom) = %q", tuiCustomNotice)
	}
	sysCustomNotice := executorSwitchNotice(customState)
	if !strings.Contains(sysCustomNotice, "Execution environment switched to Light Sandbox Go Beta (source: ghcr.io/org/go-dev:latest") {
		t.Fatalf("executorSwitchNotice(custom) = %q", sysCustomNotice)
	}
}
