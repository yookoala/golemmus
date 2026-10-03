package component

import "github.com/charmbracelet/lipgloss"

type OutputBoxModel struct {
	Content string
	Width   int
	Height  int
}

func NewOutputBoxModel() OutputBoxModel {
	return OutputBoxModel{Content: "LLM output will appear here."}
}

func (m *OutputBoxModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
}

func (m OutputBoxModel) View() string {
	body := outputTextStyle.Width(m.Width).Render(m.Content)
	content := lipgloss.JoinVertical(lipgloss.Left, panelTitle.Render("OUTPUT"), body)
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

var outputTextStyle = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#E2E8F0"})
