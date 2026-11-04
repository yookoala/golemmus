package component

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestInputBoxEnterSubmitsWithoutInsertingNewline(t *testing.T) {
	model := NewInputBoxModel("hello")
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected Enter to emit a submit command")
	}
	if updated.Value() != "hello" {
		t.Fatalf("expected input to remain unchanged, got %q", updated.Value())
	}

	result := cmd()
	msg, ok := result.(InputSubmitMsg)
	if !ok {
		t.Fatalf("expected InputSubmitMsg, got %T", result)
	}
	if msg.Value != "hello" {
		t.Fatalf("expected submitted value %q, got %q", "hello", msg.Value)
	}
}

func TestInputBoxNewlineModeUsesEnterForNewlineAndCtrlSToSubmit(t *testing.T) {
	model := NewInputBoxModel("first line")
	model.SetEnterKeyMode(EnterKeyModeNewline)

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		if _, ok := cmd().(InputSubmitMsg); ok {
			t.Fatal("Enter should not submit when EnterKeyModeNewline is active")
		}
	}
	if updated.Value() != "first line\n" {
		t.Fatalf("expected Enter to insert newline in EnterKeyModeNewline, got %q", updated.Value())
	}

	updated, submitCmd := updated.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if submitCmd == nil {
		t.Fatal("expected Ctrl+S to emit submit command in EnterKeyModeNewline")
	}
	msg, ok := submitCmd().(InputSubmitMsg)
	if !ok || msg.Value != "first line\n" {
		t.Fatalf("expected InputSubmitMsg with %q, got %#v", "first line\n", submitCmd())
	}
}

func TestInputBoxCtrlJInsertsNewline(t *testing.T) {
	model := NewInputBoxModel("hello")
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlJ})
	if updated.Value() != "hello\n" {
		t.Fatalf("expected Ctrl+J to insert newline, got %q", updated.Value())
	}
}

func TestInputBoxCtrlPIsNoLongerPreviousLine(t *testing.T) {
	model := NewInputBoxModel("first\nsecond")
	if model.TextArea.Line() != 1 {
		t.Fatalf("initial cursor line = %d, want 1", model.TextArea.Line())
	}
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	if updated.TextArea.Line() != 1 {
		t.Fatalf("Ctrl+P moved cursor to line %d; it should be reserved for token peeking", updated.TextArea.Line())
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if updated.TextArea.Line() != 0 {
		t.Fatalf("Up moved cursor to line %d, want 0", updated.TextArea.Line())
	}
}

func TestInputBoxRegistersNewlineShortcuts(t *testing.T) {
	model := NewInputBoxModel()
	keys := model.TextArea.KeyMap.InsertNewline.Keys()
	for _, expected := range []string{"shift+enter", "ctrl+j"} {
		found := false
		for _, actual := range keys {
			if actual == expected {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected newline binding %q, got %v", expected, keys)
		}
	}
}
