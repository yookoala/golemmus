package component

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

type InputSubmitMsg struct {
	Value string
}

type EnterKeyMode string

const (
	EnterKeyModeSubmit  EnterKeyMode = "submit"
	EnterKeyModeNewline EnterKeyMode = "newline"
)

type InputBoxCompModel struct {
	TextArea     textarea.Model
	Width        int
	Height       int
	Focused      bool
	Placeholder  string
	EnterKeyMode EnterKeyMode
	Model        string
	Provider     string
	Commands     []agent.CommandInfo

	paletteIndex       int
	paletteDismissedAt string
	paletteRows        int

	undoStack       []inputSnapshot
	redoStack       []inputSnapshot
	lastEditWasChar bool
}

const maxUndoStackSize = 100

type inputSnapshot struct {
	text       string
	cursorLine int
	cursorCol  int
}

const (
	inputBackground    = "#262626"
	inputForeground    = "#E2E8F0"
	inputAccentFocused = "#5EEAD4"
	inputAccentBlurred = "#64748B"
	inputPlaceholder   = "#6B7280"
)

func NewInputBoxModel(initialText ...string) InputBoxCompModel {
	textArea := textarea.New()
	lineStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Background(lipgloss.Color(inputBackground))
	textArea.FocusedStyle.CursorLine = lineStyle
	textArea.BlurredStyle.CursorLine = lineStyle
	textArea.FocusedStyle.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground))
	textArea.BlurredStyle.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground))
	textArea.Cursor.Style = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Background(lipgloss.Color(inputBackground))
	textArea.Placeholder = ""
	textArea.Prompt = ""
	textArea.ShowLineNumbers = false
	textArea.KeyMap.LinePrevious = key.NewBinding(key.WithKeys("up"), key.WithHelp("up", "previous line"))
	textArea.KeyMap.WordForward = key.NewBinding(key.WithKeys("alt+right", "alt+f", "ctrl+right"), key.WithHelp("alt+right", "word forward"))
	textArea.KeyMap.WordBackward = key.NewBinding(key.WithKeys("alt+left", "alt+b", "ctrl+left"), key.WithHelp("alt+left", "word backward"))
	textArea.KeyMap.DeleteWordBackward = key.NewBinding(key.WithKeys("alt+backspace", "ctrl+w", "ctrl+backspace"), key.WithHelp("alt+backspace", "delete word backward"))
	textArea.KeyMap.DeleteWordForward = key.NewBinding(key.WithKeys("alt+delete", "alt+d", "ctrl+delete"), key.WithHelp("alt+delete", "delete word forward"))
	textArea.Focus()

	if len(initialText) > 0 && initialText[0] != "" {
		textArea.SetValue(initialText[0])
		textArea.CursorEnd()
	}

	model := InputBoxCompModel{TextArea: textArea, Focused: true, Placeholder: "Type a prompt or command"}
	model.SetEnterKeyMode(EnterKeyModeSubmit)
	return model
}

func (m InputBoxCompModel) Init() tea.Cmd {
	return m.TextArea.Focus()
}

