package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestNewBasicStateModel(t *testing.T) {
	m := NewBasicStateModel()
	if m.Focus != FocusInputBox {
		t.Fatalf("expected FocusInputBox, got %v", m.Focus)
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("expected empty input, got %q", m.InputBox.Value())
	}
	if m.View() != "Starting..." {
		t.Fatalf("expected 'Starting...', got %q", m.View())
	}

	initialText := "hello from test"
	m2 := NewBasicStateModel(initialText)
	if m2.InputBox.Value() != initialText {
		t.Fatalf("expected %q, got %q", initialText, m2.InputBox.Value())
	}
}

func TestBasicStateModel_Update(t *testing.T) {
	m := NewBasicStateModel("initial prompt")

	// Test WindowSizeMsg
	sizeMsg := tea.WindowSizeMsg{Width: 100, Height: 40}
	updated, cmd := m.Update(sizeMsg)
	if cmd != nil {
		t.Fatalf("expected nil cmd for WindowSizeMsg, got %v", cmd)
	}

	model, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("expected BasicStateModel, got %T", updated)
	}

	if !model.Initialized {
		t.Fatalf("expected Initialized to be true")
	}
	if model.GlobalState.ViewWidth != 100 || model.GlobalState.ViewHeight != 40 {
		t.Fatalf("expected dimensions 100x40, got %dx%d", model.GlobalState.ViewWidth, model.GlobalState.ViewHeight)
	}

	view := model.View()
	if view == "" || view == "Starting..." {
		t.Fatalf("expected rendered UI view, got %q", view)
	}

	// Test Ctrl+C returns Quit command
	ctrlCMsg := tea.KeyMsg{Type: tea.KeyCtrlC}
	_, quitCmd := model.Update(ctrlCMsg)
	if quitCmd == nil {
		t.Fatalf("expected quitCmd on ctrl+c, got nil")
	}
}
