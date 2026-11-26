package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/auth"
)

// CopilotDeviceFlowClientID is the legacy GitHub OAuth App client id used for
// the device flow. GitHub App client ids mint ghu_ tokens that the Copilot
// session token exchange rejects, so this id is fixed.
const CopilotDeviceFlowClientID = "Iv1.b507a08c87ecfe98"

// CopilotDeviceFlowGrantType is the OAuth grant used to poll for the device
// flow token.
const CopilotDeviceFlowGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// GitHub device flow poll error codes. GitHub returns "expired_token" while
// RFC 8628 names the same state "expired"; both are accepted.
const (
	CopilotDevicePending      = "authorization_pending"
	CopilotDeviceSlowDown     = "slow_down"
	CopilotDeviceExpired      = "expired_token"
	CopilotDeviceAccessDenied = "access_denied"
)

// CopilotDeviceCode is GitHub's response from the device flow authorization
// endpoint.
type CopilotDeviceCode struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// CopilotDeviceToken is the result of one device flow poll against GitHub's
// token endpoint. Poll-state errors (CopilotDevicePending, CopilotDeviceSlowDown,
// CopilotDeviceExpired, CopilotDeviceAccessDenied) are returned as results
// with a nil error so callers can react without Go error plumbing; only
// transport or decode failures return an error.
type CopilotDeviceToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

// Copilot endpoint bases and the auth.yaml path are package variables so tests
// can point them at httptest fakes.
var (
	copilotGitHubBaseURL = "https://github.com"
	copilotAPIBaseURL    = "https://api.github.com"
	copilotAuthPath      string
)

// copilotTokenExpiryMargin is how close to expiry counts as "near" for both
// GitHub OAuth token refresh and Copilot session token re-exchange.
const copilotTokenExpiryMargin = 10 * time.Minute

// The Copilot API answers 400 unless requests identify an editor client.
// These mirror the values VS Code sends.
const (
	copilotEditorVersion = "vscode/1.87.2"
	copilotIntegrationID = "vscode-chat"
)

// copilotEditorHeaders returns the editor identification headers every Copilot
// API request must carry.
func copilotEditorHeaders() map[string]string {
	return map[string]string{
		"Editor-Version":         copilotEditorVersion,
		"Copilot-Integration-Id": copilotIntegrationID,
	}
}

// copilotUserAgent is required by GitHub API endpoints.
const copilotUserAgent = "golemmus"

// copilotSession is an exchanged Copilot session token. It is cached in memory
// per GitHub token and never persisted to disk.
type copilotSession struct {
	token     string
	apiURL    string
	expiresAt time.Time
}

// copilotProviderType implements ProviderType and InferenceResolver for GitHub
// Copilot's OpenAI-compatible API. Inference credentials come from a session
// token exchanged against a GitHub token, so static ProviderConfig credentials
// are not used.
type copilotProviderType struct {
	c        *http.Client
	mu       sync.Mutex
	sessions map[string]*copilotSession
}

func (t *copilotProviderType) GetId() string {
	return "copilot"
}

// githubToken resolves the GitHub token by priority: the "copilot" entry in
// auth.yaml, then COPILOT_GITHUB_TOKEN, GH_TOKEN, GITHUB_TOKEN.
func (t *copilotProviderType) githubToken() (string, error) {
	path := copilotAuthPath
	if path == "" {
		path = auth.DefaultPath()
	}
	store, err := auth.Load(path)
	if err != nil {
		return "", err
	}
	if entry, ok := store["copilot"]; ok && entry.Kind == auth.KindGitHubOAuth && entry.AccessToken != "" {
		if !entry.ExpiresAt.IsZero() && time.Now().Add(copilotTokenExpiryMargin).After(entry.ExpiresAt) {
			return t.refreshGitHubToken(path, store, entry)
		}
		return entry.AccessToken, nil
	}
	for _, name := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if token := os.Getenv(name); token != "" {
			return token, nil
		}
	}
	return "", fmt.Errorf("no GitHub token for copilot provider; run `golemmus connect` or set COPILOT_GITHUB_TOKEN")
}

// refreshGitHubToken exchanges a stored refresh token for a fresh GitHub OAuth
// token and persists the updated entry back to auth.yaml.
func (t *copilotProviderType) refreshGitHubToken(path string, store auth.Store, entry auth.Entry) (string, error) {
	if entry.RefreshToken == "" {
		return "", fmt.Errorf("copilot GitHub token has expired; run `golemmus connect` to sign in again")
	}
	form := url.Values{
		"client_id":     {CopilotDeviceFlowClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {entry.RefreshToken},
	}
	req, err := http.NewRequest(http.MethodPost, copilotGitHubBaseURL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to create copilot token refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", copilotUserAgent)

	resp, err := t.c.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to refresh copilot GitHub token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("copilot GitHub token refresh returned status %d; run `golemmus connect` to sign in again", resp.StatusCode)
	}

	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("failed to decode copilot token refresh response: %w", err)
	}
	if payload.AccessToken == "" {
		return "", fmt.Errorf("copilot token refresh returned no access token; run `golemmus connect` to sign in again")
	}

	entry.AccessToken = payload.AccessToken
	if payload.RefreshToken != "" {
		entry.RefreshToken = payload.RefreshToken
	}
	entry.ExpiresAt = time.Now().UTC().Add(time.Duration(payload.ExpiresIn) * time.Second)
	store["copilot"] = entry
	if err := auth.Save(path, store); err != nil {
		return "", fmt.Errorf("failed to persist refreshed copilot credentials: %w", err)
	}
	return entry.AccessToken, nil
}

