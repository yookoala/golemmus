package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestShortcutHelpTriggerTypingAndDismiss(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// 1. Pressing '?' when input is empty opens ShortcutHelp.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m = updated.(BasicStateModel)
	if !m.ShortcutHelpVisible || m.Focus != FocusShortcutHelp {
		t.Fatalf("expected '?' on empty input to open ShortcutHelp: visible=%v focus=%v", m.ShortcutHelpVisible, m.Focus)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Keyboard Shortcuts") || !strings.Contains(view, "Input & Editing") {
		t.Fatalf("ShortcutHelp view missing expected content:\n%s", view)
	}

	// Other shortcuts like Ctrl+G / Ctrl+F / Ctrl+P are blocked while help is open.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlG})
	m = updated.(BasicStateModel)
	if m.SessionBrowserVisible || !m.ShortcutHelpVisible {
		t.Fatalf("Ctrl+G should be blocked while ShortcutHelp is open")
	}

	// 2. Closing via Esc, '?', 'q', and Ctrl+C (without quitting).
	for _, tc := range []struct {
		name string
		key  tea.KeyMsg
	}{
		{name: "esc", key: tea.KeyMsg{Type: tea.KeyEsc}},
		{name: "question", key: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}}},
		{name: "q", key: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}},
		{name: "ctrl+c", key: tea.KeyMsg{Type: tea.KeyCtrlC}},
	} {
		t.Run("close_"+tc.name, func(t *testing.T) {
			if !m.ShortcutHelpVisible {
				u, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
				m = u.(BasicStateModel)
			}
			u, cmd := m.Update(tc.key)
			m = u.(BasicStateModel)
			if tc.name != "ctrl+c" {
				if cmd == nil {
					t.Fatalf("%s did not emit close msg", tc.name)
				}
				u, _ = m.Update(cmd())
				m = u.(BasicStateModel)
			} else if cmd != nil {
				if _, isQuit := cmd().(tea.QuitMsg); isQuit {
					t.Fatalf("ctrl+c in ShortcutHelp must close help without quitting")
				}
			}
			if m.ShortcutHelpVisible || m.Focus != FocusInputBox {
				t.Fatalf("%s did not close ShortcutHelp: visible=%v focus=%v", tc.name, m.ShortcutHelpVisible, m.Focus)
			}
		})
	}

	// 3. Pressing '?' when input is NON-EMPTY inserts '?' into the input box.
	m.SetInput("what")
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m = updated.(BasicStateModel)
	if m.ShortcutHelpVisible {
		t.Fatalf("'?' on non-empty input must not open ShortcutHelp")
	}
	if m.InputBox.Value() != "what?" {
		t.Fatalf("expected '?' to be inserted into input box, got %q", m.InputBox.Value())
	}
}
