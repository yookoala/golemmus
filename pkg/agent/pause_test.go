package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
)

type pauseMockTool struct {
	name     string
	executed atomic.Int32
	onRun    func(ctx context.Context) (any, error)
}

func (m *pauseMockTool) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        m.name,
			Description: "mock tool for pause tests",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}
func (m *pauseMockTool) Describe(_ context.Context, _ string) string {
	return "mock " + m.name
}
func (m *pauseMockTool) Use(ctx context.Context, _ string) (any, error) {
	m.executed.Add(1)
	if m.onRun != nil {
		return m.onRun(ctx)
	}
	return map[string]any{"ok": true}, nil
}

func pauseTestConfig(baseURL string) *config.Config {
	return &config.Config{
		DefaultProvider: "test",
		Providers: map[string]provider.ProviderConfig{
			"test": {
				Type:    "openai",
				BaseURL: baseURL,
				APIKey:  "test-key",
				Model:   "test-model",
			},
		},
	}
}

func writeSSEText(w http.ResponseWriter, flusher http.Flusher, text string) {
	chunk := map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "test-model",
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": text},
				"finish_reason": nil,
			},
		},
	}
	b, _ := json.Marshal(chunk)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	flusher.Flush()
	done := map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "test-model",
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"},
		},
	}
	b, _ = json.Marshal(done)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func writeSSEToolCall(w http.ResponseWriter, flusher http.Flusher, content, callID, toolName, args string) {
	if content != "" {
		c := map[string]any{
			"id":      "chatcmpl-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "test-model",
			"choices": []map[string]any{
				{"index": 0, "delta": map[string]any{"role": "assistant", "content": content}, "finish_reason": nil},
			},
		}
		b, _ := json.Marshal(c)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	tc := map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "test-model",
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{
							"index": 0,
							"id":    callID,
							"type":  "function",
							"function": map[string]any{
								"name":      toolName,
								"arguments": args,
							},
						},
					},
				},
				"finish_reason": nil,
			},
		},
	}
	b, _ := json.Marshal(tc)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	flusher.Flush()
	done := map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "test-model",
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"},
		},
	}
	b, _ = json.Marshal(done)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func waitForPauseEvent(t *testing.T, events <-chan *Event, want PauseState) PauseStatus {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("events closed waiting for pause state %q", want)
			}
			if ev != nil && ev.Kind == EventKindPause && ev.PauseStatus != nil && ev.PauseStatus.State == want {
				return *ev.PauseStatus
			}
		case <-deadline:
			t.Fatalf("timed out waiting for pause state %q", want)
		}
	}
}

func waitForTurnEndEvent(t *testing.T, events <-chan *Event) *Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("events closed waiting for turn end")
			}
			if ev != nil && ev.Kind == EventKindTurn && ev.End {
				return ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn end")
		}
	}
}

func assertHistoryToolCallInvariant(t *testing.T, history []session.Message) {
	t.Helper()
	for i := 0; i < len(history); i++ {
		msg := history[i]
		if msg.Role != session.RoleAssistant {
			continue
		}
		expectedIDs := make(map[string]bool)
		for _, part := range msg.Parts {
			if tc, ok := part.(session.ToolCallPart); ok {
				expectedIDs[tc.ID] = true
			}
		}
		if len(expectedIDs) == 0 {
			continue
		}
		if i+len(expectedIDs) >= len(history) {
			t.Fatalf("dangling tool_calls at history[%d]: expected %d tool responses, len=%d", i, len(expectedIDs), len(history))
		}
		seen := make(map[string]bool)
		for j := 1; j <= len(expectedIDs); j++ {
			respMsg := history[i+j]
			if respMsg.Role != session.RoleTool {
				t.Fatalf("history[%d] role = %v, want tool response for assistant tool_calls at %d", i+j, respMsg.Role, i)
			}
			for _, part := range respMsg.Parts {
				if tr, ok := part.(session.ToolResultPart); ok {
					seen[tr.ToolCallID] = true
				}
			}
		}
		for id := range expectedIDs {
			if !seen[id] {
				t.Fatalf("missing tool response for call_id %q following history[%d]", id, i)
			}
		}
	}
}

