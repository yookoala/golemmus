package tool_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

type securityTestTool struct{ name string }

func (t securityTestTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: t.name}}
}
func (securityTestTool) Use(context.Context, string) (any, error) { return "used", nil }
func (securityTestTool) Describe(context.Context, string) string  { return "test" }

func TestSecurityContextRules(t *testing.T) {
	dir := t.TempDir()
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: dir,
		Rules: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "read", Resource: "docs/**", Effect: tool.EffectAllow},
			{Action: "git", Resource: "log*", Effect: tool.EffectAllow},
		},
	})

	if got := tool.SecurityContextFrom(ctx); got == nil || got.WorkDir != dir {
		t.Fatalf("SecurityContextFrom() = %#v", got)
	}
	for _, test := range []struct {
		name string
		path string
		want bool
	}{
		{"allowed nested path", filepath.Join(dir, "docs", "nested", "plan.md"), true},
		{"denied path", filepath.Join(dir, "src", "main.go"), false},
		{"traversal", filepath.Join(dir, "docs", "..", "secret"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := tool.CheckPathPermission(ctx, "read", test.path)
			if (err == nil) != test.want {
				t.Fatalf("CheckPathPermission() error = %v, want allowed %v", err, test.want)
			}
		})
	}
	if err := tool.CheckCommandPermission(ctx, "git", "  log   --oneline "); err != nil {
		t.Fatalf("allowed git log: %v", err)
	}
	if err := tool.CheckCommandPermission(ctx, "git", "push origin main"); err == nil {
		t.Fatal("git push was allowed")
	}
	commandCtx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{Rules: []tool.PermissionRule{
		{Action: "git", Resource: "*", Effect: tool.EffectDeny},
		{Action: "git", Resource: "show*", Effect: tool.EffectAllow},
	}})
	if err := tool.CheckCommandPermission(commandCtx, "git", "show HEAD:src/main.go"); err != nil {
		t.Fatalf("wildcard command with slash: %v", err)
	}
}

func TestNarrowSecurityContextInheritsAndNeverExpandsParentPermissions(t *testing.T) {
	workDir := t.TempDir()
	parent := &tool.SecurityContext{
		AgentName: "parent",
		WorkDir:   workDir,
		Rules: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "read", Resource: "**", Effect: tool.EffectAllow},
			{Action: "git", Resource: "status*", Effect: tool.EffectAllow},
		},
	}
	child := tool.NarrowSecurityContext(parent, "child", "", []tool.PermissionRule{
		{Action: "*", Resource: "*", Effect: tool.EffectAllow},
	})
	if child == nil || child.AgentName != "child" || child.WorkDir != workDir || child.Parent == nil {
		t.Fatalf("NarrowSecurityContext() = %#v; want child inheriting parent work directory and policy", child)
	}
	ctx := tool.WithSecurityContext(context.Background(), child)
	if tool.CanUseTool(ctx, "bash") {
		t.Fatal("child wildcard allow expanded the parent's denied tool permissions")
	}
	if err := tool.CheckPathPermission(ctx, "write_file", filepath.Join(workDir, "file.txt")); err == nil {
		t.Fatal("child wildcard allow expanded the parent's denied path permissions")
	}
	if err := tool.CheckCommandPermission(ctx, "git", "push origin main"); err == nil {
		t.Fatal("child wildcard allow expanded the parent's denied command permissions")
	}
	if !tool.CanUseTool(ctx, "read") {
		t.Fatal("child wildcard allow removed the parent's read permission")
	}
	if err := tool.CheckPathPermission(ctx, "read", filepath.Join(workDir, "notes.txt")); err != nil {
		t.Fatalf("inherited read permission denied: %v", err)
	}
	if err := tool.CheckCommandPermission(ctx, "git", "status --short"); err != nil {
		t.Fatalf("inherited git status permission denied: %v", err)
	}

	narrowed := tool.NarrowSecurityContext(parent, "narrowed", "", []tool.PermissionRule{
		{Action: "*", Resource: "*", Effect: tool.EffectAllow},
		{Action: "bash", Resource: "*", Effect: tool.EffectDeny},
		{Action: "read", Resource: "private/**", Effect: tool.EffectDeny},
		{Action: "git", Resource: "push*", Effect: tool.EffectDeny},
	})
	narrowedCtx := tool.WithSecurityContext(context.Background(), narrowed)
	if tool.CanUseTool(narrowedCtx, "bash") {
		t.Fatal("child deny rule did not narrow tool permissions")
	}
	if err := tool.CheckPathPermission(narrowedCtx, "read", filepath.Join(workDir, "private", "secret.txt")); err == nil {
		t.Fatal("child deny rule did not narrow path permissions")
	}
	if err := tool.CheckPathPermission(narrowedCtx, "read", filepath.Join(workDir, "public.txt")); err != nil {
		t.Fatalf("child deny rule also denied an allowed path: %v", err)
	}
	if err := tool.CheckCommandPermission(narrowedCtx, "git", "push origin main"); err == nil {
		t.Fatal("child deny rule did not narrow command permissions")
	}
	if err := tool.CheckCommandPermission(narrowedCtx, "git", "status --short"); err != nil {
		t.Fatalf("child deny rule also denied an allowed command: %v", err)
	}

	grandparent := &tool.SecurityContext{AgentName: "grandparent", Rules: []tool.PermissionRule{{Action: "read", Resource: "**", Effect: tool.EffectAllow}}}
	parent.Parent = grandparent
	childRules := []tool.PermissionRule{{Action: "read", Resource: "**", Effect: tool.EffectAllow}}
	deepChild := tool.NarrowSecurityContext(parent, "deep-child", "", childRules)
	parent.Rules[0].Effect = tool.EffectDeny
	grandparent.Rules[0].Effect = tool.EffectDeny
	childRules[0].Effect = tool.EffectDeny
	if deepChild.Rules[0].Effect != tool.EffectAllow || deepChild.Parent.Rules[0].Effect != tool.EffectDeny || deepChild.Parent.Parent.Rules[0].Effect != tool.EffectAllow {
		t.Fatalf("NarrowSecurityContext did not deep-copy rules and parent chain: %#v", deepChild)
	}
	if deepChild.Parent == parent || deepChild.Parent.Parent == grandparent {
		t.Fatal("NarrowSecurityContext retained an input parent pointer")
	}

	noRules := tool.NarrowSecurityContext(nil, "", "", nil)
	if noRules != nil {
		t.Fatalf("NarrowSecurityContext(nil, no rules) = %#v, want nil", noRules)
	}
}

