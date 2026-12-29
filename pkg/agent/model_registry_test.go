package agent

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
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

// blockingModelProvider is a ProviderType whose model listing blocks until the
// test releases it, simulating a slow or unreachable provider. done signals
// that a blocked listing finally returned, so tests can synchronize with the
// discovery goroutine that called it.
type blockingModelProvider struct {
	models  []string
	release chan struct{}
	done    chan struct{}

	mu    sync.Mutex
	calls int
}

func (p *blockingModelProvider) GetId() string { return "blocking-models-test" }
func (p *blockingModelProvider) Ping(*provider.ProviderConfig) error {
	return nil
}
func (p *blockingModelProvider) GetModelIds(*provider.ProviderConfig) ([]string, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	<-p.release
	select {
	case p.done <- struct{}{}:
	default:
	}
	return p.models, nil
}
func (p *blockingModelProvider) GetModelInfo(*provider.ProviderConfig, string) (*provider.ProviderModelInfo, error) {
	return nil, nil
}
func (p *blockingModelProvider) LoadModel(*provider.ProviderConfig, string) error   { return nil }
func (p *blockingModelProvider) UnloadModel(*provider.ProviderConfig, string) error { return nil }
func (p *blockingModelProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestModelRegistryDiscoveryTimesOutSlowProviders(t *testing.T) {
	slow := &blockingModelProvider{models: []string{"slow-model"}, release: make(chan struct{}), done: make(chan struct{})}
	provider.Index.Register(slow)

	original := modelDiscoveryTimeout
	modelDiscoveryTimeout = 100 * time.Millisecond
	defer func() { modelDiscoveryTimeout = original }()

	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(`
providers:
  slow:
    name: Slow
    type: blocking-models-test
    model: slow-fallback
  fast:
    name: Fast
    models:
      - fast-model
default_provider: fast
`), &appConfig); err != nil {
		t.Fatal(err)
	}

	registry := newModelRegistry()
	registry.ConfigureApp(&appConfig)

	models := registry.ListAllModels()
	got := make(map[string]bool, len(models))
	for _, model := range models {
		got[model.ProviderKey+"/"+model.ID] = true
	}
	if !got["fast/fast-model"] {
		t.Fatalf("timed-out discovery lost the responsive provider: %v", models)
	}
	if !got["slow/slow-fallback"] {
		t.Fatalf("timed-out discovery lost the slow provider's fallback: %v", models)
	}
	if got["slow/slow-model"] {
		t.Fatalf("timed-out discovery used the unreachable listing: %v", models)
	}

	// Release the blocked fetch goroutine and wait for its signal so its
	// provider-index read happens-before the next test registers a type.
	close(slow.release)
	select {
	case <-slow.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out fetch goroutine never signaled completion")
	}
}

func TestModelRegistryCachedModelsTracksActiveRoute(t *testing.T) {
	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(`
providers:
  primary:
    name: Primary
    type: openai
    model: model-a
  secondary:
    name: Secondary
    type: openai
    model: model-b
default_provider: primary
`), &appConfig); err != nil {
		t.Fatal(err)
	}
	registry := newModelRegistry()
	registry.ConfigureApp(&appConfig)

	if cached := registry.CachedModels(); cached != nil {
		t.Fatalf("cache before any refresh = %#v, want nil", cached)
	}

	models := registry.RefreshModels()
	if len(models) != 2 {
		t.Fatalf("refreshed models = %v, want one per provider", models)
	}

	active := func(list []ModelInfo) []ModelInfo {
		var active []ModelInfo
		for _, model := range list {
			if model.IsActive {
				active = append(active, model)
			}
		}
		return active
	}
	if got := active(registry.CachedModels()); len(got) != 1 || got[0].ProviderKey != "primary" || got[0].ID != "model-a" {
		t.Fatalf("cached active models = %v, want primary/model-a", got)
	}

	if err := registry.switchActiveModel("secondary", "model-b"); err != nil {
		t.Fatalf("switch model: %v", err)
	}
	if got := active(registry.CachedModels()); len(got) != 1 || got[0].ProviderKey != "secondary" || got[0].ID != "model-b" {
		t.Fatalf("cached active models after switch = %v, want secondary/model-b", got)
	}
}

