package modelcatalog

import (
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

type fakeCatalog struct {
	byID     map[string]Entry
	bySuffix map[string]Entry
}

func (f fakeCatalog) Lookup(id string) (Entry, bool) {
	e, ok := f.byID[strings.ToLower(id)]
	return e, ok
}

func (f fakeCatalog) MatchBySuffix(suffix string) (Entry, bool) {
	e, ok := f.bySuffix[strings.ToLower(suffix)]
	return e, ok
}

func newTestCatalog() fakeCatalog {
	qwen := Entry{
		ID:          "unsloth/qwen4-35b-a3b",
		Name:        "Qwen4 35B A3B",
		Family:      "qwen4",
		ContextSize: 262144,
	}
	gemma := Entry{
		ID:          "google/gemma-4-12b",
		Name:        "Gemma 4 12B",
		Family:      "gemma",
		ContextSize: 131072,
	}
	return fakeCatalog{
		byID: map[string]Entry{
			"unsloth/qwen4-35b-a3b": qwen,
			"google/gemma-4-12b":    gemma,
		},
		bySuffix: map[string]Entry{
			"qwen4-35b-a3b": qwen,
			"gemma-4-12b":   gemma,
		},
	}
}

func TestResolverRuleMatchWins(t *testing.T) {
	rules := []config.MatchRule{
		{
			Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
			Ref:   "unsloth/qwen4-35b-a3b",
			Tags:  map[string]string{"tier": "local"},
		},
	}
	r := NewResolver(newTestCatalog(), rules, true, discardLogger())
	res := r.Resolve("local", &provider.ProviderConfig{Type: "llama-server"}, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if res.DisplayName != "Qwen4 35B A3B" {
		t.Fatalf("DisplayName = %q, want Qwen4 35B A3B", res.DisplayName)
	}
	if res.Family != "qwen4" || res.ContextSize != 262144 || res.Ref != "unsloth/qwen4-35b-a3b" {
		t.Fatalf("unexpected resolved: %+v", res)
	}
	if res.Tags["quant"] != "UD_IQ3_XXS" || res.Tags["vendor"] != "unsloth" || res.Tags["tier"] != "local" {
		t.Fatalf("Tags = %#v", res.Tags)
	}
}

func TestResolverCumulativeRuleMerge(t *testing.T) {
	rules := []config.MatchRule{
		{
			Model: "*Qwen4*",
			Ref:   "google/gemma-4-12b",
			Tags:  map[string]string{"tier": "base", "region": "home"},
		},
		{
			Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
			Ref:   "unsloth/qwen4-35b-a3b",
			Tags:  map[string]string{"tier": "override"},
		},
		{
			Model: "*UD_IQ3_XXS",
			// Empty ref (tag-only): must NOT clear the earlier non-empty ref.
			Tags: map[string]string{"uncensored": "true"},
		},
	}
	r := NewResolver(newTestCatalog(), rules, true, discardLogger())
	res := r.Resolve("local", &provider.ProviderConfig{Type: "llama-server"}, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if res.Ref != "unsloth/qwen4-35b-a3b" || res.DisplayName != "Qwen4 35B A3B" {
		t.Fatalf("last non-empty ref did not win: %+v", res)
	}
	if res.Tags["region"] != "home" || res.Tags["tier"] != "override" || res.Tags["uncensored"] != "true" {
		t.Fatalf("cumulative tag merge failed: %#v", res.Tags)
	}
}

func TestResolverRuleProviderTypeConstraints(t *testing.T) {
	rules := []config.MatchRule{
		{
			Provider: "local-a",
			Model:    "my-model*",
			Ref:      "google/gemma-4-12b",
			Tags:     map[string]string{"src": "provider-a"},
		},
		{
			Type:  "ollama",
			Model: "my-model*",
			Ref:   "unsloth/qwen4-35b-a3b",
			Tags:  map[string]string{"src": "ollama-type"},
		},
	}
	r := NewResolver(newTestCatalog(), rules, false, discardLogger())

	resA := r.Resolve("local-a", &provider.ProviderConfig{Type: "llama-server"}, "my-model-1")
	if resA.DisplayName != "Gemma 4 12B" || resA.Tags["src"] != "provider-a" {
		t.Fatalf("provider constraint failed: %+v", resA)
	}

	resB := r.Resolve("local-b", &provider.ProviderConfig{Type: "ollama"}, "my-model-1")
	if resB.DisplayName != "Qwen4 35B A3B" || resB.Tags["src"] != "ollama-type" {
		t.Fatalf("type constraint failed: %+v", resB)
	}

	resC := r.Resolve("local-b", &provider.ProviderConfig{Type: "llama-server"}, "my-model-1")
	if resC.DisplayName != "my-model-1" || len(resC.Tags) != 0 {
		t.Fatalf("unmatched constraints should fall back to raw: %+v", resC)
	}
}

func TestResolverTagOnlyRule(t *testing.T) {
	rules := []config.MatchRule{
		{
			Model: "*-custom-*",
			Tags:  map[string]string{"uncensored": "true"},
		},
	}
	r := NewResolver(newTestCatalog(), rules, true, discardLogger())
	res := r.Resolve("local", nil, "org/my-custom-model:Q4_K_M")
	if res.DisplayName != "org/my-custom-model:Q4_K_M" || res.Ref != "" {
		t.Fatalf("tag-only rule should fall back name: %+v", res)
	}
	if res.Tags["uncensored"] != "true" || res.Tags["quant"] != "Q4_K_M" || res.Tags["vendor"] != "org" {
		t.Fatalf("Tags = %#v", res.Tags)
	}
}

func TestResolverExplicitTagsBeatAutoTags(t *testing.T) {
	rules := []config.MatchRule{
		{
			Model: "unsloth/*",
			Tags:  map[string]string{"quant": "CUSTOM_Q", "vendor": "my-vendor"},
		},
	}
	r := NewResolver(newTestCatalog(), rules, true, discardLogger())
	res := r.Resolve("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if res.Tags["quant"] != "CUSTOM_Q" || res.Tags["vendor"] != "my-vendor" {
		t.Fatalf("explicit rule tags did not override auto-tags: %#v", res.Tags)
	}
}

func TestResolverSuffixFallback(t *testing.T) {
	r := NewResolver(newTestCatalog(), nil, true, discardLogger())
	res := r.Resolve("local", nil, "lmstudio-community/gemma-4-12B:Q8_0")
	if res.DisplayName != "Gemma 4 12B" || res.Family != "gemma" || res.ContextSize != 131072 {
		t.Fatalf("suffix fallback failed: %+v", res)
	}
	if res.Tags["quant"] != "Q8_0" || res.Tags["vendor"] != "lmstudio-community" {
		t.Fatalf("Tags = %#v", res.Tags)
	}
}

func TestResolverRawFallbackWithoutCatalog(t *testing.T) {
	r := NewResolver(nil, nil, true, discardLogger())
	res := r.Resolve("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if res.DisplayName != "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS" || res.ContextSize != 0 {
		t.Fatalf("raw fallback failed: %+v", res)
	}
	if res.Tags["quant"] != "UD_IQ3_XXS" || res.Tags["vendor"] != "unsloth" {
		t.Fatalf("auto-tags should still apply without catalog: %#v", res.Tags)
	}
}

func TestResolverRefMissFallsBack(t *testing.T) {
	rules := []config.MatchRule{
		{
			Model: "org/gemma-4-12b:Q8_0",
			Ref:   "nonexistent/typo-model",
			Tags:  map[string]string{"tier": "test"},
		},
	}
	r := NewResolver(newTestCatalog(), rules, true, discardLogger())
	res := r.Resolve("local", nil, "org/gemma-4-12b:Q8_0")
	// Rule ref missed → falls through to suffix match ("gemma-4-12b").
	if res.DisplayName != "Gemma 4 12B" {
		t.Fatalf("ref miss should fall through to suffix: %+v", res)
	}
	if res.Tags["tier"] != "test" || res.Tags["quant"] != "Q8_0" {
		t.Fatalf("Tags = %#v", res.Tags)
	}
}

func TestResolverAutoTagDisabled(t *testing.T) {
	r := NewResolver(newTestCatalog(), nil, false, discardLogger())
	res := r.Resolve("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if len(res.Tags) != 0 {
		t.Fatalf("expected no tags when auto_tag=false, got %#v", res.Tags)
	}
}

func TestResolverLookupContextSize(t *testing.T) {
	rules := []config.MatchRule{
		{
			Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
			Ref:   "unsloth/qwen4-35b-a3b",
		},
	}
	r := NewResolver(newTestCatalog(), rules, true, discardLogger())
	if got := r.LookupContextSize("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS"); got != 262144 {
		t.Fatalf("LookupContextSize(rule hit) = %d, want 262144", got)
	}
	if got := r.LookupContextSize("local", nil, "unknown/no-match-model"); got != 0 {
		t.Fatalf("LookupContextSize(no match) = %d, want 0", got)
	}
}
