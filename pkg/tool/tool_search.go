package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

const (
	defaultToolSearchMaxResults = 5
	maxToolSearchMaxResults     = 20
)

// ToolSearchConfig controls search modes and limits for ToolSearchTool.
type ToolSearchConfig struct {
	SearchMode       string // "both" | "bm25" | "regex"
	DefaultAlgorithm string // "bm25" | "regex"
	MaxResults       int
}

// ToolSearchResult is the compact JSON payload returned by tool_search.
type ToolSearchResult struct {
	Query    string                  `json:"query"`
	Mode     string                  `json:"mode"`
	Loaded   []ToolSearchLoadedEntry `json:"loaded"`
	NotFound []string                `json:"not_found,omitempty"`
}

// ToolSearchLoadedEntry summarizes one deferred tool loaded by tool_search.
type ToolSearchLoadedEntry struct {
	Name          string   `json:"name"`
	Description   string   `json:"description,omitempty"`
	Parameters    []string `json:"parameters,omitempty"`
	Required      []string `json:"required,omitempty"`
	AlreadyLoaded bool     `json:"already_loaded,omitempty"`
}

// ToolSearchTool is the meta-tool that discovers and activates deferred tools
// in a Registry using BM25 keyword search, RE2 regex search, or direct select.
type ToolSearchTool struct {
	registry *Registry
	cfg      ToolSearchConfig
}

// NewToolSearchTool constructs a tool_search meta-tool bound to registry.
func NewToolSearchTool(registry *Registry, cfg ToolSearchConfig) *ToolSearchTool {
	mode := strings.ToLower(strings.TrimSpace(cfg.SearchMode))
	if mode != "bm25" && mode != "regex" {
		mode = "both"
	}
	alg := strings.ToLower(strings.TrimSpace(cfg.DefaultAlgorithm))
	switch mode {
	case "bm25":
		alg = "bm25"
	case "regex":
		alg = "regex"
	default:
		if alg != "regex" {
			alg = "bm25"
		}
	}
	maxRes := cfg.MaxResults
	if maxRes <= 0 {
		maxRes = defaultToolSearchMaxResults
	}
	if maxRes > maxToolSearchMaxResults {
		maxRes = maxToolSearchMaxResults
	}
	return &ToolSearchTool{
		registry: registry,
		cfg: ToolSearchConfig{
			SearchMode:       mode,
			DefaultAlgorithm: alg,
			MaxResults:       maxRes,
		},
	}
}

// Config returns the normalized ToolSearchConfig.
func (t *ToolSearchTool) Config() ToolSearchConfig {
	return t.cfg
}

// Info returns the LLM function schema for tool_search.
func (t *ToolSearchTool) Info() llms.Tool {
	props := map[string]any{
		"query": map[string]any{
			"type":        "string",
			"description": t.queryDescription(),
		},
		"limit": map[string]any{
			"type":        "integer",
			"description": fmt.Sprintf("Maximum number of matching deferred tools to load (1..%d, default %d).", maxToolSearchMaxResults, t.cfg.MaxResults),
		},
	}
	if t.cfg.SearchMode == "both" {
		props["mode"] = map[string]any{
			"type":        "string",
			"enum":        []string{"bm25", "regex"},
			"description": fmt.Sprintf("Search algorithm to use (default %q). Ignored for select: queries.", t.cfg.DefaultAlgorithm),
		}
	}
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        ToolSearchName,
			Description: t.toolDescription(),
			Parameters: map[string]any{
				"type":       "object",
				"properties": props,
				"required":   []string{"query"},
			},
		},
	}
}

func (t *ToolSearchTool) toolDescription() string {
	switch t.cfg.SearchMode {
	case "bm25":
		return "Search and load deferred tools by keywords (BM25) or direct selection (\"select:tool_a,tool_b\"). Loaded tools become immediately available on the next turn."
	case "regex":
		return "Search and load deferred tools by RE2 regular expression or direct selection (\"select:tool_a,tool_b\"). Loaded tools become immediately available on the next turn."
	default:
		return "Search and load deferred tools by keywords (BM25), RE2 regular expression, or direct selection (\"select:tool_a,tool_b\"). Loaded tools become immediately available on the next turn."
	}
}

func (t *ToolSearchTool) queryDescription() string {
	switch t.cfg.SearchMode {
	case "bm25":
		return "Natural-language keywords to rank deferred tools, or \"select:name1,name2\" to load exact tool names."
	case "regex":
		return "RE2 regex pattern (max 200 chars) to match deferred tools, or \"select:name1,name2\" to load exact tool names."
	default:
		return "Keywords (BM25), RE2 regex pattern (when mode=\"regex\"), or \"select:name1,name2\" to load exact tool names."
	}
}

