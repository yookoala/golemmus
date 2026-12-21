package component

import (
	"fmt"
	"math"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

const (
	contextPanelBackground        = "#1C1E24"
	contextPanelHorizontalPadding = 2

	contextColorSystem     = "#60A5FA"
	contextColorToolSchema = "#FBBF24"
	contextColorUser       = "#38BDF8"
	contextColorAssistant  = "#5EEAD4"
	contextColorReasoning  = "#F472B6"
	contextColorToolIO     = "#C084FC"
	contextColorFree       = "#64748B"
	contextColorCompact    = "#F59E0B"
)

// ContextPanelCloseMsg signals BasicStateModel to close the inline /context panel.
type ContextPanelCloseMsg struct{}

// ContextPanelCompactMsg signals BasicStateModel to close the panel and submit /compact.
type ContextPanelCompactMsg struct{}

// ContextSpeedStats carries conversation generation speed telemetry displayed
// inside the /context panel.
type ContextSpeedStats struct {
	LastTPS          float64
	AvgTPS           float64
	Generations      int
	StreamingSeconds float64
}

// ContextPanelCompModel renders an inline adaptive-scale context window usage
// visualization panel below InputBox.
type ContextPanelCompModel struct {
	Usage      agent.ContextUsageSnapshot
	SpeedStats ContextSpeedStats
	Width      int
	MaxHeight  int
	CanCompact bool
}

func NewContextPanelModel(usage agent.ContextUsageSnapshot) ContextPanelCompModel {
	return ContextPanelCompModel{
		Usage:      usage,
		Width:      72,
		MaxHeight:  12,
		CanCompact: true,
	}
}

func (m *ContextPanelCompModel) SetSize(width, maxHeight int) {
	if width > 0 {
		m.Width = width
	}
	if maxHeight >= 0 {
		m.MaxHeight = maxHeight
	}
}

func (m *ContextPanelCompModel) SetMaxHeight(maxHeight int) {
	if maxHeight >= 0 {
		m.MaxHeight = maxHeight
	}
}

func (m ContextPanelCompModel) Update(msg tea.Msg) (ContextPanelCompModel, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "esc", "enter", "q":
		return m, func() tea.Msg { return ContextPanelCloseMsg{} }
	case "c":
		if m.CanCompact {
			return m, func() tea.Msg { return ContextPanelCompactMsg{} }
		}
	}
	return m, nil
}

// Height returns the exact number of lines View() will render for the current
// Width and MaxHeight.
func (m ContextPanelCompModel) Height() int {
	view := m.View()
	if view == "" {
		return 0
	}
	return strings.Count(view, "\n") + 1
}

type contextCategory struct {
	label  string
	short  string
	color  string
	tokens int
	count  string
}

