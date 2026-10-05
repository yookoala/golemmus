package tool_test

import (
	"context"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestBashCmd_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewBashCmd()

	bc := tool.NewBashCmd()
	info := bc.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "bash_cmd" {
		t.Errorf("expected function name 'bash_cmd', got %v", info.Function)
	}
}

func TestBashCmd_Use(t *testing.T) {
	ctx := context.Background()
	bc := tool.NewBashCmd()

	out, err := bc.Use(ctx, `{"command":"echo 'hello bash'"}`)
	if err != nil {
		t.Fatalf("bc.Use failed: %v", err)
	}
	if strings.TrimSpace(out.(string)) != "hello bash" {
		t.Errorf("bc.Use output = %q, want 'hello bash'", out)
	}
}

func TestBashCmd_Errors(t *testing.T) {
	ctx := context.Background()
	bc := tool.NewBashCmd()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing command", `{"other":"arg"}`},
		{"empty command", `{"command":""}`},
		{"non-zero exit", `{"command":"exit 42"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := bc.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
