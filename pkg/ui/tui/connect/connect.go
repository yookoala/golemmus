// Package connect implements the `golemmus connect` TUI: selecting a
// connectable provider type, signing in through the GitHub device flow for
// GitHub Copilot, saving credentials to auth.yaml, running the token-free
// validation chain (ResolveInference -> Ping -> GetModelIds), and optionally
// adding a providers.copilot entry to config.yaml. The package never issues a
// chat completion: validation spends zero inference tokens.
package connect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/auth"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

// DeviceFlow is the GitHub device-flow surface the connect UI needs. The
// registered copilot provider type implements it; tests inject a fake.
type DeviceFlow interface {
	RequestDeviceCode() (*provider.CopilotDeviceCode, error)
	ExchangeDeviceToken(deviceCode string) (*provider.CopilotDeviceToken, error)
	FetchGitHubUser(accessToken string) (string, error)
}

// Options injects the external surfaces of the connect flow so unit tests run
// offline with fake endpoints and temporary paths. Zero values fall back to
// the production defaults.
type Options struct {
	// Index decides which provider types are offered; defaults to provider.Index.
	Index provider.ProviderTypeIndex
	// Flow drives the GitHub device flow; defaults to the registered copilot type.
	Flow DeviceFlow
	// ProviderType is validated after sign-in; defaults to the registered copilot type.
	ProviderType provider.ProviderType
	// AuthPath is the auth.yaml written on success; defaults to auth.DefaultPath().
	AuthPath string
	// ConfigPath is the config.yaml checked and offered for upsert; defaults to
	// DefaultConfigPath().
	ConfigPath string
}

// connectableTypeIDs lists provider types `connect` can sign into. Future
// token-based provider types add their id here and slot into the list screen
// when registered.
var connectableTypeIDs = []string{"copilot"}

// copilotGitHubTokenEnvVars mirrors the provider package's env fallback order.
var copilotGitHubTokenEnvVars = []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}

var providerLabels = map[string]string{"copilot": "GitHub Copilot"}

func providerLabel(id string) string {
	if label, ok := providerLabels[id]; ok {
		return label
	}
	return id
}

// connectableProviders returns the connectable type ids registered in index.
func connectableProviders(index provider.ProviderTypeIndex) []string {
	var connectable []string
	for _, id := range connectableTypeIDs {
		if _, ok := index.Get(id); ok {
			connectable = append(connectable, id)
		}
	}
	return connectable
}

// DefaultConfigPath mirrors the config.yaml location used by the cmd layer.
func DefaultConfigPath() string {
	return filepath.Join(os.ExpandEnv("$HOME/.config/golemmus"), "config.yaml")
}

// Run opens the connect TUI on a terminal.
func Run(options Options) error {
	program := tea.NewProgram(NewModel(options), tea.WithAltScreen())
	_, err := program.Run()
	return err
}

type connectStep int

const (
	stepProviders connectStep = iota
	stepCopilot
	stepDevice
	stepValidate
	stepConfig
	stepDone
	stepFailed
)

// Poll status strings shown while waiting for the user to authorize.
const (
	pollPending    = "waiting for you to authorize"
	pollSlowDown   = "GitHub asked us to poll slower"
	pollAuthorized = "authorized; saving credentials"
)

// validationStatus values for the token-free validation chain.
const (
	statusPending = "pending"
	statusOK      = "ok"
	statusFailed  = "failed"
)

type validationStep struct {
	label  string
	status string
	detail string
}

type existingCredential struct {
	Account   string
	Token     string
	ExpiresAt time.Time
	Source    string
}

type deviceCodeResultMsg struct {
	generation int
	code       *provider.CopilotDeviceCode
	err        error
}

type devicePollMsg struct {
	generation int
}

type deviceTokenResultMsg struct {
	generation int
	token      *provider.CopilotDeviceToken
	err        error
}

type accountResultMsg struct {
	login string
	err   error
}

type validationStepResultMsg struct {
	index  int
	err    error
	detail string
	models int
}

// ConnectModel is the standalone connect flow state machine.
type ConnectModel struct {
	step           connectStep
	providers      []string
	selected       int
	notice         string
	existing       *existingCredential
	flow           DeviceFlow
	providerType   provider.ProviderType
	authPath       string
	configPath     string
	device         *provider.CopilotDeviceCode
	pollSeconds    int
	pollGeneration int
	pollStatus     string
	pendingEntry   auth.Entry
	entry          auth.Entry
	validation     []validationStep
	configSummary  string
	errText        string
	width          int
	height         int
}

