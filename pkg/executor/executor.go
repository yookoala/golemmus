package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/tool"
)

const (
	KindLocal        = "local"
	KindRemote       = "remote"
	KindLightSandbox = "light_sandbox"
)

// MountSpec describes a 1:1 host-to-sandbox path mount.
type MountSpec struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

func (m MountSpec) Format() string {
	if m.ReadOnly {
		return m.Path + " (ro)"
	}
	return m.Path
}

// Identity describes a local, remote, or sandboxed tool execution environment.
type Identity struct {
	ID         string
	Label      string
	Kind       string
	IsRemote   bool
	Host       string
	User       string
	KeyFile    string
	Nickname   string
	OS         string
	Arch       string
	WorkDir    string
	SourceType string
	Source     string
	Mounts     []MountSpec
}

func (i Identity) UsesExecutorBridge() bool {
	return i.IsRemote || i.Kind == KindLightSandbox
}

// SecuritySnapshot is the JSON-safe representation of a tool security policy.
type SecuritySnapshot struct {
	AgentName    string                `json:"agent_name,omitempty"`
	WorkDir      string                `json:"work_dir,omitempty"`
	AllowedPaths []tool.AllowedPath    `json:"allowed_paths,omitempty"`
	Rules        []tool.PermissionRule `json:"rules,omitempty"`
	Parent       *SecuritySnapshot     `json:"parent,omitempty"`
}

// ToolRequest is a workspace tool invocation sent to an executor.
type ToolRequest struct {
	ToolName string            `json:"tool_name"`
	Input    string            `json:"input"`
	WorkDir  string            `json:"work_dir,omitempty"`
	Security *SecuritySnapshot `json:"security,omitempty"`
}

// ToolResult is the executor-neutral result of a workspace tool invocation.
type ToolResult struct {
	Status  string            `json:"status"`
	Message string            `json:"message,omitempty"`
	Stdout  string            `json:"stdout,omitempty"`
	Stderr  string            `json:"stderr,omitempty"`
	Raw     string            `json:"raw,omitempty"`
	Display *tool.DisplayData `json:"display,omitempty"`
}