func TestPauseMidStreamParksAtCP2AndResumesOnUnpause(t *testing.T) {
	streamStarted := make(chan struct{})
	releaseStream := make(chan struct{})
	var callNum atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		n := callNum.Add(1)
		if n == 1 {
			close(streamStarted)
			select {
			case <-releaseStream:
			case <-r.Context().Done():
				return
			}
			writeSSEToolCall(w, flusher, "let me check", "call-cp2-1", "mock_tool", `{}`)
			return
		}
		writeSSEText(w, flusher, "all done after resume")
	}))
	defer server.Close()

	mt := &pauseMockTool{name: "mock_tool"}
	reg := tool.NewRegistry(mt)
	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(reg))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "run tool", TurnID: "turn-cp2"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-streamStarted

	// Request pause mid-stream: must NOT deadlock with operationGate and must enter pausing.
	status := a.Pause()
	if status.State != PauseStatePausing {
		t.Fatalf("mid-stream pause state = %q, want %q (blockers=%v)", status.State, PauseStatePausing, status.Blockers)
	}

	// Let stream finish; agent must park at CP2 before executing mock_tool.
	close(releaseStream)
	waitForPauseEvent(t, events, PauseStatePaused)

	if mt.executed.Load() != 0 {
		t.Fatalf("mock_tool executed %d times while paused at CP2, want 0", mt.executed.Load())
	}
	hist, err := a.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	assertHistoryToolCallInvariant(t, hist)

	// Unpause: tool executes and turn completes.
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	endEv := waitForTurnEndEvent(t, events)
	if endEv.Phase != TurnPhaseCompleted {
		t.Fatalf("turn end phase = %q, want completed", endEv.Phase)
	}
	if mt.executed.Load() != 1 {
		t.Fatalf("mock_tool executed %d times after unpause, want 1", mt.executed.Load())
	}
	hist, _ = a.GetHistory()
	assertHistoryToolCallInvariant(t, hist)
}

func TestCancelWhilePausedAtCP2PreservesHistoryInvariant(t *testing.T) {
	streamStarted := make(chan struct{})
	releaseStream := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		close(streamStarted)
		select {
		case <-releaseStream:
		case <-r.Context().Done():
			return
		}
		writeSSEToolCall(w, flusher, "partial explanation", "call-cancel-cp2", "mock_tool", `{}`)
	}))
	defer server.Close()

	mt := &pauseMockTool{name: "mock_tool"}
	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(tool.NewRegistry(mt)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "run tool", TurnID: "turn-cancel-cp2"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-streamStarted
	a.Pause()
	close(releaseStream)
	waitForPauseEvent(t, events, PauseStatePaused)

	// Cancel while paused at CP2.
	a.Terminate()
	endEv := waitForTurnEndEvent(t, events)
	if endEv.Phase != TurnPhaseCanceled {
		t.Fatalf("turn end phase = %q, want canceled", endEv.Phase)
	}
	if mt.executed.Load() != 0 {
		t.Fatalf("mock_tool executed %d times, want 0", mt.executed.Load())
	}
	hist, err := a.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	assertHistoryToolCallInvariant(t, hist)
	// Verify the assistant text content was preserved without unexecuted tool_calls.
	foundText := false
	for _, msg := range hist {
		if msg.Role == session.RoleAssistant {
			for _, p := range msg.Parts {
				if tc, ok := p.(session.TextPart); ok && strings.Contains(tc.Text, "partial explanation") {
					foundText = true
				}
				if _, ok := p.(session.ToolCallPart); ok {
					t.Fatalf("found dangling ToolCall in history after cancel at CP2: %+v", msg)
				}
			}
		}
	}
	if !foundText {
		t.Fatal("expected partial assistant text to be preserved when canceled at CP2")
	}
}

func TestPauseWhileIdleBuffersWakeupsUntilUnpause(t *testing.T) {
	var llmCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEText(w, w.(http.Flusher), "handled wakeup")
	}))
	defer server.Close()

	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	// Pause while idle -> immediately enters paused.
	status := a.Pause()
	if status.State != PauseStatePaused {
		t.Fatalf("idle pause state = %q, want %q", status.State, PauseStatePaused)
	}

	// Send background wakeups while paused: must be buffered, not executed.
	if err := a.Send(&Request{Kind: RequestKindSubagentEvent, Content: "[Subagent s1 completed]"}); err != nil {
		t.Fatalf("send subagent wakeup: %v", err)
	}
	if err := a.Send(&Request{Kind: RequestKindBashEvent, Content: "[Background bash completed]"}); err != nil {
		t.Fatalf("send bash wakeup: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	if llmCalls.Load() != 0 {
		t.Fatalf("LLM called %d times while paused, want 0", llmCalls.Load())
	}

	// Unpause drains both buffered wakeups.
	a.Unpause()
	waitForTurnEndEvent(t, events)
	waitForTurnEndEvent(t, events)
	if llmCalls.Load() != 2 {
		t.Fatalf("LLM called %d times after unpause, want 2", llmCalls.Load())
	}
}