// NewModel builds a connect model from options, filling production defaults.
func NewModel(options Options) ConnectModel {
	index := options.Index
	if index == nil {
		index = provider.Index
	}
	flow, providerType := options.Flow, options.ProviderType
	if flow == nil || providerType == nil {
		if registered, ok := index.Get("copilot"); ok {
			if flow == nil {
				if deviceFlow, ok := registered.(DeviceFlow); ok {
					flow = deviceFlow
				}
			}
			if providerType == nil {
				providerType = registered
			}
		}
	}
	authPath := options.AuthPath
	if authPath == "" {
		authPath = auth.DefaultPath()
	}
	configPath := options.ConfigPath
	if configPath == "" {
		configPath = DefaultConfigPath()
	}
	return ConnectModel{
		step:         stepProviders,
		providers:    connectableProviders(index),
		flow:         flow,
		providerType: providerType,
		authPath:     authPath,
		configPath:   configPath,
	}
}

func (m ConnectModel) Init() tea.Cmd {
	return nil
}

func (m ConnectModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	}
	switch m.step {
	case stepProviders:
		return m.updateProviders(msg)
	case stepCopilot:
		return m.updateCopilot(msg)
	case stepDevice:
		return m.updateDevice(msg)
	case stepValidate:
		return m.updateValidate(msg)
	case stepConfig:
		return m.updateConfig(msg)
	case stepDone:
		return m.updateDone(msg)
	case stepFailed:
		return m.updateFailed(msg)
	}
	return m, nil
}

func (m ConnectModel) updateProviders(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "up":
		if m.selected > 0 {
			m.selected--
		}
	case "down":
		if m.selected < len(m.providers)-1 {
			m.selected++
		}
	case "enter":
		if len(m.providers) == 0 {
			return m, nil
		}
		m.step = stepCopilot
		m.notice = ""
		m.existing = m.loadExistingCredential()
	}
	return m, nil
}

// loadExistingCredential reports credentials already usable by the copilot
// provider: an auth.yaml entry first, then the provider package's env fallback.
func (m ConnectModel) loadExistingCredential() *existingCredential {
	if store, err := auth.Load(m.authPath); err == nil {
		if entry, ok := store["copilot"]; ok && entry.AccessToken != "" && entry.Kind == auth.KindGitHubOAuth {
			return &existingCredential{
				Account:   entry.Account,
				Token:     entry.AccessToken,
				ExpiresAt: entry.ExpiresAt,
				Source:    m.authPath,
			}
		}
	}
	for _, name := range copilotGitHubTokenEnvVars {
		if token := os.Getenv(name); token != "" {
			return &existingCredential{Token: token, Source: name + " env var"}
		}
	}
	return nil
}

func (m ConnectModel) updateCopilot(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "q", "esc":
		m.step = stepProviders
		m.existing = nil
	case "enter":
		if m.flow == nil {
			return m.fail("the copilot provider type does not support the connect device flow")
		}
		// Fail before starting a GitHub sign-in we could not persist.
		if _, err := auth.Load(m.authPath); err != nil {
			return m.fail(fmt.Sprintf("credential store is unusable: %v", err))
		}
		m.pollGeneration++
		m.device = nil
		m.pollStatus = "requesting device code…"
		m.step = stepDevice
		flow := m.flow
		generation := m.pollGeneration
		return m, func() tea.Msg {
			code, err := flow.RequestDeviceCode()
			return deviceCodeResultMsg{generation: generation, code: code, err: err}
		}
	}
	return m, nil
}

