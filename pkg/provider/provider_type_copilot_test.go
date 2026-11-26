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

	exchangeHits      int
	refreshHits       int
	lastExchangeAuth  string      // last exchange Authorization header
	lastModelsAuth    string      // last models Authorization header
	lastModelsHeaders http.Header // last models request headers
	lastRefresh       url.Values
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
			fixture.lastModelsHeaders = r.Header.Clone()
			// Real Copilot answers 400 when the editor headers are missing.
			if fixture.modelsState == http.StatusOK && (r.Header.Get("Editor-Version") == "" || r.Header.Get("Copilot-Integration-Id") == "") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"message":"Editor-Version is required"}`)
				return
			}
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

func newDeviceFlowCopilotType(fixture *deviceFlowFixture) *copilotProviderType {
	return &copilotProviderType{c: fixture.server.Client()}
}

func TestCopilotGitHubTokenPriority(t *testing.T) {
	copilotTestEnv(t)
	fixture := newCopilotFixture(t)
	authPath := filepath.Join(t.TempDir(), "auth.yaml")
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, authPath)

	resolveToken := func() string {
		apiKey, baseURL, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"})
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
	if _, _, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"}); err == nil {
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
		if _, _, _, err := near.ResolveInference(&ProviderConfig{Type: "copilot"}); err != nil {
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
		if _, _, _, err := fresh.ResolveInference(&ProviderConfig{Type: "copilot"}); err != nil {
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

	if _, _, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"}); err != nil {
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

	_, _, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"})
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
	if got := fixture.lastModelsHeaders.Get("Editor-Version"); got != copilotEditorVersion {
		t.Errorf("models Editor-Version = %q, want %q", got, copilotEditorVersion)
	}
	if got := fixture.lastModelsHeaders.Get("Copilot-Integration-Id"); got != copilotIntegrationID {
		t.Errorf("models Copilot-Integration-Id = %q, want %q", got, copilotIntegrationID)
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
	apiKey, baseURL, _, err := newTestCopilotType(fixture).ResolveInference(cfg)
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

// deviceFlowFixture fakes the GitHub device flow endpoints: device code
// request, token polling, and the user endpoint.
type deviceFlowFixture struct {
	server         *httptest.Server
	lastDeviceForm url.Values
	tokenForms     []url.Values
	tokenBodies    []string
	tokenStatuses  []int
	tokenIndex     int
	userAuth       string
	userBody       string
	userStatus     int
}

func newDeviceFlowFixture(t *testing.T) *deviceFlowFixture {
	fixture := &deviceFlowFixture{
		userBody:   `{"login":"octocat"}`,
		userStatus: http.StatusOK,
	}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/device/code":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse device code form: %v", err)
			}
			fixture.lastDeviceForm = r.PostForm
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"device_code":"device-abc","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`)
		case "/login/oauth/access_token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse device token form: %v", err)
			}
			fixture.tokenForms = append(fixture.tokenForms, r.PostForm)
			index := fixture.tokenIndex
			if index >= len(fixture.tokenBodies) {
				index = len(fixture.tokenBodies) - 1
			}
			fixture.tokenIndex++
			w.Header().Set("Content-Type", "application/json")
			status := http.StatusOK
			if index < len(fixture.tokenStatuses) {
				status = fixture.tokenStatuses[index]
			}
			w.WriteHeader(status)
			fmt.Fprint(w, fixture.tokenBodies[index])
		case "/user":
			fixture.userAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fixture.userStatus)
			fmt.Fprint(w, fixture.userBody)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func TestCopilotRequestDeviceCode(t *testing.T) {
	fixture := newDeviceFlowFixture(t)
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))

	code, err := newDeviceFlowCopilotType(fixture).RequestDeviceCode()
	if err != nil {
		t.Fatalf("RequestDeviceCode: %v", err)
	}
	if code.DeviceCode != "device-abc" || code.UserCode != "ABCD-1234" || code.VerificationURI != "https://github.com/login/device" {
		t.Errorf("device code response = %+v", code)
	}
	if code.ExpiresIn != 900 || code.Interval != 5 {
		t.Errorf("expires_in/interval = %d/%d, want 900/5", code.ExpiresIn, code.Interval)
	}
	if got := fixture.lastDeviceForm.Get("client_id"); got != CopilotDeviceFlowClientID {
		t.Errorf("client_id = %q, want %q", got, CopilotDeviceFlowClientID)
	}
	if got := fixture.lastDeviceForm.Get("scope"); got != "read:user" {
		t.Errorf("scope = %q, want read:user", got)
	}
}

func TestCopilotRequestDeviceCodeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}))
	t.Cleanup(server.Close)
	copilotTestOverrides(t, server.URL, server.URL, filepath.Join(t.TempDir(), "auth.yaml"))

	if _, err := newTestCopilotType(&copilotFixture{server: server}).RequestDeviceCode(); err == nil || !strings.Contains(err.Error(), "Not Found") {
		t.Fatalf("RequestDeviceCode error = %v, want the GitHub message", err)
	}
}

