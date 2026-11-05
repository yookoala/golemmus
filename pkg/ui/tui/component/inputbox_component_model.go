package component

import (
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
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
	EnterKeyMode EnterKeyMode
	Model        string
	Provider     string
}

const (
	inputBackground    = "#262626"
	inputForeground    = "#E2E8F0"
	inputAccentFocused = "#5EEAD4"
	inputAccentBlurred = "#64748B"
)

func NewInputBoxModel(initialText ...string) InputBoxCompModel {
	textArea := textarea.New()
	lineStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Background(lipgloss.Color(inputBackground))
	textArea.FocusedStyle.CursorLine = lineStyle
	textArea.BlurredStyle.CursorLine = lineStyle
	textArea.FocusedStyle.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground))
	textArea.BlurredStyle.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground))
	textArea.FocusedStyle.Placeholder = lineStyle
	textArea.BlurredStyle.Placeholder = lineStyle
	textArea.Cursor.Style = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Background(lipgloss.Color(inputBackground))
	textArea.Placeholder = "Type a prompt or command"
	textArea.Prompt = ""
	textArea.ShowLineNumbers = false
	textArea.KeyMap.LinePrevious = key.NewBinding(key.WithKeys("up"), key.WithHelp("up", "previous line"))
	textArea.Focus()

	if len(initialText) > 0 && initialText[0] != "" {
		textArea.SetValue(initialText[0])
		textArea.CursorEnd()
	}

	model := InputBoxCompModel{TextArea: textArea, Focused: true}
	model.SetEnterKeyMode(EnterKeyModeSubmit)
	return model
}

func (m InputBoxCompModel) Init() tea.Cmd {
	return m.TextArea.Focus()
}

func (m InputBoxCompModel) Update(msg tea.Msg) (InputBoxCompModel, tea.Cmd) {
	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		shouldSubmit := keyMsg.String() == "enter"
		if m.EnterKeyMode == EnterKeyModeNewline {
			shouldSubmit = keyMsg.Type == tea.KeyCtrlS || keyMsg.String() == "ctrl+s"
		}
		if shouldSubmit {
			return m, func() tea.Msg { return InputSubmitMsg{Value: m.Value()} }
		}
	}

	var cmd tea.Cmd
	m.TextArea, cmd = m.TextArea.Update(msg)
	return m, cmd
}

func (m *InputBoxCompModel) SetEnterKeyMode(mode EnterKeyMode) {
	m.EnterKeyMode = mode
	if mode == EnterKeyModeNewline {
		m.TextArea.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("enter", "shift+enter", "ctrl+j"))
		return
	}
	m.TextArea.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "ctrl+j"))
}

func (m *InputBoxCompModel) SetValue(text string) {
	m.TextArea.SetValue(text)
	m.TextArea.CursorEnd()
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
	contentWidth, _, _ := inputHorizontalLayout(outerWidth)
	viewportHeight := inputViewportHeight(outerHeight)
	m.TextArea.SetWidth(contentWidth)
	m.TextArea.SetHeight(viewportHeight)
	// Seed the viewport content before resizing it so cursor repositioning can
	// scroll to an existing multiline draft on the first allocated render.
	m.TextArea.View()
	m.TextArea, _ = m.TextArea.Update(tea.WindowSizeMsg{Width: contentWidth, Height: viewportHeight})
}

func (m InputBoxCompModel) View() string {
	width, height := m.dimensions()
	contentWidth, accentWidth, padding := inputHorizontalLayout(width)
	accentColor := inputAccentBlurred
	if m.Focused {
		accentColor = inputAccentFocused
	}
	viewportHeight := inputViewportHeight(height)
	textArea := m.TextArea
	textArea.SetWidth(contentWidth)
	textArea.SetHeight(viewportHeight)
	textView := textArea.View()
	if !textArea.Cursor.Blink && m.CursorAtInputEnd() {
		textView = replaceReverseCursorSpace(textView)
	}
	textRows := strings.Split(textView, "\n")
	if len(textRows) > viewportHeight {
		textRows = textRows[:viewportHeight]
	}
	for len(textRows) < viewportHeight {
		textRows = append(textRows, "")
	}

	rows := make([]string, 0, height)
	if height >= 5 {
		rows = append(rows, inputSurfaceRow(width, accentWidth, padding, contentWidth, "", accentColor))
	}
	for _, line := range textRows {
		rows = append(rows, inputSurfaceRow(width, accentWidth, padding, contentWidth, line, accentColor))
	}
	if height >= 3 {
		rows = append(rows, inputSurfaceRow(width, accentWidth, padding, contentWidth, "", accentColor))
	}
	if height >= 2 {
		footer := inputFooterText(m.Model, m.Provider, contentWidth)
		footer = lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render(footer)
		rows = append(rows, inputSurfaceRow(width, accentWidth, padding, contentWidth, footer, accentColor))
	}
	if height >= 4 {
		rows = append(rows, inputHalfRow(width, accentWidth, accentColor))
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
		height = max(5, m.TextArea.Height()+4)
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
	if height >= 5 {
		return max(1, height-4)
	}
	return 1
}

func inputSurfaceRow(width, accentWidth, padding, contentWidth int, content, accentColor string) string {
	content = ansi.Truncate(content, contentWidth, "")
	contentCells := ansi.StringWidth(content)
	remaining := max(0, contentWidth-contentCells)
	var row strings.Builder
	if accentWidth > 0 {
		row.WriteString(lipgloss.NewStyle().Background(lipgloss.Color(accentColor)).Render(" "))
	}
	if padding > 0 {
		row.WriteString(inputSurface(strings.Repeat(" ", padding)))
	}
	row.WriteString(inputSurface(content + strings.Repeat(" ", remaining)))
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
		sequence := visibleCursorSGR(text[index : end+1])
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

func visibleCursorSGR(sequence string) string {
	// Bubbles uses reverse video for its active cursor. Convert that role to
	// underline so the cursor stays visible without swapping the surface colors.
	parameters := strings.TrimSuffix(strings.TrimPrefix(sequence, "\x1b["), "m")
	parts := strings.Split(parameters, ";")
	changed := false
	for index := range parts {
		if parts[index] == "7" {
			parts[index] = "4"
			changed = true
		}
	}
	if !changed {
		return sequence
	}
	return "\x1b[" + strings.Join(parts, ";") + "m"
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

func replaceReverseCursorSpace(view string) string {
	var output strings.Builder
	reverseVideo := false
	for index := 0; index < len(view); {
		if view[index] == '\x1b' && index+1 < len(view) && view[index+1] == '[' {
			end := strings.IndexByte(view[index+2:], 'm')
			if end >= 0 {
				end += index + 2
				sequence := view[index : end+1]
				output.WriteString(sequence)
				reverseVideo = reverseVideoAfterSGR(sequence, reverseVideo)
				index = end + 1
				continue
			}
		}
		if reverseVideo && view[index] == ' ' {
			output.WriteString("▏")
		} else {
			output.WriteByte(view[index])
		}
		index++
	}
	return output.String()
}

func inputHalfRow(width, accentWidth int, accentColor string) string {
	if lipgloss.ColorProfile() == termenv.Ascii {
		return strings.Repeat(" ", width)
	}
	var row strings.Builder
	if accentWidth > 0 {
		row.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(accentColor)).Render("▀"))
	}
	if remaining := width - accentWidth; remaining > 0 {
		row.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(inputBackground)).Render(strings.Repeat("▀", remaining)))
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
	// These shared styles continue to define the output panel appearance.
	panelStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"})
	panelTitle = lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
			Bold(true)
)
