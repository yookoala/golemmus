package connect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/auth"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

// clearGitHubTokenEnv keeps env-fallback detection deterministic.
func clearGitHubTokenEnv(t *testing.T) {
	t.Helper()
	for _, name := range copilotGitHubTokenEnvVars {
		t.Setenv(name, "")
	}
}

// fakeFlow is a scripted DeviceFlow: it serves canned device codes, poll
// results, and account names without touching the network.
type fakeFlow struct {
	code          *provider.CopilotDeviceCode
	codeErr       error
	tokens        []*provider.CopilotDeviceToken
	tokenErr      error
	user          string
	userErr       error
	tokenIndex    int
	exchangeCalls int
	exchangedWith string
	fetchedWith   string
}

func (f *fakeFlow) RequestDeviceCode() (*provider.CopilotDeviceCode, error) {
	return f.code, f.codeErr
}

func (f *fakeFlow) ExchangeDeviceToken(deviceCode string) (*provider.CopilotDeviceToken, error) {
	f.exchangeCalls++
	f.exchangedWith = deviceCode
	if f.tokenErr != nil {
		return nil, f.tokenErr
	}
	if f.tokenIndex >= len(f.tokens) {
		return nil, fmt.Errorf("fake flow ran out of token results")
	}
	token := f.tokens[f.tokenIndex]
	f.tokenIndex++
	return token, nil
}

func (f *fakeFlow) FetchGitHubUser(accessToken string) (string, error) {
	f.fetchedWith = accessToken
	return f.user, f.userErr
}

// fakeProviderType is a token-free validation double for the connect chain.
type fakeProviderType struct {
	apiKey       string
	baseURL      string
	resolveErr   error
	pingErr      error
	models       []string
	modelsErr    error
	resolveCalls int
	pingCalls    int
	modelCalls   int
}

func (f *fakeProviderType) GetId() string { return "copilot" }

func (f *fakeProviderType) ResolveInference(p *provider.ProviderConfig) (string, string, map[string]string, error) {
	f.resolveCalls++
	return f.apiKey, f.baseURL, nil, f.resolveErr
}

func (f *fakeProviderType) Ping(p *provider.ProviderConfig) error {
	f.pingCalls++
	return f.pingErr
}

func (f *fakeProviderType) GetModelIds(p *provider.ProviderConfig) ([]string, error) {
	f.modelCalls++
	return f.models, f.modelsErr
}

func (f *fakeProviderType) GetModelInfo(p *provider.ProviderConfig, model string) (*provider.ProviderModelInfo, error) {
	return &provider.ProviderModelInfo{Id: model}, nil
}

func (f *fakeProviderType) LoadModel(p *provider.ProviderConfig, model string) error   { return nil }
func (f *fakeProviderType) UnloadModel(p *provider.ProviderConfig, model string) error { return nil }

func testModel(t *testing.T, flow *fakeFlow, providerType *fakeProviderType) ConnectModel {
	t.Helper()
	clearGitHubTokenEnv(t)
	directory := t.TempDir()
	return NewModel(Options{
		Index:        provider.Index,
		Flow:         flow,
		ProviderType: providerType,
		AuthPath:     filepath.Join(directory, "auth.yaml"),
		ConfigPath:   filepath.Join(directory, "config.yaml"),
	})
}

// drive applies one message to the model and returns the resulting command.
func drive(t *testing.T, m *ConnectModel, msg tea.Msg) tea.Cmd {
	t.Helper()
	updated, cmd := m.Update(msg)
	next, ok := updated.(ConnectModel)
	if !ok {
		t.Fatalf("Update returned %T, want ConnectModel", updated)
	}
	*m = next
	return cmd
}

func pressKey(t *testing.T, m *ConnectModel, key tea.KeyType) tea.Cmd {
	t.Helper()
	return drive(t, m, tea.KeyMsg{Type: key})
}

func pressRune(t *testing.T, m *ConnectModel, r rune) tea.Cmd {
	t.Helper()
	return drive(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
}

func expectQuit(t *testing.T, cmd tea.Cmd, state string) {
	t.Helper()
	if cmd == nil {
		t.Fatalf("no command returned while quitting from %s", state)
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg from %s, got %T", state, cmd())
	}
}

// runDeviceRequest executes the device code request command and applies its
// result, the way the program loop would.
func runDeviceRequest(t *testing.T, m *ConnectModel, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("enter did not schedule a device code request")
	}
	drive(t, m, cmd())
}