func TestSubagentActionGroupMatchesSubagentTools(t *testing.T) {
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		Rules: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "subagent", Resource: "*", Effect: tool.EffectAllow},
		},
	})
	for _, name := range []string{"subagent_spawn", "subagent_send", "subagent_inspect", "subagent_terminate"} {
		if !tool.CanUseTool(ctx, name) {
			t.Errorf("CanUseTool(%q) = false; want subagent action group allow", name)
		}
	}
	if tool.CanUseTool(ctx, "bash") {
		t.Fatal("subagent action group allowed an unrelated tool")
	}

	shellCtx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		Rules: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "shell", Resource: "*", Effect: tool.EffectAllow},
		},
	})
	for _, name := range []string{"bash", "bash_inspect", "bash_terminate"} {
		if !tool.CanUseTool(shellCtx, name) {
			t.Errorf("CanUseTool(%q) = false; want shell action group allow", name)
		}
	}
	if tool.CanUseTool(shellCtx, "subagent_spawn") {
		t.Fatal("shell action group allowed an unrelated tool")
	}
}

func TestCheckPathPermissionBlocksSymlinkEscape(t *testing.T) {
	workDir := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(workDir, "outside")
	if err := os.Symlink(filepath.Join(outside, "child"), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: workDir,
		Rules:   []tool.PermissionRule{{Action: "read", Resource: "**", Effect: tool.EffectAllow}},
	})
	if err := tool.CheckPathPermission(ctx, "read", filepath.Join(link, "secret.txt")); err == nil {
		t.Fatal("symlink escape was allowed")
	}
	traversal := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "secret.txt"
	if err := tool.CheckPathPermission(ctx, "read", traversal); err == nil {
		t.Fatal("symlink followed by .. traversal was allowed")
	}
}

func TestCheckPathPermissionBlocksDanglingSymlinkEscape(t *testing.T) {
	workDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "not-created-yet")
	link := filepath.Join(workDir, "outside")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: workDir,
		Rules:   []tool.PermissionRule{{Action: "write_file", Resource: "**", Effect: tool.EffectAllow}},
	})
	if err := tool.CheckPathPermission(ctx, "write_file", link); err == nil {
		t.Fatal("dangling symlink escape was allowed")
	}
}

