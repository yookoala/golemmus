package tui

import (
	"errors"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type AgentClient interface {
	Send(*agent.Request) error
	Subscribe() (<-chan *agent.Event, func())
	Terminate()
}

type BasicStateModel struct {
	Initialized           bool
	GlobalState           GlobalState
	Focus                 BasicStateFocus
	MouseMode             bool
	InputBox              component.InputBoxCompModel
	OutputBox             component.OutputBoxCompModel
	Sidebar               component.SidebarCompModel
	ModelSelector         component.ModelSelectorModel
	Agent                 AgentClient
	InitialMessage        string
	Receiving             bool
	TurnPhase             agent.TurnPhase
	TurnDetail            string
	LastActivity          time.Time
	StopConfirmationUntil time.Time
	ActiveTurnID          string
	ModelSelectorVisible  bool
	Selection             *agent.SelectionRequest
	Database              *db.DB
	PromptHistory         []db.PromptHistory
	PromptHistoryIndex    int
	PromptHistoryDraft    string
	promptHistoryVersion  uint64
}

const stopConfirmationWindow = 2 * time.Second

type BasicStateFocus int

const (
	FocusNone BasicStateFocus = iota
	FocusInputBox
	FocusOutputBox
	FocusSidebar
	FocusModelSelector
)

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

type promptHistoryRecordMsg struct {
	prompt db.PromptHistory
	err    error
}

type activityTickMsg time.Time

func NewBasicStateModel(initialMessage ...string) BasicStateModel {
	return NewBasicStateModelWithDB(nil, initialMessage...)
}

func NewBasicStateModelWithDB(database *db.DB, initialMessage ...string) BasicStateModel {
	initMsg := ""
	if len(initialMessage) > 0 {
		initMsg = initialMessage[0]
	}
	return BasicStateModel{
		Focus:              FocusInputBox,
		InputBox:           component.NewInputBoxModel(initMsg),
		OutputBox:          component.NewOutputBoxModel(),
		Sidebar:            component.NewSidebarModel(),
		Database:           database,
		PromptHistoryIndex: -1,
		InitialMessage:     "",
	}
}

func (m *BasicStateModel) SetInput(text string) {
	m.resetPromptHistoryNavigation()
	m.InputBox.SetValue(text)
}

func Run(initialMessage string, agentClient AgentClient, databases ...*db.DB) error {
	var database *db.DB
	if len(databases) > 0 {
		database = databases[0]
	}
	m := NewBasicStateModelWithDB(database)
	m.Agent = agentClient
	m.InitialMessage = initialMessage
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func (m BasicStateModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.InputBox.Init()}
	if m.Database != nil {
		cmds = append(cmds, loadPromptHistory(m.Database, m.promptHistoryVersion))
	}
	if m.Agent != nil {
		cmds = append(cmds, waitForAgentEvent(m.Agent))
	}
	if m.InitialMessage != "" {
		content := m.InitialMessage
		cmds = append(cmds, func() tea.Msg { return initialPromptMsg{content: content} })
	}
	return tea.Batch(cmds...)
}

func (m BasicStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case activityTickMsg:
		if !m.Receiving {
			return m, nil
		}
		m.Sidebar.AdvanceSpinner()
		m.OutputBox.AdvanceToolSpinner()
		m.updateTurnStatus(time.Time(msg))
		return m, activityTick()
	case tea.WindowSizeMsg:
		m.GlobalState.ViewWidth = msg.Width
		m.GlobalState.ViewHeight = msg.Height
		m.resize(msg.Width, msg.Height)
		m.Initialized = true
		return m, nil
	case initialPromptMsg:
		return m.submit(msg.content)
	case component.InputSubmitMsg:
		m.resetPromptHistoryNavigation()
		return m.submit(msg.Value)
	case promptHistoryLoadMsg:
		if msg.err != nil {
			if msg.version == m.promptHistoryVersion {
				m.PromptHistory = nil
			}
			m.OutputBox.AppendError(msg.err)
			return m, nil
		}
		if msg.version == m.promptHistoryVersion {
			m.PromptHistory = msg.prompts
		} else {
			m.mergePromptHistory(msg.prompts)
		}
		return m, nil
	case promptHistoryRecordMsg:
		if msg.err != nil {
			m.OutputBox.AppendError(msg.err)
			return m, nil
		}
		m.promptHistoryVersion++
		m.mergePromptHistory([]db.PromptHistory{msg.prompt})
		return m, nil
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
	case agentEventMsg:
		if msg.err != nil {
			m.Receiving = false
			m.TurnPhase = agent.TurnPhaseFailed
			m.Sidebar.Active = false
			m.Sidebar.Status = "Failed"
			m.Sidebar.APIStatus = "Agent event channel failed"
			m.OutputBox.AppendErrorForTurn(m.ActiveTurnID, msg.err)
			return m, nil
		}
		if msg.event == nil {
			return m, nil
		}
		if msg.event.Kind == agent.EventKindCommand {
			m.handleCommandEvent(msg.event.Command)
			waitCmd := waitForAgentEventStream(msg.events)
			if m.Receiving {
				return m, tea.Batch(waitCmd, activityTick())
			}
			return m, waitCmd
		}
		if msg.event.Kind == agent.EventKindSelection && msg.event.Selection != nil {
			selection := *msg.event.Selection
			m.Selection = &selection
			m.ModelSelector = component.NewModelSelectorModel(selection.Options)
			m.ModelSelector.Title = selection.Title
			m.ModelSelector.Cancellable = selection.Cancellable
			m.ModelSelectorVisible = true
			m.Focus = FocusModelSelector
			m.resize(m.GlobalState.ViewWidth, m.GlobalState.ViewHeight)
			return m, waitForAgentEventStream(msg.events)
		}
		if msg.event.Kind == agent.EventKindModelState && msg.event.ModelState != nil {
			m.Sidebar.Provider = msg.event.ModelState.ProviderName
			m.Sidebar.Model = msg.event.ModelState.ModelID
			return m, waitForAgentEventStream(msg.events)
		}
		if msg.event.Kind != "" && msg.event.Kind != agent.EventKindTurn {
			return m, waitForAgentEventStream(msg.events)
		}
		m.TurnPhase = msg.event.Phase
		m.TurnDetail = msg.event.Detail
		if (msg.event.Phase == agent.TurnPhaseStreamingText || msg.event.Phase == agent.TurnPhaseStreamingReasoning || msg.event.Phase == agent.TurnPhaseStreamingToolCall) && msg.event.Content != "" {
			m.Sidebar.SetTokenPeek(msg.event.Content)
		}
		if !msg.event.OccurredAt.IsZero() && msg.event.Phase != agent.TurnPhaseNoRecentActivity && msg.event.Phase != agent.TurnPhaseCheckingProvider && msg.event.Phase != agent.TurnPhaseProviderReachable && msg.event.Phase != agent.TurnPhaseProviderUnavailable {
			m.LastActivity = msg.event.OccurredAt
		}
		if msg.event.End {
			m.Receiving = false
			m.StopConfirmationUntil = time.Time{}
		}
		m.updateTurnStatus(time.Now())
		if err := m.OutputBox.AppendEvent(msg.event); err != nil {
			m.OutputBox.AppendErrorForTurn(msg.event.TurnID, err)
		}
		if msg.event.End && m.ActiveTurnID == msg.event.TurnID {
			m.ActiveTurnID = ""
		}
		if m.Agent != nil {
			return m, waitForAgentEventStream(msg.events)
		}
		return m, nil
	case agentSendResultMsg:
		if msg.err != nil {
			if msg.command {
				m.OutputBox.AppendError(msg.err)
				return m, nil
			}
			m.Receiving = false
			m.TurnPhase = agent.TurnPhaseFailed
			m.Sidebar.Active = false
			m.Sidebar.Status = "Failed"
			m.Sidebar.APIStatus = "Request could not be sent"
			m.OutputBox.AppendErrorForTurn(msg.turnID, msg.err)
			return m, nil
		}
		if m.Receiving {
			return m, activityTick()
		}
		return m, nil
	case tea.MouseMsg:
		if !m.MouseMode || m.ModelSelectorVisible || msg.Action != tea.MouseActionPress {
			return m, nil
		}
		if msg.X < 0 || msg.X >= m.OutputBox.Width+2 || msg.Y < 0 || msg.Y >= m.OutputBox.Height+2 {
			return m, nil
		}
		viewportOriginX, viewportOriginY := 1, 2
		isWheel := tea.MouseEvent(msg).IsWheel()
		if msg.Button != tea.MouseButtonLeft && !isWheel {
			return m, nil
		}
		inViewport := msg.Y >= viewportOriginY && msg.Y < viewportOriginY+m.OutputBox.Viewport.Height && msg.X >= viewportOriginX && msg.X < viewportOriginX+m.OutputBox.Viewport.Width
		if isWheel && !inViewport {
			return m, nil
		}
		m.InputBox.Blur()
		m.Focus = FocusOutputBox
		m.OutputBox.Focused = true
		if !inViewport {
			return m, nil
		}
		msg.X -= viewportOriginX
		msg.Y -= viewportOriginY
		var cmd tea.Cmd
		m.OutputBox, cmd = m.OutputBox.Update(msg)
		return m, cmd
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			if m.Receiving {
				m.Sidebar.Status = "Canceling"
				if m.Agent != nil {
					m.Agent.Terminate()
				}
				return m, nil
			}
			return m, tea.Quit
		}
		if msg.Type == tea.KeyCtrlP {
			m.MouseMode = !m.MouseMode
			m.Sidebar.MouseMode = m.MouseMode
			if m.MouseMode {
				return m, tea.EnableMouseCellMotion
			}
			return m, tea.DisableMouse
		}
		if m.ModelSelectorVisible {
			var cmd tea.Cmd
			m.ModelSelector, cmd = m.ModelSelector.Update(msg)
			return m, cmd
		}
		if msg.String() == "esc" && m.Receiving {
			now := time.Now()
			if m.stopConfirmationActive(now) {
				m.StopConfirmationUntil = time.Time{}
				m.Sidebar.Status = "Canceling"
				m.Sidebar.APIStatus = "Stopping current response"
				if m.Agent != nil {
					m.Agent.Terminate()
				}
				return m, nil
			}
			m.StopConfirmationUntil = now.Add(stopConfirmationWindow)
			m.updateTurnStatus(now)
			return m, nil
		}
		if msg.String() == "tab" {
			if m.Focus == FocusInputBox {
				m.InputBox.Blur()
				m.Focus = FocusOutputBox
				m.OutputBox.Focused = true
				return m, nil
			}
			m.OutputBox.Focused = false
			m.Focus = FocusInputBox
			return m, m.InputBox.Focus()
		}
		if m.Focus == FocusInputBox && (msg.String() == "up" || msg.String() == "down") {
			if msg.String() == "up" && m.InputBox.CursorAtInputStart() {
				m.navigatePromptHistory(msg.String())
				m.InputBox.CursorToInputStart()
				return m, nil
			}
			if msg.String() == "up" && m.InputBox.TextArea.Line() == 0 {
				m.InputBox.CursorToLineStart()
				return m, nil
			}
			if msg.String() == "down" && m.InputBox.CursorAtInputEnd() {
				m.navigatePromptHistory(msg.String())
				return m, nil
			}
			if msg.String() == "down" && m.InputBox.TextArea.Line() == m.InputBox.TextArea.LineCount()-1 {
				m.InputBox.CursorToLineEnd()
				return m, nil
			}
			var cmd tea.Cmd
			m.InputBox, cmd = m.InputBox.Update(msg)
			return m, cmd
		}
		if m.Focus == FocusInputBox {
			m.resetPromptHistoryNavigation()
		}
	}

	if m.Focus == FocusInputBox {
		var cmd tea.Cmd
		m.InputBox, cmd = m.InputBox.Update(msg)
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
	m.Sidebar.Active = m.Receiving
	if m.stopConfirmationActive(now) {
		m.Sidebar.Status = "Press again to stop the current response"
		m.Sidebar.APIStatus = "Esc again within 2s"
		return
	}
	m.StopConfirmationUntil = time.Time{}
	elapsed := time.Duration(0)
	if !m.LastActivity.IsZero() && now.After(m.LastActivity) {
		elapsed = now.Sub(m.LastActivity).Round(time.Second)
	}
	if m.TurnPhase == agent.TurnPhaseNoRecentActivity {
		m.Sidebar.Status = "No activity · " + elapsed.String()
		m.Sidebar.APIStatus = "No activity observed"
		return
	}
	switch m.TurnPhase {
	case agent.TurnPhaseConnecting:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Connecting", "Active · "+elapsed.String()
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Streaming", "Active · "+elapsed.String()
	case agent.TurnPhaseStreamingToolCall:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Receiving tool call", "Active · "+elapsed.String()
	case agent.TurnPhaseExecutingTool:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Running "+m.currentToolDetail(), "Active · "+elapsed.String()
	case agent.TurnPhaseWaitingForModel:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Active · "+elapsed.String()
	case agent.TurnPhaseCheckingProvider:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Checking provider"
	case agent.TurnPhaseProviderReachable:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Provider reachable"
	case agent.TurnPhaseProviderUnavailable:
		m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Provider unavailable"
	case agent.TurnPhaseCompacting:
		if m.TurnDetail == string(agent.CompactionStagePriorContext) {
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
		if m.Receiving {
			m.Sidebar.Status, m.Sidebar.APIStatus = "Waiting for model", "Active · "+elapsed.String()
		} else {
			m.Sidebar.Status, m.Sidebar.APIStatus = "Ready", "-"
		}
	}
}

func (m BasicStateModel) stopConfirmationActive(now time.Time) bool {
	return !m.StopConfirmationUntil.IsZero() && now.Before(m.StopConfirmationUntil)
}

func (m BasicStateModel) currentToolDetail() string {
	if m.TurnDetail != "" {
		return m.TurnDetail
	}
	return "tool"
}

func (m BasicStateModel) submit(content string) (tea.Model, tea.Cmd) {
	m.resetPromptHistoryNavigation()
	trimmedContent := strings.TrimSpace(content)
	if trimmedContent == "" {
		return m, nil
	}
	parsed, err := agent.ParseUserInput(content)
	if err != nil {
		m.OutputBox.AppendError(err)
		return m, nil
	}
	if parsed.Command != nil {
		if m.Agent == nil {
			m.OutputBox.AppendError(errors.New("agent is not configured"))
			return m, nil
		}
		m.InputBox.SetValue("")
		return m, sendAgentRequest(m.Agent, &agent.Request{Kind: agent.RequestKindCommand, ID: uuid.NewString(), Command: parsed.Command})
	}
	if m.Receiving {
		return m, nil
	}
	if m.Agent == nil {
		m.OutputBox.AppendError(errors.New("agent is not configured"))
		return m, nil
	}

	turnID := uuid.NewString()
	if err := m.OutputBox.AppendUserMessageForTurn("user:"+turnID, turnID, parsed.Text); err != nil {
		m.OutputBox.AppendError(err)
		return m, nil
	}
	m.ActiveTurnID = turnID
	m.InputBox.SetValue("")
	m.Receiving = true
	m.TurnPhase = agent.TurnPhaseConnecting
	m.updateTurnStatus(m.LastActivity)
	sendCmd := sendAgentRequest(m.Agent, &agent.Request{Content: parsed.Text, TurnID: turnID})
	if m.Database != nil {
		return m, tea.Batch(sendCmd, recordPrompt(m.Database, content))
	}
	return m, sendCmd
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

func (m *BasicStateModel) handleCommandEvent(command *agent.CommandEvent) {
	if command == nil {
		return
	}
	if command.Name == agent.CommandModel && command.Status == agent.CommandStatusAccepted && command.Code == "selection_required" {
		return
	}
	if command.Name == agent.CommandCompact && command.Status == agent.CommandStatusAccepted {
		if err := m.OutputBox.BeginTurn(command.RequestID); err != nil {
			m.OutputBox.AppendError(err)
			return
		}
		m.ActiveTurnID = command.RequestID
		m.Receiving = true
		m.TurnPhase = agent.TurnPhaseCompacting
		m.TurnDetail = string(agent.CompactionStagePriorContext)
		m.updateTurnStatus(time.Now())
	}
	switch command.Status {
	case agent.CommandStatusRejected, agent.CommandStatusFailed:
		m.OutputBox.AppendError(errors.New(command.Message))
	case agent.CommandStatusAccepted, agent.CommandStatusPending, agent.CommandStatusSucceeded, agent.CommandStatusCanceled, agent.CommandStatusSuperseded:
		if command.Message != "" {
			m.OutputBox.AppendEvent(&agent.Event{Type: agent.EventTypeOperation, Content: command.Message})
		}
	}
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
		return
	}

	if m.PromptHistoryIndex == -1 {
		return
	}
	if m.PromptHistoryIndex == 0 {
		m.InputBox.SetValue(m.PromptHistoryDraft)
		m.resetPromptHistoryNavigation()
		return
	}
	m.PromptHistoryIndex--
	m.InputBox.SetValue(m.PromptHistory[m.PromptHistoryIndex].Content)
}

func (m *BasicStateModel) mergePromptHistory(prompts []db.PromptHistory) {
	byID := make(map[uint]db.PromptHistory, len(prompts)+len(m.PromptHistory))
	for _, prompt := range prompts {
		byID[prompt.ID] = prompt
	}
	for _, prompt := range m.PromptHistory {
		byID[prompt.ID] = prompt
	}
	m.PromptHistory = make([]db.PromptHistory, 0, len(byID))
	for _, prompt := range byID {
		m.PromptHistory = append(m.PromptHistory, prompt)
	}
	sort.Slice(m.PromptHistory, func(i, j int) bool {
		if m.PromptHistory[i].CreatedAt.Equal(m.PromptHistory[j].CreatedAt) {
			return m.PromptHistory[i].ID > m.PromptHistory[j].ID
		}
		return m.PromptHistory[i].CreatedAt.After(m.PromptHistory[j].CreatedAt)
	})
}

func (m *BasicStateModel) resetPromptHistoryNavigation() {
	m.PromptHistoryIndex = -1
	m.PromptHistoryDraft = ""
}

func activityTick() tea.Cmd {
	return tea.Tick(time.Second, func(now time.Time) tea.Msg { return activityTickMsg(now) })
}

func (m BasicStateModel) restoreInputFocus() (tea.Model, tea.Cmd) {
	m.Focus = FocusInputBox
	return m, m.InputBox.Focus()
}

func (m *BasicStateModel) resize(width, height int) {
	if width <= 0 || height <= 0 {
		return
	}

	sidebarWidth := min(32, max(22, width/4))
	if sidebarWidth > width-1 {
		sidebarWidth = max(1, width/3)
	}
	mainWidth := max(1, width-sidebarWidth)

	inputHeight := min(height-1, max(5, height/4))
	if height == 1 {
		inputHeight = 1
	}
	outputHeight := max(0, height-inputHeight)

	m.Sidebar.SetSize(max(1, sidebarWidth-2), max(1, height-2))
	m.InputBox.SetSize(max(1, mainWidth-2), max(1, inputHeight-2))
	m.OutputBox.SetSize(max(1, mainWidth-2), max(1, outputHeight-2))
	m.ModelSelector.SetSize(max(1, width-2), max(1, height-2))
}

func (m BasicStateModel) View() string {
	if !m.Initialized {
		return "Starting..."
	}
	if m.GlobalState.ViewWidth <= 0 || m.GlobalState.ViewHeight <= 0 {
		return ""
	}
	if m.ModelSelectorVisible {
		return lipgloss.Place(
			m.GlobalState.ViewWidth,
			m.GlobalState.ViewHeight,
			lipgloss.Center,
			lipgloss.Center,
			m.ModelSelector.View(),
		)
	}

	main := lipgloss.JoinVertical(lipgloss.Left, m.OutputBox.View(), m.InputBox.View())
	view := lipgloss.JoinHorizontal(lipgloss.Top, main, m.Sidebar.View())
	return strings.TrimRight(view, "\n")
}

func waitForAgentEvent(agentClient AgentClient) tea.Cmd {
	events, _ := agentClient.Subscribe()
	return waitForAgentEventStream(events)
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

func loadPromptHistory(database *db.DB, version uint64) tea.Cmd {
	return func() tea.Msg {
		prompts, err := database.ListPrompts()
		return promptHistoryLoadMsg{prompts: prompts, version: version, err: err}
	}
}

func recordPrompt(database *db.DB, content string) tea.Cmd {
	return func() tea.Msg {
		prompt, err := database.RecordPromptEntry(content)
		return promptHistoryRecordMsg{prompt: prompt, err: err}
	}
}
