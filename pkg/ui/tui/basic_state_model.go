package tui

import (
	"errors"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type AgentClient interface {
	Send(*agent.Request) error
	Receive() (*agent.Event, error)
	Terminate()
	ListAllModels() []agent.ModelInfo
	SwitchActiveModel(providerKey, modelID string) error
}

type BasicStateModel struct {
	Initialized          bool
	GlobalState          GlobalState
	Focus                BasicStateFocus
	InputBox             component.InputBoxCompModel
	OutputBox            component.OutputBoxCompModel
	Sidebar              component.SidebarCompModel
	ModelSelector        component.ModelSelectorModel
	Agent                AgentClient
	InitialMessage       string
	Receiving            bool
	ModelSelectorVisible bool
	ModelSelectorLoading bool
}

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
	event *agent.Event
	err   error
}

type agentSendResultMsg struct {
	err error
}

type modelDiscoveryMsg struct {
	models      []agent.ModelInfo
	forSelector bool
}

type modelSwitchResultMsg struct {
	model agent.ModelInfo
	err   error
}

func NewBasicStateModel(initialMessage ...string) BasicStateModel {
	initMsg := ""
	if len(initialMessage) > 0 {
		initMsg = initialMessage[0]
	}
	return BasicStateModel{
		Focus:          FocusInputBox,
		InputBox:       component.NewInputBoxModel(initMsg),
		OutputBox:      component.NewOutputBoxModel(),
		Sidebar:        component.NewSidebarModel(),
		InitialMessage: "",
	}
}

func (m *BasicStateModel) SetInput(text string) {
	m.InputBox.SetValue(text)
}

func Run(initialMessage string, agentClient AgentClient) error {
	m := NewBasicStateModel()
	m.Agent = agentClient
	m.InitialMessage = initialMessage
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func (m BasicStateModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.InputBox.Init()}
	if m.Agent != nil {
		cmds = append(cmds, waitForAgentEvent(m.Agent))
		cmds = append(cmds, discoverModels(m.Agent, false))
	}
	if m.InitialMessage != "" {
		content := m.InitialMessage
		cmds = append(cmds, func() tea.Msg { return initialPromptMsg{content: content} })
	}
	return tea.Batch(cmds...)
}

