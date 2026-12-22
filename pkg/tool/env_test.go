package tool_test

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestWithEnvAndEnvFromCloneDefensively(t *testing.T) {
	if got := tool.EnvFrom(context.Background()); got != nil {
		t.Fatalf("EnvFrom(empty) = %v, want nil", got)
	}
	orig := map[string]string{"FOO": "bar"}
	ctx := tool.WithEnv(context.Background(), orig)
	orig["FOO"] = "mutated-before-read"

	got := tool.EnvFrom(ctx)
	if got["FOO"] != "bar" {
		t.Fatalf("EnvFrom after input mutation = %v, want FOO=bar", got)
	}
	got["FOO"] = "mutated-after-read"
	if again := tool.EnvFrom(ctx); again["FOO"] != "bar" {
		t.Fatalf("EnvFrom after output mutation = %v, want FOO=bar", again)
	}
}

func TestMergeEnvOverrideAndDeterministicOrdering(t *testing.T) {
	base := []string{"A=1", "B=2", "C=3"}
	extra := map[string]string{
		"B": "override-b",
		"Z": "last",
		"M": "middle",
	}
	got := tool.MergeEnv(base, extra)
	want := []string{"A=1", "B=override-b", "C=3", "M=middle", "Z=last"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeEnv = %#v, want %#v", got, want)
	}

	// Empty extra preserves base copy without mutating input.
	unchanged := tool.MergeEnv(base, nil)
	if !reflect.DeepEqual(unchanged, base) {
		t.Fatalf("MergeEnv(base, nil) = %#v, want %#v", unchanged, base)
	}
}

func TestBashCmdReceivesEnvFromContextWithoutMutatingProcessEnv(t *testing.T) {
	t.Setenv("GOLEMMUS_TOOL_ENV_OVERRIDE", "host-value")
	const newKey = "GOLEMMUS_TOOL_ENV_INJECTED"
	_ = os.Unsetenv(newKey)

	ctx := tool.WithWorkDir(context.Background(), t.TempDir())
	ctx = tool.WithEnv(ctx, map[string]string{
		"GOLEMMUS_TOOL_ENV_OVERRIDE": "ctx-override",
		newKey:                       "ctx-only",
	})

	cmd := tool.NewBashCmd()
	res, err := cmd.Use(ctx, `{"command":"printf '%s|%s' \"$GOLEMMUS_TOOL_ENV_OVERRIDE\" \"$GOLEMMUS_TOOL_ENV_INJECTED\""}`)
	if err != nil {
		t.Fatalf("BashCmd.Use error: %v", err)
	}
	success, ok := res.(tool.SuccessResponse)
	if !ok {
		t.Fatalf("unexpected result type %T: %#v", res, res)
	}
	if strings.TrimSpace(success.Stdout) != "ctx-override|ctx-only" {
		t.Fatalf("stdout = %q, want %q", success.Stdout, "ctx-override|ctx-only")
	}

	// Host process environment must remain untouched.
	if got := os.Getenv("GOLEMMUS_TOOL_ENV_OVERRIDE"); got != "host-value" {
		t.Fatalf("os.Getenv(GOLEMMUS_TOOL_ENV_OVERRIDE) = %q, want host-value", got)
	}
	if _, exists := os.LookupEnv(newKey); exists {
		t.Fatalf("os.LookupEnv(%s) unexpectedly became set", newKey)
	}
}
