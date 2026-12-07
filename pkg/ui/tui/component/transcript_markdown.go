package component

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

const (
	transcriptMarkdownBorderColor      = "#334155"
	transcriptTableFocusedBorderColor  = "#38BDF8"
	transcriptTableSelectedBorderColor = "#5EEAD4"
	transcriptTableClipCueUnselected   = "#64748B"
	transcriptTableClipCueSelected     = "#5EEAD4"
	tableSubwidgetPrefix               = "table:"
)

// TableAlignment represents the horizontal alignment of a GFM table column.
type TableAlignment int

const (
	TableAlignLeft TableAlignment = iota
	TableAlignCenter
	TableAlignRight
)

// MarkdownTable holds a parsed GFM pipe table.
type MarkdownTable struct {
	Headers    []string
	Alignments []TableAlignment
	Rows       [][]string
}

// MarkdownTableSpan records the row span of a rendered table relative to its
// containing markdown output (after wrapping), along with whether the table
// overflows horizontally or vertically and therefore supports capture panning.
type MarkdownTableSpan struct {
	Index    int
	Span     RowSpan
	Overflow bool
}

// TableSubwidgetID returns the deterministic subwidget ID for the tableIndex-th
// table inside itemID.
func TableSubwidgetID(itemID string, tableIndex int) string {
	return fmt.Sprintf("%s%s:%d", tableSubwidgetPrefix, itemID, tableIndex)
}

// ParseTableSubwidgetID parses a subwidget ID created by TableSubwidgetID.
func ParseTableSubwidgetID(id string) (itemID string, tableIndex int, ok bool) {
	if !strings.HasPrefix(id, tableSubwidgetPrefix) {
		return "", 0, false
	}
	rest := strings.TrimPrefix(id, tableSubwidgetPrefix)
	sep := strings.LastIndexByte(rest, ':')
	if sep <= 0 || sep == len(rest)-1 {
		return "", 0, false
	}
	idx, err := strconv.Atoi(rest[sep+1:])
	if err != nil || idx < 0 {
		return "", 0, false
	}
	return rest[:sep], idx, true
}

func markdownToANSI(text string, wrapWidth int, baseStyle lipgloss.Style) string {
	rendered, _ := renderMarkdownWithTables(text, wrapWidth, baseStyle, false, -1, false)
	return rendered
}

// renderMarkdownWithTables renders markdown to ANSI and returns the rendered
// text along with table row spans. When preWrap is true, every non-table line
// is wrapped to wrapWidth and sealed so returned table RowSpans match the final
// wrapped line indices exactly.
func renderMarkdownWithTables(text string, wrapWidth int, baseStyle lipgloss.Style, reasoning bool, capturedTableIndex int, preWrap bool) (string, []MarkdownTableSpan) {
	rendered, spans, _ := renderMarkdownWithTablesAndState(text, wrapWidth, baseStyle, reasoning, "", capturedTableIndex, -1, nil, preWrap)
	return rendered, spans
}

