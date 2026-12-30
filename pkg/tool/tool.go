package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/tmc/langchaingo/llms"
)

// ToolSearchName is the canonical function name of the lazy-loading discovery meta-tool.
const ToolSearchName = "tool_search"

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

// ToolMeta stores registry-level loading and origin metadata for a tool.
type ToolMeta struct {
	Deferred bool
	Source   string
}

// RegisterOption configures ToolMeta during RegisterWithOptions.
type RegisterOption func(*ToolMeta)

// WithDeferred marks a tool as deferred (eligible for lazy loading).
func WithDeferred(deferred bool) RegisterOption {
	return func(m *ToolMeta) {
		m.Deferred = deferred
	}
}

// WithSource attaches an origin tag (e.g. "builtin", "subagent", "mcp:github") to a tool.
func WithSource(source string) RegisterOption {
	return func(m *ToolMeta) {
		m.Source = source
	}
}

// DeferralPolicy declaratively configures which registered tools are deferred
// when lazy loading is active.
type DeferralPolicy struct {
	DefaultDeferred map[string]bool
	AlwaysLoad      []string
	Defer           []string
}

// Registry manages a set of tools keyed by their function name.
type Registry struct {
	mu          sync.RWMutex
	tools       map[string]Tool
	meta        map[string]ToolMeta
	lazyLoading bool
	loaded      map[string]bool
	loadedOrder []string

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
		tools:  make(map[string]Tool),
		meta:   make(map[string]ToolMeta),
		loaded: make(map[string]bool),
	}
	r.Register(tools...)
	return r
}

// Register registers one or more tools with default (non-deferred) metadata
// when not previously configured. Re-registering an existing tool name
// preserves its previously configured ToolMeta.
func (r *Registry) Register(tools ...Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range tools {
		if t == nil {
			continue
		}
		info := t.Info()
		if info.Function != nil && info.Function.Name != "" {
			name := info.Function.Name
			r.tools[name] = t
			if _, exists := r.meta[name]; !exists {
				r.meta[name] = ToolMeta{}
			}
		}
	}
}

// RegisterWithOptions registers a single tool with explicit ToolMeta options.
func (r *Registry) RegisterWithOptions(t Tool, opts ...RegisterOption) {
	if t == nil {
		return
	}
	info := t.Info()
	if info.Function == nil || info.Function.Name == "" {
		return
	}
	name := info.Function.Name
	var m ToolMeta
	for _, opt := range opts {
		if opt != nil {
			opt(&m)
		}
	}
	if name == ToolSearchName {
		m.Deferred = false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[name] = t
	r.meta[name] = m
}

// Unregister removes the named tools from the registry, pruning them from
// loaded and loadedOrder while preserving the relative order of remaining
// activated tools.
func (r *Registry) Unregister(names ...string) int {
	if len(names) == 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := make(map[string]bool, len(names))
	for _, name := range names {
		if _, exists := r.tools[name]; exists {
			delete(r.tools, name)
			delete(r.meta, name)
			delete(r.loaded, name)
			removed[name] = true
		}
	}
	if len(removed) == 0 {
		return 0
	}
	if len(r.loadedOrder) > 0 {
		kept := r.loadedOrder[:0]
		for _, name := range r.loadedOrder {
			if !removed[name] {
				kept = append(kept, name)
			}
		}
		r.loadedOrder = kept
	}
	return len(removed)
}

// UnregisterBySource removes all registered tools whose ToolMeta.Source equals
// source, pruning them from loaded and loadedOrder while preserving the
// relative order of remaining activated tools.
func (r *Registry) UnregisterBySource(source string) int {
	if source == "" {
		return 0
	}
	return r.unregisterMatching(func(m ToolMeta) bool {
		return m.Source == source
	})
}

// UnregisterBySourcePrefix removes all registered tools whose ToolMeta.Source
// starts with prefix, pruning them from loaded and loadedOrder while preserving
// the relative order of remaining activated tools.
func (r *Registry) UnregisterBySourcePrefix(prefix string) int {
	if prefix == "" {
		return 0
	}
	return r.unregisterMatching(func(m ToolMeta) bool {
		return strings.HasPrefix(m.Source, prefix)
	})
}

func (r *Registry) unregisterMatching(match func(ToolMeta) bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := make(map[string]bool)
	for name, m := range r.meta {
		if match(m) {
			delete(r.tools, name)
			delete(r.meta, name)
			delete(r.loaded, name)
			removed[name] = true
		}
	}
	if len(removed) == 0 {
		return 0
	}
	if len(r.loadedOrder) > 0 {
		kept := r.loadedOrder[:0]
		for _, name := range r.loadedOrder {
			if !removed[name] {
				kept = append(kept, name)
			}
		}
		r.loadedOrder = kept
	}
	return len(removed)
}

// SetDeferred updates whether a registered tool is deferred.
// tool_search can never be marked deferred.
func (r *Registry) SetDeferred(name string, deferred bool) {
	if name == ToolSearchName && deferred {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[name]; !exists {
		return
	}
	m := r.meta[name]
	m.Deferred = deferred
	r.meta[name] = m
}

// Meta returns the ToolMeta for a registered tool.
func (r *Registry) Meta(name string) (ToolMeta, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.tools[name]; !exists {
		return ToolMeta{}, false
	}
	return r.meta[name], true
}

// ToolMetaSnapshot returns a shallow copy of metadata for all registered tools.
func (r *Registry) ToolMetaSnapshot() map[string]ToolMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]ToolMeta, len(r.meta))
	for k, v := range r.meta {
		out[k] = v
	}
	return out
}

