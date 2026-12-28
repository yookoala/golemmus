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
		if !filepath.IsAbs(got.Path) {
			t.Errorf("skill %q path = %q, want absolute path", name, got.Path)
		}
	}
}

func TestDiscoverSkills_SymlinksCyclesAndMalformedTolerance(t *testing.T) {
	storeDir := t.TempDir()
	linkedSkillDir := filepath.Join(storeDir, "linked-skill")
	if err := os.MkdirAll(linkedSkillDir, 0o755); err != nil {
		t.Fatalf("mkdir store skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(linkedSkillDir, "SKILL.md"), []byte("---\nname: linked-skill\ndescription: From symlink\n---\nLinked body\n"), 0o644); err != nil {
		t.Fatalf("write linked SKILL.md: %v", err)
	}

	root := t.TempDir()
	// Symlinked skill directory (e.g. npx skills add).
	if err := os.Symlink(linkedSkillDir, filepath.Join(root, "linked-skill")); err != nil {
		t.Fatalf("symlink skill dir: %v", err)
	}
	// Symlink cycle back to root.
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Fatalf("symlink loop: %v", err)
	}
	// Broken symlink should be ignored.
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(root, "broken")); err != nil {
		t.Fatalf("symlink broken: %v", err)
	}
	// Malformed SKILL.md (missing frontmatter) should not abort discovery.
	badDir := filepath.Join(root, "bad-skill")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatalf("mkdir bad: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "SKILL.md"), []byte("No frontmatter here\n"), 0o644); err != nil {
		t.Fatalf("write bad SKILL.md: %v", err)
	}

	skills, err := tool.DiscoverSkills(root)
	if err != nil {
		t.Fatalf("DiscoverSkills failed: %v", err)
	}
	if len(skills) != 1 {
		t.Fatalf("len(skills) = %d, want 1 (%+v)", len(skills), skills)
	}
	got, ok := skills["linked-skill"]
	if !ok {
		t.Fatalf("expected linked-skill in %+v", skills)
	}
	if !filepath.IsAbs(got.Path) || !filepath.IsAbs(got.BaseDir()) {
		t.Fatalf("expected absolute Path and BaseDir, got path=%q baseDir=%q", got.Path, got.BaseDir())
	}
}

func TestSkillInfos_String(t *testing.T) {
	if got := (tool.SkillInfos{}).String(); got != "" {
		t.Fatalf("empty SkillInfos.String() = %q, want empty", got)
	}

	skills := tool.SkillInfos{
		"zeta": {
			Name:        "zeta",
			Description: `Use "quotes" & it's <safe>`,
			Path:        "/skills/zeta/SKILL.md",
		},
		"alpha": {
			Name:        "alpha",
			Description: "First skill",
			Path:        "/skills/alpha/SKILL.md",
		},
	}

	first := skills.String()
	for i := 0; i < 10; i++ {
		if got := skills.String(); got != first {
			t.Fatalf("SkillInfos.String() is non-deterministic:\n%s\nvs\n%s", first, got)
		}
	}
	if strings.Index(first, "<name>alpha</name>") > strings.Index(first, "<name>zeta</name>") {
		t.Fatalf("expected skills sorted by name:\n%s", first)
	}
	if !strings.Contains(first, "<location>/skills/alpha/SKILL.md</location>") {
		t.Fatalf("missing <location> tag:\n%s", first)
	}
	if !strings.Contains(first, `Use "quotes" &amp; it's &lt;safe&gt;`) {
		t.Fatalf("unexpected XML escaping (should preserve quotes/apostrophes and escape &<>):\n%s", first)
	}
}

