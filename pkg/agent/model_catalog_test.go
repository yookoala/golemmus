package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
)

// fakeModelDiscovery is a deterministic ModelDiscovery double. It answers from
// fixed tables keyed by provider type, records the provider types it was asked
// about, and never touches a network.
type fakeModelDiscovery struct {
	mu     sync.Mutex
	models map[string][]string
	errs   map[string]error
	calls  []string
	// onCall runs after the call is recorded, before the table answer is
	// returned. Tests use it to cancel a context or edit the caller's config
	// while a listing is in progress.
	onCall func(cfg provider.ProviderConfig, callIndex int)
}

func (d *fakeModelDiscovery) DiscoverModels(ctx context.Context, cfg provider.ProviderConfig) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	index := len(d.calls)
	d.calls = append(d.calls, cfg.Type)
	d.mu.Unlock()
	if d.onCall != nil {
		d.onCall(cfg, index)
	}
	if err := d.errs[cfg.Type]; err != nil {
		return nil, err
	}
	return d.models[cfg.Type], nil
}

func (d *fakeModelDiscovery) calledTypes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

// catalogTestConfig has one provider with a hardcoded model list and one
// provider that needs discovery.
func catalogTestConfig() *config.Config {
	return &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Type: "catalog-type-a", Model: "model-a1", Models: []string{"model-a1", "model-a2"}},
			"provider-b": {Name: "Provider B", Type: "catalog-type-b", Model: "model-b"},
		},
	}
}

func newCatalogTestDiscovery() *fakeModelDiscovery {
	return &fakeModelDiscovery{
		models: map[string][]string{"catalog-type-b": {"model-b1", "model-b2"}},
	}
}

// assertModelOrder compares a listing against the exact order it should report.
func assertModelOrder(t *testing.T, got []ModelInfo, want []string, purpose string) {
	t.Helper()
	keys := modelKeys(got)
	if len(keys) != len(want) {
		t.Fatalf("model list = %v, want %s %v", keys, purpose, want)
	}
	for index := range want {
		if keys[index] != want[index] {
			t.Fatalf("model order = %v, want %s %v", keys, purpose, want)
		}
	}
}

// receiveQuietly reports the event that arrives within a short grace period, or
// nil when the agent stays quiet.
func receiveQuietly(t *testing.T, events <-chan *Event) *Event {
	t.Helper()
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case event := <-events:
		return event
	case <-timer.C:
		return nil
	}
}

// catalogCancellationConfig adds a third provider after the discovered one, so
// a cancellation during discovery has a provider that must not be queried.
func catalogCancellationConfig() *config.Config {
	return &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a", Models: []string{"model-a1"}},
			"provider-b": {Name: "Provider B", Type: "catalog-type-b", Model: "model-b"},
			"provider-c": {Name: "Provider C", Model: "model-c", Models: []string{"model-c1"}},
		},
	}
}

func TestModelCatalogListsConfiguredModelsWithoutDiscovery(t *testing.T) {
	discovery := newCatalogTestDiscovery()
	catalog := newModelCatalog(catalogTestConfig(), discovery, nil)

	got, err := catalog.List(context.Background(), model.Ref{ProviderKey: "provider-a", ID: "model-a1"})
	if err != nil {
		t.Fatalf("list configured models: %v", err)
	}
	want := []string{"provider-a/model-a1", "provider-a/model-a2", "provider-b/model-b1", "provider-b/model-b2"}
	assertModelOrder(t, got, want, "configured lists then discovered models")
	if called := discovery.calledTypes(); len(called) != 1 || called[0] != "catalog-type-b" {
		t.Fatalf("discovery calls = %v, want only the provider without a hardcoded list", called)
	}
}

func TestModelCatalogDiscoveryFailureFallsBackToConfiguredModel(t *testing.T) {
	discovery := newCatalogTestDiscovery()
	discovery.errs = map[string]error{"catalog-type-b": errors.New("provider unreachable")}
	catalog := newModelCatalog(catalogTestConfig(), discovery, nil)

	got, err := catalog.List(context.Background(), model.Ref{ProviderKey: "provider-b", ID: "model-b"})
	if err != nil {
		t.Fatalf("list with a failing provider: %v", err)
	}
	want := []string{"provider-a/model-a1", "provider-a/model-a2", "provider-b/model-b"}
	if len(got) != len(want) || modelKeys(got)[2] != want[2] {
		t.Fatalf("model list = %v, want the configured-model fallback %v", modelKeys(got), want)
	}
	if !got[2].IsActive {
		t.Fatal("the fallback model must project the supplied active identity")
	}
}

