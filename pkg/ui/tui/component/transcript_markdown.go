package component

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

const transcriptMarkdownBorderColor = "#334155"

func markdownToANSI(text string, wrapWidth int, baseStyle lipgloss.Style) string {
	lines := strings.Split(text, "\n")
	output := make([]string, 0, len(lines))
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
				output = append(output, codeLines...)
				continue
			}
			output = append(output, markdownCodeTopBorder(lang, wrapWidth))
			for _, codeLine := range codeLines {
				output = append(output, markdownCodeRows(codeLine, wrapWidth)...)
			}
			output = append(output, markdownCodeBottomBorder(wrapWidth))
			continue
		}
		if isMarkdownRule(line) {
			character := "─"
			if lipgloss.ColorProfile() == termenv.Ascii {
				character = "-"
			}
			output = append(output, lipgloss.NewStyle().Foreground(lipgloss.Color(transcriptMarkdownBorderColor)).Render(strings.Repeat(character, wrapWidth)))
			continue
		}
		output = append(output, markdownInlineLine(line, baseStyle))
	}
	return strings.Join(output, "\n")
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