// postGitHubForm posts a form-encoded request to a GitHub endpoint and returns
// the raw response body regardless of status code; GitHub device flow error
// responses are JSON bodies on 4xx statuses.
func (t *copilotProviderType) postGitHubForm(endpoint string, form url.Values) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", copilotUserAgent)
	resp, err := t.c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub request failed: %w", err)
	}
	defer resp.Body.Close()
	// Cap the body: GitHub error pages can return large HTML bodies.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read GitHub response: %w", err)
	}
	return body, nil
}

// githubErrorMessage extracts GitHub's error message field from a JSON body.
func githubErrorMessage(body []byte) string {
	var payload struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)
	if payload.Message != "" {
		return payload.Message
	}
	return payload.Error
}

// RequestDeviceCode starts a GitHub OAuth device flow with the fixed legacy
// client id and read:user scope, returning the user code and verification URL
// to display.
func (t *copilotProviderType) RequestDeviceCode() (*CopilotDeviceCode, error) {
	form := url.Values{
		"client_id": {CopilotDeviceFlowClientID},
		"scope":     {"read:user"},
	}
	body, err := t.postGitHubForm(copilotGitHubBaseURL+"/login/device/code", form)
	if err != nil {
		return nil, err
	}
	code := &CopilotDeviceCode{}
	if err := json.Unmarshal(body, code); err != nil {
		return nil, fmt.Errorf("failed to decode GitHub device code response: %w", err)
	}
	if code.DeviceCode == "" {
		message := githubErrorMessage(body)
		if message != "" {
			return nil, fmt.Errorf("GitHub device flow request failed: %s", message)
		}
		return nil, fmt.Errorf("GitHub device flow request returned no device code")
	}
	return code, nil
}

// ExchangeDeviceToken polls GitHub's device flow token endpoint once. Poll
// states are returned via CopilotDeviceToken.Error; a non-empty AccessToken
// with an empty Error means the user authorized the sign-in.
func (t *copilotProviderType) ExchangeDeviceToken(deviceCode string) (*CopilotDeviceToken, error) {
	form := url.Values{
		"client_id":   {CopilotDeviceFlowClientID},
		"grant_type":  {CopilotDeviceFlowGrantType},
		"device_code": {deviceCode},
	}
	body, err := t.postGitHubForm(copilotGitHubBaseURL+"/login/oauth/access_token", form)
	if err != nil {
		return nil, err
	}
	token := &CopilotDeviceToken{}
	if err := json.Unmarshal(body, token); err != nil {
		return nil, fmt.Errorf("failed to decode GitHub device token response: %w", err)
	}
	if token.AccessToken == "" && token.Error == "" {
		message := githubErrorMessage(body)
		if message != "" {
			return nil, fmt.Errorf("GitHub device token exchange failed: %s", message)
		}
		return nil, fmt.Errorf("GitHub device token exchange returned an incomplete response")
	}
	return token, nil
}

