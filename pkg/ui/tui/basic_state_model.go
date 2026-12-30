package tui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type AgentClient interface {
	Send(*agent.Request) error
	Subscribe() (<-chan *agent.Event, func())
	Terminate()
}

type BasicStateModel struct {
	GlobalState
	Focus                     BasicStateFocus
	InputBox                  component.InputBoxCompModel
	OutputBox                 component.OutputBoxCompModel
	ModelSelector             component.ModelSelectorModel
	SettingsPalette           component.SettingsPaletteModel
	ExecutorsPopup            component.ExecutorsPopupModel
	SessionBrowser            component.SessionBrowserModel
	DirBrowser                component.DirBrowserModel
	SessionLoading            component.SessionLoadingModel
	RewindPicker              component.RewindPickerModel
	QueueOverlay              component.QueueOverlayModel
	QueueOverlayVisible       bool
	ContextPanel              component.ContextPanelCompModel
	InspectPanel              component.InspectPanelModel
	ShortcutHelp              component.ShortcutHelpModel
	RenamePrompt              component.RenamePromptModel
	StatusText                string
	APIStatusText             string
	statusActive              bool
	statusSpinner             spinner.Model
	peekToken                 string
	peekColor                 int
	StopConfirmationUntil     time.Time
	BackgroundDrawerOpen      bool
	BackgroundDrawerIndex     int
	BackgroundDrawerTab       backgroundDrawerTab
	BackgroundDrawerShowEnded bool
	ModelSelectorVisible      bool
	SettingsPaletteVisible    bool
	ExecutorsPopupVisible     bool
	SessionBrowserVisible     bool
	sessionBrowserBackToDir   bool
	SessionLoadingVisible     bool
	sessionLoadingSeq         uint64
	DirBrowserVisible         bool
	dirBrowserSwitchInFlight  bool
	pendingDirResume          bool
	pendingDirInitialMessage  string
	pendingDirWarning         string
	RewindPickerVisible       bool
	ContextPanelVisible       bool
	InspectPanelVisible       bool
	ShortcutHelpVisible       bool
	RenamePromptVisible       bool
	executorFlow              *executorFlowState
	sessionSandbox            *wire.SandboxSessionStateInfo
	CommandsLoaded            bool
	SkillsLoaded              bool
	Selection                 *agent.SelectionRequest
	PromptHistoryIndex        int
	PromptHistoryDraft        string
	paletteSavedDraft         string
	paletteSaveActive         bool
	quitConfirmShortcut       string
	quitConfirmUntil          time.Time
	modelInspectSeq           uint64
	commandsLoadSeq           uint64
	skillsLoadSeq             uint64
	pendingInitCmds           []tea.Cmd
	mainBufferTailCache       *component.TranscriptRenderCache
	outputBoxDirty            bool
}

const stopConfirmationWindow = 2 * time.Second
const quitConfirmWindow = 2 * time.Second
const quitConfirmRunningWindow = 5 * time.Second
const sessionLoadingTickInterval = 80 * time.Millisecond

type sessionLoadingTickMsg struct {
	seq uint64
}

func sessionLoadingTickCmd(seq uint64) tea.Cmd {
	return tea.Tick(sessionLoadingTickInterval, func(time.Time) tea.Msg {
		return sessionLoadingTickMsg{seq: seq}
	})
}
const tuiSettingsCommand = agent.CommandName("settings")
const tuiExecutorsCommand = agent.CommandName("executors")
const tuiSessionsCommand = agent.CommandName("sessions")
const tuiChdirCommand = agent.CommandName("chdir")
const tuiRewindCommand = agent.CommandName("rewind")
const tuiPauseCommand = agent.CommandName("pause")
const tuiUnpauseCommand = agent.CommandName("unpause")

type hubPauseResultMsg struct {
	status agent.PauseStatus
	err    error
}

type agentCommandsLoadedMsg struct {
	sessionID string
	seq       uint64
	commands  []agent.CommandInfo
}

type inputSkillsLoadedMsg struct {
	sessionID string
	seq       uint64
	skills    []agent.SkillInspectionEntry
}

type hubBackgroundOpResultMsg struct {
	handled bool
}
const tuiFastForwardCommand = agent.CommandName("fast-forward")
const tuiRenameCommand = agent.CommandName("rename")
const tuiPairCommand = agent.CommandName("pair")
const tuiContextCommand = agent.CommandName("context")
const tuiSkillsCommand = agent.CommandName("skills")
const tuiToolsCommand = agent.CommandName("tools")
const tuiQueueCommand = agent.CommandName("queue")
const tuiUsersCommand = agent.CommandName("users")
const tuiStatusCommand = agent.CommandName("status")
const tuiQueuePauseCommand = agent.CommandName("queue_pause")
const tuiQueueUnpauseCommand = agent.CommandName("queue_unpause")

type BasicStateFocus int

const (
	FocusNone BasicStateFocus = iota
	FocusInputBox
	FocusModelSelector
	FocusSettingsPalette
	FocusExecutorsPopup
	FocusSessionBrowser
	FocusDirBrowser
	FocusRewindPicker
	FocusBackgroundDrawer
	FocusContextPanel
	FocusInspectPanel
	FocusQueueOverlay
	FocusShortcutHelp
	FocusRenamePrompt
)

type contextUsageClient interface {
	ContextUsage(ctx context.Context) (agent.ContextUsageSnapshot, error)
}

type contextUsageLoadedMsg struct {
	usage      agent.ContextUsageSnapshot
	speedStats *agent.SpeedStats
	err        error
}

type modelInfoClient interface {
	ModelInfo(ctx context.Context, providerKey, modelID string) (agent.ModelDetails, error)
}

type modelInfoLoadedMsg struct {
	seq      uint64
	optionID string
	details  agent.ModelDetails
}

type hubModeSavedMsg struct {
	mode string
	err  error
}

var (
	defaultEnterKeyModeMu sync.RWMutex
	defaultEnterKeyMode   = component.EnterKeyModeSubmit

	defaultHubLifecycleMu sync.RWMutex
	defaultHubMode        = config.HubModeSemiPersistent
	defaultHubExternal    bool
	defaultSaveHubMode    func(string) error
)

// SetHubLifecycleConfig configures the active hub lifecycle mode, whether the
// hub is an explicit external --hub daemon, and the persistence callback for
// toggling Hub Mode in /settings.
func SetHubLifecycleConfig(mode string, external bool, saveFn func(string) error) {
	switch mode {
	case config.HubModeEphemeral, config.HubModePersistent:
	default:
		mode = config.HubModeSemiPersistent
	}
	defaultHubLifecycleMu.Lock()
	defaultHubMode = mode
	defaultHubExternal = external
	defaultSaveHubMode = saveFn
	defaultHubLifecycleMu.Unlock()
}

func configuredHubLifecycle() (mode string, external bool, saveFn func(string) error) {
	defaultHubLifecycleMu.RLock()
	defer defaultHubLifecycleMu.RUnlock()
	return defaultHubMode, defaultHubExternal, defaultSaveHubMode
}

// SetDefaultEnterKeyMode sets the config-derived mode used before persisted DB settings load.
func SetDefaultEnterKeyMode(mode string) {
	if mode != string(component.EnterKeyModeSubmit) && mode != string(component.EnterKeyModeNewline) {
		return
	}
	defaultEnterKeyModeMu.Lock()
	defaultEnterKeyMode = component.EnterKeyMode(mode)
	defaultEnterKeyModeMu.Unlock()
}

func configuredDefaultEnterKeyMode() component.EnterKeyMode {
	defaultEnterKeyModeMu.RLock()
	defer defaultEnterKeyModeMu.RUnlock()
	return defaultEnterKeyMode
}

type initialPromptMsg struct {
	content string
}

const maxAgentEventBatchSize = 64

type agentEventMsg struct {
	event  *agent.Event
	events <-chan *agent.Event
	err    error
}

type agentEventBatchMsg struct {
	batch  []*agent.Event
	events <-chan *agent.Event
	closed bool
}

func isCoalescableStreamDelta(ev *agent.Event) bool {
	if ev == nil {
		return false
	}
	if ev.Kind != "" && ev.Kind != agent.EventKindTurn {
		return false
	}
	if ev.End || ev.ToolCall != nil {
		return false
	}
	return ev.Phase == agent.TurnPhaseStreamingText ||
		ev.Phase == agent.TurnPhaseStreamingReasoning ||
		ev.Phase == agent.TurnPhaseStreamingToolCall
}

type agentSendResultMsg struct {
	turnID  string
	command bool
	offer   bool // queue offer while busy (plan §6), not a turn submission
	queued  bool // concurrent send collision diverted into the hub queue
	err     error
}

type hubSessionPresenceMsg wire.SessionPresenceParams

type promptHistoryLoadMsg struct {
	prompts []db.PromptHistory
	version uint64
	err     error
}

type sessionRenamedMsg struct {
	title string
	err   error
}

type promptHistoryRecordMsg struct {
	prompt db.PromptHistory
	err    error
}

type activityTickMsg time.Time

// quitConfirmExpiredMsg fires when the double-Ctrl+C / double-Ctrl+D exit
// confirmation window elapses so the footer bar restores automatically.
type quitConfirmExpiredMsg struct{}

// spinnerTickMsg animates spinners at the spinner's own frame rate, faster
// than the 1 Hz activityTickMsg that refreshes the elapsed-time status.
type spinnerTickMsg time.Time

func NewBasicStateModel(initialMessage ...string) BasicStateModel {
	return NewBasicStateModelWithData(nil, initialMessage...)
}

// NewBasicStateModelWithData builds a model whose prompt history and TUI
// settings traffic goes through the DataClient seam: *db.DB on sim harness
// runs, RemoteAgentClient on hub runs.
func NewBasicStateModelWithData(data DataClient, initialMessage ...string) BasicStateModel {
	initMsg := ""
	if len(initialMessage) > 0 {
		initMsg = initialMessage[0]
	}
	m := newBasicStateModelWithConversation(data, component.NewConversationModel(), initMsg)
	return m
}