func renderMarkdownWithTablesAndState(text string, wrapWidth int, baseStyle lipgloss.Style, reasoning bool, itemID string, capturedTableIndex int, focusedTableIndex int, tableStates map[string]*InlineTableState, preWrap bool) (string, []MarkdownTableSpan, []MouseHitRegion) {
	lines := strings.Split(text, "\n")
	output := make([]string, 0, len(lines))
	var tableSpans []MarkdownTableSpan
	var hitRegions []MouseHitRegion
	tableIndex := 0

	appendWrapped := func(line string) {
		if preWrap && wrapWidth > 0 {
			wrapped := sealANSILines(ansi.Wrap(line, wrapWidth, " "))
			output = append(output, strings.Split(wrapped, "\n")...)
			return
		}
		output = append(output, line)
	}

	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if isMarkdownFence(line) {
			lang := line[3:]
			codeLines := make([]string, 0)
			closed := false
			for next := index + 1; next < len(lines); next++ {
				if lines[next] == "```" {
					index = next
					closed = true
					break
				}
				codeLines = append(codeLines, lines[next])
			}
			if !closed {
				index = len(lines) - 1
			}
			if wrapWidth < 4 {
				for _, cl := range codeLines {
					appendWrapped(cl)
				}
				continue
			}
			appendWrapped(markdownCodeTopBorder(lang, wrapWidth))
			for _, codeLine := range codeLines {
				for _, row := range markdownCodeRows(codeLine, wrapWidth) {
					appendWrapped(row)
				}
			}
			appendWrapped(markdownCodeBottomBorder(wrapWidth))
			continue
		}
		if table, consumed, ok := parseMarkdownTableAt(lines, index); ok {
			startRow := len(output)
			tableID := TableSubwidgetID(itemID, tableIndex)
			var st *InlineTableState
			if tableStates != nil && itemID != "" {
				st = tableStates[tableID]
			}
			scrollX, scrollY := 0, 0
			if st != nil {
				scrollX, scrollY = st.ScrollX, st.ScrollY
			}
			tableRows, tableHits, maxX, maxY := RenderMarkdownTableLinesWithPan(table, baseStyle, reasoning, tableIndex == capturedTableIndex, tableIndex == focusedTableIndex, wrapWidth, scrollX, scrollY)
			if st != nil {
				st.MaxScrollX = maxX
				st.MaxScrollY = maxY
				if st.ScrollX > maxX {
					st.ScrollX = maxX
				}
				if st.ScrollY > maxY {
					st.ScrollY = maxY
				}
			}
			for _, row := range tableRows {
				if preWrap {
					output = append(output, sealANSILines(row))
				} else {
					output = append(output, row)
				}
			}
			for _, h := range tableHits {
				h.Row += startRow
				h.ItemID = tableID
				hitRegions = append(hitRegions, h)
			}
			endRow := len(output)
			tableSpans = append(tableSpans, MarkdownTableSpan{
				Index:    tableIndex,
				Span:     RowSpan{Start: startRow, End: endRow},
				Overflow: maxX > 0 || maxY > 0,
			})
			tableIndex++
			index += consumed - 1
			continue
		}
		if isMarkdownRule(line) {
			character := "─"
			if lipgloss.ColorProfile() == termenv.Ascii {
				character = "-"
			}
			appendWrapped(lipgloss.NewStyle().Foreground(lipgloss.Color(transcriptMarkdownBorderColor)).Render(strings.Repeat(character, wrapWidth)))
			continue
		}
		if level, headingText, ok := parseMarkdownHeading(line); ok {
			hStyle := markdownHeadingStyle(level, reasoning)
			prefix := hStyle.Render(strings.Repeat("#", level) + " ")
			appendWrapped(prefix + markdownInlineLine(headingText, hStyle))
			continue
		}
		appendWrapped(markdownInlineLine(line, baseStyle))
	}
	return strings.Join(output, "\n"), tableSpans, hitRegions
}

// ExtractMarkdownTable parses markdown text and returns the tableIndex-th GFM
// table, skipping fenced code blocks. Input is sanitized via safeTranscriptText
// so table indexing and cell content match transcript rendering.
func ExtractMarkdownTable(text string, tableIndex int) (MarkdownTable, bool) {
	text = safeTranscriptText(text)
	if tableIndex < 0 || text == "" {
		return MarkdownTable{}, false
	}
	lines := strings.Split(text, "\n")
	current := 0
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if isMarkdownFence(line) {
			closed := false
			for next := index + 1; next < len(lines); next++ {
				if lines[next] == "```" {
					index = next
					closed = true
					break
				}
			}
			if !closed {
				break
			}
			continue
		}
		if table, consumed, ok := parseMarkdownTableAt(lines, index); ok {
			if current == tableIndex {
				return table, true
			}
			current++
			index += consumed - 1
		}
	}
	return MarkdownTable{}, false
}