// runPoll sends the next poll tick and executes the resulting exchange. On a
// successful exchange it also runs the follow-up account fetch, mirroring the
// program loop, and returns the command the final state scheduled (if any).
func runPoll(t *testing.T, m *ConnectModel, tokenError string) tea.Cmd {
	t.Helper()
	cmd := drive(t, m, devicePollMsg{generation: m.pollGeneration})
	if cmd == nil {
		t.Fatal("poll tick did not schedule an exchange")
	}
	msg := cmd()
	cmd = drive(t, m, msg)
	if result, ok := msg.(deviceTokenResultMsg); ok && result.err == nil && result.token != nil && result.token.Error == "" {
		// The model now chains the GitHub account fetch; run it too.
		if cmd == nil {
			t.Fatal("successful exchange did not schedule the account fetch")
		}
		cmd = drive(t, m, cmd())
	}
	return cmd
}

var testDeviceCode = &provider.CopilotDeviceCode{
	DeviceCode:      "device-abc",
	UserCode:        "ABCD-1234",
	VerificationURI: "https://github.com/login/device",
	ExpiresIn:       900,
	Interval:        2,
}

func TestConnectProviderListOffersRegisteredConnectableTypes(t *testing.T) {
	model := testModel(t, &fakeFlow{}, &fakeProviderType{})
	view := model.View()
	for _, want := range []string{"Golemmus Connect", "GitHub Copilot", "↑/↓ select · enter continue · q quit"} {
		if !strings.Contains(view, want) {
			t.Errorf("provider list view missing %q:\n%s", want, view)
		}
	}

	pressKey(t, &model, tea.KeyEnter)
	if model.step != stepCopilot {
		t.Fatalf("step = %d, want stepCopilot after enter", model.step)
	}
	view = model.View()
	if !strings.Contains(view, "No existing credential found.") {
		t.Errorf("copilot view missing credential state:\n%s", view)
	}
}

func TestConnectProviderListEmptyStaysSafe(t *testing.T) {
	empty := provider.NewProviderTypeIndex()
	model := NewModel(Options{Index: empty, Flow: &fakeFlow{}, ProviderType: &fakeProviderType{}, AuthPath: filepath.Join(t.TempDir(), "auth.yaml"), ConfigPath: filepath.Join(t.TempDir(), "config.yaml")})
	if len(model.providers) != 0 {
		t.Fatalf("providers = %v, want empty", model.providers)
	}
	pressKey(t, &model, tea.KeyEnter)
	if model.step != stepProviders {
		t.Fatalf("enter on an empty list advanced to step %d", model.step)
	}
	if !strings.Contains(model.View(), "No connectable provider types are registered.") {
		t.Errorf("empty list view:\n%s", model.View())
	}
	expectQuit(t, pressRune(t, &model, 'q'), "providers list via q")
}

func TestConnectExistingCredentialFromAuthYAML(t *testing.T) {
	model := testModel(t, &fakeFlow{}, &fakeProviderType{})
	expires := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	store := auth.Store{"copilot": {
		Kind:         auth.KindGitHubOAuth,
		AccessToken:  "gho_secretvalue4321",
		RefreshToken: "ghr_refresh",
		ExpiresAt:    expires,
		Account:      "octocat",
	}}
	if err := auth.Save(model.authPath, store); err != nil {
		t.Fatal(err)
	}

	pressKey(t, &model, tea.KeyEnter)
	view := model.View()
	for _, want := range []string{"octocat", "gho_…4321", expires.Format(time.RFC3339), model.authPath} {
		if !strings.Contains(view, want) {
			t.Errorf("existing credential view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "secretvalue") {
		t.Errorf("existing credential view leaked the raw token:\n%s", view)
	}
}

func TestConnectExistingCredentialFromEnvVar(t *testing.T) {
	model := testModel(t, &fakeFlow{}, &fakeProviderType{})
	t.Setenv("GH_TOKEN", "ghu_envsecretvalue5678")

	pressKey(t, &model, tea.KeyEnter)
	view := model.View()
	if !strings.Contains(view, "GH_TOKEN env var") || !strings.Contains(view, "ghu_…5678") {
		t.Errorf("env credential view missing source or redaction:\n%s", view)
	}
	if strings.Contains(view, "envsecretvalue") {
		t.Errorf("env credential view leaked the raw token:\n%s", view)
	}
}

func TestConnectDeviceFlowRendersUserCodeAndVerificationURI(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode}
	model := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter)
	cmd := pressKey(t, &model, tea.KeyEnter)
	if model.step != stepDevice {
		t.Fatalf("step = %d, want stepDevice", model.step)
	}
	runDeviceRequest(t, &model, cmd)
	view := model.View()
	for _, want := range []string{"ABCD-1234", "https://github.com/login/device", pollPending, "Polling GitHub every 2s"} {
		if !strings.Contains(view, want) {
			t.Errorf("device view missing %q:\n%s", want, view)
		}
	}
}

