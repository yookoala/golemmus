package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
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

	if _, exists := Index.Get("copilot"); !exists {
		t.Error("init() failed to register 'copilot' provider")
	}
}

func TestBuiltInProviderPingsAreCallable(t *testing.T) {
	paths := map[string]string{
		"ollama":       "/api/version",
		"lmstudio":     "/v1/models",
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

// resolverProviderType is a provider type that implements InferenceResolver.
type resolverProviderType struct {
	commonProviderType
	apiKey  string
	baseURL string
	headers map[string]string
	err     error
}

func (t *resolverProviderType) ResolveInference(p *ProviderConfig) (string, string, map[string]string, error) {
	return t.apiKey, t.baseURL, t.headers, t.err
}

func TestResolveInferenceRoute(t *testing.T) {
	cfg := &ProviderConfig{Type: "ollama", APIKey: "static-key", BaseURL: "http://localhost:11434/v1"}

	// Static provider types fall back to the configured APIKey and BaseURL.
	ollamaType, ok := Index.Get("ollama")
	if !ok {
		t.Fatal("ollama provider is not registered")
	}
	apiKey, baseURL, headers, err := ResolveInferenceRoute(ollamaType, cfg)
	if err != nil || apiKey != "static-key" || baseURL != cfg.BaseURL || headers != nil {
		t.Errorf("static fallback = (%q, %q, %v, %v), want (static-key, %q, nil, nil)", apiKey, baseURL, headers, err, cfg.BaseURL)
	}

	// Unregistered provider types fall back the same way.
	apiKey, baseURL, headers, err = ResolveInferenceRoute(nil, cfg)
	if err != nil || apiKey != "static-key" || baseURL != cfg.BaseURL || headers != nil {
		t.Errorf("nil provider fallback = (%q, %q, %v, %v), want (static-key, %q, nil, nil)", apiKey, baseURL, headers, err, cfg.BaseURL)
	}

	// Resolver types take over the route, headers included.
	resolver := &resolverProviderType{commonProviderType: commonProviderType{id: "resolver"}, apiKey: "session-key", baseURL: "https://api.example", headers: map[string]string{"Editor-Version": "vscode/1.87.2"}}
	apiKey, baseURL, headers, err = ResolveInferenceRoute(resolver, cfg)
	if err != nil || apiKey != "session-key" || baseURL != "https://api.example" || headers["Editor-Version"] != "vscode/1.87.2" {
		t.Errorf("resolver route = (%q, %q, %v, %v), want (session-key, https://api.example, editor headers, nil)", apiKey, baseURL, headers, err)
	}

	// Resolver errors propagate to the caller.
	resolver.err = fmt.Errorf("exchange failed")
	if _, _, _, err := ResolveInferenceRoute(resolver, cfg); err == nil {
		t.Error("expected resolver error to propagate")
	}

	if _, _, _, err := ResolveInferenceRoute(nil, nil); err == nil {
		t.Error("expected error for nil provider config without resolver")
	}
}
