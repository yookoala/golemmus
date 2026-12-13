package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/tmc/langchaingo/llms"
)

// Tool defines an agent tool coupling its function schema with its execution logic.
type Tool interface {
	// Info returns the tool information for LLM function calling.
	Info() llms.Tool

	// Use executes the tool with the given input string (JSON-encoded arguments).
	Use(ctx context.Context, input string) (any, error)

	// Describe the intention of a certain input in human understandable text.
	//
	// Always returns a human-readable description of the tool's intended use for the given input.
	// Even when the input has problem, it should try to describe, with what is provided, the intention.
	Describe(ctx context.Context, input string) string
}

// SuccessResponse represents a successful execution result.
type SuccessResponse struct {
	Message string `json:"message,omitempty"`
	Stdout  string `json:"stdout,omitempty"`
	Stderr  string `json:"stderr,omitempty"`
}

// String implements the fmt.Stringer interface for SuccessResponse.
func (response SuccessResponse) String() string {
	return response.Message
}

// MarshalJSON implements the json.Marshaler interface for SuccessResponse.
func (response SuccessResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Status  string `json:"status"`
		Message string `json:"message,omitempty"`
		Stdout  string `json:"stdout,omitempty"`
		Stderr  string `json:"stderr,omitempty"`
	}{Status: "success", Message: response.Message, Stdout: response.Stdout, Stderr: response.Stderr})
}

type ErrorResponse struct {
	Message string `json:"error"`
	Stdout  string `json:"stdout,omitempty"`
	Stderr  string `json:"stderr,omitempty"`
}

func (response ErrorResponse) Error() string {
	return response.Message
}

func (response ErrorResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Stdout string `json:"stdout,omitempty"`
		Stderr string `json:"stderr,omitempty"`
	}{Status: "error", Error: response.Message, Stdout: response.Stdout, Stderr: response.Stderr})
}

func formatErrorResponse(err error) string {
	encoded, _ := json.Marshal(ErrorResponse{Message: err.Error()})
	return string(encoded)
}

// AllTools returns new instances of all available default tools except the skill-related,
// tools that need to be initialized properly.
func AllTools() []Tool {
	return []Tool{
		NewReadFile(),
		NewAppendFile(),
		NewEditFile(),
		NewWriteFile(),
		NewDeleteFile(),
		NewGitCmd(),
		NewFindCmd(),
		NewGrepCmd(),
		NewGlobSearch(),
		NewBashCmd(),
	}
}

// AllToolsWithSkills returns default tools configured with the provided skills map.
func AllToolsWithSkills(skills SkillInfos) []Tool {
	return []Tool{
		NewReadFile(),
		NewAppendFile(),
		NewEditFile(),
		NewWriteFile(),
		NewDeleteFile(),
		NewGitCmd(),
		NewFindCmd(),
		NewGrepCmd(),
		NewGlobSearch(),
		NewBashCmd(),
		&ListSkills{Skills: skills},
		&Skill{Skills: skills},
	}
}

// DefaultTools returns new instances of all available default tools.
func DefaultTools() []Tool {
	return AllTools()
}

// ToLLMSTools converts a slice of Tool into a slice of llms.Tool.
func ToLLMSTools(tools []Tool) []llms.Tool {
	result := make([]llms.Tool, len(tools))
	for i, t := range tools {
		result[i] = t.Info()
	}
	return result
}

// Registry manages a set of tools keyed by their function name.
type Registry struct {
	tools      map[string]Tool
	executorMu sync.RWMutex
	executor   ToolExecutor
}

// ToolExecutionResult is the executor-neutral result of a workspace tool.
type ToolExecutionResult struct {
	Status  string
	Message string
	Stdout  string
	Stderr  string
	Raw     string
	Display *DisplayData `json:"display,omitempty"`
}

// ToolExecutor executes workspace tools outside the local tool registry.
type ToolExecutor interface {
	ExecuteWorkspaceTool(ctx context.Context, name string, input string) (ToolExecutionResult, error)
}

// IsWorkspaceTool reports whether name is one of the tools that operates on
// the active workspace and may be delegated to an executor.
func IsWorkspaceTool(name string) bool {
	switch name {
	case "read", "write_file", "edit_file", "append_file", "delete_file", "glob_search", "find", "grep", "git", "bash":
		return true
	default:
		return false
	}
}

// SetExecutor selects the optional workspace tool executor for this registry.
func (r *Registry) SetExecutor(executor ToolExecutor) {
	r.executorMu.Lock()
	r.executor = executor
	r.executorMu.Unlock()
}

