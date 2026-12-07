package tui

import (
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
	Sidebar                   component.SidebarCompModel
	ModelSelector             component.ModelSelectorModel
	SettingsPalette           component.SettingsPaletteModel
	ExecutorsPopup            component.ExecutorsPopupModel
	SessionBrowser            component.SessionBrowserModel
	RewindPicker              component.RewindPickerModel
	BashModal                 component.BashModalModel
	TableModal                component.TableModalModel
	StopConfirmationUntil     time.Time
	SubagentStopConfirmID     string
	SubagentStopConfirmUntil  time.Time
	BackgroundDrawerOpen      bool
	BackgroundDrawerIndex     int
	BackgroundDrawerTab       backgroundDrawerTab
	BackgroundDrawerShowEnded bool
	ModelSelectorVisible      bool
	SettingsPaletteVisible    bool
	ExecutorsPopupVisible     bool
	SessionBrowserVisible     bool
	RewindPickerVisible       bool
	BashModalVisible          bool
	bashModalPrevFocus        BasicStateFocus
	TableModalVisible         bool
	tableModalPrevFocus       BasicStateFocus
	executorFlow              *executorFlowState
	sessionSandbox            *wire.SandboxSessionStateInfo
	CommandsLoaded            bool
	Selection                 *agent.SelectionRequest
	PromptHistoryIndex        int
	PromptHistoryDraft        string
	paletteSavedDraft         string
	paletteSaveActive         bool
}

const stopConfirmationWindow = 2 * time.Second
const tuiSettingsCommand = agent.CommandName("settings")
const tuiExecutorsCommand = agent.CommandName("executors")
const tuiSessionsCommand = agent.CommandName("sessions")
const tuiRewindCommand = agent.CommandName("rewind")
const tuiFastForwardCommand = agent.CommandName("fast-forward")
const tuiRenameCommand = agent.CommandName("rename")

type BasicStateFocus int

const (
	FocusNone BasicStateFocus = iota
	FocusInputBox
	FocusOutputBox
	FocusSidebar
	FocusModelSelector
	FocusSettingsPalette
	FocusExecutorsPopup
	FocusSessionBrowser
	FocusRewindPicker
	FocusBashModal
	FocusTableModal
	FocusBackgroundDrawer
)

var (
	defaultEnterKeyModeMu sync.RWMutex
	defaultEnterKeyMode   = component.EnterKeyModeSubmit
)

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

type agentEventMsg struct {
	event  *agent.Event
	events <-chan *agent.Event
	err    error
}

type agentSendResultMsg struct {
	turnID  string
	command bool
	err     error
}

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

func newBasicStateModelWithConversation(data DataClient, conversation *component.ConversationModel, initMsg string) BasicStateModel {
	if conversation == nil {
		conversation = component.NewConversationModel()
	}
	outputBox := component.NewOutputBoxModelWithConversation(conversation)
	global := GlobalState{
		Data:             data,
		AgentName:        "default",
		ExecutorID:       "local",
		ExecutorLabel:    "local",
		Conversation:     conversation,
		PromptDraft:      initMsg,
		EnterKeyMode:     configuredDefaultEnterKeyMode(),
		SidebarVisible:   true,
		TokenPeekVisible: true,
		runtime:          &sessionRuntime{titleEligible: len(conversation.Transcript.Snapshot().Items) == 0},
	}
	inputBox := component.NewInputBoxModel(initMsg)
	inputBox.SetEnterKeyMode(global.EnterKeyMode)
	model := BasicStateModel{
		GlobalState:        global,
		Focus:              FocusInputBox,
		InputBox:           inputBox,
		OutputBox:          outputBox,
		Sidebar:            component.NewSidebarModel(),
		SettingsPalette:    component.NewSettingsPaletteModel(nil),
		ExecutorsPopup:     component.NewExecutorsPopupModel(nil, "local", nil),
		PromptHistoryIndex: -1,
	}
	model.syncPromptIdentity()
	return model
}