func (m ConnectModel) updateDevice(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case deviceCodeResultMsg:
		if msg.generation != m.pollGeneration {
			return m, nil
		}
		if msg.err != nil {
			return m.fail(fmt.Sprintf("device code request failed: %v", msg.err))
		}
		m.device = msg.code
		seconds := msg.code.Interval
		if seconds < 1 {
			seconds = 5
		}
		m.pollSeconds = seconds
		m.pollStatus = pollPending
		return m, m.schedulePoll()
	case devicePollMsg:
		if msg.generation != m.pollGeneration || m.device == nil {
			return m, nil
		}
		return m, m.pollCmd()
	case deviceTokenResultMsg:
		if msg.generation != m.pollGeneration {
			return m, nil
		}
		if msg.err != nil {
			return m.fail(fmt.Sprintf("GitHub sign-in polling failed: %v", msg.err))
		}
		if msg.token == nil {
			return m.fail("GitHub returned no device token response")
		}
		switch msg.token.Error {
		case "":
			if msg.token.AccessToken == "" {
				return m.fail("GitHub returned no access token")
			}
			entry := auth.Entry{
				Kind:         auth.KindGitHubOAuth,
				AccessToken:  msg.token.AccessToken,
				RefreshToken: msg.token.RefreshToken,
			}
			if msg.token.ExpiresIn > 0 {
				entry.ExpiresAt = time.Now().UTC().Add(time.Duration(msg.token.ExpiresIn) * time.Second)
			}
			m.pendingEntry = entry
			m.pollStatus = pollAuthorized
			flow := m.flow
			accessToken := entry.AccessToken
			return m, func() tea.Msg {
				login, err := flow.FetchGitHubUser(accessToken)
				return accountResultMsg{login: login, err: err}
			}
		case provider.CopilotDevicePending:
			m.pollStatus = pollPending
			return m, m.schedulePoll()
		case provider.CopilotDeviceSlowDown:
			m.pollSeconds += 5
			m.pollStatus = pollSlowDown
			return m, m.schedulePoll()
		case provider.CopilotDeviceExpired, "expired":
			return m.fail("the GitHub device code expired; run connect again")
		default:
			return m.fail(fmt.Sprintf("GitHub sign-in was %s", msg.token.Error))
		}
	case accountResultMsg:
		if msg.err != nil {
			return m.fail(fmt.Sprintf("failed to fetch the GitHub account: %v", msg.err))
		}
		entry := m.pendingEntry
		entry.Account = msg.login
		if err := m.saveCredential(entry); err != nil {
			return m.fail(fmt.Sprintf("failed to save credentials: %v", err))
		}
		m.entry = entry
		return m.beginValidation()
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		switch key.String() {
		case "ctrl+c":
			// Abandon the poll loop: the generation bump makes any in-flight
			// result ignorable before the program quits.
			m.pollGeneration++
			return m, tea.Quit
		case "esc":
			m.pollGeneration++
			m.notice = "Sign-in canceled."
			m.device = nil
			m.step = stepProviders
		case "q":
			return m, tea.Quit
		}
	}
	return m, nil
}

// schedulePoll ticks the next device flow poll after the current interval.
func (m ConnectModel) schedulePoll() tea.Cmd {
	generation := m.pollGeneration
	delay := time.Duration(m.pollSeconds) * time.Second
	return tea.Tick(delay, func(time.Time) tea.Msg { return devicePollMsg{generation: generation} })
}

// pollCmd performs one device token exchange against GitHub.
func (m ConnectModel) pollCmd() tea.Cmd {
	generation := m.pollGeneration
	deviceCode := m.device.DeviceCode
	flow := m.flow
	return func() tea.Msg {
		token, err := flow.ExchangeDeviceToken(deviceCode)
		return deviceTokenResultMsg{generation: generation, token: token, err: err}
	}
}

// saveCredential merges the fresh entry into the existing auth.yaml store.
func (m ConnectModel) saveCredential(entry auth.Entry) error {
	store, err := auth.Load(m.authPath)
	if err != nil {
		return err
	}
	store["copilot"] = entry
	return auth.Save(m.authPath, store)
}

// beginValidation starts the token-free provider checks.
func (m ConnectModel) beginValidation() (tea.Model, tea.Cmd) {
	m.step = stepValidate
	m.validation = []validationStep{
		{label: "resolve inference route", status: statusPending},
		{label: "provider ping", status: statusPending},
		{label: "model catalog", status: statusPending},
	}
	return m, m.runValidationStep(0)
}

