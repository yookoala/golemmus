package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type BasicStateModel struct {
	Initialized bool
	GlobalState GlobalState
	Focus       BasicStateFocus
	InputBox    component.InputBoxCompModel
	OutputBox   component.OutputBoxCompModel
	Sidebar     component.SidebarCompModel
}

type BasicStateFocus int

const (
	FocusNone BasicStateFocus = iota
	FocusInputBox
	FocusOutputBox
	FocusSidebar
)

func NewBasicStateModel(initialMessage ...string) BasicStateModel {
	initMsg := ""
	if len(initialMessage) > 0 {
		initMsg = initialMessage[0]
	}
	return BasicStateModel{
		Focus:     FocusInputBox,
		InputBox:  component.NewInputBoxModel(initMsg),
		OutputBox: component.NewOutputBoxModel(),
		Sidebar:   component.NewSidebarModel(),
	}
}

func (m *BasicStateModel) SetInput(text string) {
	m.InputBox.SetValue(text)
}

// Run starts the Bubble Tea program with the BasicStateModel.
func Run(initialMessage string) error {
	m := NewBasicStateModel(initialMessage)
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func (m BasicStateModel) Init() tea.Cmd {
	return m.InputBox.Init()
}

func (m BasicStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.GlobalState.ViewWidth = msg.Width
		m.GlobalState.ViewHeight = msg.Height
		m.resize(msg.Width, msg.Height)
		m.Initialized = true
		return m, nil
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
	}

	if m.Focus == FocusInputBox {
		var cmd tea.Cmd
		m.InputBox, cmd = m.InputBox.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m BasicStateModel) View() string {
	if !m.Initialized {
		return "Starting..."
	}
	if m.GlobalState.ViewWidth <= 0 || m.GlobalState.ViewHeight <= 0 {
		return ""
	}

	main := lipgloss.JoinVertical(lipgloss.Left, m.OutputBox.View(), m.InputBox.View())
	view := lipgloss.JoinHorizontal(lipgloss.Top, main, m.Sidebar.View())
	return strings.TrimRight(view, "\n")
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
}
