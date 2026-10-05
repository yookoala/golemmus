package tool_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestListSkills_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewListSkills()

	ls := tool.NewListSkills()
	info := ls.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "list_skills" {
		t.Errorf("expected function name 'list_skills', got %v", info.Function)
	}
}

func TestListSkills_Use(t *testing.T) {
	ctx := context.Background()

	t.Run("with skills found", func(t *testing.T) {
		dir := t.TempDir()
		skillDir := filepath.Join(dir, "my-skill")
		if err := os.MkdirAll(skillDir, 0755); err != nil {
			t.Fatalf("mkdir failed: %v", err)
		}

		skillMD := `---
name: my-skill
description: Helpful skill description
---
# Content
`
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0644); err != nil {
			t.Fatalf("write SKILL.md: %v", err)
		}

		ls := tool.NewListSkills(dir)
		out, err := ls.Use(ctx, `{}`)
		if err != nil {
			t.Fatalf("ls.Use failed: %v", err)
		}
		if !strings.Contains(out.(string), "my-skill") || !strings.Contains(out.(string), "Helpful skill description") {
			t.Errorf("unexpected output: %q", out)
		}
	})

	t.Run("empty skills directory", func(t *testing.T) {
		dir := t.TempDir()
		ls := tool.NewListSkills(dir)
		out, err := ls.Use(ctx, `{}`)
		if err != nil {
			t.Fatalf("ls.Use failed: %v", err)
		}
		if out != "No skills found." {
			t.Errorf("expected 'No skills found.', got %q", out)
		}
	})

	t.Run("pre-configured skills map", func(t *testing.T) {
		ls := &tool.ListSkills{
			Skills: tool.SkillInfos{
				"custom": tool.SkillInfo{
					Name:        "custom",
					Description: "Custom preloaded skill",
				},
			},
		}
		out, err := ls.Use(ctx, `{}`)
		if err != nil {
			t.Fatalf("ls.Use failed: %v", err)
		}
		if !strings.Contains(out.(string), "custom: Custom preloaded skill") {
			t.Errorf("unexpected output: %q", out)
		}
	})
}

func TestListSkills_Errors(t *testing.T) {
	ctx := context.Background()
	ls := tool.NewListSkills()

	_, err := ls.Use(ctx, `{invalid-json`)
	if err == nil {
		t.Error("expected error for invalid JSON")
	}
}
