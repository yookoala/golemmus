package component

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// ShortcutHelpCloseMsg signals BasicStateModel to dismiss the shortcut help panel.
type ShortcutHelpCloseMsg struct{}

// ShortcutEntry describes one keybinding entry inside ShortcutHelpModel.
type ShortcutEntry struct {
	Keys        string
	Description string
}

// ShortcutGroup groups related shortcuts under a section heading.
type ShortcutGroup struct {
	Title   string
	Entries []ShortcutEntry
}

// ShortcutHelpModel renders a scrollable, categorized keyboard shortcut overlay
// styled consistently with ContextPanelCompModel and InspectPanelModel.
type ShortcutHelpModel struct {
	EnterKeyMode EnterKeyMode
	ScrollOffset int
	Width        int
	MaxHeight    int
}

type shortcutRow struct {
	isHeader    bool
	title       string
	keys        string
	description string
}

// NewShortcutHelpModel constructs a ShortcutHelpModel reflecting enterMode.
func NewShortcutHelpModel(enterMode EnterKeyMode) ShortcutHelpModel {
	if enterMode == "" {
		enterMode = EnterKeyModeSubmit
	}
	return ShortcutHelpModel{
		EnterKeyMode: enterMode,
		Width:        76,
		MaxHeight:    18,
	}
}

// SetSize updates the overlay width and vertical budget.
func (m *ShortcutHelpModel) SetSize(width, maxHeight int) {
	if width > 0 {
		m.Width = width
	}
	if maxHeight >= 0 {
		m.MaxHeight = maxHeight
	}
	m.clampScroll()
}

// Groups returns the categorized shortcut groups adapted to EnterKeyMode.
func (m ShortcutHelpModel) Groups() []ShortcutGroup {
	submitKeys := "Enter"
	newlineKeys := "Shift+Enter, Ctrl+J, Alt+Enter"
	if m.EnterKeyMode == EnterKeyModeNewline {
		submitKeys = "Ctrl+S"
		newlineKeys = "Enter, Shift+Enter, Ctrl+J, Alt+Enter"
	}
	return []ShortcutGroup{
		{
			Title: "Input & Editing",
			Entries: []ShortcutEntry{
				{Keys: submitKeys, Description: "Submit prompt"},
				{Keys: newlineKeys, Description: "Insert newline"},
				{Keys: "Ctrl+←/→ · Alt+←/→ · Alt+B/F", Description: "Word left / right"},
				{Keys: "Ctrl+Backspace · Ctrl+W · Alt+Backspace", Description: "Delete word backward"},
				{Keys: "Ctrl+Delete · Alt+D · Alt+Delete", Description: "Delete word forward"},
				{Keys: "Ctrl+U / Ctrl+K", Description: "Delete to line start / end"},
				{Keys: "Home / End · Ctrl+E", Description: "Move to line start / end"},
				{Keys: "Ctrl+C", Description: "Clear input (when non-empty)"},
				{Keys: "Ctrl+Z, Ctrl+_ / Ctrl+Y, Alt+Z", Description: "Undo / Redo"},
				{Keys: "Ctrl+O", Description: "Edit draft in $EDITOR"},
				{Keys: "↑ / ↓", Description: "Navigate prompt history"},
			},
		},
		{
			Title: "Navigation & Views",
			Entries: []ShortcutEntry{
				{Keys: "Ctrl+F", Description: "Toggle Focus Mode"},
				{Keys: "Ctrl+G", Description: "Open Session Browser"},
				{Keys: "Ctrl+P or /", Description: "Open Command Palette"},
				{Keys: "Ctrl+A", Description: "Open Background Drawer"},
				{Keys: "Ctrl+B / Ctrl+N", Description: "Cycle tabs"},
				{Keys: "PgUp / PgDn", Description: "Scroll output"},
				{Keys: "[ / ]", Description: "Page transcript history"},
			},
		},
		{
			Title: "Turn & Session Control",
			Entries: []ShortcutEntry{
				{Keys: "Esc ×2 (or Ctrl+C when empty)", Description: "Interrupt turn / cancel sandbox"},
				{Keys: "Ctrl+B (while running)", Description: "Background subagent / bash"},
				{Keys: "Ctrl+C ×2 (empty) or Ctrl+D ×2", Description: "Quit TUI"},
			},
		},
		{
			Title: "Help",
			Entries: []ShortcutEntry{
				{Keys: "? (when input empty)", Description: "Toggle this shortcuts menu"},
			},
		},
	}
}

func (m ShortcutHelpModel) flattenedRows() []shortcutRow {
	groups := m.Groups()
	rows := make([]shortcutRow, 0, 32)
	for idx, g := range groups {
		if idx > 0 {
			rows = append(rows, shortcutRow{})
		}
		rows = append(rows, shortcutRow{isHeader: true, title: g.Title})
		for _, e := range g.Entries {
			rows = append(rows, shortcutRow{keys: e.Keys, description: e.Description})
		}
	}
	return rows
}

func (m ShortcutHelpModel) maxVisibleRows() int {
	budget := m.MaxHeight
	if budget <= 0 {
		budget = 18
	}
	reserved := 2 // header + footer
	if budget >= 8 {
		reserved += 2 // top & bottom vertical padding
	}
	rows := budget - reserved
	if rows < 1 {
		return 1
	}
	return rows
}

func (m *ShortcutHelpModel) clampScroll() {
	total := len(m.flattenedRows())
	visible := m.maxVisibleRows()
	maxOffset := max(0, total-visible)
	if m.ScrollOffset < 0 {
		m.ScrollOffset = 0
	}
	if m.ScrollOffset > maxOffset {
		m.ScrollOffset = maxOffset
	}
}