func TestModelCatalogEmptyDiscoveryResultFallsBackToConfiguredModel(t *testing.T) {
	discovery := newCatalogTestDiscovery()
	discovery.models = map[string][]string{"catalog-type-b": {}}
	catalog := newModelCatalog(catalogTestConfig(), discovery, nil)

	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list with an empty provider answer: %v", err)
	}
	if len(got) != 3 || got[2].ProviderKey != "provider-b" || got[2].ID != "model-b" {
		t.Fatalf("model list = %v, want the configured-model fallback for provider-b", modelKeys(got))
	}
	for _, info := range got {
		if info.IsActive {
			t.Fatalf("an empty active identity marked %s/%s active", info.ProviderKey, info.ID)
		}
	}
}

func TestModelCatalogMissingProviderTypeFallsBackToConfiguredModel(t *testing.T) {
	// The production discovery seam reports an unregistered provider type as an
	// error, and the catalog keeps the configured-model fallback for it.
	emptyIndex := provider.NewProviderTypeIndex()
	catalog := newModelCatalog(catalogTestConfig(), newProviderTypeDiscovery(emptyIndex), nil)

	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list with an unregistered provider type: %v", err)
	}
	if len(got) != 3 || got[2].ProviderKey != "provider-b" || got[2].ID != "model-b" {
		t.Fatalf("model list = %v, want the configured-model fallback for provider-b", modelKeys(got))
	}
}

func TestModelCatalogNilConfigListsNoModels(t *testing.T) {
	catalog := newModelCatalog(nil, newCatalogTestDiscovery(), nil)
	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list without a configuration: %v", err)
	}
	if got != nil {
		t.Fatalf("model list = %v, want nil without a configuration", modelKeys(got))
	}
}

func TestModelCatalogWithoutADiscoverySeamReportsConfiguredListsAndFallbacks(t *testing.T) {
	// Documented shape: a catalog composed without a seam asks no provider and
	// answers from configured lists plus configured fallbacks. Only building a
	// catalog directly can produce that shape; NewAgent always fills the
	// default registry, so an agent never has a nil seam.
	catalog := newModelCatalog(catalogTestConfig(), nil, nil)
	got, err := catalog.List(context.Background(), model.Ref{ProviderKey: "provider-b", ID: "model-b"})
	if err != nil {
		t.Fatalf("list without a seam: %v", err)
	}
	want := []string{"provider-a/model-a1", "provider-a/model-a2", "provider-b/model-b"}
	assertModelOrder(t, got, want, "the configured list and the configured fallback")
}

func TestModelCatalogRanksUsageDescendingThenAlphabeticalTieBreakers(t *testing.T) {
	store := &countingPreferences{fakeModelPreferences: &fakeModelPreferences{counts: map[model.Ref]int{
		{ProviderKey: "provider-b", ID: "model-b2"}: 7,
		{ProviderKey: "provider-a", ID: "model-a2"}: 3,
	}}}
	catalog := newModelCatalog(catalogTestConfig(), newCatalogTestDiscovery(), store)

	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list with usage counts: %v", err)
	}
	if store.reads != 1 {
		t.Fatalf("usage reads = %d, want exactly one read per query", store.reads)
	}
	want := []string{
		"provider-b/model-b2",
		"provider-a/model-a2",
		"provider-a/model-a1",
		"provider-b/model-b1",
	}
	assertModelOrder(t, got, want, "usage descending then alphabetical")
}

func TestModelCatalogRankingFallsBackToAlphabeticalWhenUsageCountsFail(t *testing.T) {
	store := &fakeModelPreferences{
		counts:    map[model.Ref]int{{ProviderKey: "provider-b", ID: "model-b2"}: 7},
		countsErr: errors.New("usage counts unavailable"),
	}
	catalog := newModelCatalog(catalogTestConfig(), newCatalogTestDiscovery(), store)

	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list with a failing usage read: %v", err)
	}
	want := []string{
		"provider-a/model-a1",
		"provider-a/model-a2",
		"provider-b/model-b1",
		"provider-b/model-b2",
	}
	assertModelOrder(t, got, want, "the alphabetical fallback after a failed usage read")
}

func TestModelCatalogRankingIsDeterministicForEqualNamesAndIDs(t *testing.T) {
	// Two providers report the same model ID under the same provider name. The
	// alphabetical tie-breakers cannot separate them, so the catalog's final
	// provider-key tie-break decides the order, and it decides it the same way
	// every time.
	appConfig := &config.Config{
		DefaultProvider: "provider-b",
		Providers: map[string]provider.ProviderConfig{
			"provider-b": {Name: "Same Name", Model: "shared", Models: []string{"shared"}},
			"provider-a": {Name: "Same Name", Model: "shared", Models: []string{"shared"}},
		},
	}
	catalog := newModelCatalog(appConfig, newCatalogTestDiscovery(), nil)

	var first []string
	for round := 0; round < 20; round++ {
		got, err := catalog.List(context.Background(), model.Ref{})
		if err != nil {
			t.Fatalf("list round %d: %v", round, err)
		}
		keys := modelKeys(got)
		if round == 0 {
			first = keys
			continue
		}
		if len(keys) != len(first) {
			t.Fatalf("round %d list = %v, want %v", round, keys, first)
		}
		for index := range first {
			if keys[index] != first[index] {
				t.Fatalf("round %d order = %v, want the stable order %v", round, keys, first)
			}
		}
	}
	if len(first) != 2 || first[0] != "provider-a/shared" || first[1] != "provider-b/shared" {
		t.Fatalf("stable order = %v, want provider-key tie-break %v", first, []string{"provider-a/shared", "provider-b/shared"})
	}
}