func TestConnectDeviceCodeRequestFailureShowsError(t *testing.T) {
	flow := &fakeFlow{codeErr: fmt.Errorf("GitHub device flow request failed: Not Found")}
	model := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter)
	cmd := pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, cmd)
	if model.step != stepFailed {
		t.Fatalf("step = %d, want stepFailed", model.step)
	}
	if view := model.View(); !strings.Contains(view, "Not Found") {
		t.Errorf("failed view missing error detail:\n%s", view)
	}
	pressKey(t, &model, tea.KeyEscape)
	if model.step != stepProviders {
		t.Fatalf("esc did not return to the provider list (step %d)", model.step)
	}
}

func TestConnectPollPendingThenSuccessSavesAndValidates(t *testing.T) {
	flow := &fakeFlow{
		code: testDeviceCode,
		tokens: []*provider.CopilotDeviceToken{
			{Error: provider.CopilotDevicePending},
			{AccessToken: "gho_fulltoken9999", RefreshToken: "ghr_refreshvalue1111", ExpiresIn: 28800},
		},
		user: "octocat",
	}
	providerType := &fakeProviderType{apiKey: "session-token", baseURL: "https://api.githubcopilot.com", models: []string{"gpt-4.1", "gpt-5-mini"}}
	model := testModel(t, flow, providerType)

	pressKey(t, &model, tea.KeyEnter)
	cmd := pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, cmd)

	// Pending poll keeps polling and shows the waiting status.
	runPoll(t, &model, "pending")
	if model.step != stepDevice {
		t.Fatalf("pending poll moved to step %d", model.step)
	}
	if !strings.Contains(model.View(), pollPending) {
		t.Errorf("pending poll view:\n%s", model.View())
	}

	// Successful poll fetches the account, saves credentials, and schedules
	// the first validation step.
	cmd = runPoll(t, &model, "success")
	if model.step != stepValidate {
		t.Fatalf("step = %d, want stepValidate after a successful sign-in", model.step)
	}
	if flow.fetchedWith != "gho_fulltoken9999" {
		t.Errorf("FetchGitHubUser auth token = %q", flow.fetchedWith)
	}

	store, err := auth.Load(model.authPath)
	if err != nil {
		t.Fatal(err)
	}
	entry := store["copilot"]
	if entry.Kind != auth.KindGitHubOAuth || entry.AccessToken != "gho_fulltoken9999" || entry.RefreshToken != "ghr_refreshvalue1111" || entry.Account != "octocat" {
		t.Fatalf("saved entry = %+v", entry)
	}
	if delta := time.Until(entry.ExpiresAt); delta < 28700*time.Second || delta > 28800*time.Second {
		t.Errorf("expires_at = %v, want ~28800s from now", entry.ExpiresAt)
	}
	info, err := os.Stat(model.authPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("auth.yaml mode = %o, want 0600", info.Mode().Perm())
	}

	view := model.View()
	if !strings.Contains(view, "gho_…9999") || strings.Contains(view, "fulltoken") {
		t.Errorf("validation header redaction wrong:\n%s", view)
	}

	// Drive the token-free validation chain through its commands.
	for index := 0; index < 3; index++ {
		if cmd == nil {
			t.Fatalf("validation step %d did not schedule a command", index)
		}
		cmd = drive(t, &model, cmd())
	}
	if model.step != stepConfig {
		t.Fatalf("step = %d, want stepConfig after validation", model.step)
	}
	view = model.View()
	for _, want := range []string{"✓ resolve inference route", "https://api.githubcopilot.com", "✓ provider ping", "✓ model catalog", "2 picker-enabled models", "[y/n]", model.configPath} {
		if !strings.Contains(view, want) {
			t.Errorf("validation view missing %q:\n%s", want, view)
		}
	}
	if providerType.resolveCalls != 1 || providerType.pingCalls != 1 || providerType.modelCalls != 1 {
		t.Errorf("validation calls = %d/%d/%d, want 1/1/1", providerType.resolveCalls, providerType.pingCalls, providerType.modelCalls)
	}
}