func NewBasicStateModelFromGlobalState(global GlobalState) BasicStateModel {
	global.normalizeExecutorState()
	global.ensureRuntime()
	global.ensureConversation()
	model := BasicStateModel{
		GlobalState:        global,
		Focus:              FocusInputBox,
		InputBox:           component.NewInputBoxModel(global.PromptDraft),
		OutputBox:          component.NewOutputBoxModelWithConversation(global.Conversation),
		Sidebar:            component.NewSidebarModel(),
		SettingsPalette:    component.NewSettingsPaletteModel(nil),
		ExecutorsPopup:     component.NewExecutorsPopupModel(nil, global.ExecutorID, nil),
		PromptHistoryIndex: -1,
	}
	model.syncPromptIdentity()
	if model.EnterKeyMode == "" {
		model.EnterKeyMode = configuredDefaultEnterKeyMode()
	}
	model.InputBox.SetEnterKeyMode(model.EnterKeyMode)
	model.OutputBox.SetReasoningCollapsed(model.ReasoningCollapsed)
	model.bindActiveConversation(true)
	if model.ActiveSubagentTab() != nil {
		model.Focus = FocusOutputBox
		model.InputBox.Blur()
		model.OutputBox.Focused = true
		model.OutputBox.FocusLastRow()
	} else {
		model.Focus = FocusInputBox
		model.OutputBox.Focused = false
	}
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
	if previous.SidebarVisible != m.SidebarVisible {
		m.resize(m.ViewWidth, m.ViewHeight)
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
	sidebar := "Shown"
	if !m.SidebarVisible {
		sidebar = "Hidden"
	}
	tokenPeek := "On"
	if !m.TokenPeekVisible {
		tokenPeek = "Off"
	}
	mouseMode := "Off"
	if m.MouseMode {
		mouseMode = "On"
	}
	m.SettingsPalette.Items = []component.SettingsPaletteItem{
		{Key: component.SettingKeyEnterMode, Label: "Enter Key Mode", Value: enterMode},
		{Key: component.SettingKeyReasoningOutput, Label: "Reasoning Output", Value: reasoning},
		{Key: component.SettingKeySidebarVisible, Label: "Sidebar", Value: sidebar},
		{Key: component.SettingKeyTokenPeek, Label: "Token Peek", Value: tokenPeek},
		{Key: component.SettingKeyMouseMode, Label: "Mouse Mode", Value: mouseMode},
	}
	if m.SettingsPalette.Selected >= len(m.SettingsPalette.Items) {
		m.SettingsPalette.Selected = max(0, len(m.SettingsPalette.Items)-1)
	}
	m.SettingsPalette.Width = min(52, m.ViewWidth)
	m.SettingsPalette.Height = min(len(m.SettingsPalette.Items)+2, m.ViewHeight)
}

func (m *BasicStateModel) openModelSelector(selection *agent.SelectionRequest) {
	if selection == nil {
		return
	}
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
	m.ModelSelector = component.NewModelSelectorModel(options)
	m.ModelSelector.Title = selection.Title
	m.ModelSelector.Description = selection.Description
	m.ModelSelector.Cancellable = selection.Cancellable
	m.ModelSelectorVisible = true
	m.Focus = FocusModelSelector
	m.resize(m.ViewWidth, m.ViewHeight)
}

func (m *BasicStateModel) closeSettingsPalette() (BasicStateModel, tea.Cmd) {
	m.SettingsPaletteVisible = false
	m.Focus = FocusInputBox
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) openSettingsPalette() (BasicStateModel, tea.Cmd) {
	m.SettingsPaletteVisible = true
	m.Focus = FocusSettingsPalette
	m.InputBox.Blur()
	m.refreshSettingsPalette()
	if data := m.dataClient(); data != nil {
		return *m, loadTUISettings(data)
	}
	return *m, nil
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
	case component.SettingKeySidebarVisible:
		m.SidebarVisible = !m.SidebarVisible
		m.resize(m.ViewWidth, m.ViewHeight)
		value = strconv.FormatBool(m.SidebarVisible)
	case component.SettingKeyTokenPeek:
		m.TokenPeekVisible = !m.TokenPeekVisible
		m.Sidebar.TokenPeekVisible = m.TokenPeekVisible
		value = strconv.FormatBool(m.TokenPeekVisible)
	case component.SettingKeyMouseMode:
		m.MouseMode = !m.MouseMode
		m.Sidebar.MouseMode = m.MouseMode
		if m.MouseMode {
			command = tea.EnableMouseAllMotion
		} else {
			command = tea.DisableMouse
		}
		value = strconv.FormatBool(m.MouseMode)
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
	m.InitialMessage = initialMessage
	return runBasicStateModel(m)
}

func runBasicStateModel(m BasicStateModel) error {
	var finalModel tea.Model
	defer func() { closeFinalSessionModel(finalModel, &m.GlobalState) }()
	p := tea.NewProgram(m, tea.WithAltScreen())
	var err error
	finalModel, err = p.Run()
	return err
}

// RunWithHub runs the TUI against a hub client. The hub owns session
// persistence, so the client issues no persistence traffic of its own.
// DataClient call sites are wired automatically: when the client itself
// implements DataClient (the RemoteAgentClient case) prompt history and
// settings traffic goes through it; an explicit data client takes
// precedence. When the client carries a restored baseline
// (prepare_restore/restore_commit ran before startup), the conversation view
// starts from that snapshot.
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
	var conversation *component.ConversationModel
	initialTitle := ""
	if restorer, ok := client.(interface {
		RestoredBaseline() (transcript.Snapshot, string, bool)
	}); ok {
		if baseline, title, restored := restorer.RestoredBaseline(); restored {
			restoredConversation, err := component.RestoreConversationModel(baseline)
			if err != nil {
				return fmt.Errorf("restore hub conversation baseline: %w", err)
			}
			conversation, initialTitle = restoredConversation, title
		}
	}
	m := newBasicStateModelWithConversation(nil, conversation, "")
	m.GlobalState.Data = seam
	if dirProvider, ok := client.(interface{ SessionDirectory() string }); ok {
		m.SessionDirectory = dirProvider.SessionDirectory()
	}
	m.setInitialSessionTitle(initialTitle)
	m.OutputBox.Title = m.SessionTitle
	m.Agent = client
	m.InitialMessage = initialMessage
	p := tea.NewProgram(m, tea.WithAltScreen())
	if statusSetter, ok := client.(interface {
		SetSessionStatusHandler(func(wire.SessionStatus))
	}); ok {
		statusSetter.SetSessionStatusHandler(func(status wire.SessionStatus) {
			p.Send(hubSessionStatusMsg(status))
		})
	}
	if stateSetter, ok := client.(interface {
		SetSessionStateHandler(func(wire.SessionStateParams))
	}); ok {
		stateSetter.SetSessionStateHandler(func(state wire.SessionStateParams) {
			p.Send(hubSessionStateMsg(state))
		})
	}
	if resetSetter, ok := client.(interface {
		SetTranscriptResetHandler(func(wire.TranscriptResetParams))
	}); ok {
		resetSetter.SetTranscriptResetHandler(func(reset wire.TranscriptResetParams) {
			p.Send(hubTranscriptResetMsg(reset))
		})
	}
	var finalModel tea.Model
	defer func() { closeFinalSessionModel(finalModel, &m.GlobalState) }()
	var err error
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

func (m BasicStateModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.InputBox.Init()}
	cmds = append(cmds, m.GlobalState.InitCommands()...)
	return tea.Batch(cmds...)
}

