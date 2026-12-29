// Package hubsetup implements the interactive `golemmus hub setup` Bubble Tea
// wizard for installing/updating golemmus-hub on a remote SSH host, checking
// and configuring remote providers, and saving a local hub.remotes preset.
package hubsetup

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub/remote"
	"github.com/yookoala/golemmus/pkg/provider"
)

// Options configures the hub setup wizard. Zero values fall back to production
// defaults; tests inject a fake Runner and temporary file paths.
type Options struct {
	Runner                 remote.SSHRunner
	SSHConfigPath          string
	LocalConfigPath        string
	LocalHubPath           string
	LocalExecutorPath      string
	LocalClientPath        string
	LocalSourceDir         string
	LocalVersion           string
	LocalCommit            string
	InitialHost            string
	InitialUser            string
	InitialPort            int
	InitialPresetName      string
	CrossCompileFn         func(ctx context.Context, goos, goarch, outPath string) error
	CrossCompileExecutorFn func(ctx context.Context, goos, goarch, outPath string) error
	CrossCompileClientFn   func(ctx context.Context, goos, goarch, outPath string) error
}

type step int

const (
	stepTarget step = iota
	stepProbing
	stepBinaryReview
	stepInstalling
	stepCheckingConfig
	stepConfigExisting
	stepLoadingExistingConfig
	stepConfigMissing
	stepProviderForm
	stepLocalCopyReview
	stepTestingProvider
	stepProviderResult
	stepWritingConfig
	stepSavingVerify
	stepDone
)

var (
	titleStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#5EEAD4"))
	mutedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8"))
	errStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("#F87171"))
	okStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#4ADE80"))
	selStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0F172A")).Background(lipgloss.Color("#E2E8F0"))
)

var providerTypes = []string{"openai", "llama-server", "ollama", "lmstudio", "strata"}

// Messages returned by async setup commands.
type probeDoneMsg struct {
	probe    *remote.RemoteProbe
	prepared *remote.PreparedBinaries
	err      error
}

type installStageMsg struct {
	stage string
}

type installUploadProgressMsg struct {
	progress remote.UploadProgress
}

type installDoneMsg struct {
	probe           *remote.RemoteProbe
	shutdownWarning string
	err             error
}

type checkConfigDoneMsg struct {
	report *remote.ConfigCheckReport
	err    error
}

type readConfigDoneMsg struct {
	data []byte
	err  error
}

type testProviderDoneMsg struct {
	report *remote.ConfigCheckReport
	err    error
}

type writeConfigDoneMsg struct {
	err error
}

type saveVerifyDoneMsg struct {
	err error
}

// Model is the Bubble Tea state machine for `golemmus hub setup`.
type Model struct {
	opts      Options
	step      step
	spinner   spinner.Model
	width     int
	height    int
	errMsg    string
	statusMsg string
	quitting  bool

	// Step 1: Target & preset
	sshHosts      []string
	sshHostCursor int
	hostInput     textinput.Model
	userInput     textinput.Model
	portInput     textinput.Model
	presetInput   textinput.Model
	targetFocus   int // 0=host, 1=user, 2=port, 3=preset, 4=sshHosts (if any)

	target     remote.Target
	presetName string

	// Step 2: Probe & Binary
	probe              *remote.RemoteProbe
	prepared           *remote.PreparedBinaries
	compatStatus       remote.CompatStatus
	compatReason       string
	execCompatStatus   remote.CompatStatus
	execCompatReason   string
	clientCompatStatus remote.CompatStatus
	clientCompatReason string
	shutdownWarning    string

	// Step 2b: Install progress streaming
	installCh        chan tea.Msg
	installCancel    context.CancelFunc
	completedUploads []string
	activeUpload     *remote.UploadProgress

	// Step 3: Remote Config & Provider
	localConfigExists bool
	localConfigBytes  []byte
	existingReport    *remote.ConfigCheckReport
	menuCursor        int

	candidateYAML   []byte
	providerTypeIdx int
	provNameInput   textinput.Model
	provURLInput    textinput.Model
	provKeyInput    textinput.Model
	provModelInput  textinput.Model
	provFocus       int // 0=type, 1=name, 2=url, 3=key, 4=model
	testReport      *remote.ConfigCheckReport
}

