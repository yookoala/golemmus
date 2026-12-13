package executor

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestLocalExecutorPreservesDisplayData(t *testing.T) {
	dir := t.TempDir()
	exec := NewLocalExecutor(dir)
	defer exec.Close()

	res, err := exec.ExecuteWorkspaceTool(context.Background(), "write_file", `{"filename":"hello.txt","content":"a\nb\n"}`)
	if err != nil {
		t.Fatalf("write_file failed: %v", err)
	}
	if res.Display == nil || res.Display.Diff == nil || res.Display.Diff.Operation != "create" || res.Display.Diff.LinesAdded != 2 {
		t.Fatalf("expected create diff display from LocalExecutor, got %+v", res.Display)
	}

	readRes, err := exec.ExecuteWorkspaceTool(context.Background(), "read", `{"filename":"hello.txt"}`)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if readRes.Raw != "a\nb\n" {
		t.Fatalf("unexpected raw read output: %q", readRes.Raw)
	}
	if readRes.Display == nil || readRes.Display.File == nil || readRes.Display.File.TotalLines != 2 {
		t.Fatalf("expected file display from LocalExecutor, got %+v", readRes.Display)
	}

	// Verify ToolResult JSON round-trip preserves Display (used by RemoteExecutor & LightSandboxExecutor).
	wireResult := ToolResult(res)
	encoded, err := json.Marshal(wireResult)
	if err != nil {
		t.Fatalf("marshal ToolResult: %v", err)
	}
	var decoded ToolResult
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal ToolResult: %v", err)
	}
	if decoded.Display == nil || decoded.Display.Diff == nil || decoded.Display.Diff.Path != "hello.txt" || decoded.Display.Diff.LinesAdded != 2 {
		t.Fatalf("Display lost in ToolResult JSON round-trip: %+v", decoded.Display)
	}
	converted := tool.ToolExecutionResult(decoded)
	if converted.Display == nil || converted.Display.Diff == nil || converted.Display.Diff.Operation != "create" {
		t.Fatalf("Display lost in ToolExecutionResult conversion: %+v", converted.Display)
	}
}