func TestSkill_FormatContentAndSubFileRead(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	skillDir := filepath.Join(root, "my-skill")
	refsDir := filepath.Join(skillDir, "references")
	scriptsDir := filepath.Join(skillDir, "scripts")
	gitDir := filepath.Join(skillDir, ".git")
	nmDir := filepath.Join(skillDir, "node_modules", "pkg")
	for _, d := range []string{refsDir, scriptsDir, gitDir, nmDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	skillMD := "---\nname: my-skill\ndescription: A rich skill\n---\n# Instructions\n\nRead references/guide.md.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(refsDir, "guide.md"), []byte("Guide content here"), 0o644); err != nil {
		t.Fatalf("write guide.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scriptsDir, "check.sh"), []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
		t.Fatalf("write check.sh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write .git/HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nmDir, "index.js"), []byte("module.exports = {}\n"), 0o644); err != nil {
		t.Fatalf("write node_modules: %v", err)
	}

	// Outside file and symlink escape attempt.
	outsideFile := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top secret"), 0o644); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(skillDir, "escape.txt")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	// Oversized file (> 512 KiB).
	bigBytes := make([]byte, 512*1024+1)
	if err := os.WriteFile(filepath.Join(skillDir, "huge.bin"), bigBytes, 0o644); err != nil {
		t.Fatalf("write huge.bin: %v", err)
	}

	s := tool.NewSkill(root)

	// 1. Describe with and without file.
	if got := s.Describe(ctx, `{"name":"my-skill"}`); got != `Use skill "my-skill"` {
		t.Errorf("Describe(name) = %q", got)
	}
	if got := s.Describe(ctx, `{"name":"my-skill","file":"references/guide.md"}`); got != `Read file "references/guide.md" from skill "my-skill"` {
		t.Errorf("Describe(name, file) = %q", got)
	}

	// 2. Loading skill returns formatted <skill_content> without frontmatter and with relative <skill_files>.
	outAny, err := s.Use(ctx, `{"name":"my-skill"}`)
	if err != nil {
		t.Fatalf("s.Use(my-skill) failed: %v", err)
	}
	out := outAny.(string)
	for _, want := range []string{
		`<skill_content name="my-skill">`,
		`# Skill: my-skill`,
		`# Instructions`,
		`Base directory for this skill: ` + skillDir,
		`<skill_files>`,
		`<file>references/guide.md</file>`,
		`<file>scripts/check.sh</file>`,
		`</skill_content>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("skill output missing %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{"description: A rich skill", ".git/HEAD", "node_modules", "<file>SKILL.md</file>", "<file>escape.txt</file>"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("skill output should not contain %q:\n%s", forbidden, out)
		}
	}

	// 3. Reading bundled file via relative path.
	fileOut, err := s.Use(ctx, `{"name":"my-skill","file":"references/guide.md"}`)
	if err != nil {
		t.Fatalf("s.Use(file rel) failed: %v", err)
	}
	if fileOut.(string) != "Guide content here" {
		t.Errorf("fileOut = %q, want %q", fileOut, "Guide content here")
	}

	// 4. Reading bundled file via absolute path strictly inside BaseDir.
	absGuide := filepath.Join(refsDir, "guide.md")
	fileOutAbs, err := s.Use(ctx, `{"name":"my-skill","file":`+`"`+absGuide+`"}`)
	if err != nil {
		t.Fatalf("s.Use(file abs) failed: %v", err)
	}
	if fileOutAbs.(string) != "Guide content here" {
		t.Errorf("fileOutAbs = %q, want %q", fileOutAbs, "Guide content here")
	}

	// 5. Security rejections: .. traversal, outside absolute path, symlink escape, directory, oversized file.
	for _, tc := range []struct {
		name string
		path string
	}{
		{"parent traversal", "../secret.txt"},
		{"nested traversal", "references/../../secret.txt"},
		{"outside abs path", outsideFile},
		{"symlink escape", "escape.txt"},
		{"directory", "references"},
		{"oversized", "huge.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Use(ctx, `{"name":"my-skill","file":"`+tc.path+`"}`)
			if err == nil {
				t.Errorf("expected error for file %q, got nil", tc.path)
			}
		})
	}

	// 6. SecurityContext deny rule blocks both skill load and sub-file read.
	deniedCtx := tool.WithSecurityContext(ctx, &tool.SecurityContext{
		AgentName: "restricted",
		Rules: []tool.PermissionRule{
			{Action: "skill", Resource: "my-skill", Effect: tool.EffectDeny},
		},
	})
	if _, err := s.Use(deniedCtx, `{"name":"my-skill","file":"references/guide.md"}`); err == nil {
		t.Fatal("expected permission denial for skill sub-file read")
	}
}