// NewModel constructs the wizard model with defaults filled in.
func NewModel(opts Options) Model {
	if opts.Runner == nil {
		opts.Runner = remote.ExecSSHRunner{}
	}
	home, _ := os.UserHomeDir()
	if opts.SSHConfigPath == "" && home != "" {
		opts.SSHConfigPath = filepath.Join(home, ".ssh", "config")
	}
	if opts.LocalConfigPath == "" && home != "" {
		opts.LocalConfigPath = filepath.Join(home, ".config", "golemmus", "config.yaml")
	}

	initHost := strings.TrimSpace(opts.InitialHost)
	initUser := strings.TrimSpace(opts.InitialUser)
	initPort := opts.InitialPort
	if parsed, err := parseHostSpec(initHost); err == nil && parsed.Host != "" {
		initHost = parsed.Host
		if initUser == "" && parsed.User != "" {
			initUser = parsed.User
		}
		if initPort == 0 && parsed.Port > 0 {
			initPort = parsed.Port
		}
	}

	hostIn := textinput.New()
	hostIn.Placeholder = "devbox or devbox.example.com"
	hostIn.SetValue(initHost)
	hostIn.Focus()

	userIn := textinput.New()
	userIn.Placeholder = "optional (default from SSH config / current user)"
	userIn.SetValue(initUser)

	portIn := textinput.New()
	portIn.Placeholder = "optional (default 22)"
	if initPort > 0 {
		portIn.SetValue(strconv.Itoa(initPort))
	}

	presetIn := textinput.New()
	presetIn.Placeholder = "auto (from host)"
	presetIn.SetValue(strings.TrimSpace(opts.InitialPresetName))

	provName := textinput.New()
	provName.Placeholder = "openai"
	provName.SetValue("default")

	provURL := textinput.New()
	provURL.Placeholder = "https://api.openai.com/v1"

	provKey := textinput.New()
	provKey.Placeholder = "${OPENAI_API_KEY}"

	provModel := textinput.New()
	provModel.Placeholder = "gpt-4o"

	var localBytes []byte
	localExists := false
	if opts.LocalConfigPath != "" {
		if data, err := os.ReadFile(opts.LocalConfigPath); err == nil && len(bytesTrimSpace(data)) > 0 {
			localExists = true
			localBytes = data
		}
	}

	sp := spinner.New(spinner.WithSpinner(spinner.Dot))
	sp.Style = titleStyle

	return Model{
		opts:              opts,
		step:              stepTarget,
		spinner:           sp,
		width:             80,
		height:            24,
		sshHosts:          remote.ParseSSHConfigHosts(opts.SSHConfigPath),
		hostInput:         hostIn,
		userInput:         userIn,
		portInput:         portIn,
		presetInput:       presetIn,
		localConfigExists: localExists,
		localConfigBytes:  localBytes,
		provNameInput:     provName,
		provURLInput:      provURL,
		provKeyInput:      provKey,
		provModelInput:    provModel,
	}
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// Run launches the interactive setup wizard in alt-screen mode.
func Run(opts Options) error {
	p := tea.NewProgram(NewModel(opts), tea.WithAltScreen())
	finalModel, err := p.Run()
	if fm, ok := finalModel.(Model); ok {
		_ = fm.Close()
	}
	return err
}

// Close releases any temporary prepared binaries and cancels any in-flight
// install goroutine held by the model.
func (m *Model) Close() error {
	if m.installCancel != nil {
		m.installCancel()
		m.installCancel = nil
	}
	if m.prepared != nil {
		err := m.prepared.Close()
		m.prepared = nil
		return err
	}
	return nil
}

func (m Model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, m.spinner.Tick)
}