// runValidationStep executes one validation step against the provider type.
func (m ConnectModel) runValidationStep(index int) tea.Cmd {
	providerType := m.providerType
	return func() tea.Msg {
		cfg := &provider.ProviderConfig{Type: "copilot", Name: providerLabel("copilot")}
		switch index {
		case 0:
			_, baseURL, _, err := provider.ResolveInferenceRoute(providerType, cfg)
			if err != nil {
				return validationStepResultMsg{index: 0, err: err}
			}
			return validationStepResultMsg{index: 0, detail: baseURL}
		case 1:
			if providerType == nil {
				return validationStepResultMsg{index: 1, err: errors.New("no copilot provider type registered")}
			}
			if err := providerType.Ping(cfg); err != nil {
				return validationStepResultMsg{index: 1, err: err}
			}
			return validationStepResultMsg{index: 1, detail: "session token exchange and models catalog reachable"}
		case 2:
			if providerType == nil {
				return validationStepResultMsg{index: 2, err: errors.New("no copilot provider type registered")}
			}
			ids, err := providerType.GetModelIds(cfg)
			if err != nil {
				return validationStepResultMsg{index: 2, err: err}
			}
			return validationStepResultMsg{index: 2, detail: fmt.Sprintf("%d picker-enabled models", len(ids)), models: len(ids)}
		}
		return nil
	}
}

func (m ConnectModel) updateValidate(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case validationStepResultMsg:
		if msg.index < 0 || msg.index >= len(m.validation) {
			return m, nil
		}
		step := &m.validation[msg.index]
		if msg.err != nil {
			step.status = statusFailed
			step.detail = msg.err.Error()
			m.errText = msg.err.Error()
			return m, nil
		}
		step.status = statusOK
		step.detail = msg.detail
		if msg.index+1 < len(m.validation) {
			return m, m.runValidationStep(msg.index + 1)
		}
		if m.hasCopilotProvider() {
			m.configSummary = "providers.copilot already configured in " + m.configPath
			m.step = stepDone
			return m, nil
		}
		m.step = stepConfig
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c", "q":
			return m, tea.Quit
		}
	}
	return m, nil
}

// hasCopilotProvider reports whether config.yaml already has providers.copilot.
func (m ConnectModel) hasCopilotProvider() bool {
	data, err := os.ReadFile(m.configPath)
	if err != nil {
		return false
	}
	cfg, err := config.ParseBytes(data)
	if err != nil {
		return false
	}
	_, ok := cfg.Providers["copilot"]
	return ok
}

func (m ConnectModel) updateConfig(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "y":
		summary, err := m.upsertConfig()
		if err != nil {
			return m.fail(err.Error())
		}
		m.configSummary = summary
		m.step = stepDone
	case "n":
		m.configSummary = "providers.copilot not added to " + m.configPath
		m.step = stepDone
	}
	return m, nil
}

// upsertConfig adds providers.copilot to config.yaml with the comment-
// preserving editor.
func (m ConnectModel) upsertConfig() (string, error) {
	data, err := os.ReadFile(m.configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", m.configPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(m.configPath), 0o755); err != nil {
		return "", fmt.Errorf("create config directory: %w", err)
	}
	updated, err := config.UpsertProviderBytes(data, "copilot", provider.ProviderConfig{
		Type: "copilot",
		Name: providerLabel("copilot"),
	})
	if err != nil {
		return "", fmt.Errorf("add providers.copilot: %w", err)
	}
	if err := os.WriteFile(m.configPath, updated, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", m.configPath, err)
	}
	return "Added providers.copilot to " + m.configPath, nil
}

func (m ConnectModel) updateDone(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "ctrl+c", "q", "enter":
		return m, tea.Quit
	}
	return m, nil
}

func (m ConnectModel) updateFailed(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "esc":
		m.errText = ""
		m.notice = ""
		m.device = nil
		m.step = stepProviders
	}
	return m, nil
}

func (m ConnectModel) fail(errText string) (tea.Model, tea.Cmd) {
	m.errText = errText
	m.step = stepFailed
	return m, nil
}

var connectTitleStyle = lipgloss.NewStyle().Bold(true)

func (m ConnectModel) View() string {
	switch m.step {
	case stepProviders:
		return m.providersView()
	case stepCopilot:
		return m.copilotView()
	case stepDevice:
		return m.deviceView()
	case stepValidate, stepConfig:
		return m.validationView()
	case stepDone:
		return m.doneView()
	case stepFailed:
		return m.failedView()
	}
	return ""
}

