package tool_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

// TestToolInterfaceImplementations ensures all tools implement tool.Tool interface.
func TestToolInterfaceImplementations(t *testing.T) {
	// Compile-time interface assertion
	var _ []tool.Tool = []tool.Tool{
		tool.NewReadFile(),
		tool.NewAppendFile(),
		tool.NewReadFileSegment(),
		tool.NewWriteFile(),
		tool.NewDeleteFile(),
		tool.NewGitCmd(),
		tool.NewFindCmd(),
		tool.NewGrepCmd(),
		tool.NewGlobSearch(),
		tool.NewBashCmd(),
		tool.NewListSkills(),
		tool.NewSkill(),
	}

	tools := tool.AllTools()
	if len(tools) != 12 {
		t.Fatalf("expected 12 default tools, got %d", len(tools))
	}
	if len(tool.DefaultTools()) != 12 {
		t.Fatalf("expected 12 DefaultTools, got %d", len(tool.DefaultTools()))
	}
}

func TestRegistry(t *testing.T) {
	reg := tool.NewRegistry(tool.AllTools()...)

	if len(reg.Tools()) != 12 {
		t.Errorf("expected 12 tools registered, got %d", len(reg.Tools()))
	}

	tl, ok := reg.Get("read_file")
	if !ok || tl == nil {
		t.Fatalf("expected to get read_file tool")
	}

	infos := reg.Info()
	if len(infos) != 12 {
		t.Errorf("expected 12 tool infos, got %d", len(infos))
	}

	ctx := context.Background()
	dir := t.TempDir()
	filePath := filepath.Join(dir, "reg_test.txt")
	_, err := reg.Use(ctx, "write_file", fmt.Sprintf(`{"filename":%q,"content":"from registry"}`, filePath))
	if err != nil {
		t.Fatalf("reg.Use write_file failed: %v", err)
	}

	out, err := reg.Use(ctx, "read_file", fmt.Sprintf(`{"filename":%q}`, filePath))
	if err != nil {
		t.Fatalf("reg.Use read_file failed: %v", err)
	}
	if out != "from registry" {
		t.Errorf("got %q, want 'from registry'", out)
	}

	_, err = reg.Use(ctx, "unknown_tool", `{}`)
	if err == nil {
		t.Errorf("expected error for unknown tool")
	}
}