func (m Model) Step() step { return m.step }

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case probeDoneMsg:
		if msg.err != nil {
			if msg.prepared != nil {
				_ = msg.prepared.Close()
			}
			m.errMsg = msg.err.Error()
			m.step = stepTarget
			return m, nil
		}
		if m.prepared != nil {
			_ = m.prepared.Close()
		}
		m.probe = msg.probe
		m.prepared = msg.prepared
		var hubSHA, execSHA, clientSHA string
		if m.prepared != nil {
			hubSHA = m.prepared.HubSHA256
			execSHA = m.prepared.ExecutorSHA256
			clientSHA = m.prepared.ClientSHA256
		}
		m.compatStatus, m.compatReason = remote.CheckCompatibilityWithSHA256(msg.probe, m.opts.LocalVersion, m.opts.LocalCommit, hubSHA)
		m.execCompatStatus, m.execCompatReason = remote.CheckExecutorCompatibilityWithSHA256(msg.probe, formatLocalVersion(m.opts.LocalVersion, m.opts.LocalCommit), execSHA)
		m.clientCompatStatus, m.clientCompatReason = remote.CheckClientCompatibilityWithSHA256(msg.probe, formatLocalVersion(m.opts.LocalVersion, m.opts.LocalCommit), clientSHA)
		m.errMsg = ""
		m.step = stepBinaryReview
		return m, nil
	case installStageMsg:
		if m.step == stepInstalling {
			m.statusMsg = msg.stage
		}
		return m, waitForInstallEventCmd(m.installCh)
	case installUploadProgressMsg:
		if m.step == stepInstalling {
			p := msg.progress
			if p.Done {
				m.completedUploads = append(m.completedUploads, fmt.Sprintf("%s (%s)", p.Binary, formatByteCount(p.Total)))
				m.activeUpload = nil
			} else {
				m.activeUpload = &p
			}
		}
		return m, waitForInstallEventCmd(m.installCh)
	case installDoneMsg:
		m.installCh = nil
		if m.installCancel != nil {
			m.installCancel()
			m.installCancel = nil
		}
		m.activeUpload = nil
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			m.step = stepBinaryReview
			return m, nil
		}
		m.probe = msg.probe
		var hubSHA, execSHA, clientSHA string
		if m.prepared != nil {
			hubSHA = m.prepared.HubSHA256
			execSHA = m.prepared.ExecutorSHA256
			clientSHA = m.prepared.ClientSHA256
			_ = m.prepared.Close()
			m.prepared = nil
		}
		m.compatStatus, m.compatReason = remote.CheckCompatibilityWithSHA256(msg.probe, m.opts.LocalVersion, m.opts.LocalCommit, hubSHA)
		m.execCompatStatus, m.execCompatReason = remote.CheckExecutorCompatibilityWithSHA256(msg.probe, formatLocalVersion(m.opts.LocalVersion, m.opts.LocalCommit), execSHA)
		m.clientCompatStatus, m.clientCompatReason = remote.CheckClientCompatibilityWithSHA256(msg.probe, formatLocalVersion(m.opts.LocalVersion, m.opts.LocalCommit), clientSHA)
		m.shutdownWarning = msg.shutdownWarning
		m.errMsg = ""
		return m.enterConfigStep()
	case checkConfigDoneMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			m.step = stepConfigMissing
			m.menuCursor = 0
			return m, nil
		}
		m.existingReport = msg.report
		m.errMsg = ""
		if msg.report.Exists {
			m.step = stepConfigExisting
		} else {
			m.step = stepConfigMissing
		}
		m.menuCursor = 0
		return m, nil
	case readConfigDoneMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			m.step = stepConfigExisting
			return m, nil
		}
		m.candidateYAML = msg.data
		m.errMsg = ""
		m.step = stepProviderForm
		m.provFocus = 0
		m.syncProviderFocus()
		return m, nil
	case testProviderDoneMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			m.step = stepProviderResult
			m.testReport = nil
			m.menuCursor = 0
			return m, nil
		}
		m.testReport = msg.report
		m.errMsg = ""
		m.step = stepProviderResult
		m.menuCursor = 0
		return m, nil
	case writeConfigDoneMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			m.step = stepProviderResult
			return m, nil
		}
		m.errMsg = ""
		return m.enterSaveVerifyStep()
	case saveVerifyDoneMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
		} else {
			m.errMsg = ""
		}
		m.step = stepDone
		return m, nil
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			_ = m.Close()
			m.quitting = true
			return m, tea.Quit
		}
		return m.handleKey(msg)
	}
	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.step {
	case stepTarget:
		return m.handleTargetKey(msg)
	case stepBinaryReview:
		return m.handleBinaryReviewKey(msg)
	case stepConfigExisting:
		return m.handleConfigExistingKey(msg)
	case stepConfigMissing:
		return m.handleConfigMissingKey(msg)
	case stepProviderForm:
		return m.handleProviderFormKey(msg)
	case stepLocalCopyReview:
		return m.handleLocalCopyReviewKey(msg)
	case stepProviderResult:
		return m.handleProviderResultKey(msg)
	case stepDone:
		if msg.String() == "enter" || msg.String() == "q" || msg.String() == "esc" {
			_ = m.Close()
			m.quitting = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m Model) handleTargetKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	maxFocus := 3
	if len(m.sshHosts) > 0 {
		maxFocus = 4
	}
	switch msg.String() {
	case "esc":
		_ = m.Close()
		m.quitting = true
		return m, tea.Quit
	case "tab", "down":
		if m.targetFocus == 4 && len(m.sshHosts) > 0 && msg.String() == "down" {
			m.sshHostCursor = (m.sshHostCursor + 1) % len(m.sshHosts)
			return m, nil
		}
		m.targetFocus = (m.targetFocus + 1) % (maxFocus + 1)
		m.syncTargetFocus()
		return m, nil
	case "shift+tab", "up":
		if m.targetFocus == 4 && len(m.sshHosts) > 0 && msg.String() == "up" {
			m.sshHostCursor = (m.sshHostCursor - 1 + len(m.sshHosts)) % len(m.sshHosts)
			return m, nil
		}
		m.targetFocus = (m.targetFocus - 1 + maxFocus + 1) % (maxFocus + 1)
		m.syncTargetFocus()
		return m, nil
	case "enter":
		if m.targetFocus == 4 && len(m.sshHosts) > 0 {
			chosen := m.sshHosts[m.sshHostCursor]
			m.hostInput.SetValue(chosen)
			if strings.TrimSpace(m.presetInput.Value()) == "" {
				m.presetInput.SetValue(slugPreset(chosen))
			}
			m.targetFocus = 1
			m.syncTargetFocus()
			return m, nil
		}
		target, err := parseHostSpec(m.hostInput.Value())
		if err != nil {
			m.errMsg = err.Error()
			return m, nil
		}
		if explicitUser := strings.TrimSpace(m.userInput.Value()); explicitUser != "" {
			target.User = explicitUser
		}
		if explicitPortStr := strings.TrimSpace(m.portInput.Value()); explicitPortStr != "" {
			p, convErr := strconv.Atoi(explicitPortStr)
			if convErr != nil || p < 1 || p > 65535 {
				m.errMsg = fmt.Sprintf("invalid SSH port %q (must be 1-65535)", explicitPortStr)
				return m, nil
			}
			target.Port = p
		}
		if err := remote.ValidateTarget(target); err != nil {
			m.errMsg = err.Error()
			return m, nil
		}
		preset := strings.TrimSpace(m.presetInput.Value())
		if preset == "" {
			preset = slugPreset(target.Host)
		}
		if err := config.ValidateRemotePresetName(preset); err != nil {
			m.errMsg = err.Error()
			return m, nil
		}
		m.target = target
		m.presetName = preset
		m.errMsg = ""
		m.step = stepProbing
		return m, m.runProbeCmd()
	}

	var cmd tea.Cmd
	switch m.targetFocus {
	case 0:
		m.hostInput, cmd = m.hostInput.Update(msg)
	case 1:
		m.userInput, cmd = m.userInput.Update(msg)
	case 2:
		m.portInput, cmd = m.portInput.Update(msg)
	case 3:
		m.presetInput, cmd = m.presetInput.Update(msg)
	}
	return m, cmd
}

func (m *Model) syncTargetFocus() {
	m.hostInput.Blur()
	m.userInput.Blur()
	m.portInput.Blur()
	m.presetInput.Blur()
	switch m.targetFocus {
	case 0:
		m.hostInput.Focus()
	case 1:
		m.userInput.Focus()
	case 2:
		m.portInput.Focus()
	case 3:
		m.presetInput.Focus()
	}
}

func (m Model) binariesUpToDate() bool {
	return m.compatStatus == remote.CompatUpToDate &&
		m.execCompatStatus == remote.CompatUpToDate &&
		m.clientCompatStatus == remote.CompatUpToDate
}

