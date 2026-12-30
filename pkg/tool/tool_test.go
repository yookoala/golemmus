package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

type resultTool struct {
	output any
	err    error
}

type recordingToolExecutor struct {
	called []string
	result tool.ToolExecutionResult
	err    error
}

func (executor *recordingToolExecutor) ExecuteWorkspaceTool(_ context.Context, name, _ string) (tool.ToolExecutionResult, error) {
	executor.called = append(executor.called, name)
	return executor.result, executor.err
}

func (stub resultTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: "result"}}
}

func (stub resultTool) Describe(context.Context, string) string {
	return "Return a test result"
}

func (stub resultTool) Use(context.Context, string) (any, error) {
	return stub.output, stub.err
}

func TestRegistryOutput(t *testing.T) {
	tests := []struct {
		name   string
		output any
		want   string
	}{
		{name: "string", output: "plain text", want: "plain text"},
		{name: "empty string", output: "", want: ""},
		{name: "JSON string unchanged", output: `{"ok":true}`, want: `{"ok":true}`},
		{name: "object", output: map[string]any{"ok": true}, want: `{"ok":true}`},
		{name: "struct", output: struct {
			Count int `json:"count"`
		}{Count: 2}, want: `{"count":2}`},
		{name: "array", output: []int{1, 2}, want: `[1,2]`},
		{name: "number", output: 42, want: "42"},
		{name: "boolean", output: false, want: "false"},
		{name: "nil", output: nil, want: "null"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := tool.NewRegistry(resultTool{output: test.output})
			output, err := registry.Use(context.Background(), "result", "{}")
			if err != nil || output != test.want {
				t.Fatalf("Use() = %q, %v; want %q, nil", output, err, test.want)
			}
		})
	}
}

func TestRegistryRoutesOnlyWorkspaceToolsToExecutor(t *testing.T) {
	workspaceNames := []string{"read", "write_file", "edit_file", "append_file", "delete_file", "glob_search", "find", "grep", "git", "bash"}
	registered := tool.AllTools()
	registered = append(registered,
		tool.NewListSkills(),
		resultTool{output: "local model", err: nil},
	)
	// Give the custom harness tool its intended registry name.
	registered[len(registered)-1] = namedResultTool{name: "golemmus_models", output: "local model"}
	registry := tool.NewRegistry(registered...)
	executor := &recordingToolExecutor{result: tool.ToolExecutionResult{Status: "success", Raw: "remote result"}}
	registry.SetExecutor(executor)

	for _, name := range workspaceNames {
		output, err := registry.Use(context.Background(), name, `{}`)
		if err != nil {
			t.Fatalf("Use(%q) = %q, %v", name, output, err)
		}
		if name == "read" || name == "glob_search" || name == "delete_file" {
			if output != "remote result" {
				t.Fatalf("Use(%q) = %q; want raw remote result", name, output)
			}
		} else if !strings.Contains(output, `"status":"success"`) {
			t.Fatalf("Use(%q) = %q; want success response", name, output)
		}
	}
	if len(executor.called) != len(workspaceNames) {
		t.Fatalf("executor calls = %v; want %d workspace calls", executor.called, len(workspaceNames))
	}
	for _, name := range []string{"list_skills", "golemmus_models"} {
		output, err := registry.Use(context.Background(), name, `{}`)
		if err != nil {
			t.Fatalf("local tool %q: %v", name, err)
		}
		if name == "golemmus_models" && output != "local model" {
			t.Fatalf("local tool output = %q", output)
		}
	}
	if len(executor.called) != len(workspaceNames) {
		t.Fatalf("non-workspace tool was routed: %v", executor.called)
	}
	if !tool.IsWorkspaceTool("bash") || tool.IsWorkspaceTool("list_skills") || tool.IsWorkspaceTool("golemmus_models") {
		t.Fatal("IsWorkspaceTool returned incorrect classifications")
	}
}

