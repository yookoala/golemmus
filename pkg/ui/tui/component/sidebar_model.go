package component

import "github.com/charmbracelet/lipgloss"

type SidebarCompModel struct {
	Status    string
	Provider  string
	Model     string
	APIStatus string
	Width     int
	Height    int
}

func NewSidebarModel() SidebarCompModel {
	return SidebarCompModel{
		Status:    "Ready",
		Provider:  "-",
		Model:     "-",
		APIStatus: "-",
	}
}

func (m *SidebarCompModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
}

func (m SidebarCompModel) View() string {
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
