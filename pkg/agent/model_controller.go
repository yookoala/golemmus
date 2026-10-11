package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
)

// ProviderLifecycle is the seam between model installation and the provider
// adapters that hold models in memory. It is how the agent reaches a provider
// type at all: no agent feature code looks a provider type up in a registry of
// its own. Production wiring uses providerTypeLifecycle over the existing
// provider.Index registry; tests inject a controlled adapter to pin the order of
// load, unload, and rollback calls.
//
// The seam is deliberately narrow. It resolves a provider type, loads and
// unloads one model, and probes one endpoint. It owns no model lifetime: it
// does not count users of a provider, and it does not keep a model loaded
// because another agent is using it.
type ProviderLifecycle interface {
	// ProviderType resolves the provider type a configuration names. An
	// unregistered type is an error.
	ProviderType(providerCfg provider.ProviderConfig) (provider.ProviderType, error)

	// LoadModel loads one model into a provider that manages its own models.
	LoadModel(providerCfg provider.ProviderConfig, modelID string) error

	// UnloadModel releases one model from a provider that manages its own
	// models.
	UnloadModel(providerCfg provider.ProviderConfig, modelID string) error

	// Ping probes one provider endpoint.
	Ping(providerCfg provider.ProviderConfig) error
}

// providerTypeLifecycle adapts the existing provider-type registry to the
// ProviderLifecycle seam. It is a forwarding adapter, not a second registry:
// the registry, its HTTP clients, and every provider-specific request stay in
// pkg/provider.
//
// Documented adapter limitation: this adapter is single-agent. It resolves a
// provider type and calls it directly for the one agent that owns the
// installation, and it does not claim cross-agent unload safety: two agents
// configured with the same provider can load and unload the same model from
// each other. A shared acquisition/release boundary is provider pooling, which
// is a later plan; this adapter leaves that boundary open rather than pretending
// to have it.
type providerTypeLifecycle struct {
	index provider.ProviderTypeIndex
}

// newProviderTypeLifecycle wraps an existing registry. Production passes
// provider.Index; a test passes a registry of its own.
func newProviderTypeLifecycle(index provider.ProviderTypeIndex) *providerTypeLifecycle {
	return &providerTypeLifecycle{index: index}
}

func (l *providerTypeLifecycle) ProviderType(providerCfg provider.ProviderConfig) (provider.ProviderType, error) {
	providerType, exists := l.index.Get(providerCfg.Type)
	if !exists {
		return nil, fmt.Errorf("provider type %q is not registered", providerCfg.Type)
	}
	return providerType, nil
}

func (l *providerTypeLifecycle) LoadModel(providerCfg provider.ProviderConfig, modelID string) error {
	providerType, err := l.ProviderType(providerCfg)
	if err != nil {
		return err
	}
	// providerCfg is the caller's own copy, so handing its address to an adapter
	// cannot expose the controller's committed configuration.
	return providerType.LoadModel(&providerCfg, modelID)
}

func (l *providerTypeLifecycle) UnloadModel(providerCfg provider.ProviderConfig, modelID string) error {
	providerType, err := l.ProviderType(providerCfg)
	if err != nil {
		return err
	}
	return providerType.UnloadModel(&providerCfg, modelID)
}

func (l *providerTypeLifecycle) Ping(providerCfg provider.ProviderConfig) error {
	providerType, err := l.ProviderType(providerCfg)
	if err != nil {
		return err
	}
	return providerType.Ping(&providerCfg)
}

// modelControllerDeps are the dependencies a model controller runs with. Each
// one is a resolved value rather than a read back through the agent: NewAgent
// composes the controller after its options and defaults have resolved, so the
// controller holds the same lifecycle adapter, stores, and logger the agent
// ended up with, and a test can build a controller directly with a controlled
// lifecycle adapter and a preference fake without reaching through an Agent.
//
// Invariant: the dependencies are frozen when the controller is composed. An
// agent's dependencies are resolved by NewAgent, and no supported path replaces
// them afterwards, so a controller never sees a dependency swap while an
// installation is running. A test that wants other dependencies builds a
// controller of its own.
type modelControllerDeps struct {
	// appConfig, discovery, and preferences are what each configuration snapshot
	// is taken from. The snapshot is built per query rather than held here, so a
	// later edit to the caller's configuration cannot change a validation or an
	// installation that is already running. A nil configuration, a nil discovery
	// seam, and a nil preference store are all meaningful: the agent has no
	// providers configured, asks none, and records nothing.
	appConfig   *config.Config
	discovery   ModelDiscovery
	preferences model.PreferenceStore

	// lifecycle is the provider lifecycle seam the installation runs through.
	// It is required: a controller with no seam has no way to reach a provider.
	lifecycle ProviderLifecycle

	// root is the context validation and preference reads run on. Threading the
	// owning operation context through model work is the deferral the 008/016
	// markers already record; this child does not change it.
	root context.Context

	// logger reports a restoration failure the caller cannot act on. It is
	// required: a controller that fails quietly is a bug.
	logger *slog.Logger
}

