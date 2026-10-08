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
