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

func TestFindCmd_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewFindCmd()

	fc := tool.NewFindCmd()
	info := fc.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "find" {
		t.Errorf("expected function name 'find', got %v", info.Function)
	}
}

func TestFindCmd_Use(t *testing.T) {
	ctx := context.Background()
	fc := tool.NewFindCmd()

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "target.txt"), []byte("data"), 0644)

	out, err := fc.Use(ctx, fmt.Sprintf(`{"args":[%q,"-name","*.txt"]}`, dir))
	if err != nil {
		t.Fatalf("fc.Use failed: %v", err)
	}
	response, ok := out.(tool.SuccessResponse)
	if !ok || !strings.Contains(response.Stdout, "target.txt") {
		t.Errorf("fc.Use output = %q, expected target.txt", out)
	}
}

func TestFindCmd_Errors(t *testing.T) {
	ctx := context.Background()
	fc := tool.NewFindCmd()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing args field", `{"pattern":"*.txt"}`},
		{"invalid find options", `{"args":["-invalid-flag-xyz"]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := fc.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