// CountMarkdownTables returns the number of GFM pipe tables in text (outside
// fenced code blocks).
func CountMarkdownTables(text string) int {
	text = safeTranscriptText(text)
	if text == "" {
		return 0
	}
	lines := strings.Split(text, "\n")
	count := 0
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if isMarkdownFence(line) {
			closed := false
			for next := index + 1; next < len(lines); next++ {
				if lines[next] == "```" {
					index = next
					closed = true
					break
				}
			}
			if !closed {
				break
			}
			continue
		}
		if _, consumed, ok := parseMarkdownTableAt(lines, index); ok {
			count++
			index += consumed - 1
		}
	}
	return count
}

func parseMarkdownHeading(line string) (level int, text string, ok bool) {
	// Allow 0-3 leading spaces per CommonMark ATX heading rules.
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' && spaces < 4 {
		spaces++
	}
	if spaces >= 4 || spaces >= len(line) || line[spaces] != '#' {
		return 0, "", false
	}
	rest := line[spaces:]
	hashes := 0
	for hashes < len(rest) && rest[hashes] == '#' {
		hashes++
	}
	if hashes < 1 || hashes > 6 {
		return 0, "", false
	}
	if hashes >= len(rest) || (rest[hashes] != ' ' && rest[hashes] != '\t') {
		return 0, "", false
	}
	content := strings.TrimSpace(rest[hashes:])
	// Trim optional closing # sequence (preceded by space or entire content is #).
	if strings.HasSuffix(content, "#") {
		trimmedHashes := strings.TrimRight(content, "#")
		if trimmedHashes == "" {
			content = ""
		} else if strings.HasSuffix(trimmedHashes, " ") || strings.HasSuffix(trimmedHashes, "\t") {
			content = strings.TrimSpace(trimmedHashes)
		}
	}
	if content == "" {
		return 0, "", false
	}
	return hashes, content, true
}

func markdownHeadingStyle(level int, reasoning bool) lipgloss.Style {
	if reasoning {
		// Option T2: stepped grey bold over 256-color 245 reasoning body.
		switch level {
		case 1:
			return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("253"))
		case 2:
			return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("251"))
		case 3:
			return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("249"))
		default:
			return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("247"))
		}
	}
	// Option A palette for assistant response text.
	switch level {
	case 1:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#5EEAD4"))
	case 2:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#38BDF8"))
	case 3:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#93C5FD"))
	case 4:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#CBD5E1"))
	case 5:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#94A3B8"))
	default:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#64748B"))
	}
}

func parseMarkdownTableAt(lines []string, start int) (MarkdownTable, int, bool) {
	if start+1 >= len(lines) {
		return MarkdownTable{}, 0, false
	}
	headers, okH := parseTableRow(lines[start])
	if !okH || len(headers) == 0 {
		return MarkdownTable{}, 0, false
	}
	aligns, okD := parseTableDelimiterRow(lines[start+1])
	if !okD || len(aligns) != len(headers) {
		return MarkdownTable{}, 0, false
	}
	colCount := len(headers)
	rows := make([][]string, 0)
	consumed := 2
	for j := start + 2; j < len(lines); j++ {
		raw := lines[j]
		if strings.TrimSpace(raw) == "" || isMarkdownFence(raw) || isMarkdownRule(raw) {
			break
		}
		if _, _, isHeading := parseMarkdownHeading(raw); isHeading {
			break
		}
		cells, ok := parseTableRow(raw)
		if !ok {
			break
		}
		normalized := make([]string, colCount)
		for c := 0; c < colCount && c < len(cells); c++ {
			normalized[c] = cells[c]
		}
		rows = append(rows, normalized)
		consumed++
	}
	return MarkdownTable{
		Headers:    headers,
		Alignments: aligns,
		Rows:       rows,
	}, consumed, true
}