func (m InputBoxCompModel) Update(msg tea.Msg) (InputBoxCompModel, tea.Cmd) {
	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		switch keyMsg.String() {
		case "ctrl+z", "ctrl+_":
			m.Undo()
			return m, nil
		case "ctrl+y", "alt+z":
			m.Redo()
			return m, nil
		}

		matches := m.paletteMatches()
		if m.paletteOpen() {
			switch keyMsg.String() {
			case "up":
				index := m.paletteHighlight(matches)
				m.paletteIndex = (index + len(matches) - 1) % len(matches)
				return m, nil
			case "down":
				index := m.paletteHighlight(matches)
				m.paletteIndex = (index + 1) % len(matches)
				return m, nil
			case "esc":
				m.paletteDismissedAt = m.Value()
				return m, nil
			}
			if shouldSubmit(keyMsg, m.EnterKeyMode) {
				command := "/" + string(matches[m.paletteHighlight(matches)].Name)
				return m, func() tea.Msg { return InputSubmitMsg{Value: command} }
			}
		} else if shouldSubmit(keyMsg, m.EnterKeyMode) {
			return m, func() tea.Msg { return InputSubmitMsg{Value: m.Value()} }
		}

		if key.Matches(keyMsg, m.TextArea.KeyMap.WordBackward) {
			if m.handleMultilineWordBackward() {
				m.lastEditWasChar = false
				return m, nil
			}
		}
		if key.Matches(keyMsg, m.TextArea.KeyMap.WordForward) {
			if m.handleMultilineWordForward() {
				m.lastEditWasChar = false
				return m, nil
			}
		}

		before := m.snapshot()
		singleChar := isSingleCharInsert(keyMsg)
		var cmd tea.Cmd
		m.TextArea, cmd = m.TextArea.Update(msg)
		if m.Value() != before.text {
			if singleChar {
				if !m.lastEditWasChar {
					m.pushUndo(before)
				}
				m.lastEditWasChar = true
			} else {
				m.pushUndo(before)
				m.lastEditWasChar = false
			}
		} else {
			m.lastEditWasChar = false
		}
		if m.paletteDismissedAt != m.Value() {
			m.paletteDismissedAt = ""
		}
		return m, cmd
	}

	var cmd tea.Cmd
	m.TextArea, cmd = m.TextArea.Update(msg)
	if m.paletteDismissedAt != m.Value() {
		m.paletteDismissedAt = ""
	}
	return m, cmd
}

func isSingleCharInsert(keyMsg tea.KeyMsg) bool {
	return keyMsg.Type == tea.KeyRunes && !keyMsg.Alt && !keyMsg.Paste && len(keyMsg.Runes) == 1 && !unicode.IsSpace(keyMsg.Runes[0])
}

func (m *InputBoxCompModel) handleMultilineWordBackward() bool {
	line, col := m.CursorPos()
	if col != 0 || line <= 0 {
		return false
	}
	lines := strings.Split(m.Value(), "\n")
	if line-1 >= len(lines) {
		return false
	}
	prevRunes := []rune(lines[line-1])
	idx := len(prevRunes) - 1
	for idx >= 0 && unicode.IsSpace(prevRunes[idx]) {
		idx--
	}
	for idx >= 0 && !unicode.IsSpace(prevRunes[idx]) {
		idx--
	}
	targetCol := idx + 1
	if targetCol < 0 {
		targetCol = 0
	}
	m.SetCursorPos(line-1, targetCol)
	return true
}

func (m *InputBoxCompModel) handleMultilineWordForward() bool {
	line, col := m.CursorPos()
	lines := strings.Split(m.Value(), "\n")
	if line < 0 || line >= len(lines)-1 {
		return false
	}
	curRunes := []rune(lines[line])
	if col < len(curRunes) {
		return false
	}
	nextRunes := []rune(lines[line+1])
	idx := 0
	for idx < len(nextRunes) && unicode.IsSpace(nextRunes[idx]) {
		idx++
	}
	targetCol := 0
	if idx < len(nextRunes) {
		targetCol = idx
	}
	m.SetCursorPos(line+1, targetCol)
	return true
}

func shouldSubmit(keyMsg tea.KeyMsg, mode EnterKeyMode) bool {
	if mode == EnterKeyModeNewline {
		return keyMsg.Type == tea.KeyCtrlS || keyMsg.String() == "ctrl+s"
	}
	return keyMsg.String() == "enter"
}

func (m *InputBoxCompModel) SetEnterKeyMode(mode EnterKeyMode) {
	m.EnterKeyMode = mode
	if mode == EnterKeyModeNewline {
		m.TextArea.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("enter", "shift+enter", "ctrl+j", "alt+enter"))
		return
	}
	m.TextArea.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "ctrl+j", "alt+enter"))
}

func (m *InputBoxCompModel) SetValue(text string) {
	m.TextArea.SetValue(text)
	m.TextArea.CursorEnd()
}

// CursorPos returns the current logical (line, col) cursor coordinates in runes.
func (m InputBoxCompModel) CursorPos() (line, col int) {
	line = m.TextArea.Line()
	lineInfo := m.TextArea.LineInfo()
	col = lineInfo.StartColumn + lineInfo.ColumnOffset
	return line, col
}

