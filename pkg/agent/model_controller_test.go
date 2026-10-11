package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
)

// fakeProviderLifecycle is a controlled ProviderLifecycle double. It records the
// order of the lifecycle calls an installation makes, can fail any of them, and
// can hold a load open so a test can read committed state while provider I/O is
// still running.
type fakeProviderLifecycle struct {
	mu          sync.Mutex
	operations  []string
	types       map[string]provider.ProviderType
	loadErr     error
	unloadErr   error
	rollbackErr error

	// loadStarted closes when a load call begins; loadRelease holds it open.
	loadStarted chan struct{}
	loadRelease chan struct{}
	// once keeps a blocking load from being started twice.
	once sync.Once
}

func newFakeProviderLifecycle() *fakeProviderLifecycle {
	// The provider types the controller test configuration names are registered
	// by default; a test that wants an unregistered type leaves it out.
	return &fakeProviderLifecycle{types: map[string]provider.ProviderType{
		"controller-test": &MockProvider{id: "controller-test"},
	}}
}

func (l *fakeProviderLifecycle) record(operation string) {
	l.mu.Lock()
	l.operations = append(l.operations, operation)
	l.mu.Unlock()
}

func (l *fakeProviderLifecycle) calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.operations...)
}

func (l *fakeProviderLifecycle) ProviderType(cfg provider.ProviderConfig) (provider.ProviderType, error) {
	if providerType, ok := l.types[cfg.Type]; ok {
		return providerType, nil
	}
	return nil, fmt.Errorf("provider type %q is not registered", cfg.Type)
}

func (l *fakeProviderLifecycle) LoadModel(cfg provider.ProviderConfig, modelID string) error {
	l.record("load:" + modelID)
	if l.loadStarted != nil {
		l.once.Do(func() { close(l.loadStarted) })
		if l.loadRelease != nil {
			select {
			case <-l.loadRelease:
			case <-time.After(5 * time.Second):
				return errors.New("fake lifecycle: load release timed out")
			}
		}
	}
	if l.loadErr != nil {
		return l.loadErr
	}
	return nil
}

func (l *fakeProviderLifecycle) UnloadModel(cfg provider.ProviderConfig, modelID string) error {
	l.record("unload:" + modelID)
	if l.unloadErr != nil {
		return l.unloadErr
	}
	return nil
}

func (l *fakeProviderLifecycle) Ping(cfg provider.ProviderConfig) error {
	l.record("ping:" + cfg.Type)
	return nil
}

// modelControllerTestConfig is the self-managing provider the controller tests
// install against. Its models are hardcoded, so validation needs no provider
// query and every provider call in a test is an installation call.
func modelControllerTestConfig() *config.Config {
	return &config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {
				Name:                "Managed",
				Type:                "controller-test",
				BaseURL:             "https://provider.invalid/v1",
				APIKey:              "controller-test-api-key",
				Model:               "old",
				Models:              []string{"old", "new"},
				Extra:               map[string]interface{}{"transport": "secret-transport"},
				ModelSelfManagement: true,
			},
			"plain": {Name: "Plain", Model: "plain-model", Models: []string{"plain-model"}},
		},
	}
}

