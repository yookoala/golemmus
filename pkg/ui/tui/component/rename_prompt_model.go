package component

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// RenamePromptMaxRunes matches the hub's 120-rune session title limit.
const RenamePromptMaxRunes = 120

// RenamePromptSubmitMsg signals BasicStateModel to rename the current session
// to the validated, whitespace-normalized Title.
type RenamePromptSubmitMsg struct {
	Title string
}

// RenamePromptCancelMsg signals BasicStateModel to dismiss the rename prompt
// without issuing a rename RPC.
type RenamePromptCancelMsg struct{}

// RenamePromptModel renders a compact inline prompt below InputBox for
// interactively editing the current session's title.
type RenamePromptModel struct {
	input         textinput.Model
	OriginalTitle string
	ErrorText     string
	Width         int
	MaxHeight     int
}

// NewRenamePromptModel constructs a focused RenamePromptModel pre-filled with
// currentTitle (normalized and capped to RenamePromptMaxRunes) with the cursor
// positioned at the end.
func NewRenamePromptModel(currentTitle string) RenamePromptModel {
	original := normalizeRenameTitle(currentTitle)
	if utf8.RuneCountInString(original) > RenamePromptMaxRunes {
		original = string([]rune(original)[:RenamePromptMaxRunes])
	}

	bg := lipgloss.Color(contextPanelBackground)
	input := textinput.New()
	input.Prompt = "> "
	input.Placeholder = "Enter session title..."
	input.CharLimit = RenamePromptMaxRunes
	input.PromptStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color(contextColorAssistant)).
		Background(bg).
		Bold(true)
	input.TextStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#E2E8F0")).
		Background(bg)
	input.PlaceholderStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#64748B")).
		Background(bg)
	input.Cursor.Style = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#0F172A")).
		Background(lipgloss.Color("#E2E8F0"))
	input.Cursor.TextStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#E2E8F0")).
		Background(bg)
	input.SetValue(original)
	input.CursorEnd()
	input.Focus()

	m := RenamePromptModel{
		input:         input,
		OriginalTitle: original,
		Width:         76,
		MaxHeight:     4,
	}
	m.SetSize(76, 4)
	return m
}

func normalizeRenameTitle(raw string) string {
	return strings.Join(strings.Fields(raw), " ")
}

// FocusCmd returns the cursor blink command for the embedded text input.
func (m RenamePromptModel) FocusCmd() tea.Cmd {
	return textinput.Blink
}

// Value returns the current raw value inside the text input.
func (m RenamePromptModel) Value() string {
	return m.input.Value()
}

// CursorPosition returns the current rune cursor position inside the text input.
func (m RenamePromptModel) CursorPosition() int {
	return m.input.Position()
}

// SetSize updates the prompt width, vertical budget, and embedded input width.
func (m *RenamePromptModel) SetSize(width, maxHeight int) {
	if width > 0 {
		m.Width = width
	}
	if maxHeight >= 0 {
		m.MaxHeight = maxHeight
	}
	innerWidth := m.innerWidth()
	promptW := ansi.StringWidth(m.input.Prompt)
	// Leave 1 column for the trailing cursor cell when cursor is at the end.
	m.input.Width = max(1, innerWidth-promptW-1)
}

func (m RenamePromptModel) horizontalPadding() (padWidth, innerWidth int) {
	width := m.Width
	if width <= 0 {
		width = 76
	}
	if width >= contextPanelHorizontalPadding*2+12 {
		return contextPanelHorizontalPadding, width - contextPanelHorizontalPadding*2
	}
	return 0, width
}

func (m RenamePromptModel) innerWidth() int {
	_, inner := m.horizontalPadding()
	return inner
}

