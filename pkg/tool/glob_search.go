package tool

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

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
	baseDir := ""
	fullPattern := pattern
	if !filepath.IsAbs(pattern) && hasConfiguredWorkDir(ctx) {
		baseDir = effectiveWorkDir(ctx)
		fullPattern = filepath.Join(baseDir, pattern)
	}

	var matches []string
	if strings.Contains(fullPattern, "**") {
		matches, err = globDoublestar(ctx, fullPattern)
		if err != nil {
			if _, ok := err.(ErrorResponse); ok {
				return "", err
			}
			return "", ErrorResponse{Message: fmt.Sprintf("error searching files: %s", err)}
		}
	} else {
		if err := CheckPathPermission(ctx, "glob_search", filepath.Dir(fullPattern)); err != nil {
			return "", ErrorResponse{Message: err.Error()}
		}
		matches, err = filepath.Glob(fullPattern)
		if err != nil {
			return "", ErrorResponse{Message: fmt.Sprintf("error searching files: %s", err)}
		}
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
	sort.Strings(permitted)
	if len(permitted) == 0 {
		return "", ErrorResponse{Message: fmt.Sprintf("no files matched the pattern: %s", fullPattern)}
	}

	res := ""
	for _, match := range permitted {
		res += match + "\n"
	}
	return res, nil
}

func globDoublestar(ctx context.Context, pattern string) ([]string, error) {
	walkRoot, allSegs, relPatSegs := splitDoublestarPattern(pattern)

	// Validate pattern syntax upfront so malformed patterns fail even if
	// walkRoot does not exist or has no entries.
	for _, seg := range relPatSegs {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return nil, err
		}
	}

	if err := CheckPathPermission(ctx, "glob_search", walkRoot); err != nil {
		return nil, ErrorResponse{Message: err.Error()}
	}

	allowDotGit := patternReferencesDotGit(allSegs)

	var matches []string
	err := filepath.WalkDir(walkRoot, func(currentPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if currentPath == walkRoot && os.IsNotExist(walkErr) {
				return nil
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if currentPath == walkRoot {
			return nil
		}

		if d.IsDir() {
			if !allowDotGit && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if CheckPathPermission(ctx, "glob_search", currentPath) != nil {
				return filepath.SkipDir
			}
		}

		rel, err := filepath.Rel(walkRoot, currentPath)
		if err != nil || rel == "." {
			return nil
		}
		relSegs := strings.Split(filepath.ToSlash(rel), "/")
		if matchDoublestarSegments(relPatSegs, relSegs) {
			matches = append(matches, currentPath)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

// splitDoublestarPattern separates a cleaned pattern into:
//   - walkRoot: the deepest static (non-glob) directory prefix to walk
//   - allSegs: all non-empty slash-separated segments of the pattern
//   - relPatSegs: the remaining pattern segments relative to walkRoot
func splitDoublestarPattern(pattern string) (walkRoot string, allSegs []string, relPatSegs []string) {
	cleaned := filepath.Clean(pattern)
	vol := filepath.VolumeName(cleaned)
	rest := cleaned[len(vol):]
	slashed := filepath.ToSlash(rest)
	isAbs := strings.HasPrefix(slashed, "/")

	rawSegs := strings.Split(strings.TrimPrefix(slashed, "/"), "/")
	for _, s := range rawSegs {
		if s != "" {
			allSegs = append(allSegs, s)
		}
	}

	splitIdx := 0
	for splitIdx < len(allSegs) && !strings.ContainsAny(allSegs[splitIdx], "*?[") {
		splitIdx++
	}

	staticSegs := allSegs[:splitIdx]
	relPatSegs = allSegs[splitIdx:]

	switch {
	case isAbs:
		if len(staticSegs) == 0 {
			walkRoot = vol + string(filepath.Separator)
		} else {
			walkRoot = vol + string(filepath.Separator) + filepath.Join(staticSegs...)
		}
	case len(staticSegs) == 0:
		if vol != "" {
			walkRoot = vol + "."
		} else {
			walkRoot = "."
		}
	default:
		walkRoot = vol + filepath.Join(staticSegs...)
	}
	return walkRoot, allSegs, relPatSegs
}

func patternReferencesDotGit(segs []string) bool {
	for _, s := range segs {
		if s == ".git" {
			return true
		}
	}
	return false
}

func matchDoublestarSegments(patSegs, pathSegs []string) bool {
	pLen, sLen := len(patSegs), len(pathSegs)
	dp := make([]bool, sLen+1)
	dp[0] = true
	for i := 0; i < pLen; i++ {
		next := make([]bool, sLen+1)
		if patSegs[i] == "**" {
			matched := false
			for j := 0; j <= sLen; j++ {
				if dp[j] {
					matched = true
				}
				next[j] = matched
			}
		} else {
			for j := 1; j <= sLen; j++ {
				if dp[j-1] {
					ok, err := path.Match(patSegs[i], pathSegs[j-1])
					if err == nil && ok {
						next[j] = true
					}
				}
			}
		}
		dp = next
	}
	return dp[sLen]
}

func hasConfiguredWorkDir(ctx context.Context) bool {
	if WorkDirFrom(ctx) != "" {
		return true
	}
	security := SecurityContextFrom(ctx)
	return security != nil && security.WorkDir != ""
}
