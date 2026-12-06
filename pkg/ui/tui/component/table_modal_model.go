package component

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// TableModalCloseMsg is emitted when the user closes the Table Viewer modal.
type TableModalCloseMsg struct{}

// TableModalData identifies the markdown table displayed by TableModalModel.
type TableModalData struct {
	ItemID     string
	TableIndex int
	Reasoning  bool
	Table      MarkdownTable
}

// TableModalModel is a 2D-scrollable modal viewer for markdown tables with a
// sticky header and horizontal panning in lockstep.
type TableModalModel struct {
	Data        TableModalData
	Width       int
	Height      int
	ScrollX     int
	ScrollY     int
	headerLines []string
	bodyLines   []string
	tableWidth  int
}

// NewTableModalModel builds a TableModalModel sized to fit within termWidth x termHeight.
func NewTableModalModel(data TableModalData, termWidth, termHeight int) TableModalModel {
	m := TableModalModel{Data: data}
	m.rebuildLines()
	m.SetSize(termWidth, termHeight)
	return m
}

// ApplyUpdate refreshes the modal in-place with an updated parsed table (e.g.
// while streaming) while preserving and clamping scroll/pan offsets.
func (m *TableModalModel) ApplyUpdate(table MarkdownTable) {
	m.Data.Table = table
	m.rebuildLines()
	m.clampScroll()
}

// SetSize recalculates modal dimensions for the current terminal size and
// clamps scroll/pan offsets to the new bounds.
func (m *TableModalModel) SetSize(termWidth, termHeight int) {
	if termWidth <= 0 {
		termWidth = 80
	}
	if termHeight <= 0 {
		termHeight = 24
	}
	modalW := termWidth - 6
	if modalW > 120 {
		modalW = 120
	}
	if modalW < 44 {
		modalW = min(termWidth, 44)
	}
	modalH := termHeight - 4
	if modalH > 36 {
		modalH = 36
	}
	if modalH < 12 {
		modalH = min(termHeight, 12)
	}
	m.Width = max(1, modalW)
	m.Height = max(1, modalH)
	m.clampScroll()
}

func (m *TableModalModel) innerWidth() int {
	if m.Width >= bashModalPadX*2+1 {
		return m.Width - bashModalPadX*2
	}
	return max(1, m.Width)
}

func (m *TableModalModel) bodyViewHeight() int {
	// Top pad (1) + title bar (1) + sticky header (len(headerLines), typically 3) + footer (1) + bottom pad (1).
	overhead := 4 + len(m.headerLines)
	return max(1, m.Height-overhead)
}

func (m *TableModalModel) maxScrollY() int {
	return max(0, len(m.bodyLines)-m.bodyViewHeight())
}

func (m *TableModalModel) maxScrollX() int {
	return max(0, m.tableWidth-m.innerWidth())
}

func (m *TableModalModel) clampScroll() {
	m.ScrollY = min(max(0, m.ScrollY), m.maxScrollY())
	m.ScrollX = min(max(0, m.ScrollX), m.maxScrollX())
}

func (m *TableModalModel) scrollVertical(delta int) {
	m.ScrollY = min(max(0, m.ScrollY+delta), m.maxScrollY())
}

func (m *TableModalModel) scrollHorizontal(delta int) {
	m.ScrollX = min(max(0, m.ScrollX+delta), m.maxScrollX())
}

func (m *TableModalModel) rebuildLines() {
	baseStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))
	if m.Data.Reasoning {
		baseStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	}
	all := RenderMarkdownTableLines(m.Data.Table, baseStyle, m.Data.Reasoning, false, 0)
	if len(all) == 0 {
		m.headerLines = nil
		m.bodyLines = nil
		m.tableWidth = 0
		return
	}
	headerCount := min(3, len(all))
	m.headerLines = all[:headerCount]
	m.bodyLines = all[headerCount:]
	m.tableWidth = 0
	for _, line := range all {
		if w := ansi.StringWidth(line); w > m.tableWidth {
			m.tableWidth = w
		}
	}
}