func parseTableRow(line string) ([]string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed == "|" {
		return nil, false
	}
	var cells []string
	var cur strings.Builder
	hasPipe := false
	leadingPipe := false
	trailingPipe := false

	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if trimmed[i] == '|' {
			hasPipe = true
			if i == 0 {
				leadingPipe = true
				continue
			}
			if i == len(trimmed)-1 {
				trailingPipe = true
				continue
			}
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(trimmed[i])
	}
	if !hasPipe {
		return nil, false
	}
	if !(leadingPipe && trailingPipe && len(cells) == 0 && cur.Len() == 0) {
		cells = append(cells, strings.TrimSpace(cur.String()))
	}
	if len(cells) == 0 {
		return nil, false
	}
	return cells, true
}

func parseTableDelimiterRow(line string) ([]TableAlignment, bool) {
	cells, ok := parseTableRow(line)
	if !ok || len(cells) == 0 {
		return nil, false
	}
	aligns := make([]TableAlignment, len(cells))
	for i, cell := range cells {
		if len(cell) == 0 {
			return nil, false
		}
		leftColon := cell[0] == ':'
		rightColon := cell[len(cell)-1] == ':'
		inner := cell
		if leftColon {
			inner = inner[1:]
		}
		if rightColon && len(inner) > 0 {
			inner = inner[:len(inner)-1]
		}
		if len(inner) == 0 || strings.Trim(inner, "-") != "" {
			return nil, false
		}
		switch {
		case leftColon && rightColon:
			aligns[i] = TableAlignCenter
		case rightColon:
			aligns[i] = TableAlignRight
		default:
			aligns[i] = TableAlignLeft
		}
	}
	return aligns, true
}

// RenderMarkdownTableLines renders a MarkdownTable into box-drawn lines.
// When wrapWidth > 0 and the table's natural width exceeds wrapWidth, each row
// is clipped to wrapWidth with a right-edge ellipsis cue so visible width is
// always <= wrapWidth. When wrapWidth <= 0, the full unclipped table is
// returned (used by TableModalModel).
func RenderMarkdownTableLines(table MarkdownTable, baseStyle lipgloss.Style, reasoning bool, captured bool, wrapWidth int) []string {
	lines, _, _, _ := RenderMarkdownTableLinesWithPan(table, baseStyle, reasoning, captured, false, wrapWidth, 0, 0)
	return lines
}