// SetCursorPos moves the cursor to the clamped logical (line, col) coordinates.
func (m *InputBoxCompModel) SetCursorPos(line, col int) {
	lines := strings.Split(m.TextArea.Value(), "\n")
	if len(lines) == 0 {
		m.TextArea.SetCursor(0)
		return
	}
	if line < 0 {
		line = 0
	}
	if line >= len(lines) {
		line = len(lines) - 1
	}
	maxCol := len([]rune(lines[line]))
	if col < 0 {
		col = 0
	}
	if col > maxCol {
		col = maxCol
	}
	guardLimit := len(lines)*4 + 16
	for guard := 0; m.TextArea.Line() > line && guard < guardLimit; guard++ {
		m.TextArea.CursorStart()
		m.TextArea.CursorUp()
	}
	for guard := 0; m.TextArea.Line() < line && guard < guardLimit; guard++ {
		m.TextArea.CursorEnd()
		m.TextArea.CursorDown()
	}
	m.TextArea.SetCursor(col)
}

func (m InputBoxCompModel) snapshot() inputSnapshot {
	line, col := m.CursorPos()
	return inputSnapshot{
		text:       m.Value(),
		cursorLine: line,
		cursorCol:  col,
	}
}

func (m *InputBoxCompModel) pushUndo(snap inputSnapshot) {
	if n := len(m.undoStack); n > 0 && m.undoStack[n-1] == snap {
		m.redoStack = nil
		return
	}
	m.undoStack = append(m.undoStack, snap)
	if len(m.undoStack) > maxUndoStackSize {
		m.undoStack = m.undoStack[len(m.undoStack)-maxUndoStackSize:]
	}
	m.redoStack = nil
}

// PushUndoSnapshot records the current input text and cursor onto the undo stack.
func (m *InputBoxCompModel) PushUndoSnapshot() {
	m.pushUndo(m.snapshot())
	m.lastEditWasChar = false
}

// ClearWithUndo clears the input box while recording the previous state so Undo recovers it.
func (m *InputBoxCompModel) ClearWithUndo() {
	if m.Value() == "" {
		return
	}
	m.PushUndoSnapshot()
	m.TextArea.SetValue("")
	m.TextArea.SetCursor(0)
	m.paletteDismissedAt = ""
}

// ReplaceValueWithUndo replaces the input box contents while recording the previous state for Undo.
func (m *InputBoxCompModel) ReplaceValueWithUndo(text string) {
	if m.Value() == text {
		return
	}
	m.PushUndoSnapshot()
	m.TextArea.SetValue(text)
	m.TextArea.CursorEnd()
	m.paletteDismissedAt = ""
}

// Undo restores the previous input snapshot and cursor position.
func (m *InputBoxCompModel) Undo() bool {
	if len(m.undoStack) == 0 {
		return false
	}
	cur := m.snapshot()
	m.redoStack = append(m.redoStack, cur)
	if len(m.redoStack) > maxUndoStackSize {
		m.redoStack = m.redoStack[len(m.redoStack)-maxUndoStackSize:]
	}
	prev := m.undoStack[len(m.undoStack)-1]
	m.undoStack = m.undoStack[:len(m.undoStack)-1]
	m.TextArea.SetValue(prev.text)
	m.SetCursorPos(prev.cursorLine, prev.cursorCol)
	m.lastEditWasChar = false
	m.paletteDismissedAt = ""
	return true
}

// Redo re-applies the most recently undone input snapshot and cursor position.
func (m *InputBoxCompModel) Redo() bool {
	if len(m.redoStack) == 0 {
		return false
	}
	cur := m.snapshot()
	m.undoStack = append(m.undoStack, cur)
	if len(m.undoStack) > maxUndoStackSize {
		m.undoStack = m.undoStack[len(m.undoStack)-maxUndoStackSize:]
	}
	next := m.redoStack[len(m.redoStack)-1]
	m.redoStack = m.redoStack[:len(m.redoStack)-1]
	m.TextArea.SetValue(next.text)
	m.SetCursorPos(next.cursorLine, next.cursorCol)
	m.lastEditWasChar = false
	m.paletteDismissedAt = ""
	return true
}

