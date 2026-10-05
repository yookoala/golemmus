package tool

import (
	"context"
	"fmt"

	"github.com/tmc/langchaingo/llms"
)

// Tool defines an agent tool coupling its function schema with its execution logic.
type Tool interface {
	// Info returns the tool information for LLM function calling.
	Info() llms.Tool

	// Use executes the tool with the given input string (JSON-encoded arguments).
	Use(ctx context.Context, input string) (string, error)
}

// AllTools returns new instances of all available default tools except the skill-related,
// tools that need to be initialized properly.
func AllTools() []Tool {
	return []Tool{
		NewReadFile(),
		NewAppendFile(),
		NewReadFileSegment(),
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
		NewReadFileSegment(),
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
	tools map[string]Tool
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

// Use executes the registered tool by name with the given input string.
func (r *Registry) Use(ctx context.Context, name string, input string) (string, error) {
	t, ok := r.tools[name]
	if !ok {
		return "", fmt.Errorf("Unknown tool: %s", name)
	}
	return t.Use(ctx, input)
}
