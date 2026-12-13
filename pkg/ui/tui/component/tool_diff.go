package component

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const (
	diffSideBySideMinWidth = 100
	maxDiffDisplayRows     = 120
	maxLCSMatrixCells      = 200 * 200

	diffDeleteBg     = "#2D161A"
	diffDeleteEmphBg = "#4A1E24"
	diffDeleteFg     = "#FCA5A5"

	diffInsertBg     = "#132A1F"
	diffInsertEmphBg = "#1E4631"
	diffInsertFg     = "#86EFAC"

	diffLineNoFg  = "242"
	diffDividerFg = "239"
	diffMutedFg   = "245"
)

type diffOpKind int

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
)

type diffOp struct {
	kind diffOpKind
	text string
}

type sideBySideRow struct {
	oldNo   int
	oldText string
	oldKind diffOpKind
	hasOld  bool
	newNo   int
	newText string
	newKind diffOpKind
	hasNew  bool
}

func splitDiffLines(text string) []string {
	if text == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(text, "\n")
	return strings.Split(trimmed, "\n")
}

// computeLineDiff produces an ordered sequence of equal/delete/insert operations
// using LCS with common-prefix/suffix trimming and a safe O(N) fallback for huge inputs.
func computeLineDiff(oldLines, newLines []string) []diffOp {
	if len(oldLines) == 0 && len(newLines) == 0 {
		return nil
	}
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldRem := oldLines[prefix:]
	newRem := newLines[prefix:]
	suffix := 0
	for suffix < len(oldRem) && suffix < len(newRem) && oldRem[len(oldRem)-1-suffix] == newRem[len(newRem)-1-suffix] {
		suffix++
	}
	oldMid := oldRem[:len(oldRem)-suffix]
	newMid := newRem[:len(newRem)-suffix]

	ops := make([]diffOp, 0, len(oldLines)+len(newLines))
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: diffEqual, text: oldLines[i]})
	}

	if len(oldMid) == 0 {
		for _, line := range newMid {
			ops = append(ops, diffOp{kind: diffInsert, text: line})
		}
	} else if len(newMid) == 0 {
		for _, line := range oldMid {
			ops = append(ops, diffOp{kind: diffDelete, text: line})
		}
	} else if len(oldMid)*len(newMid) > maxLCSMatrixCells {
		for _, line := range oldMid {
			ops = append(ops, diffOp{kind: diffDelete, text: line})
		}
		for _, line := range newMid {
			ops = append(ops, diffOp{kind: diffInsert, text: line})
		}
	} else {
		m, n := len(oldMid), len(newMid)
		dp := make([][]int, m+1)
		for i := range dp {
			dp[i] = make([]int, n+1)
		}
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				if oldMid[i] == newMid[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m && j < n {
			if oldMid[i] == newMid[j] {
				ops = append(ops, diffOp{kind: diffEqual, text: oldMid[i]})
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				ops = append(ops, diffOp{kind: diffDelete, text: oldMid[i]})
				i++
			} else {
				ops = append(ops, diffOp{kind: diffInsert, text: newMid[j]})
				j++
			}
		}
		for ; i < m; i++ {
			ops = append(ops, diffOp{kind: diffDelete, text: oldMid[i]})
		}
		for ; j < n; j++ {
			ops = append(ops, diffOp{kind: diffInsert, text: newMid[j]})
		}
	}

	for i := len(oldRem) - suffix; i < len(oldRem); i++ {
		ops = append(ops, diffOp{kind: diffEqual, text: oldRem[i]})
	}
	return ops
}