func TestRegistryExecutorErrorSemanticsAndPermissionCheck(t *testing.T) {
	registry := tool.NewRegistry(tool.NewReadFile())
	executor := &recordingToolExecutor{result: tool.ToolExecutionResult{Status: "error", Message: "missing", Stdout: "partial", Stderr: "diagnostic"}}
	registry.SetExecutor(executor)
	output, err := registry.Use(context.Background(), "read", `{}`)
	if err != nil {
		t.Fatalf("tool-level error propagated: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(output), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["status"] != "error" || payload["error"] != "missing" || payload["stdout"] != "partial" || payload["stderr"] != "diagnostic" {
		t.Fatalf("unexpected tool error payload: %s", output)
	}

	transportErr := errors.New("connection lost")
	executor.err = transportErr
	output, err = registry.UseWithDiagnostics(context.Background(), "read", `{}`)
	if !errors.Is(err, transportErr) || !strings.Contains(output, "connection lost") {
		t.Fatalf("transport error = %q, %v", output, err)
	}

	before := len(executor.called)
	denied := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{Rules: []tool.PermissionRule{
		{Action: "read", Resource: "*", Effect: tool.EffectDeny},
	}})
	_, err = registry.UseWithDiagnostics(denied, "read", `{}`)
	if err == nil || len(executor.called) != before {
		t.Fatalf("permission denied request reached executor: calls %d -> %d, err %v", before, len(executor.called), err)
	}
}

type namedResultTool struct {
	name   string
	output any
}

func (stub namedResultTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{Name: stub.name}}
}
func (stub namedResultTool) Describe(context.Context, string) string  { return "local" }
func (stub namedResultTool) Use(context.Context, string) (any, error) { return stub.output, nil }