// Describe returns a human-readable summary of a tool_search invocation.
func (t *ToolSearchTool) Describe(_ context.Context, input string) string {
	var args struct {
		Query string `json:"query"`
		Mode  string `json:"mode"`
	}
	if err := json.Unmarshal([]byte(input), &args); err == nil && strings.TrimSpace(args.Query) != "" {
		if args.Mode != "" {
			return fmt.Sprintf("Search deferred tools (%s) for %q", args.Mode, args.Query)
		}
		return fmt.Sprintf("Search deferred tools for %q", args.Query)
	}
	return "Search deferred tools"
}

// Use executes a deferred tool search, activates permitted matches on the
// registry, and returns a compact ToolSearchResult.
func (t *ToolSearchTool) Use(ctx context.Context, input string) (any, error) {
	if t.registry == nil {
		return nil, ErrorResponse{Message: "tool registry is not configured"}
	}
	var args struct {
		Query string `json:"query"`
		Mode  string `json:"mode"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return nil, ErrorResponse{Message: fmt.Sprintf("invalid tool_search arguments: %v", err)}
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return nil, ErrorResponse{Message: "tool_search query must not be empty"}
	}

	limit := args.Limit
	if limit <= 0 {
		limit = t.cfg.MaxResults
	}
	if limit > maxToolSearchMaxResults {
		limit = maxToolSearchMaxResults
	}

	// Build corpus strictly from permitted deferred tools.
	docsByName := make(map[string]ToolSearchDoc)
	var docs []ToolSearchDoc
	for _, registered := range t.registry.Tools() {
		info := registered.Info()
		if info.Function == nil || info.Function.Name == "" {
			continue
		}
		name := info.Function.Name
		meta, ok := t.registry.Meta(name)
		if !ok || !meta.Deferred {
			continue
		}
		if !CanUseTool(ctx, name) {
			continue
		}
		doc := BuildToolSearchDoc(registered, meta)
		docsByName[name] = doc
		docs = append(docs, doc)
	}

	if selectedNames, isSelect := ParseDirectSelect(query); isSelect {
		if len(selectedNames) == 0 {
			return nil, ErrorResponse{Message: "select: query must specify at least one tool name"}
		}
		var matchedNames []string
		var notFound []string
		for _, name := range selectedNames {
			if _, ok := docsByName[name]; ok {
				matchedNames = append(matchedNames, name)
			} else {
				notFound = append(notFound, name)
			}
		}
		entries := t.activateAndSummarize(ctx, matchedNames, docsByName)
		return ToolSearchResult{
			Query:    query,
			Mode:     "select",
			Loaded:   entries,
			NotFound: notFound,
		}, nil
	}

	mode := strings.ToLower(strings.TrimSpace(args.Mode))
	if mode == "" {
		mode = t.cfg.DefaultAlgorithm
	}
	if mode != "bm25" && mode != "regex" {
		return nil, ErrorResponse{Message: fmt.Sprintf("invalid tool_search mode %q: must be \"bm25\" or \"regex\"", args.Mode)}
	}
	if t.cfg.SearchMode != "both" && mode != t.cfg.SearchMode {
		return nil, ErrorResponse{Message: fmt.Sprintf("tool_search mode %q is disabled (configured search_mode=%q)", mode, t.cfg.SearchMode)}
	}

	var matches []SearchMatch
	if mode == "regex" {
		var err error
		matches, err = SearchRegex(docs, query, limit)
		if err != nil {
			return nil, ErrorResponse{Message: err.Error()}
		}
	} else {
		matches = SearchBM25(docs, query, limit)
	}

	matchedNames := make([]string, len(matches))
	for i, m := range matches {
		matchedNames[i] = m.Name
	}
	entries := t.activateAndSummarize(ctx, matchedNames, docsByName)
	return ToolSearchResult{
		Query:  query,
		Mode:   mode,
		Loaded: entries,
	}, nil
}

func (t *ToolSearchTool) activateAndSummarize(ctx context.Context, names []string, docsByName map[string]ToolSearchDoc) []ToolSearchLoadedEntry {
	entries := make([]ToolSearchLoadedEntry, 0, len(names))
	already := make(map[string]bool, len(names))
	for _, name := range names {
		already[name] = t.registry.IsLoaded(name)
	}
	t.registry.Activate(ctx, names...)
	for _, name := range names {
		doc := docsByName[name]
		entries = append(entries, ToolSearchLoadedEntry{
			Name:          doc.Name,
			Description:   doc.Description,
			Parameters:    doc.ParamNames,
			Required:      doc.RequiredParams,
			AlreadyLoaded: already[name],
		})
	}
	return entries
}
