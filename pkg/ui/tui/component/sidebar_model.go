package component

import (
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/lipgloss"
)

var peekColors = []lipgloss.Color{
	"#0F766E",
	"#2563EB",
	"#9333EA",
	"#C2410C",
}

type SidebarCompModel struct {
	Status           string
	AgentName        string
	Provider         string
	Model            string
	APIStatus        string
	SubagentSummary  string
	Active           bool
	MouseMode        bool
	TokenPeekVisible bool
	Width            int
	Height           int

	spinner   spinner.Model
	peekToken string
	peekColor int
}

func (m *SidebarCompModel) AdvanceSpinner() {
	if m.Active {
		m.spinner, _ = m.spinner.Update(m.spinner.Tick())
	}
}

func (m *SidebarCompModel) SetTokenPeek(token string) {
	peek := FormatTokenPeek(token)
	if peek == "" {
		m.peekToken = ""
		return
	}
	if peek == m.peekToken {
		return
	}
	m.peekToken = peek
	m.peekColor = (m.peekColor + 1) % len(peekColors)
}

func NewSidebarModel() SidebarCompModel {
	return SidebarCompModel{
		Status:           "Ready",
		AgentName:        "default",
		Provider:         "-",
		Model:            "-",
		APIStatus:        "-",
		SubagentSummary:  "-",
		TokenPeekVisible: true,
		spinner:          spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(spinnerStyle)),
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
		sidebarLabel.Render("AGENT"),
		m.AgentName,
		"",
		sidebarLabel.Render("STATUS"),
		m.statusView(),
		"",
		sidebarLabel.Render("MOUSE"),
		m.mouseModeView(),
		"",
		sidebarLabel.Render("LATEST TOKEN"),
		m.tokenPeekView(),
		"",
		sidebarLabel.Render("PROVIDER"),
		m.Provider,
		"",
		sidebarLabel.Render("MODEL"),
		m.Model,
		"",
		sidebarLabel.Render("API"),
		m.APIStatus,
		"",
		sidebarLabel.Render("SUBAGENTS"),
		m.SubagentSummary,
	)
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

func (m SidebarCompModel) mouseModeView() string {
	if m.MouseMode {
		return "On · Ctrl+E"
	}
	return "Off · Ctrl+E"
}

func (m SidebarCompModel) statusView() string {
	if !m.Active {
		return m.Status
	}
	return m.spinner.View() + " " + m.Status
}

func (m SidebarCompModel) tokenPeekView() string {
	if !m.TokenPeekVisible || m.peekToken == "" {
		return "-"
	}
	token := m.peekToken
	if m.Width > 2 {
		token = truncateTokenPeek(token, m.Width-2)
	}
	return lipgloss.NewStyle().Foreground(peekColors[m.peekColor]).Render("[" + token + "]")
}

func FormatTokenPeek(token string) string {
	token = strings.NewReplacer("\n", "\\n", "\r", "\\r", "\t", "\\t").Replace(token)
	if token == "" {
		return ""
	}
	return truncateTokenPeek(token, 18)
}

func truncateTokenPeek(token string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(token) <= maxRunes {
		return token
	}
	if maxRunes <= 3 {
		return string([]rune(token)[:maxRunes])
	}
	return string([]rune(token)[:maxRunes-3]) + "..."
}

var sidebarLabel = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#94A3B8"}).
	Bold(true)

var spinnerStyle = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
	Bold(true)