func TestPausePropagatesRecursivelyToActiveSubagent(t *testing.T) {
	childStreamStarted := make(chan struct{})
	releaseChildStream := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		n := reqCount.Add(1)
		switch n {
		case 1:
			// Parent spawns a background subagent.
			writeSSEToolCall(w, flusher, "", "call-spawn-1", "spawn_subagent", `{"prompt":"child task","background":true}`)
		case 2:
			// Child starts streaming a tool call.
			close(childStreamStarted)
			select {
			case <-releaseChildStream:
			case <-r.Context().Done():
				return
			}
			writeSSEToolCall(w, flusher, "", "call-child-tool", "mock_tool", `{}`)
		default:
			writeSSEText(w, flusher, "done")
		}
	}))
	defer server.Close()

	mt := &pauseMockTool{name: "mock_tool"}
	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(tool.NewRegistry(mt)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "spawn child", TurnID: "turn-subagent-pause"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-childStreamStarted
	// Wait for parent's spawn turn to finish so parent itself is idle while child is streaming.
	waitForTurnEndEvent(t, events)

	// Parent pauses: must stay in pausing because active child is still streaming.
	status := a.Pause()
	if status.State != PauseStatePausing {
		t.Fatalf("parent pause state with active child = %q, want %q (blockers=%v)", status.State, PauseStatePausing, status.Blockers)
	}

	// Let child stream finish -> child parks at CP2 -> parent transitions to paused.
	close(releaseChildStream)
	waitForPauseEvent(t, events, PauseStatePaused)
	if mt.executed.Load() != 0 {
		t.Fatalf("child tool executed %d times while paused, want 0", mt.executed.Load())
	}

	// Unpause resumes child, child executes tool & completes, parent receives buffered wakeup.
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	waitForTurnEndEvent(t, events)
	if mt.executed.Load() != 1 {
		t.Fatalf("child tool executed %d times after unpause, want 1", mt.executed.Load())
	}
}

func TestPauseWithForegroundSubagentSettlesToPausedAndResumes(t *testing.T) {
	childStreamStarted := make(chan struct{})
	releaseChildStream := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		n := reqCount.Add(1)
		switch n {
		case 1:
			// Parent spawns a FOREGROUND subagent.
			writeSSEToolCall(w, flusher, "", "call-fg-spawn-1", "spawn_subagent", `{"prompt":"fg child task","background":false}`)
		case 2:
			// Foreground child starts streaming a tool call.
			close(childStreamStarted)
			select {
			case <-releaseChildStream:
			case <-r.Context().Done():
				return
			}
			writeSSEToolCall(w, flusher, "", "call-fg-child-tool", "mock_tool", `{}`)
		case 3:
			// Child finishes after mock_tool.
			writeSSEText(w, flusher, "child done")
		default:
			// Parent finishes after foreground subagent returns.
			writeSSEText(w, flusher, "parent done")
		}
	}))
	defer server.Close()

	mt := &pauseMockTool{name: "mock_tool"}
	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(tool.NewRegistry(mt)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "run foreground child", TurnID: "turn-fg-subagent"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-childStreamStarted

	// Parent pauses while blocked inside foreground Spawn() waiting on child.
	status := a.Pause()
	if status.State != PauseStatePausing {
		t.Fatalf("pause state = %q, want pausing (blockers=%v)", status.State, status.Blockers)
	}

	// Child finishes stream and parks at CP2 -> parent MUST settle to paused (no livelock).
	close(releaseChildStream)
	waitForPauseEvent(t, events, PauseStatePaused)
	if mt.executed.Load() != 0 {
		t.Fatalf("child tool executed %d times while paused, want 0", mt.executed.Load())
	}

	// Unpause -> child executes tool & completes, parent completes turn.
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	endEv := waitForTurnEndEvent(t, events)
	if endEv.Phase != TurnPhaseCompleted {
		t.Fatalf("parent turn phase = %q, want completed", endEv.Phase)
	}
	if mt.executed.Load() != 1 {
		t.Fatalf("child tool executed %d times after unpause, want 1", mt.executed.Load())
	}
}