func (m ConnectModel) providersView() string {
	lines := []string{connectTitleStyle.Render("Golemmus Connect"), ""}
	if m.notice != "" {
		lines = append(lines, m.notice, "")
	}
	if len(m.providers) == 0 {
		lines = append(lines, "No connectable provider types are registered.")
	} else {
		lines = append(lines, "Select a provider to connect:")
		for index, id := range m.providers {
			cursor := "  "
			if index == m.selected {
				cursor = "› "
			}
			lines = append(lines, cursor+providerLabel(id))
		}
	}
	lines = append(lines, "", "↑/↓ select · enter continue · q quit")
	return strings.Join(lines, "\n")
}

func (m ConnectModel) copilotView() string {
	lines := []string{connectTitleStyle.Render(providerLabel("copilot")), ""}
	if m.existing == nil {
		lines = append(lines, "No existing credential found.")
	} else {
		lines = append(lines, "Existing credential:")
		account := m.existing.Account
		if account == "" {
			account = "-"
		}
		lines = append(lines, "  account: "+account)
		lines = append(lines, "  token:   "+redactToken(m.existing.Token))
		if !m.existing.ExpiresAt.IsZero() {
			lines = append(lines, "  expires: "+m.existing.ExpiresAt.Format(time.RFC3339))
		}
		lines = append(lines, "  source:  "+m.existing.Source)
	}
	lines = append(lines, "", "Press enter to sign in with GitHub (replaces the existing credential).", "esc back · q quit")
	return strings.Join(lines, "\n")
}

func (m ConnectModel) deviceView() string {
	lines := []string{connectTitleStyle.Render(providerLabel("copilot") + " sign-in"), ""}
	if m.device != nil {
		verificationURI := m.device.VerificationURI
		if m.device.VerificationURIComplete != "" {
			verificationURI = m.device.VerificationURIComplete
		}
		lines = append(lines,
			"Open "+verificationURI+" and enter code: "+m.device.UserCode,
			"")
		lines = append(lines, fmt.Sprintf("Polling GitHub every %ds — %s…", m.pollSeconds, m.pollStatus))
	} else {
		lines = append(lines, m.pollStatus)
	}
	lines = append(lines, "", "esc cancel · ctrl+c quit")
	return strings.Join(lines, "\n")
}

func (m ConnectModel) validationView() string {
	lines := []string{connectTitleStyle.Render(providerLabel("copilot")), ""}
	if m.entry.Account != "" {
		lines = append(lines, "Signed in as "+m.entry.Account+" (token "+redactToken(m.entry.AccessToken)+")")
		lines = append(lines, "Saved credentials to "+m.authPath)
	}
	lines = append(lines, "", "Token-free validation:")
	for _, step := range m.validation {
		lines = append(lines, "  "+validationIcon(step.status)+" "+step.label)
		if step.detail != "" {
			lines = append(lines, "      "+step.detail)
		}
	}
	if m.step == stepConfig {
		lines = append(lines, "", "providers.copilot is missing from "+m.configPath+".", "Add it? [y/n]")
	} else if len(m.validation) > 0 && anyFailed(m.validation) {
		lines = append(lines, "", "Validation failed: "+m.errText, "q quit")
	}
	return strings.Join(lines, "\n")
}

func anyFailed(steps []validationStep) bool {
	for _, step := range steps {
		if step.status == statusFailed {
			return true
		}
	}
	return false
}

func validationIcon(status string) string {
	switch status {
	case statusOK:
		return "✓"
	case statusFailed:
		return "✗"
	}
	return "…"
}

func (m ConnectModel) doneView() string {
	lines := []string{connectTitleStyle.Render(providerLabel("copilot") + " connected"), ""}
	if m.entry.Account != "" {
		lines = append(lines, "account: "+m.entry.Account+" (token "+redactToken(m.entry.AccessToken)+")")
	}
	lines = append(lines, "auth:    "+m.authPath)
	if m.configSummary != "" {
		lines = append(lines, "config:  "+m.configSummary)
	}
	lines = append(lines, "", "Press q to quit.")
	return strings.Join(lines, "\n")
}

func (m ConnectModel) failedView() string {
	lines := []string{connectTitleStyle.Render("Connect failed"), "", m.errText, "", "esc go back · q quit"}
	return strings.Join(lines, "\n")
}

// redactToken renders a token as a prefix, an ellipsis, and its last four
// characters (e.g. "gho_…1234"); raw secrets are never displayed.
func redactToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 8 {
		return "••••"
	}
	return token[:4] + "…" + token[len(token)-4:]
}
