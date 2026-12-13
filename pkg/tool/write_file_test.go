package tool_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestWriteFile_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewWriteFile()

	wf := tool.NewWriteFile()
	info := wf.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "write_file" {
		t.Errorf("expected function name 'write_file', got %v", info.Function)
	}
}

func TestWriteFile_Use(t *testing.T) {
	ctx := context.Background()
	wf := tool.NewWriteFile()
	rf := tool.NewReadFile()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "sub", "write_test.txt")

	out, err := wf.Use(ctx, fmt.Sprintf(`{"filename":%q,"content":"write content"}`, filePath))
	if err != nil {
		t.Fatalf("wf.Use failed: %v", err)
	}
	rawOut, _ := tool.UnwrapRichResult(out)
	response, ok := rawOut.(tool.SuccessResponse)
	if !ok {
		t.Fatalf("expected SuccessResponse on success, got %T", rawOut)
	}
	if response.Message == "" {
		t.Error("expected non-empty success message")
	}

	content, err := rf.Use(ctx, fmt.Sprintf(`{"filename":%q}`, filePath))
	if err != nil {
		t.Fatalf("rf.Use failed: %v", err)
	}
	rawContent, _ := tool.UnwrapRichResult(content)
	if rawContent != "write content" {
		t.Errorf("read content = %q, want 'write content'", rawContent)
	}
}

func TestWriteFile_Errors(t *testing.T) {
	ctx := context.Background()
	wf := tool.NewWriteFile()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing filename", `{"content":"text"}`},
		{"empty filename", `{"filename":"","content":"text"}`},
		{"missing content", `{"filename":"somefile.txt"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := wf.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