func newStatusSpinner() spinner.Model {
	return spinner.New(
		spinner.WithSpinner(component.StatusPulseBar),
		spinner.WithStyle(lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#5EEAD4"))),
	)
}

func newBasicStateModelWithConversation(data DataClient, conversation *component.ConversationModel, initMsg string) BasicStateModel {
	if conversation == nil {
		conversation = component.NewConversationModel()
	}
	outputBox := component.NewOutputBoxModelWithConversation(conversation)
	hubMode, hubExternal, saveHubMode := configuredHubLifecycle()
	global := GlobalState{
		Data:             data,
		AgentName:        "default",
		ExecutorID:       "local",
		ExecutorLabel:    "local",
		Conversation:     conversation,
		PromptDraft:      initMsg,
		DraftStore:       configuredDefaultDraftStore(),
		EnterKeyMode:     configuredDefaultEnterKeyMode(),
		TokenPeekVisible: true,
		QueuePaused:      true,
		HubMode:          hubMode,
		HubExternal:      hubExternal,
		SaveHubMode:      saveHubMode,
		runtime:          &sessionRuntime{titleEligible: len(conversation.Transcript.Snapshot().Items) == 0},
	}
	inputBox := component.NewInputBoxModel(initMsg)
	inputBox.SetEnterKeyMode(global.EnterKeyMode)
	model := BasicStateModel{
		GlobalState:        global,
		Focus:              FocusInputBox,
		InputBox:           inputBox,
		OutputBox:          outputBox,
		SettingsPalette:    component.NewSettingsPaletteModel(nil),
		ExecutorsPopup:     component.NewExecutorsPopupModel(nil, "local", nil),
		StatusText:          "Ready",
		APIStatusText:       "-",
		statusSpinner:       newStatusSpinner(),
		PromptHistoryIndex:  -1,
		mainBufferTailCache: component.NewTranscriptRenderCache(),
	}
	model.syncPromptIdentity()
	return model
}

func NewBasicStateModelFromGlobalState(global GlobalState) BasicStateModel {
	global.normalizeExecutorState()
	global.ensureRuntime()
	global.ensureConversation()
	global.ActiveTabID = ""
	model := BasicStateModel{
		GlobalState:        global,
		Focus:              FocusInputBox,
		InputBox:           component.NewInputBoxModel(global.PromptDraft),
		OutputBox:          component.NewOutputBoxModelWithConversation(global.Conversation),
		SettingsPalette:    component.NewSettingsPaletteModel(nil),
		ExecutorsPopup:     component.NewExecutorsPopupModel(nil, global.ExecutorID, nil),
		StatusText:          "Ready",
		APIStatusText:       "-",
		statusSpinner:       newStatusSpinner(),
		PromptHistoryIndex:  -1,
		mainBufferTailCache: component.NewTranscriptRenderCache(),
	}
	model.syncPromptIdentity()
	if model.EnterKeyMode == "" {
		model.EnterKeyMode = configuredDefaultEnterKeyMode()
	}
	model.InputBox.SetEnterKeyMode(model.EnterKeyMode)
	if global.PromptDraft != "" {
		model.InputBox.SetCursorPos(global.PromptCursorLine, global.PromptCursorCol)
	}
	model.OutputBox.SetReasoningCollapsed(model.ReasoningCollapsed)
	model.bindActiveConversation(true)
	model.Focus = FocusInputBox
	model.OutputBox.Focused = false
	model.syncSessionTitle()
	model.syncViewedTab(time.Now())
	model.resize(global.ViewWidth, global.ViewHeight)
	return model
}

func activeOutputTitle(g GlobalState) string {
	if tab := g.ActiveSubagentTab(); tab != nil {
		name := strings.TrimSpace(tab.Name)
		if name == "" {
			name = "subagent"
		}
		return fmt.Sprintf("Subagent: %s [%s]", name, tab.Status)
	}
	return g.SessionTitle
}

func (m *BasicStateModel) SetInput(text string) {
	m.resetPromptHistoryNavigation()
	m.InputBox.SetValue(text)
	m.PromptDraft = text
	m.saveCurrentSessionDraft()
	m.resize(m.ViewWidth, m.ViewHeight)
}

func (m *BasicStateModel) syncSessionTitle() {
	m.OutputBox.Title = activeOutputTitle(m.GlobalState)
	m.OutputBox.SyncViewportHeight()
}

func (m *BasicStateModel) applyTUISettingsToView(previous GlobalState) {
	if previous.EnterKeyMode != m.EnterKeyMode && m.EnterKeyMode != "" {
		m.InputBox.SetEnterKeyMode(m.EnterKeyMode)
	}
	if previous.ReasoningCollapsed != m.ReasoningCollapsed {
		m.OutputBox.SetReasoningCollapsed(m.ReasoningCollapsed)
	}
	m.refreshSettingsPalette()
}

func (m *BasicStateModel) refreshSettingsPalette() {
	enterMode := "Enter submits"
	if m.EnterKeyMode == component.EnterKeyModeNewline {
		enterMode = "Enter newline (Ctrl+S submits)"
	}
	reasoning := "Expanded"
	if m.ReasoningCollapsed {
		reasoning = "Collapsed"
	}
	tokenPeek := "On"
	if !m.TokenPeekVisible {
		tokenPeek = "Off"
	}
	mouseMode := "Off"
	if m.MouseMode {
		mouseMode = "On"
	}
	hubMode := "Semi-persistent (until idle)"
	switch m.effectiveHubMode() {
	case config.HubModePersistent:
		hubMode = "Persistent (stay running)"
	case config.HubModeEphemeral:
		hubMode = "Ephemeral (terminate on exit)"
	}
	m.SettingsPalette.Items = []component.SettingsPaletteItem{
		{Key: component.SettingKeyEnterMode, Label: "Enter Key Mode", Value: enterMode},
		{Key: component.SettingKeyReasoningOutput, Label: "Reasoning Output", Value: reasoning},
		{Key: component.SettingKeyTokenPeek, Label: "Token Peek", Value: tokenPeek},
		{Key: component.SettingKeyMouseMode, Label: "Mouse Mode", Value: mouseMode},
		{Key: component.SettingKeyHubMode, Label: "Hub Mode", Value: hubMode},
	}
	if m.SettingsPalette.Selected >= len(m.SettingsPalette.Items) {
		m.SettingsPalette.Selected = max(0, len(m.SettingsPalette.Items)-1)
	}
	m.SettingsPalette.Width = min(56, m.ViewWidth)
	m.SettingsPalette.Height = min(len(m.SettingsPalette.Items)+2, m.ViewHeight)
}

func (m *BasicStateModel) openModelSelector(selection *agent.SelectionRequest) tea.Cmd {
	if selection == nil {
		return nil
	}
	// Dismiss any open inline pickers and alt-screen heavy overlays so the
	// incoming SelectionRequest renders cleanly inline on the main view.
	m.SettingsPaletteVisible = false
	m.BackgroundDrawerOpen = false
	m.SessionBrowserVisible = false
	m.DirBrowserVisible = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePromptVisible = false
	m.ExecutorsPopupVisible = false
	m.RewindPickerVisible = false
	m.QueueOverlayVisible = false
	m.executorFlow = nil
	m.sessionSandbox = nil
	exitAltCmd := m.exitAltScreenOverlayCmd()

	options := append([]agent.SelectionOption(nil), selection.Options...)
	if selection.Name == agent.CommandModel {
		sort.SliceStable(options, func(i, j int) bool {
			if lp, rp := strings.ToLower(options[i].Description), strings.ToLower(options[j].Description); lp != rp {
				return lp < rp
			}
			if options[i].Description != options[j].Description {
				return options[i].Description < options[j].Description
			}
			if lm, rm := strings.ToLower(options[i].Label), strings.ToLower(options[j].Label); lm != rm {
				return lm < rm
			}
			return options[i].Label < options[j].Label
		})
	}
	m.Selection = selection
	m.InputBox.Blur()
	m.modelInspectSeq++
	m.ModelSelector = component.NewModelSelectorModel(options)
	m.ModelSelector.Title = selection.Title
	m.ModelSelector.Description = selection.Description
	m.ModelSelector.Cancellable = selection.Cancellable
	m.ModelSelector.InspectEnabled = selection.Name == agent.CommandModel
	m.ModelSelectorVisible = true
	m.Focus = FocusModelSelector
	m.resize(m.ViewWidth, m.ViewHeight)
	return exitAltCmd
}

func (m *BasicStateModel) closeSettingsPalette() (BasicStateModel, tea.Cmd) {
	m.SettingsPaletteVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) openSettingsPalette() (BasicStateModel, tea.Cmd) {
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SessionBrowserVisible = false
	m.DirBrowserVisible = false
	m.BackgroundDrawerOpen = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePromptVisible = false
	m.SettingsPaletteVisible = true
	m.Focus = FocusSettingsPalette
	m.InputBox.Blur()
	m.refreshSettingsPalette()
	m.resize(m.ViewWidth, m.ViewHeight)
	if data := m.dataClient(); data != nil {
		return *m, loadTUISettings(data)
	}
	return *m, nil
}

func (m *BasicStateModel) closeContextPanel() (BasicStateModel, tea.Cmd) {
	m.ContextPanelVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) openContextPanel() (BasicStateModel, tea.Cmd) {
	if client, ok := m.Agent.(interface {
		ContextUsageResult(context.Context) (wire.ContextUsageResult, error)
	}); ok {
		return *m, func() tea.Msg {
			res, err := client.ContextUsageResult(context.Background())
			return contextUsageLoadedMsg{usage: res.Usage, speedStats: res.SpeedStats, err: err}
		}
	}
	if client, ok := m.Agent.(contextUsageClient); ok {
		return *m, func() tea.Msg {
			usage, err := client.ContextUsage(context.Background())
			return contextUsageLoadedMsg{usage: usage, err: err}
		}
	}
	if direct, ok := m.Agent.(interface {
		ContextUsage(context.Context) agent.ContextUsageSnapshot
	}); ok {
		return *m, func() tea.Msg {
			return contextUsageLoadedMsg{usage: direct.ContextUsage(context.Background())}
		}
	}
	usage := agent.ContextUsageSnapshot{
		ProviderName: m.ProviderName,
		ModelID:      m.ModelID,
		Estimated:    true,
	}
	return *m, func() tea.Msg { return contextUsageLoadedMsg{usage: usage} }
}

// restoreCtrlPPaletteDraft ends the Ctrl+P palette session and returns the saved draft.
// force ignores a still-open palette (leaving the input entirely, e.g. ctrl+f);
// otherwise it waits for the palette to close.
func (m *BasicStateModel) restoreCtrlPPaletteDraft(force bool) {
	if !m.paletteSaveActive || (!force && m.InputBox.PaletteMatchCount() > 0) {
		return
	}
	m.InputBox.SetValue(m.paletteSavedDraft)
	m.paletteSaveActive = false
	m.paletteSavedDraft = ""
	m.PromptDraft = m.InputBox.Value()
	m.resize(m.ViewWidth, m.ViewHeight)
}

func (m *BasicStateModel) toggleSetting(key string) (BasicStateModel, tea.Cmd) {
	value := ""
	var command tea.Cmd
	switch key {
	case component.SettingKeyEnterMode:
		if m.EnterKeyMode == component.EnterKeyModeNewline {
			m.EnterKeyMode = component.EnterKeyModeSubmit
		} else {
			m.EnterKeyMode = component.EnterKeyModeNewline
		}
		m.InputBox.SetEnterKeyMode(m.EnterKeyMode)
		value = string(m.EnterKeyMode)
	case component.SettingKeyReasoningOutput:
		m.ReasoningCollapsed = !m.ReasoningCollapsed
		m.OutputBox.SetReasoningCollapsed(m.ReasoningCollapsed)
		value = "expanded"
		if m.ReasoningCollapsed {
			value = "collapsed"
		}
	case component.SettingKeyTokenPeek:
		m.TokenPeekVisible = !m.TokenPeekVisible
		value = strconv.FormatBool(m.TokenPeekVisible)
	case component.SettingKeyMouseMode:
		// Mouse Mode applies exclusively to Focus Mode; never enable mouse
		// tracking while in the Main UI.
		m.MouseMode = !m.MouseMode
		value = strconv.FormatBool(m.MouseMode)
	case component.SettingKeyHubMode:
		switch m.effectiveHubMode() {
		case config.HubModeSemiPersistent:
			m.HubMode = config.HubModePersistent
		case config.HubModePersistent:
			m.HubMode = config.HubModeEphemeral
		default:
			m.HubMode = config.HubModeSemiPersistent
		}
		newMode := m.HubMode
		m.refreshSettingsPalette()
		if m.SaveHubMode != nil {
			saveFn := m.SaveHubMode
			return *m, func() tea.Msg {
				return hubModeSavedMsg{mode: newMode, err: saveFn(newMode)}
			}
		}
		return *m, nil
	default:
		return *m, nil
	}
	m.refreshSettingsPalette()
	if data := m.dataClient(); data != nil {
		command = tea.Batch(command, saveTUISetting(data, key, value))
	}
	return *m, command
}

func overlayModal(view, modal string, width, height int) string {
	if modal == "" || width <= 0 || height <= 0 {
		return view
	}
	modalWidth, modalHeight := lipgloss.Width(modal), lipgloss.Height(modal)
	if modalWidth > width || modalHeight > height {
		return view
	}
	left := max(0, (width-modalWidth)/2)
	top := max(0, (height-modalHeight)/2)
	lines := strings.Split(view, "\n")
	for index, modalLine := range strings.Split(modal, "\n") {
		row := top + index
		if row >= len(lines) || row >= height {
			break
		}
		prefix := ansi.Cut(lines[row], 0, left)
		prefix += strings.Repeat(" ", max(0, left-ansi.StringWidth(prefix)))
		suffix := ansi.Cut(lines[row], left+modalWidth, width)
		lines[row] = prefix + modalLine + suffix
	}
	return strings.Join(lines, "\n")
}

func Run(initialMessage string, agentClient AgentClient, data ...DataClient) error {
	return RunWithConversation(initialMessage, "", agentClient, nil, data...)
}

func RunWithConversation(initialMessage, initialTitle string, agentClient AgentClient, conversation *component.ConversationModel, data ...DataClient) error {
	seam := DataClient(nil)
	if len(data) > 0 {
		seam = data[0]
	}
	m := newBasicStateModelWithConversation(seam, conversation, "")
	m.setInitialSessionTitle(initialTitle)
	m.OutputBox.Title = m.SessionTitle
	m.Agent = agentClient
	if dirProvider, ok := agentClient.(interface{ SessionDirectory() string }); ok {
		m.SessionDirectory = dirProvider.SessionDirectory()
	}
	if idProvider, ok := agentClient.(interface{ SessionID() string }); ok {
		m.SessionID = idProvider.SessionID()
	}
	m.InitialMessage = initialMessage
	if m.InitialMessage == "" && m.PromptDraft == "" && m.SessionID != "" {
		m.restoreSessionDraft(m.SessionID)
	}
	return runBasicStateModel(m)
}

func runBasicStateModel(m BasicStateModel) error {
	var finalModel tea.Model
	defer func() { closeFinalSessionModel(finalModel, &m.GlobalState) }()
	p := tea.NewProgram(m)
	var err error
	finalModel, err = p.Run()
	return err
}

// newHubBasicStateModel builds the initial BasicStateModel for RunWithHub.
// When client carries an InitialAttach payload (e.g. `golemmus tui --resume`),
// it hydrates the model through the same applyAttachedSession path used by
// /sessions and queues the post-attach commands (subagent/bash-job seeding,
// ticks) on pendingInitCmds for Init() to dispatch.
func newHubBasicStateModel(initialMessage string, client AgentClient, seam DataClient) (BasicStateModel, error) {
	m := newBasicStateModelWithConversation(nil, nil, "")
	m.GlobalState.Data = seam
	if dirProvider, ok := client.(interface{ SessionDirectory() string }); ok {
		m.SessionDirectory = dirProvider.SessionDirectory()
	}
	if idProvider, ok := client.(interface{ SessionID() string }); ok {
		m.SessionID = idProvider.SessionID()
	}
	if userProvider, ok := client.(interface{ CurrentUser() *wire.Principal }); ok {
		m.CurrentUser = userProvider.CurrentUser()
	}
	m.Agent = client
	m.InitialMessage = initialMessage
	if resumer, ok := client.(interface{ PendingResume() bool }); ok && resumer.PendingResume() {
		m.pendingDirResume = true
	}
	if attacher, ok := client.(interface {
		InitialAttach() (AttachedSession, bool)
	}); ok {
		if attached, hasAttach := attacher.InitialAttach(); hasAttach {
			cmds, err := m.applyAttachedSession(attached.Attach, attached.Window, attached.HasMore, component.SessionBrowserRow{})
			if err != nil {
				return BasicStateModel{}, fmt.Errorf("restore hub conversation baseline: %w", err)
			}
			m.pendingInitCmds = cmds
		}
	}
	hasPendingPick := false
	if picker, ok := client.(interface {
		PendingSessionPick() (string, []component.SessionBrowserRow, bool)
	}); ok {
		if pickDir, pickRows, ok := picker.PendingSessionPick(); ok && len(pickRows) > 0 {
			hasPendingPick = true
			if hub, isHub := m.hubClient(); isHub {
				m.pendingDirInitialMessage = initialMessage
				m.InitialMessage = ""
				listing := browserListing{client: hub, currentDirectory: pickDir}
				m.SessionBrowser = component.NewWorkspaceSessionPickerModel(listing, pickDir, pickRows, true, false)
				m.SessionBrowserVisible = true
				m.sessionBrowserBackToDir = false
				m.Focus = FocusSessionBrowser
				m.InputBox.Blur()
				if m.SessionBrowser.HasRunningRow() {
					if spinCmd := m.ensureBrowserSpinnerTick(); spinCmd != nil {
						m.pendingInitCmds = append(m.pendingInitCmds, spinCmd)
					}
				}
			}
		}
	}
	if !hasPendingPick && strings.TrimSpace(m.SessionDirectory) == "" {
		if hub, ok := m.hubClient(); ok {
			m.pendingDirInitialMessage = initialMessage
			m.InitialMessage = ""
			m.DirBrowser = component.NewDirBrowserModel("", true)
			m.DirBrowser.CurrentDirectory = strings.TrimSpace(m.SessionDirectory)
			m.DirBrowserVisible = true
			m.Focus = FocusDirBrowser
			m.InputBox.Blur()
			m.DirBrowser.Request++
			req := m.DirBrowser.Request
			m.pendingInitCmds = append(m.pendingInitCmds, fetchHubRecentDirsCmd(hub, req), fetchHubDirsCmd(hub, req, "", false))
		}
	}
	m.setInitialSessionTitle(m.SessionTitle)
	m.OutputBox.Title = m.SessionTitle
	if m.InitialMessage == "" && m.PromptDraft == "" && m.SessionID != "" {
		m.restoreSessionDraft(m.SessionID)
	}
	return m, nil
}

// RunWithHub runs the TUI against a hub client. The hub owns session
// persistence, so the client issues no persistence traffic of its own.
// DataClient call sites are wired automatically: when the client itself
// implements DataClient (the RemoteAgentClient case) prompt history and
// settings traffic goes through it; an explicit data client takes
// precedence. When the client carries an InitialAttach payload (the --resume
// handshake ran before startup), the conversation view and session metadata
// hydrate identically to a /sessions attach.
func RunWithHub(initialMessage string, client AgentClient, data ...DataClient) error {
	seam := DataClient(nil)
	if len(data) > 0 {
		seam = data[0]
	}
	if seam == nil {
		if candidate, ok := client.(DataClient); ok {
			seam = candidate
		}
	}
	ResetForceQuit()
	m, err := newHubBasicStateModel(initialMessage, client, seam)
	if err != nil {
		return err
	}
	p := tea.NewProgram(m)
	dispatcher := newTeaMsgDispatcher(p.Send)
	defer dispatcher.Close()
	if statusSetter, ok := client.(interface {
		SetSessionStatusHandler(func(wire.SessionStatus))
	}); ok {
		statusSetter.SetSessionStatusHandler(func(status wire.SessionStatus) {
			dispatcher.Enqueue(hubSessionStatusMsg(status))
		})
	}
	if stateSetter, ok := client.(interface {
		SetSessionStateHandler(func(wire.SessionStateParams))
	}); ok {
		stateSetter.SetSessionStateHandler(func(state wire.SessionStateParams) {
			dispatcher.Enqueue(hubSessionStateMsg(state))
		})
	}
	if presenceSetter, ok := client.(interface {
		SetSessionPresenceHandler(func(wire.SessionPresenceParams))
	}); ok {
		presenceSetter.SetSessionPresenceHandler(func(presence wire.SessionPresenceParams) {
			dispatcher.Enqueue(hubSessionPresenceMsg(presence))
		})
	}
	if resetSetter, ok := client.(interface {
		SetTranscriptResetHandler(func(wire.TranscriptResetParams))
	}); ok {
		resetSetter.SetTranscriptResetHandler(func(reset wire.TranscriptResetParams) {
			dispatcher.Enqueue(hubTranscriptResetMsg(reset))
		})
	}
	if queueSetter, ok := client.(interface {
		SetQueueUpdateHandler(func(wire.QueueUpdateParams))
	}); ok {
		queueSetter.SetQueueUpdateHandler(func(update wire.QueueUpdateParams) {
			dispatcher.Enqueue(hubQueueUpdateMsg{update: update})
		})
	}
	if queueNoticeSetter, ok := client.(interface {
		SetQueueNoticeHandler(func(wire.QueueNoticeParams))
	}); ok {
		queueNoticeSetter.SetQueueNoticeHandler(func(notice wire.QueueNoticeParams) {
			dispatcher.Enqueue(hubQueueNoticeMsg(notice))
		})
	}
	if queuePromptSetter, ok := client.(interface {
		SetQueuePromptHandler(func(wire.QueuePromptParams))
	}); ok {
		queuePromptSetter.SetQueuePromptHandler(func(prompt wire.QueuePromptParams) {
			dispatcher.Enqueue(hubQueuePromptMsg(prompt))
		})
	}
	if pairReqSetter, ok := client.(interface {
		SetPairRequestHandler(func(wire.PendingPairRequestInfo))
	}); ok {
		pairReqSetter.SetPairRequestHandler(func(req wire.PendingPairRequestInfo) {
			dispatcher.Enqueue(hubPairRequestMsg(req))
		})
	}
	if pairResSetter, ok := client.(interface {
		SetPairResolvedHandler(func(wire.PairResolvedParams))
	}); ok {
		pairResSetter.SetPairResolvedHandler(func(res wire.PairResolvedParams) {
			dispatcher.Enqueue(hubPairResolvedMsg(res))
		})
	}
	if gapSetter, ok := client.(interface {
		SetSubscribeGapHandler(func(sessionID string, fromSeq uint64, result wire.EventsSubscribeResult))
	}); ok {
		gapSetter.SetSubscribeGapHandler(func(sessionID string, fromSeq uint64, result wire.EventsSubscribeResult) {
			dispatcher.Enqueue(hubWatchSessionResultMsg{
				SessionID: sessionID,
				FromSeq:   fromSeq,
				Result:    result,
			})
		})
	}
	if reconnectSetter, ok := client.(interface {
		SetReconnectHandler(func(HubReconnectEvent))
	}); ok {
		reconnectSetter.SetReconnectHandler(func(ev HubReconnectEvent) {
			dispatcher.Enqueue(hubReconnectMsg(ev))
		})
	}
	var finalModel tea.Model
	defer func() { closeFinalSessionModel(finalModel, &m.GlobalState) }()
	finalModel, err = p.Run()
	return err
}

func closeFinalSessionModel(final tea.Model, fallback *GlobalState) {
	switch model := final.(type) {
	case BasicStateModel:
		model.GlobalState.Close()
	case *BasicStateModel:
		model.GlobalState.Close()
	case FullScreenOutputStateModel:
		model.GlobalState.Close()
	case *FullScreenOutputStateModel:
		model.GlobalState.Close()
	default:
		fallback.Close()
	}
}

func (m BasicStateModel) awaitingInitialSession() bool {
	if m.DirBrowserVisible && m.DirBrowser.Required && strings.TrimSpace(m.SessionDirectory) == "" {
		return true
	}
	if m.SessionBrowserVisible && m.SessionBrowser.Required && m.currentSessionID() == "" {
		return true
	}
	return false
}

func (m BasicStateModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.InputBox.Init()}
	cmds = append(cmds, m.GlobalState.InitCommands()...)
	cmds = append(cmds, m.pendingInitCmds...)
	if !m.awaitingInitialSession() {
		if cmd := m.refreshQueue(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

func (m BasicStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var initCmds []tea.Cmd
	if !m.CommandsLoaded && !m.awaitingInitialSession() && !m.SessionLoadingVisible {
		m.CommandsLoaded = true
		if c := m.syncAgentCommandsCmd(); c != nil {
			initCmds = append(initCmds, c)
		}
	}
	if !m.SkillsLoaded && !m.awaitingInitialSession() && !m.SessionLoadingVisible {
		m.SkillsLoaded = true
		if c := m.syncSessionSkillsCmd(); c != nil {
			initCmds = append(initCmds, c)
		}
	}
	updated, cmd := m.update(msg)
	if len(initCmds) > 0 {
		if cmd != nil {
			initCmds = append(initCmds, cmd)
		}
		if len(initCmds) == 1 {
			return updated, initCmds[0]
		}
		return updated, tea.Batch(initCmds...)
	}
	return updated, cmd
}

func (m BasicStateModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if submit, ok := msg.(component.InputSubmitMsg); ok &&
		strings.TrimSpace(submit.Value) == "/"+string(tuiContextCommand) {
		m.InputBox.SetValue("")
		m.PromptDraft = ""
		m.resetPromptHistoryNavigation()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.restoreCtrlPPaletteDraft(false)
		updated, cmd := m.openContextPanel()
		return updated, cmd
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok &&
		strings.TrimSpace(submit.Value) == "/"+string(tuiSkillsCommand) {
		m.InputBox.SetValue("")
		m.PromptDraft = ""
		m.resetPromptHistoryNavigation()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.restoreCtrlPPaletteDraft(false)
		updated, cmd := m.openSkillsPanel()
		return updated, cmd
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok &&
		strings.TrimSpace(submit.Value) == "/"+string(tuiToolsCommand) {
		m.InputBox.SetValue("")
		m.PromptDraft = ""
		m.resetPromptHistoryNavigation()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.restoreCtrlPPaletteDraft(false)
		updated, cmd := m.openToolsPanel()
		return updated, cmd
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok &&
		strings.TrimSpace(submit.Value) == "/"+string(tuiSettingsCommand) {
		m.InputBox.SetValue("")
		m.PromptDraft = ""
		m.resetPromptHistoryNavigation()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.restoreCtrlPPaletteDraft(false)
		updated, cmd := m.openSettingsPalette()
		return updated, cmd
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok &&
		strings.TrimSpace(submit.Value) == "/"+string(tuiExecutorsCommand) {
		m.InputBox.SetValue("")
		m.PromptDraft = ""
		m.resetPromptHistoryNavigation()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.restoreCtrlPPaletteDraft(false)
		updated, cmd := m.openExecutorsPopup()
		return updated, cmd
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok &&
		strings.TrimSpace(submit.Value) == "/"+string(tuiSessionsCommand) {
		m.InputBox.SetValue("")
		m.PromptDraft = ""
		m.resetPromptHistoryNavigation()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.restoreCtrlPPaletteDraft(false)
		updated, cmd := m.openSessionBrowser()
		return updated, cmd
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok {
		trimmed := strings.TrimSpace(submit.Value)
		switch trimmed {
		case "/" + string(tuiQueueCommand):
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.openQueueOverlay()
		case "/" + string(tuiQueuePauseCommand):
			// The one pause mechanism shared with the /queue toggle
			// (decision 012 "Commands"): pause suppresses auto-advance only.
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.toggleQueuePause(true)
		case "/" + string(tuiQueueUnpauseCommand):
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.toggleQueuePause(false)
		case "/" + string(tuiUsersCommand):
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.showSessionUsersNotice()
		case "/" + string(tuiStatusCommand):
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.showSessionStatusNotice()
		}
	}
	if submit, ok := msg.(component.InputSubmitMsg); ok {
		trimmed := strings.TrimSpace(submit.Value)
		if trimmed == "/"+string(tuiRewindCommand) || trimmed == "/"+string(tuiFastForwardCommand) {
			mode := component.RewindModeRewind
			if trimmed == "/"+string(tuiFastForwardCommand) {
				mode = component.RewindModeFastForward
			}
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.openRewindPicker(mode)
		}
		if trimmed == "/"+string(tuiRenameCommand) || strings.HasPrefix(trimmed, "/"+string(tuiRenameCommand)+" ") {
			newTitle := strings.Join(strings.Fields(strings.TrimPrefix(trimmed, "/"+string(tuiRenameCommand))), " ")
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			if newTitle == "" {
				return m.openRenamePrompt()
			}
			return m.renameCurrentSession(newTitle)
		}
		if trimmed == "/"+string(tuiPairCommand) || strings.HasPrefix(trimmed, "/"+string(tuiPairCommand)+" ") {
			pairArgs := strings.TrimSpace(strings.TrimPrefix(trimmed, "/"+string(tuiPairCommand)))
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.handlePairCommand(pairArgs)
		}
		if trimmed == "/"+string(tuiPauseCommand) {
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.requestSessionPause(true)
		}
		if trimmed == "/"+string(tuiUnpauseCommand) {
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.requestSessionPause(false)
		}
		if trimmed == "/"+string(tuiChdirCommand) || strings.HasPrefix(trimmed, "/"+string(tuiChdirCommand)+" ") {
			targetPath := strings.TrimSpace(strings.TrimPrefix(trimmed, "/"+string(tuiChdirCommand)))
			m.InputBox.SetValue("")
			m.PromptDraft = ""
			m.resetPromptHistoryNavigation()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.restoreCtrlPPaletteDraft(false)
			return m.handleChdirCommand(targetPath)
		}
	}
	switch msg := msg.(type) {
	case agentCommandsLoadedMsg:
		if msg.seq != m.commandsLoadSeq {
			return m, nil
		}
		if msg.sessionID != "" && msg.sessionID != m.currentSessionID() {
			return m, nil
		}
		m.applyAgentCommands(msg.commands)
		return m, nil
	case inputSkillsLoadedMsg:
		if msg.seq != m.skillsLoadSeq {
			return m, nil
		}
		if msg.sessionID != "" && msg.sessionID != m.currentSessionID() {
			return m, nil
		}
		m.InputBox.SetSkills(msg.skills)
		return m, nil
	case hubBackgroundOpResultMsg:
		if !msg.handled && m.CycleTab(-1) {
			if m.ActiveSubagentTab() != nil {
				m.OutputBox.ResetCapture()
				m.OutputBox.FocusedRow = -1
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), tea.Batch(enterFocusModeCmd(m.MouseMode), m.loadSubagentTranscriptCmd(m.ActiveTabID))
			}
			m.activateCurrentTab()
		}
		return m, nil
	case hubPauseResultMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(msg.err)
		} else {
			m.PauseState = msg.status.State
			m.PauseBlockers = append([]string(nil), msg.status.Blockers...)
			if m.PauseState == agent.PauseStatePaused {
				m.freezeTokenRates(m.now())
			}
		}
		m.updateTurnStatus(m.now())
		return m, m.ensureSpinnerTick()
	case externalEditorResultMsg:
		return m.handleExternalEditorResult(msg)
	case component.ShortcutHelpCloseMsg:
		return m.closeShortcutHelp()
	case quitConfirmExpiredMsg:
		if !m.quitConfirmActive(m.now()) {
			m.clearQuitConfirm()
		}
		return m, nil
	case hubModeSavedMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(fmt.Errorf("save hub mode failed: %w", msg.err))
		}
		return m, nil
	case sessionRenamedMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(fmt.Errorf("rename session failed: %w", msg.err))
			return m, nil
		}
		m.setSessionTitle(msg.title)
		m.syncSessionTitle()
		return m, nil
	case rewindTimelineLoadedMsg:
		return m.handleRewindTimelineLoaded(msg)
	case component.RewindCancelMsg:
		return m.closeRewindPicker()
	case component.RewindPreviewRequestMsg:
		return m.handleRewindPreviewRequest(msg)
	case rewindPreviewLoadedMsg:
		return m.handleRewindPreviewLoaded(msg)
	case component.RewindConfirmMsg:
		return m.handleRewindConfirm(msg)
	case component.RewindQueueEditMsg:
		return m.handleRewindQueueEdit(msg)
	case component.RewindQueueSendMsg:
		return m.handleRewindQueueSend(msg)
	case rewindExecutedMsg:
		return m.handleRewindExecuted(msg)
	case hubTranscriptResetMsg:
		return m.handleTranscriptReset(msg)
	case hubSessionPresenceMsg:
		if msg.SessionID == "" || m.SessionID == "" || msg.SessionID == m.SessionID {
			m.SessionParticipants = append([]wire.SessionParticipant(nil), msg.Participants...)
		}
		return m, nil
	case viewerTranscriptResyncedMsg:
		return m.handleViewerTranscriptResynced(msg)
	case component.ExecutorsPopupCloseMsg:
		return m.closeExecutorsPopup()
	case component.ExecutorsPopupSelectLocalMsg:
		return m.switchToLocalExecutor()
	case component.ExecutorsPopupConnectProfileMsg:
		return m.startExecutorConnection(msg.Profile)
	case component.ExecutorsPopupStartSetupConnectMsg:
		return m.startExecutorConnection(db.RemoteExecutorProfile{
			ID: uuid.NewString(), Host: msg.Host, User: msg.User, KeyFile: msg.KeyFile, Nickname: msg.Nickname,
		})
	case component.ExecutorsPopupDeleteProfileMsg:
		return m.deleteExecutorProfile(msg.ProfileID)
	case component.ExecutorsPopupWorkDirQueryMsg:
		return m.queryExecutorDirectories(msg.Prefix)
	case component.ExecutorsPopupWorkDirChosenMsg:
		return m.chooseExecutorWorkDir(msg)
	case component.ExecutorsPopupCreateSandboxMsg:
		return m.createSandboxProfile(msg)
	case component.ExecutorsPopupSelectSandboxMsg:
		return m.selectSandboxProfile(msg.Profile)
	case component.ExecutorsPopupDeleteSandboxMsg:
		return m.deleteSandboxProfile(msg.ProfileID)
	case component.ExecutorsPopupLocalPathQueryMsg:
		return m.querySandboxLocalPaths(msg)
	case component.ExecutorsPopupValidateLocalPathMsg:
		return m.validateSandboxLocalPath(msg)
	case component.ExecutorsPopupFinishSandboxMsg:
		return m.finishSandboxSelection(msg)
	case sandboxLocalPathsResultMsg:
		return m.handleSandboxLocalPathsResult(msg)
	case sandboxStartResultMsg:
		return m.handleSandboxStartResult(msg)
	case sandboxCancelResultMsg:
		return m.handleSandboxCancelResult(msg)
	case executorDirectoriesResultMsg:
		return m.handleExecutorDirectoriesResult(msg)
	case executorHubOperationResultMsg:
		return m.handleExecutorHubOperationResult(msg)
	case executorHubSwitchResultMsg:
		return m.handleExecutorHubSwitchResult(msg)
	case component.SessionBrowserCloseMsg:
		return m.closeSessionBrowser()
	case component.SessionBrowserAttachMsg:
		return m.attachBrowserRow(msg.Row, false)
	case component.SessionBrowserViewMsg:
		return m.attachBrowserRow(msg.Row, true)
	case component.SessionBrowserDeleteMsg:
		return m.deleteBrowserRow(msg.Row)
	case component.SessionBrowserCreateMsg:
		return m.createBrowserSession(msg.Directory)
	case sessionBrowserCreateResultMsg:
		return m.completeBrowserCreate(msg)
	case hubQueueUpdateMsg:
		if msg.err != nil {
			m.reportQueueError(msg.err)
			return m, nil
		}
		return m.applyQueueUpdate(msg.update)
	case hubQueueNoticeMsg:
		return m.applyQueueNotice(msg)
	case hubQueuePromptMsg:
		return m.applyQueuePrompt(msg)
	case hubPairRequestMsg:
		return m.applyPairRequest(msg)
	case hubPairResolvedMsg:
		return m.applyPairResolved(msg)
	case hubPairCommandResultMsg:
		return m.applyPairCommandResult(msg)
	case queueOverlayTickMsg:
		return m, m.ensureQueueOverlayTick()
	case queuePausedSetMsg:
		return m.handleQueuePausedSet(msg)
	case queueItemSentMsg:
		return m.handleQueueItemSent(msg)
	case queueItemAddedMsg:
		return m.handleQueueItemAdded(msg)
	case queueItemEditedMsg:
		return m.handleQueueItemEdited(msg)
	case queueItemRemovedMsg:
		return m.handleQueueItemRemoved(msg)
	case queueItemReorderedMsg:
		return m.handleQueueItemReordered(msg)
	case component.QueueOverlayCloseMsg:
		return m.closeQueueOverlay()
	case component.QueueOverlayReorderMsg:
		return m.reorderQueueItem(msg.ID, m.queueReorderTarget(msg.ID, msg.Delta))
	case component.QueueOverlayDiscardMsg:
		return m.discardQueueItem(msg.ID)
	case component.QueueOverlayPauseToggleMsg:
		return m.toggleQueuePause(!m.GlobalState.QueuePaused)
	case component.QueueOverlaySendMsg:
		return m.sendQueueItem(msg.ID)
	case component.QueueOverlayAddMsg:
		return m.addQueueItem(msg.Text)
	case component.QueueOverlayEditSubmitMsg:
		return m.editQueueItem(msg.ID, msg.Text)
	case component.SessionBrowserRowsMsg, component.SessionBrowserStatusMsg, component.SessionBrowserBusyMsg:
		return m.routeSessionBrowserMsg(msg)
	case sessionBrowserAttachResultMsg:
		return m.completeBrowserAttach(msg)
	case hubWatchSessionResultMsg:
		return m.handleWatchSessionResult(msg)
	case hubWatchRetryMsg:
		return m.handleHubWatchRetry(msg)
	case hubReconnectMsg:
		return m.handleHubReconnect(HubReconnectEvent(msg))
	case hubReattachResultMsg:
		return m.handleHubReattachResult(msg)
	case hubReattachRetryMsg:
		return m.handleHubReattachRetry(msg)
	case sessionBrowserDeleteResultMsg:
		return m.completeBrowserDelete(msg)
	case component.DirBrowserLoadMsg:
		return m.handleDirBrowserLoad(msg)
	case component.DirBrowserLoadedMsg:
		return m.handleDirBrowserLoaded(msg)
	case component.DirBrowserRecentLoadedMsg:
		return m.handleDirBrowserRecentLoaded(msg)
	case component.DirBrowserMkdirMsg:
		return m.handleDirBrowserMkdir(msg)
	case component.DirBrowserMkdirResultMsg:
		return m.handleDirBrowserMkdirResult(msg)
	case component.DirBrowserSelectMsg:
		return m.selectDirBrowserDirectory(msg.Directory)
	case component.DirBrowserCloseMsg:
		return m.closeDirBrowser()
	case sessionLoadingTickMsg:
		if !m.SessionLoadingVisible || msg.seq != m.sessionLoadingSeq {
			return m, nil
		}
		m.SessionLoading.Advance()
		return m, sessionLoadingTickCmd(m.sessionLoadingSeq)
	case dirSessionsCheckResultMsg:
		return m.handleDirSessionsCheckResult(msg)
	case dirBrowserSwitchResultMsg:
		return m.completeDirBrowserSwitch(msg)
	case dirChdirDirectResultMsg:
		return m.handleChdirDirectResult(msg)
	case subagentSeedMsg:
		return m.applySubagentSeed(msg)
	case bashJobsSeedMsg:
		return m.applyBashJobsSeed(msg)
	case subagentTranscriptMsg:
		if m.applySubagentTranscript(msg) && m.ActiveTabID == msg.SubagentID {
			m.bindActiveConversation(true)
		}
		return m, nil
	case component.OpenSubagentFocusMsg:
		if m.OpenSubagentTab(msg.SubagentID) {
			m.SessionError = ""
			m.OutputBox.ResetCapture()
			m.OutputBox.FocusedRow = -1
			return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), tea.Batch(enterFocusModeCmd(m.MouseMode), m.loadSubagentTranscriptCmd(msg.SubagentID))
		}
		m.SessionError = subagentTranscriptUnavailableNotice
		return m, nil
	case bashTerminateResultMsg:
		if msg.err != nil {
			m.SessionError = "Failed to terminate bash job: " + msg.err.Error()
			m.updateTurnStatus(time.Now())
		}
		return m, nil
	case transcriptPageMsg:
		return m.applyTranscriptPage(msg)
	case hubSessionStateMsg:
		// F6: an open browser row follows the hub's session_state report for
		// its session; the global handler below still applies the view-level
		// role/state effects.
		m.refreshBrowserRowFromSessionState(wire.SessionStateParams(msg))
	case subagentControlResultMsg:
		if msg.err != nil {
			m.SessionError = msg.err.Error()
			for _, tab := range m.Subagents {
				if tab != nil && tab.ID == msg.subagentID {
					tab.Error = msg.err.Error()
					break
				}
			}
		} else if msg.action == "background" && msg.backgrounded {
			for _, tab := range m.Subagents {
				if tab != nil && tab.ID == msg.subagentID {
					tab.Background = true
					break
				}
			}
			m.OutputBox.SetSubagentInfos(m.subagentWidgetInfos())
			m.syncSessionTitle()
			m.updateTurnStatus(time.Now())
			return m, m.flushFinalizedScrollbackCmd()
		}
		m.syncSessionTitle()
		m.updateTurnStatus(time.Now())
		return m, nil
	}
	if m.ExecutorsPopupVisible {
		if key, ok := msg.(tea.KeyMsg); ok {
			if handled, cmd := m.GlobalState.handleForceQuitPromptKey(key); handled {
				return m, cmd
			}
			if key.String() == "ctrl+c" || key.String() == "ctrl+d" {
				return m.handleQuitShortcut(key.String())
			}
			m.clearQuitConfirm()
			var cmd tea.Cmd
			m.ExecutorsPopup, cmd = m.ExecutorsPopup.Update(msg)
			return m, cmd
		}
	}
	previousSubagentCount := len(m.Subagents)
	previousVisibleSubagentCount := len(m.VisibleSubagents())
	previousBgBarHeight := m.backgroundBarHeight()
	previousGlobalState := m.GlobalState
	previousSessionID := m.SessionID
	var traceUpdateStart time.Time
	traceBatch := 0
	if streamTraceEnabled() {
		switch evMsg := msg.(type) {
		case agentEventMsg:
			traceUpdateStart = time.Now()
			traceBatch = 1
		case agentEventBatchMsg:
			traceUpdateStart = time.Now()
			traceBatch = len(evMsg.batch)
		}
	}
	sessionUpdate := (&m.GlobalState).Update(msg)
	m.syncSessionTitle()
	if previousSessionID == "" && m.SessionID != "" && m.InputBox.Value() == "" && m.InitialMessage == "" {
		m.restoreSessionDraft(m.SessionID)
	}
	if sessionUpdate.Handled {
		statusTime := time.Now()
		subagentTabsChanged := len(m.Subagents) != previousSubagentCount || len(m.VisibleSubagents()) != previousVisibleSubagentCount
		if m.BackgroundDrawerOpen {
			if !m.hasAnyBackgroundEntries() {
				m.BackgroundDrawerOpen = false
				if m.Focus == FocusBackgroundDrawer {
					m.Focus = FocusInputBox
					m.InputBox.Focus()
				}
			} else {
				items := m.backgroundDrawerItems()
				if len(items) == 0 {
					m.BackgroundDrawerIndex = 0
				} else if m.BackgroundDrawerIndex >= len(items) {
					m.BackgroundDrawerIndex = len(items) - 1
				}
			}
		}
		if sessionUpdate.RefreshConversation || subagentTabsChanged {
			m.bindActiveConversation(false)
		}
		if subagentTabsChanged || m.backgroundBarHeight() != previousBgBarHeight {
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		if _, ok := msg.(component.InputSubmitMsg); ok {
			m.resetPromptHistoryNavigation()
		}
		if sessionUpdate.ClearPromptDraft {
			m.InputBox.SetValue("")
			m.InputBox.ResetUndoHistory()
			m.PromptDraft = ""
			m.PromptCursorLine = 0
			m.PromptCursorCol = 0
			m.clearSessionDraft(m.currentSessionID())
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		m.restoreCtrlPPaletteDraft(false)
		if sessionUpdate.TUISettingsChanged {
			if _, isSettingsLoad := msg.(tuiSettingsLoadMsg); isSettingsLoad {
				m.applyTUISettingsToView(previousGlobalState)
			} else {
				m.refreshSettingsPalette()
			}
		}
		if sessionUpdate.WindowSize {
			windowSize := msg.(tea.WindowSizeMsg)
			m.resize(windowSize.Width, windowSize.Height)
		}
		if sessionUpdate.ActivityTick {
			statusTime = time.Time(msg.(activityTickMsg))
		}
		if sessionUpdate.SpinnerTick {
			m.advanceStatusSpinner()
			m.OutputBox.AdvanceToolSpinnerTickOnly()
		}
		if _, isSpin := msg.(spinnerTickMsg); isSpin && m.SessionBrowserVisible && m.SessionBrowser.HasRunningRow() {
			m.SessionBrowser.AdvanceSpinner()
			if nextTick := m.ensureBrowserSpinnerTick(); nextTick != nil {
				if sessionUpdate.Command == nil {
					sessionUpdate.Command = nextTick
				} else {
					sessionUpdate.Command = tea.Batch(sessionUpdate.Command, nextTick)
				}
			}
		}
		if _, isHubState := msg.(hubSessionStateMsg); isHubState && m.SessionBrowserVisible && m.SessionBrowser.HasRunningRow() {
			if nextTick := m.ensureBrowserSpinnerTick(); nextTick != nil {
				if sessionUpdate.Command == nil {
					sessionUpdate.Command = nextTick
				} else {
					sessionUpdate.Command = tea.Batch(sessionUpdate.Command, nextTick)
				}
			}
		}
		if sessionUpdate.TokenPeek != "" {
			m.setTokenPeek(sessionUpdate.TokenPeek)
		}
		if sessionUpdate.BashUpdated != "" {
			m.OutputBox.SyncMetadataNoRefresh(
				m.PauseState,
				m.bashWidgetStatuses(),
				m.bashLiveDataMap(m.canTerminateBash()),
				m.canTerminateBash(),
				m.subagentWidgetInfos(),
				m.OutputBox.LiveStatus,
			)
			m.outputBoxDirty = true
		}
		if sessionUpdate.Selection != nil {
			if exitAltCmd := m.openModelSelector(sessionUpdate.Selection); exitAltCmd != nil {
				sessionUpdate.Command = tea.Batch(sessionUpdate.Command, exitAltCmd)
			}
		}
		switch msg := msg.(type) {
		case agentEventMsg:
			if msg.err != nil || (msg.event != nil && msg.event.End) {
				m.StopConfirmationUntil = time.Time{}
			}
		case agentEventBatchMsg:
			if msg.closed {
				m.StopConfirmationUntil = time.Time{}
			} else {
				for _, ev := range msg.batch {
					if ev != nil && ev.End {
						m.StopConfirmationUntil = time.Time{}
						break
					}
				}
			}
		case agentSendResultMsg:
			if msg.err != nil {
				m.StopConfirmationUntil = time.Time{}
			}
		}
		m.syncViewedTab(statusTime)
		if sessionUpdate.RefreshConversation || subagentTabsChanged {
			if sessionUpdate.PureStreamDelta && !subagentTabsChanged {
				m.outputBoxDirty = true
			} else {
				m.OutputBox.Refresh()
				m.outputBoxDirty = false
			}
		}
		if (sessionUpdate.RefreshConversation || sessionUpdate.WindowSize) &&
			!(sessionUpdate.PureStreamDelta && !sessionUpdate.WindowSize && m.WelcomeBannerPrinted && !m.PendingMainBufferClear) {
			if flushCmd := m.flushFinalizedScrollbackCmd(); flushCmd != nil {
				if sessionUpdate.Command == nil {
					sessionUpdate.Command = flushCmd
				} else {
					sessionUpdate.Command = tea.Batch(sessionUpdate.Command, flushCmd)
				}
			}
		}
		if traceBatch > 0 {
			streamTraceUpdate(traceBatch, sessionUpdate.PureStreamDelta, sessionUpdate.RefreshConversation, time.Since(traceUpdateStart))
		}
		return m, sessionUpdate.Command
	}
	switch msg := msg.(type) {
	case component.ModelSelectorSelectedMsg:
		if !m.ModelSelectorVisible || m.Selection == nil {
			return m, nil
		}
		m.modelInspectSeq++
		return m.submitSelection(&agent.CommandUIResult{OptionID: msg.OptionID})
	case component.ModelSelectorCanceledMsg:
		if !m.ModelSelectorVisible || m.Selection == nil {
			return m, nil
		}
		m.modelInspectSeq++
		return m.submitSelection(&agent.CommandUIResult{Cancelled: true})
	case component.ModelSelectorInspectMsg:
		if !m.ModelSelectorVisible {
			return m, nil
		}
		m.modelInspectSeq++
		seq := m.modelInspectSeq
		optionID := msg.OptionID
		providerKey := msg.ProviderKey
		modelID := msg.ModelID
		if client, ok := m.Agent.(modelInfoClient); ok {
			return m, func() tea.Msg {
				details, err := client.ModelInfo(context.Background(), providerKey, modelID)
				if err != nil && details.Error == "" {
					details.ProviderKey = providerKey
					details.ModelID = modelID
					details.Error = err.Error()
				}
				return modelInfoLoadedMsg{seq: seq, optionID: optionID, details: details}
			}
		}
		if direct, ok := m.Agent.(interface {
			InspectModel(context.Context, string, string) agent.ModelDetails
		}); ok {
			return m, func() tea.Msg {
				details := direct.InspectModel(context.Background(), providerKey, modelID)
				return modelInfoLoadedMsg{seq: seq, optionID: optionID, details: details}
			}
		}
		return m, func() tea.Msg {
			return modelInfoLoadedMsg{
				seq:      seq,
				optionID: optionID,
				details: agent.ModelDetails{
					ProviderKey: providerKey,
					ModelID:     modelID,
					Error:       "model inspection unavailable",
				},
			}
		}
	case modelInfoLoadedMsg:
		if !m.ModelSelectorVisible || msg.seq != m.modelInspectSeq {
			return m, nil
		}
		m.ModelSelector.SetInspectDetails(msg.optionID, msg.details)
		return m, nil
	case component.SettingsPaletteToggleMsg:
		return m.toggleSetting(msg.Key)
	case component.SettingsPaletteCloseMsg:
		return m.closeSettingsPalette()
	case contextUsageLoadedMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(msg.err)
			return m, nil
		}
		m.ModelSelectorVisible = false
		m.Selection = nil
		m.SettingsPaletteVisible = false
		m.SessionBrowserVisible = false
		m.DirBrowserVisible = false
		m.InspectPanelVisible = false
		m.ShortcutHelpVisible = false
		m.RenamePromptVisible = false
		m.BackgroundDrawerOpen = false
		m.ContextPanel = component.NewContextPanelModel(msg.usage)
		m.ContextPanel.SpeedStats = m.effectiveContextSpeedStats(msg.speedStats)
		m.ContextPanel.CanCompact = !m.Receiving && m.SessionRole != "viewer"
		m.ContextPanelVisible = true
		m.Focus = FocusContextPanel
		m.InputBox.Blur()
		m.resize(m.ViewWidth, m.ViewHeight)
		return m, nil
	case component.ContextPanelCloseMsg:
		return m.closeContextPanel()
	case component.ContextPanelCompactMsg:
		updated, focusCmd := m.closeContextPanel()
		if updated.Receiving || updated.SessionRole == "viewer" {
			return updated, focusCmd
		}
		nextModel, compactCmd := updated.Update(component.InputSubmitMsg{Value: "/" + string(agent.CommandCompact)})
		return nextModel, tea.Batch(focusCmd, compactCmd)
	case sessionSkillsLoadedMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(msg.err)
			return m, nil
		}
		m.InputBox.SetSkills(msg.snapshot.Skills)
		return m.showInspectPanel(component.NewSkillsPanelModel(msg.snapshot))
	case sessionToolsLoadedMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(msg.err)
			return m, nil
		}
		return m.showInspectPanel(component.NewToolsPanelModel(msg.snapshot))
	case component.InspectPanelCloseMsg:
		return m.closeInspectPanel()
	case component.RenamePromptCancelMsg:
		return m.closeRenamePrompt()
	case component.RenamePromptSubmitMsg:
		updated, focusCmd := m.closeRenamePrompt()
		renamed, renameCmd := updated.renameCurrentSession(msg.Title)
		return renamed, tea.Batch(focusCmd, renameCmd)
	case tea.KeyMsg:
		if handled, cmd := m.GlobalState.handleForceQuitPromptKey(msg); handled {
			return m, cmd
		}
		if msg.String() != "ctrl+c" && msg.String() != "ctrl+d" {
			m.clearQuitConfirm()
		}
		if msg.String() == "ctrl+c" || msg.String() == "ctrl+d" {
			return m.handleQuitShortcut(msg.String())
		}
		if m.SessionLoadingVisible {
			return m, nil
		}
		if m.ShortcutHelpVisible {
			var cmd tea.Cmd
			m.ShortcutHelp, cmd = m.ShortcutHelp.Update(msg)
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, cmd
		}
		if m.RenamePromptVisible {
			var cmd tea.Cmd
			m.RenamePrompt, cmd = m.RenamePrompt.Update(msg)
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, cmd
		}
		if msg.String() == "?" && m.Focus == FocusInputBox && m.InputBox.Value() == "" && !m.hasAnyOverlayOpen() {
			return m.openShortcutHelp()
		}
		if msg.String() == "ctrl+o" && m.Focus == FocusInputBox && !m.hasAnyOverlayOpen() {
			return m.openExternalEditor()
		}
		if msg.String() == "ctrl+g" {
			if m.SessionBrowserVisible {
				return m.closeSessionBrowser()
			}
			if m.ModelSelectorVisible || m.SettingsPaletteVisible || m.ExecutorsPopupVisible || m.RewindPickerVisible || m.ContextPanelVisible || m.DirBrowserVisible || m.InspectPanelVisible {
				return m, nil
			}
			m.BackgroundDrawerOpen = false
			return m.openSessionBrowser()
		}
		if m.SessionBrowserVisible {
			var cmd tea.Cmd
			m.SessionBrowser, cmd = m.SessionBrowser.Update(msg)
			return m, cmd
		}
		if m.RewindPickerVisible {
			var cmd tea.Cmd
			m.RewindPicker, cmd = m.RewindPicker.Update(msg)
			return m, cmd
		}
		if m.DirBrowserVisible {
			if m.dirBrowserSwitchInFlight {
				return m, nil
			}
			var cmd tea.Cmd
			m.DirBrowser, cmd = m.DirBrowser.Update(msg)
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, cmd
		}
		if m.InspectPanelVisible {
			var cmd tea.Cmd
			m.InspectPanel, cmd = m.InspectPanel.Update(msg)
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, cmd
		}
		if msg.String() == "ctrl+b" && m.Receiving {
			if _, isHub := m.hubClient(); isHub {
				agentClient := m.Agent
				return m, func() tea.Msg {
					if bg, ok := agentClient.(interface{ BackgroundSubagents() bool }); ok {
						if bg.BackgroundSubagents() {
							return hubBackgroundOpResultMsg{handled: true}
						}
					}
					if bgBash, ok := agentClient.(interface{ BackgroundBash() bool }); ok {
						if bgBash.BackgroundBash() {
							return hubBackgroundOpResultMsg{handled: true}
						}
					}
					return hubBackgroundOpResultMsg{handled: false}
				}
			}
			if bg, ok := m.Agent.(interface{ BackgroundSubagents() bool }); ok {
				if bg.BackgroundSubagents() {
					return m, nil
				}
			}
			if bgBash, ok := m.Agent.(interface{ BackgroundBash() bool }); ok {
				if bgBash.BackgroundBash() {
					return m, nil
				}
			}
		}
		if msg.String() == "ctrl+n" && m.CycleTab(1) {
			if m.ActiveSubagentTab() != nil {
				m.OutputBox.ResetCapture()
				m.OutputBox.FocusedRow = -1
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), tea.Batch(enterFocusModeCmd(m.MouseMode), m.loadSubagentTranscriptCmd(m.ActiveTabID))
			}
			m.activateCurrentTab()
			return m, nil
		}
		if msg.String() == "ctrl+b" && m.CycleTab(-1) {
			if m.ActiveSubagentTab() != nil {
				m.OutputBox.ResetCapture()
				m.OutputBox.FocusedRow = -1
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), tea.Batch(enterFocusModeCmd(m.MouseMode), m.loadSubagentTranscriptCmd(m.ActiveTabID))
			}
			m.activateCurrentTab()
			return m, nil
		}
		if !m.ModelSelectorVisible && m.tailPaging != nil {
			// In-conversation transcript_tail paging; a session without
			// paging keeps plain typing.
			switch msg.String() {
			case "[":
				return m.pageTranscript(-1)
			case "]":
				return m.pageTranscript(1)
			}
		}
		if m.ModelSelectorVisible {
			var cmd tea.Cmd
			m.ModelSelector, cmd = m.ModelSelector.Update(msg)
			return m, cmd
		}
		if m.Focus == FocusBackgroundDrawer && m.BackgroundDrawerOpen && !m.SettingsPaletteVisible && !m.ExecutorsPopupVisible {
			if msg.String() == "ctrl+f" {
				m.BackgroundDrawerOpen = false
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), enterFocusModeCmd(m.MouseMode)
			}
			return m.handleBackgroundDrawerKey(msg)
		}
		if msg.String() == "ctrl+a" && !m.ModelSelectorVisible && !m.SettingsPaletteVisible && !m.ExecutorsPopupVisible && !m.SessionBrowserVisible && !m.DirBrowserVisible && !m.RewindPickerVisible && !m.ContextPanelVisible && !m.InspectPanelVisible && m.hasAnyBackgroundEntries() {
			m.openBackgroundDrawer()
			return m, nil
		}
		if msg.Type == tea.KeyCtrlP {
			if m.SettingsPaletteVisible {
				return m.closeSettingsPalette()
			}
			m.paletteSavedDraft = m.InputBox.Value()
			m.paletteSaveActive = true
			m.InputBox.SetValue("/")
			m.InputBox.ResetPaletteDismiss()
			m.PromptDraft = m.InputBox.Value()
			m.Focus = FocusInputBox
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, m.InputBox.Focus()
		}
		if m.SettingsPaletteVisible {
			if msg.String() == "esc" {
				return m.closeSettingsPalette()
			}
			var cmd tea.Cmd
			m.SettingsPalette, cmd = m.SettingsPalette.Update(msg)
			return m, cmd
		}
		if m.ContextPanelVisible {
			var cmd tea.Cmd
			m.ContextPanel, cmd = m.ContextPanel.Update(msg)
			return m, cmd
		}
		if m.QueueOverlayVisible {
			if msg.String() == "ctrl+c" || msg.String() == "ctrl+d" {
				return m.handleQuitShortcut(msg.String())
			}
			var cmd tea.Cmd
			m.QueueOverlay, cmd = m.QueueOverlay.Update(msg)
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, cmd
		}
		if m.ExecutorsPopupVisible {
			return m, nil
		}
		if msg.String() == "ctrl+f" {
			m.restoreCtrlPPaletteDraft(true)
			m.PromptDraft = m.InputBox.Value()
			m.PromptCursorLine, m.PromptCursorCol = m.InputBox.CursorPos()
			return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), enterFocusModeCmd(m.MouseMode)
		}
		if msg.String() == "esc" && m.GlobalState.isSandboxInitiating() {
			return m.cancelSandboxInitiation()
		}
		if msg.String() == "esc" && m.Receiving {
			now := time.Now()
			if m.stopConfirmationActive(now) {
				m.StopConfirmationUntil = time.Time{}
				cmd := m.GlobalState.requestCancellation()
				m.updateTurnStatus(now)
				return m, cmd
			}
			m.StopConfirmationUntil = now.Add(stopConfirmationWindow)
			m.updateTurnStatus(now)
			return m, nil
		}
		if msg.String() == "tab" && m.Focus == FocusInputBox && !m.InputBox.SkillPaletteOpen() {
			return m, nil
		}
		if m.Focus == FocusInputBox && (msg.Type == tea.KeyPgUp || msg.Type == tea.KeyPgDown) {
			if m.outputBoxDirty {
				m.OutputBox.Refresh()
				m.outputBoxDirty = false
			}
			var cmd tea.Cmd
			m.OutputBox, cmd = m.OutputBox.Update(msg)
			return m, cmd
		}
		if m.Focus == FocusInputBox && (msg.String() == "up" || msg.String() == "down") {
			if m.InputBox.PaletteRows() > 0 {
				var cmd tea.Cmd
				m.InputBox, cmd = m.InputBox.Update(msg)
				m.PromptDraft = m.InputBox.Value()
				return m, cmd
			}
			if msg.String() == "down" && m.PromptHistoryIndex == -1 && m.InputBox.TextArea.Line() == m.InputBox.TextArea.LineCount()-1 && m.hasAnyBackgroundEntries() {
				m.openBackgroundDrawer()
				return m, nil
			}
			if msg.String() == "up" && m.InputBox.CursorAtInputStart() {
				m.navigatePromptHistory(msg.String())
				m.restoreCtrlPPaletteDraft(false)
				m.InputBox.CursorToInputStart()
				return m, nil
			}
			if msg.String() == "up" && m.InputBox.TextArea.Line() == 0 {
				m.InputBox.CursorToLineStart()
				return m, nil
			}
			if msg.String() == "down" && m.InputBox.CursorAtInputEnd() {
				m.navigatePromptHistory(msg.String())
				m.restoreCtrlPPaletteDraft(false)
				return m, nil
			}
			if msg.String() == "down" && m.InputBox.TextArea.Line() == m.InputBox.TextArea.LineCount()-1 {
				m.InputBox.CursorToLineEnd()
				return m, nil
			}
			var cmd tea.Cmd
			m.InputBox, cmd = m.InputBox.Update(msg)
			m.PromptDraft = m.InputBox.Value()
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, cmd
		}
		if m.Focus == FocusInputBox {
			m.resetPromptHistoryNavigation()
		}
	}

	if m.Focus == FocusRenamePrompt && m.RenamePromptVisible {
		var cmd tea.Cmd
		m.RenamePrompt, cmd = m.RenamePrompt.Update(msg)
		return m, cmd
	}
	if m.Focus == FocusInputBox {
		if keyMsg, ok := msg.(tea.KeyMsg); ok && key.Matches(keyMsg, m.InputBox.TextArea.KeyMap.InsertNewline) && m.ViewWidth > 0 && m.ViewHeight > 0 {
			chromeHeight := m.activeStatusBarHeight() + m.footerBarHeight() + m.backgroundBarHeight()
			available := m.ViewHeight - chromeHeight
			if available >= 10 {
				draftLines := m.InputBox.VisualLineCount(m.ViewWidth) + 1
				m.InputBox.SetSize(m.ViewWidth, dynamicInputBoxHeight(available, draftLines))
			}
		}
		previousValue := m.InputBox.Value()
		previousLine, previousCol := m.InputBox.CursorPos()
		previousPaletteCount := m.InputBox.PaletteMatchCount()
		var cmd tea.Cmd
		m.InputBox, cmd = m.InputBox.Update(msg)
		m.PromptDraft = m.InputBox.Value()
		curLine, curCol := m.InputBox.CursorPos()
		if m.PromptDraft != previousValue || m.InputBox.PaletteMatchCount() != previousPaletteCount {
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		if m.PromptDraft != previousValue || curLine != previousLine || curCol != previousCol {
			m.saveCurrentSessionDraft()
		}
		m.restoreCtrlPPaletteDraft(false)
		return m, cmd
	}
	return m, nil
}