// newTestModelController builds a controller directly, with a controlled
// lifecycle adapter and preference fake, without reaching through an Agent.
func newTestModelController(appConfig *config.Config, lifecycle ProviderLifecycle, preferences model.PreferenceStore) *ModelController {
	return newModelController(modelControllerDeps{
		appConfig:   appConfig,
		preferences: preferences,
		lifecycle:   lifecycle,
		root:        context.Background(),
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

// seedControllerState installs the committed state a test starts from.
func seedControllerState(controller *ModelController, providerKey, modelID string) {
	controller.seed(model.Ref{ProviderKey: providerKey, ID: modelID})
}

func assertCalls(t *testing.T, lifecycle *fakeProviderLifecycle, want []string, purpose string) {
	t.Helper()
	got := lifecycle.calls()
	if len(got) != len(want) {
		t.Fatalf("lifecycle calls %s = %v, want %v", purpose, got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("lifecycle calls %s = %v, want the ordered %v", purpose, got, want)
		}
	}
}

// assertModelState compares a public model state against the identity a test
// expects it to report.
func assertModelState(t *testing.T, state ModelState, providerKey, modelID, purpose string) {
	t.Helper()
	if state.ProviderKey != providerKey || state.ModelID != modelID {
		t.Fatalf("active model state %s = %s/%s, want %s/%s", purpose, state.ProviderKey, state.ModelID, providerKey, modelID)
	}
}

func assertControllerState(t *testing.T, controller *ModelController, providerKey, modelID string, purpose string) {
	t.Helper()
	assertModelState(t, controller.publicState(), providerKey, modelID, purpose)
}

// TestNewModelControllerRefusesMissingRequiredDependencies pins the construction
// rule a controller built directly with fakes is held to: one that cannot reach a
// provider, has no context to run its queries on, or has no logger to report a
// failure with is refused where it is composed, with the reason named, rather than
// failing later as an unexplained switch error. The application configuration, the
// discovery seam, and the preference store are not required: they say the agent
// has no providers configured, asks none, and records nothing.
func TestNewModelControllerRefusesMissingRequiredDependencies(t *testing.T) {
	for _, test := range []struct {
		name         string
		without      func(deps *modelControllerDeps)
		wantFragment string
	}{
		{name: "no provider lifecycle", without: func(deps *modelControllerDeps) { deps.lifecycle = nil }, wantFragment: "provider lifecycle"},
		{name: "no root context", without: func(deps *modelControllerDeps) { deps.root = nil }, wantFragment: "root context"},
		{name: "no logger", without: func(deps *modelControllerDeps) { deps.logger = nil }, wantFragment: "logger"},
	} {
		func() {
			defer func() {
				recovered := recover()
				if recovered == nil {
					t.Fatalf("%s: a controller missing a required dependency was accepted", test.name)
				}
				message, ok := recovered.(string)
				if !ok || !strings.Contains(message, test.wantFragment) {
					t.Fatalf("%s: construction failure = %v, want it to name the %s", test.name, recovered, test.wantFragment)
				}
			}()
			deps := modelControllerDeps{
				appConfig:   modelControllerTestConfig(),
				preferences: &fakeModelPreferences{},
				lifecycle:   newFakeProviderLifecycle(),
				root:        context.Background(),
				logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			test.without(&deps)
			newModelController(deps)
		}()
	}
}

func TestModelControllerSwitchLoadsNewUnloadsPreviousThenCommits(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	if err := controller.switchActiveModel(context.Background(), "managed", "new"); err != nil {
		t.Fatalf("switch: %v", err)
	}
	assertCalls(t, lifecycle, []string{"load:new", "unload:old"}, "publish the new model before releasing the previous one")
	assertControllerState(t, controller, "managed", "new", "after a successful switch")
}

func TestModelControllerSwitchToActiveModelIsANoOp(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	store := &fakeModelPreferences{}
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	if err := controller.switchActiveModel(context.Background(), "managed", "old"); err != nil {
		t.Fatalf("switch to the active model: %v", err)
	}
	if got := lifecycle.calls(); len(got) != 0 {
		t.Fatalf("same-model switch ran provider work: %v", got)
	}
	if len(store.recorded) != 0 {
		t.Fatalf("same-model switch recorded a selection: %v", store.recorded)
	}
	assertControllerState(t, controller, "managed", "old", "after a same-model switch")
}

func TestModelControllerLoadFailureKeepsCommittedState(t *testing.T) {
	loadFailure := errors.New("load failed")
	lifecycle := newFakeProviderLifecycle()
	lifecycle.loadErr = loadFailure
	store := &fakeModelPreferences{}
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	err := controller.switchActiveModel(context.Background(), "managed", "new")
	if !errors.Is(err, loadFailure) {
		t.Fatalf("switch error = %v, want %v", err, loadFailure)
	}
	assertCalls(t, lifecycle, []string{"load:new"}, "a failed load releases nothing")
	assertControllerState(t, controller, "managed", "old", "after a failed load")
	if len(store.recorded) != 0 {
		t.Fatalf("a failed load recorded a selection: %v", store.recorded)
	}
}

func TestModelControllerUnloadFailureRollsBackTheNewLoad(t *testing.T) {
	unloadFailure := errors.New("unload failed")
	lifecycle := newFakeProviderLifecycle()
	lifecycle.unloadErr = unloadFailure
	store := &fakeModelPreferences{}
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	err := controller.switchActiveModel(context.Background(), "managed", "new")
	if !errors.Is(err, unloadFailure) {
		t.Fatalf("switch error = %v, want %v", err, unloadFailure)
	}
	// The rollback releases the model it loaded; the previous model stays loaded
	// because its unload failed.
	assertCalls(t, lifecycle, []string{"load:new", "unload:old", "unload:new"}, "a failed previous unload rolls the new load back")
	assertControllerState(t, controller, "managed", "old", "after a failed previous unload")
	if len(store.recorded) != 0 {
		t.Fatalf("a failed unload recorded a selection: %v", store.recorded)
	}
}

func TestModelControllerUnloadFailureReportsRollbackFailure(t *testing.T) {
	unloadFailure := errors.New("unload failed")
	rollbackFailure := errors.New("rollback unload failed")
	base := newFakeProviderLifecycle()
	base.unloadErr = unloadFailure
	// The rollback release fails too: the reported error must carry both.
	lifecycle := &reportRollbackLifecycle{
		fakeProviderLifecycle: base,
		failAfter:             1,
		rollbackFailure:       rollbackFailure,
	}
	store := &fakeModelPreferences{}
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	err := controller.switchActiveModel(context.Background(), "managed", "new")
	if !errors.Is(err, unloadFailure) || !errors.Is(err, rollbackFailure) {
		t.Fatalf("switch error = %v, want the unload failure and the rollback failure", err)
	}
	assertControllerState(t, controller, "managed", "old", "after a failed unload and a failed rollback")
	if len(store.recorded) != 0 {
		t.Fatalf("a failed unload recorded a selection: %v", store.recorded)
	}
}

// reportRollbackLifecycle fails only the rollback call, so a test can pin that a
// failed cleanup is reported alongside the failure that triggered it.
type reportRollbackLifecycle struct {
	*fakeProviderLifecycle
	failAfter       int
	rollbackFailure error
	unloadCalls     int
}

func (l *reportRollbackLifecycle) UnloadModel(cfg provider.ProviderConfig, modelID string) error {
	l.mu.Lock()
	l.operations = append(l.operations, "unload:"+modelID)
	call := l.unloadCalls
	l.unloadCalls++
	l.mu.Unlock()
	if call >= l.failAfter {
		return l.rollbackFailure
	}
	return l.unloadErr
}

func TestModelControllerRecordFailureReloadsPreviousAndReleasesNew(t *testing.T) {
	recordFailure := errors.New("preference store write failed")
	store := &fakeModelPreferences{recordErr: recordFailure}
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	err := controller.switchActiveModel(context.Background(), "managed", "new")
	if !errors.Is(err, recordFailure) {
		t.Fatalf("switch error = %v, want %v", err, recordFailure)
	}
	assertCalls(t, lifecycle, []string{"load:new", "unload:old", "load:old", "unload:new"}, "a failed preference write restores the previous installation")
	assertControllerState(t, controller, "managed", "old", "after a failed preference write")
	if len(store.recorded) != 0 {
		t.Fatalf("a failed switch recorded a selection: %v", store.recorded)
	}
}

func TestModelControllerSwitchWithoutPreferenceStoreStillSwitches(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	if err := controller.switchActiveModel(context.Background(), "plain", "plain-model"); err != nil {
		t.Fatalf("switch without a preference store: %v", err)
	}
	assertCalls(t, lifecycle, []string{"unload:old"}, "the previous self-managing model is released")
	assertControllerState(t, controller, "plain", "plain-model", "after a switch without a preference store")
}

func TestModelControllerSwitchRefusesInvalidCandidates(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	for _, test := range []struct {
		name        string
		config      *config.Config
		seed        bool
		canceled    bool
		providerKey string
		modelID     string
		wantMessage string
	}{
		{name: "no application configuration", config: nil, seed: false, providerKey: "managed", modelID: "new", wantMessage: "application configuration is not available"},
		{name: "empty model ID", config: modelControllerTestConfig(), seed: true, providerKey: "managed", modelID: "", wantMessage: "model ID is required"},
		{name: "unknown provider", config: modelControllerTestConfig(), seed: true, providerKey: "absent", modelID: "new", wantMessage: "provider absent not found"},
		{name: "model the provider does not offer", config: modelControllerTestConfig(), seed: true, providerKey: "managed", modelID: "unlisted", wantMessage: "model unlisted is not available for provider managed"},
		// The candidate is in the provider's hardcoded list, so this case can only
		// be refused by the boundary recheck honoring the canceled context: an
		// install never claims a model is available from a query it did not run.
		{name: "canceled context", config: modelControllerTestConfig(), seed: true, canceled: true, providerKey: "managed", modelID: "new", wantMessage: "model new is not available for provider managed"},
	} {
		controller := newTestModelController(test.config, lifecycle, nil)
		if test.seed {
			seedControllerState(controller, "managed", "old")
		}
		ctx := context.Background()
		if test.canceled {
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			ctx = canceled
		}
		err := controller.switchActiveModel(ctx, test.providerKey, test.modelID)
		if err == nil || err.Error() != test.wantMessage {
			t.Fatalf("%s: switch error = %v, want %q", test.name, err, test.wantMessage)
		}
		if got := lifecycle.calls(); len(got) != 0 {
			t.Fatalf("%s: refused candidate ran provider work: %v", test.name, got)
		}
	}
}

func TestModelControllerSwitchRefusesAConfiguredModelTheProviderDoesNotReport(t *testing.T) {
	// Labeled behavior change: switch validation now runs through the catalog,
	// so a provider that answers discovery successfully decides what is
	// available. The configured model of such a provider is no longer accepted
	// on its own; the old switch skipped the query when the candidate matched
	// the configured model.
	appConfig := &config.Config{
		DefaultProvider: "other",
		Providers: map[string]provider.ProviderConfig{
			"queried": {Name: "Queried", Type: "controller-discovery", Model: "configured"},
			"other":   {Name: "Other", Model: "start", Models: []string{"start"}},
		},
	}
	discovery := &fakeModelDiscovery{models: map[string][]string{"controller-discovery": {"reported"}}}
	lifecycle := newFakeProviderLifecycle()
	controller := newModelController(modelControllerDeps{
		appConfig: appConfig,
		discovery: discovery,
		lifecycle: lifecycle,
		root:      context.Background(),
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	seedControllerState(controller, "other", "start")

	err := controller.switchActiveModel(context.Background(), "queried", "configured")
	if err == nil || !strings.Contains(err.Error(), "model configured is not available") {
		t.Fatalf("switch to a configured model the provider does not report = %v, want it refused", err)
	}
	if got := lifecycle.calls(); len(got) != 0 {
		t.Fatalf("refused switch ran provider work: %v", got)
	}
	assertControllerState(t, controller, "other", "start", "after a refused switch")

	// The model the provider does report is accepted.
	if err := controller.switchActiveModel(context.Background(), "queried", "reported"); err != nil {
		t.Fatalf("switch to the reported model: %v", err)
	}
	assertControllerState(t, controller, "queried", "reported", "after switching to a reported model")
}

func TestModelControllerSwitchFailsWhenTheProviderTypeIsNotRegistered(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {Name: "Managed", Type: "unregistered-type", Model: "old", Models: []string{"old", "new"}, ModelSelfManagement: true},
		},
	}
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(appConfig, lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	err := controller.switchActiveModel(context.Background(), "managed", "new")
	if err == nil || !strings.Contains(err.Error(), `provider type "unregistered-type" is not registered`) {
		t.Fatalf("switch with an unregistered provider type = %v, want the registration failure", err)
	}
	assertControllerState(t, controller, "managed", "old", "after a switch with an unregistered provider type")
}

// TestModelControllerSwitchReportsAnUnregisteredNewProviderTypeFromThePreCheck
// closes the other half of the registration failure: the previous provider does
// not manage its own models, so the only step that can resolve a provider type
// here is the check the install runs on the provider it is about to load. The
// message is the registration failure, and it arrives before any provider call.
func TestModelControllerSwitchReportsAnUnregisteredNewProviderTypeFromThePreCheck(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "plain",
		Providers: map[string]provider.ProviderConfig{
			"plain":   {Name: "Plain", Model: "plain-model", Models: []string{"plain-model"}},
			"managed": {Name: "Managed", Type: "unregistered-type", Model: "old", Models: []string{"old", "new"}, ModelSelfManagement: true},
		},
	}
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(appConfig, lifecycle, nil)
	seedControllerState(controller, "plain", "plain-model")

	err := controller.switchActiveModel(context.Background(), "managed", "new")
	if err == nil || !strings.Contains(err.Error(), `provider type "unregistered-type" is not registered`) {
		t.Fatalf("switch to a provider whose type is not registered = %v, want the registration failure", err)
	}
	if got := lifecycle.calls(); len(got) != 0 {
		t.Fatalf("the registration failure came after provider work: %v", got)
	}
	assertControllerState(t, controller, "plain", "plain-model", "after a switch to an unregistered provider type")
}

func TestModelControllerSwitchFailsWhenThePreviousProviderTypeIsGone(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {Name: "Managed", Type: "gone-type", Model: "old", Models: []string{"old"}, ModelSelfManagement: true},
			"other":   {Name: "Other", Type: "available-type", Model: "new", Models: []string{"new"}, ModelSelfManagement: true},
		},
	}
	lifecycle := newFakeProviderLifecycle()
	lifecycle.types["available-type"] = &MockProvider{id: "available-type"}
	controller := newTestModelController(appConfig, lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	err := controller.switchActiveModel(context.Background(), "other", "new")
	if err == nil || !strings.Contains(err.Error(), `provider type "gone-type" is not registered`) {
		t.Fatalf("switch with a previous provider type that is no longer registered = %v, want the registration failure", err)
	}
	// The model loaded for the candidate is released again: a failed install
	// leaves nothing half-installed.
	assertCalls(t, lifecycle, []string{"load:new", "unload:new"}, "a failed previous-type lookup rolls the new load back")
	assertControllerState(t, controller, "managed", "old", "after a failed previous-type lookup")
}

func TestModelControllerReadersSeeCommittedStateDuringSlowInstall(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	lifecycle.loadStarted = make(chan struct{})
	lifecycle.loadRelease = make(chan struct{})
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	switched := make(chan error, 1)
	go func() { switched <- controller.switchActiveModel(context.Background(), "managed", "new") }()

	select {
	case <-lifecycle.loadStarted:
	case <-time.After(time.Second):
		t.Fatal("the install load never started")
	}

	// While provider I/O is in flight the committed state stays readable and
	// still reports the previous installation: a reader never sees a
	// half-installed candidate.
	for range 5 {
		reader := make(chan ModelState, 1)
		go func() { reader <- controller.publicState() }()
		select {
		case state := <-reader:
			if state.ProviderKey != "managed" || state.ModelID != "old" {
				t.Fatalf("reader observed a half-installed model: %+v", state)
			}
		case <-time.After(time.Second):
			t.Fatal("a state reader blocked behind provider I/O")
		}
		snapshot := controller.runtimeSnapshot()
		if snapshot.ModelID != "old" || snapshot.ProviderCfg == nil || snapshot.ProviderCfg.Model != "old" {
			t.Fatalf("runtime snapshot during install = %+v, want the committed installation", snapshot)
		}
	}

	close(lifecycle.loadRelease)
	select {
	case err := <-switched:
		if err != nil {
			t.Fatalf("switch after the slow load: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the switch never completed after its load was released")
	}
	assertControllerState(t, controller, "managed", "new", "after the install committed")
	if snapshot := controller.runtimeSnapshot(); snapshot.ModelID != "new" {
		t.Fatalf("runtime snapshot after commit = %+v, want the committed model", snapshot)
	}
}

func TestModelRuntimeSnapshotIsDefensive(t *testing.T) {
	controller := newTestModelController(modelControllerTestConfig(), newFakeProviderLifecycle(), nil)
	seedControllerState(controller, "managed", "old")

	snapshot := controller.runtimeSnapshot()
	if snapshot.ProviderCfg == nil {
		t.Fatal("runtime snapshot has no provider configuration")
	}
	if snapshot.ProviderCfg.APIKey != "controller-test-api-key" || snapshot.ProviderCfg.BaseURL == "" {
		t.Fatalf("runtime snapshot = %+v, want the configuration a generation runs on", snapshot.ProviderCfg)
	}
	// Mutating the returned copy cannot reach the committed state.
	snapshot.ProviderCfg.Name = "mutated"
	snapshot.ProviderCfg.APIKey = "mutated-key"
	snapshot.ProviderCfg.Models[0] = "mutated-model"
	snapshot.ProviderCfg.Model = "mutated-model"

	again := controller.runtimeSnapshot()
	if again.ProviderCfg.Name != "Managed" || again.ProviderCfg.APIKey != "controller-test-api-key" || again.ProviderCfg.Model != "old" {
		t.Fatalf("committed configuration changed through a snapshot copy: %+v", again.ProviderCfg)
	}
	if again.ProviderCfg.Models[0] != "old" {
		t.Fatalf("committed model list changed through a snapshot copy: %v", again.ProviderCfg.Models)
	}
	if state := controller.publicState(); state.ProviderName != "Managed" {
		t.Fatalf("public state after a snapshot mutation = %+v", state)
	}
}

func TestActiveModelStateCarriesNoProviderSecrets(t *testing.T) {
	controller := newTestModelController(modelControllerTestConfig(), newFakeProviderLifecycle(), nil)
	seedControllerState(controller, "managed", "old")

	state := controller.publicState()
	if state.ProviderKey != "managed" || state.ProviderName != "Managed" || state.ModelID != "old" {
		t.Fatalf("public model state = %+v", state)
	}
	encoded := fmt.Sprintf("%+v", state)
	for _, secret := range []string{"controller-test-api-key", "provider.invalid", "secret-transport"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("the public model state exposes %q: %s", secret, encoded)
		}
	}
}

func TestActiveModelStateReportsAnAbsentProvider(t *testing.T) {
	controller := newTestModelController(nil, newFakeProviderLifecycle(), nil)
	state := controller.publicState()
	if state.ProviderKey != DefaultProviderKey || state.ModelID != "" || state.ProviderName != DefaultProviderKey {
		t.Fatalf("model state without a configuration = %+v, want the default provider key and no model", state)
	}
}

func TestRestoreLastModelIsAPreferenceReadAndASwitch(t *testing.T) {
	store := &fakeModelPreferences{
		found:     true,
		selection: model.Selection{Ref: model.Ref{ProviderKey: "plain", ID: "plain-model"}},
	}
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	if err := controller.restoreLastSelection(); err != nil {
		t.Fatalf("restore the last selection: %v", err)
	}
	assertControllerState(t, controller, "plain", "plain-model", "after restoring the last selection")
	assertCalls(t, lifecycle, []string{"unload:old"}, "restoration installs the restored model and releases the previous one")
	if len(store.recorded) != 1 || store.recorded[0] != (model.Ref{ProviderKey: "plain", ID: "plain-model"}) {
		t.Fatalf("restoration recorded %v, want the restored selection", store.recorded)
	}
}

func TestRestoreLastModelWithoutHistoryOrStoreKeepsCommittedState(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	for name, store := range map[string]model.PreferenceStore{
		"no store":         nil,
		"no history":       &fakeModelPreferences{},
		"failed read":      &fakeModelPreferences{readErr: errors.New("preference store unavailable")},
		"unread selection": &fakeModelPreferences{selection: model.Selection{Ref: model.Ref{ProviderKey: "plain", ID: "plain-model"}}},
	} {
		controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
		seedControllerState(controller, "managed", "old")
		if err := controller.restoreLastSelection(); err != nil {
			t.Fatalf("%s: restore: %v", name, err)
		}
		assertControllerState(t, controller, "managed", "old", "after a restoration with no selection to apply ("+name+")")
	}
	if got := lifecycle.calls(); len(got) != 0 {
		t.Fatalf("a restoration with nothing to apply ran provider work: %v", got)
	}
}

// TestRestoreLastModelRefusesASelectionTheProviderDoesNotReport pins the
// user-visible consequence, at the agent level, of the labeled validation change:
// a stored selection that the selected provider answers successfully and does not
// report is refused, the configured model stays active, no provider is touched,
// and the refusal is reported rather than swallowed.
//
// Mitigating context: a provider whose query fails or answers nothing still falls
// back to its configured model, so a stored selection that matches the configured
// model is restored in those cases. Only a provider that definitively reports a
// list excluding the stored selection degrades a restoration, and the degradation
// leaves the agent on its configured model instead of on nothing.
func TestRestoreLastModelRefusesASelectionTheProviderDoesNotReport(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "other",
		Providers: map[string]provider.ProviderConfig{
			"queried": {Name: "Queried", Type: "restore-discovery", Model: "configured"},
			"other":   {Name: "Other", Model: "start", Models: []string{"start"}},
		},
	}
	discovery := &fakeModelDiscovery{models: map[string][]string{"restore-discovery": {"reported"}}}
	store := &fakeModelPreferences{
		found:     true,
		selection: model.Selection{Ref: model.Ref{ProviderKey: "queried", ID: "configured"}},
	}
	lifecycle := newFakeProviderLifecycle()
	logs := &bytes.Buffer{}
	a := NewAgent(
		WithAppConfig(appConfig),
		WithModelDiscovery(discovery),
		WithModelPreferences(store),
		WithProviderLifecycle(lifecycle),
		WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
	)
	t.Cleanup(func() { _ = a.Exit() })

	assertModelState(t, a.ActiveModelState(), "other", "start", "before the restoration")

	a.RestoreLastModel()

	assertModelState(t, a.ActiveModelState(), "other", "start", "after a restoration the provider does not report")
	if got := lifecycle.calls(); len(got) != 0 {
		t.Fatalf("a refused restoration ran provider work: %v", got)
	}
	reported := logs.String()
	if !strings.Contains(reported, "level=ERROR") || !strings.Contains(reported, "Could not restore the last model selection") {
		t.Fatalf("a refused restoration was not reported as an error: %q", reported)
	}
	if !strings.Contains(reported, "model configured is not available for provider queried") {
		t.Fatalf("the reported refusal does not name the catalog's answer: %q", reported)
	}
}

func TestExplicitSwitchNeverReadsTheLastSelection(t *testing.T) {
	// Preference restoration and explicit model assignment stay distinct: an
	// explicit switch records its own choice and never consults the stored
	// history to decide what to install.
	store := &fakeModelPreferences{
		found:     true,
		selection: model.Selection{Ref: model.Ref{ProviderKey: "plain", ID: "plain-model"}},
	}
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, store)
	seedControllerState(controller, "managed", "old")

	if err := controller.switchActiveModel(context.Background(), "managed", "new"); err != nil {
		t.Fatalf("switch: %v", err)
	}
	if store.lastSelectionCalls != 0 {
		t.Fatalf("an explicit switch read the last selection %d times", store.lastSelectionCalls)
	}
	assertControllerState(t, controller, "managed", "new", "after an explicit switch")
	if len(store.recorded) != 1 || store.recorded[0] != (model.Ref{ProviderKey: "managed", ID: "new"}) {
		t.Fatalf("explicit switch recorded %v, want the model it installed", store.recorded)
	}
}

func TestModelControllerCatalogSnapshotIsDefensiveAgainstConfigEdits(t *testing.T) {
	appConfig := modelControllerTestConfig()
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(appConfig, lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	// An edit made to the caller's configuration while an install is in
	// progress cannot change the candidate that install validated.
	lifecycle.loadStarted = make(chan struct{})
	lifecycle.loadRelease = make(chan struct{})
	switched := make(chan error, 1)
	go func() { switched <- controller.switchActiveModel(context.Background(), "managed", "new") }()
	select {
	case <-lifecycle.loadStarted:
	case <-time.After(time.Second):
		t.Fatal("the install load never started")
	}
	appConfig.Providers["managed"] = provider.ProviderConfig{Name: "Rewritten", Model: "rewritten", Models: []string{"rewritten"}}
	close(lifecycle.loadRelease)
	select {
	case err := <-switched:
		if err != nil {
			t.Fatalf("switch during a configuration edit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the switch never completed")
	}
	snapshot := controller.runtimeSnapshot()
	if snapshot.ProviderCfg.Name != "Managed" || snapshot.ProviderCfg.APIKey != "controller-test-api-key" {
		t.Fatalf("a configuration edit changed the installed provider configuration: %+v", snapshot.ProviderCfg)
	}
}

// TestAgentInstallsModelsThroughTheInjectedLifecycle pins that an agent's model
// installation reaches its provider type through the injected seam: no provider
// type is registered in the global registry, and the injected adapter still sees
// the exact load/unload order, for a direct switch and for an install the
// operation controller starts.
func TestAgentInstallsModelsThroughTheInjectedLifecycle(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	a := NewAgent(WithAppConfig(modelControllerTestConfig()), WithProviderLifecycle(lifecycle))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	assertModelState(t, a.ActiveModelState(), "managed", "old", "after the configured model is seeded")
	if err := a.switchActiveModel("managed", "new"); err != nil {
		t.Fatalf("switch through the injected lifecycle: %v", err)
	}
	assertCalls(t, lifecycle, []string{"load:new", "unload:old"}, "the agent installs through the injected seam")
	assertModelState(t, a.ActiveModelState(), "managed", "new", "after a switch through the injected seam")

	a.commands.queueModelSwitch("queued", ModelInfo{ProviderKey: "plain", ID: "plain-model"})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil &&
			event.Command.RequestID == "queued" && event.Command.Status == CommandStatusSucceeded
	})
	assertCalls(t, lifecycle, []string{"load:new", "unload:old", "unload:new"}, "the queued install ran through the same seam")
	assertModelState(t, a.ActiveModelState(), "plain", "plain-model", "after the queued install")
}

func TestModelControllerConcurrentReadersAndInstallAreRaceFree(t *testing.T) {
	lifecycle := newFakeProviderLifecycle()
	controller := newTestModelController(modelControllerTestConfig(), lifecycle, nil)
	seedControllerState(controller, "managed", "old")

	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				state := controller.publicState()
				if state.ProviderKey != "managed" {
					t.Errorf("reader observed provider %q", state.ProviderKey)
					return
				}
				if snapshot := controller.runtimeSnapshot(); snapshot.ProviderCfg == nil {
					t.Error("reader observed no committed provider configuration")
					return
				}
			}
		}()
	}
	lastTarget := "old"
	for index := 0; index < 20; index++ {
		lastTarget = "new"
		if index%2 == 0 {
			lastTarget = "old"
		}
		if err := controller.switchActiveModel(context.Background(), "managed", lastTarget); err != nil {
			t.Fatalf("switch %d: %v", index, err)
		}
	}
	close(stop)
	readers.Wait()
	assertControllerState(t, controller, "managed", lastTarget, "after the last switch")
}