// intralineSpans splits a paired old/new line into common prefix, changed middle,
// and common suffix on rune boundaries.
func intralineSpans(oldStr, newStr string) (oldPre, oldMid, oldSuf, newPre, newMid, newSuf string) {
	oldRunes := []rune(oldStr)
	newRunes := []rune(newStr)
	pre := 0
	for pre < len(oldRunes) && pre < len(newRunes) && oldRunes[pre] == newRunes[pre] {
		pre++
	}
	oldRest := oldRunes[pre:]
	newRest := newRunes[pre:]
	suf := 0
	for suf < len(oldRest) && suf < len(newRest) && oldRest[len(oldRest)-1-suf] == newRest[len(newRest)-1-suf] {
		suf++
	}
	return string(oldRunes[:pre]),
		string(oldRest[:len(oldRest)-suf]),
		string(oldRest[len(oldRest)-suf:]),
		string(newRunes[:pre]),
		string(newRest[:len(newRest)-suf]),
		string(newRest[len(newRest)-suf:])
}

func sanitizeCodeLine(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\t", "    ")
	return safeTranscriptText(s)
}

func digitWidth(n int) int {
	if n < 10 {
		return 1
	}
	w := 0
	for n > 0 {
		w++
		n /= 10
	}
	return w
}

func renderDiffDisplay(diff *transcript.ToolDiffDisplay, payloadTruncated bool, width int) []string {
	if diff == nil || width <= 0 {
		return nil
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii

	oldLines := splitDiffLines(diff.OldText)
	newLines := splitDiffLines(diff.NewText)

	isSingleSided := diff.Operation == "create" || diff.Operation == "append" || diff.Operation == "delete"
	useSideBySide := width >= diffSideBySideMinWidth && !isSingleSided && (len(oldLines) > 0 || len(newLines) > 0)

	var lines []string
	if useSideBySide {
		lines = renderSideBySideDiff(diff, oldLines, newLines, width, ascii)
	} else if isSingleSided {
		lines = renderSingleSidedDiff(diff, oldLines, newLines, width, ascii)
	} else {
		lines = renderUnifiedDiff(diff, oldLines, newLines, width, ascii)
	}

	if len(lines) > maxDiffDisplayRows {
		extra := len(lines) - maxDiffDisplayRows
		lines = lines[:maxDiffDisplayRows]
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		note := fmt.Sprintf("%s (truncated, %d more lines)", ellipsis, extra)
		lines = append(lines, renderMutedDiffLine(note, width, ascii))
	}
	if payloadTruncated {
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		note := fmt.Sprintf("%s (diff payload truncated)", ellipsis)
		lines = append(lines, renderMutedDiffLine(note, width, ascii))
	}
	return lines
}

func renderMutedDiffLine(note string, width int, ascii bool) string {
	note = truncateSingleLine(note, width)
	if ascii {
		return note
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(diffMutedFg)).Render(note)
}

func buildSideBySideRows(diff *transcript.ToolDiffDisplay, oldLines, newLines []string) ([]sideBySideRow, int) {
	hasNumbers := diff.OldStartLine > 0 || diff.NewStartLine > 0
	oldNo := diff.OldStartLine
	newNo := diff.NewStartLine

	var rows []sideBySideRow
	// Before context
	if len(diff.BeforeContext) > 0 {
		ctxOld := oldNo - len(diff.BeforeContext)
		ctxNew := newNo - len(diff.BeforeContext)
		for i, line := range diff.BeforeContext {
			row := sideBySideRow{
				oldText: line, oldKind: diffEqual, hasOld: true,
				newText: line, newKind: diffEqual, hasNew: true,
			}
			if hasNumbers {
				row.oldNo = ctxOld + i
				row.newNo = ctxNew + i
			}
			rows = append(rows, row)
		}
	}

	ops := computeLineDiff(oldLines, newLines)
	for i := 0; i < len(ops); {
		if ops[i].kind == diffEqual {
			row := sideBySideRow{
				oldText: ops[i].text, oldKind: diffEqual, hasOld: true,
				newText: ops[i].text, newKind: diffEqual, hasNew: true,
			}
			if hasNumbers {
				row.oldNo = oldNo
				row.newNo = newNo
				oldNo++
				newNo++
			}
			rows = append(rows, row)
			i++
			continue
		}
		var dels, ins []string
		for i < len(ops) && ops[i].kind == diffDelete {
			dels = append(dels, ops[i].text)
			i++
		}
		for i < len(ops) && ops[i].kind == diffInsert {
			ins = append(ins, ops[i].text)
			i++
		}
		n := max(len(dels), len(ins))
		for k := 0; k < n; k++ {
			var row sideBySideRow
			if k < len(dels) {
				row.hasOld = true
				row.oldText = dels[k]
				row.oldKind = diffDelete
				if hasNumbers {
					row.oldNo = oldNo
					oldNo++
				}
			}
			if k < len(ins) {
				row.hasNew = true
				row.newText = ins[k]
				row.newKind = diffInsert
				if hasNumbers {
					row.newNo = newNo
					newNo++
				}
			}
			rows = append(rows, row)
		}
	}

	// After context
	for _, line := range diff.AfterContext {
		row := sideBySideRow{
			oldText: line, oldKind: diffEqual, hasOld: true,
			newText: line, newKind: diffEqual, hasNew: true,
		}
		if hasNumbers {
			row.oldNo = oldNo
			row.newNo = newNo
			oldNo++
			newNo++
		}
		rows = append(rows, row)
	}

	maxNo := 0
	if hasNumbers {
		maxNo = max(oldNo, newNo)
	}
	return rows, maxNo
}

func renderSideBySideDiff(diff *transcript.ToolDiffDisplay, oldLines, newLines []string, width int, ascii bool) []string {
	rows, maxNo := buildSideBySideRows(diff, oldLines, newLines)
	if len(rows) == 0 {
		return nil
	}
	const divW = 3
	leftW := (width - divW) / 2
	rightW := width - divW - leftW
	numW := 0
	if maxNo > 0 {
		numW = max(2, digitWidth(maxNo))
	}

	divider := " │ "
	if ascii {
		divider = " | "
	} else {
		divider = " " + lipgloss.NewStyle().Foreground(lipgloss.Color(diffDividerFg)).Render("│") + " "
	}

	out := make([]string, 0, len(rows))
	for _, row := range rows {
		pairedChange := row.hasOld && row.hasNew && row.oldKind == diffDelete && row.newKind == diffInsert
		var oldPre, oldMid, oldSuf, newPre, newMid, newSuf string
		if pairedChange {
			oldPre, oldMid, oldSuf, newPre, newMid, newSuf = intralineSpans(sanitizeCodeLine(row.oldText), sanitizeCodeLine(row.newText))
		}
		leftCell := renderDiffPaneCell(row.hasOld, row.oldNo, row.oldKind, row.oldText, pairedChange, oldPre, oldMid, oldSuf, numW, leftW, ascii)
		rightCell := renderDiffPaneCell(row.hasNew, row.newNo, row.newKind, row.newText, pairedChange, newPre, newMid, newSuf, numW, rightW, ascii)
		out = append(out, leftCell+divider+rightCell)
	}
	return out
}

func renderDiffPaneCell(has bool, lineNo int, kind diffOpKind, rawText string, hasIntra bool, pre, mid, suf string, numW, cellW int, ascii bool) string {
	if cellW <= 0 {
		return ""
	}
	if !has {
		return strings.Repeat(" ", cellW)
	}
	sign := " "
	switch kind {
	case diffDelete:
		sign = "-"
	case diffInsert:
		sign = "+"
	}

	prefixPlain := sign + " "
	if numW > 0 {
		if lineNo > 0 {
			prefixPlain = fmt.Sprintf("%*d %s ", numW, lineNo, sign)
		} else {
			prefixPlain = fmt.Sprintf("%*s %s ", numW, "", sign)
		}
	}
	prefixW := ansi.StringWidth(prefixPlain)
	if prefixW >= cellW {
		return ansi.Truncate(prefixPlain, cellW, "")
	}
	codeW := cellW - prefixW
	clean := sanitizeCodeLine(rawText)

	if ascii {
		code := padOrTruncatePlain(clean, codeW, true)
		return prefixPlain + code
	}

	var bgColor, emphBg, fgColor string
	switch kind {
	case diffDelete:
		bgColor, emphBg, fgColor = diffDeleteBg, diffDeleteEmphBg, diffDeleteFg
	case diffInsert:
		bgColor, emphBg, fgColor = diffInsertBg, diffInsertEmphBg, diffInsertFg
	}

	// Render prefix
	var prefixRendered string
	if numW > 0 {
		numStr := fmt.Sprintf("%*s", numW, "")
		if lineNo > 0 {
			numStr = fmt.Sprintf("%*d", numW, lineNo)
		}
		numStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffLineNoFg))
		signStyle := lipgloss.NewStyle()
		if bgColor != "" {
			numStyle = numStyle.Background(lipgloss.Color(bgColor))
			signStyle = signStyle.Background(lipgloss.Color(bgColor)).Foreground(lipgloss.Color(fgColor))
		}
		prefixRendered = numStyle.Render(numStr+" ") + signStyle.Render(sign+" ")
	} else {
		signStyle := lipgloss.NewStyle()
		if bgColor != "" {
			signStyle = signStyle.Background(lipgloss.Color(bgColor)).Foreground(lipgloss.Color(fgColor))
		}
		prefixRendered = signStyle.Render(sign + " ")
	}

	if bgColor == "" {
		return prefixRendered + padOrTruncatePlain(clean, codeW, false)
	}

	baseStyle := lipgloss.NewStyle().Background(lipgloss.Color(bgColor)).Foreground(lipgloss.Color(fgColor))
	if !hasIntra || mid == "" {
		return prefixRendered + baseStyle.Render(padOrTruncatePlain(clean, codeW, false))
	}
	emphStyle := lipgloss.NewStyle().Background(lipgloss.Color(emphBg)).Foreground(lipgloss.Color(fgColor)).Bold(true)
	return prefixRendered + renderIntralineCode(pre, mid, suf, codeW, baseStyle, emphStyle)
}

