package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
)

func TestBashManager_ForegroundBackgroundDetachInspectTerminate(t *testing.T) {
	a := NewAgent()
	a.InitializeHistory()
	a.tools.SetExecutor(executor.NewLocalExecutor(t.TempDir()))
	defer a.Exit()

	events, unsub := a.Subscribe()
	defer unsub()

	ctx := context.Background()

	// 1. Foreground bash via managed tool: returns clean stdout/stderr JSON and attaches chunks via meta.
	meta := &toolOutcomeMeta{}
	fgCtx := WithToolOutcomeMeta(WithToolCallID(ctx, "call-fg-1"), meta)
	resJSON, err := a.tools.UseWithDiagnostics(fgCtx, "bash", `{"command":"printf 'out1\\n'; printf 'err1\\n' >&2","description":"Print out and err"}`)
	if err != nil {
		t.Fatalf("foreground bash failed: %v", err)
	}
	if strings.Contains(resJSON, "output_chunks") {
		t.Fatalf("LLM response JSON must not contain output_chunks: %s", resJSON)
	}
	var fgResp struct {
		Status string `json:"status"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal([]byte(resJSON), &fgResp); err != nil {
		t.Fatalf("decode fg response: %v", err)
	}
	if fgResp.Status != "success" || fgResp.Stdout != "out1\n" || fgResp.Stderr != "err1\n" {
		t.Fatalf("unexpected fg response: %+v", fgResp)
	}
	if meta.BashJobID == "" || meta.BashState != "succeeded" || meta.BashExitCode == nil || *meta.BashExitCode != 0 {
		t.Fatalf("unexpected fg meta: %+v", meta)
	}
	if len(meta.OutputChunks) < 2 {
		t.Fatalf("expected >= 2 output chunks in meta, got %d", len(meta.OutputChunks))
	}

	// 2. Background bash (background: true): returns immediately, finishes later, enqueues system notice.
	bgCtx := WithToolCallID(ctx, "call-bg-1")
	bgJSON, err := a.tools.UseWithDiagnostics(bgCtx, "bash", `{"command":"printf 'bg-out\\n'; sleep 0.15; printf 'bg-err\\n' >&2","description":"Background task","background":true}`)
	if err != nil {
		t.Fatalf("background bash failed: %v", err)
	}
	var bgResp struct {
		Status     string `json:"status"`
		JobID      string `json:"job_id"`
		State      string `json:"state"`
		Background bool   `json:"background"`
	}
	if err := json.Unmarshal([]byte(bgJSON), &bgResp); err != nil {
		t.Fatalf("decode bg response: %v", err)
	}
	if bgResp.Status != "success" || !bgResp.Background || bgResp.JobID == "" {
		t.Fatalf("unexpected bg response: %+v", bgResp)
	}

	// Wait for terminal EventKindBash for bgResp.JobID.
	deadline := time.After(3 * time.Second)
	gotTerminal := false
	for !gotTerminal {
		select {
		case ev := <-events:
			if ev != nil && ev.Kind == EventKindBash && ev.Bash != nil && ev.Bash.JobID == bgResp.JobID && ev.Bash.State == "succeeded" {
				gotTerminal = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for background bash %s completion event", bgResp.JobID)
		}
	}

	// Verify completion wake-up RequestKindBashEvent is sent to the agent.
	select {
	case req := <-a.chRequests:
		if req == nil || req.Kind != RequestKindBashEvent || !strings.Contains(req.Content, bgResp.JobID) || !strings.Contains(req.Content, "succeeded") {
			t.Fatalf("unexpected wake request: %+v", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected RequestKindBashEvent wake-up for background job %s", bgResp.JobID)
	}

	// 3. inspect_bash tool (mixed, stdout, stderr).
	inspectOut, err := a.tools.UseWithDiagnostics(ctx, "inspect_bash", `{"job_id":"`+bgResp.JobID+`","stream":"stdout"}`)
	if err != nil {
		t.Fatalf("inspect_bash stdout failed: %v", err)
	}
	if !strings.Contains(inspectOut, "bg-out") || strings.Contains(inspectOut, "bg-err") {
		t.Fatalf("inspect_bash stdout unexpected: %s", inspectOut)
	}
	inspectErr, err := a.tools.UseWithDiagnostics(ctx, "inspect_bash", `{"job_id":"`+bgResp.JobID+`","stream":"stderr"}`)
	if err != nil {
		t.Fatalf("inspect_bash stderr failed: %v", err)
	}
	if !strings.Contains(inspectErr, "bg-err") || strings.Contains(inspectErr, "bg-out") {
		t.Fatalf("inspect_bash stderr unexpected: %s", inspectErr)
	}

	// 4. Foreground -> Background detach via BackgroundBash(), then terminate_bash.
	detachDone := make(chan string, 1)
	detachErr := make(chan error, 1)
	go func() {
		out, err := a.tools.UseWithDiagnostics(WithToolCallID(ctx, "call-detach-1"), "bash", `{"command":"printf 'ready\\n'; sleep 30","description":"Detachable sleep"}`)
		detachDone <- out
		detachErr <- err
	}()

	// Wait until job is registered and running.
	var detachJobID string
	waitDetach := time.After(3 * time.Second)
	for detachJobID == "" {
		select {
		case ev := <-events:
			if ev != nil && ev.Kind == EventKindBash && ev.Bash != nil && ev.Bash.CallID == "call-detach-1" {
				detachJobID = ev.Bash.JobID
			}
		case <-waitDetach:
			t.Fatal("timed out waiting for foreground bash start event")
		}
	}

	if !a.BackgroundBash() {
		t.Fatal("expected BackgroundBash() to return true")
	}

	select {
	case err := <-detachErr:
		if err != nil {
			t.Fatalf("detached foreground bash returned error: %v", err)
		}
		out := <-detachDone
		if !strings.Contains(out, `"background":true`) || !strings.Contains(out, detachJobID) {
			t.Fatalf("detached response unexpected: %s", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for foreground bash to detach")
	}

	// Now terminate the detached background job via terminate_bash tool.
	termOut, err := a.tools.UseWithDiagnostics(ctx, "terminate_bash", `{"job_id":"`+detachJobID+`","reason":"test cleanup"}`)
	if err != nil {
		t.Fatalf("terminate_bash failed: %v", err)
	}
	if !strings.Contains(termOut, "terminated") {
		t.Fatalf("terminate_bash output unexpected: %s", termOut)
	}
	snap, ok := a.BashJobs().Inspect(detachJobID)
	if !ok {
		t.Fatalf("Inspect(%s) not found", detachJobID)
	}
	if snap.State != "terminated" {
		// Wait briefly for watcher to observe terminal state.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snap, _ = a.BashJobs().Inspect(detachJobID)
			if snap.State == "terminated" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if snap.State != "terminated" {
		t.Fatalf("detached job state = %q, want terminated", snap.State)
	}
}

func TestBashLifecycle_BackgroundPauseAndWake(t *testing.T) {
	var initialTurnCalls atomic.Int32
	wakeSeen := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		if latestUser == "Start background bash" {
			if initialTurnCalls.Add(1) == 1 {
				writeTestCompletion(writer, map[string]any{
					"tool_calls": []any{testCall("bg-call-1", "bash", `{"command":"sleep 0.2; printf 'hello-from-bg\\n'","description":"Short bg job","background":true}`)},
				}, "tool_calls")
				return
			}
			t.Errorf("unexpected extra LLM call before background bash completed")
			writeTestCompletion(writer, map[string]any{"content": "premature"}, "stop")
			return
		}
		if strings.HasPrefix(latestUser, "[Background bash job ") {
			select {
			case wakeSeen <- latestUser:
			default:
			}
			writeTestCompletion(writer, map[string]any{"content": "acknowledged background bash completion"}, "stop")
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "ok"}, "stop")
	}))
	defer server.Close()

	database, err := db.InitDB(filepath.Join(t.TempDir(), "bash-wake.db"))
	if err != nil {
		t.Fatal(err)
	}
	root, cancel := newSubagentTestAgent(t, server.URL, t.TempDir(), database, nil)
	defer cancel()
	root.spec.SetAgentProfile("default", "", nil)
	root.tools.SetExecutor(executor.NewLocalExecutor(t.TempDir()))
	defer root.Exit()

	events, unsub := root.Subscribe()
	defer unsub()
	go root.Run()

	if err := root.Send(&Request{Content: "Start background bash", TurnID: "turn-bg-1"}); err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	// Wait for initial turn to pause/end.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev != nil && ev.TurnID == "turn-bg-1" && ev.End {
				goto InitialTurnEnded
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial background bash turn to pause")
		}
	}
InitialTurnEnded:
	if got := initialTurnCalls.Load(); got != 1 {
		t.Fatalf("initialTurnCalls = %d, want 1 (no premature follow-up)", got)
	}

	// Wait for completion wake-up turn.
	select {
	case wakeContent := <-wakeSeen:
		if !strings.Contains(wakeContent, "hello-from-bg") || !strings.Contains(wakeContent, "succeeded") {
			t.Fatalf("unexpected wake content: %q", wakeContent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RequestKindBashEvent wake turn")
	}

	// Wait for wake turn to finish and verify synthetic waiting message is in history.
	waitWakeEnd := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev != nil && ev.TurnID != "turn-bg-1" && ev.End && ev.Kind == EventKindTurn {
				goto WakeEnded
			}
		case <-waitWakeEnd:
			t.Fatal("timed out waiting for wake turn to finish")
		}
	}
WakeEnded:
	history, err := root.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory() error = %v", err)
	}
	foundWait := false
	for _, msg := range history {
		if msg.Role != session.RoleAssistant {
			continue
		}
		for _, part := range msg.Parts {
			if tc, ok := part.(session.TextPart); ok && tc.Text == "[Background bash command running; waiting for completion notification.]" {
				foundWait = true
			}
		}
	}
	if !foundWait {
		t.Fatal("expected synthetic waiting AI message for background bash in history")
	}
}

func TestBashLifecycle_CtrlBDetachPauseAndWake(t *testing.T) {
	var initialTurnCalls atomic.Int32
	wakeSeen := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		if latestUser == "Start detachable bash" {
			if initialTurnCalls.Add(1) == 1 {
				writeTestCompletion(writer, map[string]any{
					"tool_calls": []any{testCall("fg-detach-1", "bash", `{"command":"printf 'started\\n'; sleep 0.35; printf 'finished-after-detach\\n'","description":"Detachable job"}`)},
				}, "tool_calls")
				return
			}
			t.Errorf("unexpected extra LLM call after Ctrl+B detach")
			writeTestCompletion(writer, map[string]any{"content": "premature"}, "stop")
			return
		}
		if strings.HasPrefix(latestUser, "[Background bash job ") {
			select {
			case wakeSeen <- latestUser:
			default:
			}
			writeTestCompletion(writer, map[string]any{"content": "detached job finished"}, "stop")
			return
		}
		writeTestCompletion(writer, map[string]any{"content": "ok"}, "stop")
	}))
	defer server.Close()

	database, err := db.InitDB(filepath.Join(t.TempDir(), "bash-detach.db"))
	if err != nil {
		t.Fatal(err)
	}
	root, cancel := newSubagentTestAgent(t, server.URL, t.TempDir(), database, nil)
	defer cancel()
	root.spec.SetAgentProfile("default", "", nil)
	root.tools.SetExecutor(executor.NewLocalExecutor(t.TempDir()))
	defer root.Exit()

	events, unsub := root.Subscribe()
	defer unsub()
	go root.Run()

	if err := root.Send(&Request{Content: "Start detachable bash", TurnID: "turn-detach-1"}); err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	// Wait for bash job to start, then detach via BackgroundBash().
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev != nil && ev.Kind == EventKindBash && ev.Bash != nil && ev.Bash.CallID == "fg-detach-1" && ev.Bash.State == "running" {
				if !root.BackgroundBash() {
					t.Fatal("expected BackgroundBash() to return true")
				}
				goto Detached
			}
		case <-deadline:
			t.Fatal("timed out waiting for foreground bash to start")
		}
	}
Detached:
	// Wait for turn to pause.
	deadline = time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev != nil && ev.TurnID == "turn-detach-1" && ev.End {
				goto DetachTurnEnded
			}
		case <-deadline:
			t.Fatal("timed out waiting for detached turn to pause")
		}
	}
DetachTurnEnded:
	if got := initialTurnCalls.Load(); got != 1 {
		t.Fatalf("initialTurnCalls = %d, want 1", got)
	}

	// Wait for completion wake-up turn.
	select {
	case wakeContent := <-wakeSeen:
		if !strings.Contains(wakeContent, "finished-after-detach") {
			t.Fatalf("unexpected wake content: %q", wakeContent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for detached bash wake turn")
	}
}

func TestBashLifecycle_MixedBackgroundAndForegroundBatches(t *testing.T) {
	var mixedCalls atomic.Int32
	var fgCalls atomic.Int32
	var bgBothCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload subagentTestChatRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		switch latestUser {
		case "run foreground bash":
			if fgCalls.Add(1) == 1 {
				writeTestCompletion(writer, map[string]any{
					"tool_calls": []any{testCall("fg-only-1", "bash", `{"command":"printf 'sync-ok'"}`)},
				}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "fg done"}, "stop")
		case "run mixed bg and fg":
			if mixedCalls.Add(1) == 1 {
				fgCall := testCall("mix-fg", "bash", `{"command":"printf 'fg-part'"}`)
				fgCall["index"] = 1
				writeTestCompletion(writer, map[string]any{
					"tool_calls": []any{
						testCall("mix-bg", "bash", `{"command":"sleep 0.3","background":true}`),
						fgCall,
					},
				}, "tool_calls")
				return
			}
			writeTestCompletion(writer, map[string]any{"content": "mixed continued"}, "stop")
		case "run bg bash and bg subagent":
			if bgBothCalls.Add(1) == 1 {
				subCall := testCall("both-sub", "spawn_subagent", `{"prompt":"QUICK_CHILD","background":true}`)
				subCall["index"] = 1
				writeTestCompletion(writer, map[string]any{
					"tool_calls": []any{
						testCall("both-bash", "bash", `{"command":"sleep 0.25","background":true}`),
						subCall,
					},
				}, "tool_calls")
				return
			}
			t.Errorf("unexpected extra LLM call when both bash and subagent were backgrounded")
			writeTestCompletion(writer, map[string]any{"content": "premature"}, "stop")
		case "QUICK_CHILD":
			writeTestCompletion(writer, map[string]any{"content": "child ok"}, "stop")
		default:
			writeTestCompletion(writer, map[string]any{"content": "ack"}, "stop")
		}
	}))
	defer server.Close()

	database, err := db.InitDB(filepath.Join(t.TempDir(), "bash-mixed.db"))
	if err != nil {
		t.Fatal(err)
	}
	root, cancel := newSubagentTestAgent(t, server.URL, t.TempDir(), database, nil)
	defer cancel()
	root.spec.SetAgentProfile("default", "", nil)
	root.tools.SetExecutor(executor.NewLocalExecutor(t.TempDir()))
	defer root.Exit()

	events, unsub := root.Subscribe()
	defer unsub()
	go root.Run()

	waitTurnEnd := func(turnID string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-events:
				if ev != nil && ev.TurnID == turnID && ev.End {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn %s to end", turnID)
			}
		}
	}

	// 1. Foreground bash continues normally (2 LLM calls).
	_ = root.Send(&Request{Content: "run foreground bash", TurnID: "turn-fg"})
	waitTurnEnd("turn-fg")
	if fgCalls.Load() != 2 {
		t.Fatalf("fgCalls = %d, want 2", fgCalls.Load())
	}

	// 2. Mixed bg + fg batch continues normally (2 LLM calls).
	_ = root.Send(&Request{Content: "run mixed bg and fg", TurnID: "turn-mix"})
	waitTurnEnd("turn-mix")
	if mixedCalls.Load() != 2 {
		t.Fatalf("mixedCalls = %d, want 2", mixedCalls.Load())
	}

	// 3. Mixed bg bash + bg subagent pauses cleanly (1 LLM call) with "[Background tasks running; waiting for completion notification.]".
	_ = root.Send(&Request{Content: "run bg bash and bg subagent", TurnID: "turn-both"})
	waitTurnEnd("turn-both")
	if bgBothCalls.Load() != 1 {
		t.Fatalf("bgBothCalls = %d, want 1", bgBothCalls.Load())
	}
	history, err := root.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory() error = %v", err)
	}
	foundCombined := false
	for _, msg := range history {
		if msg.Role != session.RoleAssistant {
			continue
		}
		for _, part := range msg.Parts {
			if tc, ok := part.(session.TextPart); ok && tc.Text == "[Background tasks running; waiting for completion notification.]" {
				foundCombined = true
			}
		}
	}
	if !foundCombined {
		t.Fatal("expected combined '[Background tasks running; waiting for completion notification.]' message in history")
	}
}