var mainStatusPeekColors = []lipgloss.Color{
	"#0F766E",
	"#2563EB",
	"#9333EA",
	"#C2410C",
}

func (m *BasicStateModel) advanceStatusSpinner() {
	if m.statusActive && m.viewedGlobalState().PauseState != agent.PauseStatePaused {
		m.statusSpinner, _ = m.statusSpinner.Update(m.statusSpinner.Tick())
	}
}

func (m *BasicStateModel) setTokenPeek(token string) {
	peek := component.FormatTokenPeek(token)
	if peek == "" {
		m.peekToken = ""
		return
	}
	if peek == m.peekToken {
		return
	}
	m.peekToken = peek
	m.peekColor = (m.peekColor + 1) % len(mainStatusPeekColors)
}

func (m *BasicStateModel) updateTurnStatus(now time.Time) {
	prevActive := m.statusActive
	state := m.viewedGlobalState()
	if m.ExecutorLabel == "" {
		m.ExecutorLabel = "local"
	}
	if state.AgentName == "" {
		state.AgentName = "default"
	}
	if state.ProviderName == "" {
		state.ProviderName = "-"
	}
	if state.ModelID == "" {
		state.ModelID = "-"
	}
	if state.PauseState == agent.PauseStatePaused {
		m.freezeTokenRates(now)
	}
	m.setTokenPeek(state.LatestToken)
	m.statusActive = state.Receiving || m.GlobalState.isSandboxInitiating() || m.stopConfirmationActive(now) ||
		state.PauseState == agent.PauseStatePausing || state.PauseState == agent.PauseStatePaused
	m.OutputBox.SyncMetadataNoRefresh(
		state.PauseState,
		m.bashWidgetStatuses(),
		m.bashLiveDataMap(m.canTerminateBash()),
		m.canTerminateBash(),
		m.subagentWidgetInfos(),
		outputLiveStatus(state, now),
	)
	m.outputBoxDirty = true
	defer func() {
		if prevActive != m.statusActive && m.ViewWidth > 0 && m.ViewHeight > 0 {
			m.resize(m.ViewWidth, m.ViewHeight)
		}
	}()
	if warning := persistenceWarningText(state.SessionError); warning != "" {
		m.StatusText = "Save warning"
		m.APIStatusText = warning
		return
	}
	if m.GlobalState.isSandboxInitiating() {
		m.StatusText = "Starting sandbox"
		m.APIStatusText = "Press Esc to cancel"
		return
	}
	if m.stopConfirmationActive(now) {
		m.StatusText = "Press again to stop the current response"
		m.APIStatusText = "Esc again within 2s"
		return
	}
	if state.SessionError != "" {
		m.StatusText = "Failed"
		m.APIStatusText = state.SessionError
		return
	}
	if state.PauseState == agent.PauseStatePaused {
		m.StatusText = "Paused — safe to sleep (/unpause to resume)"
		if len(state.PauseBlockers) > 0 {
			m.APIStatusText = "Note: " + strings.Join(state.PauseBlockers, ", ") + " still running"
		} else {
			m.APIStatusText = "Safe to sleep"
		}
		return
	}
	if state.PauseState == agent.PauseStatePausing {
		if len(state.PauseBlockers) > 0 {
			m.StatusText = "Pausing... (waiting for " + strings.Join(state.PauseBlockers, ", ") + ")"
			m.APIStatusText = "Waiting for " + strings.Join(state.PauseBlockers, ", ")
		} else {
			m.StatusText = "Pausing..."
			m.APIStatusText = "Waiting for safe checkpoint"
		}
		return
	}
	if state.Receiving && state.CancelRequested {
		m.StatusText = "Canceling"
		m.APIStatusText = "Stopping current response"
		return
	}
	if state.Receiving && queueStatusText(state) != "" {
		// Plan §9: while receiving, the busy-state status line carries the
		// queue summary ("queue: N" / "queue: N (paused)") so a queued
		// instruction is never mistaken for a lost prompt. It outranks the
		// phase text — the queue state is the actionable fact during a busy
		// turn — and never applies while idle (nothing to await). Cancelling
		// is checked above so it always wins when the user asks to stop.
		m.StatusText = queueStatusText(state)
		if elapsed := queueStatusElapsed(state, now); elapsed > 0 {
			m.APIStatusText = "Active · " + elapsed.String()
		} else {
			m.APIStatusText = "Active"
		}
		return
	}
	m.StopConfirmationUntil = time.Time{}
	elapsed := time.Duration(0)
	if !state.LastActivity.IsZero() && now.After(state.LastActivity) {
		elapsed = now.Sub(state.LastActivity).Round(time.Second)
	}
	if state.TurnPhase == agent.TurnPhaseNoRecentActivity {
		m.StatusText = "No activity · " + elapsed.String()
		m.APIStatusText = "No activity observed"
		return
	}
	switch state.TurnPhase {
	case agent.TurnPhaseConnecting:
		m.StatusText, m.APIStatusText = "Connecting", "Active · "+elapsed.String()
	case agent.TurnPhaseSendingRequest:
		if state.TurnDetail != "" {
			m.StatusText = "Sending " + state.TurnDetail
		} else {
			m.StatusText = "Sending request"
		}
		m.APIStatusText = "Active · " + elapsed.String()
	case agent.TurnPhaseEvaluatingContext:
		m.StatusText = "Evaluating context"
		if state.TurnDetail != "" {
			m.APIStatusText = state.TurnDetail + " · " + elapsed.String()
		} else {
			m.APIStatusText = "Active · " + elapsed.String()
		}
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		m.StatusText, m.APIStatusText = "Streaming", "Active · "+elapsed.String()
	case agent.TurnPhaseStreamingToolCall:
		if state.TurnDetail != "" {
			m.StatusText = "Preparing " + state.TurnDetail
		} else {
			m.StatusText = "Receiving tool call"
		}
		m.APIStatusText = "Active · " + elapsed.String()
	case agent.TurnPhaseExecutingTool:
		toolDetail := state.TurnDetail
		if toolDetail == "" {
			toolDetail = "tool"
		}
		m.StatusText, m.APIStatusText = "Running "+toolDetail, "Active · "+elapsed.String()
	case agent.TurnPhaseWaitingForModel:
		m.StatusText, m.APIStatusText = "Waiting for model", "Active · "+elapsed.String()
	case agent.TurnPhaseWaitingForSubagent:
		m.StatusText, m.APIStatusText = "Waiting for subagent", "Active · "+elapsed.String()
	case agent.TurnPhaseCheckingProvider:
		m.StatusText, m.APIStatusText = "Waiting for model", "Checking provider · "+elapsed.String()
	case agent.TurnPhaseProviderReachable:
		m.StatusText, m.APIStatusText = "Waiting for model", "Provider reachable · "+elapsed.String()
	case agent.TurnPhaseProviderUnavailable:
		m.StatusText, m.APIStatusText = "Waiting for model", "Provider unavailable · "+elapsed.String()
	case agent.TurnPhaseCompacting:
		if state.TurnDetail == string(session.CompactionStagePriorContext) {
			m.StatusText, m.APIStatusText = "Compacting prior context", "Active · "+elapsed.String()
		} else {
			m.StatusText, m.APIStatusText = "Compacting recent work", "Active · "+elapsed.String()
		}
	case agent.TurnPhaseCompacted:
		m.StatusText, m.APIStatusText = "Ready", "-"
	case agent.TurnPhaseCompleted:
		m.StatusText, m.APIStatusText = "Ready", "-"
	case agent.TurnPhaseCanceled:
		m.StatusText, m.APIStatusText = "Canceled", "-"
	case agent.TurnPhaseFailed:
		m.StatusText, m.APIStatusText = "Failed", "Request failed"
	default:
		if state.Receiving {
			m.StatusText, m.APIStatusText = "Waiting for model", "Active · "+elapsed.String()
		} else {
			m.StatusText, m.APIStatusText = "Ready", "-"
		}
	}
}

