package tool

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/tmc/langchaingo/llms"
)

// GlobSearch searches for file paths using a glob pattern.
type GlobSearch struct{}

// GlobSearchTool is an alias for GlobSearch.
type GlobSearchTool = GlobSearch

// NewGlobSearch creates a new GlobSearch tool instance.
func NewGlobSearch() *GlobSearch {
	return &GlobSearch{}
}

// Info returns the function calling schema for GlobSearch.
func (t *GlobSearch) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "glob_search",
			Description: "Searches for file paths using a glob pattern. To search files in all subdirectories, use '**/filename*'.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "The glob pattern to search for",
					},
				},
				"required": []string{"pattern"},
			},
		},
	}
}

// Describe describes the intended glob_search call.
func (t *GlobSearch) Describe(ctx context.Context, input string) string {
	_ = ctx
	pattern, ok := describeString(describeArgs(input), "pattern")
	if !ok {
		return "Search files without pattern"
	}
	return fmt.Sprintf("Search files matching %q", pattern)
}

// Use executes the glob_search tool.
func (t *GlobSearch) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	pattern, ok := args["pattern"].(string)
	if !ok || pattern == "" {
		return "", ErrorResponse{Message: "missing or invalid 'pattern' argument"}
	}
	if err := CheckPathPermission(ctx, "glob_search", filepath.Dir(pattern)); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}
	baseDir := ""
	if !filepath.IsAbs(pattern) && hasConfiguredWorkDir(ctx) {
		baseDir = effectiveWorkDir(ctx)
		pattern = filepath.Join(baseDir, pattern)
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error searching files: %s", err)}
	}
	var permitted []string
	for _, match := range matches {
		if CheckPathPermission(ctx, "glob_search", match) == nil {
			if baseDir != "" {
				match, err = filepath.Rel(baseDir, match)
				if err != nil {
					return "", ErrorResponse{Message: fmt.Sprintf("error resolving matched path: %s", err)}
				}
			}
			permitted = append(permitted, match)
		}
	}
	if len(permitted) == 0 {
		return "", ErrorResponse{Message: fmt.Sprintf("no files matched the pattern: %s", pattern)}
	}

	res := ""
	for _, match := range permitted {
		res += match + "\n"
	}
	return res, nil
}

func hasConfiguredWorkDir(ctx context.Context) bool {
	if WorkDirFrom(ctx) != "" {
		return true
	}
	security := SecurityContextFrom(ctx)
	return security != nil && security.WorkDir != ""
}