// Update handles keyboard and mouse wheel input when the Table Viewer modal is focused.
func (m TableModalModel) Update(msg tea.Msg) (TableModalModel, tea.Cmd) {
	if mouse, ok := msg.(tea.MouseMsg); ok {
		switch mouse.Button {
		case tea.MouseButtonWheelUp:
			m.scrollVertical(-3)
		case tea.MouseButtonWheelDown:
			m.scrollVertical(3)
		case tea.MouseButtonWheelLeft:
			m.scrollHorizontal(-4)
		case tea.MouseButtonWheelRight:
			m.scrollHorizontal(4)
		}
		return m, nil
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}

	switch key.String() {
	case "esc", "q":
		return m, func() tea.Msg { return TableModalCloseMsg{} }
	case "up", "k":
		m.scrollVertical(-1)
	case "down", "j":
		m.scrollVertical(1)
	case "pgup", "b":
		m.scrollVertical(-max(1, m.bodyViewHeight()/2))
	case "pgdown", "f":
		m.scrollVertical(max(1, m.bodyViewHeight()/2))
	case "g":
		m.ScrollY = 0
	case "G":
		m.ScrollY = m.maxScrollY()
	case "left", "h":
		m.scrollHorizontal(-4)
	case "right", "l":
		m.scrollHorizontal(4)
	case "shift+left", "H":
		m.scrollHorizontal(-16)
	case "shift+right", "L":
		m.scrollHorizontal(16)
	case "0", "home":
		m.ScrollX = 0
	case "$", "end":
		m.ScrollX = m.maxScrollX()
	}
	return m, nil
}

// View renders the borderless, solid-background 2D-scrollable Table Viewer modal.
func (m TableModalModel) View() string {
	width := max(1, m.Width)
	innerW := m.innerWidth()
	dimStyle := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("245"))
	spacerStyle := lipgloss.NewStyle().Background(bashModalBg)

	rows := make([]string, 0, m.Height)
	rows = append(rows, bashModalBlankRow(width, bashModalBg))

	// 1. Title bar
	titleStyled := lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#F8FAFC")).Render("Table Viewer")
	dims := fmt.Sprintf("%d cols · %d rows", len(m.Data.Table.Headers), len(m.Data.Table.Rows))
	headerBar := titleStyled + spacerStyle.Render("  ") + dimStyle.Render(dims)
	if m.Data.Reasoning {
		badge := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#94A3B8")).Render("[Thinking]")
		headerBar += spacerStyle.Render("  ") + badge
	}
	rows = append(rows, bashModalRenderRow(ansi.Truncate(headerBar, innerW, "…"), width, innerW, bashModalBg))

	// 2. Sticky table header (panned horizontally in lockstep with body rows)
	for _, hLine := range m.headerLines {
		panned := panTableLine(hLine, m.ScrollX, innerW)
		rows = append(rows, bashModalRenderRow(panned, width, innerW, bashModalBg))
	}

	// 3. Scrollable body rows
	bodyH := m.bodyViewHeight()
	startY := min(m.ScrollY, len(m.bodyLines))
	endY := min(len(m.bodyLines), startY+bodyH)
	for i := startY; i < endY; i++ {
		panned := panTableLine(m.bodyLines[i], m.ScrollX, innerW)
		rows = append(rows, bashModalRenderRow(panned, width, innerW, bashModalBg))
	}
	for rendered := endY - startY; rendered < bodyH; rendered++ {
		rows = append(rows, bashModalRenderRow("", width, innerW, bashModalBg))
	}

	// 4. Footer bar with live scroll/pan indicators
	rows = append(rows, bashModalRenderRow(m.renderFooter(innerW), width, innerW, bashModalBg))

	// Bottom solid padding row
	rows = append(rows, bashModalBlankRow(width, bashModalBg))

	return strings.Join(rows, "\n")
}

func panTableLine(line string, scrollX, width int) string {
	if width <= 0 {
		return ""
	}
	cut := ansi.Cut(line, scrollX, scrollX+width)
	return sealANSILines(cut)
}

func (m TableModalModel) renderFooter(width int) string {
	totalRows := len(m.Data.Table.Rows)
	bodyH := m.bodyViewHeight()
	rowLabel := "Rows 0/0"
	if totalRows > 0 {
		first := min(totalRows, m.ScrollY+1)
		last := min(totalRows, m.ScrollY+bodyH)
		rowLabel = fmt.Sprintf("Rows %d-%d/%d", first, last, totalRows)
	}
	colLabel := "Cols 0/0"
	if m.tableWidth > 0 {
		firstCol := min(m.tableWidth, m.ScrollX+1)
		lastCol := min(m.tableWidth, m.ScrollX+width)
		colLabel = fmt.Sprintf("Cols %d-%d/%d", firstCol, lastCol, m.tableWidth)
	}
	sep := " · "
	hint := "↑↓←→ pan · 0/$ edges · Esc close"
	if lipgloss.ColorProfile() == termenv.Ascii {
		sep = " | "
		hint = "arrows/hjkl pan | 0/$ edges | Esc close"
	}
	text := rowLabel + sep + colLabel + sep + hint
	dim := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("245"))
	return dim.Render(ansi.Truncate(text, width, "…"))
}