func formatLocalVersion(ver, commit string) string {
	ver = strings.TrimSpace(ver)
	commit = strings.TrimSpace(commit)
	switch {
	case ver != "" && commit != "":
		return fmt.Sprintf("%s (%s)", ver, commit)
	case ver != "":
		return ver
	case commit != "":
		return commit
	default:
		return "dev"
	}
}

func (m Model) handleBinaryReviewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.step = stepTarget
		m.errMsg = ""
		return m, nil
	case "enter":
		if m.binariesUpToDate() {
			return m.enterConfigStep()
		}
		m.step = stepInstalling
		m.statusMsg = "Installing/updating golemmus, golemmus-hub, and golemmus-executor..."
		m.errMsg = ""
		m.completedUploads = nil
		m.activeUpload = nil
		cmd := m.runInstallCmd()
		return m, cmd
	case "s":
		if m.compatStatus == remote.CompatOutdated || m.compatStatus == remote.CompatUpToDate {
			return m.enterConfigStep()
		}
		m.errMsg = "Cannot skip install: remote golemmus-hub is missing or incompatible"
		return m, nil
	}
	return m, nil
}

func (m Model) enterConfigStep() (tea.Model, tea.Cmd) {
	if m.probe != nil && m.probe.ConfigExists {
		m.step = stepCheckingConfig
		return m, m.runCheckConfigCmd()
	}
	m.step = stepConfigMissing
	m.menuCursor = 0
	return m, nil
}

func (m Model) handleConfigExistingKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	const itemCount = 3
	switch msg.String() {
	case "up", "k":
		m.menuCursor = (m.menuCursor - 1 + itemCount) % itemCount
	case "down", "j":
		m.menuCursor = (m.menuCursor + 1) % itemCount
	case "esc":
		m.step = stepBinaryReview
	case "enter":
		switch m.menuCursor {
		case 0: // Keep existing config
			return m.enterSaveVerifyStep()
		case 1: // Add / configure a provider
			if len(m.candidateYAML) > 0 {
				m.step = stepProviderForm
				m.provFocus = 0
				m.syncProviderFocus()
				return m, nil
			}
			m.step = stepLoadingExistingConfig
			m.errMsg = ""
			return m, m.runReadRemoteConfigCmd()
		case 2: // Re-test
			m.step = stepCheckingConfig
			return m, m.runCheckConfigCmd()
		}
	}
	return m, nil
}

func (m Model) missingConfigOptions() []string {
	opts := []string{"Configure a provider from scratch"}
	if m.localConfigExists {
		opts = append(opts, "Copy from local config.yaml (optional)")
	}
	opts = append(opts, "Skip for now")
	return opts
}

func (m Model) handleConfigMissingKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	options := m.missingConfigOptions()
	switch msg.String() {
	case "up", "k":
		m.menuCursor = (m.menuCursor - 1 + len(options)) % len(options)
	case "down", "j":
		m.menuCursor = (m.menuCursor + 1) % len(options)
	case "esc":
		m.step = stepBinaryReview
	case "enter":
		choice := options[m.menuCursor]
		switch {
		case strings.HasPrefix(choice, "Configure"):
			m.step = stepProviderForm
			m.provFocus = 0
			m.syncProviderFocus()
		case strings.HasPrefix(choice, "Copy from local"):
			m.candidateYAML = append([]byte(nil), m.localConfigBytes...)
			m.step = stepLocalCopyReview
		default: // Skip for now
			return m.enterSaveVerifyStep()
		}
	}
	return m, nil
}

func (m Model) handleProviderFormKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		if m.probe != nil && m.probe.ConfigExists {
			m.step = stepConfigExisting
		} else {
			m.step = stepConfigMissing
		}
		m.errMsg = ""
		return m, nil
	case "tab", "down":
		m.provFocus = (m.provFocus + 1) % 5
		m.syncProviderFocus()
		return m, nil
	case "shift+tab", "up":
		m.provFocus = (m.provFocus - 1 + 5) % 5
		m.syncProviderFocus()
		return m, nil
	case "left":
		if m.provFocus == 0 {
			m.providerTypeIdx = (m.providerTypeIdx - 1 + len(providerTypes)) % len(providerTypes)
			return m, nil
		}
	case "right":
		if m.provFocus == 0 {
			m.providerTypeIdx = (m.providerTypeIdx + 1) % len(providerTypes)
			return m, nil
		}
	case "enter":
		name := strings.TrimSpace(m.provNameInput.Value())
		if name == "" {
			m.errMsg = "Provider name is required"
			return m, nil
		}
		baseURL := strings.TrimSpace(m.provURLInput.Value())
		if baseURL == "" {
			m.errMsg = "Base URL is required"
			return m, nil
		}
		base := m.candidateYAML
		if len(base) == 0 {
			base = []byte("default_provider: \"\"\n")
		}
		updated, err := config.UpsertProviderBytes(base, name, provider.ProviderConfig{
			Name:    name,
			Type:    providerTypes[m.providerTypeIdx],
			BaseURL: baseURL,
			APIKey:  strings.TrimSpace(m.provKeyInput.Value()),
			Model:   strings.TrimSpace(m.provModelInput.Value()),
		})
		if err != nil {
			m.errMsg = err.Error()
			return m, nil
		}
		m.candidateYAML = updated
		m.errMsg = ""
		m.step = stepTestingProvider
		return m, m.runTestProviderCmd()
	}

	var cmd tea.Cmd
	switch m.provFocus {
	case 1:
		m.provNameInput, cmd = m.provNameInput.Update(msg)
	case 2:
		m.provURLInput, cmd = m.provURLInput.Update(msg)
	case 3:
		m.provKeyInput, cmd = m.provKeyInput.Update(msg)
	case 4:
		m.provModelInput, cmd = m.provModelInput.Update(msg)
	}
	return m, cmd
}

