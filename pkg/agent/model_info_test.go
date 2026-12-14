package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

func TestResolveContextAndTriggerDoesNotStickilyCacheZero(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				// First call: model unloaded with native GGUF (ctx-size 0).
				http.Error(w, "not loaded", http.StatusServiceUnavailable)
				return
			}
			// Subsequent calls: model loaded with 131072 context size.
			fmt.Fprint(w, `{"role":"model","default_generation_settings":{"n_ctx":131072}}`)
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"native-m","status":{"value":"unloaded","args":["--ctx-size","0"]}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := &config.Config{
		DefaultProvider: "llama",
		Providers: map[string]provider.ProviderConfig{
			"llama": {
				Name:    "Local Llama",
				Type:    "llama-server",
				BaseURL: server.URL,
				Model:   "native-m",
			},
		},
	}
	reg := newModelRegistry()
	reg.ConfigureApp(cfg)

	// Call 1: returns 0 and must NOT stickily cache 0.
	ctxSize1, _ := reg.ResolveContextAndTrigger(context.Background(), nil, 5)
	if ctxSize1 != 0 {
		t.Fatalf("call 1 contextSize = %d, want 0", ctxSize1)
	}

	// Call 2: hits server again and gets 131072, caching it.
	ctxSize2, _ := reg.ResolveContextAndTrigger(context.Background(), nil, 5)
	if ctxSize2 != 131072 {
		t.Fatalf("call 2 contextSize = %d, want 131072", ctxSize2)
	}
	callsAfter2 := calls.Load()

	// Call 3: served from cache without hitting /props again.
	ctxSize3, _ := reg.ResolveContextAndTrigger(context.Background(), nil, 5)
	if ctxSize3 != 131072 {
		t.Fatalf("call 3 contextSize = %d, want 131072", ctxSize3)
	}
	if calls.Load() != callsAfter2 {
		t.Fatalf("expected call 3 to hit cache; /props calls went from %d to %d", callsAfter2, calls.Load())
	}
}

func TestAgentInspectModelSuccessErrorAndNoSecretLeak(t *testing.T) {
	const secretKey = "sk-super-secret-do-not-leak"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			if r.URL.Query().Get("model") == "qwen-1m" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"role":"model","default_generation_settings":{"n_ctx":1048576},"model_path":"/models/qwen.gguf","total_slots":4}`)
				return
			}
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := &config.Config{
		DefaultProvider: "llama",
		Providers: map[string]provider.ProviderConfig{
			"llama": {
				Name:    "Local Router",
				Type:    "llama-server",
				BaseURL: server.URL,
				APIKey:  secretKey,
				Model:   "qwen-1m",
			},
		},
	}
	ag := NewAgent(WithAppConfig(cfg))

	// 1. Success path.
	details := ag.InspectModel(context.Background(), "llama", "qwen-1m")
	if details.Error != "" {
		t.Fatalf("InspectModel unexpected error: %q", details.Error)
	}
	if details.ProviderName != "Local Router" || details.ProviderType != "llama-server" || details.ContextSize != 1048576 {
		t.Fatalf("unexpected details: %+v", details)
	}
	encoded, _ := json.Marshal(details)
	if strings.Contains(string(encoded), secretKey) {
		t.Fatalf("InspectModel leaked APIKey: %s", string(encoded))
	}

	// 2. Missing provider returns clean Error without panicking.
	missing := ag.InspectModel(context.Background(), "nonexistent", "m")
	if missing.Error == "" {
		t.Fatalf("expected error for missing provider, got %+v", missing)
	}
}