func TestModelCatalogActiveProjectionDoesNotLeakBetweenCallers(t *testing.T) {
	catalog := newModelCatalog(catalogTestConfig(), newCatalogTestDiscovery(), nil)

	first, err := catalog.List(context.Background(), model.Ref{ProviderKey: "provider-a", ID: "model-a2"})
	if err != nil {
		t.Fatalf("first projection: %v", err)
	}
	second, err := catalog.List(context.Background(), model.Ref{ProviderKey: "provider-b", ID: "model-b2"})
	if err != nil {
		t.Fatalf("second projection: %v", err)
	}

	activeKeys := func(models []ModelInfo) []string {
		var active []string
		for _, info := range models {
			if info.IsActive {
				active = append(active, info.ProviderKey+"/"+info.ID)
			}
		}
		return active
	}
	if got := activeKeys(first); len(got) != 1 || got[0] != "provider-a/model-a2" {
		t.Fatalf("first projection active set = %v, want provider-a/model-a2", got)
	}
	if got := activeKeys(second); len(got) != 1 || got[0] != "provider-b/model-b2" {
		t.Fatalf("second projection active set = %v, want provider-b/model-b2", got)
	}
	// The catalog holds no active state: a third query with no identity marks
	// nothing active, and the earlier results are unchanged.
	third, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("third projection: %v", err)
	}
	if got := activeKeys(third); len(got) != 0 {
		t.Fatalf("third projection active set = %v, want none", got)
	}
	if got := activeKeys(first); len(got) != 1 || got[0] != "provider-a/model-a2" {
		t.Fatalf("the first projection changed after later queries: %v", got)
	}
}

func TestModelCatalogListingNeverLoadsUnloadsOrRecords(t *testing.T) {
	var mu sync.Mutex
	var operations []string
	// A registry of the test's own: the catalog reaches providers only through
	// the seam it was given, and this test needs no process-global registration.
	index := provider.NewProviderTypeIndex()
	index.Register(&MockProvider{
		id: "catalog-lifecycle",
		modelsFunc: func(*provider.ProviderConfig) ([]string, error) {
			mu.Lock()
			operations = append(operations, "list")
			mu.Unlock()
			return []string{"served"}, nil
		},
		loadFunc: func(_ *provider.ProviderConfig, modelID string) error {
			mu.Lock()
			operations = append(operations, "load:"+modelID)
			mu.Unlock()
			return nil
		},
		unloadFunc: func(_ *provider.ProviderConfig, modelID string) error {
			mu.Lock()
			operations = append(operations, "unload:"+modelID)
			mu.Unlock()
			return nil
		},
	})
	store := &fakeModelPreferences{counts: map[model.Ref]int{}}
	appConfig := &config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {Name: "Managed", Type: "catalog-lifecycle", Model: "served", ModelSelfManagement: true},
		},
	}
	catalog := newModelCatalog(appConfig, newProviderTypeDiscovery(index), store)

	for _, identity := range []model.Ref{{ProviderKey: "managed", ID: "served"}, {}} {
		if _, err := catalog.List(context.Background(), identity); err != nil {
			t.Fatalf("list as %v: %v", identity, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(operations) != 2 || operations[0] != "list" || operations[1] != "list" {
		t.Fatalf("provider operations = %v, want only model listing", operations)
	}
	if len(store.recorded) != 0 {
		t.Fatalf("listing recorded model selections: %v", store.recorded)
	}
}

func TestModelCatalogListingIsStableAgainstConfigEditsDuringDiscovery(t *testing.T) {
	appConfig := catalogTestConfig()
	discovery := newCatalogTestDiscovery()
	// The provider answers while the caller's configuration is edited under it.
	discovery.onCall = func(cfg provider.ProviderConfig, callIndex int) {
		appConfig.DefaultProvider = "provider-c"
		appConfig.Providers["provider-c"] = provider.ProviderConfig{Name: "Provider C", Model: "model-c", Models: []string{"model-c"}}
		edited := appConfig.Providers["provider-a"]
		edited.Models = append(edited.Models, "model-a3")
		appConfig.Providers["provider-a"] = edited
	}
	catalog := newModelCatalog(appConfig, discovery, nil)

	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list while the configuration is edited: %v", err)
	}
	want := []string{"provider-a/model-a1", "provider-a/model-a2", "provider-b/model-b1", "provider-b/model-b2"}
	assertModelOrder(t, got, want, "the snapshot taken before the edits")
}

func TestModelCatalogSnapshotIsolatesProvidersNotYetVisitedFromConfigEdits(t *testing.T) {
	// The defensive copy has to cover the providers a listing has not reached
	// yet: editing a hardcoded model list in place, through the slice the
	// caller still owns, must not change what the same listing reports.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Type: "catalog-type-b", Model: "model-a"},
			"provider-b": {Name: "Provider B", Model: "model-b1", Models: []string{"model-b1", "model-b2"}},
		},
	}
	discovery := newCatalogTestDiscovery()
	discovery.onCall = func(cfg provider.ProviderConfig, callIndex int) {
		once.Do(func() { close(entered) })
		<-release
	}
	catalog := newModelCatalog(appConfig, discovery, nil)

	type outcome struct {
		models []ModelInfo
		err    error
	}
	listed := make(chan outcome, 1)
	go func() {
		models, err := catalog.List(context.Background(), model.Ref{})
		listed <- outcome{models, err}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("the provider query never started")
	}

	// provider-b has not been visited yet. Its configured list is edited in
	// place through the slice the caller still owns, its whole entry is
	// replaced, and a provider is added, all while the earlier provider's query
	// is still open.
	appConfig.Providers["provider-b"].Models[0] = "model-b-edited"
	replaced := appConfig.Providers["provider-b"]
	replaced.Model = "model-b-replaced"
	appConfig.Providers["provider-b"] = replaced
	appConfig.Providers["provider-c"] = provider.ProviderConfig{Name: "Provider C", Model: "model-c", Models: []string{"model-c"}}
	close(release)

	var result outcome
	select {
	case result = <-listed:
	case <-time.After(time.Second):
		t.Fatal("the listing never completed after the query was released")
	}
	if result.err != nil {
		t.Fatalf("list with a blocked provider: %v", result.err)
	}
	want := []string{"provider-a/model-b1", "provider-a/model-b2", "provider-b/model-b1", "provider-b/model-b2"}
	assertModelOrder(t, result.models, want, "the snapshot taken before the edits")
}

