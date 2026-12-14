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

func TestParseLlamaServerCtxSizeArg(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{name: "empty", args: nil, want: 0},
		{name: "long_space", args: []string{"--ctx-size", "1048576"}, want: 1048576},
		{name: "long_equals", args: []string{"--ctx-size=65536"}, want: 65536},
		{name: "short_space", args: []string{"-c", "32768"}, want: 32768},
		{name: "short_equals", args: []string{"-c=16384"}, want: 16384},
		{name: "last_wins", args: []string{"--ctx-size", "32768", "-c=131072", "--ctx-size=262144"}, want: 262144},
		{name: "zero_native_gguf", args: []string{"--ctx-size", "0"}, want: 0},
		{name: "zero_overrides_earlier", args: []string{"--ctx-size", "32768", "--ctx-size=0"}, want: 0},
		{name: "negative_ignored", args: []string{"--ctx-size", "65536", "-c", "-100"}, want: 65536},
		{name: "malformed_ignored", args: []string{"--ctx-size=abc", "-c", "notanint"}, want: 0},
		{name: "trailing_flag_no_value", args: []string{"--threads", "8", "--ctx-size"}, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLlamaServerCtxSizeArg(tc.args); got != tc.want {
				t.Fatalf("parseLlamaServerCtxSizeArg(%v) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestLlamaServerRouterModeLoadedWithURLEncodedModelID(t *testing.T) {
	modelID := "org/qwen3:32b q4_k"
	var gotModel, gotAutoload string
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/props" {
			t.Fatalf("unexpected path %q (should resolve in 1 round trip)", r.URL.Path)
		}
		gotModel = r.URL.Query().Get("model")
		gotAutoload = r.URL.Query().Get("autoload")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"role":"model","default_generation_settings":{"n_ctx":1048576},"model_path":"/models/qwen3.gguf","total_slots":4}`)
	}))
	defer server.Close()

	info, err := LlamaServerGetModelInfo(server.Client(), &ProviderConfig{BaseURL: server.URL}, modelID)
	if err != nil {
		t.Fatalf("LlamaServerGetModelInfo: %v", err)
	}
	if calls != 1 {
		t.Fatalf("HTTP calls = %d, want 1", calls)
	}
	if gotModel != modelID || gotAutoload != "false" {
		t.Fatalf("query params = model:%q autoload:%q, want %q / false", gotModel, gotAutoload, modelID)
	}
	if info.ContextSize != 1048576 {
		t.Fatalf("ContextSize = %d, want 1048576", info.ContextSize)
	}
}

func TestLlamaServerRouterModeUnloadedFallbackAndRouterRejection(t *testing.T) {
	t.Run("unloaded_uses_status_args", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				// Router rejects unloaded model when autoload=false.
				http.Error(w, `{"error":"model not loaded"}`, http.StatusServiceUnavailable)
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[{"id":"qwen-1m","status":{"value":"unloaded","args":["llama-server","--ctx-size","1048576","-ngl","99"]}}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		info, err := LlamaServerGetModelInfo(server.Client(), &ProviderConfig{BaseURL: server.URL}, "qwen-1m")
		if err != nil {
			t.Fatalf("LlamaServerGetModelInfo: %v", err)
		}
		if info.ContextSize != 1048576 {
			t.Fatalf("ContextSize = %d, want 1048576", info.ContextSize)
		}
		if info.Attributes["status"] != "unloaded" {
			t.Fatalf("status attr = %v, want unloaded", info.Attributes["status"])
		}
		if args, ok := info.Attributes["args"].([]string); !ok || len(args) == 0 {
			t.Fatalf("args attr = %v, want non-empty []string", info.Attributes["args"])
		}
	})

	t.Run("rejects_role_router_props_and_falls_back_to_v1_models", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				w.Header().Set("Content-Type", "application/json")
				// Router process returns its own role:"router" with bogus n_ctx 4096.
				fmt.Fprint(w, `{"role":"router","default_generation_settings":{"n_ctx":4096}}`)
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[{"id":"big-model","status":{"value":"unloaded","args":["--ctx-size=262144"]}}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		info, err := LlamaServerGetModelInfo(server.Client(), &ProviderConfig{BaseURL: server.URL}, "big-model")
		if err != nil {
			t.Fatalf("LlamaServerGetModelInfo: %v", err)
		}
		if info.ContextSize != 262144 {
			t.Fatalf("ContextSize = %d, want 262144 (must reject role:router n_ctx 4096)", info.ContextSize)
		}
	})

	t.Run("unloaded_native_gguf_ctx_size_0", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				http.Error(w, "not loaded", http.StatusBadRequest)
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[{"id":"native-model","status":{"value":"unloaded","args":["--ctx-size","0"]}}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		info, err := LlamaServerGetModelInfo(server.Client(), &ProviderConfig{BaseURL: server.URL}, "native-model")
		if err != nil {
			t.Fatalf("LlamaServerGetModelInfo: %v", err)
		}
		if info.ContextSize != 0 || info.Attributes["status"] != "unloaded" {
			t.Fatalf("info = %+v, want ContextSize=0 status=unloaded", info)
		}
	})
}
