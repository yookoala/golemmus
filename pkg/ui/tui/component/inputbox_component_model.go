package component

import (
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type InputSubmitMsg struct {
	Value string
}

type EnterKeyMode string

const (
	EnterKeyModeSubmit  EnterKeyMode = "submit"
	EnterKeyModeNewline EnterKeyMode = "newline"
)

type InputBoxCompModel struct {
	TextArea     textarea.Model
	Width        int
	Height       int
	Focused      bool
	EnterKeyMode EnterKeyMode
}

func NewInputBoxModel(initialText ...string) InputBoxCompModel {
	textArea := textarea.New()
	textArea.FocusedStyle.CursorLine = textArea.FocusedStyle.CursorLine.UnsetBackground()
	textArea.BlurredStyle.CursorLine = textArea.BlurredStyle.CursorLine.UnsetBackground()
	textArea.Placeholder = "Type a prompt or command"
	textArea.Prompt = "> "
	textArea.ShowLineNumbers = false
	textArea.KeyMap.LinePrevious = key.NewBinding(key.WithKeys("up"), key.WithHelp("up", "previous line"))
	textArea.Focus()

	if len(initialText) > 0 && initialText[0] != "" {
		textArea.SetValue(initialText[0])
		textArea.CursorEnd()
	}

	model := InputBoxCompModel{TextArea: textArea, Focused: true}
	model.SetEnterKeyMode(EnterKeyModeSubmit)
	return model
}

func (m InputBoxCompModel) Init() tea.Cmd {
	return m.TextArea.Focus()
}

func (m InputBoxCompModel) Update(msg tea.Msg) (InputBoxCompModel, tea.Cmd) {
	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		shouldSubmit := keyMsg.String() == "enter"
		if m.EnterKeyMode == EnterKeyModeNewline {
			shouldSubmit = keyMsg.Type == tea.KeyCtrlS || keyMsg.String() == "ctrl+s"
		}
		if shouldSubmit {
			return m, func() tea.Msg { return InputSubmitMsg{Value: m.Value()} }
		}
	}

	var cmd tea.Cmd
	m.TextArea, cmd = m.TextArea.Update(msg)
	return m, cmd
}

func (m *InputBoxCompModel) SetEnterKeyMode(mode EnterKeyMode) {
	m.EnterKeyMode = mode
	if mode == EnterKeyModeNewline {
		m.TextArea.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("enter", "shift+enter", "ctrl+j"))
		return
	}
	m.TextArea.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "ctrl+j"))
}

func (m *InputBoxCompModel) SetValue(text string) {
	m.TextArea.SetValue(text)
	m.TextArea.CursorEnd()
}

func (m *InputBoxCompModel) Focus() tea.Cmd {
	m.Focused = true
	return m.TextArea.Focus()
}

func (m *InputBoxCompModel) Blur() {
	m.Focused = false
	m.TextArea.Blur()
}

func (m InputBoxCompModel) Value() string {
	return m.TextArea.Value()
}

func (m InputBoxCompModel) CursorAtInputStart() bool {
	if m.TextArea.Line() != 0 {
		return false
	}
	lineInfo := m.TextArea.LineInfo()
	return lineInfo.StartColumn+lineInfo.ColumnOffset == 0
}

func (m InputBoxCompModel) CursorAtInputEnd() bool {
	line := m.TextArea.Line()
	lines := strings.Split(m.Value(), "\n")
	if line != len(lines)-1 {
		return false
	}
	lineInfo := m.TextArea.LineInfo()
	return lineInfo.StartColumn+lineInfo.ColumnOffset == len([]rune(lines[line]))
}

func (m *InputBoxCompModel) CursorToLineStart() {
	m.TextArea.CursorStart()
}

func (m *InputBoxCompModel) CursorToLineEnd() {
	m.TextArea.CursorEnd()
}

func (m *InputBoxCompModel) CursorToInputStart() {
	for m.TextArea.Line() > 0 {
		m.TextArea.CursorUp()
	}
	m.TextArea.CursorStart()
}

func (m *InputBoxCompModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
	m.TextArea.SetWidth(width)
	m.TextArea.SetHeight(max(1, height-1))
}

func (m InputBoxCompModel) View() string {
	title := panelTitle
	if m.Focused {
		title = title.Underline(true)
	}
	content := lipgloss.JoinVertical(lipgloss.Left, title.Render("PROMPT"), m.TextArea.View())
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