func TestConnectSlowDownBumpsPollInterval(t *testing.T) {
	flow := &fakeFlow{
		code:   testDeviceCode,
		tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDeviceSlowDown}},
	}
	model := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))
	if model.pollSeconds != 2 {
		t.Fatalf("poll seconds = %d, want the device interval 2", model.pollSeconds)
	}

	runPoll(t, &model, "slow_down")
	if model.pollSeconds != 7 {
		t.Errorf("poll seconds after slow_down = %d, want 7 (2 + 5)", model.pollSeconds)
	}
	if !strings.Contains(model.View(), pollSlowDown) {
		t.Errorf("slow_down view:\n%s", model.View())
	}
	if model.step != stepDevice {
		t.Errorf("slow_down left step %d, want continued polling", model.step)
	}
}

func TestConnectPollExpiredAndDeniedFail(t *testing.T) {
	for _, test := range []struct {
		name  string
		token *provider.CopilotDeviceToken
		want  string
	}{
		{name: "expired", token: &provider.CopilotDeviceToken{Error: provider.CopilotDeviceExpired}, want: "expired"},
		{name: "rfc expired", token: &provider.CopilotDeviceToken{Error: "expired"}, want: "expired"},
		{name: "access denied", token: &provider.CopilotDeviceToken{Error: provider.CopilotDeviceAccessDenied}, want: "access_denied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{test.token}}
			model := testModel(t, flow, &fakeProviderType{})
			pressKey(t, &model, tea.KeyEnter)
			runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))
			runPoll(t, &model, test.token.Error)
			if model.step != stepFailed {
				t.Fatalf("step = %d, want stepFailed", model.step)
			}
			if !strings.Contains(model.View(), test.want) {
				t.Errorf("failed view missing %q:\n%s", test.want, model.View())
			}
		})
	}
}

func TestConnectPollTransportFailureFails(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokenErr: fmt.Errorf("network down")}
	model := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))
	runPoll(t, &model, "err")
	if model.step != stepFailed || !strings.Contains(model.View(), "network down") {
		t.Fatalf("transport failure not surfaced (step %d):\n%s", model.step, model.View())
	}
}

func TestConnectAbortCancelsPendingPollResults(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}}}
	model := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))

	// esc aborts: the generation bumps and a stale in-flight result is ignored.
	staleGeneration := model.pollGeneration
	pressKey(t, &model, tea.KeyEscape)
	if model.step != stepProviders {
		t.Fatalf("esc moved to step %d, want the provider list", model.step)
	}
	if model.pollGeneration == staleGeneration {
		t.Fatal("esc did not bump the poll generation")
	}
	if !strings.Contains(model.View(), "Sign-in canceled.") {
		t.Errorf("canceled notice missing:\n%s", model.View())
	}
	drive(t, &model, deviceTokenResultMsg{generation: staleGeneration, token: &provider.CopilotDeviceToken{AccessToken: "gho_stale"}})
	if model.step != stepProviders {
		t.Fatalf("stale poll result moved to step %d", model.step)
	}
	if !model.authFileMissing() {
		t.Fatal("aborted flow saved credentials")
	}

	// ctrl+c aborts from the polling state and quits.
	model = testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "device polling via ctrl+c")
}

// authFileMissing reports that no auth.yaml was written.
func (m ConnectModel) authFileMissing() bool {
	_, err := os.Stat(m.authPath)
	return os.IsNotExist(err)
}

