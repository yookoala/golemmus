package tool_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestToolsRespectContextWorkDirWithoutChdir(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	ctx := tool.WithWorkDir(context.Background(), dirA)

	write := useTool(t, ctx, tool.NewWriteFile(), `{"filename":"notes.txt","content":"first line"}`)
	if !strings.Contains(write, `"status":"success"`) {
		t.Fatalf("write_file = %q", write)
	}
	if got, err := os.ReadFile(filepath.Join(dirA, "notes.txt")); err != nil || string(got) != "first line" {
		t.Fatalf("write_file in dirA = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("write_file leaked into dirB: %v", err)
	}

	if got := useTool(t, ctx, tool.NewReadFile(), `{"filename":"notes.txt"}`); got != "first line" {
		t.Fatalf("read = %q", got)
	}
	useTool(t, ctx, tool.NewEditFile(), `{"filename":"notes.txt","old_text":"first","new_text":"edited"}`)
	useTool(t, ctx, tool.NewAppendFile(), `{"filename":"notes.txt","text":" appended"}`)
	if got, err := os.ReadFile(filepath.Join(dirA, "notes.txt")); err != nil || string(got) != "edited line appended" {
		t.Fatalf("edit/append result = %q, %v", got, err)
	}

	if got := useTool(t, ctx, tool.NewGlobSearch(), `{"pattern":"*.txt"}`); got != "notes.txt\n" {
		t.Fatalf("relative glob = %q, want relative match", got)
	}
	if got := useTool(t, ctx, tool.NewFindCmd(), `{"args":[".","-name","notes.txt"]}`); !strings.Contains(got, "./notes.txt") {
		t.Fatalf("find did not run in dirA: %q", got)
	}
	if got := useTool(t, ctx, tool.NewGrepCmd(), `{"args":["edited","notes.txt"]}`); !strings.Contains(got, "edited line appended") {
		t.Fatalf("grep did not run in dirA: %q", got)
	}
	useTool(t, ctx, tool.NewGitCmd(), `{"args":["init"]}`)
	if got := useTool(t, ctx, tool.NewGitCmd(), `{"args":["status","--short"]}`); strings.Contains(got, "not a git repository") {
		t.Fatalf("git did not run in dirA: %q", got)
	}
	bashOutput := decodeStatus(t, useTool(t, ctx, tool.NewBashCmd(), `{"command":"pwd"}`))
	if got := strings.TrimSpace(bashOutput["stdout"].(string)); got != dirA {
		t.Fatalf("bash pwd = %q, want %q", got, dirA)
	}

	if got := useTool(t, ctx, tool.NewDeleteFile(), `{"path":"notes.txt"}`); got != "Successfully deleted: notes.txt" {
		t.Fatalf("delete_file = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dirA, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("delete_file did not delete dirA file: %v", err)
	}
	if cwd, err := os.Getwd(); err != nil || cwd == dirA || cwd == dirB {
		t.Fatalf("process working directory changed: %q, %v", cwd, err)
	}

	securityCtx := tool.WithSecurityContext(ctx, &tool.SecurityContext{Rules: []tool.PermissionRule{
		{Action: "read", Resource: "docs/**", Effect: tool.EffectAllow},
	}})
	if err := os.Mkdir(filepath.Join(dirA, "docs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "docs", "plan.md"), []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := tool.CheckPathPermission(securityCtx, "read", "docs/plan.md"); err != nil {
		t.Fatalf("relative permission rule was not resolved against dirA: %v", err)
	}
}

func TestWorkDirContextAndSecurityFallback(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{WorkDir: dirA})
	if got := tool.WorkDirFrom(ctx); got != "" {
		t.Fatalf("WorkDirFrom() = %q, want empty absent explicit context value", got)
	}
	ctx = tool.WithWorkDir(ctx, dirB)
	if got := tool.WorkDirFrom(ctx); got != dirB {
		t.Fatalf("WorkDirFrom() = %q, want %q", got, dirB)
	}
	if err := tool.CheckPathPermission(ctx, "read", "relative.txt"); err != nil {
		t.Fatalf("unrestricted relative permission: %v", err)
	}
}

func useTool(t *testing.T, ctx context.Context, selected tool.Tool, input string) string {
	t.Helper()
	registry := tool.NewRegistry(selected)
	output, err := registry.Use(ctx, selected.Info().Function.Name, input)
	if err != nil {
		t.Fatalf("%s: %v", selected.Info().Function.Name, err)
	}
	return output
}

func decodeStatus(t *testing.T, text string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("invalid JSON %q: %v", text, err)
	}
	return payload
}
