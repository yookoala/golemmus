package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
	"github.com/yookoala/golemmus/pkg/provider"
)

// modelRegistry owns the agent's provider/model binding: the candidate list,
// the active route, and the persisted selection history behind switching.
type modelRegistry struct {
	appConfig         *config.Config
	db                *db.DB
	modelResolver     *modelcatalog.Resolver
	ioLock            *sync.RWMutex
	activeProviderKey string
	activeProviderCfg *provider.ProviderConfig
	activeModel       string
	contextSizeMu     sync.Mutex
	contextSizeCache  map[string]cachedContextSize
	modelsMu          sync.Mutex
	modelsCache       []ModelInfo
	modelsRefreshing  bool
}

type cachedContextSize struct {
	contextSize    int
	turnsRemaining int
}

func newModelRegistry() *modelRegistry {
	return &modelRegistry{
		ioLock:            new(sync.RWMutex),
		activeProviderKey: "default",
		contextSizeCache:  make(map[string]cachedContextSize),
	}
}

// ResolveTriggerTokens returns the effective compaction trigger for the active
// route. Context metadata is only inspected when an enabled percentage policy
// requires it.
func (r *modelRegistry) ResolveTriggerTokens(logger *slog.Logger, turnsPerRefresh int) int {
	if logger == nil {
		logger = slog.Default()
	}
	r.ioLock.RLock()
	appConfig := r.appConfig
	providerKey := r.activeProviderKey
	modelID := r.activeModel
	var providerCfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		providerCfg = &copyCfg
	}
	r.ioLock.RUnlock()
	if appConfig == nil || providerCfg == nil {
		return 0
	}
	policy, err := appConfig.ResolveCompactionPolicy(providerKey, providerCfg.Type, modelID)
	if err != nil {
		logger.Warn("unable to resolve compaction policy", "error", err)
		return 0
	}
	if !policy.NeedsContextSize() {
		return policy.TriggerTokens(0)
	}
	return policy.TriggerTokens(r.resolveContextSizeForRoute(logger, providerKey, providerCfg, modelID, turnsPerRefresh))
}

// KnownContextSize returns the active model's known context size from the
// in-memory cache or model catalog resolver without performing provider network
// I/O. Returns 0 when the context size is unknown.
func (r *modelRegistry) KnownContextSize() int {
	if r == nil {
		return 0
	}
	r.ioLock.RLock()
	providerKey := r.activeProviderKey
	modelID := r.activeModel
	var providerCfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		providerCfg = &copyCfg
	}
	r.ioLock.RUnlock()
	if providerCfg == nil || modelID == "" {
		return 0
	}
	key := providerKey + "\x00" + modelID
	r.contextSizeMu.Lock()
	cached, ok := r.contextSizeCache[key]
	r.contextSizeMu.Unlock()
	if ok && cached.contextSize > 0 {
		return cached.contextSize
	}
	if resolver := r.ModelResolver(); resolver != nil {
		if fallback := resolver.LookupContextSize(providerKey, providerCfg, modelID); fallback > 0 {
			return fallback
		}
	}
	return 0
}

// ResolveContextSize returns the active model's cached context size, refreshing
// metadata at most once per configured number of turns. Provider I/O is done
// without holding either registry lock.
func (r *modelRegistry) ResolveContextSize(turnsPerRefresh int) int {
	r.ioLock.RLock()
	providerKey := r.activeProviderKey
	modelID := r.activeModel
	var providerCfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		providerCfg = &copyCfg
	}
	r.ioLock.RUnlock()
	return r.resolveContextSizeForRoute(slog.Default(), providerKey, providerCfg, modelID, turnsPerRefresh)
}

