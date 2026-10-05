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

func TestGlobSearch_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewGlobSearch()

	gs := tool.NewGlobSearch()
	info := gs.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "glob_search" {
		t.Errorf("expected function name 'glob_search', got %v", info.Function)
	}
}

func TestGlobSearch_Use(t *testing.T) {
	ctx := context.Background()
	gs := tool.NewGlobSearch()

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "file1.log"), []byte("log1"), 0644)
	os.WriteFile(filepath.Join(dir, "file2.log"), []byte("log2"), 0644)
	os.WriteFile(filepath.Join(dir, "file3.txt"), []byte("txt"), 0644)

	out, err := gs.Use(ctx, fmt.Sprintf(`{"pattern":%q}`, filepath.Join(dir, "*.log")))
	if err != nil {
		t.Fatalf("gs.Use failed: %v", err)
	}
	if !strings.Contains(out.(string), "file1.log") || !strings.Contains(out.(string), "file2.log") {
		t.Errorf("unexpected matches: %q", out)
	}
	if strings.Contains(out.(string), "file3.txt") {
		t.Errorf("unexpected file3.txt in matches: %q", out)
	}
}

func TestGlobSearch_Errors(t *testing.T) {
	ctx := context.Background()
	gs := tool.NewGlobSearch()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing pattern", `{"other":"value"}`},
		{"empty pattern", `{"pattern":""}`},
		{"no matches", `{"pattern":"/non/existent/dir/*.xyz"}`},
		{"malformed pattern", `{"pattern":"[-]"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := gs.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
