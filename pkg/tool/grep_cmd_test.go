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

func TestGrepCmd_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewGrepCmd()

	gc := tool.NewGrepCmd()
	info := gc.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "grep_cmd" {
		t.Errorf("expected function name 'grep_cmd', got %v", info.Function)
	}
}

func TestGrepCmd_Use(t *testing.T) {
	ctx := context.Background()
	gc := tool.NewGrepCmd()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "grep_target.txt")
	os.WriteFile(filePath, []byte("target line\nother line\n"), 0644)

	// Match found (exit code 0)
	out, err := gc.Use(ctx, fmt.Sprintf(`{"args":["target",%q]}`, filePath))
	if err != nil {
		t.Fatalf("gc.Use match failed: %v", err)
	}
	if !strings.Contains(out.(string), "target line") {
		t.Errorf("expected match in output, got %q", out)
	}

	// No match found (grep exit code 1 is handled gracefully as no match, empty output)
	noMatchOut, err := gc.Use(ctx, fmt.Sprintf(`{"args":["notfound",%q]}`, filePath))
	if err != nil {
		t.Fatalf("gc.Use no match returned unexpected error: %v", err)
	}
	if strings.TrimSpace(noMatchOut.(string)) != "" {
		t.Errorf("expected empty output for no match, got %q", noMatchOut)
	}
}

func TestGrepCmd_Errors(t *testing.T) {
	ctx := context.Background()
	gc := tool.NewGrepCmd()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing args field", `{"pattern":"target"}`},
		{"grep syntax error", `{"args":["--invalid-flag-xyz"]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := gc.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
