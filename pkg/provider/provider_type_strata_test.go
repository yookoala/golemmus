package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestStrataPing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" || r.Method != http.MethodGet {
			t.Errorf("request = %s %s, want GET /health", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q, want 'Bearer test-key'", got)
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"status":"ok","service":"strata","model":"qwen3.8-flash-next-q2_0","max_context":32768,"loaded":true}`)
	}))
	defer server.Close()

	// Test with BaseURL ending in /v1 to ensure root normalization works
	cfg := &ProviderConfig{
		BaseURL: server.URL + "/v1",
		APIKey:  "test-key",
	}
	if err := StrataPing(server.Client(), cfg); err != nil {
		t.Fatalf("expected no error on ping, got %v", err)
	}
}

func TestStrataPingRejectsUnavailableStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	cfg := &ProviderConfig{BaseURL: server.URL}
	if err := StrataPing(server.Client(), cfg); err == nil {
		t.Fatal("expected error on service unavailable ping")
	}
}

func TestStrataGetModelIds(t *testing.T) {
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
		fmt.Fprint(w, `{"object":"list","data":[{"id":"qwen3.8-flash-next-q2_0"},{"id":"local-model"}]}`)
	}))
	defer mockServer.Close()

	models, err := StrataGetModelIds(mockServer.Client(), &ProviderConfig{
		BaseURL: mockServer.URL + "/v1/",
		APIKey:  "secret",
	})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	want := []string{"qwen3.8-flash-next-q2_0", "local-model"}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("expected models %v, got %v", want, models)
	}
}

func TestStrataGetModelIdsFallbackToHealth(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"object":"list","data":[]}`)
		case "/health":
			fmt.Fprint(w, `{"status":"ok","model":"fallback-model","max_context":32768,"loaded":false}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer mockServer.Close()

	models, err := StrataGetModelIds(mockServer.Client(), &ProviderConfig{
		BaseURL: mockServer.URL,
	})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	want := []string{"fallback-model"}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("expected models %v, got %v", want, models)
	}
}

func TestStrataGetModelInfoStatus(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			t.Errorf("expected URL path '/v1/status', got %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"service":"strata",
			"model":"qwen3.8-flash-next-q2_0",
			"loaded":true,
			"auto_load":true,
			"engine":"0.1.32",
			"uptime_s":450,
			"cache_max_tokens":32768,
			"context":{"native":32768,"max_positions":32768},
			"machine":{
				"gpu":{"name":"RTX 4070","used_mib":9500,"total_mib":12288}
			},
			"activity":{"requests":12,"in_flight":0}
		}`)
	}))
	defer mockServer.Close()

	info, err := StrataGetModelInfo(mockServer.Client(), &ProviderConfig{
		BaseURL: mockServer.URL + "/v1",
	}, "qwen3.8-flash-next-q2_0")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if info.Id != "qwen3.8-flash-next-q2_0" {
		t.Errorf("expected ID 'qwen3.8-flash-next-q2_0', got %q", info.Id)
	}
	if info.ContextSize != 32768 {
		t.Errorf("expected context size 32768, got %d", info.ContextSize)
	}
	if info.Attributes["loaded"] != true {
		t.Errorf("expected loaded attribute true, got %v", info.Attributes["loaded"])
	}
	if info.Attributes["engine"] != "0.1.32" {
		t.Errorf("expected engine attribute '0.1.32', got %v", info.Attributes["engine"])
	}
	if info.Attributes["machine"] == nil {
		t.Error("expected machine attribute to be populated")
	}
}

func TestStrataGetModelInfoPropsFallback(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/status" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/props" {
			fmt.Fprint(w, `{
				"default_generation_settings":{"n_ctx":16384,"model":"props-model"},
				"model_path":"models/qwen.gguf",
				"total_slots":1,
				"build_info":"Strata 0.1.32"
			}`)
			return
		}
		t.Errorf("unexpected path: %s", r.URL.Path)
	}))
	defer mockServer.Close()

	info, err := StrataGetModelInfo(mockServer.Client(), &ProviderConfig{
		BaseURL: mockServer.URL,
	}, "props-model")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if info.Id != "props-model" {
		t.Errorf("expected ID 'props-model', got %q", info.Id)
	}
	if info.ContextSize != 16384 {
		t.Errorf("expected context size 16384, got %d", info.ContextSize)
	}
	if info.Attributes["build_info"] != "Strata 0.1.32" {
		t.Errorf("expected build_info attribute, got %v", info.Attributes["build_info"])
	}
}

func TestStrataLoadModel(t *testing.T) {
	var receivedBody map[string]interface{}
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/load" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s, want POST /v1/load", r.Method, r.URL.Path)
		}
		if ctype := r.Header.Get("Content-Type"); ctype != "application/json" {
			t.Errorf("content-type = %q, want 'application/json'", ctype)
		}
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"loaded"}`)
	}))
	defer mockServer.Close()

	cfg := &ProviderConfig{BaseURL: mockServer.URL}
	if err := StrataLoadModel(mockServer.Client(), cfg, "qwen3.8-flash-next-q2_0"); err != nil {
		t.Fatalf("expected no error on load, got %v", err)
	}
	if receivedBody["model"] != "qwen3.8-flash-next-q2_0" {
		t.Errorf("expected model payload 'qwen3.8-flash-next-q2_0', got %v", receivedBody["model"])
	}
}

func TestStrataLoadModelBusyConflict(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":{"message":"a request is running or queued"}}`)
	}))
	defer mockServer.Close()

	cfg := &ProviderConfig{BaseURL: mockServer.URL}
	err := StrataLoadModel(mockServer.Client(), cfg, "test-model")
	if err == nil {
		t.Fatal("expected error on 409 conflict")
	}
	if !strings.Contains(err.Error(), "busy") {
		t.Errorf("expected error message to mention 'busy', got %q", err.Error())
	}
}

func TestStrataUnloadModel(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/unload" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s, want POST /v1/unload", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"unloaded"}`)
	}))
	defer mockServer.Close()

	cfg := &ProviderConfig{BaseURL: mockServer.URL}
	if err := StrataUnloadModel(mockServer.Client(), cfg, "qwen3.8-flash-next-q2_0"); err != nil {
		t.Fatalf("expected no error on unload, got %v", err)
	}
}

func TestStrataRequiresBaseURL(t *testing.T) {
	p := &ProviderConfig{}
	if err := StrataPing(http.DefaultClient, p); err == nil {
		t.Fatal("expected error for missing base URL on ping")
	}
	if _, err := StrataGetModelIds(http.DefaultClient, p); err == nil {
		t.Fatal("expected error for missing base URL on get model ids")
	}
	if _, err := StrataGetModelInfo(http.DefaultClient, p, "model"); err == nil {
		t.Fatal("expected error for missing base URL on get model info")
	}
	if err := StrataLoadModel(http.DefaultClient, p, "model"); err == nil {
		t.Fatal("expected error for missing base URL on load model")
	}
	if err := StrataUnloadModel(http.DefaultClient, p, "model"); err == nil {
		t.Fatal("expected error for missing base URL on unload model")
	}
}
