package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestLlamaServerGetModelIds(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("expected URL path '/v1/models', got %q", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("expected method GET, got %q", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("expected bearer authorization, got %q", got)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"local-model"},{"id":"draft-model"}]}`)
	}))
	defer mockServer.Close()

	models, err := LlamaServerGetModelIds(mockServer.Client(), &ProviderConfig{
		BaseURL: mockServer.URL + "/",
		APIKey:  "secret",
	})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if want := []string{"local-model", "draft-model"}; !reflect.DeepEqual(models, want) {
		t.Errorf("expected models %v, got %v", want, models)
	}
}

func TestLlamaServerGetModelInfo(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			t.Errorf("expected URL path '/props', got %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("expected bearer authorization, got %q", got)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"default_generation_settings":{"n_ctx":32768,"model":"local-model"},
			"model_path":"/models/local.gguf",
			"total_slots":2
		}`)
	}))
	defer mockServer.Close()

	info, err := LlamaServerGetModelInfo(mockServer.Client(), &ProviderConfig{
		BaseURL: mockServer.URL,
		APIKey:  "secret",
	}, "local-model")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if info.Id != "local-model" {
		t.Errorf("expected model ID local-model, got %q", info.Id)
	}
	if info.ContextSize != 32768 {
		t.Errorf("expected context size 32768, got %d", info.ContextSize)
	}
	if info.Attributes["model_path"] != "/models/local.gguf" {
		t.Errorf("expected model_path attribute, got %v", info.Attributes["model_path"])
	}
	if info.Attributes["total_slots"] != 2 {
		t.Errorf("expected total_slots attribute 2, got %v", info.Attributes["total_slots"])
	}
}

func TestLlamaServerRequiresBaseURL(t *testing.T) {
	if _, err := LlamaServerGetModelIds(http.DefaultClient, &ProviderConfig{}); err == nil {
		t.Fatal("expected missing base URL error")
	}
	if _, err := LlamaServerGetModelInfo(http.DefaultClient, &ProviderConfig{}, "model"); err == nil {
		t.Fatal("expected missing base URL error")
	}
}

func TestLlamaServerModelLifecycleIsUnsupported(t *testing.T) {
	p := &ProviderConfig{BaseURL: "http://localhost:8080"}

	if err := LlamaServerLoadModel(http.DefaultClient, p, "model"); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("expected unsupported load error, got %v", err)
	}
	if err := LlamaServerUnloadModel(http.DefaultClient, p, "model"); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("expected unsupported unload error, got %v", err)
	}
}

func TestLlamaServerPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" || r.Method != http.MethodGet {
			t.Errorf("request = %s %s, want GET /health", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("authorization = %q", got)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	if err := LlamaServerPing(server.Client(), &ProviderConfig{BaseURL: server.URL, APIKey: "secret"}); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestLlamaServerPingRejectsUnavailableStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	if err := LlamaServerPing(server.Client(), &ProviderConfig{BaseURL: server.URL}); err == nil {
		t.Fatal("expected unavailable health response to fail")
	}
}
