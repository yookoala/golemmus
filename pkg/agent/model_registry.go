package agent

import (
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
)

// modelRegistry owns the agent's provider/model binding: the candidate list,
// the active route, and the persisted selection history behind switching.
type modelRegistry struct {
	appConfig         *config.Config
	db                *db.DB
	ioLock            *sync.RWMutex
	activeProviderKey string
	activeProviderCfg *provider.ProviderConfig
	activeModel       string
}

func newModelRegistry() *modelRegistry {
	return &modelRegistry{
		ioLock:            new(sync.RWMutex),
		activeProviderKey: "default",
	}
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

// --- candidates ---

// ListAllModels queries all active providers and groups models into a single list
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

	var results []ModelInfo

	// Loop over providers to get models
	for key, provConf := range appConfig.Providers {
		// If models are hardcoded:
		if len(provConf.Models) > 0 {
			for _, m := range provConf.Models {
				results = append(results, ModelInfo{
					ID:           m,
					ProviderKey:  key,
					ProviderName: provConf.Name,
					IsActive:     activeProviderKey == key && activeModel == m,
				})
			}
		} else {
			// Query the actual models array via Provider Index
			if provType, exists := provider.Index.Get(provConf.Type); exists {
				fetchedModels, err := provType.GetModelIds(&provConf)
				if err == nil && len(fetchedModels) > 0 {
					for _, m := range fetchedModels {
						results = append(results, ModelInfo{
							ID:           m,
							ProviderKey:  key,
							ProviderName: provConf.Name,
							IsActive:     activeProviderKey == key && activeModel == m,
						})
					}
					continue // move onto next provider
				}
			}

			// Fallback: Defaulting to the configured main model for this provider if fetching fails
			if provConf.Model != "" {
				results = append(results, ModelInfo{
					ID:           provConf.Model,
					ProviderKey:  key,
					ProviderName: provConf.Name,
					IsActive:     activeProviderKey == key && activeModel == provConf.Model,
				})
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

// --- active route ---

// SwitchActiveModel changes the active configuration settings
func (r *modelRegistry) switchActiveModel(providerKey, modelID string) error {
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

	if r.db != nil {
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
// Uses DB history if available, ignores error if the DB fails to read.
func (r *modelRegistry) RestoreLastModel() {
	if r.db != nil {
		lastSelection, err := r.db.GetLastChoice("model")
		if err == nil && lastSelection != nil {
			r.switchActiveModel(lastSelection.Provider, lastSelection.ChoiceID)
		}
	}
}