func (m *Model) syncProviderFocus() {
	m.provNameInput.Blur()
	m.provURLInput.Blur()
	m.provKeyInput.Blur()
	m.provModelInput.Blur()
	switch m.provFocus {
	case 1:
		m.provNameInput.Focus()
	case 2:
		m.provURLInput.Focus()
	case 3:
		m.provKeyInput.Focus()
	case 4:
		m.provModelInput.Focus()
	}
}

func (m Model) handleLocalCopyReviewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.step = stepConfigMissing
		m.candidateYAML = nil
		return m, nil
	case "enter":
		m.step = stepTestingProvider
		return m, m.runTestProviderCmd()
	}
	return m, nil
}

func (m Model) handleProviderResultKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "enter":
		m.step = stepWritingConfig
		return m, m.runWriteConfigCmd()
	case "e":
		m.step = stepProviderForm
		m.provFocus = 1
		m.syncProviderFocus()
		return m, nil
	case "s":
		return m.enterSaveVerifyStep()
	case "esc":
		if m.probe != nil && m.probe.ConfigExists {
			m.step = stepConfigExisting
		} else {
			m.step = stepConfigMissing
		}
		return m, nil
	}
	return m, nil
}

func (m Model) enterSaveVerifyStep() (tea.Model, tea.Cmd) {
	m.step = stepSavingVerify
	return m, m.runSaveVerifyCmd()
}

func (m Model) runProbeCmd() tea.Cmd {
	runner := m.opts.Runner
	target := m.target
	installOpts := remote.InstallOptions{
		LocalHubPath:           m.opts.LocalHubPath,
		LocalExecutorPath:      m.opts.LocalExecutorPath,
		LocalClientPath:        m.opts.LocalClientPath,
		LocalSourceDir:         m.opts.LocalSourceDir,
		LocalVersion:           m.opts.LocalVersion,
		LocalCommit:            m.opts.LocalCommit,
		CrossCompileFn:         m.opts.CrossCompileFn,
		CrossCompileExecutorFn: m.opts.CrossCompileExecutorFn,
		CrossCompileClientFn:   m.opts.CrossCompileClientFn,
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		probe, err := remote.ProbeRemote(ctx, runner, target)
		cancel()
		if err != nil {
			return probeDoneMsg{err: err}
		}
		prepCtx, cancelPrep := context.WithTimeout(context.Background(), 2*time.Minute)
		prepared, prepErr := remote.PrepareRemoteCheck(prepCtx, probe, installOpts)
		cancelPrep()
		if prepErr != nil {
			return probeDoneMsg{probe: probe, err: prepErr}
		}
		return probeDoneMsg{probe: probe, prepared: prepared}
	}
}

func waitForInstallEventCmd(ch <-chan tea.Msg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func (m *Model) runInstallCmd() tea.Cmd {
	if m.installCancel != nil {
		m.installCancel()
		m.installCancel = nil
	}
	skipHub := m.compatStatus == remote.CompatUpToDate
	skipExec := m.execCompatStatus == remote.CompatUpToDate
	skipClient := m.clientCompatStatus == remote.CompatUpToDate
	uploadCount := 0
	if !skipHub {
		uploadCount++
	}
	if !skipExec {
		uploadCount++
	}
	if !skipClient {
		uploadCount++
	}
	if uploadCount == 0 {
		uploadCount = 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(uploadCount)*3*time.Minute)
	ch := make(chan tea.Msg, 64)
	m.installCh = ch
	m.installCancel = cancel

	runner := m.opts.Runner
	target := m.target
	probe := m.probe
	presetName := m.presetName
	var prepHub, prepExec, prepClient string
	if m.prepared != nil {
		prepHub = m.prepared.HubPath
		prepExec = m.prepared.ExecutorPath
		prepClient = m.prepared.ClientPath
	}

	// sendNonBlocking drops stale intermediate frames if the UI hasn't drained yet.
	sendNonBlocking := func(msg tea.Msg) {
		select {
		case ch <- msg:
		default:
		}
	}
	// sendLatest ensures important transitions (stage, Verifying, Done, installDoneMsg)
	// are always enqueued without ever blocking the install goroutine, even if the UI
	// has stopped draining ch. Safe because this goroutine is the sole producer.
	sendLatest := func(msg tea.Msg) {
		select {
		case ch <- msg:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- msg:
		default:
		}
	}

	opts := remote.InstallOptions{
		LocalHubPath:           m.opts.LocalHubPath,
		LocalExecutorPath:      m.opts.LocalExecutorPath,
		LocalClientPath:        m.opts.LocalClientPath,
		PreparedHubPath:        prepHub,
		PreparedExecutorPath:   prepExec,
		PreparedClientPath:     prepClient,
		LocalSourceDir:         m.opts.LocalSourceDir,
		LocalVersion:           m.opts.LocalVersion,
		LocalCommit:            m.opts.LocalCommit,
		CrossCompileFn:         m.opts.CrossCompileFn,
		CrossCompileExecutorFn: m.opts.CrossCompileExecutorFn,
		CrossCompileClientFn:   m.opts.CrossCompileClientFn,
		SkipHub:                skipHub,
		SkipExecutor:           skipExec,
		SkipClient:             skipClient,
		Progress: func(stage string) {
			sendLatest(installStageMsg{stage: stage})
		},
		UploadProgress: func(p remote.UploadProgress) {
			if p.Verifying || p.Done {
				sendLatest(installUploadProgressMsg{progress: p})
				return
			}
			sendNonBlocking(installUploadProgressMsg{progress: p})
		},
	}

	go func() {
		defer cancel()
		defer close(ch)
		after, err := remote.InstallOrUpdateRemoteBinaries(ctx, runner, target, probe, opts)
		if err != nil {
			sendLatest(installDoneMsg{probe: after, err: err})
			return
		}
		var shutdownWarning string
		if !skipHub {
			if rep, shutErr := remote.ShutdownRemoteDaemon(ctx, runner, target, after.BinaryPath, false); shutErr == nil && rep != nil && rep.Busy {
				shutdownWarning = fmt.Sprintf("Remote daemon has %d active session(s) and was not restarted; run 'golemmus hub update %s --force' to restart it.", rep.BusySessions, presetName)
			}
		}
		sendLatest(installDoneMsg{probe: after, shutdownWarning: shutdownWarning})
	}()

	return waitForInstallEventCmd(ch)
}

func (m Model) runReadRemoteConfigCmd() tea.Cmd {
	runner := m.opts.Runner
	target := m.target
	cfgPath := ""
	if m.probe != nil {
		cfgPath = m.probe.ConfigPath
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		data, err := remote.ReadRemoteConfig(ctx, runner, target, cfgPath)
		return readConfigDoneMsg{data: data, err: err}
	}
}

func (m Model) runCheckConfigCmd() tea.Cmd {
	runner := m.opts.Runner
	target := m.target
	binPath := ""
	if m.probe != nil {
		binPath = m.probe.BinaryPath
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rep, err := remote.CheckRemoteConfig(ctx, runner, target, binPath)
		return checkConfigDoneMsg{report: rep, err: err}
	}
}

func (m Model) runTestProviderCmd() tea.Cmd {
	runner := m.opts.Runner
	target := m.target
	binPath := ""
	if m.probe != nil {
		binPath = m.probe.BinaryPath
	}
	yamlBytes := append([]byte(nil), m.candidateYAML...)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rep, err := remote.TestRemoteProvider(ctx, runner, target, binPath, yamlBytes)
		return testProviderDoneMsg{report: rep, err: err}
	}
}

