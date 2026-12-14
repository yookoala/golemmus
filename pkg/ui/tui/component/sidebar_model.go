package component

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const sidebarBackground = "#1C1E24"

type sidebarContentLine struct {
	text             string
	foreground       string
	bold             bool
	prefix           string
	prefixForeground string
	prefixBold       bool
}

var peekColors = []lipgloss.Color{
	"#0F766E",
	"#2563EB",
	"#9333EA",
	"#C2410C",
}

type SidebarCompModel struct {
	Status           string
	AgentName        string
	Executor         string
	Provider         string
	Model            string
	APIStatus        string
	SubagentSummary  string
	BgBashCount      int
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
		Executor:         "local",
		Provider:         "-",
		Model:            "-",
		APIStatus:        "-",
		SubagentSummary:  "-",
		TokenPeekVisible: true,
		spinner:          spinner.New(spinner.WithSpinner(ClockwiseDot), spinner.WithStyle(spinnerStyle)),
	}
}

func (m *SidebarCompModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
}

func (m SidebarCompModel) View() string {
	content := m.contentLines(0)
	width := m.Width
	if width <= 0 {
		width = sidebarNaturalWidth(content)
	}
	innerWidth := sidebarInnerWidth(width)
	content = m.contentLines(innerWidth)
	wrapped := make([]string, 0, len(content))
	for _, line := range content {
		wrapped = append(wrapped, sidebarWrapLine(line, innerWidth)...)
	}

	height := m.Height
	if height <= 0 {
		height = len(wrapped)
		if height >= 1 {
			height += 2
		}
	}
	innerHeight := sidebarInnerHeight(height)
	if len(wrapped) > innerHeight {
		wrapped = wrapped[:innerHeight]
	}
	for len(wrapped) < innerHeight {
		wrapped = append(wrapped, "")
	}

	rows := make([]string, 0, height)
	if height >= 3 {
		rows = append(rows, sidebarBackgroundRow(width))
	}
	for _, line := range wrapped {
		rows = append(rows, sidebarRenderRow(line, width, innerWidth))
	}
	if height >= 3 {
		rows = append(rows, sidebarBackgroundRow(width))
	}
	return strings.Join(rows, "\n")
}

func (m SidebarCompModel) contentLines(innerWidth int) []sidebarContentLine {
	lines := []sidebarContentLine{
		sidebarLine("STATUS / API", "#5EEAD4", true),
		{},
		sidebarLine("AGENT", "#94A3B8", true),
		sidebarLine(m.AgentName, "#E2E8F0", false),
		{},
		sidebarLine("EXECUTOR", "#94A3B8", true),
		sidebarLine(m.executorValue(), "#E2E8F0", false),
		{},
		sidebarLine("STATUS", "#94A3B8", true),
		m.statusLine(),
		{},
		sidebarLine("MOUSE", "#94A3B8", true),
		sidebarLine(m.mouseModeView(), "#E2E8F0", false),
		{},
		sidebarLine("LATEST TOKEN", "#94A3B8", true),
		m.tokenPeekLine(innerWidth),
		{},
		sidebarLine("PROVIDER", "#94A3B8", true),
		sidebarLine(m.Provider, "#E2E8F0", false),
		{},
		sidebarLine("MODEL", "#94A3B8", true),
		sidebarLine(m.Model, "#E2E8F0", false),
		{},
		sidebarLine("API", "#94A3B8", true),
		sidebarLine(m.APIStatus, "#E2E8F0", false),
		{},
		sidebarLine("SUBAGENTS", "#94A3B8", true),
		sidebarLine(m.SubagentSummary, "#E2E8F0", false),
	}
	if m.BgBashCount > 0 {
		lines = append(lines,
			sidebarContentLine{},
			sidebarLine("BG BASH", "#94A3B8", true),
			sidebarLine(fmt.Sprintf("%d running", m.BgBashCount), "#F59E0B", false),
		)
	}
	return lines
}

func (m SidebarCompModel) executorValue() string {
	if m.Executor == "" {
		return "local"
	}
	return m.Executor
}

func sidebarLine(text, foreground string, bold bool) sidebarContentLine {
	return sidebarContentLine{text: text, foreground: foreground, bold: bold}
}

func (m SidebarCompModel) statusLine() sidebarContentLine {
	if !m.Active {
		return sidebarLine(m.Status, "#E2E8F0", false)
	}
	return sidebarContentLine{
		text:             m.Status,
		foreground:       "#E2E8F0",
		prefix:           ansi.Strip(m.spinner.View()) + " ",
		prefixForeground: "#5EEAD4",
		prefixBold:       true,
	}
}

