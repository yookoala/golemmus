package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

// TestDaemonProxyConfigOverride pins the daemon-side proxy consumption: the
// daemon's --proxy-url/--proxy-api-key replace the config file's providers
// through the same proxy.FetchConfig wiring the client path used, keeping the
// config file's database/session sections, while a daemon without proxy
// settings keeps its loaded config untouched.
func TestDaemonProxyConfigOverride(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/providers" {
			http.Error(writer, "not found", http.StatusNotFound)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"default_provider": "proxied",
			"providers": map[string]any{
				"proxied": map[string]any{"base_url": "http://proxied.test/v1", "model": "proxied-model"},
			},
		})
	}))
	defer proxyServer.Close()

	cfg := &config.Config{
		DefaultProvider: "direct",
		Providers:       map[string]provider.ProviderConfig{"direct": {BaseURL: "http://direct.test/v1", Model: "direct-model"}},
		Database:        config.DatabaseConfig{BackupInterval: "3600s", BackupKeep: ptr(2)},
		Session:         config.SessionConfig{Retention: "14d"},
	}
	applied, err := applyDaemonProxyConfig(context.Background(), cfg, proxyServer.URL, "daemon-key")
	if err != nil {
		t.Fatalf("apply daemon proxy config: %v", err)
	}
	if applied.DefaultProvider != "proxied" {
		t.Fatalf("default provider = %q, want the proxy-supplied provider", applied.DefaultProvider)
	}
	proxied, ok := applied.Providers["proxied"]
	if !ok || proxied.BaseURL != "http://proxied.test/v1" || proxied.Model != "proxied-model" {
		t.Fatalf("proxied provider = %+v, want the proxy-supplied wiring", proxied)
	}
	if proxied.APIKey != "daemon-key" {
		t.Fatalf("proxied api key = %q, want the daemon-supplied proxy key", proxied.APIKey)
	}
	if applied.Database.BackupInterval != cfg.Database.BackupInterval || applied.Session.Retention != cfg.Session.Retention {
		t.Fatalf("applied database/session = %+v/%+v, want the config file's sections kept", applied.Database, applied.Session)
	}

	untouched, err := applyDaemonProxyConfig(context.Background(), cfg, "", "")
	if err != nil {
		t.Fatalf("apply without proxy flags: %v", err)
	}
	if untouched != cfg {
		t.Fatal("a daemon without proxy settings rewrote its config, want the loaded config as-is")
	}
}

func ptr(value int) *int { return &value }
