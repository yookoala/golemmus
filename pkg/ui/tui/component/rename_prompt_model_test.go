package component

import (
	"strings"
	"testing"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func TestRenamePromptModel_PrefilledAndCursorAtEnd(t *testing.T) {
	m := NewRenamePromptModel("  Existing   Title  ")
	if m.Value() != "Existing Title" {
		t.Fatalf("Value() = %q, want %q", m.Value(), "Existing Title")
	}
	if m.OriginalTitle != "Existing Title" {
		t.Fatalf("OriginalTitle = %q, want %q", m.OriginalTitle, "Existing Title")
	}
	if m.CursorPosition() != len("Existing Title") {
		t.Fatalf("CursorPosition() = %d, want %d", m.CursorPosition(), len("Existing Title"))
	}
	if m.FocusCmd() == nil {
		t.Fatal("FocusCmd() returned nil")
	}
}

func TestRenamePromptModel_TypingAndEnterSubmitsNormalizedTitle(t *testing.T) {
	m := NewRenamePromptModel("Old")
	// Clear input with Ctrl+U, then type title with extra whitespace.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	for _, r := range "  New   Session\tTitle  " {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	var cmd tea.Cmd
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter returned nil cmd")
	}
	msg := cmd()
	submit, ok := msg.(RenamePromptSubmitMsg)
	if !ok {
		t.Fatalf("expected RenamePromptSubmitMsg, got %T", msg)
	}
	if submit.Title != "New Session Title" {
		t.Fatalf("submit.Title = %q, want %q", submit.Title, "New Session Title")
	}
}

func TestRenamePromptModel_EmptyOrWhitespaceValidationAndClearOnEdit(t *testing.T) {
	m := NewRenamePromptModel("Initial")
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("   ")})

	var cmd tea.Cmd
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatalf("expected nil cmd on empty/whitespace submit, got %T", cmd())
	}
	if m.ErrorText == "" {
		t.Fatal("expected inline ErrorText on empty/whitespace submit")
	}
	if view := ansi.Strip(m.View()); !strings.Contains(view, m.ErrorText) {
		t.Fatalf("View() missing inline validation error %q:\n%s", m.ErrorText, view)
	}

	// Subsequent edit clears ErrorText.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	if m.ErrorText != "" {
		t.Fatalf("expected ErrorText to clear after typing, got %q", m.ErrorText)
	}
}

func TestRenamePromptModel_UnchangedTitleEmitsCancel(t *testing.T) {
	m := NewRenamePromptModel("Same Title")
	// Add leading/trailing spaces that normalize back to OriginalTitle.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("   ")})
	var cmd tea.Cmd
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on unchanged title returned nil cmd")
	}
	if _, ok := cmd().(RenamePromptCancelMsg); !ok {
		t.Fatalf("expected RenamePromptCancelMsg, got %T", cmd())
	}
}

func TestRenamePromptModel_EscEmitsCancel(t *testing.T) {
	m := NewRenamePromptModel("Title")
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(" edited")})
	var cmd tea.Cmd
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("Esc returned nil cmd")
	}
	if _, ok := cmd().(RenamePromptCancelMsg); !ok {
		t.Fatalf("expected RenamePromptCancelMsg, got %T", cmd())
	}
}

func TestRenamePromptModel_RuneCapAndCounterInView(t *testing.T) {
	long := strings.Repeat("a", RenamePromptMaxRunes+25)
	m := NewRenamePromptModel("")
	for _, r := range long {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if got := utf8.RuneCountInString(m.Value()); got != RenamePromptMaxRunes {
		t.Fatalf("rune count = %d, want %d", got, RenamePromptMaxRunes)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "120/120") {
		t.Fatalf("expected counter 120/120 in View():\n%s", view)
	}
	if !strings.Contains(view, "Rename session") {
		t.Fatalf("expected header in View():\n%s", view)
	}
}

func TestRenamePromptModel_SmallDimensionsAndASCIIFallback(t *testing.T) {
	prevProfile := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(prevProfile) })

	for _, profile := range []termenv.Profile{termenv.TrueColor, termenv.Ascii} {
		lipgloss.SetColorProfile(profile)
		for _, dims := range [][2]int{{10, 1}, {16, 2}, {24, 3}, {40, 4}, {80, 10}} {
			m := NewRenamePromptModel("My Session")
			m.SetSize(dims[0], dims[1])
			view := m.View()
			lines := strings.Split(view, "\n")
			expectedMax := min(4, dims[1])
			if len(lines) != expectedMax {
				t.Fatalf("profile=%v dims=%v: got %d lines, want %d", profile, dims, len(lines), expectedMax)
			}
			if m.Height() != len(lines) {
				t.Fatalf("profile=%v dims=%v: Height()=%d != len(lines)=%d", profile, dims, m.Height(), len(lines))
			}
			for i, line := range lines {
				if w := ansi.StringWidth(line); w > dims[0] {
					t.Fatalf("profile=%v dims=%v line %d width %d > %d: %q", profile, dims, i, w, dims[0], ansi.Strip(line))
				}
			}
		}
	}
}
