package proxy

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

func NewHandler(cfg *config.Config) (http.Handler, error) {
	if cfg == nil {
		return nil, fmt.Errorf("proxy config is nil")
	}
	upstreams := make(map[string]*url.URL, len(cfg.Providers))
	for key, p := range cfg.Providers {
		if strings.TrimSpace(key) == "" || key == "." || key == ".." {
			return nil, fmt.Errorf("invalid provider key %q", key)
		}
		if p.Type == "copilot" {
			return nil, fmt.Errorf("provider %q has type \"copilot\": copilot providers are not proxyable in v1 because their auth tokens are dynamic", key)
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("provider %q has invalid base_url %q", key, p.BaseURL)
		}
		upstreams[key] = u
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.APIKey != "" {
			expected := []byte("Bearer " + cfg.APIKey)
			actual := []byte(r.Header.Get("Authorization"))
			if subtle.ConstantTimeCompare(actual, expected) != 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
		}

		if r.URL.Path == "/providers" && r.Method == http.MethodGet {
			scheme := "http"
			if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
				scheme = "https"
			}
			proxyBase := scheme + "://" + r.Host
			sanitized := make(map[string]provider.ProviderConfig, len(cfg.Providers))
			for key, p := range cfg.Providers {
				p.APIKey = ""
				p.Extra = nil
				p.BaseURL = fmt.Sprintf("%s/providers/%s/v1", proxyBase, url.PathEscape(key))
				sanitized[key] = p
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				DefaultProvider string                             `json:"default_provider"`
				Providers       map[string]provider.ProviderConfig `json:"providers"`
			}{cfg.DefaultProvider, sanitized})
			return
		}

		parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
		if len(parts) < 2 || parts[0] != "providers" {
			http.NotFound(w, r)
			return
		}
		key, err := url.PathUnescape(parts[1])
		upstream, ok := upstreams[key]
		if err != nil || !ok {
			http.NotFound(w, r)
			return
		}
		escapedRemainder := strings.Join(parts[2:], "/")
		remainder, err := url.PathUnescape(escapedRemainder)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		upstreamProvider := cfg.Providers[key]
		proxy := &httputil.ReverseProxy{
			FlushInterval: -1,
			Rewrite: func(pr *httputil.ProxyRequest) {
				req := pr.Out
				target := *upstream
				escapedUpstreamPath := target.EscapedPath()
				upstreamPath := strings.TrimRight(target.Path, "/")
				escapedUpstreamPath = strings.TrimRight(escapedUpstreamPath, "/")
				if strings.HasSuffix(upstreamPath, "/v1") {
					upstreamPath = strings.TrimSuffix(upstreamPath, "/v1")
					escapedUpstreamPath = strings.TrimSuffix(escapedUpstreamPath, "/v1")
				}
				if remainder == "" {
					target.Path = upstreamPath
					if target.Path == "" {
						target.Path = "/"
					}
					if upstream.RawPath != "" {
						target.RawPath = escapedUpstreamPath
					} else {
						target.RawPath = ""
					}
				} else {
					target.Path = strings.TrimRight(upstreamPath, "/") + "/" + strings.TrimLeft(remainder, "/")
					escapedTargetPath := strings.TrimRight(escapedUpstreamPath, "/") + "/" + strings.TrimLeft(escapedRemainder, "/")
					if upstream.RawPath != "" || strings.Contains(escapedRemainder, "%") {
						if unescapedTargetPath, unescapeErr := url.PathUnescape(escapedTargetPath); unescapeErr == nil && unescapedTargetPath == target.Path {
							target.RawPath = escapedTargetPath
						} else {
							target.RawPath = ""
						}
					} else {
						target.RawPath = ""
					}
				}
				target.RawQuery = req.URL.RawQuery
				target.Fragment = ""
				req.URL = &target
				req.Host = target.Host
				req.Header.Del("Authorization")
				if upstreamProvider.APIKey != "" {
					req.Header.Set("Authorization", "Bearer "+upstreamProvider.APIKey)
				}
			},
		}
		proxy.ServeHTTP(w, r)
	}), nil
}

func FetchConfig(ctx context.Context, client *http.Client, proxyURL, proxyAPIKey string) (*config.Config, error) {
	proxyURL = strings.TrimRight(strings.TrimSpace(proxyURL), "/")
	if proxyURL == "" {
		return nil, fmt.Errorf("proxy URL is required")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL+"/providers", nil)
	if err != nil {
		return nil, fmt.Errorf("create proxy config request: %w", err)
	}
	if proxyAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+proxyAPIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch proxy config: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch proxy config: unexpected status %s", resp.Status)
	}
	var payload struct {
		DefaultProvider string                             `json:"default_provider"`
		Providers       map[string]provider.ProviderConfig `json:"providers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode proxy config: %w", err)
	}
	defaultKeep := config.DefaultBackupPolicy().Keep
	cfg := &config.Config{
		DefaultProvider: payload.DefaultProvider,
		Providers:       payload.Providers,
		Database:        config.DatabaseConfig{BackupInterval: config.DefaultBackupPolicy().Interval.String(), BackupKeep: &defaultKeep},
		Session:         config.SessionConfig{Retention: "30d"},
	}
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]provider.ProviderConfig)
	}
	for key, prov := range cfg.Providers {
		if prov.Name == "" {
			prov.Name = key
		}
		if proxyAPIKey != "" {
			prov.APIKey = proxyAPIKey
		}
		cfg.Providers[key] = prov
	}
	return cfg, nil
}
