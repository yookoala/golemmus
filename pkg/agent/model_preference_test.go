package agent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
)

// modelPreferenceTestConfig provides deterministic providers for ranking and
// restoration tests. No provider type is registered, so no model is loaded.
func modelPreferenceTestConfig() *config.Config {
	return &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a1", Models: []string{"model-a1", "model-a2"}},
			"provider-b": {Name: "Provider B", Model: "model-b1", Models: []string{"model-b1", "model-b2"}},
		},
	}
}

func openModelPreferenceDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.InitDB(filepath.Join(t.TempDir(), "preferences.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get sql database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return database
}

// newModelPreferenceAgent builds an agent whose model preferences come from
// the given database, or from nothing when the database is nil.
func newModelPreferenceAgent(t *testing.T, database *db.DB) *Agent {
	t.Helper()
	options := []AgentOption{WithAppConfig(modelPreferenceTestConfig())}
	if database != nil {
		options = append(options, WithModelPreferences(db.NewModelStore(database)))
	}
	return NewAgent(options...)
}

func modelKeys(models []ModelInfo) []string {
	keys := make([]string, 0, len(models))
	for _, info := range models {
		keys = append(keys, info.ProviderKey+"/"+info.ID)
	}
	return keys
}

func TestListAllModelsRanksUsageCountsBeforeAlphabeticalOrder(t *testing.T) {
	database := openModelPreferenceDB(t)
	a := newModelPreferenceAgent(t, database)
	for _, target := range []struct{ providerKey, modelID string }{
		{"provider-b", "model-b1"},
		{"provider-a", "model-a2"},
		{"provider-b", "model-b1"},
	} {
		if err := a.switchActiveModel(target.providerKey, target.modelID); err != nil {
			t.Fatalf("switch to %s/%s: %v", target.providerKey, target.modelID, err)
		}
	}

	got := modelKeys(a.ListAllModels())
	want := []string{
		"provider-b/model-b1",
		"provider-a/model-a2",
		"provider-a/model-a1",
		"provider-b/model-b2",
	}
	if len(got) != len(want) {
		t.Fatalf("model list = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("model order = %v, want usage count descending then %v", got, want)
		}
	}
	if !a.ListAllModels()[0].IsActive {
		t.Fatal("the most used model should be reported as active")
	}
}

func TestListAllModelsWithoutStoredUsageIsAlphabetical(t *testing.T) {
	a := newModelPreferenceAgent(t, nil)

	got := modelKeys(a.ListAllModels())
	want := []string{
		"provider-a/model-a1",
		"provider-a/model-a2",
		"provider-b/model-b1",
		"provider-b/model-b2",
	}
	if len(got) != len(want) {
		t.Fatalf("model list = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("model order = %v, want alphabetical %v", got, want)
		}
	}
}

func TestRestoreLastModelAppliesMostRecentSelection(t *testing.T) {
	database := openModelPreferenceDB(t)
	writer := newModelPreferenceAgent(t, database)
	if err := writer.switchActiveModel("provider-b", "model-b2"); err != nil {
		t.Fatalf("record a model selection: %v", err)
	}

	reader := newModelPreferenceAgent(t, database)
	reader.RestoreLastModel()
	state := reader.ActiveModelState()
	if state.ProviderKey != "provider-b" || state.ModelID != "model-b2" {
		t.Fatalf("restored model = %s/%s, want provider-b/model-b2", state.ProviderKey, state.ModelID)
	}
}

func TestRestoreLastModelKeepsConfiguredModelWithoutHistory(t *testing.T) {
	for _, database := range []*db.DB{openModelPreferenceDB(t), nil} {
		a := newModelPreferenceAgent(t, database)
		a.RestoreLastModel()
		state := a.ActiveModelState()
		if state.ProviderKey != "provider-a" || state.ModelID != "model-a1" {
			t.Fatalf("model without history = %s/%s, want the configured provider-a/model-a1", state.ProviderKey, state.ModelID)
		}
	}
}

// fakeModelPreferences is a deterministic model.PreferenceStore double.
type fakeModelPreferences struct {
	selection model.Selection
	found     bool
	readErr   error
	counts    map[model.Ref]int
	countsErr error
	recordErr error
	recorded  []model.Ref
	// lastSelectionCalls counts the reads a test made through LastSelection, so
	// a test can pin that an explicit model switch never consults the stored
	// history.
	lastSelectionCalls int
}

func (store *fakeModelPreferences) LastSelection(ctx context.Context) (model.Selection, bool, error) {
	store.lastSelectionCalls++
	return store.selection, store.found, store.readErr
}

func (store *fakeModelPreferences) UsageCounts(ctx context.Context) (map[model.Ref]int, error) {
	if store.countsErr != nil {
		return nil, store.countsErr
	}
	return store.counts, nil
}

func (store *fakeModelPreferences) Record(ctx context.Context, ref model.Ref) error {
	if store.recordErr != nil {
		return store.recordErr
	}
	store.recorded = append(store.recorded, ref)
	return nil
}

func TestListAllModelsRanksInjectedUsageCounts(t *testing.T) {
	store := &fakeModelPreferences{counts: map[model.Ref]int{
		{ProviderKey: "provider-b", ID: "model-b2"}: 4,
	}}
	a := NewAgent(WithAppConfig(modelPreferenceTestConfig()), WithModelPreferences(store))

	got := modelKeys(a.ListAllModels())
	want := []string{
		"provider-b/model-b2",
		"provider-a/model-a1",
		"provider-a/model-a2",
		"provider-b/model-b1",
	}
	if len(got) != len(want) {
		t.Fatalf("model list = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("model order = %v, want injected usage then alphabetical %v", got, want)
		}
	}
}

func TestListAllModelsFallsBackToAlphabeticalOrderWhenUsageCountsFail(t *testing.T) {
	store := &fakeModelPreferences{
		counts:    map[model.Ref]int{{ProviderKey: "provider-b", ID: "model-b2"}: 4},
		countsErr: errors.New("usage counts unavailable"),
	}
	a := NewAgent(WithAppConfig(modelPreferenceTestConfig()), WithModelPreferences(store))

	got := modelKeys(a.ListAllModels())
	want := []string{
		"provider-a/model-a1",
		"provider-a/model-a2",
		"provider-b/model-b1",
		"provider-b/model-b2",
	}
	if len(got) != len(want) {
		t.Fatalf("model list = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("model order = %v, want the alphabetical fallback %v after a failed usage read", got, want)
		}
	}
}

func TestRestoreLastModelIgnoresUnavailablePreferenceReads(t *testing.T) {
	for _, store := range []*fakeModelPreferences{
		{readErr: errors.New("preference store unavailable")},
		{selection: model.Selection{Ref: model.Ref{ProviderKey: "provider-b", ID: "model-b2"}}},
	} {
		a := NewAgent(WithAppConfig(modelPreferenceTestConfig()), WithModelPreferences(store))
		a.RestoreLastModel()
		state := a.ActiveModelState()
		if state.ProviderKey != "provider-a" || state.ModelID != "model-a1" {
			t.Fatalf("model after unavailable read = %s/%s, want the configured provider-a/model-a1", state.ProviderKey, state.ModelID)
		}
	}
}

func TestModelSwitchWithoutPreferenceStoreStillSwitches(t *testing.T) {
	a := newModelPreferenceAgent(t, nil)

	if err := a.switchActiveModel("provider-b", "model-b2"); err != nil {
		t.Fatalf("switch without a preference store: %v", err)
	}
	state := a.ActiveModelState()
	if state.ProviderKey != "provider-b" || state.ModelID != "model-b2" {
		t.Fatalf("model without a preference store = %s/%s, want provider-b/model-b2", state.ProviderKey, state.ModelID)
	}
}

func TestModelSwitchRecordsNothingForActiveModel(t *testing.T) {
	store := &fakeModelPreferences{}
	a := NewAgent(WithAppConfig(modelPreferenceTestConfig()), WithModelPreferences(store))

	if err := a.switchActiveModel("provider-a", "model-a1"); err != nil {
		t.Fatalf("switch to the active model: %v", err)
	}
	if len(store.recorded) != 0 {
		t.Fatalf("switching to the active model recorded %v", store.recorded)
	}
}

func TestModelSwitchRollsBackWhenPreferenceRecordFails(t *testing.T) {
	recordFailure := errors.New("preference store write failed")
	store := &fakeModelPreferences{recordErr: recordFailure}

	var operations []string
	provider.Index.Register(&MockProvider{
		id: "preference-rollback",
		loadFunc: func(p *provider.ProviderConfig, modelID string) error {
			operations = append(operations, "load:"+modelID)
			return nil
		},
		unloadFunc: func(p *provider.ProviderConfig, modelID string) error {
			operations = append(operations, "unload:"+modelID)
			return nil
		},
	})

	a := NewAgent(
		WithAppConfig(&config.Config{
			DefaultProvider: "managed",
			Providers: map[string]provider.ProviderConfig{
				"managed": {Type: "preference-rollback", Model: "old", Models: []string{"old", "new"}, ModelSelfManagement: true},
			},
		}),
		WithModelPreferences(store),
	)

	err := a.switchActiveModel("managed", "new")
	if !errors.Is(err, recordFailure) {
		t.Fatalf("switch error = %v, want %v", err, recordFailure)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "managed" || state.ModelID != "old" {
		t.Fatalf("failed preference record published active model %s/%s, want managed/old", state.ProviderKey, state.ModelID)
	}
	want := []string{"load:new", "unload:old", "load:old", "unload:new"}
	if len(operations) != len(want) {
		t.Fatalf("provider operations = %v, want %v", operations, want)
	}
	for index := range want {
		if operations[index] != want[index] {
			t.Fatalf("provider operations = %v, want the load/unload rollback %v", operations, want)
		}
	}
	if len(store.recorded) != 0 {
		t.Fatalf("failed switch recorded %v", store.recorded)
	}
}