// ApplyDeferralPolicy applies default deferrals and glob overrides across all
// currently registered tools. tool_search is always kept eager.
func (r *Registry) ApplyDeferralPolicy(policy DeferralPolicy) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.tools {
		m := r.meta[name]
		if name == ToolSearchName {
			m.Deferred = false
			r.meta[name] = m
			continue
		}
		deferred := m.Deferred
		if policy.DefaultDeferred != nil {
			if def, ok := policy.DefaultDeferred[name]; ok {
				deferred = def
			} else if strings.HasPrefix(name, "mcp__") || strings.HasPrefix(m.Source, "mcp:") {
				deferred = true
			}
		}
		if matchesAnyToolPattern(policy.Defer, name, m.Source) {
			deferred = true
		}
		if matchesAnyToolPattern(policy.AlwaysLoad, name, m.Source) {
			deferred = false
		}
		m.Deferred = deferred
		r.meta[name] = m
	}
}

func matchesAnyToolPattern(patterns []string, name, source string) bool {
	for _, pattern := range patterns {
		if matchToolWildcard(pattern, name) || (source != "" && matchToolWildcard(pattern, source)) {
			return true
		}
	}
	return false
}

func matchToolWildcard(pattern, value string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	var expr strings.Builder
	expr.WriteString("^")
	for _, ch := range pattern {
		switch ch {
		case '*':
			expr.WriteString(".*")
		case '?':
			expr.WriteByte('.')
		default:
			expr.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	expr.WriteString("$")
	matched, err := regexp.MatchString(expr.String(), value)
	return err == nil && matched
}

// SetLazyLoading enables or disables lazy tool loading for InfoForContext.
func (r *Registry) SetLazyLoading(enabled bool) {
	r.mu.Lock()
	r.lazyLoading = enabled
	r.mu.Unlock()
}

// LazyLoading reports whether lazy tool loading is currently active.
func (r *Registry) LazyLoading() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lazyLoading
}

// Activate marks registered, deferred, permitted tools as loaded in an
// append-only activation order. It is idempotent and returns only newly
// activated tool names.
func (r *Registry) Activate(ctx context.Context, names ...string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var newlyActivated []string
	for _, name := range names {
		if _, exists := r.tools[name]; !exists {
			continue
		}
		if !r.meta[name].Deferred {
			continue
		}
		if !CanUseTool(ctx, name) {
			continue
		}
		if r.loaded[name] {
			continue
		}
		r.loaded[name] = true
		r.loadedOrder = append(r.loadedOrder, name)
		newlyActivated = append(newlyActivated, name)
	}
	return newlyActivated
}

// IsLoaded reports whether a deferred tool has been activated.
func (r *Registry) IsLoaded(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.loaded[name]
}

// LoadedTools returns a copy of activated deferred tool names in activation order.
func (r *Registry) LoadedTools() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.loadedOrder))
	copy(out, r.loadedOrder)
	return out
}