func (r *modelRegistry) resolveContextSizeForRoute(logger *slog.Logger, providerKey string, providerCfg *provider.ProviderConfig, modelID string, turnsPerRefresh int) int {
	if providerCfg == nil || modelID == "" {
		return 0
	}
	if turnsPerRefresh < 1 {
		turnsPerRefresh = 1
	}
	key := providerKey + "\x00" + modelID
	r.contextSizeMu.Lock()
	if cached, ok := r.contextSizeCache[key]; ok && cached.turnsRemaining > 0 {
		cached.turnsRemaining--
		r.contextSizeCache[key] = cached
		r.contextSizeMu.Unlock()
		return cached.contextSize
	}
	r.contextSizeMu.Unlock()

	contextSize := 0
	providerType, ok := provider.Index.Get(providerCfg.Type)
	if !ok {
		logger.Debug("provider type unavailable for context-size inspection", "provider", providerKey, "type", providerCfg.Type, "model", modelID)
	} else {
		info, err := providerType.GetModelInfo(providerCfg, modelID)
		if err != nil {
			logger.Warn("failed to inspect model context size", "provider", providerKey, "model", modelID, "error", err)
		} else if info == nil {
			logger.Debug("provider returned no model metadata", "provider", providerKey, "model", modelID)
		} else {
			contextSize = info.ContextSize
		}
	}
	if contextSize <= 0 {
		if resolver := r.ModelResolver(); resolver != nil {
			if fallback := resolver.LookupContextSize(providerKey, providerCfg, modelID); fallback > 0 {
				contextSize = fallback
			}
		}
	}
	r.contextSizeMu.Lock()
	r.contextSizeCache[key] = cachedContextSize{contextSize: contextSize, turnsRemaining: turnsPerRefresh - 1}
	r.contextSizeMu.Unlock()
	return contextSize
}

// ResolveContextAndTrigger returns the active model's context size and
// effective compaction trigger tokens without blocking indefinitely on slow
// provider metadata calls. Cached context sizes are returned immediately
// without decrementing the turn refresh counter.
func (r *modelRegistry) ResolveContextAndTrigger(ctx context.Context, logger *slog.Logger, turnsPerRefresh int) (contextSize, triggerTokens int) {
	if logger == nil {
		logger = slog.Default()
	}
	r.ioLock.RLock()
	appConfig := r.appConfig
	providerKey := r.activeProviderKey
	modelID := r.activeModel
	var providerCfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		providerCfg = &copyCfg
	}
	r.ioLock.RUnlock()
	if providerCfg == nil || modelID == "" {
		return 0, 0
	}
	if turnsPerRefresh < 1 {
		turnsPerRefresh = 1
	}

	key := providerKey + "\x00" + modelID
	r.contextSizeMu.Lock()
	cached, ok := r.contextSizeCache[key]
	r.contextSizeMu.Unlock()
	if ok && cached.turnsRemaining > 0 {
		contextSize = cached.contextSize
	} else {
		if ctx == nil {
			ctx = context.Background()
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		type infoResult struct {
			size int
			ok   bool
		}
		done := make(chan infoResult, 1)
		go func() {
			providerType, exists := provider.Index.Get(providerCfg.Type)
			if !exists {
				done <- infoResult{}
				return
			}
			info, err := providerType.GetModelInfo(providerCfg, modelID)
			if err != nil {
				logger.Warn("failed to inspect model context size", "provider", providerKey, "model", modelID, "error", err)
				done <- infoResult{}
				return
			}
			if info == nil {
				done <- infoResult{}
				return
			}
			done <- infoResult{size: info.ContextSize, ok: true}
		}()
		select {
		case res := <-done:
			if res.ok {
				contextSize = res.size
			}
			if contextSize <= 0 {
				if resolver := r.ModelResolver(); resolver != nil {
					if fallback := resolver.LookupContextSize(providerKey, providerCfg, modelID); fallback > 0 {
						contextSize = fallback
					}
				}
			}
			if contextSize > 0 {
				r.contextSizeMu.Lock()
				r.contextSizeCache[key] = cachedContextSize{contextSize: contextSize, turnsRemaining: turnsPerRefresh}
				r.contextSizeMu.Unlock()
			}
		case <-lookupCtx.Done():
			if ok {
				contextSize = cached.contextSize
			}
		}
	}

	if appConfig == nil {
		return contextSize, 0
	}
	policy, err := appConfig.ResolveCompactionPolicy(providerKey, providerCfg.Type, modelID)
	if err != nil {
		logger.Warn("unable to resolve compaction policy", "error", err)
		return contextSize, 0
	}
	if !policy.NeedsContextSize() {
		return contextSize, policy.TriggerTokens(0)
	}
	return contextSize, policy.TriggerTokens(contextSize)
}

