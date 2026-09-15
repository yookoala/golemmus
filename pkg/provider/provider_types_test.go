package provider

import (
	"net/http"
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