func TestSubagentSpawnedWhileParentPausingInheritsPause(t *testing.T) {
	var llmCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEText(w, w.(http.Flusher), "child resumed")
	}))
	defer server.Close()

	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	// Pause parent first, then spawn a child directly (simulating a Spawn racing with Pause).
	if st := a.Pause(); st.State != PauseStatePaused {
		t.Fatalf("parent pause state = %q, want paused", st.State)
	}
	if _, err := a.subagents.Spawn(context.Background(), SpawnSubagentParams{
		Prompt:     "spawned while paused",
		Background: true,
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	if llmCalls.Load() != 0 {
		t.Fatalf("child made %d LLM calls while parent paused, want 0", llmCalls.Load())
	}

	// Unpause lets child proceed and complete, plus drains parent wakeup.
	a.Unpause()
	waitForTurnEndEvent(t, events)
	if llmCalls.Load() < 1 {
		t.Fatalf("expected child LLM call after unpause, got %d", llmCalls.Load())
	}
}

func TestSubagentWatchdogDoesNotFalseTriggerAfterPauseSleep(t *testing.T) {
	childStreamStarted := make(chan struct{})
	releaseChildStream := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		n := reqCount.Add(1)
		switch n {
		case 1:
			writeSSEToolCall(w, flusher, "", "call-wd-spawn", "spawn_subagent", `{"prompt":"sleepy child","background":true}`)
		case 2:
			close(childStreamStarted)
			select {
			case <-releaseChildStream:
			case <-r.Context().Done():
				return
			}
			writeSSEToolCall(w, flusher, "", "call-wd-tool", "mock_tool", `{}`)
		default:
			writeSSEText(w, flusher, "survived sleep")
		}
	}))
	defer server.Close()

	mt := &pauseMockTool{name: "mock_tool"}
	a := NewAgent(
		WithAppConfig(pauseTestConfig(server.URL)),
		WithTools(tool.NewRegistry(mt)),
		WithSubagentWatchdogOptions(SubagentWatchdogOptions{
			StallWarningAfter:   50 * time.Millisecond,
			StallTerminateAfter: 100 * time.Millisecond,
		}),
	)
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "spawn sleepy child", TurnID: "turn-wd"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-childStreamStarted
	waitForTurnEndEvent(t, events)

	a.Pause()
	close(releaseChildStream)
	waitForPauseEvent(t, events, PauseStatePaused)

	// Sleep longer than both StallWarningAfter (50ms) and StallTerminateAfter (100ms).
	time.Sleep(200 * time.Millisecond)

	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	endEv := waitForTurnEndEvent(t, events)
	if endEv.Phase != TurnPhaseCompleted {
		t.Fatalf("turn phase after wake = %q, want completed", endEv.Phase)
	}
	if mt.executed.Load() != 1 {
		t.Fatalf("child tool executed %d times after wake, want 1 (watchdog may have falsely killed child)", mt.executed.Load())
	}
}

