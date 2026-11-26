package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/auth"
)

// copilotTestEnv clears GitHub token env vars so token resolution is deterministic.
func copilotTestEnv(t *testing.T) {
	t.Setenv("COPILOT_GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
}

// copilotTestOverrides points the copilot endpoint bases and auth.yaml path at
// test fixtures, restoring the package defaults afterwards.
func copilotTestOverrides(t *testing.T, apiBase, githubBase, authPath string) {
	oldAPI, oldGitHub, oldPath := copilotAPIBaseURL, copilotGitHubBaseURL, copilotAuthPath
	copilotAPIBaseURL, copilotGitHubBaseURL, copilotAuthPath = apiBase, githubBase, authPath
	t.Cleanup(func() {
		copilotAPIBaseURL, copilotGitHubBaseURL, copilotAuthPath = oldAPI, oldGitHub, oldPath
	})
}

// copilotFixture is one httptest server faking the GitHub token exchange, the
// OAuth token refresh, and the Copilot models catalog endpoints.
type copilotFixture struct {
	server      *httptest.Server
	expiresAt   int64 // session token expiry (unix seconds) returned by the exchange
	modelsBody  string
	modelsState int

	exchangeHits     int
	refreshHits      int
	lastExchangeAuth string // last exchange Authorization header
	lastModelsAuth   string // last models Authorization header
	lastRefresh      url.Values
}

func newCopilotFixture(t *testing.T) *copilotFixture {
	fixture := &copilotFixture{
		expiresAt:   time.Now().Add(time.Hour).Unix(),
		modelsBody:  `{"data":[{"id":"gpt-4.1","model_picker_enabled":true,"vendor":"GitHub","limits":{"max_total_tokens":32768}},{"id":"internal-model","model_picker_enabled":false,"vendor":"GitHub"}]}`,
		modelsState: http.StatusOK,
	}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			fixture.exchangeHits++
			fixture.lastExchangeAuth = r.Header.Get("Authorization")
			if r.Header.Get("User-Agent") == "" {
				t.Errorf("session token exchange request missing User-Agent")
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"token":"session-token-%d","expires_at":%d,"api_url":%q,"billing_type":"individual","plan":"free"}`,
				fixture.exchangeHits, fixture.expiresAt, fixture.server.URL)
		case "/models":
			fixture.lastModelsAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fixture.modelsState)
			if fixture.modelsState == http.StatusOK {
				fmt.Fprint(w, fixture.modelsBody)
			}
		case "/login/oauth/access_token":
			fixture.refreshHits++
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse refresh form: %v", err)
			}
			fixture.lastRefresh = r.PostForm
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"refreshed-token","expires_in":3600,"refresh_token":"refreshed-refresh"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func newTestCopilotType(fixture *copilotFixture) *copilotProviderType {
	return &copilotProviderType{c: fixture.server.Client()}
}

func TestCopilotGitHubTokenPriority(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	authPath := filepath.Join(t.TempDir(), "auth.yaml")
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, authPath)

	resolveToken := func() string {
		apiKey, baseURL, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"})
		if err != nil {
			t.Fatalf("ResolveInference: %v", err)
		}
		if baseURL != fixture.server.URL {
			t.Errorf("base URL = %q, want exchange api_url %q", baseURL, fixture.server.URL)
		}
		return apiKey
	}

	// auth.yaml entry wins over env vars.
	store := auth.Store{"copilot": {
		Kind:         auth.KindGitHubOAuth,
		AccessToken:  "auth-yaml-token",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(24 * time.Hour).UTC(),
	}}
	if err := auth.Save(authPath, store); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COPILOT_GITHUB_TOKEN", "env-copilot")
	t.Setenv("GH_TOKEN", "env-gh")
	t.Setenv("GITHUB_TOKEN", "env-github")
	if token := resolveToken(); token != "session-token-1" || fixture.lastExchangeAuth != "token auth-yaml-token" {
		t.Errorf("auth.yaml priority: token = %q, exchange auth = %q", token, fixture.lastExchangeAuth)
	}

	// Without an auth.yaml entry, COPILOT_GITHUB_TOKEN wins, then GH_TOKEN, then GITHUB_TOKEN.
	if err := os.Remove(authPath); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		name  string
		token string
	}{{"COPILOT_GITHUB_TOKEN", "env-copilot"}, {"GH_TOKEN", "env-gh"}, {"GITHUB_TOKEN", "env-github"}} {
		if token := resolveToken(); token != fmt.Sprintf("session-token-%d", fixture.exchangeHits) || fixture.lastExchangeAuth != "token "+want.token {
			t.Errorf("%s fallback: token = %q, exchange auth = %q, want auth for %q", want.name, token, fixture.lastExchangeAuth, want.token)
		}
		t.Setenv(want.name, "")
	}

	// No stored and no env token: a clear error pointing at login setup.
	if _, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"}); err == nil {
		t.Fatal("expected error when no GitHub token is available")
	} else if !strings.Contains(err.Error(), "golemmus connect") {
		t.Errorf("error = %q, want a mention of `golemmus connect`", err)
	}
}

func TestCopilotSessionTokenCacheAndReexchange(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))
	t.Setenv("COPILOT_GITHUB_TOKEN", "env-token")

	// A session token that is already within the 10 minute margin is re-exchanged.
	fixture.expiresAt = time.Now().Add(5 * time.Minute).Unix()
	near := newTestCopilotType(fixture)
	for i := 1; i <= 2; i++ {
		if _, _, err := near.ResolveInference(&ProviderConfig{Type: "copilot"}); err != nil {
			t.Fatalf("ResolveInference %d: %v", i, err)
		}
	}
	if fixture.exchangeHits != 2 {
		t.Errorf("exchange hits = %d, want 2 for a near-expiry session token", fixture.exchangeHits)
	}

	// A fresh session token is cached across calls.
	fixture.expiresAt = time.Now().Add(2 * time.Hour).Unix()
	fresh := newTestCopilotType(fixture)
	for i := 1; i <= 2; i++ {
		if _, _, err := fresh.ResolveInference(&ProviderConfig{Type: "copilot"}); err != nil {
			t.Fatalf("ResolveInference %d: %v", i, err)
		}
	}
	if fixture.exchangeHits != 3 {
		t.Errorf("exchange hits = %d, want 3: one new exchange plus cache reuse", fixture.exchangeHits)
	}
}

func TestCopilotExpiredGitHubTokenRefresh(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	authPath := filepath.Join(t.TempDir(), "auth.yaml")
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, authPath)

	store := auth.Store{"copilot": {
		Kind:         auth.KindGitHubOAuth,
		AccessToken:  "stale-token",
		RefreshToken: "original-refresh",
		ExpiresAt:    time.Now().Add(-time.Hour).UTC(),
		Account:      "octocat",
	}}
	if err := auth.Save(authPath, store); err != nil {
		t.Fatal(err)
	}

	if _, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"}); err != nil {
		t.Fatalf("ResolveInference: %v", err)
	}
	if fixture.refreshHits != 1 {
		t.Fatalf("refresh hits = %d, want 1", fixture.refreshHits)
	}
	if got := fixture.lastRefresh.Get("grant_type"); got != "refresh_token" {
		t.Errorf("grant_type = %q, want refresh_token", got)
	}
	if got := fixture.lastRefresh.Get("refresh_token"); got != "original-refresh" {
		t.Errorf("refresh_token = %q, want original-refresh", got)
	}
	if got := fixture.lastRefresh.Get("client_id"); got != CopilotDeviceFlowClientID {
		t.Errorf("client_id = %q, want %q", got, CopilotDeviceFlowClientID)
	}
	if fixture.lastExchangeAuth != "token refreshed-token" {
		t.Errorf("exchange auth = %q, want the refreshed token", fixture.lastExchangeAuth)
	}

	reloaded, err := auth.Load(authPath)
	if err != nil {
		t.Fatal(err)
	}
	entry := reloaded["copilot"]
	if entry.AccessToken != "refreshed-token" || entry.RefreshToken != "refreshed-refresh" {
		t.Errorf("persisted entry = %+v, want the refreshed tokens", entry)
	}

	// The Copilot session token itself is never persisted.
	if data, err := os.ReadFile(authPath); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(data), "session-token-") {
		t.Errorf("auth.yaml contains a Copilot session token:\n%s", data)
	}
}

func TestCopilotExpiredGitHubTokenWithoutRefresh(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	authPath := filepath.Join(t.TempDir(), "auth.yaml")
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, authPath)

	store := auth.Store{"copilot": {
		Kind:        auth.KindGitHubOAuth,
		AccessToken: "stale-token",
		ExpiresAt:   time.Now().Add(-time.Hour).UTC(),
	}}
	if err := auth.Save(authPath, store); err != nil {
		t.Fatal(err)
	}

	_, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"})
	if err == nil {
		t.Fatal("expected error for an expired token without a refresh token")
	}
	if !strings.Contains(err.Error(), "golemmus connect") {
		t.Errorf("error = %q, want a mention of `golemmus connect`", err)
	}
	if fixture.refreshHits != 0 {
		t.Errorf("refresh hits = %d, want 0 without a refresh token", fixture.refreshHits)
	}
}

func TestCopilotGetModelIdsFiltersPickerDisabled(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))
	t.Setenv("COPILOT_GITHUB_TOKEN", "env-token")

	ids, err := newTestCopilotType(fixture).GetModelIds(&ProviderConfig{Type: "copilot"})
	if err != nil {
		t.Fatalf("GetModelIds: %v", err)
	}
	if want := []string{"gpt-4.1"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("model ids = %v, want %v", ids, want)
	}
	if fixture.lastExchangeAuth != "token env-token" {
		t.Errorf("exchange auth = %q, want token env-token", fixture.lastExchangeAuth)
	}
	if fixture.lastModelsAuth != "Bearer session-token-1" {
		t.Errorf("models auth = %q, want Bearer with the exchanged session token", fixture.lastModelsAuth)
	}
}

func TestCopilotGetModelInfo(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))
	t.Setenv("COPILOT_GITHUB_TOKEN", "env-token")

	info, err := newTestCopilotType(fixture).GetModelInfo(&ProviderConfig{Type: "copilot"}, "gpt-4.1")
	if err != nil {
		t.Fatalf("GetModelInfo: %v", err)
	}
	if info.Id != "gpt-4.1" {
		t.Errorf("id = %q, want gpt-4.1", info.Id)
	}
	if info.ContextSize != 32768 {
		t.Errorf("context size = %d, want 32768", info.ContextSize)
	}
	if info.Attributes["vendor"] != "GitHub" {
		t.Errorf("attributes = %+v, want the raw catalog entry", info.Attributes)
	}

	if _, err := newTestCopilotType(fixture).GetModelInfo(&ProviderConfig{Type: "copilot"}, "missing-model"); err == nil {
		t.Error("expected error for a model not in the catalog")
	}
}

func TestCopilotPing(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))
	t.Setenv("COPILOT_GITHUB_TOKEN", "env-token")

	if err := newTestCopilotType(fixture).Ping(&ProviderConfig{Type: "copilot"}); err != nil {
		t.Fatalf("expected healthy ping, got %v", err)
	}
	if fixture.exchangeHits != 1 {
		t.Errorf("exchange hits = %d, want 1 (ping exchanges first)", fixture.exchangeHits)
	}

	fixture.modelsState = http.StatusServiceUnavailable
	if err := newTestCopilotType(fixture).Ping(&ProviderConfig{Type: "copilot"}); err == nil {
		t.Error("expected error when the models catalog returns 503")
	}
}

func TestCopilotBaseURLOverride(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))
	t.Setenv("COPILOT_GITHUB_TOKEN", "env-token")

	// A configured base_url overrides the api_url from the exchange.
	cfg := &ProviderConfig{Type: "copilot", BaseURL: fixture.server.URL + "/v1"}
	apiKey, baseURL, err := newTestCopilotType(fixture).ResolveInference(cfg)
	if err != nil {
		t.Fatalf("ResolveInference: %v", err)
	}
	if baseURL != cfg.BaseURL {
		t.Errorf("base URL = %q, want the configured override %q", baseURL, cfg.BaseURL)
	}
	if apiKey != "session-token-1" {
		t.Errorf("api key = %q, want the exchanged session token", apiKey)
	}
	if err := newTestCopilotType(fixture).Ping(cfg); err != nil {
		t.Fatalf("ping with base URL override: %v", err)
	}
}

func TestCopilotLoadUnloadAreNoOps(t *testing.T) {
	providerType, ok := Index.Get("copilot")
	if !ok {
		t.Fatal("copilot provider is not registered")
	}
	if err := providerType.LoadModel(&ProviderConfig{Type: "copilot"}, "gpt-4.1"); err != nil {
		t.Errorf("LoadModel: %v", err)
	}
	if err := providerType.UnloadModel(&ProviderConfig{Type: "copilot"}, "gpt-4.1"); err != nil {
		t.Errorf("UnloadModel: %v", err)
	}
}
