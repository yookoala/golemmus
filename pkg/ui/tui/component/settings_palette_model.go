package component

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const (
	SettingKeyEnterMode       = "enter_key_mode"
	SettingKeyReasoningOutput = "reasoning_output"
	SettingKeySidebarVisible  = "sidebar_visible"
	SettingKeyTokenPeek       = "token_peek_visible"
	SettingKeyMouseMode       = "mouse_mode"
)

type SettingsPaletteItem struct {
	Key   string
	Label string
	Value string
}

type SettingsPaletteToggleMsg struct {
	Key string
}

type SettingsPaletteCloseMsg struct{}

type SettingsPaletteModel struct {
	Items    []SettingsPaletteItem
	Selected int
	Width    int
	Height   int
}

func NewSettingsPaletteModel(items []SettingsPaletteItem) SettingsPaletteModel {
	return SettingsPaletteModel{Items: items, Width: 48, Height: len(items)}
}

func (m SettingsPaletteModel) Update(msg tea.Msg) (SettingsPaletteModel, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "esc", "ctrl+p":
		return m, func() tea.Msg { return SettingsPaletteCloseMsg{} }
	case "up":
		if len(m.Items) > 0 {
			m.Selected = (m.Selected - 1 + len(m.Items)) % len(m.Items)
		}
	case "down":
		if len(m.Items) > 0 {
			m.Selected = (m.Selected + 1) % len(m.Items)
		}
	case "enter":
		if m.Selected >= 0 && m.Selected < len(m.Items) {
			key := m.Items[m.Selected].Key
			return m, func() tea.Msg { return SettingsPaletteToggleMsg{Key: key} }
		}
	}
	return m, nil
}

func (m SettingsPaletteModel) View() string {
	if len(m.Items) == 0 {
		return ""
	}
	width := m.Width
	if width <= 0 {
		width = 48
	}
	if m.Height > 0 && m.Height < len(m.Items) {
		start := min(max(0, m.Selected), max(0, len(m.Items)-m.Height))
		end := min(len(m.Items), start+m.Height)
		items := m.Items[start:end]
		lines := make([]string, len(items))
		for i, item := range items {
			lines[i] = renderSettingsPaletteRow(item, width, start+i == m.Selected)
		}
		return strings.Join(lines, "\n")
	}
	lines := make([]string, len(m.Items))
	for i, item := range m.Items {
		lines[i] = renderSettingsPaletteRow(item, width, i == m.Selected)
	}
	return strings.Join(lines, "\n")
}

func renderSettingsPaletteRow(item SettingsPaletteItem, width int, selected bool) string {
	background := lipgloss.Color("#1C1E24")
	foreground := lipgloss.Color("#E2E8F0")
	valueForeground := lipgloss.Color("#94A3B8")
	if selected {
		background = lipgloss.Color("#E2E8F0")
		foreground = lipgloss.Color("#0F172A")
		valueForeground = foreground
	}
	value := ansi.Truncate(item.Value, width, "")
	labelWidth := max(0, width-ansi.StringWidth(value)-1)
	label := ansi.Truncate(item.Label, labelWidth, "")
	padding := max(1, width-ansi.StringWidth(label)-ansi.StringWidth(value))
	content := label + strings.Repeat(" ", padding) + lipgloss.NewStyle().Foreground(valueForeground).Render(value)
	content = ansi.Truncate(content, width, "")
	style := lipgloss.NewStyle().Width(width).Background(background).Foreground(foreground)
	if selected {
		style = style.Bold(true)
	}
	return style.Render(content)
}
