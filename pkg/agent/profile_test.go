package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestParseAgentProfile(t *testing.T) {
	profile, err := ParseAgentProfile("planner.md", []byte("---\ndescription: Planning\nmodel: openai/gpt-4o\npermissions:\n  - action: read\n    resource: docs/**\n    effect: allow\n---\n\nWrite careful plans.\n"))
	if err != nil {
		t.Fatalf("ParseAgentProfile() error = %v", err)
	}
	if profile.Name != "planner" || profile.Description != "Planning" || profile.Model != "openai/gpt-4o" || profile.Prompt != "Write careful plans." {
		t.Fatalf("profile = %#v", profile)
	}
	if len(profile.Permissions) != 1 || profile.Permissions[0] != (tool.PermissionRule{Action: "read", Resource: "docs/**", Effect: tool.EffectAllow}) {
		t.Fatalf("permissions = %#v", profile.Permissions)
	}
}

func TestParseAgentProfileReportsFieldLocationAndSnippet(t *testing.T) {
	_, err := ParseAgentProfile("bad.md", []byte("---\nunknown: true\n---\nprompt\n"))
	profileErr, ok := err.(*AgentProfileError)
	if !ok {
		t.Fatalf("error = %T %v, want *AgentProfileError", err, err)
	}
	if profileErr.Line != 2 || profileErr.Column != 1 {
		t.Fatalf("location = %d:%d, want 2:1", profileErr.Line, profileErr.Column)
	}
	diagnostic := profileErr.FormatDiagnostic()
	if !strings.Contains(diagnostic, "bad.md:2:1") || !strings.Contains(diagnostic, "2 | unknown: true") || !strings.Contains(diagnostic, "^") {
		t.Fatalf("diagnostic = %q", diagnostic)
	}
}

func TestParseAgentProfileValidatesPermissionFields(t *testing.T) {
	_, err := ParseAgentProfile("bad.md", []byte("---\npermissions:\n  - action: read\n    resource: docs/**\n    effect: permit\n---\nprompt\n"))
	profileErr, ok := err.(*AgentProfileError)
	if !ok || profileErr.Line != 5 || profileErr.Column < 1 {
		t.Fatalf("error = %#v, want effect error at line 5", err)
	}
}

func TestParseAgentProfilePointsToMalformedYAMLToken(t *testing.T) {
	_, err := ParseAgentProfile("broken.md", []byte("---\ndescription: \"unterminated\n---\nprompt\n"))
	profileErr, ok := err.(*AgentProfileError)
	if !ok || profileErr.Line != 2 || profileErr.Column != 14 {
		t.Fatalf("location = %#v, want 2:14", err)
	}
}

func TestDiscoverAgentProfilesProjectOverrideIncludesMalformedEntry(t *testing.T) {
	global := t.TempDir()
	project := t.TempDir()
	globalAgents := filepath.Join(global, "agents")
	projectAgents := filepath.Join(project, ".golemmus", "agents")
	if err := os.MkdirAll(globalAgents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projectAgents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalAgents, "planner.md"), []byte("---\ndescription: global\n---\nGlobal prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(projectAgents, "planner.md")
	if err := os.WriteFile(localPath, []byte("---\nunknown: local\n---\nLocal prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries := DiscoverAgentProfiles(globalAgents, projectAgents)
	if len(entries) != 1 || entries[0].Name != "planner" || entries[0].Err == nil || entries[0].Err.FilePath != localPath {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestDefaultAgentDirs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := filepath.Join(t.TempDir(), "project")
	dirs := DefaultAgentDirs(workDir)
	if len(dirs) != 2 || dirs[0] != filepath.Join(os.Getenv("HOME"), ".config", "golemmus", "agents") || dirs[1] != filepath.Join(workDir, ".golemmus", "agents") {
		t.Fatalf("DefaultAgentDirs() = %#v", dirs)
	}
}