func renderIntralineCode(pre, mid, suf string, maxW int, baseStyle, emphStyle lipgloss.Style) string {
	rem := maxW
	truncated := false
	var b strings.Builder

	writeSeg := func(seg string, style lipgloss.Style) {
		if truncated || rem <= 0 || seg == "" {
			return
		}
		w := ansi.StringWidth(seg)
		if w > rem {
			seg = ansi.Truncate(seg, rem, "")
			w = ansi.StringWidth(seg)
			truncated = true
		}
		if seg != "" {
			b.WriteString(style.Render(seg))
			rem -= w
		}
	}

	writeSeg(pre, baseStyle)
	writeSeg(mid, emphStyle)
	writeSeg(suf, baseStyle)
	if rem > 0 {
		b.WriteString(baseStyle.Render(strings.Repeat(" ", rem)))
	}
	return b.String()
}

func padOrTruncatePlain(s string, w int, ascii bool) string {
	if w <= 0 {
		return ""
	}
	cur := ansi.StringWidth(s)
	if cur > w {
		tail := "…"
		if ascii {
			tail = "..."
		}
		if w <= ansi.StringWidth(tail) {
			s = ansi.Truncate(s, w, "")
		} else {
			s = ansi.Truncate(s, w, tail)
		}
		cur = ansi.StringWidth(s)
	}
	if cur < w {
		return s + strings.Repeat(" ", w-cur)
	}
	return s
}