func TestModelCatalogAlreadyCanceledListingQueriesNoProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	discovery := newCatalogTestDiscovery()
	catalog := newModelCatalog(catalogTestConfig(), discovery, nil)

	got, err := catalog.List(ctx, model.Ref{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled listing error = %v, want context.Canceled", err)
	}
	if len(got) != 0 {
		t.Fatalf("canceled listing returned %v, want nothing", modelKeys(got))
	}
	if called := discovery.calledTypes(); len(called) != 0 {
		t.Fatalf("canceled listing queried %v, want no provider", called)
	}
}

func TestModelCatalogCancellationStopsBeforeTheNextProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	discovery := newCatalogTestDiscovery()
	// The middle provider answers, and answering is what cancels the listing.
	// A provider adapter cannot be interrupted mid-request, so the honest
	// contract is: the answer that already completed is kept, and no further
	// provider is queried.
	discovery.onCall = func(cfg provider.ProviderConfig, callIndex int) {
		if cfg.Type == "catalog-type-b" {
			cancel()
		}
	}
	catalog := newModelCatalog(catalogCancellationConfig(), discovery, nil)

	got, err := catalog.List(ctx, model.Ref{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled listing error = %v, want context.Canceled", err)
	}
	want := []string{"provider-a/model-a1", "provider-b/model-b1", "provider-b/model-b2"}
	assertModelOrder(t, got, want, "only the providers already visited")
	if called := discovery.calledTypes(); len(called) != 1 {
		t.Fatalf("provider queries after cancellation = %v, want only the in-flight one", called)
	}
}

// countingPreferences reports how often a listing read the ranking input.
type countingPreferences struct {
	*fakeModelPreferences
	reads int
}

func (prefs *countingPreferences) UsageCounts(ctx context.Context) (map[model.Ref]int, error) {
	prefs.reads++
	return prefs.fakeModelPreferences.UsageCounts(ctx)
}

