package modelcatalog

import (
	"context"
	"log/slog"
	"strings"

	"github.com/yookoala/golemmus/pkg/config"
)

// NewResolverFromConfig builds a shared Resolver from the application's catalog
// configuration and starts loading the catalog source asynchronously so callers
// (hub/TUI startup) never block on the network.
//
// Returns (nil, nil) when cfg is nil or catalog enrichment is disabled.
func NewResolverFromConfig(cfg *config.Config, logger *slog.Logger, options ...SourceOptions) (*Resolver, error) {
	if cfg == nil {
		return nil, nil
	}
	policy, err := cfg.CatalogPolicy()
	if err != nil {
		return nil, err
	}
	if !policy.Enabled {
		return nil, nil
	}
	if logger == nil {
		logger = slog.Default()
	}

	opts := SourceOptions{
		URL:    policy.URL,
		TTL:    policy.Refresh,
		Logger: logger,
	}
	for _, override := range options {
		if strings.TrimSpace(override.URL) != "" {
			opts.URL = override.URL
		}
		if strings.TrimSpace(override.CachePath) != "" {
			opts.CachePath = override.CachePath
		}
		if override.TTL != 0 {
			opts.TTL = override.TTL
		}
		if override.Logger != nil {
			opts.Logger = override.Logger
		}
	}

	source := NewSource(opts)
	resolver := NewResolver(source, policy.Matches, policy.AutoTag, opts.Logger)

	go func() {
		if err := source.Load(context.Background()); err != nil {
			opts.Logger.Warn("background model catalog load failed", "url", opts.URL, "error", err)
		}
	}()

	return resolver, nil
}
