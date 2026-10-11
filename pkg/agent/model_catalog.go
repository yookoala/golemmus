package agent

import (
	"context"
	"fmt"
	"sort"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
)

// ModelInfo represents a model and the provider it belongs to. It is the
// catalog's domain descriptor: no provider adapter type, GORM row, or provider
// secret crosses this boundary.
type ModelInfo struct {
	ID           string
	ProviderKey  string
	ProviderName string
	IsActive     bool
}

// ModelDiscovery is the injected seam between the catalog and the provider
// adapters. It is the only way the catalog reaches a provider, and it is the
// dependency tests replace with a fake. Production wiring uses
// providerTypeDiscovery over the existing provider.Index registry: the catalog
// never holds a registry of its own, and it never talks to a provider endpoint
// directly.
//
// The context is honored at the seam boundary. Whether it reaches the provider
// request depends on the adapter: see providerTypeDiscovery.
type ModelDiscovery interface {
	// DiscoverModels returns the model IDs one provider configuration offers.
	// An error, or an empty answer, makes the catalog fall back to that
	// provider's configured model.
	DiscoverModels(ctx context.Context, providerCfg provider.ProviderConfig) ([]string, error)
}

// providerTypeDiscovery adapts the existing provider-type registry to the
// catalog's discovery seam. It is a forwarding adapter, not a second registry:
// the registry, its HTTP client, and every provider-specific request stay in
// pkg/provider.
type providerTypeDiscovery struct {
	index provider.ProviderTypeIndex
}

// newProviderTypeDiscovery wraps an existing registry. Production passes
// provider.Index; tests pass a registry of their own.
func newProviderTypeDiscovery(index provider.ProviderTypeIndex) *providerTypeDiscovery {
	return &providerTypeDiscovery{index: index}
}

// DiscoverModels reports an unregistered provider type as an error, which the
// catalog answers with its configured-model fallback.
//
// Documented adapter limitation: provider.ProviderType.GetModelIds takes no
// context, so a canceled listing cannot interrupt a request that has already
// been issued to an adapter. Cancellation reaches the catalog loop and this
// seam's entry check; an in-flight adapter request runs to its own end, bounded
// by the shared HTTP client timeout pkg/provider installs for every registered
// type (10s: http.Client{Timeout: 10 * time.Second} in
// pkg/provider/provider_types.go). The catalog does not wrap an adapter in a
// goroutine to pretend a canceled request returned early.
func (d *providerTypeDiscovery) DiscoverModels(ctx context.Context, providerCfg provider.ProviderConfig) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	providerType, exists := d.index.Get(providerCfg.Type)
	if !exists {
		return nil, fmt.Errorf("provider type %q is not registered", providerCfg.Type)
	}
	// providerCfg is the catalog's own copy, so handing its address to an
	// adapter cannot expose the catalog's snapshot.
	return providerType.GetModelIds(&providerCfg)
}

// ModelCatalog answers model-listing and model-availability queries for one
// defensive snapshot of the configured providers. It owns no mutable state:
//
//   - It holds no active model. IsActive is projected per query from the
//     identity the caller supplies, so one catalog can serve two agents that
//     report different active models, and a query never changes what the next
//     query reports.
//   - It holds no cache and starts no refresh: every query asks the providers
//     that have no hardcoded model list, exactly as the agent's listing did.
//   - It holds no lock. Provider queries run outside the agent's runtime locks,
//     and the snapshot is a value the catalog owns, so a later edit to the
//     caller's *config.Config cannot change a listing that is in progress.
//   - It never loads, unloads, or records a model. Installation and
//     user-choice writes belong to the model controller.
//
// The snapshot is per query rather than per process: a later query sees a
// later configuration edit, and nothing is remembered between queries.
type ModelCatalog struct {
	// providers is the defensive copy of the configured providers. Each
	// ProviderConfig is copied by value and its hardcoded model list is copied,
	// so the caller's map and slices stay the caller's. The Extra map is shared:
	// nothing the catalog does reads or writes it, so a snapshot shares it rather
	// than deep-copying provider-specific values it has no rule for.
	providers map[string]provider.ProviderConfig

	// configured reports that the snapshot came from an application
	// configuration at all. It separates "no configuration was supplied" from
	// "a configuration with no providers", which is a distinction the model
	// controller reports differently.
	configured bool

	// discovery is the injected seam. A nil seam means no provider is ever
	// queried, so only hardcoded model lists and configured fallbacks appear;
	// an agent never composes one, because NewAgent fills the default registry.
	discovery ModelDiscovery

	// preferences is the optional usage ranking input. A nil store, a failed
	// read, or an empty read leaves the alphabetical ordering in charge.
	preferences model.PreferenceStore
}

// newModelCatalog snapshots one application configuration for catalog use. A
// nil configuration produces a catalog that lists no models.
func newModelCatalog(appConfig *config.Config, discovery ModelDiscovery, preferences model.PreferenceStore) *ModelCatalog {
	catalog := &ModelCatalog{
		discovery:   discovery,
		preferences: preferences,
		configured:  appConfig != nil,
	}
	if appConfig != nil {
		catalog.providers = copyProviderConfigs(appConfig.Providers)
	}
	return catalog
}