func (m ContextPanelCompModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 72
	}
	if m.MaxHeight == 0 {
		// Unbounded when 0, but still keep a reasonable default cap.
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
		budget = 14
	}

	headerLine := m.renderHeader(innerWidth, ascii)
	footerLine := m.renderFooter(innerWidth, ascii)
	compactionLine := m.renderCompaction(innerWidth, ascii)
	speedLine := m.renderSpeed(innerWidth, ascii)

	// Determine whether we can afford top+bottom 1-line padding.
	minPadBudget := 12
	if speedLine != "" {
		minPadBudget = 13
	}
	verticalPad := budget >= minPadBudget
	contentBudget := budget
	if verticalPad {
		contentBudget -= 2
	}

	// Build adaptive grid rows based on remaining budget.
	maxGridRows := 4
	switch {
	case contentBudget <= 3:
		maxGridRows = 1
	case contentBudget <= 6:
		maxGridRows = 1
	case contentBudget <= 8:
		maxGridRows = 2
	case contentBudget <= 10:
		maxGridRows = 3
	default:
		maxGridRows = 4
	}

	scaleLine, gridLines := m.renderAdaptiveGrid(innerWidth, maxGridRows, ascii)
	twoColBreakdown := innerWidth >= 66
	breakdownLines := m.renderBreakdown(innerWidth, twoColBreakdown, ascii)
	compactBreakdown := m.renderCompactBreakdown(innerWidth, ascii)

	var content []string
	content = append(content, headerLine)

	// Add optional sections in priority order without exceeding contentBudget.
	// Priority: grid -> footer -> scale -> breakdown -> compaction.
	if contentBudget == 1 {
		content = content[:1]
	} else if contentBudget == 2 {
		if len(gridLines) > 0 {
			content = append(content, gridLines[0])
		} else {
			content = append(content, footerLine)
		}
	} else {
		// Reserve 1 line for footer.
		remaining := contentBudget - 1 - len(content)
		if scaleLine != "" && remaining >= len(gridLines)+1 {
			content = append(content, scaleLine)
			remaining--
		}
		if len(gridLines) > 0 && remaining > 0 {
			take := min(len(gridLines), remaining)
			content = append(content, gridLines[:take]...)
			remaining -= take
		}
		// Fit full breakdown if space allows; else compact single-line summary.
		if remaining >= len(breakdownLines)+1 && compactionLine != "" {
			content = append(content, breakdownLines...)
			remaining -= len(breakdownLines)
			content = append(content, compactionLine)
			remaining--
		} else if remaining >= len(breakdownLines) {
			content = append(content, breakdownLines...)
			remaining -= len(breakdownLines)
		} else {
			if remaining >= 2 && compactionLine != "" {
				content = append(content, compactBreakdown, compactionLine)
				remaining -= 2
			} else if remaining >= 1 {
				content = append(content, compactBreakdown)
				remaining--
			}
		}
		if speedLine != "" && remaining >= 1 {
			content = append(content, speedLine)
			remaining--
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

func (m ContextPanelCompModel) renderHeader(innerWidth int, ascii bool) string {
	u := m.Usage
	modelLabel := strings.TrimSpace(u.ModelID)
	if u.ProviderName != "" && modelLabel != "" {
		modelLabel = u.ProviderName + "/" + modelLabel
	} else if u.ProviderName != "" {
		modelLabel = u.ProviderName
	}
	var summary string
	if u.ContextSize > 0 {
		pct := float64(u.TotalTokens) * 100 / float64(u.ContextSize)
		summary = fmt.Sprintf("%s / %s (%.1f%%)", formatCompactTokenCount(u.TotalTokens), formatCompactTokenCount(u.ContextSize), pct)
	} else {
		summary = fmt.Sprintf("%s tokens (window unknown)", formatCompactTokenCount(u.TotalTokens))
	}
	title := "Context Usage"
	if modelLabel != "" {
		title += " · " + modelLabel
	}
	text := title + " · " + summary
	if ascii {
		return ansi.Truncate(text, innerWidth, "")
	}
	return contextStyle("#E2E8F0", true).Render(ansi.Truncate(text, innerWidth, ""))
}

func (m ContextPanelCompModel) renderScaleLine(unit, totalCells, contextSize int, ascii bool) string {
	if contextSize <= 0 || unit <= 0 || totalCells <= 0 {
		return ""
	}
	filledGlyph := "■"
	compactGlyph := "◆"
	if ascii {
		filledGlyph = "#"
		compactGlyph = "*"
	}
	pctPerCell := float64(unit) * 100 / float64(contextSize)
	line := fmt.Sprintf("Scale: 1%s = %s (%.1f%%) · %d cells = %s",
		filledGlyph,
		formatCompactTokenCount(unit),
		pctPerCell,
		totalCells,
		formatCompactTokenCount(contextSize),
	)
	if m.Usage.TriggerTokens > 0 {
		line += fmt.Sprintf(" · %s compact (%s)", compactGlyph, formatCompactTokenCount(m.Usage.TriggerTokens))
	}
	if ascii {
		return line
	}
	return contextStyle("#94A3B8", false).Render(line)
}

func (m ContextPanelCompModel) renderAdaptiveGrid(innerWidth, maxGridRows int, ascii bool) (scaleLine string, gridLines []string) {
	u := m.Usage
	filledGlyph := "■"
	emptyGlyph := "□"
	compactGlyph := "◆"
	if ascii {
		filledGlyph = "#"
		emptyGlyph = "."
		compactGlyph = "*"
	}

	cats := []contextCategory{
		{label: "System prompt", short: "Sys", color: contextColorSystem, tokens: max(0, u.SystemTokens)},
		{label: "Tool schemas", short: "Tools", color: contextColorToolSchema, tokens: max(0, u.ToolSchemaTokens)},
		{label: "User messages", short: "User", color: contextColorUser, tokens: max(0, u.UserTokens)},
		{label: "Assistant", short: "Asst", color: contextColorAssistant, tokens: max(0, u.AssistantTokens)},
		{label: "Reasoning", short: "Think", color: contextColorReasoning, tokens: max(0, u.ReasoningTokens)},
		{label: "Tool I/O", short: "IO", color: contextColorToolIO, tokens: max(0, u.ToolIOTokens)},
	}

	cellSpace := " "
	if !ascii {
		cellSpace = contextStyle("#94A3B8", false).Render(" ")
	}

	// Unknown context window: render discrete spaced blocks of used tokens + Scale badge.
	if u.ContextSize <= 0 {
		rulerLabel := formatCompactTokenCount(u.TotalTokens)
		rulerWidth := len(rulerLabel) + 2
		availCells := (innerWidth - rulerWidth + 1) / 2
		capCells := 25
		if innerWidth < 60 {
			capCells = 20
		}
		maxCells := min(capCells, max(4, availCells))

		unit := chooseGridUnit(u.TotalTokens, maxCells)

		var cells []string
		shownCells := 0
		if u.TotalTokens <= 0 {
			shownCells = min(10, maxCells)
			for i := 0; i < shownCells; i++ {
				if ascii {
					cells = append(cells, emptyGlyph)
				} else {
					cells = append(cells, contextStyle(contextColorFree, false).Render(emptyGlyph))
				}
			}
		} else {
			shownCells = max(1, min(maxCells, (u.TotalTokens+unit-1)/unit))
			counts := allocateCategoryCells(cats, u.TotalTokens, shownCells)
			for ci, c := range cats {
				for k := 0; k < counts[ci]; k++ {
					if ascii {
						cells = append(cells, filledGlyph)
					} else {
						cells = append(cells, contextStyle(c.color, false).Render(filledGlyph))
					}
				}
			}
			for len(cells) < shownCells {
				if ascii {
					cells = append(cells, emptyGlyph)
				} else {
					cells = append(cells, contextStyle(contextColorFree, false).Render(emptyGlyph))
				}
			}
		}
		scaleText := fmt.Sprintf("Scale: 1%s = %s · %d cells shown (window unknown)", filledGlyph, formatCompactTokenCount(unit), shownCells)
		if ascii {
			scaleLine = scaleText
		} else {
			scaleLine = contextStyle("#94A3B8", false).Render(scaleText)
		}
		ruler := "  " + rulerLabel
		rulerStyled := ruler
		if !ascii {
			rulerStyled = contextStyle("#94A3B8", false).Render(ruler)
		}
		return scaleLine, []string{strings.Join(cells, cellSpace) + rulerStyled}
	}

	unit, totalCells, rows, cellsPerRow := chooseContextGrid(u.ContextSize, innerWidth, maxGridRows)
	scaleLine = m.renderScaleLine(unit, totalCells, u.ContextSize, ascii)

	filledTotal := 0
	if u.TotalTokens > 0 {
		filledTotal = int(math.Round(float64(u.TotalTokens) / float64(unit)))
		if filledTotal == 0 {
			filledTotal = 1
		}
		if filledTotal > totalCells {
			filledTotal = totalCells
		}
	}
	catCells := allocateCategoryCells(cats, u.TotalTokens, filledTotal)

	// Build flat cell color array of length totalCells ("" means empty).
	cellColors := make([]string, 0, totalCells)
	for ci, c := range cats {
		for k := 0; k < catCells[ci] && len(cellColors) < totalCells; k++ {
			cellColors = append(cellColors, c.color)
		}
	}
	for len(cellColors) < totalCells {
		cellColors = append(cellColors, "")
	}

	triggerIdx := -1
	if u.TriggerTokens > 0 && u.TriggerTokens <= u.ContextSize {
		triggerIdx = (u.TriggerTokens - 1) / unit
		if triggerIdx < 0 {
			triggerIdx = 0
		}
		if triggerIdx >= totalCells {
			triggerIdx = totalCells - 1
		}
	}

	maxRulerWidth := len(formatCompactTokenCount(u.ContextSize))
	gridLines = make([]string, 0, rows)
	for r := 0; r < rows; r++ {
		start := r * cellsPerRow
		end := min(totalCells, start+cellsPerRow)
		var b strings.Builder
		for idx := start; idx < end; idx++ {
			if idx > start {
				b.WriteString(cellSpace)
			}
			if idx == triggerIdx {
				if ascii {
					b.WriteString(compactGlyph)
				} else {
					b.WriteString(contextStyle(contextColorCompact, true).Render(compactGlyph))
				}
				continue
			}
			col := cellColors[idx]
			if col == "" {
				if ascii {
					b.WriteString(emptyGlyph)
				} else {
					b.WriteString(contextStyle(contextColorFree, false).Render(emptyGlyph))
				}
			} else {
				if ascii {
					b.WriteString(filledGlyph)
				} else {
					b.WriteString(contextStyle(col, false).Render(filledGlyph))
				}
			}
		}
		// Pad partial last row by 2*padCells spaces so right-side rulers align vertically.
		if padCells := cellsPerRow - (end - start); padCells > 0 {
			padSpaces := strings.Repeat(" ", 2*padCells)
			if ascii {
				b.WriteString(padSpaces)
			} else {
				b.WriteString(contextStyle("#94A3B8", false).Render(padSpaces))
			}
		}
		milestone := min(u.ContextSize, end*unit)
		label := formatCompactTokenCount(milestone)
		ruler := "  " + strings.Repeat(" ", max(0, maxRulerWidth-len(label))) + label
		if ascii {
			b.WriteString(ruler)
		} else {
			b.WriteString(contextStyle("#94A3B8", false).Render(ruler))
		}
		gridLines = append(gridLines, b.String())
	}
	return scaleLine, gridLines
}

// preferredContextUnit is the token step for one grid cell in normal use,
// chosen so a cell approximates one tool round-trip of context.
const preferredContextUnit = 8000

// chooseGridUnit picks the per-cell token step for rendering `totalTokens`
// (or the context window size) into at most `maxCells` grid cells. It prefers
// 8k steps so the visualization stays meaningful in normal use; tiny totals
// fall back to a fine ladder so small sessions remain visible, and values too
// large for the grid scale the unit up cleanly.
func chooseGridUnit(totalTokens, maxCells int) int {
	units := []int{1000, 2000, 4000, 5000, preferredContextUnit, 10000, 20000, 25000, 40000, 50000, 100000, 200000}
	if totalTokens <= 0 {
		return units[0]
	}
	if (totalTokens+preferredContextUnit-1)/preferredContextUnit <= maxCells {
		return preferredContextUnit
	}
	unit := units[len(units)-1]
	for _, candidate := range units {
		if (totalTokens+candidate-1)/candidate <= maxCells {
			unit = candidate
			break
		}
	}
	if (totalTokens+unit-1)/unit > maxCells {
		unit = (totalTokens + maxCells - 1) / maxCells
		if unit < 1 {
			unit = 1
		}
	}
	return unit
}

func chooseContextGrid(contextSize, innerWidth, maxGridRows int) (unit, totalCells, rows, cellsPerRow int) {
	if maxGridRows < 1 {
		maxGridRows = 1
	}
	targetRows := 1
	switch {
	case contextSize <= 64000:
		targetRows = 1
	case contextSize <= 256000:
		targetRows = 2
	case contextSize <= 512000:
		targetRows = 3
	default:
		targetRows = 4
	}
	if targetRows > maxGridRows {
		targetRows = maxGridRows
	}

	rulerWidth := len(formatCompactTokenCount(contextSize)) + 2
	availCells := (innerWidth - rulerWidth + 1) / 2
	capCells := 25
	if innerWidth < 60 {
		capCells = 20
	}
	maxCellsPerRow := min(capCells, max(4, availCells))
	maxTotalCells := targetRows * maxCellsPerRow

	// Prefer 8k-granular steps so one cell ≈ one tool round-trip of context;
	// chooseGridUnit also scales oversized windows cleanly.
	unit = chooseGridUnit(contextSize, maxTotalCells)
	totalCells = max(1, (contextSize+unit-1)/unit)
	rows = min(targetRows, totalCells)
	cellsPerRow = (totalCells + rows - 1) / rows
	if cellsPerRow > maxCellsPerRow {
		cellsPerRow = maxCellsPerRow
	}
	rows = (totalCells + cellsPerRow - 1) / cellsPerRow
	return unit, totalCells, rows, cellsPerRow
}

func allocateCategoryCells(cats []contextCategory, totalTokens, targetCells int) []int {
	counts := make([]int, len(cats))
	if targetCells <= 0 || totalTokens <= 0 {
		return counts
	}
	type frac struct {
		idx int
		rem float64
	}
	remainders := make([]frac, 0, len(cats))
	assigned := 0
	for i, c := range cats {
		if c.tokens <= 0 {
			continue
		}
		exact := float64(c.tokens) * float64(targetCells) / float64(totalTokens)
		whole := int(math.Floor(exact))
		counts[i] = whole
		assigned += whole
		remainders = append(remainders, frac{idx: i, rem: exact - float64(whole)})
	}
	// Distribute remaining cells by largest fractional remainder.
	for assigned < targetCells && len(remainders) > 0 {
		best := 0
		for i := 1; i < len(remainders); i++ {
			if remainders[i].rem > remainders[best].rem {
				best = i
			}
		}
		counts[remainders[best].idx]++
		remainders[best].rem = -1
		assigned++
	}
	return counts
}

func (m ContextPanelCompModel) breakdownEntries() []contextCategory {
	u := m.Usage
	entries := []contextCategory{
		{label: "System prompt", short: "Sys", color: contextColorSystem, tokens: max(0, u.SystemTokens)},
		{label: "Tool schemas", short: "Tools", color: contextColorToolSchema, tokens: max(0, u.ToolSchemaTokens), count: pluralizeCount(u.ToolSchemaCount, "tool", "tools")},
		{label: "User messages", short: "User", color: contextColorUser, tokens: max(0, u.UserTokens), count: pluralizeCount(u.UserCount, "msg", "msgs")},
		{label: "Assistant", short: "Asst", color: contextColorAssistant, tokens: max(0, u.AssistantTokens), count: pluralizeCount(u.AssistantCount, "msg", "msgs")},
		{label: "Reasoning", short: "Think", color: contextColorReasoning, tokens: max(0, u.ReasoningTokens)},
		{label: "Tool I/O", short: "IO", color: contextColorToolIO, tokens: max(0, u.ToolIOTokens), count: pluralizeCount(u.ToolCallCount, "call", "calls")},
	}
	if u.ContextSize > 0 {
		free := max(0, u.ContextSize-u.TotalTokens)
		entries = append(entries, contextCategory{
			label:  "Free space",
			short:  "Free",
			color:  contextColorFree,
			tokens: free,
		})
	}
	return entries
}

func (m ContextPanelCompModel) formatBreakdownEntry(e contextCategory, colWidth int, ascii bool) string {
	u := m.Usage
	denom := u.ContextSize
	if denom <= 0 {
		denom = u.TotalTokens
	}
	pct := 0.0
	if denom > 0 {
		pct = float64(e.tokens) * 100 / float64(denom)
	}
	swatch := "■"
	if e.label == "Free space" {
		swatch = "□"
	}
	if ascii {
		swatch = "#"
		if e.label == "Free space" {
			swatch = "."
		}
	}
	tokStr := formatCompactTokenCount(e.tokens)
	meta := fmt.Sprintf("%5s (%4.1f%%)", tokStr, pct)
	if e.count != "" && colWidth >= 34 {
		meta += " · " + e.count
	}
	if ascii {
		row := fmt.Sprintf("%s %-13s %s", swatch, e.label, meta)
		return ansi.Truncate(row, colWidth, "")
	}
	swatchStyled := contextStyle(e.color, false).Render(swatch)
	labelStyled := contextStyle("#E2E8F0", false).Render(fmt.Sprintf(" %-13s ", e.label))
	metaStyled := contextStyle("#94A3B8", false).Render(meta)
	return ansi.Truncate(swatchStyled+labelStyled+metaStyled, colWidth, "")
}

func (m ContextPanelCompModel) renderBreakdown(innerWidth int, twoCol, ascii bool) []string {
	entries := m.breakdownEntries()
	if twoCol && len(entries) >= 2 {
		half := (len(entries) + 1) / 2
		colW := max(1, (innerWidth-2)/2)
		lines := make([]string, 0, half)
		for i := 0; i < half; i++ {
			left := m.formatBreakdownEntry(entries[i], colW, ascii)
			if pad := colW - ansi.StringWidth(left); pad > 0 {
				if ascii {
					left += strings.Repeat(" ", pad)
				} else {
					left += contextStyle("#94A3B8", false).Render(strings.Repeat(" ", pad))
				}
			}
			right := ""
			if j := i + half; j < len(entries) {
				right = m.formatBreakdownEntry(entries[j], innerWidth-colW-2, ascii)
			}
			sep := "  "
			if !ascii {
				sep = contextStyle("#94A3B8", false).Render("  ")
			}
			lines = append(lines, left+sep+right)
		}
		return lines
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, m.formatBreakdownEntry(e, innerWidth, ascii))
	}
	return lines
}

func (m ContextPanelCompModel) renderCompactBreakdown(innerWidth int, ascii bool) string {
	entries := m.breakdownEntries()
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, fmt.Sprintf("%s %s", e.short, formatCompactTokenCount(e.tokens)))
	}
	line := ansi.Truncate(strings.Join(parts, " · "), innerWidth, "")
	if ascii {
		return line
	}
	return contextStyle("#94A3B8", false).Render(line)
}