// RenderMarkdownTableLinesWithPan renders a MarkdownTable with optional 2D
// inline panning and clickable pan controls when captured and overflowing.
func RenderMarkdownTableLinesWithPan(table MarkdownTable, baseStyle lipgloss.Style, reasoning bool, captured bool, focused bool, wrapWidth int, scrollX, scrollY int) ([]string, []MouseHitRegion, int, int) {
	colCount := len(table.Headers)
	if colCount == 0 {
		return nil, nil, 0, 0
	}
	headerStyle := lipgloss.NewStyle().Bold(true)
	if reasoning {
		headerStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("251"))
	}

	renderedHeaders := make([]string, colCount)
	colWidths := make([]int, colCount)
	for c := 0; c < colCount; c++ {
		renderedHeaders[c] = markdownInlineLine(table.Headers[c], headerStyle)
		colWidths[c] = max(1, ansi.StringWidth(renderedHeaders[c]))
	}
	renderedRows := make([][]string, len(table.Rows))
	for r, row := range table.Rows {
		renderedRow := make([]string, colCount)
		for c := 0; c < colCount; c++ {
			cellText := ""
			if c < len(row) {
				cellText = row[c]
			}
			renderedRow[c] = markdownInlineLine(cellText, baseStyle)
			if w := ansi.StringWidth(renderedRow[c]); w > colWidths[c] {
				colWidths[c] = w
			}
		}
		renderedRows[r] = renderedRow
	}

	ascii := lipgloss.ColorProfile() == termenv.Ascii
	tl, tm, tr := "┌", "┬", "┐"
	ml, mm, mr := "├", "┼", "┤"
	bl, bm, br := "└", "┴", "┘"
	horiz, vert := "─", "│"
	if ascii {
		tl, tm, tr = "+", "+", "+"
		ml, mm, mr = "+", "+", "+"
		bl, bm, br = "+", "+", "+"
		horiz, vert = "-", "|"
	}

	maxScrollY := 0
	visibleRows := renderedRows
	if wrapWidth > 0 && len(renderedRows) > inlineTableMaxRows {
		maxScrollY = len(renderedRows) - inlineTableMaxRows
		scrollY = min(max(0, scrollY), maxScrollY)
		visibleRows = renderedRows[scrollY : scrollY+inlineTableMaxRows]
	} else {
		scrollY = 0
	}

	maxScrollX := 0
	if wrapWidth > 0 {
		naturalWidth := 1
		for _, w := range colWidths {
			naturalWidth += w + 3
		}
		if naturalWidth > wrapWidth {
			maxScrollX = naturalWidth - wrapWidth
			scrollX = min(max(0, scrollX), maxScrollX)
		} else {
			scrollX = 0
		}
	}
	overflowing := maxScrollX > 0 || maxScrollY > 0

	borderColor := transcriptMarkdownBorderColor
	if captured && overflowing {
		borderColor = transcriptTableSelectedBorderColor
	} else if focused && overflowing {
		borderColor = transcriptTableFocusedBorderColor
	}
	borderStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(borderColor))
	renderBorder := func(s string) string {
		if ascii {
			return s
		}
		return borderStyle.Render(s)
	}
	styledVert := renderBorder(vert)

	buildRule := func(left, mid, right string) string {
		var b strings.Builder
		b.WriteString(left)
		for c, w := range colWidths {
			if c > 0 {
				b.WriteString(mid)
			}
			b.WriteString(strings.Repeat(horiz, w+2))
		}
		b.WriteString(right)
		return renderBorder(b.String())
	}

	alignCell := func(rendered string, col int) string {
		w := ansi.StringWidth(rendered)
		pad := max(0, colWidths[col]-w)
		align := TableAlignLeft
		if col < len(table.Alignments) {
			align = table.Alignments[col]
		}
		switch align {
		case TableAlignRight:
			return strings.Repeat(" ", pad) + rendered
		case TableAlignCenter:
			left := pad / 2
			right := pad - left
			return strings.Repeat(" ", left) + rendered + strings.Repeat(" ", right)
		default:
			return rendered + strings.Repeat(" ", pad)
		}
	}

	buildDataRow := func(cells []string) string {
		var b strings.Builder
		b.WriteString(styledVert)
		for c := 0; c < colCount; c++ {
			b.WriteByte(' ')
			b.WriteString(alignCell(cells[c], c))
			b.WriteByte(' ')
			b.WriteString(styledVert)
		}
		return b.String()
	}

	lines := make([]string, 0, len(visibleRows)+5)
	lines = append(lines, buildRule(tl, tm, tr))
	lines = append(lines, buildDataRow(renderedHeaders))
	lines = append(lines, buildRule(ml, mm, mr))
	for _, row := range visibleRows {
		lines = append(lines, buildDataRow(row))
	}
	lines = append(lines, buildRule(bl, bm, br))

	var hits []MouseHitRegion
	if wrapWidth > 0 {
		if maxScrollX > 0 {
			cueGlyph := "…"
			if ascii {
				cueGlyph = ">"
			}
			leftCueGlyph := "…"
			if ascii {
				leftCueGlyph = "<"
			}
			cue := cueGlyph
			leftCue := leftCueGlyph
			if !ascii {
				cueColor := transcriptTableClipCueUnselected
				if captured {
					cueColor = transcriptTableClipCueSelected
				} else if focused {
					cueColor = transcriptTableFocusedBorderColor
				}
				cueStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(cueColor))
				cue = cueStyle.Render(cueGlyph)
				leftCue = cueStyle.Render(leftCueGlyph)
			}
			hasLeft := scrollX > 0
			hasRight := scrollX < maxScrollX
			for i, row := range lines {
				if wrapWidth == 1 {
					lines[i] = cue
					continue
				}
				if wrapWidth == 2 && hasLeft && hasRight {
					lines[i] = leftCue + cue
					continue
				}
				innerW := wrapWidth
				prefix := ""
				suffix := ""
				if hasLeft {
					innerW--
					prefix = leftCue
				}
				if hasRight {
					innerW--
					suffix = cue
				}
				cut := ansi.Cut(row, scrollX, scrollX+innerW)
				pad := max(0, innerW-ansi.StringWidth(cut))
				lines[i] = prefix + cut + strings.Repeat(" ", pad) + suffix
			}
		}
		if captured && overflowing {
			ctrlRow := len(lines)
			ctrlLine, ctrlHits := renderInlineTableControls(wrapWidth, scrollX, scrollY, maxScrollX, maxScrollY, ascii)
			for i := range ctrlHits {
				ctrlHits[i].Row = ctrlRow
			}
			lines = append(lines, ctrlLine)
			hits = append(hits, ctrlHits...)
		}
	}

	return lines, hits, maxScrollX, maxScrollY
}

