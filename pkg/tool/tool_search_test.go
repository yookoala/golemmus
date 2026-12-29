package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

type schemaTool struct {
	name   string
	desc   string
	params map[string]any
}

func (s schemaTool) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        s.name,
			Description: s.desc,
			Parameters:  s.params,
		},
	}
}
func (s schemaTool) Describe(context.Context, string) string  { return s.desc }
func (s schemaTool) Use(context.Context, string) (any, error) { return "ok", nil }

func newSearchTestRegistry(cfg tool.ToolSearchConfig) *tool.Registry {
	reg := tool.NewRegistry()
	reg.RegisterWithOptions(schemaTool{name: "read", desc: "Read a file"}, tool.WithSource("builtin"))
	reg.RegisterWithOptions(schemaTool{
		name: "git",
		desc: "Run git status, diff, log, and commit commands",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"args": map[string]any{"type": "string", "description": "git subcommand arguments"},
			},
			"required": []string{"args"},
		},
	}, tool.WithDeferred(true), tool.WithSource("builtin"))
	reg.RegisterWithOptions(schemaTool{
		name: "subagent_spawn",
		desc: "Spawn a child subagent to handle a delegated task",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt": map[string]any{"type": "string", "description": "task prompt"},
			},
			"required": []string{"prompt"},
		},
	}, tool.WithDeferred(true), tool.WithSource("subagent"))
	reg.RegisterWithOptions(schemaTool{
		name: "bash_inspect",
		desc: "Inspect a running background bash command",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "description": "background job id"},
			},
			"required": []string{"job_id"},
		},
	}, tool.WithDeferred(true), tool.WithSource("builtin"))

	reg.Register(tool.NewToolSearchTool(reg, cfg))
	reg.SetLazyLoading(true)
	return reg
}

func TestToolSearchBM25RegexSelectAndIdempotency(t *testing.T) {
	reg := newSearchTestRegistry(tool.ToolSearchConfig{SearchMode: "both", DefaultAlgorithm: "bm25", MaxResults: 5})
	ctx := context.Background()

	// BM25 search activates bash_inspect.
	raw, err := reg.Use(ctx, tool.ToolSearchName, `{"query":"inspect background command"}`)
	if err != nil {
		t.Fatalf("Use tool_search BM25: %v", err)
	}
	var res tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal result: %v (%s)", err, raw)
	}
	if res.Mode != "bm25" || len(res.Loaded) == 0 || res.Loaded[0].Name != "bash_inspect" {
		t.Fatalf("unexpected BM25 result: %+v", res)
	}
	if res.Loaded[0].AlreadyLoaded {
		t.Fatal("first load should have AlreadyLoaded=false")
	}
	if !reg.IsLoaded("bash_inspect") {
		t.Fatal("bash_inspect should be activated in registry")
	}

	// Repeating the same query marks AlreadyLoaded=true and does not duplicate.
	raw2, err := reg.Use(ctx, tool.ToolSearchName, `{"query":"inspect background command"}`)
	if err != nil {
		t.Fatalf("Use tool_search repeat: %v", err)
	}
	var res2 tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw2), &res2); err != nil {
		t.Fatal(err)
	}
	if len(res2.Loaded) == 0 || !res2.Loaded[0].AlreadyLoaded {
		t.Fatalf("expected AlreadyLoaded=true on repeat: %+v", res2)
	}

	// Regex search activates subagent_spawn.
	raw3, err := reg.Use(ctx, tool.ToolSearchName, `{"query":"subagent_.*","mode":"regex"}`)
	if err != nil {
		t.Fatalf("Use tool_search regex: %v", err)
	}
	var res3 tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw3), &res3); err != nil {
		t.Fatal(err)
	}
	if res3.Mode != "regex" || len(res3.Loaded) != 1 || res3.Loaded[0].Name != "subagent_spawn" {
		t.Fatalf("unexpected regex result: %+v", res3)
	}

	// Direct select activates git and reports missing tools cleanly.
	raw4, err := reg.Use(ctx, tool.ToolSearchName, `{"query":"select:git,nonexistent"}`)
	if err != nil {
		t.Fatalf("Use tool_search select: %v", err)
	}
	var res4 tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw4), &res4); err != nil {
		t.Fatal(err)
	}
	if res4.Mode != "select" || len(res4.Loaded) != 1 || res4.Loaded[0].Name != "git" {
		t.Fatalf("unexpected select loaded: %+v", res4)
	}
	if len(res4.NotFound) != 1 || res4.NotFound[0] != "nonexistent" {
		t.Fatalf("unexpected select not_found: %+v", res4.NotFound)
	}
}

