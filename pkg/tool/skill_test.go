package tool_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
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

func TestSkillDirsForWorkdir(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)

	t.Run("global and project-local roots in ascending precedence", func(t *testing.T) {
		got := tool.SkillDirsForWorkdir(workDir)
		want := []string{
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".config", "golemmus", "skills"),
			filepath.Join(workDir, ".agents", "skills"),
			filepath.Join(workDir, ".claude", "skills"),
			filepath.Join(workDir, ".golemmus", "skills"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SkillDirsForWorkdir(%q) =\n  %v\nwant:\n  %v", workDir, got, want)
		}
	})

	t.Run("empty workDir returns only global roots", func(t *testing.T) {
		got := tool.SkillDirsForWorkdir("")
		want := []string{
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".config", "golemmus", "skills"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SkillDirsForWorkdir(\"\") =\n  %v\nwant:\n  %v", got, want)
		}
	})

	t.Run("workDir equal to HOME deduplicates preserving higher precedence", func(t *testing.T) {
		got := tool.SkillDirsForWorkdir(home)
		want := []string{
			filepath.Join(home, ".config", "golemmus", "skills"),
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".golemmus", "skills"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SkillDirsForWorkdir(home) =\n  %v\nwant:\n  %v", got, want)
		}
	})

	t.Run("DefaultSkillDirs includes relative project roots", func(t *testing.T) {
		got := tool.DefaultSkillDirs()
		want := []string{
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".config", "golemmus", "skills"),
			filepath.Join(".agents", "skills"),
			filepath.Join(".claude", "skills"),
			filepath.Join(".golemmus", "skills"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("DefaultSkillDirs() =\n  %v\nwant:\n  %v", got, want)
		}
	})

	t.Run("unset HOME skips global roots cleanly", func(t *testing.T) {
		t.Setenv("HOME", "")
		got := tool.SkillDirsForWorkdir(workDir)
		want := []string{
			filepath.Join(workDir, ".agents", "skills"),
			filepath.Join(workDir, ".claude", "skills"),
			filepath.Join(workDir, ".golemmus", "skills"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SkillDirsForWorkdir with empty HOME =\n  %v\nwant:\n  %v", got, want)
		}
	})
}

func TestDiscoverSkills_OverridePrecedence(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)

	writeSkill := func(root, name, desc string) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		body := "---\nname: " + name + "\ndescription: " + desc + "\n---\nBody for " + desc + "\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatalf("write SKILL.md: %v", err)
		}
	}

	globalAgents := filepath.Join(home, ".agents", "skills")
	globalClaude := filepath.Join(home, ".claude", "skills")
	globalConfig := filepath.Join(home, ".config", "golemmus", "skills")
	projAgents := filepath.Join(workDir, ".agents", "skills")
	projClaude := filepath.Join(workDir, ".claude", "skills")
	projGolemmus := filepath.Join(workDir, ".golemmus", "skills")

	// Unique skill per root.
	writeSkill(globalAgents, "only-global-agents", "from global agents")
	writeSkill(globalClaude, "only-global-claude", "from global claude")
	writeSkill(globalConfig, "only-global-config", "from global config")
	writeSkill(projAgents, "only-proj-agents", "from proj agents")
	writeSkill(projClaude, "only-proj-claude", "from proj claude")
	writeSkill(projGolemmus, "only-proj-golemmus", "from proj golemmus")

	// Overlapping skill overridden at each higher-precedence layer.
	writeSkill(globalAgents, "shared", "global-agents")
	writeSkill(globalClaude, "shared", "global-claude")
	writeSkill(globalConfig, "shared", "global-config")
	writeSkill(projAgents, "shared", "proj-agents")
	writeSkill(projClaude, "shared", "proj-claude")
	writeSkill(projGolemmus, "shared", "proj-golemmus")

	// Project claude overrides project agents.
	writeSkill(projAgents, "claude-over-agents", "proj-agents")
	writeSkill(projClaude, "claude-over-agents", "proj-claude")

	// Global config overrides global claude and global agents.
	writeSkill(globalAgents, "config-over-global", "global-agents")
	writeSkill(globalClaude, "config-over-global", "global-claude")
	writeSkill(globalConfig, "config-over-global", "global-config")

	skills, err := tool.DiscoverSkills(tool.SkillDirsForWorkdir(workDir)...)
	if err != nil {
		t.Fatalf("DiscoverSkills failed: %v", err)
	}

	wantDescs := map[string]string{
		"only-global-agents": "from global agents",
		"only-global-claude": "from global claude",
		"only-global-config": "from global config",
		"only-proj-agents":   "from proj agents",
		"only-proj-claude":   "from proj claude",
		"only-proj-golemmus": "from proj golemmus",
		"shared":             "proj-golemmus",
		"claude-over-agents": "proj-claude",
		"config-over-global": "global-config",
	}
	for name, wantDesc := range wantDescs {
		got, ok := skills[name]
		if !ok {
			t.Fatalf("missing skill %q in %+v", name, skills)
		}
		if got.Description != wantDesc {
			t.Errorf("skill %q description = %q, want %q", name, got.Description, wantDesc)
		}
	}
}
