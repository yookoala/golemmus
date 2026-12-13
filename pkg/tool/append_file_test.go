package tool_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestAppendFile_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewAppendFile()

	af := tool.NewAppendFile()
	info := af.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "append_file" {
		t.Errorf("expected function name 'append_file', got %v", info.Function)
	}
}

func TestAppendFile_Use(t *testing.T) {
	ctx := context.Background()
	af := tool.NewAppendFile()
	rf := tool.NewReadFile()

	filename := filepath.Join(t.TempDir(), "nested", "append_test.txt")

	for _, text := range []string{"first\n", "second\n"} {
		args := fmt.Sprintf(`{"filename":%q,"text":%q}`, filename, text)
		out, err := af.Use(ctx, args)
		if err != nil {
			t.Fatalf("af.Use failed: %v", err)
		}
		rawOut, _ := tool.UnwrapRichResult(out)
		response, ok := rawOut.(tool.SuccessResponse)
		if !ok {
			t.Fatalf("expected SuccessResponse on success, got %T", rawOut)
		}
		if response.Message == "" {
			t.Error("expected non-empty success message")
		}
	}

	result, err := rf.Use(ctx, fmt.Sprintf(`{"filename":%q}`, filename))
	if err != nil {
		t.Fatalf("read appended file: %v", err)
	}
	rawResult, _ := tool.UnwrapRichResult(result)
	if rawResult != "first\nsecond\n" {
		t.Errorf("appended content = %q, want %q", rawResult, "first\nsecond\n")
	}
}

func TestAppendFile_Errors(t *testing.T) {
	ctx := context.Background()
	af := tool.NewAppendFile()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing filename", `{"text":"first"}`},
		{"empty filename", `{"filename":"","text":"first"}`},
		{"missing text", `{"filename":"somefile.txt"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := af.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
