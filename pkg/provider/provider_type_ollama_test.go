package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOllamaGetModelIds(t *testing.T) {
	// Create a mock HTTP server simulating the Ollama /api/tags endpoint
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Errorf("Expected URL path '/api/tags', got '%s'", r.URL.Path)
		}
		if r.Method != "GET" {
			t.Errorf("Expected method 'GET', got '%s'", r.Method)
		}

		mockResponse := ollamaTagsResponse{}
		mockResponse.Models = append(mockResponse.Models, struct {
			Name string `json:"name"`
		}{Name: "llama3:latest"})
		mockResponse.Models = append(mockResponse.Models, struct {
			Name string `json:"name"`
		}{Name: "qwen2:7b"})

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mockResponse)
	}))
	defer mockServer.Close()

	p := &ProviderConfig{BaseURL: mockServer.URL}
	client := mockServer.Client()

	models, err := OllamaGetModelIds(client, p)

	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if len(models) != 2 {
		t.Fatalf("Expected 2 models, got %d", len(models))
	}

	if models[0] != "llama3:latest" || models[1] != "qwen2:7b" {
		t.Errorf("Unexpected model names returned: %v", models)
	}
}

func TestOllamaGetModelInfo(t *testing.T) {
	// Create a mock HTTP server simulating the Ollama /api/show endpoint
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/show" {
			t.Errorf("Expected URL path '/api/show', got '%s'", r.URL.Path)
		}
		if r.Method != "POST" {
			t.Errorf("Expected method 'POST', got '%s'", r.Method)
		}

		mockResponse := ollamaShowResponse{
			Details: map[string]interface{}{
				"format": "gguf",
				"family": "llama",
			},
			ModelInfo: map[string]interface{}{
				"llama.context_length": float64(131072),
			},
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mockResponse)
	}))
	defer mockServer.Close()

	p := &ProviderConfig{BaseURL: mockServer.URL}
	client := mockServer.Client()

	info, err := OllamaGetModelInfo(client, p, "llama3:latest")
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if info == nil {
		t.Fatalf("Expected valid info return, got nil")
	}

	if info.Id != "llama3:latest" {
		t.Errorf("Expected model Id 'llama3:latest', got '%s'", info.Id)
	}

	if info.ContextSize != 131072 {
		t.Errorf("Expected ContextSize 131072, got %d", info.ContextSize)
	}

	if val, ok := info.Attributes["format"]; !ok || val != "gguf" {
		t.Errorf("Expected attribute format = 'gguf', got %v", val)
	}
}

func TestOllamaPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" || r.Method != http.MethodGet {
			t.Errorf("request = %s %s, want GET /api/version", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("authorization = %q", got)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	if err := OllamaPing(server.Client(), &ProviderConfig{BaseURL: server.URL, APIKey: "secret"}); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestOllamaPingRejectsUnavailableStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	if err := OllamaPing(server.Client(), &ProviderConfig{BaseURL: server.URL}); err == nil {
		t.Fatal("expected unavailable health response to fail")
	}
}
