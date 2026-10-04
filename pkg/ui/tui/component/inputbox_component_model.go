package component

import (
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type InputBoxCompModel struct {
	TextArea textarea.Model
	Width    int
	Height   int
}

func NewInputBoxModel(initialText ...string) InputBoxCompModel {
	textArea := textarea.New()
	textArea.Placeholder = "Type a prompt or command"
	textArea.Prompt = "> "
	textArea.ShowLineNumbers = false
	textArea.Focus()

	if len(initialText) > 0 && initialText[0] != "" {
		textArea.SetValue(initialText[0])
		textArea.CursorEnd()
	}

	return InputBoxCompModel{TextArea: textArea}
}

func (m InputBoxCompModel) Init() tea.Cmd {
	return m.TextArea.Focus()
}

func (m InputBoxCompModel) Update(msg tea.Msg) (InputBoxCompModel, tea.Cmd) {
	var cmd tea.Cmd
	m.TextArea, cmd = m.TextArea.Update(msg)
	return m, cmd
}

func (m *InputBoxCompModel) SetValue(text string) {
	m.TextArea.SetValue(text)
	m.TextArea.CursorEnd()
}

func (m InputBoxCompModel) Value() string {
	return m.TextArea.Value()
}

func (m *InputBoxCompModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
	m.TextArea.SetWidth(width)
	m.TextArea.SetHeight(max(1, height-1))
}

func (m InputBoxCompModel) View() string {
	content := lipgloss.JoinVertical(lipgloss.Left, panelTitle.Render("PROMPT"), m.TextArea.View())
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

var (
	panelStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"})
	panelTitle = lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
			Bold(true)
)
