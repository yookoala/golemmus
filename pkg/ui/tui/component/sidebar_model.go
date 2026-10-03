package component

import "github.com/charmbracelet/lipgloss"

type SidebarModel struct {
	Status    string
	Provider  string
	Model     string
	APIStatus string
	Width     int
	Height    int
}

func NewSidebarModel() SidebarModel {
	return SidebarModel{
		Status:    "Ready",
		Provider:  "-",
		Model:     "-",
		APIStatus: "-",
	}
}

func (m *SidebarModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
}

func (m SidebarModel) View() string {
	content := lipgloss.JoinVertical(
		lipgloss.Left,
		panelTitle.Render("STATUS / API"),
		"",
		sidebarLabel.Render("STATUS"),
		m.Status,
		"",
		sidebarLabel.Render("PROVIDER"),
		m.Provider,
		"",
		sidebarLabel.Render("MODEL"),
		m.Model,
		"",
		sidebarLabel.Render("API"),
		m.APIStatus,
	)
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

var sidebarLabel = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#94A3B8"}).
	Bold(true)