// committedModelState is the model state the controller has published. It is
// the controller's own value: the provider configuration is a copy the
// controller owns, so no reader or caller can change what a generation runs on.
type committedModelState struct {
	providerKey string

	// providerCfg is the copied provider configuration of the committed
	// provider, or nil when the committed provider key names no configured
	// provider. It carries credentials, and it never leaves the controller
	// except as another copy.
	providerCfg *provider.ProviderConfig

	modelID string
}

// copy returns a state whose configuration, and whose configuration's model
// list, are independent of the receiver's.
func (s committedModelState) copy() committedModelState {
	if s.providerCfg != nil {
		cfg := copyProviderConfig(*s.providerCfg)
		s.providerCfg = &cfg
	}
	return s
}

// modelRuntimeSnapshot is the committed model state one generation, compaction,
// or monitor runs on. It is a value the caller owns: the provider configuration
// is a copy, so the caller can pass it to a provider adapter or a monitor
// without putting the controller's committed state in reach.
//
// It is the internal form. The public form is ModelState, which reports the
// provider key, the provider name, and the model ID and carries no credentials
// or transport configuration.
type modelRuntimeSnapshot struct {
	ProviderKey string

	// ProviderCfg is a copy of the committed provider configuration, or nil when
	// no provider configuration is installed. A generation that finds nil here
	// has no provider to run on and says so.
	ProviderCfg *provider.ProviderConfig

	ModelID string
}

// ModelController owns one agent's active provider and model state: the
// selected provider key, that provider's copied configuration, and the selected
// model ID. It is the only place that reads or writes them.
//
// The rules it enforces:
//
//   - Readers see committed state only. An installation builds its candidate
//     outside the state lock and publishes it with one swap, so no reader can
//     observe a half-installed provider configuration while a load or unload is
//     in flight.
//   - Installation keeps the order validate, load new, unload previous, record
//     the choice, commit. Every failure path rolls the provider work back and
//     reports the rollback's own failure, and a failure never publishes a new
//     model.
//   - Slow provider and preference I/O never runs under the state lock.
//     Concurrent installations are serialized by the operation boundary that
//     schedules them, not by this controller's lock: OperationController decides
//     when an install may run and owns the exclusivity; ModelController performs
//     the install it is handed. Neither reaches into the other's locks. A switch
//     asked for outside that boundary is not serialized here, which is why the
//     startup restoration is the only such production caller; ModelController's
//     note on restoreLastSelection states the deferred runtime restoration.
//   - Validation is the catalog's rule, asked of the provider being installed.
//     It loads, unloads, and records nothing.
//
// It owns no scheduling state, no provider lifetime beyond the calls it makes,
// and no cross-agent claim: the state is per agent, and the default lifecycle
// adapter is single-agent. Its dependencies are the resolved values it was
// composed with; modelControllerDeps states that invariant.
type ModelController struct {
	deps modelControllerDeps

	// stateMu guards the committed state. It is held only for a read or for the
	// final commit swap; no catalog, provider, or preference call runs under it.
	stateMu sync.RWMutex

	committed committedModelState
}

// newModelController builds the model-state owner for one agent. The committed
// state starts as the default provider key with no model, which is what an
// agent with no application configuration reports.
//
// The lifecycle seam, the root context, and the logger are required. A
// controller missing one of them cannot install a model or report a failure, so
// they are refused here, with the reason named, rather than surfacing later as
// a confusing switch error. The application configuration, the discovery seam,
// and the preference store are optional: they mean no provider is configured,
// no provider is asked, and no selection is recorded.
func newModelController(deps modelControllerDeps) *ModelController {
	if deps.lifecycle == nil || deps.root == nil || deps.logger == nil {
		panic("agent: newModelController requires a provider lifecycle, a root context, and a logger")
	}
	return &ModelController{
		deps: deps,
		committed: committedModelState{
			providerKey: DefaultProviderKey,
		},
	}
}