func renderSingleSidedDiff(diff *transcript.ToolDiffDisplay, oldLines, newLines []string, width int, ascii bool) []string {
	isDelete := diff.Operation == "delete"
	bodyLines := newLines
	startNo := diff.NewStartLine
	kind := diffInsert
	if isDelete {
		bodyLines = oldLines
		startNo = diff.OldStartLine
		kind = diffDelete
	}

	hasNumbers := startNo > 0
	maxNo := 0
	if hasNumbers {
		maxNo = startNo + len(bodyLines)
	}
	numW := 0
	if maxNo > 0 {
		numW = max(2, digitWidth(maxNo))
	}

	var out []string
	if len(diff.BeforeContext) > 0 {
		ctxStart := startNo - len(diff.BeforeContext)
		for i, line := range diff.BeforeContext {
			no := 0
			if hasNumbers {
				no = ctxStart + i
			}
			out = append(out, renderDiffPaneCell(true, no, diffEqual, line, false, "", "", "", numW, width, ascii))
		}
	}
	for i, line := range bodyLines {
		no := 0
		if hasNumbers {
			no = startNo + i
		}
		out = append(out, renderDiffPaneCell(true, no, kind, line, false, "", "", "", numW, width, ascii))
	}
	return out
}

func renderUnifiedDiff(diff *transcript.ToolDiffDisplay, oldLines, newLines []string, width int, ascii bool) []string {
	hasNumbers := diff.OldStartLine > 0 || diff.NewStartLine > 0
	oldNo := diff.OldStartLine
	newNo := diff.NewStartLine

	ops := computeLineDiff(oldLines, newLines)
	maxNo := 0
	if hasNumbers {
		maxNo = max(diff.OldStartLine+len(oldLines)+len(diff.AfterContext), diff.NewStartLine+len(newLines)+len(diff.AfterContext))
	}
	numW := 0
	if maxNo > 0 {
		numW = max(2, digitWidth(maxNo))
	}

	var out []string
	if len(diff.BeforeContext) > 0 {
		ctxOld := oldNo - len(diff.BeforeContext)
		ctxNew := newNo - len(diff.BeforeContext)
		for i, line := range diff.BeforeContext {
			oNo, nNo := 0, 0
			if hasNumbers {
				oNo, nNo = ctxOld+i, ctxNew+i
			}
			out = append(out, renderUnifiedDiffLine(oNo, nNo, diffEqual, line, false, "", "", "", numW, width, ascii))
		}
	}

	for i := 0; i < len(ops); {
		if ops[i].kind == diffEqual {
			oNo, nNo := 0, 0
			if hasNumbers {
				oNo, nNo = oldNo, newNo
				oldNo++
				newNo++
			}
			out = append(out, renderUnifiedDiffLine(oNo, nNo, diffEqual, ops[i].text, false, "", "", "", numW, width, ascii))
			i++
			continue
		}
		var dels, ins []string
		for i < len(ops) && ops[i].kind == diffDelete {
			dels = append(dels, ops[i].text)
			i++
		}
		for i < len(ops) && ops[i].kind == diffInsert {
			ins = append(ins, ops[i].text)
			i++
		}
		pairCount := min(len(dels), len(ins))
		for k, d := range dels {
			oNo := 0
			if hasNumbers {
				oNo = oldNo
				oldNo++
			}
			if k < pairCount {
				pre, mid, suf, _, _, _ := intralineSpans(sanitizeCodeLine(d), sanitizeCodeLine(ins[k]))
				out = append(out, renderUnifiedDiffLine(oNo, 0, diffDelete, d, true, pre, mid, suf, numW, width, ascii))
			} else {
				out = append(out, renderUnifiedDiffLine(oNo, 0, diffDelete, d, false, "", "", "", numW, width, ascii))
			}
		}
		for k, insLine := range ins {
			nNo := 0
			if hasNumbers {
				nNo = newNo
				newNo++
			}
			if k < pairCount {
				_, _, _, pre, mid, suf := intralineSpans(sanitizeCodeLine(dels[k]), sanitizeCodeLine(insLine))
				out = append(out, renderUnifiedDiffLine(0, nNo, diffInsert, insLine, true, pre, mid, suf, numW, width, ascii))
			} else {
				out = append(out, renderUnifiedDiffLine(0, nNo, diffInsert, insLine, false, "", "", "", numW, width, ascii))
			}
		}
	}

	for _, line := range diff.AfterContext {
		oNo, nNo := 0, 0
		if hasNumbers {
			oNo, nNo = oldNo, newNo
			oldNo++
			newNo++
		}
		out = append(out, renderUnifiedDiffLine(oNo, nNo, diffEqual, line, false, "", "", "", numW, width, ascii))
	}
	return out
}

