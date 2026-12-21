package agent

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestAgentLoadedSkills(t *testing.T) {
	home := t.TempDir()
	workBase := t.TempDir()
	workDir := filepath.Join(workBase, "app")
	siblingDir := filepath.Join(workBase, "app2")
	t.Setenv("HOME", home)

	skills := tool.SkillInfos{
		"zeta": {
			Name:        "zeta",
			Description: "  from project golemmus  ",
			Path:        filepath.Join(workDir, ".golemmus", "skills", "zeta", "SKILL.md"),
		},
		"alpha": {
			Name:        "alpha",
			Description: "from global agents",
			Path:        filepath.Join(home, ".agents", "skills", "alpha", "SKILL.md"),
		},
		"beta": {
			Name:        "beta",
			Description: "from global claude",
			Path:        filepath.Join(home, ".claude", "skills", "beta", "SKILL.md"),
		},
		"gamma": {
			Name:        "gamma",
			Description: "from config golemmus",
			Path:        filepath.Join(home, ".config", "golemmus", "skills", "gamma", "SKILL.md"),
		},
		"delta": {
			Name:        "delta",
			Description: "from project claude",
			Path:        filepath.Join(workDir, ".claude", "skills", "delta", "SKILL.md"),
		},
		"sibling": {
			Name:        "sibling",
			Description: "from sibling directory",
			Path:        filepath.Join(siblingDir, ".golemmus", "skills", "sibling", "SKILL.md"),
		},
	}

	a := NewAgent(WithSkills(skills))
	snap := a.LoadedSkills(workDir)

	if snap.Directory != workDir {
		t.Fatalf("Directory = %q, want %q", snap.Directory, workDir)
	}
	if snap.Home != home {
		t.Fatalf("Home = %q, want %q", snap.Home, home)
	}
	wantDirs := tool.SkillDirsForWorkdir(workDir)
	if !reflect.DeepEqual(snap.SearchedDirs, wantDirs) {
		t.Fatalf("SearchedDirs = %v, want %v", snap.SearchedDirs, wantDirs)
	}

	wantOrder := []struct {
		name  string
		scope string
	}{
		{"alpha", "global"},
		{"beta", "global"},
		{"delta", "project"},
		{"gamma", "config"},
		{"sibling", ""}, // must NOT match /work/app prefix
		{"zeta", "project"},
	}
	if len(snap.Skills) != len(wantOrder) {
		t.Fatalf("len(Skills) = %d, want %d: %+v", len(snap.Skills), len(wantOrder), snap.Skills)
	}
	for i, want := range wantOrder {
		got := snap.Skills[i]
		if got.Name != want.name || got.Scope != want.scope {
			t.Errorf("Skills[%d] = {Name:%q Scope:%q}, want {Name:%q Scope:%q}",
				i, got.Name, got.Scope, want.name, want.scope)
		}
	}
	if snap.Skills[5].Description != "from project golemmus" {
		t.Errorf("zeta description = %q, want trimmed", snap.Skills[5].Description)
	}
}

func TestAgentLoadedTools_RespectsProfilePermissions(t *testing.T) {
	a := NewAgent()
	profile := &AgentProfile{
		Name: "readonly-reviewer",
		Permissions: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "read", Resource: "*", Effect: tool.EffectAllow},
			{Action: "grep", Resource: "*", Effect: tool.EffectAllow},
		},
	}
	if err := a.ApplyAgentProfile(profile); err != nil {
		t.Fatalf("ApplyAgentProfile: %v", err)
	}

	snap := a.LoadedTools()
	if snap.AgentProfile != "readonly-reviewer" {
		t.Fatalf("AgentProfile = %q, want %q", snap.AgentProfile, "readonly-reviewer")
	}
	if snap.Executor == "" {
		t.Fatal("Executor label is empty, want active executor label")
	}

	gotSet := make(map[string]bool, len(snap.Tools))
	for i, entry := range snap.Tools {
		gotSet[entry.Name] = true
		if entry.Description == "" {
			t.Errorf("tool %q has empty description", entry.Name)
		}
		if i > 0 && snap.Tools[i-1].Name > entry.Name {
			t.Errorf("tools not sorted: %q before %q", snap.Tools[i-1].Name, entry.Name)
		}
	}
	for _, allowed := range []string{"read", "grep"} {
		if !gotSet[allowed] {
			t.Errorf("expected allowed tool %q in %+v", allowed, snap.Tools)
		}
	}
	for _, denied := range []string{"bash", "write_file", "edit_file", "delete_file"} {
		if gotSet[denied] {
			t.Errorf("expected denied tool %q to be excluded from %+v", denied, snap.Tools)
		}
	}
}
