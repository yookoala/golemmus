package component

import "github.com/charmbracelet/lipgloss"

type OutputBoxCompModel struct {
	Content string
	Width   int
	Height  int
}

func NewOutputBoxModel() OutputBoxCompModel {
	return OutputBoxCompModel{Content: "LLM output will appear here."}
}

func (m *OutputBoxCompModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
}

func (m OutputBoxCompModel) View() string {
	body := outputTextStyle.Width(m.Width).Render(m.Content)
	content := lipgloss.JoinVertical(lipgloss.Left, panelTitle.Render("OUTPUT"), body)
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

var outputTextStyle = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#E2E8F0"})