func renderUnifiedDiffLine(oldNo, newNo int, kind diffOpKind, rawText string, hasIntra bool, pre, mid, suf string, numW, width int, ascii bool) string {
	if width <= 0 {
		return ""
	}
	sign := " "
	switch kind {
	case diffDelete:
		sign = "-"
	case diffInsert:
		sign = "+"
	}

	var prefixPlain string
	if numW > 0 {
		oldStr := strings.Repeat(" ", numW)
		if oldNo > 0 {
			oldStr = fmt.Sprintf("%*d", numW, oldNo)
		}
		newStr := strings.Repeat(" ", numW)
		if newNo > 0 {
			newStr = fmt.Sprintf("%*d", numW, newNo)
		}
		prefixPlain = oldStr + " " + newStr + " " + sign + " "
	} else {
		prefixPlain = sign + " "
	}
	prefixW := ansi.StringWidth(prefixPlain)
	if prefixW >= width {
		return ansi.Truncate(prefixPlain, width, "")
	}
	codeW := width - prefixW
	clean := sanitizeCodeLine(rawText)

	if ascii {
		return prefixPlain + truncateSingleLine(clean, codeW)
	}

	var bgColor, emphBg, fgColor string
	switch kind {
	case diffDelete:
		bgColor, emphBg, fgColor = diffDeleteBg, diffDeleteEmphBg, diffDeleteFg
	case diffInsert:
		bgColor, emphBg, fgColor = diffInsertBg, diffInsertEmphBg, diffInsertFg
	}

	var prefixRendered string
	if numW > 0 {
		oldStr := strings.Repeat(" ", numW)
		if oldNo > 0 {
			oldStr = fmt.Sprintf("%*d", numW, oldNo)
		}
		newStr := strings.Repeat(" ", numW)
		if newNo > 0 {
			newStr = fmt.Sprintf("%*d", numW, newNo)
		}
		numStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffLineNoFg))
		signStyle := lipgloss.NewStyle()
		if bgColor != "" {
			numStyle = numStyle.Background(lipgloss.Color(bgColor))
			signStyle = signStyle.Background(lipgloss.Color(bgColor)).Foreground(lipgloss.Color(fgColor))
		}
		prefixRendered = numStyle.Render(oldStr+" "+newStr+" ") + signStyle.Render(sign+" ")
	} else {
		signStyle := lipgloss.NewStyle()
		if bgColor != "" {
			signStyle = signStyle.Background(lipgloss.Color(bgColor)).Foreground(lipgloss.Color(fgColor))
		}
		prefixRendered = signStyle.Render(sign + " ")
	}

	if bgColor == "" {
		return prefixRendered + padOrTruncatePlain(clean, codeW, false)
	}
	baseStyle := lipgloss.NewStyle().Background(lipgloss.Color(bgColor)).Foreground(lipgloss.Color(fgColor))
	if !hasIntra || mid == "" {
		return prefixRendered + baseStyle.Render(padOrTruncatePlain(clean, codeW, false))
	}
	emphStyle := lipgloss.NewStyle().Background(lipgloss.Color(emphBg)).Foreground(lipgloss.Color(fgColor)).Bold(true)
	return prefixRendered + renderIntralineCode(pre, mid, suf, codeW, baseStyle, emphStyle)
}