func (m BasicStateModel) viewedGlobalState() GlobalState {
	return m.GlobalState.viewedState()
}

func (g GlobalState) viewedState() GlobalState {
	state := g
	if tab := g.ActiveSubagentTab(); tab != nil {
		state.AgentName = tab.Name
		state.ProviderName = tab.ProviderName
		state.ModelID = tab.ModelID
		state.SessionError = tab.Error
		state.LatestToken = tab.LatestToken
		state.TurnState = tab.TurnState
	}
	return state
}

// outputLiveStatus returns the ephemeral live status line shown at the bottom
// of the output box whenever no visible assistant text or reasoning is actively
// printing. Visible text/reasoning streaming and completed turns return "" so
// the temporary widget disappears.
func outputLiveStatus(state GlobalState, now time.Time) string {
	if !state.Receiving || state.CancelRequested {
		return ""
	}
	elapsed := time.Duration(0)
	if !state.LastActivity.IsZero() && now.After(state.LastActivity) {
		elapsed = now.Sub(state.LastActivity).Round(time.Second)
	}
	switch state.TurnPhase {
	case "", agent.TurnPhaseConnecting:
		if elapsed >= 5*time.Second {
			return "Connecting... " + elapsed.String()
		}
		return "Connecting..."
	case agent.TurnPhaseSendingRequest:
		if state.TurnDetail != "" {
			return "↑ Sending " + state.TurnDetail + "..."
		}
		return "↑ Sending request..."
	case agent.TurnPhaseEvaluatingContext:
		if state.TurnDetail != "" {
			return fmt.Sprintf("◌ Evaluating context (%s)... %s", state.TurnDetail, elapsed.String())
		}
		return "◌ Evaluating context... " + elapsed.String()
	case agent.TurnPhaseWaitingForModel:
		if elapsed >= 5*time.Second {
			return "↑ Sending tool results... " + elapsed.String()
		}
		return "↑ Sending tool results..."
	case agent.TurnPhaseStreamingToolCall:
		name := state.TurnDetail
		if name == "" {
			name = "tool call"
		}
		if state.ToolCallBytes > 0 {
			return fmt.Sprintf("↓ Preparing %s... %s", name, formatLiveByteSize(state.ToolCallBytes))
		}
		return fmt.Sprintf("↓ Preparing %s...", name)
	case agent.TurnPhaseExecutingTool:
		name := state.TurnDetail
		if name == "" {
			name = "tool"
		}
		if elapsed > 0 {
			return fmt.Sprintf("⚙ Running %s... %s", name, elapsed.String())
		}
		return fmt.Sprintf("⚙ Running %s...", name)
	case agent.TurnPhaseNoRecentActivity:
		dur := elapsed.String()
		if elapsed == 0 && state.TurnDetail != "" {
			dur = state.TurnDetail
		}
		return "⚠ Waiting for provider... " + dur
	case agent.TurnPhaseCheckingProvider:
		return "⚠ Waiting for provider (checking reachability)... " + elapsed.String()
	case agent.TurnPhaseProviderReachable:
		if !state.ProviderReachableAt.IsZero() {
			return fmt.Sprintf("⚠ Waiting for provider (reachable at %s)... %s", state.ProviderReachableAt.Local().Format("15:04"), elapsed.String())
		}
		return "⚠ Waiting for provider (reachable)... " + elapsed.String()
	case agent.TurnPhaseProviderUnavailable:
		return "⚠ Waiting for provider (unavailable)... " + elapsed.String()
	default:
		return ""
	}
}