func (m ShortcutHelpModel) Update(msg tea.Msg) (ShortcutHelpModel, tea.Cmd) {
	keyMsg, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch keyMsg.String() {
	case "esc", "?", "q":
		return m, func() tea.Msg { return ShortcutHelpCloseMsg{} }
	case "up", "k":
		m.ScrollOffset--
		m.clampScroll()
		return m, nil
	case "down", "j":
		m.ScrollOffset++
		m.clampScroll()
		return m, nil
	case "pgup":
		m.ScrollOffset -= max(1, m.maxVisibleRows()-1)
		m.clampScroll()
		return m, nil
	case "pgdown":
		m.ScrollOffset += max(1, m.maxVisibleRows()-1)
		m.clampScroll()
		return m, nil
	case "home", "g":
		m.ScrollOffset = 0
		return m, nil
	case "end", "G":
		m.ScrollOffset = len(m.flattenedRows())
		m.clampScroll()
		return m, nil
	}
	return m, nil
}

// Height returns the exact number of lines View() will render.
func (m ShortcutHelpModel) Height() int {
	view := m.View()
	if view == "" {
		return 0
	}
	return strings.Count(view, "\n") + 1
}

func (m ShortcutHelpModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 76
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii

	padWidth := 0
	innerWidth := width
	if width >= contextPanelHorizontalPadding*2+12 {
		padWidth = contextPanelHorizontalPadding
		innerWidth = width - padWidth*2
	}

	budget := m.MaxHeight
	if budget <= 0 {
		budget = 18
	}
	verticalPad := budget >= 8
	contentBudget := budget
	if verticalPad {
		contentBudget -= 2
	}

	rows := m.flattenedRows()
	rowBudget := max(1, contentBudget-2)
	maxOffset := max(0, len(rows)-rowBudget)
	offset := m.ScrollOffset
	if offset < 0 {
		offset = 0
	}
	if offset > maxOffset {
		offset = maxOffset
	}
	end := min(len(rows), offset+rowBudget)

	// Compute key column width across all rows so columns stay aligned while scrolling.
	keyColW := 16
	for _, r := range rows {
		if !r.isHeader && r.keys != "" {
			if w := ansi.StringWidth(r.keys); w > keyColW {
				keyColW = w
			}
		}
	}
	maxKeyW := max(14, innerWidth*55/100)
	if keyColW > maxKeyW {
		keyColW = maxKeyW
	}

	headerLine := m.renderHeader(offset, end, len(rows), innerWidth, ascii)
	footerLine := m.renderFooter(innerWidth, ascii)

	var content []string
	content = append(content, headerLine)
	if contentBudget == 1 {
		content = content[:1]
	} else if contentBudget == 2 {
		content = append(content, footerLine)
	} else {
		for _, r := range rows[offset:end] {
			content = append(content, m.renderRow(r, keyColW, innerWidth, ascii))
		}
		content = append(content, footerLine)
	}

	lines := make([]string, 0, len(content)+2)
	if verticalPad {
		lines = append(lines, renderContextPanelBlankRow(width, ascii))
	}
	for _, line := range content {
		lines = append(lines, renderContextPanelRow(line, width, padWidth, innerWidth, ascii))
	}
	if verticalPad {
		lines = append(lines, renderContextPanelBlankRow(width, ascii))
	}
	if m.MaxHeight > 0 && len(lines) > m.MaxHeight {
		lines = lines[:m.MaxHeight]
	}
	return strings.Join(lines, "\n")
}

func (m ShortcutHelpModel) renderHeader(start, end, total, innerWidth int, ascii bool) string {
	title := "Keyboard Shortcuts"
	if total > 0 && (start > 0 || end < total) {
		title += fmt.Sprintf(" (%d-%d/%d)", start+1, end, total)
	}
	if ascii {
		return ansi.Truncate(title, innerWidth, "")
	}
	return contextStyle("#E2E8F0", true).Render(ansi.Truncate(title, innerWidth, ""))
}

func (m ShortcutHelpModel) renderRow(r shortcutRow, keyColW, innerWidth int, ascii bool) string {
	if !r.isHeader && r.keys == "" && r.description == "" {
		return ""
	}
	if r.isHeader {
		if ascii {
			return ansi.Truncate(r.title, innerWidth, "")
		}
		return contextStyle(contextColorAssistant, true).Render(ansi.Truncate(r.title, innerWidth, ""))
	}
	keyText := ansi.Truncate(r.keys, keyColW, "…")
	pad := max(0, keyColW-ansi.StringWidth(keyText))
	descBudget := max(0, innerWidth-2-ansi.StringWidth(keyText)-pad-2)
	descText := ""
	if descBudget > 0 {
		descText = ansi.Truncate(r.description, descBudget, "…")
	}
	if ascii {
		return ansi.Truncate("  "+keyText+strings.Repeat(" ", pad+2)+descText, innerWidth, "")
	}
	var b strings.Builder
	b.WriteString(contextStyle("#E2E8F0", false).Render("  "))
	b.WriteString(contextStyle("#E2E8F0", true).Render(keyText))
	b.WriteString(contextStyle("#94A3B8", false).Render(strings.Repeat(" ", pad+2)))
	if descText != "" {
		b.WriteString(contextStyle("#94A3B8", false).Render(descText))
	}
	return ansi.Truncate(b.String(), innerWidth, "")
}

func (m ShortcutHelpModel) renderFooter(innerWidth int, ascii bool) string {
	text := "↑/↓ j/k PgUp/PgDn scroll · Esc / ? / q close"
	if ascii {
		return ansi.Truncate(text, innerWidth, "")
	}
	return contextStyle("#64748B", false).Render(ansi.Truncate(text, innerWidth, ""))
}