func TestRegistryFiltersAndRejectsDisallowedTools(t *testing.T) {
	registry := tool.NewRegistry(securityTestTool{"read"}, securityTestTool{"bash"})
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		Rules: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "read", Resource: "**", Effect: tool.EffectAllow},
		},
	})
	infos := registry.InfoForContext(ctx)
	if len(infos) != 1 || infos[0].Function.Name != "read" {
		t.Fatalf("InfoForContext() = %#v; want read only", infos)
	}
	if _, err := registry.UseWithDiagnostics(ctx, "bash", `{}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("disallowed tool error = %v", err)
	}
}

func TestFileToolsEnforcePathPermissions(t *testing.T) {
	workDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: workDir,
		Rules:   []tool.PermissionRule{{Action: "read", Resource: "**", Effect: tool.EffectAllow}},
	})
	if _, err := tool.NewReadFile().Use(ctx, `{"filename":`+quoteJSON(outside)+`}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("outside read error = %v", err)
	}
	writePath := filepath.Join(workDir, "blocked.txt")
	if _, err := tool.NewWriteFile().Use(ctx, `{"filename":`+quoteJSON(writePath)+`,"content":"no"}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("write without permission error = %v", err)
	}
	if _, err := os.Stat(writePath); !os.IsNotExist(err) {
		t.Fatalf("blocked write created file, stat error = %v", err)
	}
}

func TestGitAndFindToolsEnforceSubcommandPermissions(t *testing.T) {
	workDir := t.TempDir()
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: workDir,
		Rules: []tool.PermissionRule{
			{Action: "git", Resource: "*", Effect: tool.EffectDeny},
			{Action: "git", Resource: "log*", Effect: tool.EffectAllow},
			{Action: "read", Resource: "**", Effect: tool.EffectAllow},
		},
	})
	if _, err := tool.NewGitCmd().Use(ctx, `{"args":["push"]}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("git push error = %v", err)
	}
	if _, err := tool.NewFindCmd().Use(ctx, `{"args":[`+quoteJSON(workDir)+`,"-delete"]}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("find -delete error = %v", err)
	}
}

func TestToolsEnforceSecurityContextBeforeExecution(t *testing.T) {
	workDir := t.TempDir()
	path := filepath.Join(workDir, "target.txt")
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: workDir,
		Rules:   []tool.PermissionRule{{Action: "*", Resource: "*", Effect: tool.EffectDeny}},
	})
	tests := []struct {
		name  string
		tool  tool.Tool
		input string
	}{
		{"read", tool.NewReadFile(), `{"filename":` + quoteJSON(path) + `}`},
		{"write_file", tool.NewWriteFile(), `{"filename":` + quoteJSON(path) + `,"content":"x"}`},
		{"edit_file", tool.NewEditFile(), `{"filename":` + quoteJSON(path) + `,"old_text":"x","new_text":"y"}`},
		{"append_file", tool.NewAppendFile(), `{"filename":` + quoteJSON(path) + `,"text":"x"}`},
		{"delete_file", tool.NewDeleteFile(), `{"path":` + quoteJSON(path) + `}`},
		{"glob_search", tool.NewGlobSearch(), `{"pattern":` + quoteJSON(filepath.Join(workDir, "*.txt")) + `}`},
		{"grep", tool.NewGrepCmd(), `{"args":["needle",` + quoteJSON(path) + `]}`},
		{"find", tool.NewFindCmd(), `{"args":[` + quoteJSON(workDir) + `,"-name","*.txt"]}`},
		{"git", tool.NewGitCmd(), `{"args":["status"]}`},
		{"bash", tool.NewBashCmd(), `{"command":":"}`},
		{"skill", tool.NewSkill(), `{"name":"testing"}`},
		{"list_skills", tool.NewListSkills(), `{}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := test.tool.Use(ctx, test.input); err == nil || !strings.Contains(err.Error(), "not permitted") {
				t.Fatalf("Use() error = %v", err)
			}
		})
	}
}