func formatLiveByteSize(n int) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		if n >= 10*1024 {
			return fmt.Sprintf("%d KB", (n+512)/1024)
		}
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (m *BasicStateModel) syncViewedTab(now time.Time) {
	m.syncPromptIdentity()
	m.updateTurnStatus(now)
}

func (m *BasicStateModel) syncPromptIdentity() {
	m.InputBox.Model = m.ModelID
	if m.InputBox.Model == "" {
		m.InputBox.Model = "-"
	}
	m.InputBox.Provider = m.ProviderName
	if m.InputBox.Provider == "" {
		m.InputBox.Provider = "-"
	}
}

func (m *BasicStateModel) bindActiveConversation(refresh bool) {
	conversation := m.ActiveConversation()
	if conversation == nil {
		return
	}
	m.OutputBox.Conversation = conversation
	m.OutputBox.Transcript = conversation.Transcript
	if refresh {
		m.OutputBox.Refresh()
	}
}

func (m *BasicStateModel) activateCurrentTab() {
	m.ActiveTabID = ""
	m.bindActiveConversation(true)
	m.Focus = FocusInputBox
	m.OutputBox.Focused = false
	m.InputBox.Focus()
	m.syncSessionTitle()
	m.syncViewedTab(time.Now())
	m.resize(m.ViewWidth, m.ViewHeight)
}

