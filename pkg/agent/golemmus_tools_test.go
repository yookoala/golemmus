package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
	"github.com/yookoala/golemmus/pkg/provider"
)

func TestGolemmusModelsToolListsLocalModelsAndActiveMarker(t *testing.T) {
	a := NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "local-provider",
		Providers: map[string]provider.ProviderConfig{
			"local-provider": {Name: "Local Provider", Model: "active-model", Models: []string{"active-model", "other-model"}},
		},
	}))
	remote := newTestRemoteExecutor(t.TempDir(), "remote-models", "remote models")
	if err := a.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(): %v", err)
	}

	output, err := a.tools.UseWithDiagnostics(context.Background(), "golemmus_models", `{}`)
	if err != nil {
		t.Fatalf("golemmus_models: %v", err)
	}
	for _, want := range []string{"local-provider/active-model", "Local Provider", "active-model", "other-model", `"active":true`} {
		if !strings.Contains(output, want) {
			t.Errorf("golemmus_models output %q does not contain %q", output, want)
		}
	}
	if remote.calls != 0 {
		t.Fatalf("remote executor received %d calls for local inspection tool", remote.calls)
	}
}

func TestGolemmusModelsToolIncludesDisplayNames(t *testing.T) {
	cat := fakeAgentCatalog{entries: map[string]modelcatalog.Entry{
		"unsloth/qwen4-35b-a3b": {
			ID:   "unsloth/qwen4-35b-a3b",
			Name: "Qwen4 35B A3B",
		},
	}}
	rules := []config.MatchRule{{
		Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
		Ref:   "unsloth/qwen4-35b-a3b",
	}}
	resolver := modelcatalog.NewResolver(cat, rules, true, nil)

	a := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "local",
			Providers: map[string]provider.ProviderConfig{
				"local": {
					Name:   "Local",
					Model:  "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
					Models: []string{"unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS", "plain-model"},
				},
			},
		}),
		WithModelResolver(resolver),
	)

	output, err := a.tools.UseWithDiagnostics(context.Background(), "golemmus_models", `{}`)
	if err != nil {
		t.Fatalf("golemmus_models: %v", err)
	}

	var items []map[string]any
	if err := json.Unmarshal([]byte(output), &items); err != nil {
		t.Fatalf("unmarshal golemmus_models output %q: %v", output, err)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	byModel := make(map[string]map[string]any, len(items))
	for _, it := range items {
		byModel[it["model"].(string)] = it
	}

	enriched := byModel["local/unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS"]
	if enriched["name"] != "Qwen4 35B A3B" {
		t.Fatalf("enriched name = %v, want Qwen4 35B A3B", enriched["name"])
	}
	tags, ok := enriched["tags"].(map[string]any)
	if !ok || tags["quant"] != "UD_IQ3_XXS" || tags["vendor"] != "unsloth" {
		t.Fatalf("enriched tags = %#v", enriched["tags"])
	}

	plain := byModel["local/plain-model"]
	if plain["name"] != "plain-model" {
		t.Fatalf("plain name = %v, want plain-model", plain["name"])
	}
	if _, hasTags := plain["tags"]; hasTags {
		t.Fatalf("plain item should omit tags, got %#v", plain["tags"])
	}
}

func TestGolemmusAgentsToolListsAndInspectsLocalProfiles(t *testing.T) {
	localDir := t.TempDir()
	profileDir := filepath.Join(localDir, ".golemmus", "agents")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	profilePath := filepath.Join(profileDir, "reviewer.md")
	profile := "---\ndescription: Reviews changes\nmodel: local-provider/reviewer-model\npermissions:\n  - action: read\n    resource: '**'\n    effect: allow\n---\nReview the code carefully.\n"
	if err := os.WriteFile(profilePath, []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	a := NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "local-provider",
		Providers:       map[string]provider.ProviderConfig{"local-provider": {Model: "active-model", Models: []string{"active-model"}}},
	}))
	a.spec.SetAgentDirs([]string{profileDir})
	a.spec.profile.mu.Lock()
	a.spec.profile.workDir = localDir
	a.spec.profile.localWorkDir = localDir
	a.spec.profile.mu.Unlock()
	remote := newTestRemoteExecutor(t.TempDir(), "remote-agents", "remote agents")
	if err := a.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(): %v", err)
	}

	listed, err := a.tools.UseWithDiagnostics(context.Background(), "golemmus_agents", `{}`)
	if err != nil {
		t.Fatalf("golemmus_agents list: %v", err)
	}
	for _, want := range []string{`"name":"default"`, `"name":"reviewer"`, "Reviews changes", "local-provider/reviewer-model"} {
		if !strings.Contains(listed, want) {
			t.Errorf("profile list %q does not contain %q", listed, want)
		}
	}
	details, err := a.tools.UseWithDiagnostics(context.Background(), "golemmus_agents", `{"name":"reviewer"}`)
	if err != nil {
		t.Fatalf("golemmus_agents inspect: %v", err)
	}
	for _, want := range []string{"Reviews changes", "local-provider/reviewer-model", "permissions", "Review the code carefully."} {
		if !strings.Contains(details, want) {
			t.Errorf("profile details %q do not contain %q", details, want)
		}
	}
	if remote.calls != 0 {
		t.Fatalf("remote executor received %d calls for local inspection tools", remote.calls)
	}
}

func TestGolemmusAgentsMDToolReadsLocalAgentsMD(t *testing.T) {
	localDir := t.TempDir()
	content := "Local harness instructions."
	if err := os.WriteFile(filepath.Join(localDir, "AGENTS.md"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	a := NewAgent()
	a.spec.profile.mu.Lock()
	a.spec.profile.workDir = localDir
	a.spec.profile.localWorkDir = localDir
	a.spec.profile.mu.Unlock()
	remoteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(remoteDir, "AGENTS.md"), []byte("Remote instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	remote := newTestRemoteExecutor(remoteDir, "remote-agents-md", "remote agents md")
	if err := a.SwitchExecutor(remote); err != nil {
		t.Fatalf("SwitchExecutor(): %v", err)
	}
	output, err := a.tools.UseWithDiagnostics(context.Background(), "golemmus_agents_md", `{}`)
	if err != nil {
		t.Fatalf("golemmus_agents_md: %v", err)
	}
	if output != content {
		t.Fatalf("golemmus_agents_md output = %q, want local contents", output)
	}
	if err := os.Remove(filepath.Join(localDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	output, err = a.tools.UseWithDiagnostics(context.Background(), "golemmus_agents_md", `{}`)
	if err != nil {
		t.Fatalf("golemmus_agents_md without file: %v", err)
	}
	if output != "No local AGENTS.md found." {
		t.Fatalf("missing-file output = %q", output)
	}
}