func TestPlannerImplementerAndReviewerPolicies(t *testing.T) {
	workDir := t.TempDir()
	for _, policy := range []struct {
		name        string
		rules       []tool.PermissionRule
		allowWrite  bool
		allowGitLog bool
	}{
		{
			name: "planner",
			rules: []tool.PermissionRule{
				{Action: "*", Resource: "*", Effect: tool.EffectDeny},
				{Action: "read", Resource: "**", Effect: tool.EffectAllow},
				{Action: "edit", Resource: "docs/**", Effect: tool.EffectAllow},
				{Action: "git", Resource: "log*", Effect: tool.EffectAllow},
			},
			allowGitLog: true,
		},
		{
			name: "implementer",
			rules: []tool.PermissionRule{
				{Action: "*", Resource: "*", Effect: tool.EffectDeny},
				{Action: "read", Resource: "**", Effect: tool.EffectAllow},
				{Action: "write", Resource: "src/**", Effect: tool.EffectAllow},
				{Action: "git", Resource: "status*", Effect: tool.EffectAllow},
				{Action: "bash", Resource: "go test*", Effect: tool.EffectAllow},
			},
			allowWrite: true,
		},
		{
			name: "reviewer",
			rules: []tool.PermissionRule{
				{Action: "*", Resource: "*", Effect: tool.EffectDeny},
				{Action: "read", Resource: "**", Effect: tool.EffectAllow},
				{Action: "git", Resource: "log*", Effect: tool.EffectAllow},
				{Action: "git", Resource: "diff*", Effect: tool.EffectAllow},
				{Action: "git", Resource: "status*", Effect: tool.EffectAllow},
			},
			allowGitLog: true,
		},
	} {
		t.Run(policy.name, func(t *testing.T) {
			ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{AgentName: policy.name, WorkDir: workDir, Rules: policy.rules})
			if tool.CanUseTool(ctx, "read") != true || tool.CanUseTool(ctx, "bash") != (policy.name == "implementer") {
				t.Fatalf("unexpected tool visibility: read=%v bash=%v", tool.CanUseTool(ctx, "read"), tool.CanUseTool(ctx, "bash"))
			}
			writeErr := tool.CheckPathPermission(ctx, "write_file", filepath.Join(workDir, "src", "main.go"))
			if (writeErr == nil) != policy.allowWrite {
				t.Fatalf("write permission error = %v", writeErr)
			}
			gitErr := tool.CheckCommandPermission(ctx, "git", "log --oneline")
			if (gitErr == nil) != policy.allowGitLog {
				t.Fatalf("git log permission error = %v", gitErr)
			}
		})
	}
}

