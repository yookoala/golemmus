package tool_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestReadFileSegment_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewReadFileSegment()

	rfs := tool.NewReadFileSegment()
	info := rfs.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "read_file_segment" {
		t.Errorf("expected function name 'read_file_segment', got %v", info.Function)
	}
}

func TestReadFileSegment_Use(t *testing.T) {
	ctx := context.Background()
	wf := tool.NewWriteFile()
	rfs := tool.NewReadFileSegment()

	filename := filepath.Join(t.TempDir(), "segment_test.txt")
	_, err := wf.Use(ctx, fmt.Sprintf(`{"filename":%q,"content":"one\ntwo\nthree\nfour\n"}`, filename))
	if err != nil {
		t.Fatalf("write test file: %v", err)
	}

	tests := []struct {
		name string
		args string
		want string
	}{
		{"bounded", fmt.Sprintf(`{"filename":%q,"starting_line":2,"number_of_lines":2}`, filename), "two\nthree"},
		{"to EOF", fmt.Sprintf(`{"filename":%q,"starting_line":3}`, filename), "three\nfour"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rfs.Use(ctx, tt.args)
			if err != nil {
				t.Fatalf("rfs.Use failed: %v", err)
			}
			if result != tt.want {
				t.Errorf("segment = %q, want %q", result, tt.want)
			}
		})
	}
}

func TestReadFileSegment_Errors(t *testing.T) {
	ctx := context.Background()
	wf := tool.NewWriteFile()
	rfs := tool.NewReadFileSegment()

	filename := filepath.Join(t.TempDir(), "file.txt")
	_, err := wf.Use(ctx, fmt.Sprintf(`{"filename":%q,"content":"one"}`, filename))
	if err != nil {
		t.Fatalf("write test file: %v", err)
	}

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing filename", `{"starting_line":1}`},
		{"empty filename", `{"filename":"","starting_line":1}`},
		{"starting_line 0", fmt.Sprintf(`{"filename":%q,"starting_line":0}`, filename)},
		{"negative starting_line", fmt.Sprintf(`{"filename":%q,"starting_line":-1}`, filename)},
		{"zero number_of_lines", fmt.Sprintf(`{"filename":%q,"starting_line":1,"number_of_lines":0}`, filename)},
		{"negative number_of_lines", fmt.Sprintf(`{"filename":%q,"starting_line":1,"number_of_lines":-2}`, filename)},
		{"starting_line beyond EOF", fmt.Sprintf(`{"filename":%q,"starting_line":2}`, filename)},
		{"non-existent file", `{"filename":"non_existent.txt","starting_line":1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := rfs.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