// newCatalog builds one defensive configuration snapshot from the controller's
// dependencies. The controller's own validation and seeding use it directly; the
// agent's model queries use query, which pairs a snapshot with the committed
// identity. Either way no caller composes a configuration snapshot of its own.
func (c *ModelController) newCatalog() *ModelCatalog {
	return newModelCatalog(c.deps.appConfig, c.deps.discovery, c.deps.preferences)
}

// query answers one model query: a fresh defensive configuration snapshot and
// the committed identity that query projects IsActive from. The snapshot and the
// identity come out of one call, so a listing is not assembled from two separate
// reads that a commit could land between.
func (c *ModelController) query() (*ModelCatalog, model.Ref) {
	providerKey, _, modelID := c.identity()
	return c.newCatalog(), model.Ref{ProviderKey: providerKey, ID: modelID}
}

// seed installs the configured default identity as the committed state. It is
// construction-time composition, not a switch: it validates nothing, loads
// nothing, unloads nothing, and records nothing. A provider key that names no
// configured provider commits no configuration and no model, which is how an
// unavailable configured model stays observable to readers.
func (c *ModelController) seed(ref model.Ref) {
	var providerCfg *provider.ProviderConfig
	if configured, ok := c.newCatalog().ProviderConfig(ref.ProviderKey); ok {
		providerCfg = &configured
	}
	c.commit(committedModelState{
		providerKey: ref.ProviderKey,
		providerCfg: providerCfg,
		modelID:     ref.ID,
	})
}

// commit publishes one model state as committed. It is the only write path, and
// it copies the state it stores so the value the caller keeps cannot change it.
func (c *ModelController) commit(next committedModelState) {
	c.stateMu.Lock()
	c.committed = next.copy()
	c.stateMu.Unlock()
}

// committedState returns a copy of the committed model state. The copy is
// independent of what the controller holds, so a caller that keeps it across a
// later commit still sees the state it read.
func (c *ModelController) committedState() committedModelState {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.committed.copy()
}

// identity reports the committed provider key, the provider name (falling back
// to the provider key when the committed configuration names none), and the
// model ID. It is the read the identity-only callers use: it copies no provider
// configuration, so a caller that needs only the identity does not pay for a
// model list it will not read, and the controller's own configuration pointer
// never leaves through it.
func (c *ModelController) identity() (providerKey, providerName, modelID string) {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	name := c.committed.providerKey
	if c.committed.providerCfg != nil && c.committed.providerCfg.Name != "" {
		name = c.committed.providerCfg.Name
	}
	return c.committed.providerKey, name, c.committed.modelID
}

// runtimeSnapshot returns the committed model state a generation or a compaction
// runs on: a copied provider configuration and the model identity. Callers own
// the copy. A nil ProviderCfg means no provider configuration is installed, and
// the caller reports that rather than generating on nothing.
func (c *ModelController) runtimeSnapshot() modelRuntimeSnapshot {
	state := c.committedState()
	return modelRuntimeSnapshot{
		ProviderKey: state.providerKey,
		ProviderCfg: state.providerCfg,
		ModelID:     state.modelID,
	}
}

// publicState reports the committed model state for observers: the provider key,
// the provider name, and the model ID. Credentials, base URLs, and transport
// configuration never cross this boundary.
func (c *ModelController) publicState() ModelState {
	providerKey, providerName, modelID := c.identity()
	return ModelState{
		ProviderKey:  providerKey,
		ProviderName: providerName,
		ModelID:      modelID,
	}
}