func TestCustomPauseAwareToolUsesContextPauseScope(t *testing.T) {
	toolStarted := make(chan struct{})
	allowCheckpoint := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		if reqCount.Add(1) == 1 {
			writeSSEToolCall(w, flusher, "", "call-custom-1", "custom_indexer", `{}`)
			return
		}
		writeSSEText(w, flusher, "indexing complete")
	}))
	defer server.Close()

	var resumed atomic.Bool
	customTool := &pauseMockTool{
		name: "custom_indexer",
		onRun: func(ctx context.Context) (any, error) {
			scope := tool.PauseScopeFrom(ctx)
			if scope == nil {
				return nil, fmt.Errorf("missing PauseScope in tool context")
			}
			p := scope.Join("custom_indexer")
			defer p.Leave()
			leaveWait := scope.EnterWait()
			defer leaveWait()

			p.SetDraining("flushing shard")
			close(toolStarted)

			// Wait for pause signal via scope.PauseCh().
			select {
			case <-scope.PauseCh():
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			// Simulate finishing current atomic unit before reaching checkpoint.
			<-allowCheckpoint
			p.SetPaused()
			if err := scope.WaitIfPaused(ctx); err != nil {
				return nil, err
			}
			p.SetActive()
			resumed.Store(true)
			return map[string]any{"indexed": true}, nil
		},
	}

	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(tool.NewRegistry(customTool)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "index workspace", TurnID: "turn-custom-tool"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-toolStarted

	// Pause while custom tool is draining -> agent reports custom tool's granular blocker.
	status := a.Pause()
	if status.State != PauseStatePausing {
		t.Fatalf("pause state = %q, want pausing (blockers=%v)", status.State, status.Blockers)
	}
	foundBlocker := false
	for _, b := range status.Blockers {
		if strings.Contains(b, "custom_indexer: flushing shard") {
			foundBlocker = true
			break
		}
	}
	if !foundBlocker {
		t.Fatalf("blockers = %v, want entry containing 'custom_indexer: flushing shard'", status.Blockers)
	}

	// Let custom tool reach its safe checkpoint -> agent transitions to paused.
	close(allowCheckpoint)
	waitForPauseEvent(t, events, PauseStatePaused)
	if resumed.Load() {
		t.Fatal("custom tool resumed before Unpause()")
	}

	// Unpause -> custom tool finishes and turn completes.
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	endEv := waitForTurnEndEvent(t, events)
	if endEv.Phase != TurnPhaseCompleted {
		t.Fatalf("turn phase = %q, want completed", endEv.Phase)
	}
	if !resumed.Load() {
		t.Fatal("expected custom tool to resume and complete after Unpause()")
	}
}

func TestPauseWithDepth2NestedForegroundSubagentsSettlesAndResumes(t *testing.T) {
	depth2StreamStarted := make(chan struct{})
	releaseDepth2Stream := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		switch reqCount.Add(1) {
		case 1:
			// Root spawns depth-1 foreground subagent.
			writeSSEToolCall(w, flusher, "", "call-d1-spawn", "spawn_subagent", `{"prompt":"depth-1 task","background":false}`)
		case 2:
			// Depth-1 spawns depth-2 foreground subagent.
			writeSSEToolCall(w, flusher, "", "call-d2-spawn", "spawn_subagent", `{"prompt":"depth-2 task","background":false}`)
		case 3:
			// Depth-2 starts streaming a tool call.
			close(depth2StreamStarted)
			select {
			case <-releaseDepth2Stream:
			case <-r.Context().Done():
				return
			}
			writeSSEToolCall(w, flusher, "", "call-d2-tool", "mock_tool", `{}`)
		default:
			writeSSEText(w, flusher, "nested done")
		}
	}))
	defer server.Close()

	mt := &pauseMockTool{name: "mock_tool"}
	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(tool.NewRegistry(mt)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "run depth-2 nested", TurnID: "turn-depth2"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	<-depth2StreamStarted

	// Root pauses while root -> depth-1 -> depth-2 are all in foreground waits.
	if st := a.Pause(); st.State != PauseStatePausing {
		t.Fatalf("pause state = %q, want pausing (blockers=%v)", st.State, st.Blockers)
	}

	// Depth-2 finishes stream and parks at CP2 -> both depth-1 (InWait) and depth-2 (CP2)
	// report paused -> root settles cleanly into PauseStatePaused.
	close(releaseDepth2Stream)
	waitForPauseEvent(t, events, PauseStatePaused)
	if mt.executed.Load() != 0 {
		t.Fatalf("depth-2 tool executed %d times while paused, want 0", mt.executed.Load())
	}

	// Unpause -> depth-2 executes tool, unwinds depth-1 and root cleanly.
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	endEv := waitForTurnEndEvent(t, events)
	if endEv.Phase != TurnPhaseCompleted {
		t.Fatalf("root turn phase = %q, want completed", endEv.Phase)
	}
	if mt.executed.Load() != 1 {
		t.Fatalf("depth-2 tool executed %d times after unpause, want 1", mt.executed.Load())
	}
}