func (m BasicStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.GlobalState.ViewWidth = msg.Width
		m.GlobalState.ViewHeight = msg.Height
		m.resize(msg.Width, msg.Height)
		m.Initialized = true
		return m, nil
	case initialPromptMsg:
		return m.submit(msg.content)
	case component.InputSubmitMsg:
		return m.submit(msg.Value)
	case modelDiscoveryMsg:
		for _, model := range msg.models {
			if model.IsActive {
				m.Sidebar.Provider = model.ProviderName
				m.Sidebar.Model = model.ID
				break
			}
		}
		if !msg.forSelector || !m.ModelSelectorVisible {
			return m, nil
		}
		m.ModelSelectorLoading = false
		if len(msg.models) == 0 {
			m.ModelSelectorVisible = false
			m.ModelSelector.LoadingMessage = ""
			m.OutputBox.AppendError(errors.New("no models are available"))
			return m.restoreInputFocus()
		}
		m.ModelSelector = component.NewModelSelectorModel(msg.models)
		m.ModelSelector.Focus()
		m.resize(m.GlobalState.ViewWidth, m.GlobalState.ViewHeight)
		m.Focus = FocusModelSelector
		return m, nil
	case component.ModelSelectorSelectedMsg:
		if !m.ModelSelectorVisible || m.ModelSelectorLoading {
			return m, nil
		}
		m.ModelSelectorLoading = true
		m.ModelSelector.Blur()
		m.ModelSelector.LoadingMessage = "Switching model..."
		return m, switchActiveModel(m.Agent, msg.Model)
	case component.ModelSelectorCanceledMsg:
		if !m.ModelSelectorVisible || m.ModelSelectorLoading {
			return m, nil
		}
		m.ModelSelectorVisible = false
		return m.restoreInputFocus()
	case modelSwitchResultMsg:
		m.ModelSelectorVisible = false
		m.ModelSelectorLoading = false
		m.ModelSelector.LoadingMessage = ""
		if msg.err != nil {
			m.OutputBox.AppendError(msg.err)
			return m.restoreInputFocus()
		}
		m.Sidebar.Provider = msg.model.ProviderName
		m.Sidebar.Model = msg.model.ID
		m.OutputBox.AppendEvent(&agent.Event{
			Type:    agent.EventTypeText,
			Content: "Switched to " + msg.model.ID + " (" + msg.model.ProviderName + ")",
		})
		return m.restoreInputFocus()
	case agentEventMsg:
		if msg.err != nil {
			m.Receiving = false
			m.Sidebar.Status = "Ready"
			m.OutputBox.AppendError(msg.err)
			return m, nil
		}
		m.OutputBox.AppendEvent(msg.event)
		if msg.event != nil && msg.event.End {
			m.Receiving = false
			m.Sidebar.Status = "Ready"
		}
		if m.Agent != nil {
			return m, waitForAgentEvent(m.Agent)
		}
		return m, nil
	case agentSendResultMsg:
		if msg.err != nil {
			m.Receiving = false
			m.Sidebar.Status = "Ready"
			m.OutputBox.AppendError(msg.err)
		}
		return m, nil
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			if m.Receiving {
				if m.Agent != nil {
					m.Agent.Terminate()
				}
				return m, nil
			}
			return m, tea.Quit
		}
		if m.ModelSelectorVisible {
			if m.ModelSelectorLoading {
				return m, nil
			}
			var cmd tea.Cmd
			m.ModelSelector, cmd = m.ModelSelector.Update(msg)
			return m, cmd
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

func (m BasicStateModel) submit(content string) (tea.Model, tea.Cmd) {
	trimmedContent := strings.TrimSpace(content)
	if trimmedContent == "" || m.Receiving {
		return m, nil
	}
	if trimmedContent == "/model" {
		if m.Agent == nil {
			m.OutputBox.AppendError(errors.New("agent is not configured"))
			return m, nil
		}
		m.InputBox.SetValue("")
		m.InputBox.Blur()
		m.ModelSelectorVisible = true
		m.ModelSelectorLoading = true
		m.ModelSelector = component.NewModelSelectorModel(nil)
		m.ModelSelector.LoadingMessage = "Loading models..."
		m.resize(m.GlobalState.ViewWidth, m.GlobalState.ViewHeight)
		m.Focus = FocusModelSelector
		return m, discoverModels(m.Agent, true)
	}
	if m.Agent == nil {
		m.OutputBox.AppendError(errors.New("agent is not configured"))
		return m, nil
	}

	m.OutputBox.AppendUserMessage(content)
	m.InputBox.SetValue("")
	m.Receiving = true
	m.Sidebar.Status = "Generating"
	return m, sendAgentRequest(m.Agent, content)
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
	return func() tea.Msg {
		event, err := agentClient.Receive()
		return agentEventMsg{event: event, err: err}
	}
}

func sendAgentRequest(agentClient AgentClient, content string) tea.Cmd {
	return func() tea.Msg {
		return agentSendResultMsg{err: agentClient.Send(&agent.Request{Content: content})}
	}
}

func discoverModels(agentClient AgentClient, forSelector bool) tea.Cmd {
	return func() tea.Msg {
		return modelDiscoveryMsg{models: agentClient.ListAllModels(), forSelector: forSelector}
	}
}

func switchActiveModel(agentClient AgentClient, model agent.ModelInfo) tea.Cmd {
	return func() tea.Msg {
		return modelSwitchResultMsg{
			model: model,
			err:   agentClient.SwitchActiveModel(model.ProviderKey, model.ID),
		}
	}
}