func TestModelRegistryWarmModelsCacheDedupesInFlightRefresh(t *testing.T) {
	blocking := &blockingModelProvider{models: []string{"slow-model"}, release: make(chan struct{}), done: make(chan struct{})}
	provider.Index.Register(blocking)

	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(`
providers:
  local:
    name: Local
    type: blocking-models-test
    model: fallback
default_provider: local
`), &appConfig); err != nil {
		t.Fatal(err)
	}

	registry := newModelRegistry()
	registry.ConfigureApp(&appConfig)
	registry.WarmModelsCache()
	registry.WarmModelsCache()

	close(blocking.release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if cached := registry.CachedModels(); len(cached) > 0 {
			if got := blocking.callCount(); got != 1 {
				t.Fatalf("published cache after %d refreshes, want exactly 1", got)
			}
			if cached[0].ID != "slow-model" {
				t.Fatalf("cached models = %v, want the fetched slow-model", cached)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh never published the model cache")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Once the refresh flag clears, a later warm-up must run again.
	registry.WarmModelsCache()
	deadline = time.Now().Add(2 * time.Second)
	for blocking.callCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := blocking.callCount(); got != 2 {
		t.Fatalf("warm-up after publication started %d calls, want a second refresh", got)
	}
}

type asyncLoadModelProvider struct {
	blockingModelProvider
	loadStarted chan string
	loadRelease chan struct{}
}

func (p *asyncLoadModelProvider) GetId() string { return "async-load-models-test" }
func (p *asyncLoadModelProvider) LoadModel(_ *provider.ProviderConfig, modelID string) error {
	select {
	case p.loadStarted <- modelID:
	default:
	}
	<-p.loadRelease
	return nil
}

func TestModelRegistryRestoreLastModelIsNonBlockingForDynamicProvider(t *testing.T) {
	blocking := &blockingModelProvider{
		models:  []string{"default-model", "persisted-dynamic-model"},
		release: make(chan struct{}),
		done:    make(chan struct{}, 1),
	}
	provider.Index.Register(blocking)
	t.Cleanup(func() { close(blocking.release) })

	asyncProv := &asyncLoadModelProvider{
		blockingModelProvider: blockingModelProvider{
			release: make(chan struct{}),
			done:    make(chan struct{}, 1),
		},
		loadStarted: make(chan string, 1),
		loadRelease: make(chan struct{}),
	}
	provider.Index.Register(asyncProv)
	t.Cleanup(func() {
		close(asyncProv.release)
		close(asyncProv.loadRelease)
	})

	database, err := db.InitDB(filepath.Join(t.TempDir(), "restore.sqlite"))
	if err != nil {
		t.Fatal(err)
	}

	if err := database.RecordChoice("model", "persisted-dynamic-model", "cloud"); err != nil {
		t.Fatal(err)
	}

	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(`
providers:
  cloud:
    type: blocking-models-test
    name: Cloud Provider
    model: default-model
  local-managed:
    type: async-load-models-test
    name: Local Managed
    model: default-local
    model_self_management: true
default_provider: cloud
`), &appConfig); err != nil {
		t.Fatal(err)
	}

	registry := newModelRegistry()
	registry.ConfigureApp(&appConfig)
	registry.SetDB(database)

	// RestoreLastModel must return immediately without calling GetModelIds on the blocking provider.
	done := make(chan struct{})
	go func() {
		registry.RestoreLastModel()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RestoreLastModel blocked waiting for provider GetModelIds")
	}

	if got := blocking.callCount(); got != 0 {
		t.Fatalf("RestoreLastModel called GetModelIds %d times, want 0", got)
	}
	state := registry.ActiveModelState()
	if state.ProviderKey != "cloud" || state.ModelID != "persisted-dynamic-model" {
		t.Fatalf("restored active route = %+v, want cloud/persisted-dynamic-model", state)
	}
	counts, err := database.GetChoiceCounts("model")
	if err != nil {
		t.Fatal(err)
	}
	if got := counts["cloud::persisted-dynamic-model"]; got != 1 {
		t.Fatalf("choice count for cloud::persisted-dynamic-model = %d, want 1 (no duplicate record)", got)
	}

	// ModelSelfManagement provider: RestoreLastModel must not block on LoadModel,
	// and must trigger LoadModel asynchronously in the background.
	if err := database.RecordChoice("model", "managed-model-2", "local-managed"); err != nil {
		t.Fatal(err)
	}
	done2 := make(chan struct{})
	go func() {
		registry.RestoreLastModel()
		close(done2)
	}()
	select {
	case <-done2:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RestoreLastModel blocked waiting for ModelSelfManagement LoadModel")
	}
	state = registry.ActiveModelState()
	if state.ProviderKey != "local-managed" || state.ModelID != "managed-model-2" {
		t.Fatalf("restored managed route = %+v, want local-managed/managed-model-2", state)
	}
	select {
	case loaded := <-asyncProv.loadStarted:
		if loaded != "managed-model-2" {
			t.Fatalf("async LoadModel called with %q, want managed-model-2", loaded)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected async LoadModel to be triggered for ModelSelfManagement provider")
	}
}

func TestModelRegistryRestoreLastModelRejectsInvalidStaticAndUnknownRoutes(t *testing.T) {
	blocking := &blockingModelProvider{
		release: make(chan struct{}),
		done:    make(chan struct{}, 1),
	}
	provider.Index.Register(blocking)
	t.Cleanup(func() { close(blocking.release) })

	var appConfig config.Config
	if err := yaml.Unmarshal([]byte(`
providers:
  static:
    type: blocking-models-test
    name: Static Provider
    model: allowed-1
    models:
      - allowed-1
      - allowed-2
  unregistered:
    type: totally-unregistered-provider-type
    name: Unregistered
    model: ghost-model
default_provider: static
`), &appConfig); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		providerKey string
		modelID     string
	}{
		{name: "unknown provider", providerKey: "missing", modelID: "any-model"},
		{name: "unregistered provider type", providerKey: "unregistered", modelID: "ghost-model"},
		{name: "unlisted static model", providerKey: "static", modelID: "not-in-static-list"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database, err := db.InitDB(filepath.Join(t.TempDir(), "reject.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			if err := database.RecordChoice("model", tc.modelID, tc.providerKey); err != nil {
				t.Fatal(err)
			}
			registry := newModelRegistry()
			registry.ConfigureApp(&appConfig)
			registry.SetDB(database)

			registry.RestoreLastModel()
			state := registry.ActiveModelState()
			if state.ProviderKey != "static" || state.ModelID != "allowed-1" {
				t.Fatalf("invalid persisted choice overwrote default: got %+v, want static/allowed-1", state)
			}
		})
	}
	if got := blocking.callCount(); got != 0 {
		t.Fatalf("static/invalid restore calls invoked GetModelIds %d times, want 0", got)
	}
}

type fakeAgentCatalog struct {
	entries map[string]modelcatalog.Entry
}

func (f fakeAgentCatalog) Lookup(id string) (modelcatalog.Entry, bool) {
	e, ok := f.entries[strings.ToLower(id)]
	return e, ok
}

func (f fakeAgentCatalog) MatchBySuffix(suffix string) (modelcatalog.Entry, bool) {
	for id, e := range f.entries {
		if idx := strings.LastIndex(id, "/"); idx >= 0 && id[idx+1:] == strings.ToLower(suffix) {
			return e, true
		}
	}
	return modelcatalog.Entry{}, false
}

func TestListAllModelsEnrichesFromResolver(t *testing.T) {
	cat := fakeAgentCatalog{entries: map[string]modelcatalog.Entry{
		"unsloth/qwen4-35b-a3b": {
			ID:          "unsloth/qwen4-35b-a3b",
			Name:        "Qwen4 35B A3B",
			Family:      "qwen4",
			ContextSize: 262144,
		},
	}}
	rules := []config.MatchRule{{
		Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
		Ref:   "unsloth/qwen4-35b-a3b",
	}}
	resolver := modelcatalog.NewResolver(cat, rules, true, nil)

	appConfig := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]provider.ProviderConfig{
			"local": {
				Name:   "Local",
				Type:   "llama-server",
				Model:  "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
				Models: []string{"unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS"},
			},
		},
	}

	reg := newModelRegistry()
	reg.ConfigureApp(appConfig)
	reg.SetModelResolver(resolver)

	models := reg.ListAllModels()
	if len(models) != 1 {
		t.Fatalf("len(models) = %d, want 1", len(models))
	}
	m := models[0]
	if m.ID != "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS" {
		t.Fatalf("ID mutated: %q", m.ID)
	}
	if m.DisplayName != "Qwen4 35B A3B" || m.Family != "qwen4" {
		t.Fatalf("DisplayName/Family = %q/%q, want Qwen4 35B A3B/qwen4", m.DisplayName, m.Family)
	}
	if m.Tags["quant"] != "UD_IQ3_XXS" || m.Tags["vendor"] != "unsloth" {
		t.Fatalf("Tags = %#v", m.Tags)
	}
}