func subagentStatusIcon(status agent.SubagentStatus) string {
	switch status {
	case agent.SubagentStatusRunning:
		return "●"
	case agent.SubagentStatusWaitingForSubagent:
		return "…"
	case agent.SubagentStatusSucceeded:
		return "✓"
	case agent.SubagentStatusFailed:
		return "!"
	case agent.SubagentStatusCanceled:
		return "×"
	default:
		return "○"
	}
}

func (m BasicStateModel) stopConfirmationActive(now time.Time) bool {
	return !m.StopConfirmationUntil.IsZero() && now.Before(m.StopConfirmationUntil)
}

func (m BasicStateModel) now() time.Time {
	return m.GlobalState.now()
}

// queueStatusText is the "queue: N" / "queue: N (paused)" summary the
// busy-state status line shows while receiving (plan §9). It counts the live
// queue items — todo, doing, and pending_user — the ones the turn boundary
// will eventually act on; done and discarded items are history. Empty queue
// renders no status text at all.
func queueStatusText(state GlobalState) string {
	live := 0
	for _, item := range state.QueueItems {
		switch item.State {
		case wire.ItemStateTodo, wire.ItemStateDoing, wire.ItemStatePendingUser:
			live++
		}
	}
	if live == 0 {
		return ""
	}
	if state.QueuePaused {
		return fmt.Sprintf("queue: %d (paused)", live)
	}
	return fmt.Sprintf("queue: %d", live)
}

// queueStatusElapsed is the wall time since the last observed activity, used
// for the queue status line's secondary text; zero when it cannot be derived.
func queueStatusElapsed(state GlobalState, now time.Time) time.Duration {
	if state.LastActivity.IsZero() || !now.After(state.LastActivity) {
		return 0
	}
	return now.Sub(state.LastActivity).Round(time.Second)
}

func (m BasicStateModel) quitBlockerReason() string {
	switch {
	case m.Receiving && m.CancelRequested:
		return "Cancellation is still waiting on the hub"
	case m.GlobalState.isSandboxInitiating():
		return "Sandbox is still starting"
	case m.SessionLoadingVisible || m.SessionBrowserVisible || m.RewindPickerVisible || m.DirBrowserVisible:
		return "Waiting for hub response"
	case m.SessionError != "":
		return "Hub connection dropped or unresponsive"
	default:
		return ""
	}
}

func (m BasicStateModel) hasAnyOverlayOpen() bool {
	return m.ModelSelectorVisible || m.SettingsPaletteVisible ||
		m.ExecutorsPopupVisible || m.SessionBrowserVisible || m.SessionLoadingVisible || m.DirBrowserVisible ||
		m.RewindPickerVisible || m.BackgroundDrawerOpen || m.ContextPanelVisible ||
		m.InspectPanelVisible || m.QueueOverlayVisible || m.ShortcutHelpVisible ||
		m.RenamePromptVisible
}

func (m BasicStateModel) handleQuitShortcut(shortcut string) (tea.Model, tea.Cmd) {
	if shortcut == "ctrl+c" {
		if m.ShortcutHelpVisible {
			m.clearQuitConfirm()
			return m.closeShortcutHelp()
		}
		if m.RenamePromptVisible {
			m.clearQuitConfirm()
			return m.closeRenamePrompt()
		}
		if m.Focus == FocusInputBox && !m.hasAnyOverlayOpen() && m.InputBox.Value() != "" {
			m.clearQuitConfirm()
			m.resetPromptHistoryNavigation()
			m.paletteSaveActive = false
			m.paletteSavedDraft = ""
			m.InputBox.ClearWithUndo()
			m.PromptDraft = ""
			m.saveCurrentSessionDraft()
			m.resize(m.ViewWidth, m.ViewHeight)
			return m, nil
		}
		if m.Receiving && !m.CancelRequested &&
			!m.SessionBrowserVisible && !m.RewindPickerVisible && !m.DirBrowserVisible &&
			!m.GlobalState.isSandboxInitiating() && m.SessionError == "" {
			m.clearQuitConfirm()
			cmd := m.GlobalState.requestCancellation()
			m.updateTurnStatus(m.now())
			return m, cmd
		}
	}
	if reason := m.quitBlockerReason(); reason != "" {
		m.clearQuitConfirm()
		m.GlobalState.openForceQuitPrompt(reason)
		return m, nil
	}
	if shortcut == "ctrl+c" {
		now := m.now()
		if m.quitConfirmActive(now) && m.quitConfirmShortcut == "Ctrl+C" {
			m.clearQuitConfirm()
			return m, tea.Quit
		}
		return m, m.armQuitConfirm("Ctrl+C", now)
	}
	now := m.now()
	if m.quitConfirmActive(now) && m.quitConfirmShortcut == "Ctrl+D" {
		m.clearQuitConfirm()
		return m, tea.Quit
	}
	return m, m.armQuitConfirm("Ctrl+D", now)
}

func (m BasicStateModel) hasRunningSession() bool {
	return m.Receiving || m.HasRunningSubagents() || m.runningBackgroundBashCount() > 0 || len(m.RunningSessions) > 0
}

func (m *BasicStateModel) ensureBrowserSpinnerTick() tea.Cmd {
	if !m.SessionBrowserVisible || !m.SessionBrowser.HasRunningRow() {
		return nil
	}
	runtime := m.ensureRuntime()
	if runtime.spinnerTickScheduled {
		return nil
	}
	runtime.spinnerTickScheduled = true
	return spinnerTick()
}

func (m BasicStateModel) quitConfirmActive(now time.Time) bool {
	return m.quitConfirmShortcut != "" && !m.quitConfirmUntil.IsZero() && now.Before(m.quitConfirmUntil)
}

func (m *BasicStateModel) clearQuitConfirm() {
	m.quitConfirmShortcut = ""
	m.quitConfirmUntil = time.Time{}
}

func (m *BasicStateModel) armQuitConfirm(shortcut string, now time.Time) tea.Cmd {
	window := quitConfirmWindow
	if m.hasRunningSession() {
		window = quitConfirmRunningWindow
	}
	m.quitConfirmShortcut = shortcut
	m.quitConfirmUntil = now.Add(window)
	return tea.Tick(window, func(time.Time) tea.Msg { return quitConfirmExpiredMsg{} })
}

func (m BasicStateModel) submitSelection(result *agent.CommandUIResult) (tea.Model, tea.Cmd) {
	selection := m.Selection
	m.Selection = nil
	m.ModelSelectorVisible = false
	updated, focusCmd := m.restoreInputFocus()
	model := updated.(BasicStateModel)
	model.resize(model.ViewWidth, model.ViewHeight)
	request := &agent.Request{
		Kind: agent.RequestKindCommand,
		ID:   selection.CommandID,
		Command: &agent.UserCommand{
			Name:         selection.Name,
			Continuation: selection.Continuation,
			Result:       result,
		},
	}
	return model, tea.Batch(focusCmd, sendAgentRequest(model.Agent, request))
}

func (m *BasicStateModel) navigatePromptHistory(direction string) {
	if direction == "up" {
		if len(m.PromptHistory) == 0 {
			return
		}
		if m.PromptHistoryIndex == -1 {
			m.PromptHistoryDraft = m.InputBox.Value()
			m.PromptHistoryIndex = 0
		} else if m.PromptHistoryIndex < len(m.PromptHistory)-1 {
			m.PromptHistoryIndex++
		}
		m.InputBox.SetValue(m.PromptHistory[m.PromptHistoryIndex].Content)
		m.PromptDraft = m.InputBox.Value()
		m.saveCurrentSessionDraft()
		m.resize(m.ViewWidth, m.ViewHeight)
		return
	}

	if m.PromptHistoryIndex == -1 {
		return
	}
	if m.PromptHistoryIndex == 0 {
		m.InputBox.SetValue(m.PromptHistoryDraft)
		m.PromptDraft = m.InputBox.Value()
		m.saveCurrentSessionDraft()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.resetPromptHistoryNavigation()
		return
	}
	m.PromptHistoryIndex--
	m.InputBox.SetValue(m.PromptHistory[m.PromptHistoryIndex].Content)
	m.PromptDraft = m.InputBox.Value()
	m.saveCurrentSessionDraft()
	m.resize(m.ViewWidth, m.ViewHeight)
}

func (m *BasicStateModel) resetPromptHistoryNavigation() {
	m.PromptHistoryIndex = -1
	m.PromptHistoryDraft = ""
}

func activityTick() tea.Cmd {
	return tea.Tick(time.Second, func(now time.Time) tea.Msg { return activityTickMsg(now) })
}

// spinnerTick drives spinner animation at the dot spinner's frame rate,
// independent of the 1 Hz activity tick.
func spinnerTick() tea.Cmd {
	return tea.Tick(component.ClockwiseDot.FPS, func(now time.Time) tea.Msg { return spinnerTickMsg(now) })
}

func (m BasicStateModel) restoreInputFocus() (tea.Model, tea.Cmd) {
	m.Focus = FocusInputBox
	return m, m.InputBox.Focus()
}

func (m BasicStateModel) hasAltScreenOverlayOpen() bool {
	return m.ExecutorsPopupVisible || m.RewindPickerVisible || m.QueueOverlayVisible
}

func (m *BasicStateModel) enterAltScreenOverlayCmd() tea.Cmd {
	if m.InAltScreenOverlay {
		return nil
	}
	m.InAltScreenOverlay = true
	return tea.EnterAltScreen
}

func (m *BasicStateModel) exitAltScreenOverlayCmd() tea.Cmd {
	if !m.InAltScreenOverlay || m.hasAltScreenOverlayOpen() {
		return nil
	}
	m.InAltScreenOverlay = false
	if flushCmd := m.flushFinalizedScrollbackCmd(); flushCmd != nil {
		return tea.Sequence(tea.ExitAltScreen, flushCmd)
	}
	return tea.ExitAltScreen
}

func (m BasicStateModel) inlinePickerMaxHeight(viewHeight int) int {
	if viewHeight <= 0 {
		return 0
	}
	// Reserve fixed chrome (active status bar + footer bar + at least 1 row for InputBox)
	// so inline pickers never cause BasicStateModel.View() to exceed ViewHeight.
	fixedChrome := m.activeStatusBarHeight() + m.footerBarHeight() + 1
	remaining := viewHeight - fixedChrome
	if remaining <= 0 {
		return 0
	}
	return min(12, max(4, viewHeight/2), remaining)
}

func (m BasicStateModel) inlineModelSelectorHeight(viewHeight int) int {
	if !m.ModelSelectorVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	h := m.ModelSelector.Height
	if h <= 0 {
		h = maxH
	}
	return min(h, maxH)
}

