package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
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

	// Verify system notice was enqueued into session history.
	history, err := a.GetHistory()
	if err != nil {
		t.Fatalf("GetHistory() error = %v", err)
	}
	foundNotice := false
	for _, msg := range history {
		if msg.Role != llms.ChatMessageTypeSystem {
			continue
		}
		for _, part := range msg.Parts {
			if tc, ok := part.(llms.TextContent); ok && strings.Contains(tc.Text, bgResp.JobID) && strings.Contains(tc.Text, "succeeded") {
				foundNotice = true
			}
		}
	}
	if !foundNotice {
		t.Fatalf("expected system completion notice for background job %s in history", bgResp.JobID)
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