// ResetUndoHistory clears both undo and redo stacks (e.g. when switching sessions).
func (m *InputBoxCompModel) ResetUndoHistory() {
	m.undoStack = nil
	m.redoStack = nil
	m.lastEditWasChar = false
}

// ResetPaletteDismiss clears the esc-dismissal pin so the palette reopens on the current draft.
func (m *InputBoxCompModel) ResetPaletteDismiss() { m.paletteDismissedAt = "" }

func (m *InputBoxCompModel) SetCommands(commands []agent.CommandInfo) {
	m.Commands = append([]agent.CommandInfo(nil), commands...)
}

func (m InputBoxCompModel) paletteFilter() string {
	draft := m.Value()
	if !strings.HasPrefix(draft, "/") {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(draft, "/"))
}

func (m InputBoxCompModel) paletteMatches() []agent.CommandInfo {
	draft := m.Value()
	if !strings.HasPrefix(draft, "/") || strings.ContainsAny(draft, " \t\r\n") {
		return nil
	}
	filter := m.paletteFilter()
	matches := make([]agent.CommandInfo, 0, len(m.Commands))
	for _, command := range m.Commands {
		if strings.HasPrefix(strings.ToLower(string(command.Name)), filter) {
			matches = append(matches, command)
		}
	}
	return matches
}

func (m InputBoxCompModel) paletteOpen() bool {
	return m.paletteDismissedAt != m.Value() && len(m.paletteMatches()) > 0
}

func (m InputBoxCompModel) PaletteMatchCount() int {
	if !m.paletteOpen() {
		return 0
	}
	return len(m.paletteMatches())
}

func (m *InputBoxCompModel) SetPaletteRows(rows int) {
	m.paletteRows = max(0, rows)
}

func (m InputBoxCompModel) PaletteRows() int {
	if !m.paletteOpen() {
		return 0
	}
	return min(m.paletteRows, len(m.paletteMatches()))
}

func (m InputBoxCompModel) paletteHighlight(matches []agent.CommandInfo) int {
	return min(m.paletteIndex, len(matches)-1)
}

func (m *InputBoxCompModel) Focus() tea.Cmd {
	m.Focused = true
	return m.TextArea.Focus()
}

func (m *InputBoxCompModel) Blur() {
	m.Focused = false
	m.TextArea.Blur()
}

func (m InputBoxCompModel) Value() string {
	return m.TextArea.Value()
}

// VisualLineCount returns the number of soft-wrapped visual lines required to
// display the current draft inside an input box of outerWidth columns.
func (m InputBoxCompModel) VisualLineCount(outerWidth int) int {
	if outerWidth <= 0 {
		outerWidth, _ = m.dimensions()
	}
	contentWidth, _, _ := inputHorizontalLayout(outerWidth)
	total := 0
	for _, line := range strings.Split(m.Value(), "\n") {
		total += wrappedInputLineCount(line, contentWidth)
	}
	return max(1, total)
}

func wrappedInputLineCount(line string, width int) int {
	if width <= 0 {
		return 1
	}
	rows := 1
	rowWidth := 0
	rowHasContent := false
	wordWidth := 0
	lastCharWidth := 0
	spaces := 0
	for _, r := range line {
		if unicode.IsSpace(r) {
			spaces++
		} else {
			rWidth := ansi.StringWidth(string(r))
			wordWidth += rWidth
			lastCharWidth = rWidth
		}
		if spaces > 0 {
			if rowWidth+wordWidth+spaces > width {
				rows++
				rowWidth = wordWidth + spaces
			} else {
				rowWidth += wordWidth + spaces
			}
			rowHasContent = true
			spaces = 0
			wordWidth = 0
			lastCharWidth = 0
		} else if wordWidth+lastCharWidth > width {
			if rowHasContent {
				rows++
			}
			rowWidth = wordWidth
			rowHasContent = true
			wordWidth = 0
			lastCharWidth = 0
		}
	}
	if rowWidth+wordWidth+spaces >= width {
		rows++
	}
	return rows
}