func TestConnectCtrlCQuitsFromEveryState(t *testing.T) {
	flow := &fakeFlow{
		code:   testDeviceCode,
		tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}, {AccessToken: "gho_fulltoken9999", ExpiresIn: 28800}},
		user:   "octocat",
	}
	providerType := &fakeProviderType{baseURL: "https://api.githubcopilot.com", models: []string{"gpt-4.1"}}

	model := testModel(t, flow, providerType)
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "providers")

	model = testModel(t, flow, providerType)
	pressKey(t, &model, tea.KeyEnter)
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "copilot")

	model = testModel(t, flow, providerType)
	pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))
	runPoll(t, &model, "pending")
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "device polling")

	model, _ = advanceToValidation(t, flow, providerType)
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "validation")

	model = advanceToConfig(t, flow, providerType)
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "config prompt")

	model = advanceToConfig(t, flow, providerType)
	pressRune(t, &model, 'n')
	expectQuit(t, pressKey(t, &model, tea.KeyCtrlC), "done")
}

// advanceToValidation drives the flow through a successful sign-in to the
// validation step and returns the command for the first validation step.
func advanceToValidation(t *testing.T, flow *fakeFlow, providerType *fakeProviderType) (ConnectModel, tea.Cmd) {
	t.Helper()
	flow.tokenIndex = 0
	model := testModel(t, flow, providerType)
	pressKey(t, &model, tea.KeyEnter)
	cmd := pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, cmd)
	runPoll(t, &model, "pending")
	return model, runPoll(t, &model, "success")
}

// advanceToConfig drives past every validation step to the config prompt.
func advanceToConfig(t *testing.T, flow *fakeFlow, providerType *fakeProviderType) ConnectModel {
	t.Helper()
	model, cmd := advanceToValidation(t, flow, providerType)
	for index := 0; index < 3; index++ {
		if cmd == nil {
			t.Fatalf("validation step %d did not schedule a command", index)
		}
		cmd = drive(t, &model, cmd())
	}
	if model.step != stepConfig {
		t.Fatalf("step = %d, want stepConfig", model.step)
	}
	return model
}

func TestConnectConfigUpsertAccept(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}, {AccessToken: "gho_fulltoken9999", RefreshToken: "ghr_r", ExpiresIn: 28800}}, user: "octocat"}
	providerType := &fakeProviderType{baseURL: "https://api.githubcopilot.com", models: []string{"gpt-4.1"}}
	model := advanceToConfig(t, flow, providerType)

	view := model.View()
	if !strings.Contains(view, "[y/n]") || !strings.Contains(view, model.configPath) {
		t.Fatalf("config prompt missing:\n%s", view)
	}
	pressRune(t, &model, 'y')
	if model.step != stepDone {
		t.Fatalf("accept moved to step %d", model.step)
	}
	data, err := os.ReadFile(model.configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(model.configPath)
	if err != nil {
		t.Fatalf("upserted config invalid: %v\n%s", err, data)
	}
	copilot := cfg.Providers["copilot"]
	if copilot.Type != "copilot" || copilot.Name != "GitHub Copilot" {
		t.Errorf("providers.copilot = %+v, want type copilot and name GitHub Copilot", copilot)
	}
	if cfg.DefaultProvider != "copilot" {
		t.Errorf("default_provider = %q, want copilot for a fresh config", cfg.DefaultProvider)
	}
	view = model.View()
	for _, want := range []string{"Added providers.copilot to " + model.configPath, "octocat", "gho_…9999", model.authPath} {
		if !strings.Contains(view, want) {
			t.Errorf("done view missing %q:\n%s", want, view)
		}
	}
}