func (m BasicStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if !m.CommandsLoaded {
		m.CommandsLoaded = true
		m.syncAgentCommands()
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
			return m.renameCurrentSession(newTitle)
		}
	}
	switch msg := msg.(type) {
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
	case rewindExecutedMsg:
		return m.handleRewindExecuted(msg)
	case hubTranscriptResetMsg:
		return m.handleTranscriptReset(msg)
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
	case component.SessionBrowserRowsMsg, component.SessionBrowserStatusMsg, component.SessionBrowserBusyMsg:
		return m.routeSessionBrowserMsg(msg)
	case sessionBrowserAttachResultMsg:
		return m.completeBrowserAttach(msg)
	case sessionBrowserDeleteResultMsg:
		return m.completeBrowserDelete(msg)
	case subagentSeedMsg:
		return m.applySubagentSeed(msg)
	case bashJobsSeedMsg:
		return m.applyBashJobsSeed(msg)
	case component.OpenBashModalMsg:
		return m.openBashModal(msg)
	case component.BashModalCloseMsg:
		return m.closeBashModal()
	case component.BashModalTerminateMsg:
		return m.terminateBashFromModal(msg)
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
			return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), m.loadSubagentTranscriptCmd(msg.SubagentID)
		}
		m.SessionError = subagentTranscriptUnavailableNotice
		return m, nil
	case component.OpenTableModalMsg:
		return m.openTableModal(msg)
	case component.TableModalCloseMsg:
		return m.closeTableModal()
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
		}
		m.syncSessionTitle()
		m.updateTurnStatus(time.Now())
		return m, nil
	}
	if m.ExecutorsPopupVisible {
		if _, ok := msg.(tea.KeyMsg); ok {
			var cmd tea.Cmd
			m.ExecutorsPopup, cmd = m.ExecutorsPopup.Update(msg)
			return m, cmd
		}
	}
	previousSubagentCount := len(m.Subagents)
	previousVisibleSubagentCount := len(m.VisibleSubagents())
	previousBgBarHeight := m.backgroundBarHeight()
	previousGlobalState := m.GlobalState
	sessionUpdate := (&m.GlobalState).Update(msg)
	m.syncSessionTitle()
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
			m.bindActiveConversation(true)
			m.syncTableModalLive()
		}
		if subagentTabsChanged || m.backgroundBarHeight() != previousBgBarHeight {
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		if _, ok := msg.(component.InputSubmitMsg); ok {
			m.resetPromptHistoryNavigation()
		}
		if sessionUpdate.ClearPromptDraft {
			m.InputBox.SetValue("")
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		m.restoreCtrlPPaletteDraft(false)
		m.Sidebar.MouseMode = m.MouseMode
		m.Sidebar.TokenPeekVisible = m.TokenPeekVisible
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
			m.Sidebar.AdvanceSpinner()
			m.OutputBox.AdvanceToolSpinner()
		}
		if sessionUpdate.TokenPeek != "" {
			m.Sidebar.SetTokenPeek(sessionUpdate.TokenPeek)
		}
		if sessionUpdate.BashUpdated != "" {
			m.syncBashModalLive(sessionUpdate.BashUpdated)
		}
		if sessionUpdate.Selection != nil {
			m.openModelSelector(sessionUpdate.Selection)
		}
		switch msg := msg.(type) {
		case agentEventMsg:
			if msg.err != nil || (msg.event != nil && msg.event.End) {
				m.StopConfirmationUntil = time.Time{}
			}
		case agentSendResultMsg:
			if msg.err != nil {
				m.StopConfirmationUntil = time.Time{}
			}
		}
		m.syncViewedTab(statusTime)
		return m, sessionUpdate.Command
	}
	switch msg := msg.(type) {
	case component.ModelSelectorSelectedMsg:
		if !m.ModelSelectorVisible || m.Selection == nil {
			return m, nil
		}
		return m.submitSelection(&agent.CommandUIResult{OptionID: msg.OptionID})
	case component.ModelSelectorCanceledMsg:
		if !m.ModelSelectorVisible || m.Selection == nil {
			return m, nil
		}
		return m.submitSelection(&agent.CommandUIResult{Cancelled: true})
	case component.SettingsPaletteToggleMsg:
		return m.toggleSetting(msg.Key)
	case component.SettingsPaletteCloseMsg:
		return m.closeSettingsPalette()
	case tea.MouseMsg:
		if m.TableModalVisible {
			if m.MouseMode && msg.Action == tea.MouseActionPress && tea.MouseEvent(msg).IsWheel() {
				var cmd tea.Cmd
				m.TableModal, cmd = m.TableModal.Update(msg)
				return m, cmd
			}
			return m, nil
		}
		if m.BashModalVisible {
			if m.MouseMode && msg.Action == tea.MouseActionPress && tea.MouseEvent(msg).IsWheel() {
				var cmd tea.Cmd
				m.BashModal, cmd = m.BashModal.Update(msg)
				return m, cmd
			}
			return m, nil
		}
		if !m.MouseMode || m.ModelSelectorVisible || m.SettingsPaletteVisible || m.ExecutorsPopupVisible || m.SessionBrowserVisible || m.RewindPickerVisible || (msg.Action != tea.MouseActionPress && msg.Action != tea.MouseActionMotion) {
			return m, nil
		}
		mainWidth, _, _ := basicPaneWidths(m.ViewWidth, m.SidebarVisible)
		if msg.Action == tea.MouseActionPress && m.ActiveSubagentTab() == nil {
			if bgBarHeight := m.backgroundBarHeight(); bgBarHeight > 0 {
				bgBarStartY := m.ViewHeight - bgBarHeight
				if msg.Button == tea.MouseButtonLeft && msg.X >= 0 && msg.X < mainWidth && msg.Y >= bgBarStartY && msg.Y < m.ViewHeight {
					if !m.BackgroundDrawerOpen {
						m.openBackgroundDrawer()
						return m, nil
					}
					relY := msg.Y - bgBarStartY
					if relY == 0 {
						if m.BackgroundDrawerTab == bgDrawerTabSubagents {
							m.BackgroundDrawerTab = bgDrawerTabBash
						} else {
							m.BackgroundDrawerTab = bgDrawerTabSubagents
						}
						m.BackgroundDrawerIndex = 0
						m.resize(m.ViewWidth, m.ViewHeight)
						return m, nil
					}
					items := m.backgroundDrawerItems()
					bodyRows := max(1, min(len(items), maxBackgroundDrawerRows))
					if relY >= 1 && relY <= bodyRows {
						if len(items) > 0 {
							rowIdx := relY - 1
							start, end := m.backgroundDrawerWindow(len(items))
							if start+rowIdx < end {
								m.BackgroundDrawerIndex = start + rowIdx
								return m.openBackgroundDrawerItem(items[start+rowIdx])
							}
						}
						return m, nil
					}
					return m.closeBackgroundDrawer()
				}
			}
		}
		titleRows := 0
		if m.OutputBox.Title != "" {
			titleRows = 1
		}
		viewportOriginX, viewportOriginY := 1, titleRows
		inViewport := msg.X >= viewportOriginX && msg.X < min(mainWidth, m.OutputBox.Width+2) &&
			msg.X < viewportOriginX+m.OutputBox.Viewport.Width &&
			msg.Y >= viewportOriginY && msg.Y < viewportOriginY+m.OutputBox.Viewport.Height
		if msg.Action == tea.MouseActionMotion {
			if inViewport {
				m.OutputBox.HoverAtRow(m.OutputBox.Viewport.YOffset + (msg.Y - viewportOriginY))
			} else if m.OutputBox.Hovered {
				m.OutputBox.Hovered = false
				m.OutputBox.Refresh()
			}
			return m, nil
		}
		if msg.X < 0 || msg.X >= mainWidth || msg.X >= m.OutputBox.Width+2 || msg.Y < 0 || msg.Y >= titleRows+m.OutputBox.Viewport.Height {
			return m, nil
		}
		isWheel := tea.MouseEvent(msg).IsWheel()
		if msg.Button != tea.MouseButtonLeft && !isWheel {
			return m, nil
		}
		if !inViewport {
			return m, nil
		}
		msg.X -= viewportOriginX
		msg.Y -= viewportOriginY
		var cmd tea.Cmd
		m.OutputBox, cmd = m.OutputBox.Update(msg)
		return m, cmd
	case tea.KeyMsg:
		if m.TableModalVisible {
			var cmd tea.Cmd
			m.TableModal, cmd = m.TableModal.Update(msg)
			return m, cmd
		}
		if m.BashModalVisible {
			var cmd tea.Cmd
			m.BashModal, cmd = m.BashModal.Update(msg)
			return m, cmd
		}
		if msg.String() == "ctrl+g" {
			if m.SessionBrowserVisible {
				return m.closeSessionBrowser()
			}
			if m.ModelSelectorVisible || m.SettingsPaletteVisible || m.ExecutorsPopupVisible {
				return m, nil
			}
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
		if msg.String() == "ctrl+b" && m.Receiving {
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
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), nil
			}
			m.activateCurrentTab()
			return m, nil
		}
		if msg.String() == "ctrl+b" && m.CycleTab(-1) {
			if m.ActiveSubagentTab() != nil {
				m.OutputBox.ResetCapture()
				m.OutputBox.FocusedRow = -1
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), nil
			}
			m.activateCurrentTab()
			return m, nil
		}
		if msg.String() == "ctrl+c" {
			if m.Receiving {
				m.GlobalState.requestCancellation()
				m.updateTurnStatus(time.Now())
				return m, nil
			}
			return m, tea.Quit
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
		if m.ActiveSubagentTab() != nil && !m.SettingsPaletteVisible && !m.ExecutorsPopupVisible {
			if msg.String() == "ctrl+f" {
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), nil
			}
			return m.handleSubagentViewKey(msg)
		}
		if m.Focus == FocusBackgroundDrawer && m.BackgroundDrawerOpen && !m.SettingsPaletteVisible && !m.ExecutorsPopupVisible {
			if msg.String() == "ctrl+f" {
				m.BackgroundDrawerOpen = false
				return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), nil
			}
			return m.handleBackgroundDrawerKey(msg)
		}
		if msg.String() == "ctrl+o" && !m.ModelSelectorVisible && !m.SettingsPaletteVisible && !m.ExecutorsPopupVisible && !m.SessionBrowserVisible && !m.RewindPickerVisible {
			if m.Focus == FocusOutputBox {
				m.Focus = FocusInputBox
				m.OutputBox.Focused = false
				m.OutputBox.ResetCapture()
				m.OutputBox.Refresh()
				return m, m.InputBox.Focus()
			}
			m.Focus = FocusOutputBox
			m.InputBox.Blur()
			m.OutputBox.Focused = true
			m.OutputBox.FocusLastRow()
			m.OutputBox.Refresh()
			return m, nil
		}
		if msg.Type == tea.KeyEsc && m.Focus == FocusOutputBox && !m.ModelSelectorVisible && !m.SettingsPaletteVisible && !m.ExecutorsPopupVisible && !m.SessionBrowserVisible && !m.RewindPickerVisible {
			if m.OutputBox.CapturedItemID != "" || m.OutputBox.IsBashConfirmActive() {
				var cmd tea.Cmd
				m.OutputBox, cmd = m.OutputBox.Update(msg)
				return m, cmd
			}
			m.Focus = FocusInputBox
			m.OutputBox.Focused = false
			m.OutputBox.Refresh()
			return m, m.InputBox.Focus()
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
		if m.ExecutorsPopupVisible {
			return m, nil
		}
		if msg.String() == "ctrl+f" {
			m.restoreCtrlPPaletteDraft(true)
			return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), nil
		}
		if msg.String() == "esc" && m.GlobalState.isSandboxInitiating() {
			return m.cancelSandboxInitiation()
		}
		if msg.String() == "esc" && m.Receiving {
			now := time.Now()
			if m.stopConfirmationActive(now) {
				m.StopConfirmationUntil = time.Time{}
				m.GlobalState.requestCancellation()
				m.updateTurnStatus(now)
				return m, nil
			}
			m.StopConfirmationUntil = now.Add(stopConfirmationWindow)
			m.updateTurnStatus(now)
			return m, nil
		}
		if msg.String() == "tab" && m.Focus == FocusInputBox {
			return m, nil
		}
		if m.Focus == FocusInputBox && (msg.Type == tea.KeyPgUp || msg.Type == tea.KeyPgDown) {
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

	if m.Focus == FocusInputBox {
		if keyMsg, ok := msg.(tea.KeyMsg); ok && key.Matches(keyMsg, m.InputBox.TextArea.KeyMap.InsertNewline) && m.ViewWidth > 0 && m.ViewHeight > 0 {
			bgBarHeight := m.backgroundBarHeight()
			available := m.ViewHeight - bgBarHeight
			if available >= 10 {
				mainWidth, _, _ := basicPaneWidths(m.ViewWidth, m.SidebarVisible)
				draftLines := m.InputBox.VisualLineCount(mainWidth) + 1
				m.InputBox.SetSize(mainWidth, dynamicInputBoxHeight(available, draftLines))
			}
		}
		previousValue := m.InputBox.Value()
		previousPaletteCount := m.InputBox.PaletteMatchCount()
		var cmd tea.Cmd
		m.InputBox, cmd = m.InputBox.Update(msg)
		m.PromptDraft = m.InputBox.Value()
		if m.PromptDraft != previousValue || m.InputBox.PaletteMatchCount() != previousPaletteCount {
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		m.restoreCtrlPPaletteDraft(false)
		return m, cmd
	}
	if m.Focus == FocusOutputBox {
		if _, ok := msg.(tea.KeyMsg); ok {
			var cmd tea.Cmd
			m.OutputBox, cmd = m.OutputBox.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *BasicStateModel) updateTurnStatus(now time.Time) {
	state := m.viewedGlobalState()
	if m.ExecutorLabel == "" {
		m.ExecutorLabel = "local"
	}
	m.Sidebar.Executor = m.ExecutorLabel
	if state.AgentName == "" {
		state.AgentName = "default"
	}
	if state.ProviderName == "" {
		state.ProviderName = "-"
	}
	if state.ModelID == "" {
		state.ModelID = "-"
	}
	m.Sidebar.AgentName = state.AgentName
	m.Sidebar.Provider = state.ProviderName
	m.Sidebar.Model = state.ModelID
	m.Sidebar.SubagentSummary = m.SubagentSummary()
	m.Sidebar.BgBashCount = m.runningBackgroundBashCount()
	m.OutputBox.SetBashStates(m.bashWidgetStatuses())
	m.OutputBox.SetBashLiveData(m.bashLiveDataMap(m.canTerminateBash()), m.canTerminateBash())
	m.OutputBox.SetSubagentInfos(m.subagentWidgetInfos())
	m.Sidebar.SetTokenPeek(state.LatestToken)
	m.Sidebar.Active = state.Receiving || m.GlobalState.isSandboxInitiating()
	m.OutputBox.SetLiveStatus(outputLiveStatus(state, now))
	if warning := persistenceWarningText(state.SessionError); warning != "" {
		m.Sidebar.Status = "Save warning"
		m.Sidebar.APIStatus = warning
		return
	}
	if m.ActiveSubagentTab() == nil && m.GlobalState.isSandboxInitiating() {
		m.Sidebar.Status = "Starting sandbox"
		m.Sidebar.APIStatus = "Press Esc to cancel"
		return
	}
	if m.ActiveSubagentTab() == nil && m.stopConfirmationActive(now) {
		m.Sidebar.Status = "Press again to stop the current response"
		m.Sidebar.APIStatus = "Esc again within 2s"
		return
	}
	if state.Receiving && state.CancelRequested {
		m.Sidebar.Status = "Canceling"
		m.Sidebar.APIStatus = "Stopping current response"
		return
	}
	if state.SessionError != "" {
		m.Sidebar.Status = "Failed"
		m.Sidebar.APIStatus = state.SessionError
		return
	}
	m.StopConfirmationUntil = time.Time{}
	elapsed := time.Duration(0)
	if !state.LastActivity.IsZero() && now.After(state.LastActivity) {
		elapsed = now.Sub(state.LastActivity).Round(time.Second)
	}
	if state.TurnPhase == agent.TurnPhaseNoRecentActivity {
		m.Sidebar.Status = "No activity · " + elapsed.String()
		m.Sidebar.APIStatus = "No activity observed"
		return
	}
	switch state.TurnPhase {
	case agent.TurnPhaseConnecting:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Connecting", "Active · "+elapsed.String()
	case agent.TurnPhaseSendingRequest:
		if state.TurnDetail != "" {
			m.Sidebar.Status = "Sending " + state.TurnDetail
		} else {
			m.Sidebar.Status = "Sending request"
		}
		m.Sidebar.APIStatus = "Active · " + elapsed.String()
	case agent.TurnPhaseEvaluatingContext:
		m.Sidebar.Status = "Evaluating context"
		if state.TurnDetail != "" {
			m.Sidebar.APIStatus = state.TurnDetail + " · " + elapsed.String()
		} else {
			m.Sidebar.APIStatus = "Active · " + elapsed.String()
		}
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Streaming", "Active · "+elapsed.String()
	case agent.TurnPhaseStreamingToolCall:
		if state.TurnDetail != "" {
			m.Sidebar.Status = "Preparing " + state.TurnDetail
		} else {
			m.Sidebar.Status = "Receiving tool call"
		}
		m.Sidebar.APIStatus = "Active · " + elapsed.String()
	case agent.TurnPhaseExecutingTool:
		toolDetail := state.TurnDetail
		if toolDetail == "" {
			toolDetail = "tool"
		}
		m.Sidebar.Status, m.Sidebar.APIStatus = "Running "+toolDetail, "Active · "+elapsed.String()
	case agent.TurnPhaseWaitingForModel:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Active · "+elapsed.String()
	case agent.TurnPhaseWaitingForSubagent:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for subagent", "Active · "+elapsed.String()
	case agent.TurnPhaseCheckingProvider:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Checking provider · "+elapsed.String()
	case agent.TurnPhaseProviderReachable:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Provider reachable · "+elapsed.String()
	case agent.TurnPhaseProviderUnavailable:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Provider unavailable · "+elapsed.String()
	case agent.TurnPhaseCompacting:
		if state.TurnDetail == string(session.CompactionStagePriorContext) {
			m.Sidebar.Status, m.Sidebar.APIStatus = "Compacting prior context", "Active · "+elapsed.String()
		} else {
			m.Sidebar.Status, m.Sidebar.APIStatus = "Compacting recent work", "Active · "+elapsed.String()
		}
	case agent.TurnPhaseCompacted:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Ready", "-"
	case agent.TurnPhaseCompleted:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Ready", "-"
	case agent.TurnPhaseCanceled:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Canceled", "-"
	case agent.TurnPhaseFailed:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Failed", "Request failed"
	default:
		if state.Receiving {
			m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Active · "+elapsed.String()
		} else {
			m.Sidebar.Status, m.Sidebar.APIStatus = "Ready", "-"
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
	m.Sidebar.MouseMode = m.MouseMode
	m.Sidebar.TokenPeekVisible = m.TokenPeekVisible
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
	m.SubagentStopConfirmID = ""
	m.SubagentStopConfirmUntil = time.Time{}
	m.bindActiveConversation(true)
	if m.ActiveSubagentTab() != nil {
		m.BackgroundDrawerOpen = false
		m.Focus = FocusOutputBox
		m.InputBox.Blur()
		m.OutputBox.Focused = true
		m.OutputBox.ResetCapture()
		m.OutputBox.FocusedRow = -1
		m.OutputBox.FocusLastRow()
	} else {
		m.Focus = FocusInputBox
		m.OutputBox.Focused = false
		m.InputBox.Focus()
	}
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

func (m BasicStateModel) submitSelection(result *agent.CommandUIResult) (tea.Model, tea.Cmd) {
	selection := m.Selection
	m.Selection = nil
	m.ModelSelectorVisible = false
	updated, focusCmd := m.restoreInputFocus()
	model := updated.(BasicStateModel)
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
		m.resize(m.ViewWidth, m.ViewHeight)
		return
	}

	if m.PromptHistoryIndex == -1 {
		return
	}
	if m.PromptHistoryIndex == 0 {
		m.InputBox.SetValue(m.PromptHistoryDraft)
		m.PromptDraft = m.InputBox.Value()
		m.resize(m.ViewWidth, m.ViewHeight)
		m.resetPromptHistoryNavigation()
		return
	}
	m.PromptHistoryIndex--
	m.InputBox.SetValue(m.PromptHistory[m.PromptHistoryIndex].Content)
	m.PromptDraft = m.InputBox.Value()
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
	return tea.Tick(spinner.Dot.FPS, func(now time.Time) tea.Msg { return spinnerTickMsg(now) })
}

func (m BasicStateModel) restoreInputFocus() (tea.Model, tea.Cmd) {
	m.Focus = FocusInputBox
	return m, m.InputBox.Focus()
}

func (m *BasicStateModel) resize(width, height int) {
	if width <= 0 || height <= 0 {
		return
	}

	mainWidth, sidebarWidth, _ := basicPaneWidths(width, m.SidebarVisible)

	m.Sidebar.SetSize(sidebarWidth, height)
	if m.ActiveSubagentTab() != nil {
		actionBarHeight := 1
		outputHeight := max(0, height-actionBarHeight)
		m.OutputBox.SetSize(max(1, mainWidth-2), max(1, outputHeight-2-basicOutputMargin(outputHeight)))
		m.OutputBox.SyncViewportHeight()
	} else {
		bgBarHeight := m.backgroundBarHeight()
		available := height - bgBarHeight
		inputHeight := 0
		paletteRows := 0
		if available >= 10 {
			draftLines := m.InputBox.VisualLineCount(mainWidth)
			inputHeight = dynamicInputBoxHeight(available, draftLines)
			paletteRows = min(m.InputBox.PaletteMatchCount(), 5, available-1-inputHeight)
			if paletteRows < 0 {
				paletteRows = 0
			}
		} else {
			inputHeight = min(height-1, max(5, height/4))
			if height == 1 {
				inputHeight = 1
			}
		}
		m.InputBox.SetPaletteRows(paletteRows)
		outputHeight := max(0, height-inputHeight-paletteRows-bgBarHeight)

		m.InputBox.SetSize(mainWidth, max(1, inputHeight+paletteRows))
		m.OutputBox.SetSize(max(1, mainWidth-2), max(1, outputHeight-2-basicOutputMargin(outputHeight)))
		// Basic mode reclaims the two rows formerly used by the output border.
		m.OutputBox.SyncViewportHeight()
	}
	m.ModelSelector.SetSize(max(1, width-2), max(1, height-2))
	m.SettingsPalette.Width = min(52, width)
	m.SettingsPalette.Height = min(len(m.SettingsPalette.Items)+2, height)
	m.ExecutorsPopup.Width = min(64, width)
	m.ExecutorsPopup.Height = min(18, height)
	if m.RewindPickerVisible {
		m.RewindPicker.SetSize(width, height)
	}
	if m.BashModalVisible {
		m.BashModal.SetSize(width, height)
	}
	if m.TableModalVisible {
		m.TableModal.SetSize(width, height)
	}
}

func (m *BasicStateModel) syncAgentCommands() {
	commands := []agent.CommandInfo{}
	if lister, ok := m.Agent.(interface{ Commands() []agent.CommandInfo }); ok {
		commands = append(commands, lister.Commands()...)
	}
	commands = append(commands,
		agent.CommandInfo{Name: tuiSessionsCommand, Description: "List, resume, view, or delete conversation sessions"},
		agent.CommandInfo{Name: tuiSettingsCommand, Description: "Open the settings popup"},
		agent.CommandInfo{Name: tuiExecutorsCommand, Description: "Switch or setup the tool execution environment"},
		agent.CommandInfo{Name: tuiRewindCommand, Description: "Rewind conversation history to an earlier prompt"},
		agent.CommandInfo{Name: tuiFastForwardCommand, Description: "Fast-forward conversation history after a rewind"},
		agent.CommandInfo{Name: tuiRenameCommand, Description: "Rename the current conversation session"},
	)
	m.InputBox.SetCommands(commands)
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
	return min(available/2, draftLines+4)
}

func basicOutputMargin(outputHeight int) int {
	if outputHeight >= 4 {
		return 1
	}
	return 0
}

func basicPaneWidths(width int, sidebarVisible bool) (mainWidth, sidebarWidth, gutterWidth int) {
	if width <= 0 {
		return 0, 0, 0
	}
	if !sidebarVisible || width < 3 {
		return width, 0, 0
	}
	gutterWidth = 1
	sidebarWidth = min(32, max(22, width/4))
	if sidebarWidth > width-gutterWidth-1 {
		sidebarWidth = max(1, width/3)
	}
	sidebarWidth = min(sidebarWidth, width-gutterWidth-1)
	mainWidth = width - sidebarWidth - gutterWidth
	return mainWidth, sidebarWidth, gutterWidth
}

func (m BasicStateModel) View() string {
	if !m.Initialized {
		return "Starting..."
	}
	if m.GlobalState.ViewWidth <= 0 || m.GlobalState.ViewHeight <= 0 {
		return ""
	}

	mainWidth, sidebarWidth, gutterWidth := basicPaneWidths(m.GlobalState.ViewWidth, m.SidebarVisible)
	output := m.OutputBox.View()
	main := ""
	if m.ActiveSubagentTab() != nil {
		actionBar := m.subagentActionBarView(mainWidth)
		outputHeight := m.GlobalState.ViewHeight - 1
		if basicOutputMargin(outputHeight) == 1 {
			main = lipgloss.JoinVertical(lipgloss.Left, output, " ", actionBar)
		} else {
			main = lipgloss.JoinVertical(lipgloss.Left, output, actionBar)
		}
	} else {
		bgBarHeight := m.backgroundBarHeight()
		outputHeight := m.GlobalState.ViewHeight - m.InputBox.Height - bgBarHeight
		parts := []string{output}
		if basicOutputMargin(outputHeight) == 1 {
			parts = append(parts, " ")
		}
		parts = append(parts, m.InputBox.View())
		if bgBarHeight > 0 {
			if m.BackgroundDrawerOpen {
				parts = append(parts, m.backgroundDrawerView(mainWidth))
			} else {
				parts = append(parts, m.backgroundStatusBarView(mainWidth))
			}
		}
		main = lipgloss.JoinVertical(lipgloss.Left, parts...)
	}
	main = truncateLayoutWidth(main, mainWidth)
	view := main
	if sidebarWidth > 0 && gutterWidth > 0 {
		gutter := strings.TrimSuffix(strings.Repeat(" \n", m.GlobalState.ViewHeight), "\n")
		view = lipgloss.JoinHorizontal(lipgloss.Top, main, gutter, m.Sidebar.View())
	}
	view = strings.TrimRight(view, "\n")
	if m.ModelSelectorVisible {
		view = overlayModal(view, m.ModelSelector.View(), m.ViewWidth, m.ViewHeight)
	}
	if m.SettingsPaletteVisible {
		view = overlayModal(view, m.SettingsPalette.View(), m.ViewWidth, m.ViewHeight)
	}
	if m.ExecutorsPopupVisible {
		view = overlayModal(view, m.ExecutorsPopup.View(), m.ViewWidth, m.ViewHeight)
	}
	if m.SessionBrowserVisible {
		view = overlayModal(view, m.SessionBrowser.View(), m.ViewWidth, m.ViewHeight)
	}
	if m.RewindPickerVisible {
		view = overlayModal(view, m.RewindPicker.View(), m.ViewWidth, m.ViewHeight)
	}
	if m.BashModalVisible {
		view = overlayModal(view, m.BashModal.View(), m.ViewWidth, m.ViewHeight)
	}
	if m.TableModalVisible {
		view = overlayModal(view, m.TableModal.View(), m.ViewWidth, m.ViewHeight)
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
		event, ok := <-events
		if !ok {
			return agentEventMsg{events: events, err: errors.New("agent event stream closed")}
		}
		return agentEventMsg{event: event, events: events}
	}
}

func sendAgentRequest(agentClient AgentClient, request *agent.Request) tea.Cmd {
	return func() tea.Msg {
		return agentSendResultMsg{turnID: request.TurnID, command: request.Kind == agent.RequestKindCommand, err: agentClient.Send(request)}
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
