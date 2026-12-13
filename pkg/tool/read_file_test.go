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

func TestReadFile_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewReadFile()

	rf := tool.NewReadFile()
	info := rf.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "read" {
		t.Errorf("expected function name 'read', got %v", info.Function)
	}
}

func TestReadFile_LineBounds(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "lines.txt")
	content := "first\r\n" + strings.Repeat("x", 70000) + "\r\nlast"
	if err := os.WriteFile(filename, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, bounds, want string
		wantError          bool
	}{
		{"whole", "", content, false},
		{"end only", `,"end_line":1`, "first\r\n", false},
		{"start only", `,"start_line":3`, "last", false},
		{"long line", `,"start_line":2,"end_line":2`, strings.Repeat("x", 70000) + "\r\n", false},
		{"clamped end", `,"end_line":100`, content, false},
		{"reversed", `,"start_line":3,"end_line":2`, "", true},
		{"zero", `,"start_line":0`, "", true},
		{"fraction", `,"end_line":1.5`, "", true},
		{"null", `,"start_line":null`, "", true},
		{"string", `,"end_line":"2"`, "", true},
		{"beyond EOF", `,"start_line":4`, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := tool.NewReadFile().Use(context.Background(), fmt.Sprintf(`{"filename":%q%s}`, filename, test.bounds))
			rawGot, _ := tool.UnwrapRichResult(got)
			if (err != nil) != test.wantError || rawGot != test.want {
				t.Fatalf("read = %q, %v; want %q, error=%v", rawGot, err, test.want, test.wantError)
			}
		})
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
	rawContent, _ := tool.UnwrapRichResult(content)
	if rawContent != "hello world" {
		t.Errorf("rf.Use content = %q, want 'hello world'", rawContent)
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