func TestConnectConfigUpsertRejectLeavesFileUntouched(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}, {AccessToken: "gho_fulltoken9999", ExpiresIn: 28800}}, user: "octocat"}
	providerType := &fakeProviderType{baseURL: "https://api.githubcopilot.com", models: []string{"gpt-4.1"}}
	model := advanceToConfig(t, flow, providerType)

	const initial = "# keep my comment\ndefault_provider: ollama\nproviders:\n  ollama:\n    type: ollama\n"
	if err := os.WriteFile(model.configPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	pressRune(t, &model, 'n')
	if model.step != stepDone {
		t.Fatalf("reject moved to step %d", model.step)
	}
	data, err := os.ReadFile(model.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != initial {
		t.Errorf("reject changed config.yaml:\n%s", data)
	}
	if view := model.View(); !strings.Contains(view, "providers.copilot not added to "+model.configPath) {
		t.Errorf("reject summary missing:\n%s", view)
	}
}

func TestConnectConfigAlreadyConfiguredSkipsPrompt(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}, {AccessToken: "gho_fulltoken9999", ExpiresIn: 28800}}, user: "octocat"}
	providerType := &fakeProviderType{baseURL: "https://api.githubcopilot.com", models: []string{"gpt-4.1"}}
	model, cmd := advanceToValidation(t, flow, providerType)

	const initial = "default_provider: ollama\nproviders:\n  ollama:\n    type: ollama\n  copilot:\n    type: copilot\n"
	if err := os.WriteFile(model.configPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	for index := 0; index < 3; index++ {
		if cmd == nil {
			t.Fatalf("validation step %d did not schedule a command", index)
		}
		cmd = drive(t, &model, cmd())
	}
	if model.step != stepDone {
		t.Fatalf("step = %d, want stepDone without a config prompt", model.step)
	}
	view := model.View()
	if !strings.Contains(view, "providers.copilot already configured in "+model.configPath) {
		t.Errorf("already-configured summary missing:\n%s", view)
	}
	if strings.Contains(view, "[y/n]") {
		t.Errorf("config prompt shown despite existing providers.copilot:\n%s", view)
	}
	if data, err := os.ReadFile(model.configPath); err != nil || string(data) != initial {
		t.Errorf("already-configured flow rewrote config.yaml: %v", err)
	}
}

func TestConnectValidationFailureShowsStepDetail(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}, {AccessToken: "gho_fulltoken9999", ExpiresIn: 28800}}, user: "octocat"}
	providerType := &fakeProviderType{baseURL: "https://api.githubcopilot.com", pingErr: fmt.Errorf("copilot models request returned status 503")}
	model, cmd := advanceToValidation(t, flow, providerType)
	for index := 0; index < 3 && cmd != nil; index++ {
		cmd = drive(t, &model, cmd())
	}

	view := model.View()
	for _, want := range []string{"✓ resolve inference route", "✗ provider ping", "copilot models request returned status 503", "… model catalog", "Validation failed"} {
		if !strings.Contains(view, want) {
			t.Errorf("failure view missing %q:\n%s", want, view)
		}
	}
	if model.step == stepConfig {
		t.Error("failed validation offered a config upsert")
	}
	if providerType.modelCalls != 0 {
		t.Errorf("model catalog ran after a failed ping (%d calls)", providerType.modelCalls)
	}
	expectQuit(t, pressRune(t, &model, 'q'), "failed validation via q")
}

// httpFixture serves fake GitHub device flow and Copilot model catalog
// endpoints over httptest for an end-to-end offline run of the connect flow.
type httpFixture struct {
	server     *httptest.Server
	tokenPolls int
	forms      []url.Values
	userAuth   string
	modelsAuth string
}