// ModelDetails carries live or configured metadata for a specific provider/model
// pair without exposing provider secrets (APIKey, etc.).
type ModelDetails struct {
	ProviderKey  string            `json:"provider_key"`
	ProviderName string            `json:"provider_name,omitempty"`
	ProviderType string            `json:"provider_type,omitempty"`
	ModelID      string            `json:"model_id"`
	DisplayName  string            `json:"display_name,omitempty"`
	Family       string            `json:"family,omitempty"`
	Tags         map[string]string `json:"tags,omitempty"`
	ContextSize  int               `json:"context_size,omitempty"`
	Attributes   map[string]any    `json:"attributes,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// InspectModel fetches metadata for a specific providerKey/modelID pair with a
// bounded timeout (3s or ctx.Done()). Never exposes APIKey or secrets.
func (r *modelRegistry) InspectModel(ctx context.Context, providerKey, modelID string) ModelDetails {
	details := ModelDetails{
		ProviderKey: providerKey,
		ModelID:     modelID,
	}
	r.ioLock.RLock()
	appConfig := r.appConfig
	activeKey := r.activeProviderKey
	var activeCfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		activeCfg = &copyCfg
	}
	r.ioLock.RUnlock()

	if providerKey == "" {
		providerKey = activeKey
		details.ProviderKey = providerKey
	}
	var providerCfg *provider.ProviderConfig
	if appConfig != nil && appConfig.Providers != nil {
		if cfg, ok := appConfig.Providers[providerKey]; ok {
			copyCfg := cfg
			providerCfg = &copyCfg
		}
	}
	if providerCfg == nil && activeCfg != nil && (providerKey == "" || providerKey == activeKey) {
		providerCfg = activeCfg
	}
	if providerCfg == nil {
		details.Error = fmt.Sprintf("provider %q not found", providerKey)
		return details
	}
	details.ProviderName = providerCfg.Name
	if details.ProviderName == "" {
		details.ProviderName = providerKey
	}
	details.ProviderType = providerCfg.Type

	var resolvedCatalog *modelcatalog.Resolved
	if resolver := r.ModelResolver(); resolver != nil {
		res := resolver.Resolve(providerKey, providerCfg, modelID)
		resolvedCatalog = &res
		if res.DisplayName != "" {
			details.DisplayName = res.DisplayName
		} else {
			details.DisplayName = modelID
		}
		details.Family = res.Family
		if len(res.Tags) > 0 {
			tags := make(map[string]string, len(res.Tags))
			for k, v := range res.Tags {
				tags[k] = v
			}
			details.Tags = tags
		}
	}

	providerType, ok := provider.Index.Get(providerCfg.Type)
	if !ok {
		if resolvedCatalog != nil && details.ContextSize <= 0 && resolvedCatalog.ContextSize > 0 {
			details.ContextSize = resolvedCatalog.ContextSize
		}
		details.Error = fmt.Sprintf("unsupported provider type %q", providerCfg.Type)
		return details
	}

	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	type inspectRes struct {
		info *provider.ProviderModelInfo
		err  error
	}
	done := make(chan inspectRes, 1)
	go func() {
		info, err := providerType.GetModelInfo(providerCfg, modelID)
		done <- inspectRes{info: info, err: err}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			details.Error = res.err.Error()
		} else if res.info != nil {
			details.ContextSize = res.info.ContextSize
			if len(res.info.Attributes) > 0 {
				attrs := make(map[string]any, len(res.info.Attributes))
				for k, v := range res.info.Attributes {
					attrs[k] = v
				}
				details.Attributes = attrs
			}
		}
	case <-lookupCtx.Done():
		details.Error = fmt.Sprintf("model info lookup timed out: %v", lookupCtx.Err())
	}
	if resolvedCatalog != nil && details.ContextSize <= 0 && resolvedCatalog.ContextSize > 0 {
		details.ContextSize = resolvedCatalog.ContextSize
	}
	return details
}

func (r *modelRegistry) FlushContextSizeCache() {
	r.contextSizeMu.Lock()
	r.contextSizeCache = make(map[string]cachedContextSize)
	r.contextSizeMu.Unlock()
}

func (r *modelRegistry) AppConfig() *config.Config {
	r.ioLock.RLock()
	defer r.ioLock.RUnlock()
	return r.appConfig
}

func (r *modelRegistry) ConfigureApp(appConfig *config.Config) {
	r.ioLock.Lock()
	defer r.ioLock.Unlock()
	r.appConfig = appConfig
	if appConfig != nil {
		r.activeProviderKey = appConfig.DefaultProvider
		// Set the default model from the active provider if config exists
		if p, ok := appConfig.Providers[appConfig.DefaultProvider]; ok {
			r.activeModel = p.Model
			r.activeProviderCfg = &p
		}
	}
}

func (r *modelRegistry) SetDB(database *db.DB) {
	r.ioLock.Lock()
	r.db = database
	r.ioLock.Unlock()
}

func (r *modelRegistry) SetModelResolver(resolver *modelcatalog.Resolver) {
	r.ioLock.Lock()
	r.modelResolver = resolver
	r.ioLock.Unlock()
}

func (r *modelRegistry) ModelResolver() *modelcatalog.Resolver {
	r.ioLock.RLock()
	defer r.ioLock.RUnlock()
	return r.modelResolver
}

func (r *modelRegistry) newModelInfo(key string, provConf provider.ProviderConfig, modelID, activeProviderKey, activeModel string) ModelInfo {
	info := ModelInfo{
		ID:           modelID,
		ProviderKey:  key,
		ProviderName: provConf.Name,
		IsActive:     activeProviderKey == key && activeModel == modelID,
	}
	if resolver := r.ModelResolver(); resolver != nil {
		res := resolver.Resolve(key, &provConf, modelID)
		if res.DisplayName != "" {
			info.DisplayName = res.DisplayName
		} else {
			info.DisplayName = modelID
		}
		info.Family = res.Family
		info.Tags = res.Tags
	}
	return info
}

// SnapshotActiveRoute acquires a read lock on ioLock and returns a copy of the
// active provider configuration (or nil), the active model ID, and an unlock
// function that must be called by the caller.
func (r *modelRegistry) SnapshotActiveRoute() (*provider.ProviderConfig, string, func()) {
	r.ioLock.RLock()
	var cfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		cfg = &copyCfg
	}
	return cfg, r.activeModel, r.ioLock.RUnlock
}

// ActiveRouteIdentity returns the active provider key, a copy of the active
// provider configuration (or nil), and the active model ID.
func (r *modelRegistry) ActiveRouteIdentity() (string, *provider.ProviderConfig, string) {
	r.ioLock.RLock()
	defer r.ioLock.RUnlock()
	var cfg *provider.ProviderConfig
	if r.activeProviderCfg != nil {
		copyCfg := *r.activeProviderCfg
		cfg = &copyCfg
	}
	return r.activeProviderKey, cfg, r.activeModel
}

// ActiveReasoningRetention resolves the active route's provider key, model ID,
// and effective reasoning retention policy.
func (r *modelRegistry) ActiveReasoningRetention() (string, string, provider.ReasoningRetention) {
	providerKey, cfg, modelID := r.ActiveRouteIdentity()
	if cfg == nil {
		return providerKey, modelID, provider.ReasoningRetentionFullHistory
	}
	policy, err := cfg.ResolveReasoningRetention(modelID)
	if err != nil {
		return providerKey, modelID, provider.ReasoningRetentionFullHistory
	}
	return providerKey, modelID, policy
}

// --- candidates ---

// modelDiscoveryTimeout bounds how long a model discovery waits for provider
// listings that have not answered yet. Providers still silent at the deadline
// contribute their configured fallback model (if any) instead of blocking the
// whole discovery. It is a package-level variable so tests can shrink it.
var modelDiscoveryTimeout = 2 * time.Second

// providerFetchResult carries one provider's contribution to a discovery.
type providerFetchResult struct {
	providerKey string
	models      []ModelInfo
}

// ListAllModels queries all active providers concurrently and groups their
// models into a single sorted list. Providers that have not answered within
// modelDiscoveryTimeout fall back to their configured main model rather than
// stalling the discovery.
func (r *modelRegistry) ListAllModels() []ModelInfo {
	r.ioLock.RLock()
	appConfig := r.appConfig
	activeProviderKey := r.activeProviderKey
	activeModel := r.activeModel
	database := r.db
	r.ioLock.RUnlock()
	if appConfig == nil || len(appConfig.Providers) == 0 {
		return nil
	}

	keys := make([]string, 0, len(appConfig.Providers))
	for key := range appConfig.Providers {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	fetched := make(chan providerFetchResult, len(keys))
	for _, key := range keys {
		provConf := appConfig.Providers[key]
		go func() {
			fetched <- providerFetchResult{
				providerKey: key,
				models:      r.fetchProviderModels(key, provConf, activeProviderKey, activeModel),
			}
		}()
	}

	deadline := time.NewTimer(modelDiscoveryTimeout)
	defer deadline.Stop()
	answered := make(map[string]bool, len(keys))
	var results []ModelInfo
collect:
	for range keys {
		select {
		case result := <-fetched:
			answered[result.providerKey] = true
			results = append(results, result.models...)
		case <-deadline.C:
			break collect
		}
	}
	// Harvest anything that landed alongside the timeout so late arrivals
	// already in the channel buffer are not lost.
drain:
	for {
		select {
		case result := <-fetched:
			answered[result.providerKey] = true
			results = append(results, result.models...)
		default:
			break drain
		}
	}

	if len(answered) < len(keys) {
		var missing []string
		for _, key := range keys {
			if !answered[key] {
				missing = append(missing, key)
			}
		}
		slog.Warn("model discovery timed out for providers", "timeout", modelDiscoveryTimeout, "providers", missing)
		for _, key := range missing {
			provConf := appConfig.Providers[key]
			if provConf.Model != "" {
				results = append(results, r.newModelInfo(key, provConf, provConf.Model, activeProviderKey, activeModel))
			}
		}
	}

	// Sort by Usage Count first (if DB is present), then Alphabetically
	var usageCounts map[string]int
	if database != nil {
		usageCounts, _ = database.GetChoiceCounts("model")
	}

	sort.Slice(results, func(i, j int) bool {
		// usage count sorting
		if usageCounts != nil {
			keyI := fmt.Sprintf("%s::%s", results[i].ProviderKey, results[i].ID)
			keyJ := fmt.Sprintf("%s::%s", results[j].ProviderKey, results[j].ID)

			countI := usageCounts[keyI]
			countJ := usageCounts[keyJ]

			if countI != countJ {
				return countI > countJ // descending
			}
		}

		// alphabetical tie-breaker
		if results[i].ProviderName == results[j].ProviderName {
			return results[i].ID < results[j].ID
		}
		return results[i].ProviderName < results[j].ProviderName
	})

	return results
}

// fetchProviderModels gathers one provider's contribution to a discovery:
// hardcoded model entries win, a live listing is preferred otherwise, and the
// configured main model is the last-resort fallback.
func (r *modelRegistry) fetchProviderModels(key string, provConf provider.ProviderConfig, activeProviderKey, activeModel string) []ModelInfo {
	if len(provConf.Models) > 0 {
		models := make([]ModelInfo, 0, len(provConf.Models))
		for _, m := range provConf.Models {
			models = append(models, r.newModelInfo(key, provConf, m, activeProviderKey, activeModel))
		}
		return models
	}
	if provType, exists := provider.Index.Get(provConf.Type); exists {
		if fetchedModels, err := provType.GetModelIds(&provConf); err == nil && len(fetchedModels) > 0 {
			models := make([]ModelInfo, 0, len(fetchedModels))
			for _, m := range fetchedModels {
				models = append(models, r.newModelInfo(key, provConf, m, activeProviderKey, activeModel))
			}
			return models
		}
	}
	if provConf.Model != "" {
		return []ModelInfo{r.newModelInfo(key, provConf, provConf.Model, activeProviderKey, activeModel)}
	}
	return nil
}

// RefreshModels runs a full discovery and publishes the result as the
// registry's model cache, returning the discovered list.
func (r *modelRegistry) RefreshModels() []ModelInfo {
	models := r.ListAllModels()
	r.modelsMu.Lock()
	r.modelsCache = models
	r.modelsMu.Unlock()
	return models
}

// WarmModelsCache starts a background model refresh when none is already in
// flight. The hub calls it when a session agent is created so the first
// /models can serve a cached list immediately.
func (r *modelRegistry) WarmModelsCache() {
	r.modelsMu.Lock()
	if r.modelsRefreshing {
		r.modelsMu.Unlock()
		return
	}
	r.modelsRefreshing = true
	r.modelsMu.Unlock()
	go func() {
		defer func() {
			r.modelsMu.Lock()
			r.modelsRefreshing = false
			r.modelsMu.Unlock()
		}()
		r.RefreshModels()
	}()
}

// CachedModels returns the published model cache, re-marking the current
// active model so a switch after publication is reflected without waiting for
// a new discovery. It returns nil when nothing was published yet.
func (r *modelRegistry) CachedModels() []ModelInfo {
	r.modelsMu.Lock()
	cached := r.modelsCache
	r.modelsMu.Unlock()
	if cached == nil {
		return nil
	}
	r.ioLock.RLock()
	activeProviderKey := r.activeProviderKey
	activeModel := r.activeModel
	r.ioLock.RUnlock()
	models := make([]ModelInfo, len(cached))
	for i, model := range cached {
		model.IsActive = activeProviderKey == model.ProviderKey && activeModel == model.ID
		models[i] = model
	}
	return models
}

// --- active route ---

// SwitchActiveModel changes the active configuration settings
func (r *modelRegistry) switchActiveModel(providerKey, modelID string) error {
	return r.switchActiveModelInternal(providerKey, modelID, true)
}

func (r *modelRegistry) switchActiveModelWithoutRecording(providerKey, modelID string) error {
	return r.switchActiveModelInternal(providerKey, modelID, false)
}

func (r *modelRegistry) switchActiveModelInternal(providerKey, modelID string, recordChoice bool) error {
	r.ioLock.Lock()
	defer r.ioLock.Unlock()
	if r.appConfig == nil {
		return fmt.Errorf("application configuration is not available")
	}
	if modelID == "" {
		return fmt.Errorf("model ID is required")
	}

	// If switching to the same model on the same provider, do nothing
	if r.activeProviderKey == providerKey && r.activeModel == modelID {
		return nil
	}

	// Fetch config for new provider
	newProvider, exists := r.appConfig.Providers[providerKey]
	if !exists {
		return fmt.Errorf("provider %s not found", providerKey)
	}
	if len(newProvider.Models) > 0 {
		available := false
		for _, model := range newProvider.Models {
			if model == modelID {
				available = true
				break
			}
		}
		if !available {
			return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
		}
	} else if newProvider.Model != modelID {
		providerType, ok := provider.Index.Get(newProvider.Type)
		if !ok {
			return fmt.Errorf("provider type %q is not registered", newProvider.Type)
		}
		models, err := providerType.GetModelIds(&newProvider)
		if err != nil {
			return fmt.Errorf("list models for provider %s: %w", providerKey, err)
		}
		available := false
		for _, model := range models {
			if model == modelID {
				available = true
				break
			}
		}
		if !available {
			return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
		}
	}

	var newProviderType provider.ProviderType
	newModelLoaded := false
	if newProvider.ModelSelfManagement {
		var ok bool
		newProviderType, ok = provider.Index.Get(newProvider.Type)
		if !ok {
			return fmt.Errorf("provider type %q is not registered", newProvider.Type)
		}
		if err := newProviderType.LoadModel(&newProvider, modelID); err != nil {
			return fmt.Errorf("load model %s for provider %s: %w", modelID, providerKey, err)
		}
		newModelLoaded = true
	}

	var previousProviderType provider.ProviderType
	previousUnloaded := false
	if r.activeProviderCfg != nil && r.activeModel != "" && r.activeProviderCfg.ModelSelfManagement {
		var ok bool
		previousProviderType, ok = provider.Index.Get(r.activeProviderCfg.Type)
		if !ok {
			if newModelLoaded {
				_ = newProviderType.UnloadModel(&newProvider, modelID)
			}
			return fmt.Errorf("provider type %q is not registered", r.activeProviderCfg.Type)
		}
		if err := previousProviderType.UnloadModel(r.activeProviderCfg, r.activeModel); err != nil {
			rollbackErr := error(nil)
			if newModelLoaded {
				rollbackErr = newProviderType.UnloadModel(&newProvider, modelID)
			}
			return errors.Join(fmt.Errorf("unload model %s for provider %s: %w", r.activeModel, r.activeProviderKey, err), rollbackErr)
		}
		previousUnloaded = true
	}

	if recordChoice && r.db != nil {
		if err := r.db.RecordChoice("model", modelID, providerKey); err != nil {
			var rollbackErr error
			if previousUnloaded {
				rollbackErr = previousProviderType.LoadModel(r.activeProviderCfg, r.activeModel)
			}
			if newModelLoaded {
				rollbackErr = errors.Join(rollbackErr, newProviderType.UnloadModel(&newProvider, modelID))
			}
			return errors.Join(fmt.Errorf("record model choice: %w", err), rollbackErr)
		}
	}

	r.activeProviderKey = providerKey
	r.activeProviderCfg = &newProvider
	r.activeModel = modelID
	return nil
}

func (r *modelRegistry) validateModel(providerKey, modelID string) error {
	r.ioLock.RLock()
	appConfig := r.appConfig
	var providerConfig provider.ProviderConfig
	if appConfig != nil {
		var exists bool
		providerConfig, exists = appConfig.Providers[providerKey]
		if !exists {
			r.ioLock.RUnlock()
			return fmt.Errorf("provider %s not found", providerKey)
		}
	}
	r.ioLock.RUnlock()
	if appConfig == nil {
		return fmt.Errorf("application configuration is not available")
	}
	if modelID == "" {
		return fmt.Errorf("model ID is required")
	}
	if len(providerConfig.Models) > 0 {
		for _, model := range providerConfig.Models {
			if model == modelID {
				return nil
			}
		}
		return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
	}
	if providerConfig.Model == modelID {
		return nil
	}
	providerType, ok := provider.Index.Get(providerConfig.Type)
	if !ok {
		return fmt.Errorf("provider type %q is not registered", providerConfig.Type)
	}
	models, err := providerType.GetModelIds(&providerConfig)
	if err != nil {
		return fmt.Errorf("list models for provider %s: %w", providerKey, err)
	}
	for _, model := range models {
		if model == modelID {
			return nil
		}
	}
	return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
}

func (r *modelRegistry) ActiveModelState() ModelState {
	r.ioLock.RLock()
	defer r.ioLock.RUnlock()
	state := ModelState{ProviderKey: r.activeProviderKey, ModelID: r.activeModel}
	if r.activeProviderCfg != nil {
		state.ProviderName = r.activeProviderCfg.Name
	}
	if state.ProviderName == "" {
		state.ProviderName = state.ProviderKey
	}
	return state
}

// --- history ---

// RestoreLastModel loads the most recent model selected by the user.
// Restores persisted (provider, modelID) optimistically using only local config
// validation so session startup never blocks on synchronous provider HTTP calls
// (such as GetModelIds or LoadModel). If the restored provider uses
// ModelSelfManagement, LoadModel is triggered asynchronously in the background.
func (r *modelRegistry) RestoreLastModel() {
	r.ioLock.RLock()
	database := r.db
	r.ioLock.RUnlock()
	if database == nil {
		return
	}
	lastSelection, err := database.GetLastChoice("model")
	if err != nil || lastSelection == nil {
		return
	}
	providerKey := lastSelection.Provider
	modelID := lastSelection.ChoiceID
	if modelID == "" {
		return
	}

	r.ioLock.Lock()
	if r.appConfig == nil {
		r.ioLock.Unlock()
		return
	}
	newProvider, exists := r.appConfig.Providers[providerKey]
	if !exists {
		r.ioLock.Unlock()
		return
	}
	var providerType provider.ProviderType
	if newProvider.Type != "" || newProvider.ModelSelfManagement {
		var ok bool
		providerType, ok = provider.Index.Get(newProvider.Type)
		if !ok {
			r.ioLock.Unlock()
			return
		}
	}
	if len(newProvider.Models) > 0 {
		found := false
		for _, candidate := range newProvider.Models {
			if candidate == modelID {
				found = true
				break
			}
		}
		if !found {
			r.ioLock.Unlock()
			return
		}
	}
	storedCfg := newProvider
	r.activeProviderKey = providerKey
	r.activeProviderCfg = &storedCfg
	r.activeModel = modelID
	shouldLoad := newProvider.ModelSelfManagement
	loadCfg := newProvider
	r.ioLock.Unlock()

	if shouldLoad {
		go func(cfg provider.ProviderConfig, pt provider.ProviderType, pKey, mID string) {
			if loadErr := pt.LoadModel(&cfg, mID); loadErr != nil {
				slog.Warn("background model load during restore failed", "provider", pKey, "model", mID, "error", loadErr)
			}
		}(loadCfg, providerType, providerKey, modelID)
	}
}