func TestListAllModelsWithoutResolverKeepsRawIDs(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]provider.ProviderConfig{
			"local": {
				Name:   "Local",
				Type:   "llama-server",
				Model:  "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
				Models: []string{"b-model", "a-model"},
			},
		},
	}

	reg := newModelRegistry()
	reg.ConfigureApp(appConfig)

	models := reg.ListAllModels()
	if len(models) != 2 || models[0].ID != "a-model" || models[1].ID != "b-model" {
		t.Fatalf("unexpected models: %+v", models)
	}
	for _, m := range models {
		if m.DisplayName != "" || m.Family != "" || len(m.Tags) != 0 {
			t.Fatalf("expected zero enrichment without resolver, got %+v", m)
		}
	}
}

func TestListAllModelsEnrichesQuantVariantsSeparately(t *testing.T) {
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

	appConfig := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]provider.ProviderConfig{
			"local": {
				Name: "Local",
				Type: "llama-server",
				Models: []string{
					"unsloth/Qwen4-35B-A3B-GGUF:Q4_K_M",
					"unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
				},
			},
		},
	}

	reg := newModelRegistry()
	reg.ConfigureApp(appConfig)
	reg.SetModelResolver(resolver)

	models := reg.ListAllModels()
	if len(models) != 2 {
		t.Fatalf("len(models) = %d, want 2", len(models))
	}
	if models[0].DisplayName != "Qwen4 35B A3B" || models[1].DisplayName != "Qwen4 35B A3B" {
		t.Fatalf("expected shared display name, got %q and %q", models[0].DisplayName, models[1].DisplayName)
	}
	if models[0].Tags["quant"] != "Q4_K_M" || models[1].Tags["quant"] != "UD_IQ3_XXS" {
		t.Fatalf("expected distinct quant tags, got %#v and %#v", models[0].Tags, models[1].Tags)
	}
}

