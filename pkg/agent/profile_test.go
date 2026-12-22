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

func TestParseAgentProfileAllowsSubagentActions(t *testing.T) {
	for _, action := range []string{"subagent", "subagent_spawn", "subagent_send", "subagent_inspect", "subagent_terminate", "bash_inspect", "bash_terminate"} {
		t.Run(action, func(t *testing.T) {
			content := []byte("---\npermissions:\n  - action: " + action + "\n    resource: '*'\n    effect: allow\n---\n")
			profile, err := ParseAgentProfile("subagents.md", content)
			if err != nil {
				t.Fatalf("ParseAgentProfile() error = %v", err)
			}
			if len(profile.Permissions) != 1 || profile.Permissions[0].Action != action {
				t.Fatalf("permissions = %#v; want action %q", profile.Permissions, action)
			}
		})
	}
}

func TestAgentSpecSecurityContextClonesParentChain(t *testing.T) {
	spec := newAgentSpec()
	grandparent := &tool.SecurityContext{Rules: []tool.PermissionRule{{Action: "read", Resource: "**", Effect: tool.EffectAllow}}}
	parent := &tool.SecurityContext{Rules: []tool.PermissionRule{{Action: "git", Resource: "status*", Effect: tool.EffectAllow}}, Parent: grandparent}
	original := &tool.SecurityContext{AgentName: "child", Rules: []tool.PermissionRule{{Action: "bash", Resource: "go test*", Effect: tool.EffectAllow}}, Parent: parent}
	spec.SetAgentProfile("child", "", original)
	original.Rules[0].Effect = tool.EffectDeny
	parent.Rules[0].Effect = tool.EffectDeny
	grandparent.Rules[0].Effect = tool.EffectDeny

	got := spec.SecurityContext()
	if got == nil || got.Parent == nil || got.Parent.Parent == nil {
		t.Fatalf("SecurityContext() lost parent chain: %#v", got)
	}
	if got.Rules[0].Effect != tool.EffectAllow || got.Parent.Rules[0].Effect != tool.EffectAllow || got.Parent.Parent.Rules[0].Effect != tool.EffectAllow {
		t.Fatalf("SetAgentProfile or SecurityContext did not clone parent rules: %#v", got)
	}
	if got.Parent == parent || got.Parent.Parent == grandparent {
		t.Fatal("agent spec retained an input parent pointer")
	}
	got.Parent.Rules[0].Effect = tool.EffectDeny
	if spec.SecurityContext().Parent.Rules[0].Effect != tool.EffectAllow {
		t.Fatal("SecurityContext() returned a mutable alias of stored parent rules")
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