func (m Model) runWriteConfigCmd() tea.Cmd {
	runner := m.opts.Runner
	target := m.target
	cfgPath := ""
	if m.probe != nil {
		cfgPath = m.probe.ConfigPath
	}
	yamlBytes := append([]byte(nil), m.candidateYAML...)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := remote.WriteRemoteConfig(ctx, runner, target, cfgPath, yamlBytes)
		return writeConfigDoneMsg{err: err}
	}
}

func (m Model) runSaveVerifyCmd() tea.Cmd {
	runner := m.opts.Runner
	target := m.target
	preset := m.presetName
	localCfgPath := m.opts.LocalConfigPath
	binPath := ""
	if m.probe != nil {
		binPath = m.probe.BinaryPath
	}
	return func() tea.Msg {
		err := config.UpsertHubRemoteFile(localCfgPath, preset, config.HubRemoteConfig{
			Host:    target.Host,
			User:    target.User,
			Port:    target.Port,
			KeyFile: target.KeyFile,
		})
		if err != nil {
			return saveVerifyDoneMsg{err: fmt.Errorf("save local preset: %w", err)}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := remote.VerifyBridgePing(ctx, runner, target, binPath); err != nil {
			return saveVerifyDoneMsg{err: fmt.Errorf("preset saved, but bridge verification failed: %w", err)}
		}
		return saveVerifyDoneMsg{}
	}
}

func (m Model) View() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("Go Lemmus — Remote Hub Setup"))
	b.WriteString("\n\n")

	if m.errMsg != "" {
		b.WriteString(errStyle.Render("Error: " + m.errMsg))
		b.WriteString("\n\n")
	}

	switch m.step {
	case stepTarget:
		b.WriteString("Step 1/4 — Target Host & Preset\n\n")
		b.WriteString("SSH Host:     " + m.hostInput.View() + "\n")
		b.WriteString("SSH User:     " + m.userInput.View() + "\n")
		b.WriteString("SSH Port:     " + m.portInput.View() + "\n")
		b.WriteString("Preset Name:  " + m.presetInput.View() + "\n")
		if len(m.sshHosts) > 0 {
			b.WriteString("\n" + mutedStyle.Render("Hosts from ~/.ssh/config (Tab to pick):") + "\n")
			limit := min(len(m.sshHosts), 6)
			for i := 0; i < limit; i++ {
				line := "  " + m.sshHosts[i]
				if m.targetFocus == 4 && i == m.sshHostCursor {
					line = selStyle.Render("> " + m.sshHosts[i])
				}
				b.WriteString(line + "\n")
			}
		}
		b.WriteString("\n" + mutedStyle.Render("Tab switch field · Enter continue · Esc quit"))

	case stepProbing:
		b.WriteString(fmt.Sprintf("%s Probing remote host %s...\n", m.spinner.View(), m.target.Host))

	case stepBinaryReview:
		b.WriteString("Step 2/4 — Remote Binary Check\n\n")
		if m.probe != nil {
			b.WriteString(fmt.Sprintf("Host:         %s (%s/%s)\n", m.target.Host, m.probe.OS, m.probe.GoArch))
			b.WriteString(fmt.Sprintf("Install Dir:  %s\n", m.probe.BinDir))
			b.WriteString(fmt.Sprintf("Client:       %s — %s\n", m.clientCompatStatus, m.clientCompatReason))
			b.WriteString(fmt.Sprintf("Hub:          %s — %s\n", m.compatStatus, m.compatReason))
			b.WriteString(fmt.Sprintf("Executor:     %s — %s\n", m.execCompatStatus, m.execCompatReason))
			if m.prepared != nil && m.prepared.SHA256Notice != "" {
				b.WriteString(mutedStyle.Render("Note: "+m.prepared.SHA256Notice) + "\n")
			}
		}
		b.WriteString("\n")
		if m.binariesUpToDate() {
			b.WriteString(okStyle.Render("Enter continue to config check"))
		} else {
			b.WriteString(mutedStyle.Render("Enter install/update golemmus, golemmus-hub & golemmus-executor · Esc back"))
		}

	case stepInstalling:
		b.WriteString(fmt.Sprintf("%s %s\n", m.spinner.View(), m.statusMsg))
		if len(m.completedUploads) > 0 {
			b.WriteString("\n")
			for _, item := range m.completedUploads {
				b.WriteString(okStyle.Render("  ✓ "+item) + "\n")
			}
		}
		if m.activeUpload != nil {
			b.WriteString("\n")
			b.WriteString(renderUploadProgressBar(*m.activeUpload, m.width) + "\n")
		}

	case stepCheckingConfig:
		b.WriteString(fmt.Sprintf("%s Checking remote config and testing providers on %s...\n", m.spinner.View(), m.target.Host))

	case stepLoadingExistingConfig:
		b.WriteString(fmt.Sprintf("%s Loading existing remote config from %s...\n", m.spinner.View(), m.target.Host))

	case stepConfigExisting:
		b.WriteString("Step 3/4 — Remote Config Found\n\n")
		if m.existingReport != nil {
			b.WriteString(fmt.Sprintf("Path: %s\n\n", m.existingReport.Path))
			renderProviderResults(&b, m.existingReport)
		}
		b.WriteString("\n")
		items := []string{"Keep existing config and continue", "Add / configure a provider", "Re-test remote config"}
		for i, item := range items {
			if i == m.menuCursor {
				b.WriteString(selStyle.Render("> "+item) + "\n")
			} else {
				b.WriteString("  " + item + "\n")
			}
		}
		b.WriteString("\n" + mutedStyle.Render("↑/↓ select · Enter confirm · Esc back"))

	case stepConfigMissing:
		b.WriteString("Step 3/4 — Remote Config Not Found\n\n")
		if m.probe != nil {
			b.WriteString(fmt.Sprintf("No config found at %s\n\n", m.probe.ConfigPath))
		}
		for i, item := range m.missingConfigOptions() {
			if i == m.menuCursor {
				b.WriteString(selStyle.Render("> "+item) + "\n")
			} else {
				b.WriteString("  " + item + "\n")
			}
		}
		b.WriteString("\n" + mutedStyle.Render("↑/↓ select · Enter confirm · Esc back"))

	case stepProviderForm:
		b.WriteString("Step 3/4 — Configure Provider (tested on remote host)\n\n")
		typeLine := fmt.Sprintf("< %s >", providerTypes[m.providerTypeIdx])
		if m.provFocus == 0 {
			typeLine = selStyle.Render(typeLine)
		}
		b.WriteString("Provider Type: " + typeLine + "\n")
		b.WriteString("Name:          " + m.provNameInput.View() + "\n")
		b.WriteString("Base URL:      " + m.provURLInput.View() + "\n")
		b.WriteString("API Key:       " + m.provKeyInput.View() + "\n")
		b.WriteString("Default Model: " + m.provModelInput.View() + "\n")
		b.WriteString("\n" + mutedStyle.Render("←/→ type · Tab next field · Enter test remotely · Esc back"))

	case stepLocalCopyReview:
		b.WriteString("Step 3/4 — Review Optional Copy from Local config.yaml\n\n")
		if cfg, err := config.ParseBytes(m.localConfigBytes); err == nil {
			keys := make([]string, 0, len(cfg.Providers))
			for k := range cfg.Providers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString(fmt.Sprintf("Local config (%s) defines %d provider(s): %s\n", m.opts.LocalConfigPath, len(keys), strings.Join(keys, ", ")))
		}
		b.WriteString("\n" + mutedStyle.Render("Enter test these providers from the remote host · Esc back"))

	case stepTestingProvider:
		b.WriteString(fmt.Sprintf("%s Testing provider connectivity from %s...\n", m.spinner.View(), m.target.Host))

	case stepProviderResult:
		b.WriteString("Step 3/4 — Remote Provider Test Results\n\n")
		if m.testReport != nil {
			renderProviderResults(&b, m.testReport)
		}
		b.WriteString("\n" + mutedStyle.Render("Enter write config to remote & continue · e edit & re-test · s skip writing"))

	case stepWritingConfig:
		b.WriteString(fmt.Sprintf("%s Writing remote config (0600)...\n", m.spinner.View()))

	case stepSavingVerify:
		b.WriteString(fmt.Sprintf("%s Saving preset %q and verifying SSH bridge...\n", m.spinner.View(), m.presetName))

	case stepDone:
		b.WriteString("Step 4/4 — Setup Complete\n\n")
		if m.errMsg == "" {
			b.WriteString(okStyle.Render("Remote hub is configured and verified!") + "\n\n")
		}
		if m.shutdownWarning != "" {
			b.WriteString(mutedStyle.Render("Note: "+m.shutdownWarning) + "\n\n")
		}
		b.WriteString(fmt.Sprintf("Connect anytime with:\n  golemmus tui --hub %s\n", m.presetName))
		b.WriteString(mutedStyle.Render("  (pass --dir <remote-path> to skip the directory browser)") + "\n")
		b.WriteString("\n" + mutedStyle.Render("Press Enter or q to exit"))
	}

	return b.String()
}

