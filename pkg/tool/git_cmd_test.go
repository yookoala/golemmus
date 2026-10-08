package tool_test

import (
	"context"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestGitCmd_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewGitCmd()

	gc := tool.NewGitCmd()
	info := gc.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "git" {
		t.Errorf("expected function name 'git', got %v", info.Function)
	}
}

func TestGitCmd_Use(t *testing.T) {
	ctx := context.Background()
	gc := tool.NewGitCmd()

	out, err := gc.Use(ctx, `{"args":["version"]}`)
	if err != nil {
		t.Fatalf("gc.Use failed: %v", err)
	}
	response, ok := out.(tool.SuccessResponse)
	if !ok || !strings.Contains(response.Stdout, "git version") {
		t.Errorf("gc.Use output = %q, expected git version", out)
	}
}

func TestGitCmd_Errors(t *testing.T) {
	ctx := context.Background()
	gc := tool.NewGitCmd()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing args field", `{"command":"status"}`},
		{"invalid git command", `{"args":["non-existent-subcommand-xyz"]}`},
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