func (m ContextPanelCompModel) renderCompaction(innerWidth int, ascii bool) string {
	u := m.Usage
	glyph := "◆"
	if ascii {
		glyph = "*"
	}
	if u.TriggerTokens <= 0 {
		text := ansi.Truncate("Auto-compact: disabled", innerWidth, "")
		if ascii {
			return text
		}
		return contextStyle("#94A3B8", false).Render(text)
	}
	var pctPart string
	if u.ContextSize > 0 {
		pct := float64(u.TriggerTokens) * 100 / float64(u.ContextSize)
		pctPart = fmt.Sprintf(" (%.0f%%)", pct)
	}
	remaining := u.TriggerTokens - u.TotalTokens
	var tail string
	if remaining > 0 {
		tail = fmt.Sprintf(" · %s until auto-compact", formatCompactTokenCount(remaining))
	} else {
		tail = " · threshold reached"
	}
	plain := fmt.Sprintf("%s Auto-compact at %s%s%s", glyph, formatCompactTokenCount(u.TriggerTokens), pctPart, tail)
	if ascii {
		return ansi.Truncate(plain, innerWidth, "")
	}
	return ansi.Truncate(
		contextStyle(contextColorCompact, true).Render(glyph)+
			contextStyle("#E2E8F0", false).Render(" Auto-compact at "+formatCompactTokenCount(u.TriggerTokens)+pctPart)+
			contextStyle("#94A3B8", false).Render(tail),
		innerWidth,
		"",
	)
}

