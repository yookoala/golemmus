package modelcatalog

import (
	"log/slog"
	"strings"
	"sync"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

// Resolved holds the catalog-enriched metadata for a served model ID.
type Resolved struct {
	DisplayName string
	Family      string
	Tags        map[string]string
	Ref         string
	ContextSize int
}

// Resolver enriches served model IDs using ordered global match rules, a
// canonical Catalog, and optional heuristic auto-tagging.
type Resolver struct {
	catalog Catalog
	rules   []config.MatchRule
	autoTag bool
	logger  *slog.Logger

	autoMu    sync.Mutex
	autoCache map[string]map[string]string
}

// NewResolver constructs a Resolver. A nil catalog or empty rules slice is
// valid and degrades gracefully to auto-tagging and raw IDs.
func NewResolver(catalog Catalog, rules []config.MatchRule, autoTag bool, logger *slog.Logger) *Resolver {
	if logger == nil {
		logger = slog.Default()
	}
	var copied []config.MatchRule
	if len(rules) > 0 {
		copied = make([]config.MatchRule, len(rules))
		copy(copied, rules)
	}
	return &Resolver{
		catalog:   catalog,
		rules:     copied,
		autoTag:   autoTag,
		logger:    logger,
		autoCache: make(map[string]map[string]string),
	}
}

// Resolve enriches (providerKey, provCfg, modelID) via the four-step cascade:
//  1. Cumulative rule evaluation (merged tags, last non-empty ref → Lookup)
//  2. Normalized exact Lookup
//  3. Suffix MatchBySuffix
//  4. Raw served ID fallback
//
// In all steps, explicit matched-rule tags override auto-tags per key.
func (r *Resolver) Resolve(providerKey string, provCfg *provider.ProviderConfig, modelID string) Resolved {
	var provType string
	if provCfg != nil {
		provType = provCfg.Type
	}

	var (
		matchedIndices []int
		matchedRef     string
		ruleTags       map[string]string
	)
	for i, rule := range r.rules {
		if rule.Provider != "" && rule.Provider != providerKey {
			continue
		}
		if rule.Type != "" && rule.Type != provType {
			continue
		}
		if !MatchGlob(rule.Model, modelID) {
			continue
		}
		matchedIndices = append(matchedIndices, i)
		if rule.Ref != "" {
			matchedRef = rule.Ref
		}
		if len(rule.Tags) > 0 {
			if ruleTags == nil {
				ruleTags = make(map[string]string, len(rule.Tags))
			}
			for k, v := range rule.Tags {
				ruleTags[k] = v
			}
		}
	}

	// Merge tags: auto-tags first, then explicit matched-rule tags win per key.
	var tags map[string]string
	if r.autoTag {
		if auto := r.cachedAutoTags(modelID); len(auto) > 0 {
			tags = make(map[string]string, len(auto)+len(ruleTags))
			for k, v := range auto {
				tags[k] = v
			}
		}
	}
	if len(ruleTags) > 0 {
		if tags == nil {
			tags = make(map[string]string, len(ruleTags))
		}
		for k, v := range ruleTags {
			tags[k] = v
		}
	}

	res := Resolved{
		DisplayName: modelID,
		Tags:        tags,
	}
	path := "raw"

	if r.catalog != nil {
		// Step 1: Rule ref lookup.
		if matchedRef != "" {
			if entry, ok := r.catalog.Lookup(matchedRef); ok {
				applyEntry(&res, entry, modelID)
				path = "rule"
			}
		}
		// Step 2: Normalized exact lookup.
		if path == "raw" {
			norm := normalize(modelID)
			if norm != "" {
				if entry, ok := r.catalog.Lookup(norm); ok {
					applyEntry(&res, entry, modelID)
					path = "exact"
				} else if suffix := lastPathSegment(norm); suffix != "" {
					// Step 3: Suffix match.
					if entry, ok := r.catalog.MatchBySuffix(suffix); ok {
						applyEntry(&res, entry, modelID)
						path = "suffix"
					}
				}
			}
		}
	}

	if path == "rule" {
		r.logger.Debug("model catalog resolved",
			"path", path,
			"rules", matchedIndices,
			"provider", providerKey,
			"model", modelID,
			"ref", res.Ref,
			"display_name", res.DisplayName,
		)
	} else {
		r.logger.Debug("model catalog resolved",
			"path", path,
			"provider", providerKey,
			"model", modelID,
			"ref", res.Ref,
			"display_name", res.DisplayName,
		)
	}

	return res
}

// LookupContextSize returns the catalog-resolved context window for the model,
// or 0 if no catalog entry applies.
func (r *Resolver) LookupContextSize(providerKey string, provCfg *provider.ProviderConfig, modelID string) int {
	if r == nil {
		return 0
	}
	return r.Resolve(providerKey, provCfg, modelID).ContextSize
}

func (r *Resolver) cachedAutoTags(modelID string) map[string]string {
	r.autoMu.Lock()
	defer r.autoMu.Unlock()
	if cached, ok := r.autoCache[modelID]; ok {
		return cached
	}
	derived := AutoTags(modelID)
	r.autoCache[modelID] = derived
	return derived
}

func applyEntry(res *Resolved, entry Entry, fallbackID string) {
	if entry.Name != "" {
		res.DisplayName = entry.Name
	} else {
		res.DisplayName = fallbackID
	}
	res.Family = entry.Family
	res.Ref = entry.ID
	res.ContextSize = entry.ContextSize
}

// normalize lowercases a served ID, strips one trailing quant/format segment,
// and strips a trailing ".gguf" extension.
func normalize(modelID string) string {
	s := strings.TrimSpace(modelID)
	if s == "" {
		return ""
	}
	if loc := trailingQuantRe.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	s = strings.ToLower(s)
	s = strings.TrimSuffix(s, ".gguf")
	return s
}
