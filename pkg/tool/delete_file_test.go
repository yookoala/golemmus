package tool_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestDeleteFile_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewDeleteFile()

	df := tool.NewDeleteFile()
	info := df.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "delete_file" {
		t.Errorf("expected function name 'delete_file', got %v", info.Function)
	}
}

func TestDeleteFile_Use(t *testing.T) {
	ctx := context.Background()
	wf := tool.NewWriteFile()
	df := tool.NewDeleteFile()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "delete_target.txt")

	_, err := wf.Use(ctx, fmt.Sprintf(`{"filename":%q,"content":"delete me"}`, filePath))
	if err != nil {
		t.Fatalf("setup write file: %v", err)
	}

	res, err := df.Use(ctx, fmt.Sprintf(`{"path":%q}`, filePath))
	if err != nil {
		t.Fatalf("df.Use failed: %v", err)
	}
	rawRes, _ := tool.UnwrapRichResult(res)
	if !strings.Contains(rawRes.(string), "Successfully deleted") {
		t.Errorf("expected success message, got: %q", rawRes)
	}

	if _, statErr := os.Stat(filePath); !os.IsNotExist(statErr) {
		t.Errorf("expected file to be deleted")
	}
}

func TestDeleteFile_Errors(t *testing.T) {
	ctx := context.Background()
	df := tool.NewDeleteFile()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing path", `{"target":"file.txt"}`},
		{"empty path", `{"path":""}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := df.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