// copyProviderConfig copies one provider configuration and its hardcoded model
// list. The Extra map is shared: neither the catalog nor the model controller
// reads or writes it, so a copy shares it rather than deep-copying
// provider-specific values no agent code has a rule for.
func copyProviderConfig(providerCfg provider.ProviderConfig) provider.ProviderConfig {
	if providerCfg.Models != nil {
		providerCfg.Models = append([]string(nil), providerCfg.Models...)
	}
	return providerCfg
}

// copyProviderConfigs copies the provider map with one copyProviderConfig per
// configured provider.
func copyProviderConfigs(providers map[string]provider.ProviderConfig) map[string]provider.ProviderConfig {
	if providers == nil {
		return nil
	}
	copied := make(map[string]provider.ProviderConfig, len(providers))
	for key, providerCfg := range providers {
		copied[key] = copyProviderConfig(providerCfg)
	}
	return copied
}

// List returns the models the snapshot offers, ranked by usage and then
// alphabetically, with IsActive projected from the identity the caller supplies.
//
// The rules are the ones the agent's listing used:
//
//   - A provider with a hardcoded model list is never queried; its list is
//     reported as configured.
//   - A provider without one is asked through the discovery seam. A failed or
//     empty answer falls back to that provider's configured model, and an
//     unregistered provider type is such a failure.
//   - A provider with neither a list, an answer, nor a configured model
//     contributes nothing.
//
// The context bounds the catalog loop: it is checked before each provider is
// asked, and a canceled listing reports the models it already gathered (ranked
// alphabetically, without a preference read or a further provider query)
// together with the context error. It cannot interrupt a provider request that
// an adapter has already issued; see providerTypeDiscovery.
//
// A context that is already canceled reports an empty listing even when every
// provider's models are configured locally and no I/O would be needed. The
// listings that can reach that point are the ones an agent takes while it is
// shutting down, and answering them with a full list would hide the
// cancellation from the caller rather than save any work.
func (c *ModelCatalog) List(ctx context.Context, active model.Ref) ([]ModelInfo, error) {
	if len(c.providers) == 0 {
		return nil, nil
	}

	// Providers are visited in a stable order so the gathered list is stable
	// before ranking as well as after it.
	keys := make([]string, 0, len(c.providers))
	for key := range c.providers {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var results []ModelInfo
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			// A canceled listing reports what it already gathered, ranked
			// alphabetically, and asks neither the preference store nor any
			// further provider.
			rankModelInfos(results, nil)
			return results, err
		}
		found, _ := c.providerModels(ctx, key, active)
		results = append(results, found...)
	}

	rankModelInfos(results, c.usageCounts(ctx))
	return results, nil
}

// providerModels answers the model set one configured provider offers under the
// rules List uses: its hardcoded list, else the discovery seam's answer, else
// its configured model. It asks only that provider and reads no preferences, so
// one provider's slow endpoint cannot delay an answer about another.
//
// It reports false when the provider key is not in the snapshot at all. A
// canceled context or a failed provider query is not an error here: a canceled
// context answers no models, and a failed query answers the configured-model
// fallback, exactly as the listing treats it.
//
// The context check is the one cancellation boundary the catalog's provider
// queries share. List keeps its own check because a canceled listing must report
// what it already gathered; AllowsProvider relies on this one instead of adding
// a second check of the same context.
func (c *ModelCatalog) providerModels(ctx context.Context, providerKey string, active model.Ref) ([]ModelInfo, bool) {
	providerCfg, exists := c.providers[providerKey]
	if !exists {
		return nil, false
	}
	if err := ctx.Err(); err != nil {
		return nil, true
	}

	descriptors := func(modelIDs []string) []ModelInfo {
		models := make([]ModelInfo, 0, len(modelIDs))
		for _, modelID := range modelIDs {
			models = append(models, modelInfo(providerKey, providerCfg.Name, modelID, active))
		}
		return models
	}

	if len(providerCfg.Models) > 0 {
		return descriptors(providerCfg.Models), true
	}

	if c.discovery != nil {
		found, err := c.discovery.DiscoverModels(ctx, providerCfg)
		if err == nil && len(found) > 0 {
			return descriptors(found), true
		}
	}

	// Fallback: the configured main model of this provider.
	if providerCfg.Model != "" {
		return descriptors([]string{providerCfg.Model}), true
	}
	return nil, true
}

// HasConfiguration reports whether the snapshot came from an application
// configuration at all. A catalog with no configuration lists no models, and a
// caller that needs a provider configuration reports that as a missing
// configuration rather than as an unavailable model.
func (c *ModelCatalog) HasConfiguration() bool {
	return c.configured
}