func TestResponseJSON(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{"empty success", tool.SuccessResponse{}, `{"status":"success"}`},
		{"message success", tool.SuccessResponse{Message: "file created"}, `{"status":"success","message":"file created"}`},
		{"command success", tool.SuccessResponse{Stdout: "matched.txt\n"}, `{"status":"success","stdout":"matched.txt\n"}`},
		{"escaped message", tool.SuccessResponse{Message: "quoted \"path\"\n"}, `{"status":"success","message":"quoted \"path\"\n"}`},
		{"empty error streams", tool.ErrorResponse{Message: "failed"}, `{"status":"error","error":"failed"}`},
		{"error with streams", tool.ErrorResponse{Message: "failed", Stdout: "partial", Stderr: "diagnostic"}, `{"status":"error","error":"failed","stdout":"partial","stderr":"diagnostic"}`},
		{"escaped error", tool.ErrorResponse{Message: "quoted \"path\"\n"}, `{"status":"error","error":"quoted \"path\"\n"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := json.Marshal(test.value)
			if err != nil || string(encoded) != test.want {
				t.Fatalf("Marshal() = %s, %v; want %s", encoded, err, test.want)
			}
		})
	}
}

func TestRegistryEmptyCommandOutputIsJSON(t *testing.T) {
	registry := tool.NewRegistry(tool.NewBashCmd())
	output, err := registry.Use(context.Background(), "bash", `{"command":":"}`)
	if err != nil {
		t.Fatalf("Use() error = %v", err)
	}
	if output != `{"status":"success"}` || !json.Valid([]byte(output)) {
		t.Fatalf("Use() = %q; want nonempty success JSON", output)
	}
}

func TestRegistryErrorResponse(t *testing.T) {
	message := "invalid \"path\"\ntry again"
	response := tool.ErrorResponse{Message: message}
	ordinary := errors.New("execution failed")
	tests := []struct {
		name    string
		err     error
		message string
		handled bool
	}{
		{name: "value", err: response, message: message, handled: true},
		{name: "pointer", err: &response, message: message, handled: true},
		{name: "wrapped value", err: fmt.Errorf("wrapper: %w", response), message: message, handled: true},
		{name: "wrapped pointer", err: fmt.Errorf("wrapper: %w", &response), message: message, handled: true},
		{name: "ordinary", err: ordinary, message: ordinary.Error()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := tool.NewRegistry(resultTool{output: "ignored", err: test.err})
			output, err := registry.Use(context.Background(), "result", "{}")
			if test.handled && err != nil {
				t.Fatalf("handled error propagated: %v", err)
			}
			if !test.handled && !errors.Is(err, test.err) {
				t.Fatalf("error = %v; want %v", err, test.err)
			}
			var payload struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			}
			if err := json.Unmarshal([]byte(output), &payload); err != nil {
				t.Fatalf("invalid error JSON: %v", err)
			}
			if payload.Status != "error" || payload.Error != test.message {
				t.Fatalf("unexpected error response: %s", output)
			}
		})
	}
}

func TestRegistryDiagnosticsDistinguishErrorsFromFileContents(t *testing.T) {
	for _, test := range []struct {
		name      string
		stub      resultTool
		wantError bool
	}{
		{"error-shaped file contents", resultTool{output: `{"status":"error","error":"ordinary file contents"}`}, false},
		{"handled input error", resultTool{err: tool.ErrorResponse{Message: "invalid input"}}, true},
		{"ordinary execution error", resultTool{err: errors.New("execution failed")}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := tool.NewRegistry(test.stub)
			output, err := registry.UseWithDiagnostics(context.Background(), "result", "{}")
			if (err != nil) != test.wantError || !json.Valid([]byte(output)) {
				t.Fatalf("diagnostics = %q, %v", output, err)
			}
		})
	}
}

func TestRegistryHandlesToolInputErrors(t *testing.T) {
	registry := tool.NewRegistry(tool.AllToolsWithSkills(nil)...)
	for _, name := range []string{
		"append_file",
		"bash",
		"delete_file",
		"find",
		"git",
		"glob_search",
		"grep",
		"list_skills",
		"read",
		"edit_file",
		"skill",
		"write_file",
	} {
		t.Run(name, func(t *testing.T) {
			output, err := registry.Use(context.Background(), name, "{")
			if err != nil {
				t.Fatalf("Use() propagated input error: %v", err)
			}
			var payload struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			}
			if err := json.Unmarshal([]byte(output), &payload); err != nil {
				t.Fatalf("invalid error JSON: %v", err)
			}
			if payload.Status != "error" || payload.Error == "" {
				t.Fatalf("unexpected error response: %s", output)
			}
		})
	}
}

func TestRegistryEncodingError(t *testing.T) {
	registry := tool.NewRegistry(resultTool{output: make(chan int)})
	output, err := registry.Use(context.Background(), "result", "{}")
	var encodingError *json.UnsupportedTypeError
	if !errors.As(err, &encodingError) {
		t.Fatalf("error = %v; want JSON encoding error", err)
	}
	var payload struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if decodeErr := json.Unmarshal([]byte(output), &payload); decodeErr != nil {
		t.Fatalf("invalid error JSON: %v", decodeErr)
	}
	if payload.Status != "error" || payload.Error != err.Error() {
		t.Fatalf("unexpected error response: %s", output)
	}
}

// TestToolInterfaceImplementations ensures all tools implement tool.Tool interface.
func TestToolInterfaceImplementations(t *testing.T) {
	// Compile-time interface assertion
	var _ []tool.Tool = []tool.Tool{
		tool.NewReadFile(),
		tool.NewAppendFile(),
		tool.NewEditFile(),
		tool.NewWriteFile(),
		tool.NewDeleteFile(),
		tool.NewGitCmd(),
		tool.NewFindCmd(),
		tool.NewGrepCmd(),
		tool.NewGlobSearch(),
		tool.NewBashCmd(),
	}

	tools := tool.AllTools()
	if want, have := 10, len(tools); want != have {
		t.Fatalf("expected %d default tools, got %d", want, have)
	}
	if want, have := 10, len(tool.DefaultTools()); want != have {
		t.Fatalf("expected %d DefaultTools, got %d", want, have)
	}
}

func TestToolDescriptions(t *testing.T) {
	tests := []struct {
		name         string
		tool         tool.Tool
		validInput   string
		validWant    string
		invalidInput string
		invalidWant  string
	}{
		{"read file", tool.NewReadFile(), `{"filename":"notes.txt"}`, `Read file "notes.txt"`, `{}`, "Read file without filename"},
		{"append file", tool.NewAppendFile(), `{"filename":"notes.txt","text":"hi"}`, `Append 2 bytes to file "notes.txt"`, `{}`, "Append file without filename"},
		{"bounded read", tool.NewReadFile(), `{"filename":"notes.txt","start_line":3,"end_line":4}`, `Read file "notes.txt" from line 3 through line 4`, `{}`, "Read file without filename"},
		{"read start", tool.NewReadFile(), `{"filename":"notes.txt","start_line":3}`, `Read file "notes.txt" starting at line 3`, `{}`, "Read file without filename"},
		{"read end", tool.NewReadFile(), `{"filename":"notes.txt","end_line":4}`, `Read file "notes.txt" through line 4`, `{}`, "Read file without filename"},
		{"edit", tool.NewEditFile(), `{"filename":"notes.txt","old_text":"old","new_text":"new"}`, `Replace 3 bytes with 3 bytes in file "notes.txt"`, `{}`, "Edit file without filename"},
		{"write file", tool.NewWriteFile(), `{"filename":"notes.txt","content":"hello"}`, `Write 5 bytes into file "notes.txt"`, `{}`, "Write file without filename. Raw request input: {}"},
		{"delete file", tool.NewDeleteFile(), `{"path":"notes.txt"}`, `Delete file "notes.txt"`, `{}`, "Delete file without path"},
		{"git command", tool.NewGitCmd(), `{"args":["status","--short"]}`, `Run git command "git status --short"`, `{}`, "Run git command without arguments"},
		{"find command", tool.NewFindCmd(), `{"args":[".","-name","*.go"]}`, `Run find command "find . -name *.go"`, `{}`, "Run find command without arguments"},
		{"grep command", tool.NewGrepCmd(), `{"args":["TODO","notes.txt"]}`, `Run grep command "grep TODO notes.txt"`, `{}`, "Run grep command without arguments"},
		{"glob search", tool.NewGlobSearch(), `{"pattern":"*.go"}`, `Search files matching "*.go"`, `{}`, "Search files without pattern"},
		{"bash command", tool.NewBashCmd(), `{"command":"pwd"}`, `Run bash command`, `{}`, "Run bash command without command"},
		{"list skills", tool.NewListSkills(), `{}`, "List available skills", `{`, "List available skills"},
		{"skill", tool.NewSkill(), `{"name":"testing"}`, `Use skill "testing"`, `{}`, "Use skill without name"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.tool.Describe(context.Background(), test.validInput); got != test.validWant {
				t.Errorf("Describe(%s) = %q, want %q", test.validInput, got, test.validWant)
			}
			if got := test.tool.Describe(context.Background(), test.invalidInput); got != test.invalidWant {
				t.Errorf("Describe(%s) = %q, want %q", test.invalidInput, got, test.invalidWant)
			}
		})
	}
}

func TestRegistry(t *testing.T) {
	reg := tool.NewRegistry(tool.AllTools()...)

	if want, have := 10, len(reg.Tools()); want != have {
		t.Errorf("expected %d tools registered, got %d", want, have)
	}

	tl, ok := reg.Get("read")
	if !ok || tl == nil {
		t.Fatalf("expected to get read tool")
	}
	if edit, ok := reg.Get("edit_file"); !ok || edit == nil {
		t.Fatal("expected edit_file tool")
	}
	for _, oldName := range []string{"read_file", "read_file_segment", "edit", "replace_in_file"} {
		if _, ok := reg.Get(oldName); ok {
			t.Fatalf("old tool %q remains registered", oldName)
		}
	}

	infos := reg.Info()
	if want, have := 10, len(infos); want != have {
		t.Errorf("expected %d tool infos, got %d", want, have)
	}

	ctx := context.Background()
	dir := t.TempDir()
	filePath := filepath.Join(dir, "reg_test.txt")
	_, err := reg.Use(ctx, "write_file", fmt.Sprintf(`{"filename":%q,"content":"from registry"}`, filePath))
	if err != nil {
		t.Fatalf("reg.Use write_file failed: %v", err)
	}

	out, err := reg.Use(ctx, "read", fmt.Sprintf(`{"filename":%q}`, filePath))
	if err != nil {
		t.Fatalf("reg.Use read failed: %v", err)
	}
	if out != "from registry" {
		t.Errorf("got %q, want 'from registry'", out)
	}

	_, err = reg.Use(ctx, "unknown_tool", `{}`)
	if err == nil {
		t.Errorf("expected error for unknown tool")
	}
}

func toolNames(infos []llms.Tool) []string {
	names := make([]string, len(infos))
	for i, info := range infos {
		if info.Function != nil {
			names[i] = info.Function.Name
		}
	}
	return names
}

func TestRegistryLazyLoadingOrderingAndPrefixStability(t *testing.T) {
	reg := tool.NewRegistry()
	reg.RegisterWithOptions(namedResultTool{name: "read", output: "r"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "bash", output: "b"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "git", output: "g"}, tool.WithDeferred(true), tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "find", output: "f"}, tool.WithDeferred(true), tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "subagent_spawn", output: "s"}, tool.WithDeferred(true), tool.WithSource("subagent"))
	reg.Register(namedResultTool{name: tool.ToolSearchName, output: "{}"})

	ctx := context.Background()

	// Lazy loading off: all non-search tools returned sorted; tool_search omitted.
	gotOff := toolNames(reg.InfoForContext(ctx))
	wantOff := []string{"bash", "find", "git", "read", "subagent_spawn"}
	if !reflect.DeepEqual(gotOff, wantOff) {
		t.Fatalf("lazy off InfoForContext = %v, want %v", gotOff, wantOff)
	}

	// Enable lazy loading: sorted eager tools + tool_search.
	reg.SetLazyLoading(true)
	prefix0 := toolNames(reg.InfoForContext(ctx))
	want0 := []string{"bash", "read", tool.ToolSearchName}
	if !reflect.DeepEqual(prefix0, want0) {
		t.Fatalf("lazy on initial InfoForContext = %v, want %v", prefix0, want0)
	}

	// Activate subagent_spawn then find: appended in activation order, preserving prefix.
	activated := reg.Activate(ctx, "subagent_spawn", "read", "unknown")
	if !reflect.DeepEqual(activated, []string{"subagent_spawn"}) {
		t.Fatalf("Activate #1 = %v, want [subagent_spawn]", activated)
	}
	prefix1 := toolNames(reg.InfoForContext(ctx))
	want1 := []string{"bash", "read", tool.ToolSearchName, "subagent_spawn"}
	if !reflect.DeepEqual(prefix1, want1) {
		t.Fatalf("after Activate #1 InfoForContext = %v, want %v", prefix1, want1)
	}
	if !reflect.DeepEqual(prefix1[:len(prefix0)], prefix0) {
		t.Fatalf("prefix broken: %v is not prefix of %v", prefix0, prefix1)
	}

	// Re-activating subagent_spawn is idempotent and does not duplicate or reorder.
	activated2 := reg.Activate(ctx, "subagent_spawn", "find")
	if !reflect.DeepEqual(activated2, []string{"find"}) {
		t.Fatalf("Activate #2 = %v, want [find]", activated2)
	}
	prefix2 := toolNames(reg.InfoForContext(ctx))
	want2 := []string{"bash", "read", tool.ToolSearchName, "subagent_spawn", "find"}
	if !reflect.DeepEqual(prefix2, want2) {
		t.Fatalf("after Activate #2 InfoForContext = %v, want %v", prefix2, want2)
	}
	if !reflect.DeepEqual(prefix2[:len(prefix1)], prefix1) {
		t.Fatalf("prefix broken: %v is not prefix of %v", prefix1, prefix2)
	}
	if !reg.IsLoaded("find") || !reg.IsLoaded("subagent_spawn") || reg.IsLoaded("git") {
		t.Fatalf("unexpected IsLoaded state: loaded=%v", reg.LoadedTools())
	}
}

func TestRegistryToolSearchOmittedWhenNoPermittedDeferred(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(namedResultTool{name: "read", output: "r"})
	reg.RegisterWithOptions(namedResultTool{name: "bash", output: "b"}, tool.WithDeferred(true))
	reg.Register(namedResultTool{name: tool.ToolSearchName, output: "{}"})
	reg.SetLazyLoading(true)

	// Deny bash: 0 permitted deferred tools -> tool_search must be omitted.
	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		Rules: []tool.PermissionRule{
			{Action: "bash", Resource: "*", Effect: tool.EffectDeny},
		},
	})
	got := toolNames(reg.InfoForContext(ctx))
	if !reflect.DeepEqual(got, []string{"read"}) {
		t.Fatalf("InfoForContext with 0 permitted deferred = %v, want [read]", got)
	}
	if deferred := reg.DeferredNamesForContext(ctx); len(deferred) != 0 {
		t.Fatalf("DeferredNamesForContext = %v, want empty", deferred)
	}
	if activated := reg.Activate(ctx, "bash"); len(activated) != 0 || reg.IsLoaded("bash") {
		t.Fatalf("denied tool was activated: %v", activated)
	}
}

func TestRegistryDirectCallAutoActivatesPermittedDeferredTool(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(namedResultTool{name: "read", output: "r"})
	reg.RegisterWithOptions(namedResultTool{name: "git", output: "git ok"}, tool.WithDeferred(true))
	reg.Register(namedResultTool{name: tool.ToolSearchName, output: "{}"})
	reg.SetLazyLoading(true)

	// Denied direct call must NOT auto-activate.
	deniedCtx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		Rules: []tool.PermissionRule{
			{Action: "git", Resource: "*", Effect: tool.EffectDeny},
		},
	})
	if _, _, err := reg.UseWithOutcome(deniedCtx, "git", `{}`); err == nil {
		t.Fatal("expected error for denied deferred tool")
	}
	if reg.IsLoaded("git") {
		t.Fatal("denied deferred tool should not be auto-activated")
	}

	// Permitted direct call auto-activates and executes.
	out, _, err := reg.UseWithOutcome(context.Background(), "git", `{}`)
	if err != nil || out != "git ok" {
		t.Fatalf("UseWithOutcome(git) = %q, %v; want 'git ok', nil", out, err)
	}
	if !reg.IsLoaded("git") {
		t.Fatal("permitted deferred tool should be auto-activated on direct call")
	}
	got := toolNames(reg.InfoForContext(context.Background()))
	want := []string{"read", tool.ToolSearchName, "git"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("InfoForContext after auto-activate = %v, want %v", got, want)
	}
}

func TestRegistryApplyDeferralPolicy(t *testing.T) {
	reg := tool.NewRegistry()
	reg.RegisterWithOptions(namedResultTool{name: "read", output: "r"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "bash", output: "b"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "git", output: "g"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "mcp__github__list_issues", output: "i"}, tool.WithSource("mcp:github"))
	reg.Register(namedResultTool{name: tool.ToolSearchName, output: "{}"})

	reg.ApplyDeferralPolicy(tool.DeferralPolicy{
		DefaultDeferred: map[string]bool{
			"git":                      true,
			"mcp__github__list_issues": true,
		},
		Defer:      []string{"bash", tool.ToolSearchName},
		AlwaysLoad: []string{"mcp__github__*"},
	})

	check := func(name string, want bool) {
		t.Helper()
		m, ok := reg.Meta(name)
		if !ok {
			t.Fatalf("missing meta for %s", name)
		}
		if m.Deferred != want {
			t.Errorf("Meta(%q).Deferred = %v, want %v", name, m.Deferred, want)
		}
	}
	check("read", false)
	check("bash", true)
	check("git", true)
	check("mcp__github__list_issues", false)
	check(tool.ToolSearchName, false)
}

func TestRegistryConcurrentLazyLoadingRace(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(namedResultTool{name: "read", output: "r"})
	reg.Register(namedResultTool{name: tool.ToolSearchName, output: "{}"})
	for i := 0; i < 20; i++ {
		reg.RegisterWithOptions(
			namedResultTool{name: fmt.Sprintf("tool_%02d", i), output: "ok"},
			tool.WithDeferred(true),
		)
	}
	reg.SetLazyLoading(true)

	ctx := context.Background()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				name := fmt.Sprintf("tool_%02d", (i+id)%20)
				reg.Activate(ctx, name)
				_ = reg.InfoForContext(ctx)
				_ = reg.DeferredNamesForContext(ctx)
				_ = reg.IsLoaded(name)
				_ = reg.LoadedTools()
			}
		}(g)
	}
	wg.Wait()

	loaded := reg.LoadedTools()
	if len(loaded) != 20 {
		t.Fatalf("len(LoadedTools) = %d, want 20", len(loaded))
	}
	seen := make(map[string]bool, len(loaded))
	for _, name := range loaded {
		if seen[name] {
			t.Fatalf("duplicate tool %q in LoadedTools", name)
		}
		seen[name] = true
	}
}

func TestRegistryUnregisterBySourcePreservesLoadedOrder(t *testing.T) {
	reg := tool.NewRegistry()
	reg.RegisterWithOptions(namedResultTool{name: "read", output: "ok"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "git", output: "ok"}, tool.WithDeferred(true), tool.WithSource("builtin"))
	reg.RegisterWithOptions(namedResultTool{name: "mcp__gh__issues", output: "ok"}, tool.WithDeferred(true), tool.WithSource("mcp:gh"))
	reg.RegisterWithOptions(namedResultTool{name: "mcp__docs__search", output: "ok"}, tool.WithDeferred(true), tool.WithSource("mcp:docs"))
	reg.RegisterWithOptions(namedResultTool{name: "find", output: "ok"}, tool.WithDeferred(true), tool.WithSource("builtin"))
	reg.SetLazyLoading(true)

	ctx := context.Background()
	reg.Activate(ctx, "git", "mcp__gh__issues", "mcp__docs__search", "find")

	removed := reg.UnregisterBySource("mcp:gh")
	if removed != 1 {
		t.Fatalf("UnregisterBySource(mcp:gh) = %d, want 1", removed)
	}
	if _, ok := reg.Get("mcp__gh__issues"); ok {
		t.Fatal("mcp__gh__issues should have been removed")
	}
	if reg.IsLoaded("mcp__gh__issues") {
		t.Fatal("mcp__gh__issues should not remain in loaded set")
	}
	gotOrder := reg.LoadedTools()
	wantOrder := []string{"git", "mcp__docs__search", "find"}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("LoadedTools() = %v, want %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("LoadedTools()[%d] = %q, want %q (full: %v)", i, gotOrder[i], wantOrder[i], gotOrder)
		}
	}

	// UnregisterBySourcePrefix clears remaining mcp: tools while keeping builtin order intact.
	removed = reg.UnregisterBySourcePrefix("mcp:")
	if removed != 1 {
		t.Fatalf("UnregisterBySourcePrefix(mcp:) = %d, want 1", removed)
	}
	gotOrder = reg.LoadedTools()
	if len(gotOrder) != 2 || gotOrder[0] != "git" || gotOrder[1] != "find" {
		t.Fatalf("LoadedTools() after prefix unregister = %v, want [git find]", gotOrder)
	}

	// Unregister removes only the named tool and preserves relative order.
	reg.RegisterWithOptions(namedResultTool{name: "extra", output: "ok"}, tool.WithDeferred(true))
	reg.Activate(ctx, "extra")
	if n := reg.Unregister("find"); n != 1 {
		t.Fatalf("Unregister(find) = %d, want 1", n)
	}
	gotOrder = reg.LoadedTools()
	if len(gotOrder) != 2 || gotOrder[0] != "git" || gotOrder[1] != "extra" {
		t.Fatalf("LoadedTools() after Unregister(find) = %v, want [git extra]", gotOrder)
	}
}