func (m InputBoxCompModel) CursorAtInputStart() bool {
	if m.TextArea.Line() != 0 {
		return false
	}
	lineInfo := m.TextArea.LineInfo()
	return lineInfo.StartColumn+lineInfo.ColumnOffset == 0
}

func (m InputBoxCompModel) CursorAtInputEnd() bool {
	line := m.TextArea.Line()
	lines := strings.Split(m.Value(), "\n")
	if line != len(lines)-1 {
		return false
	}
	lineInfo := m.TextArea.LineInfo()
	return lineInfo.StartColumn+lineInfo.ColumnOffset == len([]rune(lines[line]))
}

func (m *InputBoxCompModel) CursorToLineStart() {
	m.TextArea.CursorStart()
}

func (m *InputBoxCompModel) CursorToLineEnd() {
	m.TextArea.CursorEnd()
}

func (m *InputBoxCompModel) CursorToInputStart() {
	for m.TextArea.Line() > 0 {
		m.TextArea.CursorUp()
	}
	m.TextArea.CursorStart()
}

func (m *InputBoxCompModel) SetSize(width, height int) {
	if width > 0 {
		m.Width = width
	}
	if height > 0 {
		m.Height = height
	}
	outerWidth, outerHeight := m.dimensions()
	surfaceHeight := outerHeight - m.PaletteRows()
	contentWidth, _, _ := inputHorizontalLayout(outerWidth)
	viewportHeight := inputViewportHeight(surfaceHeight)
	previousWidth := m.TextArea.Width()
	previousHeight := m.TextArea.Height()
	m.TextArea.SetWidth(contentWidth)
	m.TextArea.SetHeight(viewportHeight)
	if previousWidth != contentWidth || previousHeight != viewportHeight {
		// bubbles/textarea does not clamp its internal viewport YOffset when
		// height grows or wrapping changes, which can leave earlier lines
		// scrolled above the viewport with blank rows below. Reset via
		// SetValue and restore the exact logical cursor position.
		value := m.TextArea.Value()
		if value != "" {
			line := m.TextArea.Line()
			lineInfo := m.TextArea.LineInfo()
			col := lineInfo.StartColumn + lineInfo.ColumnOffset
			m.TextArea.SetValue(value)
			for m.TextArea.Line() > line {
				m.TextArea.CursorStart()
				m.TextArea.CursorUp()
			}
			m.TextArea.SetCursor(col)
		}
	}
	// Seed the viewport content before resizing it so cursor repositioning can
	// scroll to an existing multiline draft on the first allocated render.
	m.TextArea.View()
	m.TextArea, _ = m.TextArea.Update(tea.WindowSizeMsg{Width: contentWidth, Height: viewportHeight})
}