func TestResolveContextSizeCatalogFallback(t *testing.T) {
	zeroProv := &contextSizeProvider{size: 0}
	provider.Index.Register(zeroProv)

	cat := fakeAgentCatalog{entries: map[string]modelcatalog.Entry{
		"unsloth/qwen4-35b-a3b": {
			ID:          "unsloth/qwen4-35b-a3b",
			Name:        "Qwen4 35B A3B",
			ContextSize: 262144,
		},
	}}
	rules := []config.MatchRule{{
		Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
		Ref:   "unsloth/qwen4-35b-a3b",
	}}
	resolver := modelcatalog.NewResolver(cat, rules, true, nil)

	appConfig := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]provider.ProviderConfig{
			"local": {
				Name:  "Local",
				Type:  "context-size-test",
				Model: "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
			},
		},
	}

	reg := newModelRegistry()
	reg.ConfigureApp(appConfig)
	reg.SetModelResolver(resolver)

	if got := reg.ResolveContextSize(5); got != 262144 {
		t.Fatalf("provider 0 fallback = %d, want 262144", got)
	}

	// Provider-reported > 0 always wins over catalog.
	zeroProv.size = 4096
	reg.FlushContextSizeCache()
	if got := reg.ResolveContextSize(5); got != 4096 {
		t.Fatalf("provider 4096 = %d, want 4096", got)
	}
}

func TestInspectModelEnrichesCatalogMetadataAndContextFallback(t *testing.T) {
	prov := &contextSizeProvider{size: 0}
	provider.Index.Register(prov)

	cat := fakeAgentCatalog{entries: map[string]modelcatalog.Entry{
		"unsloth/qwen4-35b-a3b": {
			ID:          "unsloth/qwen4-35b-a3b",
			Name:        "Qwen4 35B A3B",
			Family:      "qwen4",
			ContextSize: 262144,
		},
	}}
	rules := []config.MatchRule{{
		Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
		Ref:   "unsloth/qwen4-35b-a3b",
		Tags:  map[string]string{"uncensored": "true"},
	}}
	resolver := modelcatalog.NewResolver(cat, rules, true, nil)

	secretKey := "super-secret-api-key-do-not-leak"
	appConfig := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]provider.ProviderConfig{
			"local": {
				Name:   "Local",
				Type:   "context-size-test",
				APIKey: secretKey,
				Model:  "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
			},
		},
	}

	reg := newModelRegistry()
	reg.ConfigureApp(appConfig)
	reg.SetModelResolver(resolver)

	// Provider returns 0 → catalog fills ContextSize + DisplayName + Family + Tags.
	details := reg.InspectModel(context.Background(), "local", "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if details.DisplayName != "Qwen4 35B A3B" || details.Family != "qwen4" || details.ContextSize != 262144 {
		t.Fatalf("unexpected details: %+v", details)
	}
	if details.Tags["quant"] != "UD_IQ3_XXS" || details.Tags["uncensored"] != "true" {
		t.Fatalf("Tags = %#v", details.Tags)
	}
	rawJSON, _ := json.Marshal(details)
	if strings.Contains(string(rawJSON), secretKey) {
		t.Fatalf("InspectModel leaked provider API key: %s", string(rawJSON))
	}

	// Provider returns 4096 → provider ContextSize wins over catalog 262144.
	prov.size = 4096
	details2 := reg.InspectModel(context.Background(), "local", "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if details2.ContextSize != 4096 {
		t.Fatalf("provider ContextSize 4096 overwritten: got %d", details2.ContextSize)
	}
	if details2.DisplayName != "Qwen4 35B A3B" {
		t.Fatalf("DisplayName = %q, want Qwen4 35B A3B", details2.DisplayName)
	}
}
