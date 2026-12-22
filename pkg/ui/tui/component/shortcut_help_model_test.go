package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestShortcutHelpModelCategoriesEnterModeAndScrolling(t *testing.T) {
	// Submit mode labels.
	m := NewShortcutHelpModel(EnterKeyModeSubmit)
	m.SetSize(84, 40)
	view := ansi.Strip(m.View())

	for _, want := range []string{
		"Keyboard Shortcuts",
		"Input & Editing",
		"Navigation & Views",
		"Turn & Session Control",
		"Help",
		"Ctrl+←/→",
		"Ctrl+Backspace",
		"Ctrl+Delete",
		"Ctrl+Z",
		"Ctrl+O",
		"Ctrl+C",
		"Alt+Enter",
		"Shift+Enter, Ctrl+J, Alt+Enter",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("shortcut help missing %q:\n%s", want, view)
		}
	}

	// Newline mode adapts submit/newline labels.
	mNewline := NewShortcutHelpModel(EnterKeyModeNewline)
	mNewline.SetSize(84, 40)
	newlineView := ansi.Strip(mNewline.View())
	if !strings.Contains(newlineView, "Ctrl+S") || !strings.Contains(newlineView, "Enter, Shift+Enter, Ctrl+J, Alt+Enter") {
		t.Fatalf("newline mode labels not reflected:\n%s", newlineView)
	}

	// Scrolling on short viewport.
	short := NewShortcutHelpModel(EnterKeyModeSubmit)
	short.SetSize(80, 10)
	topView := ansi.Strip(short.View())
	if lines := len(strings.Split(topView, "\n")); lines > 10 {
		t.Fatalf("short view exceeded MaxHeight: %d > 10", lines)
	}
	short, _ = short.Update(tea.KeyMsg{Type: tea.KeyDown})
	short, _ = short.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	short, _ = short.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if short.ScrollOffset <= 0 {
		t.Fatalf("expected ScrollOffset > 0 after scrolling down, got %d", short.ScrollOffset)
	}
	scrolledView := ansi.Strip(short.View())
	if scrolledView == topView {
		t.Fatalf("expected scrolled view to change on short viewport")
	}

	// Dismiss keys: Esc, ?, q.
	for _, keyMsg := range []tea.KeyMsg{
		{Type: tea.KeyEsc},
		{Type: tea.KeyRunes, Runes: []rune{'?'}},
		{Type: tea.KeyRunes, Runes: []rune{'q'}},
	} {
		_, cmd := short.Update(keyMsg)
		if cmd == nil {
			t.Fatalf("key %q did not return close cmd", keyMsg.String())
		}
		if _, ok := cmd().(ShortcutHelpCloseMsg); !ok {
			t.Fatalf("key %q did not emit ShortcutHelpCloseMsg", keyMsg.String())
		}
	}
}