func renderInlineTableControls(wrapWidth, scrollX, scrollY, maxScrollX, maxScrollY int, ascii bool) (string, []MouseHitRegion) {
	chipStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(transcriptTableSelectedBorderColor))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	chips := []struct {
		label  string
		action string
	}{
		{label: "[◀]", action: "table_left"},
		{label: "[▶]", action: "table_right"},
		{label: "[▲]", action: "table_up"},
		{label: "[▼]", action: "table_down"},
	}
	if ascii {
		chips[0].label = "[<]"
		chips[1].label = "[>]"
		chips[2].label = "[^]"
		chips[3].label = "[v]"
	}
	var b strings.Builder
	var hits []MouseHitRegion
	col := 0
	for i, c := range chips {
		w := ansi.StringWidth(c.label)
		sep := 0
		if i > 0 {
			sep = 1
		}
		if col+sep+w > wrapWidth {
			break
		}
		if sep > 0 {
			b.WriteByte(' ')
			col++
		}
		startX := col
		if ascii {
			b.WriteString(c.label)
		} else {
			b.WriteString(chipStyle.Render(c.label))
		}
		col += w
		hits = append(hits, MouseHitRegion{
			StartX: startX,
			EndX:   col,
			Action: c.action,
		})
	}
	var statusParts []string
	if maxScrollX > 0 {
		statusParts = append(statusParts, fmt.Sprintf("col %d/%d", scrollX, maxScrollX))
	}
	if maxScrollY > 0 {
		statusParts = append(statusParts, fmt.Sprintf("row %d/%d", scrollY, maxScrollY))
	}
	if len(statusParts) > 0 && col+2 < wrapWidth {
		info := " " + strings.Join(statusParts, " · ")
		info = truncateSingleLine(info, wrapWidth-col)
		if ascii {
			b.WriteString(info)
		} else {
			b.WriteString(dimStyle.Render(info))
		}
	}
	return b.String(), hits
}

func isMarkdownFence(line string) bool {
	return strings.HasPrefix(line, "```") && !strings.Contains(line[3:], "`")
}

func isMarkdownRule(line string) bool {
	return len(line) >= 3 && strings.Trim(line, "-") == ""
}

