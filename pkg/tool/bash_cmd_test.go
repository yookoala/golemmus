package tool_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func TestBashCmd_SchemaAndDescribe(t *testing.T) {
	bc := tool.NewBashCmd()
	info := bc.Info()
	params, ok := info.Function.Parameters.(map[string]any)
	if !ok {
		t.Fatalf("parameters type = %T, want map[string]any", info.Function.Parameters)
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties type = %T, want map[string]any", params["properties"])
	}
	for _, key := range []string{"command", "description", "background"} {
		if _, exists := props[key]; !exists {
			t.Errorf("expected property %q in bash schema", key)
		}
	}

	ctx := context.Background()
	longDesc := strings.Repeat("a", 100)
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "default foreground",
			input: `{"command":"echo secret && ls -la"}`,
			want:  "Run bash command",
		},
		{
			name:  "default background",
			input: `{"command":"sleep 10","background":true}`,
			want:  "Run background bash command",
		},
		{
			name:  "foreground with description",
			input: `{"command":"go test ./...","description":"  Run   unit\n tests  "}`,
			want:  "Run bash command: Run unit tests",
		},
		{
			name:  "background with description",
			input: `{"command":"npm run dev","description":"Start dev server","background":true}`,
			want:  "Run background bash command: Start dev server",
		},
		{
			name:  "missing command",
			input: `{"description":"No command"}`,
			want:  "Run bash command without command",
		},
		{
			name:  "truncated description",
			input: `{"command":"echo hi","description":"` + longDesc + `"}`,
			want:  "Run bash command: " + strings.Repeat("a", 79) + "…",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := bc.Describe(ctx, tc.input)
			if got != tc.want {
				t.Errorf("Describe(%s) = %q, want %q", tc.input, got, tc.want)
			}
			if tc.name == "truncated description" {
				summary := strings.TrimPrefix(got, "Run bash command: ")
				if utf8.RuneCountInString(summary) != 80 {
					t.Errorf("summary rune count = %d, want 80", utf8.RuneCountInString(summary))
				}
			}
		})
	}
}

func TestBashCmd_CancelKillsProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	bc := tool.NewBashCmd()
	start := time.Now()
	_, err := bc.Use(ctx, `{"command":"sleep 30 & wait"}`)
	if err == nil {
		t.Fatal("expected error when canceled")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("bash cancellation took too long (%v); child process may have leaked", time.Since(start))
	}
}
