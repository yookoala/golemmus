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
	if info.Function == nil || info.Function.Name != "bash" {
		t.Errorf("expected function name 'bash', got %v", info.Function)
	}
}

func TestBashCmd_Use(t *testing.T) {
	ctx := context.Background()
	bc := tool.NewBashCmd()

	out, err := bc.Use(ctx, `{"command":"echo 'hello bash'"}`)
	if err != nil {
		t.Fatalf("bc.Use failed: %v", err)
	}
	response, ok := out.(tool.SuccessResponse)
	if !ok || strings.TrimSpace(response.Stdout) != "hello bash" {
		t.Errorf("bc.Use output = %#v, want stdout 'hello bash'", out)
	}
}

func TestBashCmd_SeparateStreamsAndFailureOutput(t *testing.T) {
	command := tool.NewBashCmd()
	out, err := command.Use(context.Background(), `{"command":"printf 'out'; printf 'err' >&2"}`)
	if err != nil {
		t.Fatalf("Use() error = %v", err)
	}
	response := out.(tool.SuccessResponse)
	if response.Stdout != "out" || response.Stderr != "err" || response.Message != "" {
		t.Fatalf("unexpected success response: %#v", response)
	}

	_, err = command.Use(context.Background(), `{"command":"printf 'partial'; printf 'diagnostic' >&2; exit 42"}`)
	responseError, ok := err.(tool.ErrorResponse)
	if !ok {
		t.Fatalf("error = %T; want tool.ErrorResponse", err)
	}
	if !strings.Contains(responseError.Message, "exit status 42") || responseError.Stdout != "partial" || responseError.Stderr != "diagnostic" {
		t.Fatalf("unexpected failure response: %#v", responseError)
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
