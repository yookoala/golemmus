package tool_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestSkill_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewSkill()

	s := tool.NewSkill()
	info := s.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "skill" {
		t.Errorf("expected function name 'skill', got %v", info.Function)
	}
}

func TestSkill_Use(t *testing.T) {
	ctx := context.Background()

	dir := t.TempDir()
	skillDir := filepath.Join(dir, "echo-skill")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	skillMD := `---
name: echo-skill
description: An echo skill
---
Echo instruction body here
`
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	s := tool.NewSkill(dir)
	out, err := s.Use(ctx, `{"name":"echo-skill"}`)
	if err != nil {
		t.Fatalf("s.Use failed: %v", err)
	}
	if !strings.Contains(out.(string), "Echo instruction body here") {
		t.Errorf("unexpected skill content: %q", out)
	}
}

func TestSkill_Errors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := tool.NewSkill(dir)

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing name", `{"other":"arg"}`},
		{"empty name", `{"name":""}`},
		{"skill not found", `{"name":"non-existent"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}