// ProviderConfig returns the snapshot's copy of one configured provider, and
// reports whether the snapshot has that provider. The copy is the catalog's own,
// so a caller that keeps it is not holding the application's configuration.
func (c *ModelCatalog) ProviderConfig(providerKey string) (provider.ProviderConfig, bool) {
	providerCfg, exists := c.providers[providerKey]
	return providerCfg, exists
}

// AllowsProvider reports whether one model identity is available from one
// provider under the rules List uses, asking only that provider. It is the
// single-provider form of Allows: the model controller uses it to recheck a
// candidate at the operation boundary, where an install must not wait on a
// provider it is not about to use.
//
// Like Allows it is a query only: it loads, unloads, and records nothing, and
// the returned descriptor's IsActive is the projection of the identity the
// caller asked about. A canceled context reports false, because availability is
// never claimed from a query that did not complete; providerModels is the one
// place that check runs, so this form and List share it instead of each adding
// its own.
func (c *ModelCatalog) AllowsProvider(ctx context.Context, ref model.Ref) (ModelInfo, bool) {
	models, exists := c.providerModels(ctx, ref.ProviderKey, ref)
	if !exists {
		return ModelInfo{}, false
	}
	for _, info := range models {
		if info.ID == ref.ID {
			return info, true
		}
	}
	return ModelInfo{}, false
}

// Allows reports whether one model identity is available under the same rules
// List uses, and returns the descriptor the listing produced for it. The
// descriptor's IsActive is always true: it is the projection of the identity
// the caller asked about, not a claim about which model is active anywhere. A
// failed usage read does not stop the answer: the alphabetical ordering decides.
// A canceled listing reports false, because availability is never claimed from
// a listing that did not complete.
//
// This is the shared validation rule for model work: the catalog's answer is
// the configured list, or the discovered list, or the configured fallback. It
// is a query only: it loads, unloads, and records nothing.
//
// Allows is a single-candidate convenience that runs a full listing to answer
// one identity. A caller that validates several candidates against one another
// (the /model picker, and the two-argument form that matches its candidates
// against the picker's listing) should call List once and match its own
// candidates against that one result, rather than paying one provider round of
// discovery per candidate. The model controller's boundary-time recheck uses
// AllowsProvider, which asks only the provider it is about to install.
func (c *ModelCatalog) Allows(ctx context.Context, ref model.Ref) (ModelInfo, bool) {
	models, err := c.List(ctx, ref)
	if err != nil {
		return ModelInfo{}, false
	}
	for _, info := range models {
		if info.ProviderKey == ref.ProviderKey && info.ID == ref.ID {
			return info, true
		}
	}
	return ModelInfo{}, false
}

// usageCounts reads the ranking input once per completed query. A missing store
// or a failed read reports nil, which leaves the alphabetical ordering in
// charge. A canceled listing does not read it at all.
func (c *ModelCatalog) usageCounts(ctx context.Context) map[model.Ref]int {
	if c.preferences == nil {
		return nil
	}
	counts, err := c.preferences.UsageCounts(ctx)
	if err != nil {
		return nil
	}
	return counts
}

func modelInfo(providerKey, providerName, modelID string, active model.Ref) ModelInfo {
	return ModelInfo{
		ID:           modelID,
		ProviderKey:  providerKey,
		ProviderName: providerName,
		IsActive:     active.ProviderKey == providerKey && active.ID == modelID,
	}
}

// rankModelInfos orders models by usage count descending, then provider name,
// then model ID, then provider key. With no usage counts it is the alphabetical
// order alone.
//
// The provider key makes the comparator a total order over distinct
// (provider key, model ID) pairs, so the ranking cannot depend on sort
// internals. Visit order is already sorted by provider key, so today's inputs
// are deterministic with or without that tie-breaker: it only separates entries
// the name and ID tie-breakers could not, which is where two providers report
// the same model ID under the same provider name. It guarantees that case stays
// deterministic instead of changing any order that was already determined.
//
// One micro-difference from the previous ranking: the agent kept whatever map a
// preference store returned even when the read also reported an error, so a
// store that returned partial counts plus an error was ranked by those counts.
// The catalog discards the counts whenever the read reports an error and ranks
// alphabetically. db.ModelStore returns nil counts with every error, so no
// store the application wires reaches this difference.
func rankModelInfos(models []ModelInfo, usageCounts map[model.Ref]int) {
	sort.Slice(models, func(i, j int) bool {
		if usageCounts != nil {
			countI := usageCounts[model.Ref{ProviderKey: models[i].ProviderKey, ID: models[i].ID}]
			countJ := usageCounts[model.Ref{ProviderKey: models[j].ProviderKey, ID: models[j].ID}]
			if countI != countJ {
				return countI > countJ
			}
		}
		if models[i].ProviderName != models[j].ProviderName {
			return models[i].ProviderName < models[j].ProviderName
		}
		if models[i].ID != models[j].ID {
			return models[i].ID < models[j].ID
		}
		return models[i].ProviderKey < models[j].ProviderKey
	})
}
