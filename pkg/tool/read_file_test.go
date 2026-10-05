package tool_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestReadFile_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewReadFile()

	rf := tool.NewReadFile()
	info := rf.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "read_file" {
		t.Errorf("expected function name 'read_file', got %v", info.Function)
	}
}

func TestReadFile_Use(t *testing.T) {
	ctx := context.Background()
	rf := tool.NewReadFile()
	wf := tool.NewWriteFile()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "read_test.txt")

	_, err := wf.Use(ctx, fmt.Sprintf(`{"filename":%q,"content":"hello world"}`, filePath))
	if err != nil {
		t.Fatalf("setup write failed: %v", err)
	}

	content, err := rf.Use(ctx, fmt.Sprintf(`{"filename":%q}`, filePath))
	if err != nil {
		t.Fatalf("rf.Use failed: %v", err)
	}
	if content != "hello world" {
		t.Errorf("rf.Use content = %q, want 'hello world'", content)
	}
}

func TestReadFile_Errors(t *testing.T) {
	ctx := context.Background()
	rf := tool.NewReadFile()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing filename", `{"other":"value"}`},
		{"empty filename", `{"filename":""}`},
		{"non-existent file", `{"filename":"non_existent_file_xyz.txt"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := rf.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
