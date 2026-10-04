package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLmStudioGetModelIds(t *testing.T) {
	// Create a mock HTTP server simulating the LM Studio /v1/models endpoint
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			t.Errorf("Expected URL path to end with '/models', got '%s'", r.URL.Path)
		}
		if r.Method != "GET" {
			t.Errorf("Expected method 'GET', got '%s'", r.Method)
		}

		mockResponse := lmStudioModelsResponse{}
		mockResponse.Data = append(mockResponse.Data, struct {
			Id string `json:"id"`
		}{Id: "google/gemma-4-12b"})
		mockResponse.Data = append(mockResponse.Data, struct {
			Id string `json:"id"`
		}{Id: "qwen/qwen3.5-9b"})

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mockResponse)
	}))
	defer mockServer.Close()

	// Test case
	p := &ProviderConfig{BaseURL: mockServer.URL}
	client := mockServer.Client()

	models, err := LmStudioGetModelIds(client, p)

	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if len(models) != 2 {
		t.Fatalf("Expected 2 models, got %d", len(models))
	}

	if models[0] != "google/gemma-4-12b" || models[1] != "qwen/qwen3.5-9b" {
		t.Errorf("Unexpected model names returned: %v", models)
	}
}

func TestLmStudioGetModelInfo_Native(t *testing.T) {
	// Create a mock HTTP server simulating the LM Studio native /api/v1/models endpoint
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/v1/models") {
			// Serve the native rich config
			mockResponse := lmStudioApiModelsResponse{}
			mockResponse.Models = append(mockResponse.Models, struct {
				Key              string `json:"key"`
				MaxContextLength int    `json:"max_context_length"`
				Publisher        string `json:"publisher"`
				Architecture     string `json:"architecture"`
			}{
				Key:              "qwen/qwen3.5-9b",
				MaxContextLength: 262144,
				Publisher:        "qwen",
				Architecture:     "qwen35",
			})
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(mockResponse)
		} else {
			http.NotFound(w, r)
		}
	}))
	defer mockServer.Close()

	p := &ProviderConfig{BaseURL: mockServer.URL} // Mocks an arbitrary base
	client := mockServer.Client()

	info, err := LmStudioGetModelInfo(client, p, "qwen/qwen3.5-9b")

	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if info == nil {
		t.Fatalf("Expected valid info return, got nil")
	}

	if info.Id != "qwen/qwen3.5-9b" {
		t.Errorf("Expected model Id 'qwen/qwen3.5-9b', got '%s'", info.Id)
	}

	if info.ContextSize != 262144 {
		t.Errorf("Expected ContextSize 262144, got %d", info.ContextSize)
	}

	if val, ok := info.Attributes["publisher"]; !ok || val != "qwen" {
		t.Errorf("Expected attribute publisher = 'qwen', got %v", val)
	}
}

func TestLmStudioGetModelInfo_Fallback(t *testing.T) {
	// Let's explicitly test the fallback handler trigger if native boundary is unmapped
	// Create a mock HTTP server simulating standard OpenAI fallback
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models/qwen/qwen3.5-9b") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"qwen/qwen3.5-9b","owned_by":"organization_owner"}`)
		} else if strings.HasSuffix(r.URL.Path, "/api/v1/models") {
			// Explicitly block the richer native URL with a generic error code so Fallback triggers naturally
			w.WriteHeader(http.StatusNotFound)
		} else {
			http.NotFound(w, r)
		}
	}))
	defer mockServer.Close()

	p := &ProviderConfig{BaseURL: mockServer.URL}
	client := mockServer.Client()

	info, err := LmStudioGetModelInfo(client, p, "qwen/qwen3.5-9b")

	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if info == nil {
		t.Fatalf("Expected valid info return, got nil")
	}

	// Because we blocked /api/v1/models with StatusNotFound, the ContextSize should gracefully collapse back to 0 natively
	if info.ContextSize != 0 {
		t.Errorf("Expected ContextSize heavily bound 0 via OpenAI Fallback, got %d", info.ContextSize)
	}

	if val, ok := info.Attributes["owned_by"]; !ok || val != "organization_owner" {
		t.Errorf("Expected attribute owned_by = 'organization_owner', got %v", val)
	}
}

func TestLmStudioPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Method != http.MethodGet {
			t.Errorf("request = %s %s, want GET /v1/models", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("authorization = %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	if err := LmStudioPing(server.Client(), &ProviderConfig{BaseURL: server.URL + "/v1", APIKey: "secret"}); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestLmStudioPingRejectsUnavailableStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	if err := LmStudioPing(server.Client(), &ProviderConfig{BaseURL: server.URL}); err == nil {
		t.Fatal("expected unavailable health response to fail")
	}
}