func renderProviderResults(b *strings.Builder, rep *remote.ConfigCheckReport) {
	if rep.Error != "" {
		b.WriteString(errStyle.Render("Config error: "+rep.Error) + "\n")
		return
	}
	for _, p := range rep.Providers {
		if p.OK {
			sample := ""
			if len(p.SampleModels) > 0 {
				sample = " (" + strings.Join(p.SampleModels, ", ") + ")"
			}
			b.WriteString(okStyle.Render(fmt.Sprintf("  ✓ %s [%s]: %d models%s", p.Name, p.Type, p.ModelsCount, sample)) + "\n")
		} else {
			b.WriteString(errStyle.Render(fmt.Sprintf("  ✗ %s [%s]: %s", p.Name, p.Type, p.Error)) + "\n")
		}
	}
}

func parseHostSpec(raw string) (remote.Target, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return remote.Target{}, fmt.Errorf("SSH host is required")
	}
	var user string
	if at := strings.IndexByte(s, '@'); at >= 0 {
		user = s[:at]
		s = s[at+1:]
	}
	if s == "" {
		return remote.Target{}, fmt.Errorf("SSH host is required")
	}
	var port int
	switch {
	case strings.HasPrefix(s, "["):
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return remote.Target{}, fmt.Errorf("invalid SSH host %q: missing closing ']'", raw)
		}
		host := s[1:end]
		if host == "" {
			return remote.Target{}, fmt.Errorf("SSH host is required")
		}
		rest := s[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return remote.Target{}, fmt.Errorf("invalid SSH host %q", raw)
			}
			portStr := rest[1:]
			p, err := strconv.Atoi(portStr)
			if err != nil || p < 1 || p > 65535 {
				return remote.Target{}, fmt.Errorf("invalid SSH port %q", portStr)
			}
			port = p
		}
		s = host
	case strings.Count(s, ":") == 1:
		colon := strings.LastIndexByte(s, ':')
		portStr := s[colon+1:]
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return remote.Target{}, fmt.Errorf("invalid SSH port %q", portStr)
		}
		port = p
		s = s[:colon]
	}
	return remote.Target{Host: s, User: user, Port: port}, nil
}