func TestModelCatalogCancellationStopsFurtherProviderAndPreferenceIO(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &countingPreferences{fakeModelPreferences: &fakeModelPreferences{
		counts: map[model.Ref]int{{ProviderKey: "provider-b", ID: "model-b2"}: 7},
	}}
	discovery := newCatalogTestDiscovery()
	discovery.onCall = func(cfg provider.ProviderConfig, callIndex int) {
		if cfg.Type == "catalog-type-b" {
			cancel()
		}
	}
	catalog := newModelCatalog(catalogCancellationConfig(), discovery, store)

	got, err := catalog.List(ctx, model.Ref{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled listing error = %v, want context.Canceled", err)
	}
	// The gathered models are reported in the alphabetical order that needs no
	// preference read, and no further I/O was attempted.
	want := []string{"provider-a/model-a1", "provider-b/model-b1", "provider-b/model-b2"}
	assertModelOrder(t, got, want, "the gathered models")
	if store.reads != 0 {
		t.Fatalf("a canceled listing read the preference store %d times, want no further reads", store.reads)
	}
	if called := discovery.calledTypes(); len(called) != 1 {
		t.Fatalf("provider queries after cancellation = %v, want only the in-flight one", called)
	}
}

func TestModelDiscoveryCannotInterruptAnInFlightAdapterRequest(t *testing.T) {
	// Documented adapter limitation: ProviderType.GetModelIds takes no context,
	// so a canceled listing cannot interrupt a request that has already been
	// issued. The request is bounded instead by the provider package's shared
	// HTTP client timeout (10s, pkg/provider/provider_types.go).
	requested := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requested)
		time.Sleep(60 * time.Millisecond)
		_, _ = w.Write([]byte(`{"models":[{"name":"slow-model"}]}`))
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	catalog := newModelCatalog(&config.Config{
		DefaultProvider: "ollama-like",
		Providers: map[string]provider.ProviderConfig{
			"ollama-like": {Name: "Ollama", Type: "ollama", BaseURL: server.URL, Model: "configured-fallback"},
		},
	}, newProviderTypeDiscovery(provider.Index), nil)

	type outcome struct {
		models []ModelInfo
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		models, err := catalog.List(ctx, model.Ref{})
		done <- outcome{models, err}
	}()
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("the ollama adapter request never reached the fixture server")
	}
	cancel()

	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("listing error = %v, want the in-flight adapter answer to be kept", result.err)
		}
		if keys := modelKeys(result.models); len(keys) != 1 || keys[0] != "ollama-like/slow-model" {
			t.Fatalf("model list = %v, want the model the adapter already fetched", keys)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the canceled listing never returned")
	}
}