func markdownCodeTopBorder(lang string, width int) string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	cornerLeft, cornerRight, horizontal := "┌", "┐", "─"
	if ascii {
		cornerLeft, cornerRight, horizontal = "+", "+", "-"
	}
	innerWidth := max(0, width-2)
	var top string
	if lang == "" || innerWidth < 3 || ansi.Truncate(lang, max(0, innerWidth-3), "") == "" {
		top = cornerLeft + strings.Repeat(horizontal, innerWidth) + cornerRight
	} else {
		label := ansi.Truncate(lang, max(0, innerWidth-3), "")
		labelPart := horizontal + " " + label + " "
		fill := max(0, innerWidth-ansi.StringWidth(labelPart))
		top = cornerLeft + labelPart + strings.Repeat(horizontal, fill) + cornerRight
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(transcriptMarkdownBorderColor)).Render(top)
}

func markdownCodeBottomBorder(width int) string {
	left, right, horizontal := "└", "┘", "─"
	if lipgloss.ColorProfile() == termenv.Ascii {
		left, right, horizontal = "+", "+", "-"
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(transcriptMarkdownBorderColor)).Render(left + strings.Repeat(horizontal, max(0, width-2)) + right)
}

func markdownCodeRows(line string, width int) []string {
	contentWidth := width - 4
	if contentWidth <= 0 {
		vertical := "│"
		if lipgloss.ColorProfile() == termenv.Ascii {
			vertical = "|"
		}
		return []string{vertical + "  " + vertical}
	}
	wrapped := strings.Split(ansi.Wrap(line, contentWidth, " "), "\n")
	rows := make([]string, 0, len(wrapped))
	left, right := "│", "│"
	if lipgloss.ColorProfile() == termenv.Ascii {
		left, right = "|", "|"
	}
	for _, content := range wrapped {
		padding := max(0, contentWidth-ansi.StringWidth(content))
		rows = append(rows, left+" "+content+strings.Repeat(" ", padding)+" "+right)
	}
	return rows
}

func markdownInlineLine(line string, baseStyle lipgloss.Style) string {
	var output strings.Builder
	plainStart := 0
	writePlain := func(end int) {
		if end > plainStart {
			output.WriteString(baseStyle.Render(line[plainStart:end]))
		}
	}
	for index := 0; index < len(line); {
		if line[index] == '`' {
			if end := strings.IndexByte(line[index+1:], '`'); end >= 0 {
				end += index + 1
				writePlain(index)
				output.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color("#FBBF24")).Render(line[index+1 : end]))
				index = end + 1
				plainStart = index
				continue
			}
		}
		if strings.HasPrefix(line[index:], "**") {
			if end := strings.Index(line[index+2:], "**"); end >= 0 {
				end += index + 2
				content := line[index+2 : end]
				writePlain(index)
				if strings.Contains(content, "*") {
					output.WriteString(markdownDegradedBoldContent(content, baseStyle))
				} else {
					style := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FB923C"))
					output.WriteString(style.Render(content))
				}
				index = end + 2
				plainStart = index
				continue
			}
			index += 2
			continue
		}
		if line[index] == '*' {
			if end := nextSingleAsterisk(line, index+1); end >= 0 {
				writePlain(index)
				style := lipgloss.NewStyle().Italic(true).Foreground(lipgloss.Color("#67E8F9"))
				output.WriteString(style.Render(line[index+1 : end]))
				index = end + 1
				plainStart = index
				continue
			}
		}
		index++
	}
	writePlain(len(line))
	return output.String()
}

func nextSingleAsterisk(line string, start int) int {
	for index := start; index < len(line); index++ {
		if line[index] != '*' {
			continue
		}
		if (index > 0 && line[index-1] == '*') || (index+1 < len(line) && line[index+1] == '*') {
			continue
		}
		return index
	}
	return -1
}

func markdownDegradedBoldContent(content string, baseStyle lipgloss.Style) string {
	if strings.Count(content, "*") == 1 {
		marker := strings.IndexByte(content, '*')
		if marker < len(content)-1 {
			style := lipgloss.NewStyle().Italic(true).Foreground(lipgloss.Color("#67E8F9"))
			return baseStyle.Render(content[:marker]) + style.Render(content[marker+1:])
		}
	}
	return markdownInlineLine(content, baseStyle)
}