func slugPreset(host string) string {
	s := strings.ToLower(strings.TrimSpace(host))
	if dot := strings.IndexByte(s, '.'); dot > 0 {
		s = s[:dot]
	}
	s = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, s)
	s = strings.TrimLeft(s, "-_.")
	s = strings.TrimRight(s, "-")
	if len(s) > 64 {
		s = s[:64]
	}
	if s == "" || config.ValidateRemotePresetName(s) != nil {
		return "remote"
	}
	return s
}

func renderUploadProgressBar(p remote.UploadProgress, termWidth int) string {
	var pct float64
	if p.Total <= 0 {
		if p.Done || p.Verifying {
			pct = 100.0
		}
	} else {
		pct = float64(p.Sent) * 100.0 / float64(p.Total)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
	}

	barWidth := 24
	if termWidth > 0 && termWidth < 64 {
		barWidth = termWidth - 36
		if barWidth < 10 {
			barWidth = 10
		}
		if barWidth > 24 {
			barWidth = 24
		}
	}
	filled := int(math.Round(pct / 100.0 * float64(barWidth)))
	if filled < 0 {
		filled = 0
	}
	if filled > barWidth {
		filled = barWidth
	}
	bar := "[" + titleStyle.Render(strings.Repeat("█", filled)) + mutedStyle.Render(strings.Repeat("░", barWidth-filled)) + "]"
	sizes := formatUploadSizePair(p.Sent, p.Total)

	var detail string
	switch {
	case p.Verifying:
		detail = mutedStyle.Render("verifying...")
	default:
		if rate := formatByteRate(p.Sent, p.Elapsed); rate != "" {
			detail = mutedStyle.Render(rate)
		}
	}

	if termWidth > 0 && termWidth < 55 {
		line1 := fmt.Sprintf("  %s %s %5.1f%%", p.Binary, bar, pct)
		line2 := "    " + sizes
		if detail != "" {
			line2 += "  " + detail
		}
		return line1 + "\n" + line2
	}
	line := fmt.Sprintf("  %-17s %s %5.1f%%  %s", p.Binary, bar, pct, sizes)
	if detail != "" {
		line += "  " + detail
	}
	return line
}

func formatByteCount(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n < kib:
		return fmt.Sprintf("%d B", n)
	case n < mib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	case n < gib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	default:
		return fmt.Sprintf("%.2f GiB", float64(n)/gib)
	}
}

func formatUploadSizePair(sent, total int64) string {
	if sent < 0 {
		sent = 0
	}
	if total <= 0 {
		return formatByteCount(sent)
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case total < kib:
		return fmt.Sprintf("%d / %d B", sent, total)
	case total < mib:
		return fmt.Sprintf("%.1f / %.1f KiB", float64(sent)/kib, float64(total)/kib)
	case total < gib:
		return fmt.Sprintf("%.1f / %.1f MiB", float64(sent)/mib, float64(total)/mib)
	default:
		return fmt.Sprintf("%.2f / %.2f GiB", float64(sent)/gib, float64(total)/gib)
	}
}

func formatByteRate(bytes int64, elapsed time.Duration) string {
	if bytes <= 0 || elapsed <= 0 {
		return ""
	}
	bps := float64(bytes) / elapsed.Seconds()
	const (
		kib = 1024.0
		mib = 1024.0 * kib
		gib = 1024.0 * mib
	)
	switch {
	case bps < kib:
		return fmt.Sprintf("%.0f B/s", bps)
	case bps < mib:
		return fmt.Sprintf("%.1f KiB/s", bps/kib)
	case bps < gib:
		return fmt.Sprintf("%.1f MiB/s", bps/mib)
	default:
		return fmt.Sprintf("%.2f GiB/s", bps/gib)
	}
}