func (m SidebarCompModel) tokenPeekLine(innerWidth int) sidebarContentLine {
	if !m.TokenPeekVisible || m.peekToken == "" {
		return sidebarLine("-", "#E2E8F0", false)
	}
	text := "[" + m.peekToken + "]"
	if innerWidth > 0 {
		if innerWidth < 2 {
			text = ansi.Truncate(text, innerWidth, "")
		} else {
			text = "[" + ansi.Truncate(m.peekToken, innerWidth-2, "") + "]"
		}
	}
	return sidebarLine(text, string(peekColors[m.peekColor]), false)
}

func sidebarWrapLine(line sidebarContentLine, width int) []string {
	if width <= 0 {
		return []string{""}
	}
	wrap := func(text string, limit int, foreground string, bold bool) []string {
		if limit <= 0 {
			return nil
		}
		wrapped := strings.Split(ansi.Wrap(text, limit, " "), "\n")
		for i, part := range wrapped {
			wrapped[i] = sidebarText(part, foreground, bold)
		}
		return wrapped
	}
	if line.prefix == "" {
		return wrap(line.text, width, line.foreground, line.bold)
	}
	prefixWidth := ansi.StringWidth(line.prefix)
	if prefixWidth >= width {
		prefixLines := wrap(line.prefix, width, line.prefixForeground, line.prefixBold)
		return append(prefixLines, wrap(line.text, width, line.foreground, line.bold)...)
	}
	textLines := wrap(line.text, width-prefixWidth, line.foreground, line.bold)
	if len(textLines) == 0 {
		textLines = []string{""}
	}
	first := sidebarText(line.prefix, line.prefixForeground, line.prefixBold) + textLines[0]
	return append([]string{first}, textLines[1:]...)
}

func sidebarText(text, foreground string, bold bool) string {
	return lipgloss.NewStyle().
		Foreground(lipgloss.Color(foreground)).
		Background(lipgloss.Color(sidebarBackground)).
		Bold(bold).
		Render(text)
}

func sidebarNaturalWidth(lines []sidebarContentLine) int {
	width := 1
	for _, line := range lines {
		width = max(width, ansi.StringWidth(line.prefix)+ansi.StringWidth(line.text))
	}
	return width + 4
}

func sidebarInnerWidth(width int) int {
	if width >= 5 {
		return width - 4
	}
	return max(0, width)
}

func sidebarInnerHeight(height int) int {
	if height >= 3 {
		return height - 2
	}
	return max(0, height)
}

func sidebarBackgroundRow(width int) string {
	return lipgloss.NewStyle().
		Background(lipgloss.Color(sidebarBackground)).
		Render(strings.Repeat(" ", width))
}

func sidebarRenderRow(content string, width, innerWidth int) string {
	pad := 0
	if width >= 5 {
		pad = 2
	}
	text := ""
	if innerWidth > 0 {
		text = ansi.Truncate(content, innerWidth, "")
	}
	text = sidebarRestoreBackground(text)
	fill := strings.Repeat(" ", max(0, innerWidth-ansi.StringWidth(text)))
	background := lipgloss.NewStyle().Background(lipgloss.Color(sidebarBackground))
	return background.Render(strings.Repeat(" ", pad)) + text + background.Render(fill+strings.Repeat(" ", pad))
}

func sidebarRestoreBackground(text string) string {
	background := sidebarBackgroundPrefix()
	if background == "" {
		return text
	}
	return background + strings.ReplaceAll(text, "\x1b[0m", "\x1b[0m"+background) + "\x1b[0m"
}

func sidebarBackgroundPrefix() string {
	styled := lipgloss.NewStyle().Background(lipgloss.Color(sidebarBackground)).Render(" ")
	start := strings.Index(styled, "\x1b[")
	if start < 0 {
		return ""
	}
	end := strings.IndexByte(styled[start:], 'm')
	if end < 0 {
		return ""
	}
	return styled[start : start+end+1]
}

func (m SidebarCompModel) mouseModeView() string {
	if m.MouseMode {
		return "On · Ctrl+E"
	}
	return "Off · Ctrl+E"
}

func FormatTokenPeek(token string) string {
	token = ansi.Strip(token)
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

var spinnerStyle = lipgloss.NewStyle().
	Foreground(lipgloss.Color("#5EEAD4")).
	Bold(true)