func (m BasicStateModel) inlineSettingsPaletteHeight(viewHeight int) int {
	if !m.SettingsPaletteVisible || len(m.SettingsPalette.Items) == 0 {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	return min(len(m.SettingsPalette.Items)+2, maxH)
}

func (m BasicStateModel) inlineSessionBrowserHeight(viewHeight int) int {
	if !m.SessionBrowserVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	desired := max(4, len(m.SessionBrowser.Rows)+3)
	return min(desired, maxH)
}

func (m BasicStateModel) inlineDirBrowserHeight(viewHeight int) int {
	if !m.DirBrowserVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	rowCount := m.DirBrowser.VisibleRowCount()
	desired := max(4, rowCount+2)
	return min(desired, maxH)
}

func (m BasicStateModel) inlineContextPanelHeight(viewHeight int) int {
	if !m.ContextPanelVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	panel := m.ContextPanel
	panel.SetSize(max(1, m.ViewWidth), maxH)
	return min(panel.Height(), maxH)
}

func (m *BasicStateModel) resize(width, height int) {
	if width <= 0 || height <= 0 {
		return
	}

	maxPickerH := m.inlinePickerMaxHeight(height)
	m.ModelSelector.SetSize(max(1, width), max(1, maxPickerH))
	if m.ModelSelector.Height > maxPickerH && maxPickerH > 0 {
		m.ModelSelector.Height = maxPickerH
	}
	m.SettingsPalette.Width = min(56, width)
	m.SettingsPalette.Height = min(len(m.SettingsPalette.Items)+2, max(1, maxPickerH))
	m.ContextPanel.SetSize(max(1, width), max(1, maxPickerH))
	m.InspectPanel.SetSize(max(1, width), max(1, maxPickerH))
	m.ShortcutHelp.SetSize(max(1, width), max(1, maxPickerH))
	m.RenamePrompt.SetSize(max(1, width), max(1, maxPickerH))

	statusHeight := m.activeStatusBarHeight()
	footerHeight := m.footerBarHeight()
	bgBarHeight := m.backgroundBarHeight()
	inlinePickerHeight := m.inlineModelSelectorHeight(height) + m.inlineSettingsPaletteHeight(height) + m.inlineSessionBrowserHeight(height) + m.inlineDirBrowserHeight(height) + m.inlineContextPanelHeight(height) + m.inlineInspectPanelHeight(height) + m.inlineShortcutHelpHeight(height) + m.inlineRenamePromptHeight(height)
	chromeHeight := statusHeight + footerHeight + bgBarHeight + inlinePickerHeight
	available := max(1, height-chromeHeight)

	inputHeight := 0
	paletteRows := 0
	if available >= 10 {
		draftLines := m.InputBox.VisualLineCount(width)
		inputHeight = dynamicInputBoxHeight(available, draftLines)
		paletteRows = min(m.InputBox.PaletteMatchCount(), 5, available-1-inputHeight)
		if paletteRows < 0 {
			paletteRows = 0
		}
	} else {
		inputHeight = min(max(1, available-1), max(3, available/4))
		if available <= 1 {
			inputHeight = 1
		}
	}
	m.InputBox.SetPaletteRows(paletteRows)
	outputHeight := max(0, height-inputHeight-paletteRows-chromeHeight)

	m.InputBox.SetSize(width, max(1, inputHeight+paletteRows))
	m.OutputBox.SetSize(max(1, width-2), max(1, outputHeight-2-basicOutputMargin(outputHeight)))
	// Basic mode reclaims the two rows formerly used by the output border.
	m.OutputBox.SyncViewportHeight()

	m.ExecutorsPopup.Width = min(64, width)
	m.ExecutorsPopup.Height = min(max(1, height-2), 20)
	if m.QueueOverlayVisible {
		m.QueueOverlay.SetSize(width, height)
	}
	if m.SessionBrowserVisible {
		m.SessionBrowser.Width = max(1, width)
		m.SessionBrowser.Height = max(1, m.inlineSessionBrowserHeight(height))
	}
	if m.DirBrowserVisible {
		m.DirBrowser.Width = max(1, width)
		m.DirBrowser.Height = max(1, m.inlineDirBrowserHeight(height))
	}
	if m.RewindPickerVisible {
		m.RewindPicker.SetSize(width, height)
	}
	if m.SessionLoadingVisible {
		m.SessionLoading.SetSize(width, height)
	}
}

func (m *BasicStateModel) applyAgentCommands(agentCommands []agent.CommandInfo) {
	commands := make([]agent.CommandInfo, 0, len(agentCommands)+15)
	commands = append(commands, agentCommands...)
	commands = append(commands,
		agent.CommandInfo{Name: tuiSessionsCommand, Description: "List, resume, view, or delete conversation sessions"},
		agent.CommandInfo{Name: tuiSettingsCommand, Description: "Open the settings popup"},
		agent.CommandInfo{Name: tuiExecutorsCommand, Description: "Switch or setup the tool execution environment"},
		agent.CommandInfo{Name: tuiRewindCommand, Description: "Rewind conversation history to an earlier prompt"},
		agent.CommandInfo{Name: tuiFastForwardCommand, Description: "Fast-forward conversation history after a rewind"},
		agent.CommandInfo{Name: tuiRenameCommand, Description: "Rename the current conversation session"},
		agent.CommandInfo{Name: tuiPairCommand, Description: "Pair Web UI clients (approve, deny, pending, devices, revoke)"},
		agent.CommandInfo{Name: tuiContextCommand, Description: "Visualize current context window usage"},
		agent.CommandInfo{Name: tuiSkillsCommand, Description: "Inspect loaded skills for this session"},
		agent.CommandInfo{Name: tuiToolsCommand, Description: "Inspect available tools for this session"},
		agent.CommandInfo{Name: tuiPauseCommand, Description: "Opportunistically pause the session at the next safe checkpoint (safe for sleep)"},
		agent.CommandInfo{Name: tuiUnpauseCommand, Description: "Resume a paused session"},
		agent.CommandInfo{Name: tuiChdirCommand, Description: "Browse and change the working directory"},
		agent.CommandInfo{Name: tuiQueueCommand, Description: "List, edit, reorder, discard, and pause the instruction queue"},
		agent.CommandInfo{Name: tuiQueuePauseCommand, Description: "Pause instruction auto-advance"},
		agent.CommandInfo{Name: tuiQueueUnpauseCommand, Description: "Resume instruction auto-advance"},
		agent.CommandInfo{Name: tuiUsersCommand, Description: "List users currently attached to this session"},
		agent.CommandInfo{Name: tuiStatusCommand, Description: "Inspect current session information"},
	)
	m.InputBox.SetCommands(commands)
}

func (m *BasicStateModel) syncAgentCommandsCmd() tea.Cmd {
	lister, hasLister := m.Agent.(interface{ Commands() []agent.CommandInfo })
	if _, isHub := m.hubClient(); isHub {
		m.applyAgentCommands(nil)
		if !hasLister || lister == nil {
			return nil
		}
		m.commandsLoadSeq++
		seq := m.commandsLoadSeq
		sessionID := m.currentSessionID()
		return func() tea.Msg {
			return agentCommandsLoadedMsg{
				sessionID: sessionID,
				seq:       seq,
				commands:  lister.Commands(),
			}
		}
	}
	var agentCommands []agent.CommandInfo
	if hasLister && lister != nil {
		agentCommands = lister.Commands()
	}
	m.applyAgentCommands(agentCommands)
	return nil
}

func (m *BasicStateModel) syncAgentCommands() {
	_ = m.syncAgentCommandsCmd()
}

func (m *BasicStateModel) syncSessionSkillsCmd() tea.Cmd {
	client, hasClient := m.Agent.(sessionSkillsClient)
	if _, isHub := m.hubClient(); isHub {
		m.InputBox.SetSkills(nil)
		if !hasClient || client == nil {
			return nil
		}
		m.skillsLoadSeq++
		seq := m.skillsLoadSeq
		sessionID := m.currentSessionID()
		return func() tea.Msg {
			snapshot, err := client.SessionSkills(context.Background())
			if err != nil {
				return inputSkillsLoadedMsg{sessionID: sessionID, seq: seq}
			}
			return inputSkillsLoadedMsg{
				sessionID: sessionID,
				seq:       seq,
				skills:    snapshot.Skills,
			}
		}
	}
	if hasClient && client != nil {
		if snapshot, err := client.SessionSkills(context.Background()); err == nil {
			m.InputBox.SetSkills(snapshot.Skills)
		}
		return nil
	}
	if direct, ok := m.Agent.(interface {
		LoadedSkills(string) agent.SkillsSnapshot
	}); ok && direct != nil {
		m.InputBox.SetSkills(direct.LoadedSkills(m.SessionDirectory).Skills)
	}
	return nil
}

func (m *BasicStateModel) requestSessionPause(pause bool) (BasicStateModel, tea.Cmd) {
	if m.SessionRole == "viewer" {
		m.OutputBox.AppendError(errors.New("pause/unpause is only available to the session controller"))
		return *m, nil
	}
	pauser, ok := m.Agent.(interface {
		Pause() (agent.PauseStatus, error)
		Unpause() (agent.PauseStatus, error)
	})
	if !ok || pauser == nil {
		m.OutputBox.AppendError(errors.New("session pause is unavailable for this client"))
		return *m, nil
	}
	return *m, func() tea.Msg {
		var (
			status agent.PauseStatus
			err    error
		)
		if pause {
			status, err = pauser.Pause()
		} else {
			status, err = pauser.Unpause()
		}
		return hubPauseResultMsg{status: status, err: err}
	}
}

func (m *BasicStateModel) renameCurrentSession(title string) (BasicStateModel, tea.Cmd) {
	if m.SessionRole == "viewer" {
		m.OutputBox.AppendError(errors.New("rename is only available to the session controller"))
		return *m, nil
	}
	if title == "" {
		m.OutputBox.AppendError(errors.New("usage: /rename <new title>"))
		return *m, nil
	}
	if renamer, ok := m.Agent.(interface {
		RenameSession(string) (wire.SessionsRenameResult, error)
	}); ok {
		return *m, func() tea.Msg {
			res, err := renamer.RenameSession(title)
			return sessionRenamedMsg{title: res.Title, err: err}
		}
	}
	m.setSessionTitle(title)
	m.syncSessionTitle()
	return *m, nil
}

func dynamicInputBoxHeight(available, draftLines int) int {
	return min(available/2, draftLines+2)
}

func basicOutputMargin(outputHeight int) int {
	if outputHeight >= 4 {
		return 1
	}
	return 0
}

func (m BasicStateModel) activeStatusBarHeight() int {
	if !m.statusActive || m.ViewHeight < 3 {
		return 0
	}
	return 1
}

func (m BasicStateModel) footerBarHeight() int {
	if m.ViewHeight < 2 {
		return 0
	}
	return 1
}

func flattenSingleLine(value string) string {
	if !strings.ContainsAny(value, "\r\n") {
		return strings.TrimSpace(value)
	}
	replacer := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
	return strings.TrimSpace(replacer.Replace(value))
}

func (m BasicStateModel) effectiveLiveTPS() (float64, bool) {
	if !m.Receiving || m.viewedGlobalState().PauseState == agent.PauseStatePaused {
		return 0, false
	}
	if m.HubSpeedStats != nil {
		if m.HubSpeedStats.LiveTPS > 0 {
			return m.HubSpeedStats.LiveTPS, true
		}
		return 0, false
	}
	return m.RateTracker.LiveTPS(m.now())
}

func (m BasicStateModel) effectiveAvgTPS() (float64, bool) {
	if m.HubSpeedStats != nil {
		if m.HubSpeedStats.AvgTPS > 0 {
			return m.HubSpeedStats.AvgTPS, true
		}
		return 0, false
	}
	return m.RateTracker.AvgTPS()
}

func (m BasicStateModel) effectiveContextSpeedStats(fromRPC *agent.SpeedStats) component.ContextSpeedStats {
	if fromRPC != nil {
		return contextSpeedStatsFromAgent(*fromRPC)
	}
	if m.HubSpeedStats != nil {
		return contextSpeedStatsFromAgent(*m.HubSpeedStats)
	}
	return m.RateTracker.Summary()
}

func (m BasicStateModel) activeStatusBarView(width int) string {
	if width <= 0 || !m.statusActive {
		return ""
	}
	status := flattenSingleLine(m.StatusText)
	if status == "" {
		status = "Working"
	}
	var parts []string
	pauseState := m.viewedGlobalState().PauseState
	spin := flattenSingleLine(component.RenderPauseAwareSpinner(m.statusSpinner.View(), pauseState))
	if spin != "" {
		parts = append(parts, spin+" "+activeStatusTextStyle.Render(status))
	} else {
		parts = append(parts, activeStatusTextStyle.Render(status))
	}
	if liveTPS, ok := m.effectiveLiveTPS(); ok {
		parts = append(parts, activeStatusRateStyle.Render(fmt.Sprintf("%.1f tok/s", liveTPS)))
	}
	if peek := flattenSingleLine(m.peekToken); m.TokenPeekVisible && peek != "" {
		peekStyle := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(mainStatusPeekColors[m.peekColor]).
			Padding(0, 1)
		parts = append(parts, peekStyle.Render(peek))
	}
	if m.GlobalState.isSandboxInitiating() {
		parts = append(parts, footerMutedStyle.Render("Esc cancel"))
	} else if !m.CancelRequested {
		parts = append(parts, footerMutedStyle.Render("Esc interrupt"))
	}
	line := flattenSingleLine(strings.Join(parts, footerMutedStyle.Render(" · ")))
	innerWidth := max(1, width-activeStatusBarStyle.GetHorizontalFrameSize())
	now := m.now()
	clockLabel := component.FormatPromptTimeLabel(now, now)
	clockWidth := ansi.StringWidth(clockLabel)
	if innerWidth <= clockWidth {
		return activeStatusBarStyle.Render(ansi.Truncate(line, innerWidth, "…"))
	}
	clock := lipgloss.NewStyle().Foreground(lipgloss.Color(component.PromptTimeColor)).Render(clockLabel)
	left := line
	leftWidth := ansi.StringWidth(left)
	if leftWidth+1+clockWidth > innerWidth {
		left = ansi.Truncate(left, innerWidth-clockWidth-1, "…")
		leftWidth = ansi.StringWidth(left)
	}
	gap := max(1, innerWidth-leftWidth-clockWidth)
	return activeStatusBarStyle.Render(left + strings.Repeat(" ", gap) + clock)
}

func (m BasicStateModel) footerBarView(width int) string {
	if width <= 0 {
		return ""
	}
	if m.ForceQuitPromptVisible {
		return renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, width)
	}
	if m.quitConfirmActive(m.now()) {
		var prompt string
		style := quitConfirmFooterStyle
		if m.hasRunningSession() {
			if !m.HubExternal && m.effectiveHubMode() == config.HubModeEphemeral {
				prompt = fmt.Sprintf("Session is running — will be terminated! Press %s again to exit", m.quitConfirmShortcut)
				style = quitConfirmDangerFooterStyle
			} else {
				prompt = fmt.Sprintf("Session is running — will continue in background. Press %s again to exit", m.quitConfirmShortcut)
				style = quitConfirmBgFooterStyle
			}
		} else {
			prompt = fmt.Sprintf("Press %s again to exit", m.quitConfirmShortcut)
		}
		innerWidth := max(1, width-style.GetHorizontalFrameSize())
		return style.Render(ansi.Truncate(prompt, innerWidth, "…"))
	}
	modelID := flattenSingleLine(m.ModelID)
	if modelID == "" {
		modelID = "-"
	}
	parts := []string{modelID}
	if harnessState := m.footerHarnessState(); harnessState != "" {
		parts = append(parts, harnessState)
	}

	line := flattenSingleLine(strings.Join(parts, " · "))
	innerWidth := max(1, width-footerBarStyle.GetHorizontalFrameSize())
	return footerBarStyle.Render(ansi.Truncate(line, innerWidth, "…"))
}

func (m BasicStateModel) footerHarnessState() string {
	switch {
	case m.HubReconnecting:
		if !m.HubReconnectStartedAt.IsZero() {
			if elapsed := formatReconnectElapsed(m.now().Sub(m.HubReconnectStartedAt)); elapsed != "" {
				return fmt.Sprintf("reconnecting (%s)", elapsed)
			}
		}
		return "reconnecting"
	case m.HubDisconnected:
		return "disconnected"
	default:
		return m.footerBackgroundSummary()
	}
}