func quoteJSON(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

func TestCheckPathPermissionAllowsMountedFileAndDirAndEnforcesReadOnly(t *testing.T) {
	dirA := t.TempDir()
	dirExtra := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	someappDir := filepath.Join(homeDir, ".config", "someapp")
	if err := os.MkdirAll(someappDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fileCfg := filepath.Join(someappDir, "config.json")
	if err := os.WriteFile(fileCfg, []byte(`{"theme":"dark"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	siblingCfg := filepath.Join(someappDir, "other.json")
	if err := os.WriteFile(siblingCfg, []byte(`{"other":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	allowed := []tool.AllowedPath{
		{Path: fileCfg, ReadOnly: true},
		{Path: dirExtra, ReadOnly: false},
	}

	// 1. Default mode (Rules == nil)
	defaultCtx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		AgentName:    "coder",
		WorkDir:      dirA,
		AllowedPaths: allowed,
	})
	if err := tool.CheckPathPermission(defaultCtx, "read", fileCfg); err != nil {
		t.Fatalf("default mode read on mounted ro file failed: %v", err)
	}
	for _, mutatingTool := range []string{"write_file", "edit_file", "append_file", "delete_file"} {
		err := tool.CheckPathPermission(defaultCtx, mutatingTool, fileCfg)
		if err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("default mode %s on ro file = %v, want read-only error", mutatingTool, err)
		}
	}
	if err := tool.CheckPathPermission(defaultCtx, "write_file", filepath.Join(dirExtra, "data.txt")); err != nil {
		t.Fatalf("default mode write in rw dirExtra failed: %v", err)
	}

	// 2. Profile-rule mode (allow read **, allow write **, deny write **/secret.txt)
	profileSC := &tool.SecurityContext{
		AgentName:    "implementer",
		WorkDir:      dirA,
		AllowedPaths: allowed,
		Rules: []tool.PermissionRule{
			{Action: "read", Resource: "**", Effect: tool.EffectAllow},
			{Action: "write", Resource: "**", Effect: tool.EffectAllow},
			{Action: "write", Resource: "**/secret.txt", Effect: tool.EffectDeny},
		},
	}
	profileCtx := tool.WithSecurityContext(context.Background(), profileSC)

	if err := tool.CheckPathPermission(profileCtx, "read", fileCfg); err != nil {
		t.Fatalf("profile mode read on mounted ro file failed: %v", err)
	}
	for _, mutatingTool := range []string{"write_file", "edit_file", "append_file", "delete_file"} {
		err := tool.CheckPathPermission(profileCtx, mutatingTool, fileCfg)
		if err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("profile mode %s on ro file = %v, want read-only error", mutatingTool, err)
		}
	}
	if err := tool.CheckPathPermission(profileCtx, "read", filepath.Join(dirExtra, "sub", "notes.md")); err != nil {
		t.Fatalf("profile mode read inside dirExtra failed: %v", err)
	}
	if err := tool.CheckPathPermission(profileCtx, "write_file", filepath.Join(dirExtra, "sub", "notes.md")); err != nil {
		t.Fatalf("profile mode write inside dirExtra failed: %v", err)
	}
	if err := tool.CheckPathPermission(profileCtx, "read", siblingCfg); err == nil {
		t.Fatalf("profile mode read on unmounted sibling %s was allowed", siblingCfg)
	}
	if err := tool.CheckPathPermission(profileCtx, "write_file", siblingCfg); err == nil {
		t.Fatalf("profile mode write on unmounted sibling %s was allowed", siblingCfg)
	}
	if err := tool.CheckPathPermission(profileCtx, "write_file", filepath.Join(dirExtra, "secret.txt")); err == nil {
		t.Fatal("profile mode write on dirExtra/secret.txt bypassed EffectDeny")
	}
	if err := tool.CheckPathPermission(profileCtx, "write_file", filepath.Join(dirExtra, "nested", "secret.txt")); err == nil {
		t.Fatal("profile mode write on dirExtra/nested/secret.txt bypassed EffectDeny")
	}

	// 3. NarrowSecurityContext inherits AllowedPaths and preserves ReadOnly enforcement
	childSC := tool.NarrowSecurityContext(profileSC, "subagent", "", []tool.PermissionRule{
		{Action: "read", Resource: "**", Effect: tool.EffectAllow},
		{Action: "write", Resource: "**", Effect: tool.EffectAllow},
	})
	childCtx := tool.WithSecurityContext(context.Background(), childSC)
	if err := tool.CheckPathPermission(childCtx, "read", fileCfg); err != nil {
		t.Fatalf("narrowed child read on mounted ro file failed: %v", err)
	}
	if err := tool.CheckPathPermission(childCtx, "write_file", fileCfg); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("narrowed child write on mounted ro file = %v, want read-only error", err)
	}
	if err := tool.CheckPathPermission(childCtx, "read", siblingCfg); err == nil {
		t.Fatal("narrowed child read on unmounted sibling was allowed")
	}
}

func TestCanUseToolMCPActionGroupAndGlobs(t *testing.T) {
	// Deny all MCP tools via "mcp" action group, then allow only github server tools.
	sc := &tool.SecurityContext{
		AgentName: "worker",
		Rules: []tool.PermissionRule{
			{Action: "mcp", Resource: "*", Effect: tool.EffectDeny},
			{Action: "mcp__github__*", Resource: "*", Effect: tool.EffectAllow},
		},
	}
	ctx := tool.WithSecurityContext(context.Background(), sc)

	if !tool.CanUseTool(ctx, "read") {
		t.Fatal("builtin tool read should still be permitted")
	}
	if tool.CanUseTool(ctx, "mcp__docs__search") {
		t.Fatal("mcp__docs__search should be denied by mcp action group rule")
	}
	if !tool.CanUseTool(ctx, "mcp__github__list_issues") {
		t.Fatal("mcp__github__list_issues should be allowed by mcp__github__* rule")
	}

	// Child context cannot widen parent's mcp deny.
	childSC := tool.NarrowSecurityContext(sc, "subagent", "", []tool.PermissionRule{
		{Action: "mcp", Resource: "*", Effect: tool.EffectAllow},
	})
	childCtx := tool.WithSecurityContext(context.Background(), childSC)
	if tool.CanUseTool(childCtx, "mcp__docs__search") {
		t.Fatal("child context must not widen parent's mcp deny")
	}
	if !tool.CanUseTool(childCtx, "mcp__github__list_issues") {
		t.Fatal("child context should keep parent-allowed mcp__github__list_issues")
	}
}