func (m ContextPanelCompModel) renderSpeed(innerWidth int, ascii bool) string {
	s := m.SpeedStats
	if s.AvgTPS <= 0 && s.LastTPS <= 0 {
		return ""
	}
	var rateParts []string
	if s.LastTPS > 0 {
		rateParts = append(rateParts, fmt.Sprintf("%.1f tok/s last", s.LastTPS))
	}
	if s.AvgTPS > 0 {
		rateParts = append(rateParts, fmt.Sprintf("%.1f tok/s avg", s.AvgTPS))
	}
	var meta string
	if s.Generations > 0 && s.StreamingSeconds > 0 {
		genLabel := pluralizeCount(s.Generations, "generation", "generations")
		meta = fmt.Sprintf(" (%s · %.1fs streaming)", genLabel, s.StreamingSeconds)
	}
	plain := "Speed: " + strings.Join(rateParts, " · ") + meta
	if ascii {
		return ansi.Truncate(plain, innerWidth, "")
	}
	return ansi.Truncate(
		contextStyle(contextColorAssistant, true).Render("Speed: ")+
			contextStyle("#E2E8F0", false).Render(strings.Join(rateParts, " · "))+
			contextStyle("#94A3B8", false).Render(meta),
		innerWidth,
		"",
	)
}