func (m InputBoxCompModel) View() string {
	width, height := m.dimensions()
	visible := m.PaletteRows()
	surfaceHeight := height - visible
	contentWidth, accentWidth, padding := inputHorizontalLayout(width)
	accentColor := inputAccentBlurred
	if m.Focused {
		accentColor = inputAccentFocused
	}
	viewportHeight := inputViewportHeight(surfaceHeight)
	textArea := m.TextArea
	textArea.SetWidth(contentWidth)
	textArea.SetHeight(viewportHeight)
	textView := textArea.View()
	textRows := strings.Split(textView, "\n")
	if len(textRows) > viewportHeight {
		textRows = textRows[:viewportHeight]
	}
	for len(textRows) < viewportHeight {
		textRows = append(textRows, "")
	}
	if m.Placeholder != "" && m.TextArea.Value() == "" {
		textRows[0] = placeholderCaretCell(m.TextArea.Cursor.Blink) + placeholderStyle.Render(m.Placeholder)
	}

	rows := make([]string, 0, height)
	if surfaceHeight >= 3 {
		rows = append(rows, inputTopHalfRow(width, accentWidth, accentColor))
	}
	for _, line := range textRows {
		rows = append(rows, inputSurfaceRow(width, accentWidth, padding, contentWidth, line, accentColor))
	}
	if surfaceHeight >= 2 {
		rows = append(rows, inputHalfRow(width, accentWidth, accentColor))
	}
	if visible > 0 {
		matches := m.paletteMatches()
		// Palette rows are a selection list directly below the input box, so they carry no focus accent edge.
		start := min(max(0, m.paletteHighlight(matches)-(visible-1)), len(matches)-visible)
		maxNameWidth := 0
		for _, match := range matches {
			maxNameWidth = max(maxNameWidth, ansi.StringWidth(string(match.Name)))
		}
		nameColumnWidth := min(maxNameWidth+3, 24)
		for row := 0; row < visible; row++ {
			match := matches[start+row]
			highlighted := start+row == m.paletteHighlight(matches)
			name := "/" + string(match.Name)
			gap := strings.Repeat(" ", max(1, nameColumnWidth-ansi.StringWidth(name)))
			if highlighted {
				blockStyle := lipgloss.NewStyle().Background(lipgloss.Color(inputForeground))
				nameStyle := lipgloss.NewStyle().
					Foreground(lipgloss.Color(inputBackground)).
					Background(lipgloss.Color(inputForeground)).
					Bold(true)
				descriptionStyle := lipgloss.NewStyle().
					Foreground(lipgloss.Color(inputPlaceholder)).
					Background(lipgloss.Color(inputForeground))
				descriptionWidth := max(0, contentWidth-ansi.StringWidth(name)-ansi.StringWidth(gap))
				description := ansi.Truncate(match.Description, descriptionWidth, "")
				trailingPad := max(0, contentWidth-ansi.StringWidth(name)-ansi.StringWidth(gap)-ansi.StringWidth(description))
				content := nameStyle.Render(name) + blockStyle.Render(gap) + descriptionStyle.Render(description) + blockStyle.Render(strings.Repeat(" ", trailingPad))
				rows = append(rows, inputSurfaceRowFilled(width, accentWidth, padding, contentWidth, content, inputBackground))
				continue
			}
			nameStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Bold(highlighted).Reverse(highlighted)
			gapStyle := lipgloss.NewStyle().Reverse(highlighted)
			descriptionStyle := placeholderStyle.Reverse(highlighted)
			content := nameStyle.Render(name) + gapStyle.Render(gap) + descriptionStyle.Render(match.Description)
			rows = append(rows, inputSurfaceRow(width, accentWidth, padding, contentWidth, content, inputBackground))
		}
	}
	return strings.Join(rows, "\n")
}

func (m InputBoxCompModel) dimensions() (int, int) {
	width := m.Width
	if width <= 0 {
		width = max(1, m.TextArea.Width()+5)
	}
	height := m.Height
	if height <= 0 {
		height = max(3, m.TextArea.Height()+2)
	}
	if visible := m.PaletteRows(); visible > 0 {
		height = max(height, 3+visible)
	}
	return width, height
}

func inputHorizontalLayout(width int) (contentWidth, accentWidth, padding int) {
	accentWidth = 0
	if width >= 2 {
		accentWidth = 1
	}
	padding = 0
	if width >= 6 {
		padding = 2
	}
	contentWidth = max(1, width-accentWidth-2*padding)
	return contentWidth, accentWidth, padding
}

func inputViewportHeight(height int) int {
	if height >= 3 {
		return max(1, height-2)
	}
	return 1
}

func inputSurfaceRow(width, accentWidth, padding, contentWidth int, content, accentColor string) string {
	content = ansi.Truncate(content, contentWidth, "")
	contentCells := ansi.StringWidth(content)
	remaining := max(0, contentWidth-contentCells)
	return inputSurfaceRowWithSurface(width, accentWidth, padding, inputSurface(content+strings.Repeat(" ", remaining)), accentColor)
}

func inputSurfaceRowFilled(width, accentWidth, padding, contentWidth int, content, accentColor string) string {
	content = ansi.Truncate(content, contentWidth, "")
	contentCells := ansi.StringWidth(content)
	remaining := max(0, contentWidth-contentCells)
	return inputSurfaceRowWithSurface(width, accentWidth, padding, content+strings.Repeat(" ", remaining), accentColor)
}