func formatReconnectElapsed(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	secs := int(d / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh%02dm", secs/3600, (secs%3600)/60)
}

func (m BasicStateModel) footerBackgroundSummary() string {
	runningSubs := m.runningSubagentCount()
	runningBash := m.runningBackgroundBashCount()
	var items []string
	if runningSubs > 0 {
		noun := "subagents"
		if runningSubs == 1 {
			noun = "subagent"
		}
		items = append(items, fmt.Sprintf("%d %s", runningSubs, noun))
	}
	if runningBash > 0 {
		items = append(items, fmt.Sprintf("%d bash", runningBash))
	}
	if len(items) == 0 {
		return ""
	}
	return strings.Join(items, ", ")
}

var (
	activeStatusBarStyle = lipgloss.NewStyle().
				Padding(0, 1)
	activeStatusTextStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.AdaptiveColor{Light: "#0F172A", Dark: "#E2E8F0"})
	activeStatusRateStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#5EEAD4"))
	footerBarStyle = lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#475569", Dark: "#94A3B8"}).
			Padding(0, 1)
	quitConfirmFooterStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"}).
				Padding(0, 1)
	quitConfirmBgFooterStyle = lipgloss.NewStyle().
					Bold(true).
					Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
					Padding(0, 1)
	quitConfirmDangerFooterStyle = lipgloss.NewStyle().
					Bold(true).
					Foreground(lipgloss.AdaptiveColor{Light: "#DC2626", Dark: "#F87171"}).
					Padding(0, 1)
	footerMutedStyle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"})
)

func (m BasicStateModel) View() (out string) {
	if streamTraceEnabled() && m.Receiving {
		start := time.Now()
		defer func() {
			lines := 0
			if out != "" {
				lines = strings.Count(out, "\n") + 1
			}
			streamTraceView(time.Since(start), lines)
		}()
	}
	if !m.Initialized {
		return "Starting..."
	}
	if m.GlobalState.ViewWidth <= 0 || m.GlobalState.ViewHeight <= 0 {
		return ""
	}

	width := m.GlobalState.ViewWidth
	height := m.GlobalState.ViewHeight

	if m.SessionLoadingVisible {
		if m.ForceQuitPromptVisible {
			loading := m.SessionLoading
			loading.SetSize(width, max(1, height-1))
			body := truncateLayoutWidth(loading.View(), width)
			return attachBottomPromptBar(body, renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, width), width, height)
		}
		return truncateLayoutWidth(m.SessionLoading.View(), width)
	}

	// Heavy full-screen flows run in the alternate screen buffer and render
	// directly across the full viewport without overlaying the inline view.
	if m.RewindPickerVisible {
		body := truncateLayoutWidth(strings.TrimRight(m.RewindPicker.View(), "\n"), width)
		if m.ForceQuitPromptVisible {
			return attachBottomPromptBar(body, renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, width), width, height)
		}
		return body
	}
	if m.ExecutorsPopupVisible {
		if m.ForceQuitPromptVisible {
			body := truncateLayoutWidth(lipgloss.Place(width, max(1, height-1), lipgloss.Center, lipgloss.Center, m.ExecutorsPopup.View()), width)
			return attachBottomPromptBar(body, renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, width), width, height)
		}
		return truncateLayoutWidth(lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.ExecutorsPopup.View()), width)
	}
	if m.QueueOverlayVisible {
		if m.ForceQuitPromptVisible {
			body := truncateLayoutWidth(lipgloss.Place(width, max(1, height-1), lipgloss.Center, lipgloss.Center, m.QueueOverlay.View()), width)
			return attachBottomPromptBar(body, renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, width), width, height)
		}
		return truncateLayoutWidth(lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.QueueOverlay.View()), width)
	}

	statusHeight := m.activeStatusBarHeight()
	footerHeight := m.footerBarHeight()
	bgBarHeight := m.backgroundBarHeight()
	queueStripHeight := m.queueStripHeight()
	modelSelectorHeight := m.inlineModelSelectorHeight(height)
	settingsHeight := m.inlineSettingsPaletteHeight(height)
	sessionBrowserHeight := m.inlineSessionBrowserHeight(height)
	dirBrowserHeight := m.inlineDirBrowserHeight(height)
	contextPanelHeight := m.inlineContextPanelHeight(height)
	inspectPanelHeight := m.inlineInspectPanelHeight(height)
	shortcutHelpHeight := m.inlineShortcutHelpHeight(height)
	renamePromptHeight := m.inlineRenamePromptHeight(height)
	maxActiveHeight := max(0, height-m.InputBox.Height-statusHeight-footerHeight-bgBarHeight-queueStripHeight-modelSelectorHeight-settingsHeight-sessionBrowserHeight-dirBrowserHeight-contextPanelHeight-inspectPanelHeight-shortcutHelpHeight-renamePromptHeight)

	parts := make([]string, 0, 8)
	if maxActiveHeight > 0 {
		tailCap := maxActiveHeight
		if maxActiveHeight >= 2 {
			tailCap = maxActiveHeight - 1
		}
		if activeTail := m.activeTailView(width, tailCap); activeTail != "" {
			parts = append(parts, activeTail)
			if maxActiveHeight >= 2 {
				parts = append(parts, " ")
			}
		} else if len(m.FlushedBlockKeys) > 0 || m.WelcomeBannerPrinted {
			parts = append(parts, " ")
		}
	}
	if statusHeight > 0 {
		parts = append(parts, m.activeStatusBarView(width))
	}
	parts = append(parts, m.InputBox.View())
	if queueStripHeight > 0 {
		parts = append(parts, m.queueStripView(width))
	}
	if m.ModelSelectorVisible && modelSelectorHeight > 0 {
		parts = append(parts, m.ModelSelector.View())
	}
	if m.SessionBrowserVisible && sessionBrowserHeight > 0 {
		parts = append(parts, m.SessionBrowser.View())
	}
	if m.DirBrowserVisible && dirBrowserHeight > 0 {
		parts = append(parts, m.DirBrowser.View())
	}
	if m.SettingsPaletteVisible && settingsHeight > 0 {
		parts = append(parts, m.SettingsPalette.View())
	}
	if m.ContextPanelVisible && contextPanelHeight > 0 {
		parts = append(parts, m.ContextPanel.View())
	}
	if m.InspectPanelVisible && inspectPanelHeight > 0 {
		parts = append(parts, m.InspectPanel.View())
	}
	if m.ShortcutHelpVisible && shortcutHelpHeight > 0 {
		parts = append(parts, m.ShortcutHelp.View())
	}
	if m.RenamePromptVisible && renamePromptHeight > 0 {
		parts = append(parts, m.RenamePrompt.View())
	}
	if m.BackgroundDrawerOpen && bgBarHeight > 0 {
		parts = append(parts, m.backgroundDrawerView(width))
	}
	if footerHeight > 0 {
		parts = append(parts, m.footerBarView(width))
	}
	view := truncateLayoutWidth(lipgloss.JoinVertical(lipgloss.Left, parts...), width)
	view = strings.TrimRight(view, "\n")
	if rows := strings.Split(view, "\n"); len(rows) > height {
		view = strings.Join(rows[len(rows)-height:], "\n")
	}
	return view
}

func truncateLayoutWidth(view string, width int) string {
	if width <= 0 {
		return view
	}
	rows := strings.Split(view, "\n")
	for index := range rows {
		if ansi.StringWidth(rows[index]) > width {
			rows[index] = ansi.Truncate(rows[index], width, "")
		}
	}
	return strings.Join(rows, "\n")
}

func waitForAgentEventStream(events <-chan *agent.Event) tea.Cmd {
	if events == nil {
		return nil
	}
	return func() tea.Msg {
		first, ok := <-events
		if !ok {
			return agentEventMsg{events: events, err: errors.New("agent event stream closed")}
		}
		if !isCoalescableStreamDelta(first) {
			return agentEventMsg{event: first, events: events}
		}
		batch := make([]*agent.Event, 1, 8)
		batch[0] = first
		closed := false
		for len(batch) < maxAgentEventBatchSize {
			select {
			case next, ok := <-events:
				if !ok {
					closed = true
					goto done
				}
				batch = append(batch, next)
				if !isCoalescableStreamDelta(next) {
					goto done
				}
			default:
				goto done
			}
		}
	done:
		if len(batch) == 1 && !closed {
			return agentEventMsg{event: first, events: events}
		}
		return agentEventBatchMsg{batch: batch, events: events, closed: closed}
	}
}

func (m BasicStateModel) footerParticipantSummary() string {
	if len(m.SessionParticipants) <= 1 {
		return ""
	}
	names := make([]string, 0, len(m.SessionParticipants))
	for _, p := range m.SessionParticipants {
		name := strings.TrimSpace(p.DisplayName)
		if name == "" {
			name = p.UserID
		}
		if name == "" {
			name = "user"
		}
		names = append(names, name)
	}
	return fmt.Sprintf("%d users: %s", len(m.SessionParticipants), strings.Join(names, ", "))
}

func (m *BasicStateModel) showSessionUsersNotice() (BasicStateModel, tea.Cmd) {
	m.ensureConversation()
	if len(m.SessionParticipants) == 0 {
		m.Conversation.AppendNoticeWithTarget("Connected users: only you", transcript.StateSucceeded, "")
	} else {
		entries := make([]string, 0, len(m.SessionParticipants))
		for _, p := range m.SessionParticipants {
			name := strings.TrimSpace(p.DisplayName)
			if name == "" {
				name = p.UserID
			}
			if name == "" {
				name = "user"
			}
			meta := p.Role
			if p.ClientKind != "" {
				if meta != "" {
					meta += ", " + p.ClientKind
				} else {
					meta = p.ClientKind
				}
			}
			if meta != "" {
				entries = append(entries, fmt.Sprintf("%s (%s)", name, meta))
			} else {
				entries = append(entries, name)
			}
		}
		m.Conversation.AppendNoticeWithTarget(
			fmt.Sprintf("Connected users (%d): %s", len(m.SessionParticipants), strings.Join(entries, ", ")),
			transcript.StateSucceeded,
			"",
		)
	}
	m.bindActiveConversation(false)
	return *m, m.flushFinalizedScrollbackCmd()
}

func (m *BasicStateModel) showSessionStatusNotice() (BasicStateModel, tea.Cmd) {
	m.ensureConversation()
	m.Conversation.AppendNoticeWithTarget(m.formatSessionStatusNotice(), transcript.StateSucceeded, "")
	m.bindActiveConversation(false)
	return *m, m.flushFinalizedScrollbackCmd()
}

func (m BasicStateModel) formatSessionStatusNotice() string {
	var lines []string

	title := flattenSingleLine(m.SessionTitle)
	sessionID := flattenSingleLine(m.currentSessionID())
	switch {
	case title != "" && sessionID != "":
		lines = append(lines, fmt.Sprintf("Session: %s (%s)", title, sessionID))
	case title != "":
		lines = append(lines, fmt.Sprintf("Session: %s", title))
	case sessionID != "":
		lines = append(lines, fmt.Sprintf("Session: %s", sessionID))
	default:
		lines = append(lines, "Session: -")
	}

	dir := flattenSingleLine(m.SessionDirectory)
	if dir == "" {
		dir = "-"
	}
	lines = append(lines, fmt.Sprintf("Directory: %s", dir))

	modelID := flattenSingleLine(m.ModelID)
	if modelID == "" {
		modelID = "-"
	}
	provider := flattenSingleLine(m.ProviderName)
	modelLine := modelID
	if provider != "" && provider != "-" {
		modelLine = fmt.Sprintf("%s (%s)", modelID, provider)
	}
	if avgTPS, ok := m.effectiveAvgTPS(); ok {
		modelLine = fmt.Sprintf("%s · %.1f tok/s avg", modelLine, avgTPS)
	}
	lines = append(lines, fmt.Sprintf("Model: %s", modelLine))

	agentName := flattenSingleLine(m.AgentName)
	if agentName == "" {
		agentName = "-"
	}
	executor := flattenSingleLine(m.ExecutorLabel)
	if executor == "" {
		executor = "local"
	}
	lines = append(lines, fmt.Sprintf("Agent: %s · Executor: %s", agentName, executor))

	hubState := "connected"
	switch {
	case m.HubReconnecting:
		var detail []string
		if !m.HubReconnectStartedAt.IsZero() {
			if elapsed := formatReconnectElapsed(m.now().Sub(m.HubReconnectStartedAt)); elapsed != "" {
				detail = append(detail, elapsed)
			}
		}
		if m.HubReconnectAttempt > 0 {
			detail = append(detail, fmt.Sprintf("attempt %d", m.HubReconnectAttempt))
		}
		if len(detail) > 0 {
			hubState = fmt.Sprintf("reconnecting (%s)", strings.Join(detail, ", "))
		} else {
			hubState = "reconnecting"
		}
	case m.HubDisconnected:
		hubState = "disconnected"
	}
	hubMode := m.effectiveHubMode()
	if m.HubExternal {
		hubMode = "external"
	}
	lines = append(lines, fmt.Sprintf("Hub: %s (mode: %s)", hubState, hubMode))

	bg := m.footerBackgroundSummary()
	if bg == "" {
		bg = "none"
	}
	lines = append(lines, fmt.Sprintf("Background jobs: %s", bg))

	if userSummary := m.footerParticipantSummary(); userSummary != "" {
		lines = append(lines, fmt.Sprintf("Participants: %s", userSummary))
	}

	var statusParts []string
	if sessionErr := flattenSingleLine(m.SessionError); sessionErr != "" {
		statusParts = append(statusParts, sessionErr)
	}
	apiStatus := flattenSingleLine(m.APIStatusText)
	status := flattenSingleLine(m.StatusText)
	switch {
	case apiStatus != "" && apiStatus != "-":
		if status == "Save warning" || status == "Failed" {
			statusParts = append(statusParts, status+": "+apiStatus)
		} else {
			statusParts = append(statusParts, apiStatus)
		}
	case status != "":
		statusParts = append(statusParts, status)
	}
	if len(statusParts) > 0 {
		lines = append(lines, fmt.Sprintf("Status: %s", strings.Join(statusParts, " · ")))
	}

	return strings.Join(lines, "\n")
}

func sendAgentRequest(agentClient AgentClient, request *agent.Request) tea.Cmd {
	return func() tea.Msg {
		if rich, ok := agentClient.(interface {
			SendWithResult(*agent.Request) (wire.SendResult, error)
		}); ok {
			res, err := rich.SendWithResult(request)
			return agentSendResultMsg{
				turnID:  request.TurnID,
				command: request.Kind == agent.RequestKindCommand,
				queued:  res.Queued,
				err:     err,
			}
		}
		return agentSendResultMsg{turnID: request.TurnID, command: request.Kind == agent.RequestKindCommand, err: agentClient.Send(request)}
	}
}

// queueAddClient is the optional hub surface for the busy-state queue offer
// (plan §6): wire.MethodQueueAdd. *RemoteAgentClient satisfies it structurally
// through its generic call; simulation agents do not (the offer is hub-only
// and the sim has no queue), so offerPromptToQueue degrades gracefully.
type queueAddClient interface {
	Call(method string, params any, result any) error
}

// offerPromptToQueue submits one prompt to the hub as a queue offer
// (wire.MethodQueueAdd): the busy-state path of plan §6. The hub enforces the
// busy check itself — a prompt that arrives while nothing is in flight is
// queued as a normal item and auto-advances at the next idle boundary — so
// the TUI never needs to guess. An error is surfaced through the normal
// agent-send failure channel rather than dropping the text.
//
// Semantics for hub-less / unconnected clients (e.g. simulation mode or a
// remote client before its queue_add session binding succeeds): the offer is
// marked as a queue offer (offer: true), so sessionUpdate treats a failure as
// a user-visible error notice without ever touching Receiving, the active
// turn, or the agent send path. There is deliberately no direct-send fallback
// to the agent: the hub enforces the busy check, so falling back would bypass
// queue semantics. The typed text is still acknowledged (confirmation notice
// on submit plus the surfaced error) — it is never silently dropped.
func offerPromptToQueue(agentClient AgentClient, text string) tea.Cmd {
	return func() tea.Msg {
		queueClient, ok := agentClient.(queueAddClient)
		if !ok {
			return agentSendResultMsg{offer: true, err: errors.New("queue offer is unavailable: not connected to a hub")}
		}
		if err := queueClient.Call(wire.MethodQueueAdd, wire.QueueAddParams{Text: text}, nil); err != nil {
			return agentSendResultMsg{offer: true, err: err}
		}
		return agentSendResultMsg{offer: true}
	}
}

func loadPromptHistory(data DataClient, version uint64) tea.Cmd {
	if data == nil {
		return nil
	}
	return func() tea.Msg {
		prompts, err := data.ListPrompts()
		return promptHistoryLoadMsg{prompts: prompts, version: version, err: err}
	}
}

func recordPrompt(data DataClient, content string) tea.Cmd {
	if data == nil {
		return nil
	}
	return func() tea.Msg {
		prompt, err := data.RecordPromptEntry(content)
		return promptHistoryRecordMsg{prompt: prompt, err: err}
	}
}