// SessionSummary deliberately contains no credential material.
type SessionSummary struct {
	SessionID      string    `json:"session_id"`
	AgentID        string    `json:"agent_id"`
	WorkDir        string    `json:"work_dir"`
	ActiveCommands int       `json:"active_commands"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Executor combines workspace tool dispatch with directory completion.
type Executor interface {
	tool.ToolExecutor
	Identity() Identity
	ExecuteTool(ctx context.Context, req ToolRequest) (ToolResult, error)
	ListDirectories(ctx context.Context, prefix string) ([]string, bool, error)
	MakeDirectory(ctx context.Context, path string) error
	Close() error
}

// LocalExecutor executes workspace tools in this process without changing
// process-wide state.
type LocalExecutor struct {
	identity   Identity
	workDir    string
	env        map[string]string
	bashRunner *LocalBashRunner
}

func cloneEnvMap(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(env))
	for k, v := range env {
		cloned[k] = v
	}
	return cloned
}

func NewLocalExecutor(workDir string) *LocalExecutor {
	return NewLocalExecutorWithEnv(workDir, nil)
}

func NewLocalExecutorWithEnv(workDir string, env map[string]string) *LocalExecutor {
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	if absolute, err := filepath.Abs(workDir); err == nil {
		workDir = absolute
	}
	clonedEnv := cloneEnvMap(env)
	return &LocalExecutor{
		identity:   Identity{ID: "local", Label: "local", Kind: KindLocal, WorkDir: workDir},
		workDir:    workDir,
		env:        clonedEnv,
		bashRunner: NewLocalBashRunnerWithEnv(workDir, clonedEnv),
	}
}

// Env returns a defensive copy of the default environment overrides configured
// for this local executor.
func (e *LocalExecutor) Env() map[string]string {
	if e == nil {
		return nil
	}
	return cloneEnvMap(e.env)
}

func (e *LocalExecutor) Identity() Identity { return e.identity }

func (e *LocalExecutor) ExecuteWorkspaceTool(ctx context.Context, name, input string) (tool.ToolExecutionResult, error) {
	result, err := e.ExecuteTool(ctx, ToolRequest{
		ToolName: name,
		Input:    input,
		WorkDir:  tool.WorkDirFrom(ctx),
		Security: securitySnapshot(tool.SecurityContextFrom(ctx)),
	})
	return tool.ToolExecutionResult(result), err
}

func (e *LocalExecutor) ExecuteTool(ctx context.Context, req ToolRequest) (ToolResult, error) {
	if !tool.IsWorkspaceTool(req.ToolName) {
		return ToolResult{}, fmt.Errorf("tool %q is not a workspace tool", req.ToolName)
	}
	workDir := req.WorkDir
	security := req.Security.securityContext()
	if workDir == "" && security != nil {
		workDir = security.WorkDir
	}
	if workDir == "" {
		workDir = e.workDir
	}
	toolCtx := tool.WithWorkDir(ctx, workDir)
	if len(e.env) > 0 {
		toolCtx = tool.WithEnv(toolCtx, e.env)
	}
	if security != nil {
		for current := security; current != nil; current = current.Parent {
			current.WorkDir = workDir
		}
		toolCtx = tool.WithSecurityContext(toolCtx, security)
	}
	return executeLocalWorkspaceTool(toolCtx, req.ToolName, req.Input)
}

func (e *LocalExecutor) ListDirectories(ctx context.Context, prefix string) ([]string, bool, error) {
	_ = ctx
	return listDirectories(prefix)
}

func (e *LocalExecutor) MakeDirectory(ctx context.Context, path string) error {
	_ = ctx
	expanded, err := expandHome(path)
	if err != nil {
		return err
	}
	return os.MkdirAll(expanded, 0755)
}

func (e *LocalExecutor) Close() error {
	if e.bashRunner != nil {
		return e.bashRunner.Close()
	}
	return nil
}

func (e *LocalExecutor) StartBash(ctx context.Context, req BashStartRequest) (string, error) {
	if e.bashRunner == nil {
		e.bashRunner = NewLocalBashRunnerWithEnv(e.workDir, e.env)
	}
	return e.bashRunner.StartBash(ctx, req)
}

func (e *LocalExecutor) ReadBash(ctx context.Context, jobID string, fromSeq int64, wait time.Duration) (BashJobSnapshot, error) {
	if e.bashRunner == nil {
		return BashJobSnapshot{}, fmt.Errorf("bash job %q not found", jobID)
	}
	return e.bashRunner.ReadBash(ctx, jobID, fromSeq, wait)
}

func (e *LocalExecutor) TerminateBash(ctx context.Context, jobID string) error {
	if e.bashRunner == nil {
		return fmt.Errorf("bash job %q not found", jobID)
	}
	return e.bashRunner.TerminateBash(ctx, jobID)
}

func executeLocalWorkspaceTool(ctx context.Context, name, input string) (ToolResult, error) {
	registry := tool.NewRegistry(tool.AllTools()...)
	output, display, err := registry.UseWithOutcome(ctx, name, input)
	if err != nil {
		var response tool.ErrorResponse
		if errors.As(err, &response) {
			return ToolResult{Status: "error", Message: response.Message, Stdout: response.Stdout, Stderr: response.Stderr, Display: display}, nil
		}
		var responsePointer *tool.ErrorResponse
		if errors.As(err, &responsePointer) && responsePointer != nil {
			return ToolResult{Status: "error", Message: responsePointer.Message, Stdout: responsePointer.Stdout, Stderr: responsePointer.Stderr, Display: display}, nil
		}
		return ToolResult{}, err
	}
	if isRawTool(name) {
		return ToolResult{Status: "success", Raw: output, Display: display}, nil
	}
	var response struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Stdout  string `json:"stdout"`
		Stderr  string `json:"stderr"`
	}
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		return ToolResult{}, fmt.Errorf("decode local tool result: %w", err)
	}
	return ToolResult{Status: response.Status, Message: response.Message, Stdout: response.Stdout, Stderr: response.Stderr, Display: display}, nil
}

func isRawTool(name string) bool {
	return name == "read" || name == "glob_search" || name == "delete_file"
}

func securitySnapshot(sc *tool.SecurityContext) *SecuritySnapshot {
	if sc == nil {
		return nil
	}
	return &SecuritySnapshot{
		AgentName:    sc.AgentName,
		WorkDir:      sc.WorkDir,
		AllowedPaths: append([]tool.AllowedPath(nil), sc.AllowedPaths...),
		Rules:        append([]tool.PermissionRule(nil), sc.Rules...),
		Parent:       securitySnapshot(sc.Parent),
	}
}

func (s *SecuritySnapshot) securityContext() *tool.SecurityContext {
	if s == nil {
		return nil
	}
	return &tool.SecurityContext{
		AgentName:    s.AgentName,
		WorkDir:      s.WorkDir,
		AllowedPaths: append([]tool.AllowedPath(nil), s.AllowedPaths...),
		Rules:        append([]tool.PermissionRule(nil), s.Rules...),
		Parent:       s.Parent.securityContext(),
	}
}

func listDirectories(prefix string) ([]string, bool, error) {
	listContents := prefix == "" || prefix == "~" || strings.HasSuffix(prefix, string(filepath.Separator))
	if prefix == "" {
		prefix = "."
	}
	expanded, err := expandHome(prefix)
	if err != nil {
		return nil, false, err
	}
	info, statErr := os.Stat(expanded)
	exactExists := statErr == nil && info.IsDir()
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, false, statErr
	}

	if expanded == "" {
		expanded = "."
	}
	dir, base := expanded, ""
	if !listContents {
		dir, base = filepath.Dir(expanded), filepath.Base(expanded)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, exactExists, err
	}
	home, _ := os.UserHomeDir()
	keepTilde := strings.HasPrefix(prefix, "~")
	var matches []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), base) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if keepTilde && home != "" {
			relative, relErr := filepath.Rel(home, path)
			if relErr == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				path = "~" + string(filepath.Separator) + relative
			}
		}
		matches = append(matches, path)
	}
	sort.Strings(matches)
	return matches, exactExists, nil
}

func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}
