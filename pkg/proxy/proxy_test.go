package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
			"openai": {Type: "openai", BaseURL: "https://upstream.example/custom/v1/", APIKey: "upstream-secret", Extra: map[string]interface{}{"api_key": "upstream-secret"}},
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
	if got.DefaultProvider != "openai" || got.Providers["openai"].BaseURL != "http://proxy.example:8090/providers/openai/v1" || got.Providers["ollama"].BaseURL != "http://proxy.example:8090/providers/ollama/v1" {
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
	for _, key := range []string{"", ".", "..", " \t"} {
		if _, err := NewHandler(&config.Config{Providers: map[string]provider.ProviderConfig{key: {BaseURL: "http://example.com"}}}); err == nil {
			t.Errorf("NewHandler accepted provider key %q", key)
		}
	}
	for _, baseURL := range []string{"", "/relative", "ftp://example.com", "http:///missing-host"} {
		if _, err := NewHandler(&config.Config{Providers: map[string]provider.ProviderConfig{"broken": {BaseURL: baseURL}}}); err == nil {
			t.Errorf("NewHandler accepted base URL %q", baseURL)
		}
	}
}

func TestNewHandlerRejectsCopilotProviders(t *testing.T) {
	_, err := NewHandler(&config.Config{
		DefaultProvider: "copilot",
		Providers: map[string]provider.ProviderConfig{
			"copilot": {Type: "copilot", BaseURL: "https://api.githubcopilot.com"},
			"local":   {Type: "ollama", BaseURL: "http://localhost:11434"},
		},
	})
	if err == nil {
		t.Fatal("NewHandler accepted a copilot provider")
	}
	if !strings.Contains(err.Error(), "copilot") || !strings.Contains(err.Error(), "proxyable") {
		t.Errorf("error = %q, want an explicit copilot proxy rejection", err)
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
	request.Header.Set("Connection", "Authorization")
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
	var firstChunkAck chan struct{}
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
		case "/v1/models/strata-model":
			fmt.Fprint(w, `{"id":"strata-model","owned_by":"openai"}`)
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
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"stream\"}}]}\n\n")
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					select {
					case <-firstChunkAck:
					case <-r.Context().Done():
						return
					}
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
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
		{"openai ping", func(p *provider.ProviderConfig) error { return provider.OpenAIPing(client, p) }},
		{"openai model ids", func(p *provider.ProviderConfig) error {
			ids, err := provider.OpenAIGetModelIds(client, p)
			if err == nil && (len(ids) != 1 || ids[0] != "strata-model") {
				return fmt.Errorf("models = %v", ids)
			}
			return err
		}},
		{"openai model info", func(p *provider.ProviderConfig) error {
			info, err := provider.OpenAIGetModelInfo(client, p, "strata-model")
			if err == nil && (info.Id != "strata-model" || info.Attributes["owned_by"] != "openai") {
				return fmt.Errorf("info = %+v", info)
			}
			return err
		}},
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
		firstChunkAck = make(chan struct{})
		acknowledged := false
		if _, err := llm.GenerateContent(context.Background(), nil, llms.WithStreamingFunc(func(_ context.Context, chunk []byte) error {
			streamed += string(chunk)
			if !acknowledged && streamed == "stream" {
				acknowledged = true
				close(firstChunkAck)
			}
			return nil
		})); err != nil {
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

func TestProviderRoutingWithV1KeysAndEscapedKeys(t *testing.T) {
	for _, basePath := range []string{"", "/v1"} {
		t.Run("strata upstream "+basePath, func(t *testing.T) {
			var requests []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/health":
					w.WriteHeader(http.StatusOK)
				case "/v1/models":
					fmt.Fprint(w, `{"data":[{"id":"strata-model"}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			cfg, server := discoverProvider(t, "v1", provider.ProviderConfig{Type: "strata", BaseURL: upstream.URL + basePath})
			defer server.Close()
			if got, want := cfg.Providers["v1"].BaseURL, "/providers/v1/v1"; !strings.HasSuffix(got, want) {
				t.Fatalf("discovered strata URL = %q, want %s suffix", got, want)
			}
			strata := cfg.Providers["v1"]
			if err := provider.StrataPing(server.Client(), &strata); err != nil {
				t.Fatalf("StrataPing: %v", err)
			}
			models, err := provider.StrataGetModelIds(server.Client(), &strata)
			if err != nil || len(models) != 1 || models[0] != "strata-model" {
				t.Fatalf("StrataGetModelIds = %v, %v", models, err)
			}
			if strings.Join(requests, ",") != "GET /health,GET /v1/models" {
				t.Fatalf("upstream requests = %v", requests)
			}
		})
	}

	for _, basePath := range []string{"", "/v1"} {
		t.Run("lmstudio key v1 upstream "+basePath, func(t *testing.T) {
			var requests []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/v1/models":
					fmt.Fprint(w, `{"data":[{"id":"lm-model"}]}`)
				case "/api/v1/models":
					fmt.Fprint(w, `{"models":[{"key":"lm-model","max_context_length":8192,"publisher":"test","architecture":"transformer"}]}`)
				case "/v1/models/fallback-model":
					fmt.Fprint(w, `{"id":"fallback-model","owned_by":"test"}`)
				case "/api/v1/models/load", "/api/v1/models/unload":
					w.WriteHeader(http.StatusOK)
				case "/v1/chat/completions":
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"complete"},"finish_reason":"stop"}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			cfg, server := discoverProvider(t, "v1", provider.ProviderConfig{Type: "lmstudio", BaseURL: upstream.URL + basePath})
			defer server.Close()
			if got := cfg.Providers["v1"].BaseURL; !strings.HasSuffix(got, "/providers/v1/v1") {
				t.Fatalf("discovered lmstudio URL = %q, want /providers/v1/v1 suffix", got)
			}
			lmstudio := cfg.Providers["v1"]
			if err := provider.LmStudioPing(server.Client(), &lmstudio); err != nil {
				t.Fatalf("LmStudioPing: %v", err)
			}
			models, err := provider.LmStudioGetModelIds(server.Client(), &lmstudio)
			if err != nil || len(models) != 1 || models[0] != "lm-model" {
				t.Fatalf("LmStudioGetModelIds = %v, %v", models, err)
			}
			info, err := provider.LmStudioGetModelInfo(server.Client(), &lmstudio, "lm-model")
			if err != nil || info.Id != "lm-model" || info.ContextSize != 8192 {
				t.Fatalf("LmStudioGetModelInfo = %+v, %v", info, err)
			}
			fallbackInfo, err := provider.LmStudioGetModelInfo(server.Client(), &lmstudio, "fallback-model")
			if err != nil || fallbackInfo.Id != "fallback-model" {
				t.Fatalf("LmStudioGetModelInfo fallback = %+v, %v", fallbackInfo, err)
			}
			if err := provider.LmStudioLoadModel(server.Client(), &lmstudio, "lm-model"); err != nil {
				t.Fatalf("LmStudioLoadModel: %v", err)
			}
			if err := provider.LmStudioUnloadModel(server.Client(), &lmstudio, "lm-model"); err != nil {
				t.Fatalf("LmStudioUnloadModel: %v", err)
			}
			llm := provider.NewCustomOpenAILLM(lmstudio.APIKey, lmstudio.BaseURL, "test-model")
			response, err := llm.GenerateContent(context.Background(), nil)
			if err != nil || response == nil || len(response.Choices) != 1 || response.Choices[0].Content != "complete" {
				t.Fatalf("CustomOpenAILLM response = %+v, %v", response, err)
			}
			wantRequests := []string{
				"GET /v1/models",
				"GET /v1/models",
				"GET /api/v1/models",
				"GET /api/v1/models",
				"GET /v1/models/fallback-model",
				"POST /api/v1/models/load",
				"POST /api/v1/models/unload",
				"POST /v1/chat/completions",
			}
			if strings.Join(requests, ",") != strings.Join(wantRequests, ",") {
				t.Fatalf("upstream requests = %v, want %v", requests, wantRequests)
			}
		})
	}

	t.Run("escaped provider key and path", func(t *testing.T) {
		var escapedPaths []string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			escapedPaths = append(escapedPaths, r.URL.EscapedPath())
			switch r.URL.Path {
			case "/health":
				w.WriteHeader(http.StatusOK)
			case "/v1/models":
				fmt.Fprint(w, `{"data":[{"id":"strata-model"}]}`)
			case "/v1/chat/completions":
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"complete"},"finish_reason":"stop"}]}`)
			case "/v1/models/model/with-slash":
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		cfg, server := discoverProvider(t, "team/strata", provider.ProviderConfig{Type: "strata", BaseURL: upstream.URL + "/v1"})
		defer server.Close()
		prov := cfg.Providers["team/strata"]
		if !strings.HasSuffix(prov.BaseURL, "/providers/team%2Fstrata/v1") {
			t.Fatalf("discovered escaped provider URL = %q", prov.BaseURL)
		}
		if err := provider.StrataPing(server.Client(), &prov); err != nil {
			t.Fatalf("StrataPing: %v", err)
		}
		models, err := provider.StrataGetModelIds(server.Client(), &prov)
		if err != nil || len(models) != 1 || models[0] != "strata-model" {
			t.Fatalf("StrataGetModelIds = %v, %v", models, err)
		}
		llm := provider.NewCustomOpenAILLM(prov.APIKey, prov.BaseURL, "test-model")
		response, err := llm.GenerateContent(context.Background(), nil)
		if err != nil || len(response.Choices) != 1 || response.Choices[0].Content != "complete" {
			t.Fatalf("CustomOpenAILLM response = %+v, %v", response, err)
		}
		request, err := http.NewRequest(http.MethodGet, prov.BaseURL+"/models/model%2Fwith-slash", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("escaped path status = %d", resp.StatusCode)
		}
		if strings.Join(escapedPaths, ",") != "/health,/v1/models,/v1/chat/completions,/v1/models/model%2Fwith-slash" {
			t.Fatalf("upstream escaped paths = %v", escapedPaths)
		}
	})

	for _, providerType := range []string{"openai", "strata", "lmstudio", "ollama", "llama-server"} {
		for _, key := range []string{"v1", "team/v1"} {
			for _, basePath := range []string{"", "/v1"} {
				t.Run(providerType+" key "+key+" upstream "+basePath, func(t *testing.T) {
					var requests []string
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requests = append(requests, r.Method+" "+r.URL.Path)
						if providerType == "ollama" {
							switch r.URL.Path {
							case "/api/tags":
								fmt.Fprint(w, `{"models":[{"name":"ollama-model"}]}`)
							case "/api/show":
								fmt.Fprint(w, `{"details":{},"model_info":{}}`)
							case "/v1/chat/completions":
								fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"complete"},"finish_reason":"stop"}]}`)
							default:
								w.WriteHeader(http.StatusOK)
							}
							return
						}

						switch r.URL.Path {
						case "/v1/models":
							fmt.Fprint(w, `{"data":[{"id":"llama-model"}]}`)
						case "/v1/models/llama-model":
							fmt.Fprint(w, `{"id":"llama-model","owned_by":"openai"}`)
						case "/v1/status":
							fmt.Fprint(w, `{"model":"llama-model","context":{"native":8192}}`)
						case "/api/v1/models":
							fmt.Fprint(w, `{"models":[{"key":"llama-model","max_context_length":8192,"publisher":"test","architecture":"transformer"}]}`)
						case "/props":
							fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":8192},"model_path":"llama-model.gguf","total_slots":1}`)
						case "/v1/chat/completions":
							fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"complete"},"finish_reason":"stop"}]}`)
						default:
							w.WriteHeader(http.StatusOK)
						}
					}))
					defer upstream.Close()

					cfg, server := discoverProvider(t, key, provider.ProviderConfig{Type: providerType, BaseURL: upstream.URL + basePath})
					defer server.Close()
					prov := cfg.Providers[key]
					wantBaseURLSuffix := "/providers/" + url.PathEscape(key) + "/v1"
					if !strings.HasSuffix(prov.BaseURL, wantBaseURLSuffix) {
						t.Fatalf("discovered %s URL = %q, want %s suffix", providerType, prov.BaseURL, wantBaseURLSuffix)
					}

					var wantRequests []string
					switch providerType {
					case "openai":
						if err := provider.OpenAIPing(server.Client(), &prov); err != nil {
							t.Errorf("OpenAIPing: %v", err)
						}
						models, err := provider.OpenAIGetModelIds(server.Client(), &prov)
						if err != nil || len(models) != 1 || models[0] != "llama-model" {
							t.Errorf("OpenAIGetModelIds = %v, %v", models, err)
						}
						if info, err := provider.OpenAIGetModelInfo(server.Client(), &prov, "llama-model"); err != nil || info == nil || info.Id != "llama-model" {
							t.Errorf("OpenAIGetModelInfo = %+v, %v", info, err)
						}
						wantRequests = []string{"GET /v1/models", "GET /v1/models", "GET /v1/models/llama-model", "POST /v1/chat/completions"}
					case "strata":
						if err := provider.StrataPing(server.Client(), &prov); err != nil {
							t.Errorf("StrataPing: %v", err)
						}
						models, err := provider.StrataGetModelIds(server.Client(), &prov)
						if err != nil || len(models) != 1 || models[0] != "llama-model" {
							t.Errorf("StrataGetModelIds = %v, %v", models, err)
						}
						if info, err := provider.StrataGetModelInfo(server.Client(), &prov, "llama-model"); err != nil || info == nil || info.ContextSize != 8192 {
							t.Errorf("StrataGetModelInfo = %+v, %v", info, err)
						}
						wantRequests = []string{"GET /health", "GET /v1/models", "GET /v1/status", "POST /v1/chat/completions"}
					case "lmstudio":
						if err := provider.LmStudioPing(server.Client(), &prov); err != nil {
							t.Errorf("LmStudioPing: %v", err)
						}
						models, err := provider.LmStudioGetModelIds(server.Client(), &prov)
						if err != nil || len(models) != 1 || models[0] != "llama-model" {
							t.Errorf("LmStudioGetModelIds = %v, %v", models, err)
						}
						if info, err := provider.LmStudioGetModelInfo(server.Client(), &prov, "llama-model"); err != nil || info == nil || info.ContextSize != 8192 {
							t.Errorf("LmStudioGetModelInfo = %+v, %v", info, err)
						}
						if err := provider.LmStudioLoadModel(server.Client(), &prov, "llama-model"); err != nil {
							t.Errorf("LmStudioLoadModel: %v", err)
						}
						if err := provider.LmStudioUnloadModel(server.Client(), &prov, "llama-model"); err != nil {
							t.Errorf("LmStudioUnloadModel: %v", err)
						}
						wantRequests = []string{"GET /v1/models", "GET /v1/models", "GET /api/v1/models", "POST /api/v1/models/load", "POST /api/v1/models/unload", "POST /v1/chat/completions"}
					case "ollama":
						if err := provider.OllamaPing(server.Client(), &prov); err != nil {
							t.Errorf("OllamaPing: %v", err)
						}
						models, err := provider.OllamaGetModelIds(server.Client(), &prov)
						if err != nil || len(models) != 1 || models[0] != "ollama-model" {
							t.Errorf("OllamaGetModelIds = %v, %v", models, err)
						}
						if info, err := provider.OllamaGetModelInfo(server.Client(), &prov, "ollama-model"); err != nil || info == nil || info.Id != "ollama-model" {
							t.Errorf("OllamaGetModelInfo = %+v, %v", info, err)
						}
						if err := provider.OllamaLoadModel(server.Client(), &prov, "ollama-model"); err != nil {
							t.Errorf("OllamaLoadModel: %v", err)
						}
						if err := provider.OllamaUnloadModel(server.Client(), &prov, "ollama-model"); err != nil {
							t.Errorf("OllamaUnloadModel: %v", err)
						}
						wantRequests = []string{"GET /api/version", "GET /api/tags", "POST /api/show", "POST /api/generate", "POST /api/generate", "POST /v1/chat/completions"}
					default:
						if err := provider.LlamaServerPing(server.Client(), &prov); err != nil {
							t.Errorf("LlamaServerPing: %v", err)
						}
						models, err := provider.LlamaServerGetModelIds(server.Client(), &prov)
						if err != nil || len(models) != 1 || models[0] != "llama-model" {
							t.Errorf("LlamaServerGetModelIds = %v, %v", models, err)
						}
						if info, err := provider.LlamaServerGetModelInfo(server.Client(), &prov, "llama-model"); err != nil || info == nil || info.ContextSize != 8192 {
							t.Errorf("LlamaServerGetModelInfo = %+v, %v", info, err)
						}
						wantRequests = []string{"GET /health", "GET /v1/models", "GET /props", "POST /v1/chat/completions"}
					}

					llm := provider.NewCustomOpenAILLM(prov.APIKey, prov.BaseURL, "test-model")
					response, err := llm.GenerateContent(context.Background(), nil)
					if err != nil || response == nil || len(response.Choices) != 1 || response.Choices[0].Content != "complete" {
						t.Errorf("CustomOpenAILLM response = %+v, %v", response, err)
					}
					if strings.Join(requests, ",") != strings.Join(wantRequests, ",") {
						t.Errorf("upstream requests = %v, want %v", requests, wantRequests)
					}
				})
			}
		}
	}
}

func discoverProvider(t *testing.T, key string, providerConfig provider.ProviderConfig) (*config.Config, *httptest.Server) {
	t.Helper()
	handler, err := NewHandler(&config.Config{
		DefaultProvider: key,
		Providers:       map[string]provider.ProviderConfig{key: providerConfig},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	cfg, err := FetchConfig(context.Background(), server.Client(), server.URL, "")
	if err != nil {
		server.Close()
		t.Fatalf("FetchConfig: %v", err)
	}
	return cfg, server
}

func TestProxyForwardsLlamaServerPropsQueryParams(t *testing.T) {
	modelID := "org/model:q4 k"
	var gotModel, gotAutoload string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			http.NotFound(w, r)
			return
		}
		gotModel = r.URL.Query().Get("model")
		gotAutoload = r.URL.Query().Get("autoload")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"role":"model","default_generation_settings":{"n_ctx":524288},"model_path":"/models/m.gguf","total_slots":1}`)
	}))
	defer upstream.Close()

	cfg, proxyServer := discoverProvider(t, "llama", provider.ProviderConfig{
		Type:    "llama-server",
		BaseURL: upstream.URL,
	})
	defer proxyServer.Close()

	pCfg := cfg.Providers["llama"]
	info, err := provider.LlamaServerGetModelInfo(proxyServer.Client(), &pCfg, modelID)
	if err != nil {
		t.Fatalf("LlamaServerGetModelInfo via proxy: %v", err)
	}
	if gotModel != modelID || gotAutoload != "false" {
		t.Fatalf("proxied /props query = model:%q autoload:%q, want %q / false", gotModel, gotAutoload, modelID)
	}
	if info.ContextSize != 524288 {
		t.Fatalf("ContextSize = %d, want 524288", info.ContextSize)
	}
}