func TestCopilotExchangeDeviceTokenPollStates(t *testing.T) {
	fixture := newDeviceFlowFixture(t)
	fixture.tokenBodies = []string{
		`{"error":"authorization_pending"}`,
		`{"error":"slow_down"}`,
		`{"error":"expired_token"}`,
		`{"error":"access_denied"}`,
		`{"access_token":"gho_newtoken","refresh_token":"ghr_refresh","expires_in":28800,"token_type":"bearer"}`,
	}
	fixture.tokenStatuses = []int{http.StatusBadRequest, http.StatusBadRequest, http.StatusBadRequest, http.StatusUnauthorized, http.StatusOK}
	copilotTestOverrides(t, fixture.server.URL, fixture.server.URL, filepath.Join(t.TempDir(), "auth.yaml"))

	providerType := newDeviceFlowCopilotType(fixture)
	for _, want := range []string{CopilotDevicePending, CopilotDeviceSlowDown, CopilotDeviceExpired, CopilotDeviceAccessDenied} {
		token, err := providerType.ExchangeDeviceToken("device-abc")
		if err != nil {
			t.Fatalf("ExchangeDeviceToken(%s): %v", want, err)
		}
		if token.Error != want {
			t.Errorf("poll error = %q, want %q", token.Error, want)
		}
		if token.AccessToken != "" {
			t.Errorf("poll %q returned access token %q, want none", want, token.AccessToken)
		}
	}
	token, err := providerType.ExchangeDeviceToken("device-abc")
	if err != nil {
		t.Fatalf("ExchangeDeviceToken success: %v", err)
	}
	if token.Error != "" || token.AccessToken != "gho_newtoken" || token.RefreshToken != "ghr_refresh" || token.ExpiresIn != 28800 {
		t.Errorf("success result = %+v", token)
	}

	for _, form := range fixture.tokenForms {
		if got := form.Get("grant_type"); got != CopilotDeviceFlowGrantType {
			t.Errorf("grant_type = %q, want %q", got, CopilotDeviceFlowGrantType)
		}
		if got := form.Get("device_code"); got != "device-abc" {
			t.Errorf("device_code = %q, want device-abc", got)
		}
		if got := form.Get("client_id"); got != CopilotDeviceFlowClientID {
			t.Errorf("client_id = %q, want %q", got, CopilotDeviceFlowClientID)
		}
	}
	if len(fixture.tokenForms) != 5 {
		t.Errorf("token poll forms = %d, want 5", len(fixture.tokenForms))
	}
}

func TestCopilotExchangeDeviceTokenDecodeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message":"Server Error"}`)
	}))
	t.Cleanup(server.Close)
	copilotTestOverrides(t, server.URL, server.URL, filepath.Join(t.TempDir(), "auth.yaml"))

	if _, err := newTestCopilotType(&copilotFixture{server: server}).ExchangeDeviceToken("device-abc"); err == nil || !strings.Contains(err.Error(), "Server Error") {
		t.Fatalf("ExchangeDeviceToken error = %v, want the GitHub message", err)
	}
}

func TestCopilotFetchGitHubUser(t *testing.T) {
	// /user is a REST API endpoint; github.com itself serves an HTML profile
	// page there, which must not be used as the user endpoint.
	var apiAuth string
	apiStatus := http.StatusOK
	apiBody := `{"login":"octocat"}`
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Errorf("unexpected api request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		apiAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(apiStatus)
		fmt.Fprint(w, apiBody)
	}))
	t.Cleanup(apiServer.Close)
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<!DOCTYPE html><html><body>profile</body></html>")
	}))
	t.Cleanup(githubServer.Close)
	copilotTestOverrides(t, apiServer.URL, githubServer.URL, filepath.Join(t.TempDir(), "auth.yaml"))
	copilot := &copilotProviderType{c: apiServer.Client()}

	login, err := copilot.FetchGitHubUser("gho_token")
	if err != nil {
		t.Fatalf("FetchGitHubUser: %v", err)
	}
	if login != "octocat" {
		t.Errorf("login = %q, want octocat", login)
	}
	if apiAuth != "Bearer gho_token" {
		t.Errorf("Authorization = %q, want Bearer gho_token", apiAuth)
	}

	apiStatus = http.StatusUnauthorized
	apiBody = `{"message":"Bad credentials"}`
	if _, err := copilot.FetchGitHubUser("bad"); err == nil {
		t.Error("expected error for a rejected user request")
	}
}

func TestCopilotSessionExchangeEndpointsAPIURLShape(t *testing.T) {
	copilotTestEnv(t)
	t.Setenv("GH_TOKEN", "ghu_testtoken")
	exchangeBody := `{"token":"session-endpoints-token","expires_at":%d,"individual":true,"endpoints":{"api":"https://api.individual.githubcopilot.com","proxy":"https://proxy.individual.githubcopilot.com"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/copilot_internal/v2/token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, exchangeBody, time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(server.Close)
	copilotTestOverrides(t, server.URL, server.URL, filepath.Join(t.TempDir(), "auth.yaml"))

	fixture := &copilotFixture{server: server}
	apiKey, baseURL, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"})
	if err != nil {
		t.Fatalf("ResolveInference with endpoints shape: %v", err)
	}
	if apiKey != "session-endpoints-token" || baseURL != "https://api.individual.githubcopilot.com" {
		t.Errorf("resolve = (%q, %q), want the session token and the endpoints api URL", apiKey, baseURL)
	}
}

func TestCopilotSessionExchangeMissingAPIURL(t *testing.T) {
	copilotTestEnv(t)
	t.Setenv("GH_TOKEN", "ghu_testtoken")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"token":"session-token","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(server.Close)
	copilotTestOverrides(t, server.URL, server.URL, filepath.Join(t.TempDir(), "auth.yaml"))

	fixture := &copilotFixture{server: server}
	if _, _, _, err := newTestCopilotType(fixture).ResolveInference(&ProviderConfig{Type: "copilot"}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("err = %v, want an incomplete-response error", err)
	}
}