func (m ContextPanelCompModel) renderFooter(innerWidth int, ascii bool) string {
	text := "Esc / Enter close"
	if m.CanCompact {
		text += " · c run /compact"
	}
	if ascii {
		return ansi.Truncate(text, innerWidth, "")
	}
	return contextStyle("#64748B", false).Render(ansi.Truncate(text, innerWidth, ""))
}

func contextStyle(fg string, bold bool) lipgloss.Style {
	return lipgloss.NewStyle().
		Background(lipgloss.Color(contextPanelBackground)).
		Foreground(lipgloss.Color(fg)).
		Bold(bold)
}

func renderContextPanelBlankRow(width int, ascii bool) string {
	if ascii {
		return strings.Repeat(" ", width)
	}
	return lipgloss.NewStyle().Background(lipgloss.Color(contextPanelBackground)).Render(strings.Repeat(" ", width))
}

func renderContextPanelRow(content string, width, padWidth, innerWidth int, ascii bool) string {
	trimmed := ansi.Truncate(content, innerWidth, "")
	fill := max(0, innerWidth-ansi.StringWidth(trimmed))
	if ascii {
		return strings.Repeat(" ", padWidth) + trimmed + strings.Repeat(" ", fill+padWidth)
	}
	bg := lipgloss.NewStyle().Background(lipgloss.Color(contextPanelBackground))
	pad := bg.Render(strings.Repeat(" ", padWidth))
	return pad + trimmed + bg.Render(strings.Repeat(" ", fill)) + pad
}

func formatCompactTokenCount(n int) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n >= 1_000_000:
		if n%1_000_000 == 0 {
			return fmt.Sprintf("%dM", n/1_000_000)
		}
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		if n%1_000 == 0 {
			return fmt.Sprintf("%dk", n/1_000)
		}
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func pluralizeCount(n int, singular, plural string) string {
	if n <= 0 {
		return ""
	}
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}