// Executor returns the current workspace tool executor.
func (r *Registry) Executor() ToolExecutor {
	r.executorMu.RLock()
	defer r.executorMu.RUnlock()
	return r.executor
}

// NewRegistry creates a new tool registry.
func NewRegistry(tools ...Tool) *Registry {
	r := &Registry{
		tools: make(map[string]Tool),
	}
	r.Register(tools...)
	return r
}

// Register registers one or more tools.
func (r *Registry) Register(tools ...Tool) {
	for _, t := range tools {
		info := t.Info()
		if info.Function != nil && info.Function.Name != "" {
			r.tools[info.Function.Name] = t
		}
	}
}

// Get returns the tool registered under the given name, if present.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

// Tools returns all registered tools as a slice.
func (r *Registry) Tools() []Tool {
	result := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		result = append(result, t)
	}
	return result
}

// Info returns the llms.Tool slice for all registered tools.
func (r *Registry) Info() []llms.Tool {
	return ToLLMSTools(r.Tools())
}

// InfoForContext returns tool schemas visible under the context's security rules.
func (r *Registry) InfoForContext(ctx context.Context) []llms.Tool {
	var result []llms.Tool
	for name, t := range r.tools {
		if CanUseTool(ctx, name) {
			result = append(result, t.Info())
		}
	}
	return result
}

// Use executes the registered tool by name with the given input string.
func (r *Registry) Use(ctx context.Context, name string, input string) (string, error) {
	output, err := r.UseWithDiagnostics(ctx, name, input)
	var response ErrorResponse
	var responsePointer *ErrorResponse
	if errors.As(err, &response) || (errors.As(err, &responsePointer) && responsePointer != nil) {
		return output, nil
	}
	return output, err
}

func (r *Registry) UseWithDiagnostics(ctx context.Context, name string, input string) (string, error) {
	output, _, err := r.UseWithOutcome(ctx, name, input)
	return output, err
}

// UseWithOutcome executes the registered tool by name and returns the
// LLM-facing serialized output, optional structured DisplayData for the UI,
// and any execution error.
func (r *Registry) UseWithOutcome(ctx context.Context, name string, input string) (string, *DisplayData, error) {
	t, ok := r.tools[name]
	if !ok {
		err := fmt.Errorf("Unknown tool: %s", name)
		return formatErrorResponse(err), nil, err
	}
	if !CanUseTool(ctx, name) {
		err := fmt.Errorf("agent is not permitted to use tool %q", name)
		return formatErrorResponse(err), nil, err
	}
	bypassExecutor := false
	if aware, ok := t.(interface{ HandlesExecutor() bool }); ok && aware.HandlesExecutor() {
		bypassExecutor = true
	}
	if !bypassExecutor {
		if executor := r.Executor(); executor != nil && IsWorkspaceTool(name) {
			result, err := executor.ExecuteWorkspaceTool(ctx, name, input)
			if err != nil {
				return formatErrorResponse(err), nil, err
			}
			if result.Status == "error" {
				response := ErrorResponse{Message: result.Message, Stdout: result.Stdout, Stderr: result.Stderr}
				encoded, _ := json.Marshal(response)
				return string(encoded), result.Display, response
			}
			if name == "read" || name == "glob_search" || name == "delete_file" {
				return result.Raw, result.Display, nil
			}
			encoded, err := json.Marshal(SuccessResponse{Message: result.Message, Stdout: result.Stdout, Stderr: result.Stderr})
			if err != nil {
				err = fmt.Errorf("encode output of tool %q as JSON: %w", name, err)
				return formatErrorResponse(err), nil, err
			}
			return string(encoded), result.Display, nil
		}
	}
	output, err := t.Use(ctx, input)
	if err != nil {
		var response ErrorResponse
		if errors.As(err, &response) {
			encoded, _ := json.Marshal(response)
			return string(encoded), nil, response
		}
		var responsePointer *ErrorResponse
		if errors.As(err, &responsePointer) && responsePointer != nil {
			encoded, _ := json.Marshal(responsePointer)
			return string(encoded), nil, responsePointer
		}
		return formatErrorResponse(err), nil, err
	}
	output, display := UnwrapRichResult(output)
	if text, ok := output.(string); ok {
		return text, display, nil
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		err = fmt.Errorf("encode output of tool %q as JSON: %w", name, err)
		return formatErrorResponse(err), nil, err
	}
	return string(encoded), display, nil
}
