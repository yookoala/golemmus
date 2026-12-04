package agent

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

type contextSizeProvider struct {
	calls int
	size  int
	err   error
}

func (p *contextSizeProvider) GetId() string                       { return "context-size-test" }
func (p *contextSizeProvider) Ping(*provider.ProviderConfig) error { return nil }
func (p *contextSizeProvider) GetModelIds(*provider.ProviderConfig) ([]string, error) {
	return nil, nil
}
func (p *contextSizeProvider) GetModelInfo(*provider.ProviderConfig, string) (*provider.ProviderModelInfo, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	return &provider.ProviderModelInfo{ContextSize: p.size}, nil
}
func (p *contextSizeProvider) LoadModel(*provider.ProviderConfig, string) error   { return nil }
func (p *contextSizeProvider) UnloadModel(*provider.ProviderConfig, string) error { return nil }

func TestModelRegistryResolvesAndRefreshesContextSize(t *testing.T) {
	providerType := &contextSizeProvider{size: 1000}
	provider.Index.Register(providerType)
	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(`
providers:
  local:
    type: context-size-test
    model: model-a
default_provider: local
session:
  compaction:
    refresh_turns: 5
  rules:
    - match:
        id: model-a
        provider: local
      compaction:
        threshold: 80%
`), &appConfig); err != nil {
		t.Fatal(err)
	}
	registry := newModelRegistry()
	registry.ConfigureApp(&appConfig)
	for turn := 0; turn < 5; turn++ {
		if got := registry.ResolveTriggerTokens(nil, 5); got != 800 {
			t.Fatalf("turn %d trigger = %d, want 800", turn+1, got)
		}
	}
	if providerType.calls != 1 {
		t.Fatalf("GetModelInfo called %d times for first five turns, want 1", providerType.calls)
	}
	if got := registry.ResolveTriggerTokens(nil, 5); got != 800 || providerType.calls != 2 {
		t.Fatalf("refresh turn trigger/calls = %d/%d, want 800/2", got, providerType.calls)
	}
	registry.FlushContextSizeCache()
	registry.ResolveTriggerTokens(nil, 5)
	if providerType.calls != 3 {
		t.Fatalf("cache flush did not force inspection, calls = %d", providerType.calls)
	}
}

func TestModelRegistrySkipsContextSizeForConcreteAndDisabledPolicies(t *testing.T) {
	providerType := &contextSizeProvider{size: 1000}
	provider.Index.Register(providerType)
	for _, tc := range []struct {
		name, config string
		want         int
	}{
		{"concrete", "threshold: 12k", 12000},
		{"disabled", "auto: false\n        threshold: 80%", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var appConfig config.Config
			content := "providers:\n  local:\n    type: context-size-test\n    model: model-a\ndefault_provider: local\nsession:\n  rules:\n    - match: model-a\n      compaction:\n        " + tc.config + "\n"
			if err := yaml.Unmarshal([]byte(content), &appConfig); err != nil {
				t.Fatal(err)
			}
			registry := newModelRegistry()
			registry.ConfigureApp(&appConfig)
			before := providerType.calls
			if got := registry.ResolveTriggerTokens(nil, 5); got != tc.want {
				t.Fatalf("trigger = %d, want %d", got, tc.want)
			}
			if providerType.calls != before {
				t.Fatalf("GetModelInfo called for %s policy", tc.name)
			}
		})
	}
}

func TestModelRegistryCachesUnknownContextSizeAfterInspectionFailure(t *testing.T) {
	providerType := &contextSizeProvider{err: errors.New("offline")}
	provider.Index.Register(providerType)
	var appConfig config.Config
	if err := yaml.Unmarshal([]byte("providers:\n  local:\n    type: context-size-test\n    model: model-a\ndefault_provider: local\n"), &appConfig); err != nil {
		t.Fatal(err)
	}
	registry := newModelRegistry()
	registry.ConfigureApp(&appConfig)
	for i := 0; i < 3; i++ {
		if got := registry.ResolveTriggerTokens(nil, 5); got != 0 {
			t.Fatalf("trigger = %d, want 0 for unknown context", got)
		}
	}
	if providerType.calls != 1 {
		t.Fatalf("failed metadata lookup called %d times, want 1", providerType.calls)
	}
}

func TestModelRegistryRestoreLastModelDoesNotDuplicateChoiceHistory(t *testing.T) {
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	if err := database.RecordChoice("model", "model-b", "secondary"); err != nil {
		t.Fatalf("record choice: %v", err)
	}

	appConfig := &config.Config{
		DefaultProvider: "primary",
		Providers: map[string]provider.ProviderConfig{
			"primary": {
				Name:   "Primary",
				Type:   "openai",
				Model:  "model-a",
				Models: []string{"model-a"},
			},
			"secondary": {
				Name:   "Secondary",
				Type:   "openai",
				Model:  "model-b",
				Models: []string{"model-b"},
			},
		},
	}

	registry := newModelRegistry()
	registry.ConfigureApp(appConfig)
	registry.SetDB(database)

	registry.RestoreLastModel()

	state := registry.ActiveModelState()
	if state.ProviderKey != "secondary" || state.ProviderName != "Secondary" || state.ModelID != "model-b" {
		t.Fatalf("active model after restore = %+v, want secondary/Secondary/model-b", state)
	}

	counts, err := database.GetChoiceCounts("model")
	if err != nil {
		t.Fatalf("get choice counts: %v", err)
	}
	if got := counts["secondary::model-b"]; got != 1 {
		t.Fatalf("choice count for secondary::model-b = %d, want 1 (restore must not record a duplicate choice)", got)
	}
}