// switchActiveModel installs one model candidate and commits it.
//
// The order is the one the agent's switch used, and each step is what the next
// one depends on:
//
//  1. Validate. The candidate must be a model the catalog reports for the
//     provider being installed. Validation is a query: it loads, unloads, and
//     records nothing, and it can run outside exclusive operation work.
//  2. Load the new model, when its provider manages its own models.
//  3. Unload the previous model, when its provider managed its own. A failure
//     here releases the model step 2 loaded and reports both errors.
//  4. Record the choice in the preference store. A failure reloads the previous
//     model, releases the new one, and reports the record failure together with
//     whatever the rollback itself failed with.
//  5. Commit. This is the only moment the new model becomes visible, and it is
//     one swap under the state lock.
//
// None of steps 1 through 4 runs under the state lock, so readers keep answering
// while provider and preference I/O is in flight. Installation exclusivity comes
// from the operation boundary that scheduled this call, not from this method.
func (c *ModelController) switchActiveModel(ctx context.Context, providerKey, modelID string) error {
	catalog := c.newCatalog()
	if !catalog.HasConfiguration() {
		return errors.New("application configuration is not available")
	}
	if modelID == "" {
		return errors.New("model ID is required")
	}

	// Switching to the model that is already committed does nothing: no provider
	// work, no preference record.
	previous := c.committedState()
	if previous.providerKey == providerKey && previous.modelID == modelID {
		return nil
	}

	newProviderCfg, exists := catalog.ProviderConfig(providerKey)
	if !exists {
		return fmt.Errorf("provider %s not found", providerKey)
	}
	if _, available := catalog.AllowsProvider(ctx, model.Ref{ProviderKey: providerKey, ID: modelID}); !available {
		return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
	}

	// The lifecycle seam is a required dependency: newModelController refuses a
	// controller that has none, so an installation always has a way to reach its
	// provider type.
	lifecycle := c.deps.lifecycle

	newModelLoaded := false
	if newProviderCfg.ModelSelfManagement {
		// The registration check is stated here rather than left to the load, so
		// an unregistered provider type is reported as the registration failure
		// the agent's switch reported rather than as a failed load.
		if _, err := lifecycle.ProviderType(newProviderCfg); err != nil {
			return err
		}
		if err := lifecycle.LoadModel(newProviderCfg, modelID); err != nil {
			return fmt.Errorf("load model %s for provider %s: %w", modelID, providerKey, err)
		}
		newModelLoaded = true
	}

	if previous.providerCfg != nil && previous.modelID != "" && previous.providerCfg.ModelSelfManagement {
		if _, err := lifecycle.ProviderType(*previous.providerCfg); err != nil {
			if newModelLoaded {
				_ = lifecycle.UnloadModel(newProviderCfg, modelID)
			}
			return err
		}
		if err := lifecycle.UnloadModel(*previous.providerCfg, previous.modelID); err != nil {
			rollbackErr := error(nil)
			if newModelLoaded {
				rollbackErr = lifecycle.UnloadModel(newProviderCfg, modelID)
			}
			return errors.Join(
				fmt.Errorf("unload model %s for provider %s: %w", previous.modelID, previous.providerKey, err),
				rollbackErr,
			)
		}
	}

	if preferences := c.deps.preferences; preferences != nil {
		if err := preferences.Record(ctx, model.Ref{ProviderKey: providerKey, ID: modelID}); err != nil {
			var rollbackErr error
			if previous.providerCfg != nil && previous.modelID != "" && previous.providerCfg.ModelSelfManagement {
				rollbackErr = lifecycle.LoadModel(*previous.providerCfg, previous.modelID)
			}
			if newModelLoaded {
				rollbackErr = errors.Join(rollbackErr, lifecycle.UnloadModel(newProviderCfg, modelID))
			}
			return errors.Join(fmt.Errorf("record model choice: %w", err), rollbackErr)
		}
	}

	c.commit(committedModelState{
		providerKey: providerKey,
		providerCfg: &newProviderCfg,
		modelID:     modelID,
	})
	return nil
}

// restoreLastSelection applies the most recent model the user selected. It is a
// preference read followed by an ordinary switch: the restored model is installed
// and recorded like any other switch.
//
// It is the distinct path from explicit model assignment. An explicit switch
// never consults the stored history, and a restoration never installs anything
// without a stored selection: a missing store, a failed read, or an empty
// history leaves the committed state untouched.
//
// Deferred: this is the one model-state mutation that does not run behind an
// operation handle. Child 014 kept restoration startup-only and added no runtime
// restoration command, so this call still runs before Run takes intake and cannot
// overlap a turn, compaction, restoration, or install. Making restoration
// reachable at runtime means one command that acquires the boundary through the
// command dispatcher, which is a separate decision from extracting the dispatcher.
func (c *ModelController) restoreLastSelection() error {
	preferences := c.deps.preferences
	if preferences == nil {
		return nil
	}
	ctx := c.deps.root
	selection, found, err := preferences.LastSelection(ctx)
	if err != nil {
		c.deps.logger.Debug("model preference read failed", "error", err)
		return nil
	}
	if !found {
		return nil
	}
	return c.switchActiveModel(ctx, selection.Ref.ProviderKey, selection.Ref.ID)
}