// FetchGitHubUser returns the GitHub login associated with an OAuth token,
// proving the token works and providing the display name for auth.yaml.
func (t *copilotProviderType) FetchGitHubUser(accessToken string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, copilotAPIBaseURL+"/user", nil)
	if err != nil {
		return "", fmt.Errorf("failed to create GitHub user request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", copilotUserAgent)
	resp, err := t.c.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch GitHub account: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("GitHub user request returned status %d", resp.StatusCode)
	}
	var payload struct {
		Login string `json:"login"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("failed to decode GitHub user response: %w", err)
	}
	if payload.Login == "" {
		return "", fmt.Errorf("GitHub user response contained no login")
	}
	return payload.Login, nil
}

// ResolveInference exchanges (or reuses) a Copilot session token and returns it
// with the inference base URL. The exchange response's api_url handles
// individual vs business/enterprise routing; a configured base_url overrides it.
func (t *copilotProviderType) ResolveInference(p *ProviderConfig) (string, string, map[string]string, error) {
	session, err := t.session(p)
	if err != nil {
		return "", "", nil, err
	}
	baseURL := session.apiURL
	if p != nil && p.BaseURL != "" {
		baseURL = p.BaseURL
	}
	return session.token, baseURL, copilotEditorHeaders(), nil
}

// session returns a cached Copilot session token for the current GitHub token,
// re-exchanging when the cached token is within copilotTokenExpiryMargin of expiry.
func (t *copilotProviderType) session(p *ProviderConfig) (*copilotSession, error) {
	githubToken, err := t.githubToken()
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if cached, ok := t.sessions[githubToken]; ok && time.Until(cached.expiresAt) > copilotTokenExpiryMargin {
		return cached, nil
	}

	req, err := http.NewRequest(http.MethodGet, copilotAPIBaseURL+"/copilot_internal/v2/token", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create copilot session token request: %w", err)
	}
	req.Header.Set("Authorization", "token "+githubToken)
	req.Header.Set("User-Agent", copilotUserAgent)

	resp, err := t.c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange copilot session token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		var errResp struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		if errResp.Message != "" {
			return nil, fmt.Errorf("copilot session token exchange failed (%d): %s", resp.StatusCode, errResp.Message)
		}
		return nil, fmt.Errorf("copilot session token exchange failed with status %d", resp.StatusCode)
	}

	var payload struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
		APIURL    string `json:"api_url"`
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("failed to decode copilot session token response: %w", err)
	}
	// GitHub serves two exchange shapes: a flat api_url and a newer endpoints
	// map whose api entry selects the inference host (e.g. individual plans).
	apiURL := payload.APIURL
	if apiURL == "" {
		apiURL = payload.Endpoints.API
	}
	if payload.Token == "" || apiURL == "" {
		return nil, fmt.Errorf("copilot session token exchange returned an incomplete response")
	}

	session := &copilotSession{
		token:     payload.Token,
		apiURL:    strings.TrimRight(apiURL, "/"),
		expiresAt: time.Unix(payload.ExpiresAt, 0),
	}
	if t.sessions == nil {
		t.sessions = make(map[string]*copilotSession)
	}
	t.sessions[githubToken] = session
	return session, nil
}

// fetchModels fetches the Copilot model catalog with a valid session token.
func (t *copilotProviderType) fetchModels(p *ProviderConfig) ([]map[string]interface{}, error) {
	session, err := t.session(p)
	if err != nil {
		return nil, err
	}
	baseURL := session.apiURL
	if p != nil && p.BaseURL != "" {
		baseURL = trimProviderV1BaseURL(p.BaseURL)
	}

	req, err := http.NewRequest(http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create copilot models request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+session.token)
	req.Header.Set("User-Agent", copilotUserAgent)
	for k, v := range copilotEditorHeaders() {
		req.Header.Set(k, v)
	}

	resp, err := t.c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch copilot models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if message := githubErrorMessage(body); message != "" {
			return nil, fmt.Errorf("copilot models request returned status %d: %s", resp.StatusCode, message)
		}
		return nil, fmt.Errorf("copilot models request returned status %d", resp.StatusCode)
	}

	var response struct {
		Data []map[string]interface{} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, fmt.Errorf("failed to decode copilot models response: %w", err)
	}
	return response.Data, nil
}

// Ping verifies the provider by exchanging a session token and querying the
// model catalog; a 200 response proves the GitHub token is valid and the
// Copilot subscription is active.
func (t *copilotProviderType) Ping(p *ProviderConfig) error {
	_, err := t.fetchModels(p)
	return err
}

// GetModelIds returns the Copilot models that are enabled in the model picker.
func (t *copilotProviderType) GetModelIds(p *ProviderConfig) ([]string, error) {
	data, err := t.fetchModels(p)
	if err != nil {
		return nil, err
	}
	models := make([]string, 0, len(data))
	for _, entry := range data {
		enabled, _ := entry["model_picker_enabled"].(bool)
		id, _ := entry["id"].(string)
		if enabled && id != "" {
			models = append(models, id)
		}
	}
	return models, nil
}

// GetModelInfo returns the catalog entry for one Copilot model.
func (t *copilotProviderType) GetModelInfo(p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	data, err := t.fetchModels(p)
	if err != nil {
		return nil, err
	}
	for _, entry := range data {
		if id, _ := entry["id"].(string); id == model {
			return &ProviderModelInfo{
				Id:          model,
				ContextSize: copilotContextSize(entry),
				Attributes:  entry,
			}, nil
		}
	}
	return nil, fmt.Errorf("copilot model %q was not found", model)
}

// copilotContextSize reads the token limit from a Copilot model catalog entry
// where present (limits.max_total_tokens, then max_prompt_tokens).
func copilotContextSize(entry map[string]interface{}) int {
	limits, _ := entry["limits"].(map[string]interface{})
	if limits == nil {
		return 0
	}
	for _, key := range []string{"max_total_tokens", "max_prompt_tokens"} {
		if value, ok := limits[key].(float64); ok && value > 0 {
			return int(value)
		}
	}
	return 0
}

// Copilot hosts models server-side, so load and unload are no-ops.
func (t *copilotProviderType) LoadModel(p *ProviderConfig, model string) error {
	return nil
}

func (t *copilotProviderType) UnloadModel(p *ProviderConfig, model string) error {
	return nil
}