func inputSurfaceRowWithSurface(width, accentWidth, padding int, surface, accentColor string) string {
	var row strings.Builder
	if accentWidth > 0 {
		row.WriteString(lipgloss.NewStyle().Background(lipgloss.Color(accentColor)).Render(" "))
	}
	if padding > 0 {
		row.WriteString(inputSurface(strings.Repeat(" ", padding)))
	}
	row.WriteString(surface)
	if padding > 0 {
		row.WriteString(inputSurface(strings.Repeat(" ", padding)))
	}
	return row.String()
}

func inputSurface(text string) string {
	if text == "" {
		return ""
	}
	background := lipgloss.NewStyle().Background(lipgloss.Color(inputBackground)).Render(" ")
	space := strings.IndexByte(background, ' ')
	if space < 0 {
		return text
	}
	prefix, suffix := background[:space], background[space+1:]
	if prefix == "" {
		return text
	}

	var output strings.Builder
	segmentStart := 0
	reverseVideo := false
	for index := 0; index+1 < len(text); index++ {
		if text[index] != '\x1b' || text[index+1] != '[' {
			continue
		}
		end := strings.IndexByte(text[index+2:], 'm')
		if end < 0 {
			break
		}
		end += index + 2
		sequence := text[index : end+1]
		if segmentStart < index {
			writeInputSurfaceSegment(&output, text[segmentStart:index], prefix, suffix, reverseVideo)
		}
		output.WriteString(sequence)
		reverseVideo = reverseVideoAfterSGR(sequence, reverseVideo)
		if !reverseVideo {
			output.WriteString(prefix)
		}
		segmentStart = end + 1
		index = end
	}
	if segmentStart < len(text) {
		writeInputSurfaceSegment(&output, text[segmentStart:], prefix, suffix, reverseVideo)
	}
	output.WriteString(suffix)
	return output.String()
}

func writeInputSurfaceSegment(output *strings.Builder, text, prefix, suffix string, reverseVideo bool) {
	if reverseVideo {
		output.WriteString(text)
		return
	}
	output.WriteString(prefix)
	output.WriteString(text)
	output.WriteString(suffix)
}

func reverseVideoAfterSGR(sequence string, reverseVideo bool) bool {
	parameters := strings.TrimSuffix(strings.TrimPrefix(sequence, "\x1b["), "m")
	if parameters == "" {
		return false
	}
	for _, parameter := range strings.Split(parameters, ";") {
		switch parameter {
		case "0", "27":
			reverseVideo = false
		case "7":
			reverseVideo = true
		}
	}
	return reverseVideo
}

func inputTopHalfRow(width, accentWidth int, accentColor string) string {
	return inputHalfRowGlyph(width, accentWidth, accentColor, "▄")
}

func inputHalfRow(width, accentWidth int, accentColor string) string {
	return inputHalfRowGlyph(width, accentWidth, accentColor, "▀")
}

func inputHalfRowGlyph(width, accentWidth int, accentColor, glyph string) string {
	if lipgloss.ColorProfile() == termenv.Ascii {
		return strings.Repeat(" ", width)
	}
	var row strings.Builder
	if accentWidth > 0 {
		row.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(accentColor)).Render(glyph))
	}
	if remaining := width - accentWidth; remaining > 0 {
		row.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(inputBackground)).Render(strings.Repeat(glyph, remaining)))
	}
	return row.String()
}

func inputFooterText(model, provider string, width int) string {
	if model == "" {
		model = "-"
	}
	if provider == "" {
		provider = "-"
	}
	const separator = " · "
	nameCells := width - ansi.StringWidth(separator)
	if nameCells < 2 {
		return ansi.Truncate(model+separator+provider, width, "…")
	}
	modelWidth := max(1, nameCells*2/3)
	providerWidth := max(1, nameCells-modelWidth)
	return ansi.Truncate(model, modelWidth, "…") + separator + ansi.Truncate(provider, providerWidth, "…")
}

var (
	placeholderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(inputPlaceholder))

	// panelTitle styles the optional output panel title.
	panelTitle = lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
			Bold(true)
)

func placeholderCaretCell(blink bool) string {
	if blink {
		return lipgloss.NewStyle().Render(" ")
	}
	return lipgloss.NewStyle().
		Foreground(lipgloss.Color(inputForeground)).
		Background(lipgloss.Color(inputBackground)).
		Reverse(true).Render(" ")
}
