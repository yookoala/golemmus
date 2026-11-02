package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

func TestProvidersSanitizesAndRewritesURLs(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "openai",
		Providers: map[string]provider.ProviderConfig{
			"openai": {Type: "openai", BaseURL: "https://upstream.example/custom/v1/", APIKey: "upstream-secret"},
			"ollama": {Type: "ollama", BaseURL: "http://upstream.example:11434", APIKey: "ollama-secret"},
		},
	}
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://proxy.example:8090/providers", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("response = %d, %q", response.Code, response.Header().Get("Content-Type"))
	}
	var got struct {
		DefaultProvider string                             `json:"default_provider"`
		Providers       map[string]provider.ProviderConfig `json:"providers"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.DefaultProvider != "openai" || got.Providers["openai"].BaseURL != "http://proxy.example:8090/providers/openai/v1" || got.Providers["ollama"].BaseURL != "http://proxy.example:8090/providers/ollama" {
		t.Fatalf("providers response = %+v", got)
	}
	if got.Providers["openai"].APIKey != "" || got.Providers["ollama"].APIKey != "" || strings.Contains(response.Body.String(), "upstream-secret") || strings.Contains(response.Body.String(), "ollama-secret") {
		t.Fatalf("upstream credentials leaked: %s", response.Body.String())
	}
}

func TestNewHandlerValidatesProviderURLs(t *testing.T) {
	if _, err := NewHandler(nil); err == nil {
		t.Fatal("NewHandler(nil) succeeded")
	}
	for _, baseURL := range []string{"", "/relative", "ftp://example.com", "http:///missing-host"} {
		if _, err := NewHandler(&config.Config{Providers: map[string]provider.ProviderConfig{"broken": {BaseURL: baseURL}}}); err == nil {
			t.Errorf("NewHandler accepted base URL %q", baseURL)
		}
	}
}

func TestProxyAuthFetchConfigAndUpstreamAuthorization(t *testing.T) {
	var receivedAuth string
	var receivedRequest string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		receivedRequest = r.URL.Path + "?" + r.URL.RawQuery
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	handler, err := NewHandler(&config.Config{
		APIKey:          "proxy-secret",
		DefaultProvider: "secured",
		Providers: map[string]provider.ProviderConfig{
			"secured": {Type: "openai", BaseURL: upstream.URL + "/v1", APIKey: "upstream-secret"},
			"public":  {Type: "ollama", BaseURL: upstream.URL},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	for _, token := range []string{"", "wrong-token"} {
		request, _ := http.NewRequest(http.MethodGet, server.URL+"/providers", nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized || string(body) != `{"error":"unauthorized"}` {
			t.Fatalf("unauthorized response = %d %q", response.StatusCode, body)
		}
	}

	fetched, err := FetchConfig(context.Background(), nil, server.URL+"/", "proxy-secret")
	if err != nil {
		t.Fatalf("fetch proxy config: %v", err)
	}
	if fetched.DefaultProvider != "secured" || fetched.Providers["secured"].APIKey != "proxy-secret" || fetched.Providers["public"].APIKey != "proxy-secret" || fetched.Providers["public"].Name != "public" {
		t.Fatalf("fetched config did not apply proxy credentials: %+v", fetched)
	}
	backup, err := fetched.BackupPolicy()
	if err != nil || backup.Interval.String() != "24h0m0s" || backup.Keep != 7 {
		t.Fatalf("fetched backup defaults = %+v, %v", backup, err)
	}
	session, err := fetched.SessionPolicy()
	if err != nil || session.Retention.String() != "720h0m0s" {
		t.Fatalf("fetched session defaults = %+v, %v", session, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", fetched), "upstream-secret") {
		t.Fatal("upstream key was returned by discovery")
	}
	if err := proxyGet(server.URL+"/providers/secured/v1/test?search=one", "Bearer proxy-secret"); err != nil {
		t.Fatal(err)
	}
	if receivedAuth != "Bearer upstream-secret" || receivedRequest != "/v1/test?search=one" {
		t.Fatalf("secured upstream request = %q %q", receivedRequest, receivedAuth)
	}
	if err := proxyGet(server.URL+"/providers/public/test", "Bearer proxy-secret"); err != nil {
		t.Fatal(err)
	}
	if receivedAuth != "" {
		t.Fatalf("proxy Authorization leaked to upstream with no upstream key: %q", receivedAuth)
	}
}

func TestFetchConfigReportsNonOKStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer server.Close()
	if _, err := FetchConfig(context.Background(), server.Client(), server.URL, ""); err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
		t.Fatalf("FetchConfig error = %v, want HTTP status", err)
	}
}

func proxyGet(url, authorization string) error {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", authorization)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("GET %s returned %d", url, response.StatusCode)
	}
	return nil
}

func TestProviderOperationsAndOpenAIStreamingThroughProxy(t *testing.T) {
	var upstreamRequests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests = append(upstreamRequests, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/api/version", "/health", "/api/v1/models/load", "/api/v1/models/unload":
			w.WriteHeader(http.StatusOK)
		case "/api/generate", "/v1/load", "/v1/unload":
			fmt.Fprint(w, `{}`)
		case "/api/tags":
			fmt.Fprint(w, `{"models":[{"name":"ollama-model"}]}`)
		case "/api/show":
			fmt.Fprint(w, `{"details":{"family":"llama"},"model_info":{"llama.context_length":16384}}`)
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"strata-model"}]}`)
		case "/v1/status":
			fmt.Fprint(w, `{"model":"strata-model","context":{"native":4096}}`)
		case "/props":
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":8192,"model":"llama-model"},"model_path":"/models/llama.gguf","total_slots":2}`)
		case "/api/v1/models":
			fmt.Fprint(w, `{"models":[{"key":"lm-model","max_context_length":8192,"publisher":"test","architecture":"transformer"}]}`)
		case "/chat/completions", "/v1/chat/completions":
			if r.Header.Get("Accept") == "text/event-stream" || strings.Contains(r.Header.Get("Content-Type"), "application/json") {
				var input map[string]any
				_ = json.NewDecoder(r.Body).Decode(&input)
				if input["stream"] == true {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"streamed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				}
			}
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"complete"},"finish_reason":"stop"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	handler, err := NewHandler(&config.Config{
		APIKey: "proxy-secret",
		Providers: map[string]provider.ProviderConfig{
			"ollama":       {Type: "ollama", BaseURL: upstream.URL},
			"strata":       {Type: "strata", BaseURL: upstream.URL + "/v1"},
			"lmstudio":     {Type: "lmstudio", BaseURL: upstream.URL + "/v1"},
			"llama-server": {Type: "llama-server", BaseURL: upstream.URL},
			"openai":       {Type: "openai", BaseURL: upstream.URL + "/v1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	cfg, err := FetchConfig(context.Background(), server.Client(), server.URL, "proxy-secret")
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	for _, test := range []struct {
		name string
		call func(*provider.ProviderConfig) error
	}{
		{"ollama ping", func(p *provider.ProviderConfig) error { return provider.OllamaPing(client, p) }},
		{"ollama model ids", func(p *provider.ProviderConfig) error {
			ids, err := provider.OllamaGetModelIds(client, p)
			if err == nil && (len(ids) != 1 || ids[0] != "ollama-model") {
				return fmt.Errorf("models = %v", ids)
			}
			return err
		}},
		{"ollama model info", func(p *provider.ProviderConfig) error {
			info, err := provider.OllamaGetModelInfo(client, p, "ollama-model")
			if err == nil && info.ContextSize != 16384 {
				return fmt.Errorf("info = %+v", info)
			}
			return err
		}},
		{"ollama load", func(p *provider.ProviderConfig) error { return provider.OllamaLoadModel(client, p, "ollama-model") }},
		{"ollama unload", func(p *provider.ProviderConfig) error { return provider.OllamaUnloadModel(client, p, "ollama-model") }},
		{"strata ping", func(p *provider.ProviderConfig) error { return provider.StrataPing(client, p) }},
		{"strata model ids", func(p *provider.ProviderConfig) error {
			ids, err := provider.StrataGetModelIds(client, p)
			if err == nil && (len(ids) != 1 || ids[0] != "strata-model") {
				return fmt.Errorf("models = %v", ids)
			}
			return err
		}},
		{"strata model info", func(p *provider.ProviderConfig) error {
			_, err := provider.StrataGetModelInfo(client, p, "strata-model")
			return err
		}},
		{"strata load", func(p *provider.ProviderConfig) error { return provider.StrataLoadModel(client, p, "strata-model") }},
		{"strata unload", func(p *provider.ProviderConfig) error { return provider.StrataUnloadModel(client, p, "strata-model") }},
		{"lmstudio ping", func(p *provider.ProviderConfig) error { return provider.LmStudioPing(client, p) }},
		{"lmstudio model ids", func(p *provider.ProviderConfig) error {
			ids, err := provider.LmStudioGetModelIds(client, p)
			if err == nil && (len(ids) != 1 || ids[0] != "strata-model") {
				return fmt.Errorf("models = %v", ids)
			}
			return err
		}},
		{"lmstudio model info", func(p *provider.ProviderConfig) error {
			_, err := provider.LmStudioGetModelInfo(client, p, "lm-model")
			return err
		}},
		{"lmstudio load", func(p *provider.ProviderConfig) error { return provider.LmStudioLoadModel(client, p, "lm-model") }},
		{"lmstudio unload", func(p *provider.ProviderConfig) error { return provider.LmStudioUnloadModel(client, p, "lm-model") }},
		{"llama-server ping", func(p *provider.ProviderConfig) error { return provider.LlamaServerPing(client, p) }},
		{"llama-server model ids", func(p *provider.ProviderConfig) error {
			ids, err := provider.LlamaServerGetModelIds(client, p)
			if err == nil && (len(ids) != 1 || ids[0] != "strata-model") {
				return fmt.Errorf("models = %v", ids)
			}
			return err
		}},
		{"llama-server model info", func(p *provider.ProviderConfig) error {
			info, err := provider.LlamaServerGetModelInfo(client, p, "llama-model")
			if err == nil && info.ContextSize != 8192 {
				return fmt.Errorf("info = %+v", info)
			}
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := cfg.Providers[strings.Split(test.name, " ")[0]]
			if err := test.call(&p); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, providerKey := range []string{"openai", "ollama"} {
		prov := cfg.Providers[providerKey]
		llm := provider.NewCustomOpenAILLM(prov.APIKey, prov.BaseURL, "test-model")
		var streamed string
		if _, err := llm.GenerateContent(context.Background(), nil, llms.WithStreamingFunc(func(_ context.Context, chunk []byte) error { streamed += string(chunk); return nil })); err != nil {
			t.Fatalf("%s streaming completion: %v", providerKey, err)
		}
		if streamed != "streamed" {
			t.Fatalf("%s streamed content = %q", providerKey, streamed)
		}
		response, err := llm.GenerateContent(context.Background(), nil)
		if err != nil || len(response.Choices) != 1 || response.Choices[0].Content != "complete" {
			t.Fatalf("%s non-streaming completion = %+v, %v", providerKey, response, err)
		}
	}
	if len(upstreamRequests) < 21 {
		t.Fatalf("only %d upstream requests were received: %v", len(upstreamRequests), upstreamRequests)
	}
}