func TestModelCatalogFallsBackOnMalformedProviderResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json at all`))
	}))
	defer server.Close()

	catalog := newModelCatalog(&config.Config{
		DefaultProvider: "ollama-like",
		Providers: map[string]provider.ProviderConfig{
			"ollama-like": {Name: "Ollama", Type: "ollama", BaseURL: server.URL, Model: "configured-fallback"},
		},
	}, newProviderTypeDiscovery(provider.Index), nil)

	got, err := catalog.List(context.Background(), model.Ref{})
	if err != nil {
		t.Fatalf("list with a malformed provider response: %v", err)
	}
	if keys := modelKeys(got); len(keys) != 1 || keys[0] != "ollama-like/configured-fallback" {
		t.Fatalf("model list = %v, want the configured-model fallback", keys)
	}
}

func TestModelCatalogAllowsUsesTheSameRulesAsListing(t *testing.T) {
	discovery := newCatalogTestDiscovery()
	discovery.errs = map[string]error{"catalog-type-c": errors.New("provider unreachable")}
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Type: "catalog-type-a", Model: "model-a", Models: []string{"model-a1"}},
			"provider-b": {Name: "Provider B", Type: "catalog-type-b", Model: "model-b"},
			"provider-c": {Name: "Provider C", Type: "catalog-type-c", Model: "model-c"},
		},
	}
	catalog := newModelCatalog(appConfig, discovery, nil)

	allowed := []model.Ref{
		{ProviderKey: "provider-a", ID: "model-a1"},
		{ProviderKey: "provider-b", ID: "model-b1"},
		{ProviderKey: "provider-c", ID: "model-c"},
	}
	for _, ref := range allowed {
		info, ok := catalog.Allows(context.Background(), ref)
		if !ok {
			t.Fatalf("Allows(%s/%s) = false, want the catalog to allow it", ref.ProviderKey, ref.ID)
		}
		if info.ProviderKey != ref.ProviderKey || info.ID != ref.ID || !info.IsActive {
			t.Fatalf("Allows(%s/%s) descriptor = %+v, want the projected identity", ref.ProviderKey, ref.ID, info)
		}
	}
	refused := []model.Ref{
		{ProviderKey: "provider-a", ID: "model-a9"},
		{ProviderKey: "provider-b", ID: "model-b9"},
		{ProviderKey: "provider-c", ID: "model-b"},
		{ProviderKey: "provider-d", ID: "model-a1"},
	}
	for _, ref := range refused {
		if info, ok := catalog.Allows(context.Background(), ref); ok {
			t.Fatalf("Allows(%s/%s) = %+v, want the catalog to refuse it", ref.ProviderKey, ref.ID, info)
		}
	}
	store := &fakeModelPreferences{}
	repeat := newModelCatalog(appConfig, discovery, store)
	if _, ok := repeat.Allows(context.Background(), model.Ref{ProviderKey: "provider-b", ID: "model-b1"}); !ok {
		t.Fatal("repeated validation must stay allowed")
	}
	if len(store.recorded) != 0 {
		t.Fatalf("validation recorded model selections: %v", store.recorded)
	}
}

// TestModelCatalogAllowsProviderMatchesAllowsForRepresentativeShapes pins the
// equivalence the model controller's boundary recheck depends on: asking one
// provider about one identity and running the full listing answer the same
// availability, with the same descriptor. The controller validates with the
// single-provider form because a full listing would make an install wait on a
// provider it is not about to use, so the equivalence is pinned as a test rather
// than left as a claim for the plans that reuse it.
func TestModelCatalogAllowsProviderMatchesAllowsForRepresentativeShapes(t *testing.T) {
	failing := newCatalogTestDiscovery()
	failing.errs = map[string]error{"catalog-type-b": errors.New("provider unreachable")}
	empty := newCatalogTestDiscovery()
	empty.models = map[string][]string{"catalog-type-b": {}}

	for _, test := range []struct {
		name      string
		discovery ModelDiscovery
		ref       model.Ref
		want      bool
		canceled  bool
	}{
		{name: "hardcoded list reports the model", discovery: newCatalogTestDiscovery(), ref: model.Ref{ProviderKey: "provider-a", ID: "model-a2"}, want: true},
		{name: "hardcoded list does not report the model", discovery: newCatalogTestDiscovery(), ref: model.Ref{ProviderKey: "provider-a", ID: "model-a9"}, want: false},
		{name: "discovery reports the model", discovery: newCatalogTestDiscovery(), ref: model.Ref{ProviderKey: "provider-b", ID: "model-b1"}, want: true},
		{name: "discovery does not report the configured model", discovery: newCatalogTestDiscovery(), ref: model.Ref{ProviderKey: "provider-b", ID: "model-b"}, want: false},
		{name: "failed discovery falls back to the configured model", discovery: failing, ref: model.Ref{ProviderKey: "provider-b", ID: "model-b"}, want: true},
		{name: "empty discovery answer falls back to the configured model", discovery: empty, ref: model.Ref{ProviderKey: "provider-b", ID: "model-b"}, want: true},
		{name: "unregistered provider type falls back to the configured model", discovery: newProviderTypeDiscovery(provider.NewProviderTypeIndex()), ref: model.Ref{ProviderKey: "provider-b", ID: "model-b"}, want: true},
		{name: "provider that is not configured", discovery: newCatalogTestDiscovery(), ref: model.Ref{ProviderKey: "provider-z", ID: "model-a1"}, want: false},
		{name: "canceled context", discovery: newCatalogTestDiscovery(), ref: model.Ref{ProviderKey: "provider-a", ID: "model-a1"}, want: false, canceled: true},
	} {
		catalog := newModelCatalog(catalogTestConfig(), test.discovery, nil)
		ctx := context.Background()
		if test.canceled {
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			ctx = canceled
		}
		fromListing, listingOK := catalog.Allows(ctx, test.ref)
		fromProvider, providerOK := catalog.AllowsProvider(ctx, test.ref)
		if listingOK != test.want || providerOK != test.want {
			t.Fatalf("%s: Allows = %v and AllowsProvider = %v, want both %v", test.name, listingOK, providerOK, test.want)
		}
		if fromListing != fromProvider {
			t.Fatalf("%s: the two forms report different descriptors: Allows %+v, AllowsProvider %+v", test.name, fromListing, fromProvider)
		}
	}
}

func TestAgentListAllModelsUsesTheInjectedDiscoverySeam(t *testing.T) {
	discovery := newCatalogTestDiscovery()
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery))

	got := a.ListAllModels()
	want := []string{"provider-a/model-a1", "provider-a/model-a2", "provider-b/model-b1", "provider-b/model-b2"}
	assertModelOrder(t, got, want, "the agent forwarding the injected catalog")
	if called := discovery.calledTypes(); len(called) != 1 || called[0] != "catalog-type-b" {
		t.Fatalf("discovery calls = %v, want only the provider without a hardcoded list", called)
	}
}

func TestAgentListAllModelsNeverRecordsOrSwitches(t *testing.T) {
	store := &fakeModelPreferences{counts: map[model.Ref]int{}}
	discovery := newCatalogTestDiscovery()
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery), WithModelPreferences(store))

	before := a.ActiveModelState()
	for range 3 {
		a.ListAllModels()
	}
	after := a.ActiveModelState()
	if before != after {
		t.Fatalf("listing changed active model state: %+v then %+v", before, after)
	}
	if len(store.recorded) != 0 {
		t.Fatalf("listing recorded model selections: %v", store.recorded)
	}
}

func TestAgentModelListingSnapshotIsDefensiveAgainstConfigEdits(t *testing.T) {
	appConfig := catalogTestConfig()
	discovery := newCatalogTestDiscovery()
	a := NewAgent(WithAppConfig(appConfig), WithModelDiscovery(discovery))

	// Each listing takes one snapshot, so an edit made while a provider is
	// being queried cannot change what that listing reports.
	discovery.onCall = func(cfg provider.ProviderConfig, callIndex int) {
		appConfig.Providers["provider-d"] = provider.ProviderConfig{Name: "Provider D", Model: "model-d", Models: []string{"model-d"}}
	}
	got := modelKeys(a.ListAllModels())
	if len(got) != 4 {
		t.Fatalf("model list = %v, want the four models of the snapshot", got)
	}
	// A later listing sees the edited configuration: the snapshot is per query,
	// not a cache.
	if got := modelKeys(a.ListAllModels()); len(got) != 5 {
		t.Fatalf("later model list = %v, want the edited configuration", got)
	}
}

func TestTwoAgentsShareOneDiscoveryWithIndependentActiveProjections(t *testing.T) {
	discovery := newCatalogTestDiscovery()
	// provider-c is the only provider that needs discovery, so both agents ask
	// the same injected seam, while their switchable providers stay local.
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a1", Models: []string{"model-a1", "model-a2"}},
			"provider-b": {Name: "Provider B", Model: "model-b1", Models: []string{"model-b1", "model-b2"}},
			"provider-c": {Name: "Provider C", Type: "catalog-type-b", Model: "model-c"},
		},
	}
	first := NewAgent(WithAppConfig(appConfig), WithModelDiscovery(discovery))
	second := NewAgent(WithAppConfig(appConfig), WithModelDiscovery(discovery))

	if err := first.switchActiveModel("provider-a", "model-a2"); err != nil {
		t.Fatalf("switch the first agent: %v", err)
	}
	if err := second.switchActiveModel("provider-b", "model-b2"); err != nil {
		t.Fatalf("switch the second agent: %v", err)
	}

	activeOf := func(a *Agent) string {
		active := ""
		for _, info := range a.ListAllModels() {
			if info.IsActive {
				if active != "" {
					t.Fatalf("agent reported more than one active model")
				}
				active = info.ProviderKey + "/" + info.ID
			}
		}
		return active
	}
	if got := activeOf(first); got != "provider-a/model-a2" {
		t.Fatalf("first agent active projection = %q, want provider-a/model-a2", got)
	}
	if got := activeOf(second); got != "provider-b/model-b2" {
		t.Fatalf("second agent active projection = %q, want provider-b/model-b2", got)
	}
	// Switching one agent does not move the other agent's projection.
	if err := first.switchActiveModel("provider-b", "model-b1"); err != nil {
		t.Fatalf("switch the first agent again: %v", err)
	}
	if got := activeOf(second); got != "provider-b/model-b2" {
		t.Fatalf("the shared discovery leaked active state: second agent reports %q", got)
	}
}

func TestModelDiscoveryDoesNotHoldAgentStateLocks(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	discovery := newCatalogTestDiscovery()
	discovery.onCall = func(cfg provider.ProviderConfig, callIndex int) {
		once.Do(func() { close(entered) })
		<-release
	}
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a", Models: []string{"model-a"}},
			"provider-b": {Name: "Provider B", Type: "catalog-type-b", Model: "model-b"},
			"provider-c": {Name: "Provider C", Model: "model-c", Models: []string{"model-c"}},
		},
	}
	a := NewAgent(WithAppConfig(appConfig), WithModelDiscovery(discovery))

	listed := make(chan []string, 1)
	go func() {
		listed <- modelKeys(a.ListAllModels())
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("discovery never started")
	}

	// While a provider query is in flight the agent's model state stays usable:
	// discovery holds no runtime lock.
	switched := make(chan error, 1)
	go func() { switched <- a.switchActiveModel("provider-c", "model-c") }()
	select {
	case err := <-switched:
		if err != nil {
			t.Fatalf("model switch during discovery: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("model switch blocked behind a provider query")
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-c" || state.ModelID != "model-c" {
		t.Fatalf("active model state during discovery = %+v", state)
	}

	close(release)
	select {
	case <-listed:
	case <-time.After(time.Second):
		t.Fatal("the listing never completed after discovery was released")
	}
	// The switch asked no provider: its candidate check goes to the catalog's
	// single-provider form, so an install never waits on a provider it is not
	// about to use. The one discovery call is the listing's.
	if called := discovery.calledTypes(); len(called) != 1 || called[0] != "catalog-type-b" {
		t.Fatalf("discovery calls = %v, want only the listing's provider", called)
	}
}

func TestModelSelectionValidationUsesCatalogDiscoveryRules(t *testing.T) {
	// The finalized-selection check and the picker are built from one rule set:
	// a model the catalog discovered is allowed, and a model it does not report
	// is refused. The registered provider type only lets the accepted switch
	// complete; the listing and the check go through the injected seam.
	provider.Index.Register(&MockProvider{
		id: "catalog-type-b",
		modelsFunc: func(*provider.ProviderConfig) ([]string, error) {
			return []string{"model-b1", "model-b2"}, nil
		},
	})
	discovery := newCatalogTestDiscovery()
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	submitSelection := func(requestID string, target ModelInfo) *CommandEvent {
		state, err := json.Marshal(modelSelectionState{Targets: []modelSelectionTarget{{OptionID: "option", Model: target}}})
		if err != nil {
			t.Fatalf("encode selection state: %v", err)
		}
		continuation, err := (CommandContinuation{
			Version: CommandContinuationVersion, Command: CommandModel, Correlation: requestID, State: state,
		}).Marshal()
		if err != nil {
			t.Fatalf("encode continuation: %v", err)
		}
		a.commands.handleUserCommand(&Request{
			ID: requestID, Kind: RequestKindCommand,
			Command: &UserCommand{Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: "option"}},
		})
		return receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == requestID
		}).Command
	}

	if command := submitSelection("discovered", ModelInfo{ProviderKey: "provider-b", ID: "model-b2"}); command.Status != CommandStatusAccepted || command.Code != "" {
		t.Fatalf("discovered model selection = %+v, want it accepted by the catalog rules", command)
	}
	if command := submitSelection("stale", ModelInfo{ProviderKey: "provider-b", ID: "model-b9"}); command.Status != CommandStatusRejected || command.Code != "model_unavailable" {
		t.Fatalf("unknown model selection = %+v, want rejection with model_unavailable", command)
	}
}

func TestModelCommandDiscoveryUsesTheCatalogAndRecordsNoSelection(t *testing.T) {
	store := &fakeModelPreferences{counts: map[model.Ref]int{}}
	discovery := newCatalogTestDiscovery()
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery), WithModelPreferences(store))
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	a.commands.discoverModelsForCommand(&Request{ID: "picker", Command: &UserCommand{Name: CommandModel}})
	selection := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil
	}).Selection
	if selection == nil || len(selection.Options) != 4 {
		t.Fatalf("discovery selection options = %+v, want the four catalog models", selection)
	}
	if called := discovery.calledTypes(); len(called) != 1 || called[0] != "catalog-type-b" {
		t.Fatalf("discovery calls = %v, want only the provider without a hardcoded list", called)
	}
	selected := 0
	for _, option := range selection.Options {
		if option.Selected {
			selected++
		}
	}
	if selected != 1 {
		t.Fatalf("selection options marked %d active, want exactly the one active model", selected)
	}
	if len(store.recorded) != 0 {
		t.Fatalf("model discovery recorded selections: %v", store.recorded)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a1" {
		t.Fatalf("model discovery changed active state: %+v", state)
	}
}

func TestModelCommandDiscoveryOnCanceledContextReportsCancellation(t *testing.T) {
	// Labeled behavior change, pinned: a listing whose context is canceled no
	// longer answers a /model command with a picker built from whatever the
	// providers had answered. Both the picker form and the two-argument form
	// report the cancellation, and neither switches or records anything.
	ctx, cancel := context.WithCancel(context.Background())
	a := NewAgent(
		WithAppConfig(catalogTestConfig()),
		WithModelDiscovery(newCatalogTestDiscovery()),
		WithContext(ctx),
	)
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	cancel()

	requests := []*Request{
		{ID: "canceled-picker", Command: &UserCommand{Name: CommandModel}},
		{ID: "canceled-arguments", Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-a", "model-a1"}}},
	}
	for _, request := range requests {
		a.commands.handleUserCommand(request)
		event := receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == request.ID
		})
		if event.Command.Status != CommandStatusCanceled || event.Command.Code != "discovery_canceled" {
			t.Fatalf("canceled %s response = %+v, want canceled with discovery_canceled", request.ID, event.Command)
		}
	}
	if extra := receiveQuietly(t, events); extra != nil && extra.Kind == EventKindSelection {
		t.Fatalf("a canceled discovery still offered a selection: %+v", extra.Selection)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a1" {
		t.Fatalf("canceled discovery changed active state: %+v", state)
	}
}

func TestModelSelectionValidationOnCanceledContextRefusesTheCandidate(t *testing.T) {
	// Labeled behavior change, pinned: the finalized-selection check now runs
	// through the catalog, so a canceled listing cannot confirm availability.
	// The context-blind listing this replaced would have accepted the same
	// candidate after the cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	a := NewAgent(
		WithAppConfig(catalogTestConfig()),
		WithModelDiscovery(newCatalogTestDiscovery()),
		WithContext(ctx),
	)
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	state, err := json.Marshal(modelSelectionState{Targets: []modelSelectionTarget{{
		OptionID: "option", Model: ModelInfo{ProviderKey: "provider-a", ID: "model-a2"},
	}}})
	if err != nil {
		t.Fatalf("encode selection state: %v", err)
	}
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: "canceled-validation", State: state,
	}).Marshal()
	if err != nil {
		t.Fatalf("encode continuation: %v", err)
	}

	cancel()
	a.commands.handleUserCommand(&Request{
		ID: "canceled-validation", Kind: RequestKindCommand,
		Command: &UserCommand{Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: "option"}},
	})
	event := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "canceled-validation"
	})
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "model_unavailable" {
		t.Fatalf("canceled validation response = %+v, want rejection with model_unavailable", event.Command)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a1" {
		t.Fatalf("canceled validation changed active state: %+v", state)
	}
}