// Update handles key presses and non-key messages (such as cursor.BlinkMsg).
func (m RenamePromptModel) Update(msg tea.Msg) (RenamePromptModel, tea.Cmd) {
	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		switch keyMsg.String() {
		case "esc":
			return m, func() tea.Msg { return RenamePromptCancelMsg{} }
		case "enter":
			title := normalizeRenameTitle(m.input.Value())
			if title == "" {
				m.ErrorText = "Title cannot be empty"
				return m, nil
			}
			m.ErrorText = ""
			if title == m.OriginalTitle {
				return m, func() tea.Msg { return RenamePromptCancelMsg{} }
			}
			return m, func() tea.Msg { return RenamePromptSubmitMsg{Title: title} }
		default:
			prev := m.input.Value()
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			if m.input.Value() != prev {
				m.ErrorText = ""
			}
			return m, cmd
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// Height returns the exact number of lines View() will render.
func (m RenamePromptModel) Height() int {
	view := m.View()
	if view == "" {
		return 0
	}
	return strings.Count(view, "\n") + 1
}

// View renders the compact inline rename prompt panel.
func (m RenamePromptModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 76
	}
	budget := m.MaxHeight
	if budget <= 0 {
		budget = 4
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	padWidth, innerWidth := m.horizontalPadding()

	headerLine := m.renderHeader(innerWidth, ascii)
	inputLine := m.renderInput(innerWidth, ascii)
	footerLine := m.renderFooter(innerWidth, ascii)

	var lines []string
	switch {
	case budget >= 4:
		lines = []string{
			renderContextPanelBlankRow(width, ascii),
			renderContextPanelRow(headerLine, width, padWidth, innerWidth, ascii),
			renderContextPanelRow(inputLine, width, padWidth, innerWidth, ascii),
			renderContextPanelRow(footerLine, width, padWidth, innerWidth, ascii),
		}
	case budget == 3:
		lines = []string{
			renderContextPanelRow(headerLine, width, padWidth, innerWidth, ascii),
			renderContextPanelRow(inputLine, width, padWidth, innerWidth, ascii),
			renderContextPanelRow(footerLine, width, padWidth, innerWidth, ascii),
		}
	case budget == 2:
		lines = []string{
			renderContextPanelRow(inputLine, width, padWidth, innerWidth, ascii),
			renderContextPanelRow(footerLine, width, padWidth, innerWidth, ascii),
		}
	default:
		lines = []string{
			renderContextPanelRow(inputLine, width, padWidth, innerWidth, ascii),
		}
	}

	if m.MaxHeight > 0 && len(lines) > m.MaxHeight {
		lines = lines[:m.MaxHeight]
	}
	return strings.Join(lines, "\n")
}

func (m RenamePromptModel) renderHeader(innerWidth int, ascii bool) string {
	title := "Rename session"
	counter := fmt.Sprintf("%d/%d", utf8.RuneCountInString(m.input.Value()), RenamePromptMaxRunes)

	titleW := ansi.StringWidth(title)
	counterW := ansi.StringWidth(counter)

	if innerWidth <= counterW+1 {
		text := ansi.Truncate(title, innerWidth, "")
		if ascii {
			return text
		}
		return contextStyle("#E2E8F0", true).Render(text)
	}

	maxTitleW := innerWidth - counterW - 1
	if titleW > maxTitleW {
		title = ansi.Truncate(title, maxTitleW, "…")
		titleW = ansi.StringWidth(title)
	}
	gap := max(1, innerWidth-titleW-counterW)

	if ascii {
		return title + strings.Repeat(" ", gap) + counter
	}
	return contextStyle("#E2E8F0", true).Render(title) +
		contextStyle("#64748B", false).Render(strings.Repeat(" ", gap)+counter)
}

func (m RenamePromptModel) renderInput(innerWidth int, ascii bool) string {
	view := m.input.View()
	if ascii {
		return ansi.Truncate(ansi.Strip(view), innerWidth, "")
	}
	return ansi.Truncate(view, innerWidth, "")
}

func (m RenamePromptModel) renderFooter(innerWidth int, ascii bool) string {
	if m.ErrorText != "" {
		text := ansi.Truncate(m.ErrorText, innerWidth, "…")
		if ascii {
			return text
		}
		return contextStyle("#F87171", false).Render(text)
	}
	hint := "Enter save · Esc cancel · Ctrl+U clear"
	if ascii {
		hint = "Enter save | Esc cancel | Ctrl+U clear"
		return ansi.Truncate(hint, innerWidth, "")
	}
	return contextStyle("#64748B", false).Render(ansi.Truncate(hint, innerWidth, ""))
}
