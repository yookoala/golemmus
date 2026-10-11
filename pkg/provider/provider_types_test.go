package provider

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProviderTypeIndex(t *testing.T) {
	// Let's test the registry itself
	index := NewProviderTypeIndex()

	if _, exists := index.Get("unknown-provider"); exists {
		t.Error("Expected unknown-provider to not exist")
	}

	// Register a dummy provider
	dummyProvider := &commonProviderType{
		id: "dummy",
	}

	index.Register(dummyProvider)

	if prov, exists := index.Get("dummy"); !exists {
		t.Error("Expected dummy provider to exist after registration")
	} else if prov.GetId() != "dummy" {
		t.Errorf("Expected provider ID to be 'dummy', got '%s'", prov.GetId())
	}
}

func TestGlobalInitRegistration(t *testing.T) {
	// The init() function should have registered the built-in providers into the global 'Index'
	if _, exists := Index.Get("ollama"); !exists {
		t.Error("init() failed to register 'ollama' provider")
	}

	if _, exists := Index.Get("lmstudio"); !exists {
		t.Error("init() failed to register 'lmstudio' provider")
	}

	if _, exists := Index.Get("llama-server"); !exists {
		t.Error("init() failed to register 'llama-server' provider")
	}

	if _, exists := Index.Get("strata"); !exists {
		t.Error("init() failed to register 'strata' provider")
	}
}

func TestBuiltInProviderPingsAreCallable(t *testing.T) {
	paths := map[string]string{
		"ollama":       "/api/version",
		"lmstudio":     "/models",
		"llama-server": "/health",
		"strata":       "/health",
	}
	for id, expectedPath := range paths {
		t.Run(id, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != expectedPath {
					t.Errorf("ping path = %q, want %q", r.URL.Path, expectedPath)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			providerType, ok := Index.Get(id)
			if !ok {
				t.Fatalf("provider %q is not registered", id)
			}
			if err := providerType.Ping(&ProviderConfig{BaseURL: server.URL}); err != nil {
				t.Fatalf("ping %s: %v", id, err)
			}
		})
	}
}

// TestBuiltInProviderPingClientsAreBounded pins the guarantee the agent's
// turn monitor relies on: ProviderType.Ping takes no context, so every
// built-in probe runs on the shared HTTP client with an explicit 10-second
// timeout. A monitor's join over an outstanding probe is bounded by this
// client timeout rather than by fabricated cancellation.
func TestBuiltInProviderPingClientsAreBounded(t *testing.T) {
	for _, id := range []string{"ollama", "lmstudio", "llama-server", "strata"} {
		providerType, ok := Index.Get(id)
		if !ok {
			t.Fatalf("provider %q is not registered", id)
		}
		common, isCommon := providerType.(*commonProviderType)
		if !isCommon {
			t.Fatalf("provider %q is not a commonProviderType", id)
		}
		if common.c == nil || common.c.Timeout != 10*time.Second {
			t.Errorf("provider %q ping client timeout = %v, want the bounded 10s", id, common.c.Timeout)
		}
	}
}

func TestLoadUnloadBoundaries(t *testing.T) {
	var loadCalled bool
	var unloadCalled bool

	testProvider := &commonProviderType{
		id: "test",
		modelLoader: func(c *http.Client, p *ProviderConfig, model string) error {
			loadCalled = true
			return nil
		},
		modelUnloader: func(c *http.Client, p *ProviderConfig, model string) error {
			unloadCalled = true
			return nil
		},
	}

	Index.Register(testProvider)

	cfg := &ProviderConfig{
		Type:                "test",
		ModelSelfManagement: true,
	}

	prov, ok := Index.Get("test")
	if !ok {
		t.Fatal("failed to get registered test provider")
	}

	err := prov.LoadModel(cfg, "model1")
	if err != nil {
		t.Errorf("expected no error loading model, got: %v", err)
	}

	if !loadCalled {
		t.Error("expected load function to be called")
	}

	err = prov.UnloadModel(cfg, "model1")
	if err != nil {
		t.Errorf("expected no error unloading model, got: %v", err)
	}

	if !unloadCalled {
		t.Error("expected unload function to be called")
	}
}