// DeferredNamesForContext returns a sorted list of registered deferred tool
// names permitted under ctx.
func (r *Registry) DeferredNamesForContext(ctx context.Context) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var names []string
	for name := range r.tools {
		if r.meta[name].Deferred && CanUseTool(ctx, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Get returns the tool registered under the given name, if present.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Tools returns all registered tools in deterministic name order.
func (r *Registry) Tools() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]Tool, 0, len(names))
	for _, name := range names {
		result = append(result, r.tools[name])
	}
	return result
}

// Info returns the llms.Tool slice for all registered tools.
func (r *Registry) Info() []llms.Tool {
	return ToLLMSTools(r.Tools())
}

// AllPermittedInfoForContext returns all permitted registered tool schemas
// (excluding tool_search) in deterministic sorted order, regardless of whether
// lazy loading is active. Used for auto-mode threshold estimation.
func (r *Registry) AllPermittedInfoForContext(ctx context.Context) []llms.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		if name == ToolSearchName {
			continue
		}
		if CanUseTool(ctx, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	result := make([]llms.Tool, 0, len(names))
	for _, name := range names {
		result = append(result, r.tools[name].Info())
	}
	return result
}

// InfoForContext returns tool schemas visible under the context's security
// rules in deterministic KV-cache-friendly order:
//   - When lazy loading is inactive: all permitted tools (excluding tool_search)
//     sorted lexicographically.
//   - When lazy loading is active: sorted permitted eager tools (including
//     tool_search iff permitted and at least one permitted deferred tool exists),
//     followed by activated deferred tools in append-only loadedOrder.
func (r *Registry) InfoForContext(ctx context.Context) []llms.Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if !r.lazyLoading {
		names := make([]string, 0, len(r.tools))
		for name := range r.tools {
			if name == ToolSearchName {
				continue
			}
			if CanUseTool(ctx, name) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		result := make([]llms.Tool, 0, len(names))
		for _, name := range names {
			result = append(result, r.tools[name].Info())
		}
		return result
	}

	hasPermittedDeferred := false
	eagerNames := make([]string, 0, len(r.tools))
	for name := range r.tools {
		if name == ToolSearchName {
			continue
		}
		if !CanUseTool(ctx, name) {
			continue
		}
		if r.meta[name].Deferred {
			hasPermittedDeferred = true
			continue
		}
		eagerNames = append(eagerNames, name)
	}
	if hasPermittedDeferred {
		if _, ok := r.tools[ToolSearchName]; ok && CanUseTool(ctx, ToolSearchName) {
			eagerNames = append(eagerNames, ToolSearchName)
		}
	}
	sort.Strings(eagerNames)

	result := make([]llms.Tool, 0, len(eagerNames)+len(r.loadedOrder))
	for _, name := range eagerNames {
		result = append(result, r.tools[name].Info())
	}
	for _, name := range r.loadedOrder {
		t, exists := r.tools[name]
		if !exists || !r.meta[name].Deferred || !CanUseTool(ctx, name) {
			continue
		}
		result = append(result, t.Info())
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
	r.mu.RLock()
	t, ok := r.tools[name]
	isDeferred := r.meta[name].Deferred
	r.mu.RUnlock()
	if !ok {
		err := fmt.Errorf("Unknown tool: %s", name)
		return formatErrorResponse(err), nil, err
	}
	if !CanUseTool(ctx, name) {
		err := fmt.Errorf("agent is not permitted to use tool %q", name)
		return formatErrorResponse(err), nil, err
	}
	if isDeferred {
		r.Activate(ctx, name)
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