func TestBackgroundSubagentEnterWaitDoesNotMarkStreamingRootPaused(t *testing.T) {
	bgToolWaiting := make(chan struct{})
	rootStreamStarted := make(chan struct{})
	releaseRootStream := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		switch reqCount.Add(1) {
		case 1:
			// Root spawns a background subagent.
			writeSSEToolCall(w, flusher, "", "call-bg-spawn", "spawn_subagent", `{"prompt":"bg task","background":true}`)
		case 2:
			// Background child calls pause-aware tool that calls EnterWait() and pauses.
			writeSSEToolCall(w, flusher, "", "call-bg-tool", "bg_wait_tool", `{}`)
		case 3:
			// Root's second turn is actively streaming when /pause is issued.
			close(rootStreamStarted)
			select {
			case <-releaseRootStream:
			case <-r.Context().Done():
				return
			}
			writeSSEText(w, flusher, "root stream done")
		default:
			writeSSEText(w, flusher, "done")
		}
	}))
	defer server.Close()

	bgTool := &pauseMockTool{
		name: "bg_wait_tool",
		onRun: func(ctx context.Context) (any, error) {
			scope := tool.PauseScopeFrom(ctx)
			p := scope.Join("bg_wait_tool")
			defer p.Leave()
			leaveWait := scope.EnterWait()
			defer leaveWait()
			p.SetPaused()
			close(bgToolWaiting)
			select {
			case <-scope.PauseCh():
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if err := scope.WaitIfPaused(ctx); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		},
	}

	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)), WithTools(tool.NewRegistry(bgTool)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	// Turn 1: spawn background subagent and wait for turn 1 to finish and bgTool to enter EnterWait().
	if err := a.Send(&Request{Content: "spawn bg", TurnID: "turn-bg-spawn"}); err != nil {
		t.Fatalf("send turn 1: %v", err)
	}
	waitForTurnEndEvent(t, events)
	<-bgToolWaiting

	// Turn 2: root starts streaming.
	if err := a.Send(&Request{Content: "root streaming turn", TurnID: "turn-root-stream"}); err != nil {
		t.Fatalf("send turn 2: %v", err)
	}
	<-rootStreamStarted

	// Root calls Pause() while streaming AND background child is in EnterWait().
	// Root MUST remain Pausing (NOT Paused!) because root's own stream is still active.
	st := a.Pause()
	if st.State != PauseStatePausing {
		t.Fatalf("root pause state while streaming = %q, want pausing (bg child EnterWait leaked into root!)", st.State)
	}

	// Once root stream finishes, root settles cleanly into Paused.
	close(releaseRootStream)
	waitForPauseEvent(t, events, PauseStatePaused)

	// Unpause cleans up everything.
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
}

func TestPausedChildSubagentDrainsBufferedWakeupOnRootUnpause(t *testing.T) {
	childWaiting := make(chan struct{})
	var childWakeupHandled atomic.Bool
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"test-model"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		switch reqCount.Add(1) {
		case 1:
			writeSSEToolCall(w, flusher, "", "call-child-spawn", "spawn_subagent", `{"prompt":"child","background":true}`)
		case 2:
			writeSSEToolCall(w, flusher, "", "call-grandchild-spawn", "spawn_subagent", `{"prompt":"grandchild","background":true}`)
		case 3:
			// Grandchild runs and finishes quickly after we signal.
			<-childWaiting
			writeSSEText(w, flusher, "grandchild finished")
		default:
			childWakeupHandled.Store(true)
			writeSSEText(w, flusher, "handled child wakeup")
		}
	}))
	defer server.Close()

	a := NewAgent(WithAppConfig(pauseTestConfig(server.URL)))
	go a.Run()
	defer a.Exit()

	events, cancel := a.Subscribe()
	defer cancel()

	if err := a.Send(&Request{Content: "spawn tree", TurnID: "turn-child-wakeup"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitForTurnEndEvent(t, events)

	// Wait until grandchild is registered, then pause root so child is paused while waiting on grandchild.
	deadline := time.Now().Add(3 * time.Second)
	for reqCount.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	a.Pause()
	// Let grandchild finish while root & child are paused -> its completion wakeup is buffered on child.
	close(childWaiting)
	waitForPauseEvent(t, events, PauseStatePaused)
	time.Sleep(50 * time.Millisecond)
	if childWakeupHandled.Load() {
		t.Fatal("child handled buffered wakeup before root Unpause()")
	}

	// Root Unpause() must drain child's buffered wakeup via PauseScope.Subscribe!
	a.Unpause()
	waitForPauseEvent(t, events, PauseStateActive)
	deadline = time.Now().Add(5 * time.Second)
	for !childWakeupHandled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !childWakeupHandled.Load() {
		t.Fatal("paused child subagent did not drain buffered wakeup on root Unpause()")
	}
}
