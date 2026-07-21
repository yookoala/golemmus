package provider

import (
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
	// The init() function should have registered "ollama" and "lmstudio" into the global 'Index'
	if _, exists := Index.Get("ollama"); !exists {
		t.Error("init() failed to register 'ollama' provider")
	}

	if _, exists := Index.Get("lmstudio"); !exists {
		t.Error("init() failed to register 'lmstudio' provider")
	}
}