func TestToolSearchSecurityIsolation(t *testing.T) {
	reg := newSearchTestRegistry(tool.ToolSearchConfig{SearchMode: "both", DefaultAlgorithm: "bm25", MaxResults: 5})
	restrictedCtx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		Rules: []tool.PermissionRule{
			{Action: "subagent", Resource: "*", Effect: tool.EffectDeny},
		},
	})

	// BM25 must not discover denied subagent_spawn.
	raw, err := reg.Use(restrictedCtx, tool.ToolSearchName, `{"query":"spawn child subagent"}`)
	if err != nil {
		t.Fatalf("Use tool_search restricted BM25: %v", err)
	}
	var res tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	for _, entry := range res.Loaded {
		if entry.Name == "subagent_spawn" {
			t.Fatal("denied tool subagent_spawn leaked in BM25 search")
		}
	}
	if reg.IsLoaded("subagent_spawn") {
		t.Fatal("denied tool subagent_spawn was activated")
	}

	// Direct select must report denied tool as not_found and not activate it.
	raw2, err := reg.Use(restrictedCtx, tool.ToolSearchName, `{"query":"select:subagent_spawn,git"}`)
	if err != nil {
		t.Fatalf("Use tool_search restricted select: %v", err)
	}
	var res2 tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw2), &res2); err != nil {
		t.Fatal(err)
	}
	if len(res2.Loaded) != 1 || res2.Loaded[0].Name != "git" {
		t.Fatalf("expected only git loaded, got %+v", res2.Loaded)
	}
	if len(res2.NotFound) != 1 || res2.NotFound[0] != "subagent_spawn" {
		t.Fatalf("expected subagent_spawn in not_found, got %+v", res2.NotFound)
	}
}

func TestToolSearchPinnedModeSchemaAndErrors(t *testing.T) {
	reg := newSearchTestRegistry(tool.ToolSearchConfig{SearchMode: "bm25", MaxResults: 5})
	ts, ok := reg.Get(tool.ToolSearchName)
	if !ok {
		t.Fatal("tool_search not registered")
	}
	props := ts.Info().Function.Parameters.(map[string]any)["properties"].(map[string]any)
	if _, hasMode := props["mode"]; hasMode {
		t.Fatal("mode property should be omitted when search_mode is pinned to bm25")
	}

	// Explicitly requesting disabled regex mode returns ErrorResponse JSON.
	raw, err := reg.Use(context.Background(), tool.ToolSearchName, `{"query":"git","mode":"regex"}`)
	if err != nil {
		t.Fatalf("expected ErrorResponse to be serialized cleanly, got err=%v", err)
	}
	if !strings.Contains(raw, `"status":"error"`) || !strings.Contains(raw, "disabled") {
		t.Fatalf("expected disabled mode error response, got %s", raw)
	}

	// Invalid regex syntax returns ErrorResponse JSON.
	regRegex := newSearchTestRegistry(tool.ToolSearchConfig{SearchMode: "regex", MaxResults: 5})
	rawInvalid, err := regRegex.Use(context.Background(), tool.ToolSearchName, `{"query":"[invalid"}`)
	if err != nil {
		t.Fatalf("expected ErrorResponse to be serialized cleanly, got err=%v", err)
	}
	if !strings.Contains(rawInvalid, `"status":"error"`) || !strings.Contains(rawInvalid, "invalid regex") {
		t.Fatalf("expected invalid regex error response, got %s", rawInvalid)
	}
}