func newHTTPFixture(t *testing.T) *httpFixture {
	fixture := &httpFixture{}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			_ = r.ParseForm()
			fixture.forms = append(fixture.forms, r.PostForm)
			fmt.Fprint(w, `{"device_code":"http-device","user_code":"WXYZ-9999","verification_uri":"https://github.com/login/device","expires_in":900,"interval":1}`)
		case "/login/oauth/access_token":
			_ = r.ParseForm()
			fixture.forms = append(fixture.forms, r.PostForm)
			fixture.tokenPolls++
			if fixture.tokenPolls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"authorization_pending"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"gho_httptoken4321","refresh_token":"ghr_httprefresh","expires_in":28800}`)
		case "/user":
			fixture.userAuth = r.Header.Get("Authorization")
			fmt.Fprint(w, `{"login":"octocat"}`)
		case "/models":
			fixture.modelsAuth = r.Header.Get("Authorization")
			fmt.Fprint(w, `{"data":[{"id":"gpt-4.1","model_picker_enabled":true},{"id":"hidden","model_picker_enabled":false}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

// httpDeviceFlow performs the device flow against the fixture with plain HTTP.
type httpDeviceFlow struct{ server *httptest.Server }

func (f httpDeviceFlow) post(endpoint string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.server.Client().Do(req)
}

func (f httpDeviceFlow) RequestDeviceCode() (*provider.CopilotDeviceCode, error) {
	resp, err := f.post(f.server.URL+"/login/device/code", url.Values{"client_id": {provider.CopilotDeviceFlowClientID}, "scope": {"read:user"}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	code := &provider.CopilotDeviceCode{}
	err = json.NewDecoder(resp.Body).Decode(code)
	return code, err
}

func (f httpDeviceFlow) ExchangeDeviceToken(deviceCode string) (*provider.CopilotDeviceToken, error) {
	resp, err := f.post(f.server.URL+"/login/oauth/access_token", url.Values{
		"client_id":   {provider.CopilotDeviceFlowClientID},
		"grant_type":  {provider.CopilotDeviceFlowGrantType},
		"device_code": {deviceCode},
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	token := &provider.CopilotDeviceToken{}
	err = json.NewDecoder(resp.Body).Decode(token)
	return token, err
}

func (f httpDeviceFlow) FetchGitHubUser(accessToken string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, f.server.URL+"/user", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := f.server.Client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var payload struct {
		Login string `json:"login"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	return payload.Login, nil
}

// httpProviderType validates against the fixture's /models endpoint.
type httpProviderType struct{ server *httptest.Server }

func (f httpProviderType) GetId() string { return "copilot" }
func (f httpProviderType) ResolveInference(p *provider.ProviderConfig) (string, string, map[string]string, error) {
	return "session-http-token", f.server.URL, nil, nil
}
func (f httpProviderType) Ping(p *provider.ProviderConfig) error {
	req, _ := http.NewRequest(http.MethodGet, f.server.URL+"/models", nil)
	req.Header.Set("Authorization", "Bearer session-http-token")
	resp, err := f.server.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("models status %d", resp.StatusCode)
	}
	return nil
}
func (f httpProviderType) GetModelIds(p *provider.ProviderConfig) ([]string, error) {
	req, _ := http.NewRequest(http.MethodGet, f.server.URL+"/models", nil)
	req.Header.Set("Authorization", "Bearer session-http-token")
	resp, err := f.server.Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var response struct {
		Data []struct {
			ID     string `json:"id"`
			Picker bool   `json:"model_picker_enabled"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range response.Data {
		if entry.Picker {
			ids = append(ids, entry.ID)
		}
	}
	return ids, nil
}
func (f httpProviderType) GetModelInfo(p *provider.ProviderConfig, model string) (*provider.ProviderModelInfo, error) {
	return &provider.ProviderModelInfo{Id: model}, nil
}
func (f httpProviderType) LoadModel(p *provider.ProviderConfig, model string) error   { return nil }
func (f httpProviderType) UnloadModel(p *provider.ProviderConfig, model string) error { return nil }

func TestConnectThroughHTTPEndpointFakes(t *testing.T) {
	fixture := newHTTPFixture(t)
	clearGitHubTokenEnv(t)
	directory := t.TempDir()
	model := NewModel(Options{
		Index:        provider.Index,
		Flow:         httpDeviceFlow{server: fixture.server},
		ProviderType: httpProviderType{server: fixture.server},
		AuthPath:     filepath.Join(directory, "auth.yaml"),
		ConfigPath:   filepath.Join(directory, "config.yaml"),
	})

	pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, pressKey(t, &model, tea.KeyEnter))
	if !strings.Contains(model.View(), "WXYZ-9999") {
		t.Fatalf("device code from the fake endpoint not rendered:\n%s", model.View())
	}
	if fixture.forms[0].Get("client_id") != provider.CopilotDeviceFlowClientID || fixture.forms[0].Get("scope") != "read:user" {
		t.Errorf("device code form = %v", fixture.forms[0])
	}

	// First poll is authorization_pending; the second succeeds over real HTTP.
	runPoll(t, &model, "pending")
	cmd := runPoll(t, &model, "success")
	if fixture.userAuth != "Bearer gho_httptoken4321" {
		t.Errorf("user request Authorization = %q", fixture.userAuth)
	}
	if model.step != stepValidate {
		t.Fatalf("step = %d, want stepValidate", model.step)
	}

	for index := 0; index < 3; index++ {
		if cmd == nil {
			t.Fatalf("step %d scheduled nothing", index)
		}
		cmd = drive(t, &model, cmd())
	}
	if model.step != stepConfig {
		t.Fatalf("step = %d, want stepConfig", model.step)
	}
	if fixture.modelsAuth != "Bearer session-http-token" {
		t.Errorf("models request Authorization = %q", fixture.modelsAuth)
	}
	if !strings.Contains(model.View(), "1 picker-enabled models") {
		t.Errorf("model count missing:\n%s", model.View())
	}

	pressRune(t, &model, 'y')
	if model.step != stepDone {
		t.Fatalf("accept moved to step %d", model.step)
	}
	store, err := auth.Load(model.authPath)
	if err != nil {
		t.Fatal(err)
	}
	if entry := store["copilot"]; entry.AccessToken != "gho_httptoken4321" || entry.Account != "octocat" {
		t.Errorf("saved entry = %+v", entry)
	}
	cfg, err := config.Load(model.configPath)
	if err != nil || cfg.Providers["copilot"].Type != "copilot" {
		t.Errorf("config upsert failed: %v", err)
	}
}

func TestConnectRedactToken(t *testing.T) {
	for _, test := range []struct{ token, want string }{
		{token: "gho_abcdefghijklmnop", want: "gho_…mnop"},
		{token: "ghu_1234567890", want: "ghu_…7890"},
		{token: "short", want: "••••"},
		{token: "", want: ""},
	} {
		if got := redactToken(test.token); got != test.want {
			t.Errorf("redactToken(%q) = %q, want %q", test.token, got, test.want)
		}
	}
}

func TestConnectConfigUpsertCreatesMissingConfigDirectory(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode, tokens: []*provider.CopilotDeviceToken{{Error: provider.CopilotDevicePending}, {AccessToken: "gho_fulltoken9999", RefreshToken: "ghr_r", ExpiresIn: 28800}}, user: "octocat"}
	providerType := &fakeProviderType{baseURL: "https://api.githubcopilot.com", models: []string{"gpt-4.1"}}
	model := advanceToConfig(t, flow, providerType)

	// Fresh install shape: the config directory does not exist yet.
	model.configPath = filepath.Join(t.TempDir(), "golemmus", "config.yaml")
	pressRune(t, &model, 'y')
	if model.step != stepDone {
		t.Fatalf("accept ended at step %d (errText %q)", model.step, model.errText)
	}
	cfg, err := config.Load(model.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Providers["copilot"].Type != "copilot" {
		t.Errorf("providers.copilot = %+v, want type copilot", cfg.Providers["copilot"])
	}
}

func TestConnectDeviceViewPrefersCompleteVerificationURI(t *testing.T) {
	complete := *testDeviceCode
	complete.VerificationURIComplete = "https://github.com/login/device?code=ABCD-1234"
	flow := &fakeFlow{code: &complete}
	model := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &model, tea.KeyEnter) // providers -> copilot
	cmd := pressKey(t, &model, tea.KeyEnter)
	runDeviceRequest(t, &model, cmd)
	view := model.View()
	if !strings.Contains(view, complete.VerificationURIComplete) {
		t.Errorf("device view missing complete verification URI:\n%s", view)
	}

	inFlight := testModel(t, flow, &fakeProviderType{})
	pressKey(t, &inFlight, tea.KeyEnter)
	pressKey(t, &inFlight, tea.KeyEnter)
	if view = inFlight.View(); strings.Contains(view, "every 0s") {
		t.Errorf("in-flight device view shows a 0s poll interval:\n%s", view)
	}
}

func TestConnectCorruptAuthFileFailsBeforeSignIn(t *testing.T) {
	flow := &fakeFlow{code: testDeviceCode}
	model := testModel(t, flow, &fakeProviderType{})
	if err := os.WriteFile(model.authPath, []byte("copilot: [unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pressKey(t, &model, tea.KeyEnter) // providers -> copilot
	pressKey(t, &model, tea.KeyEnter) // start sign-in
	if model.step != stepFailed {
		t.Fatalf("step = %d, want stepFailed for a corrupt auth file", model.step)
	}
	if !strings.Contains(model.errText, "credential store is unusable") {
		t.Errorf("errText = %q, want a credential store failure", model.errText)
	}
	if flow.exchangeCalls != 0 {
		t.Errorf("exchange calls = %d, want no sign-in started", flow.exchangeCalls)
	}
}
