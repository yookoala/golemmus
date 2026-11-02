package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestModelSelectorNavigationAndSelection(t *testing.T) {
	models := []agent.SelectionOption{
		{ID: "first-id", Label: "first", Description: "Local"},
		{ID: "active-id", Label: "active", Description: "Remote", Selected: true},
		{ID: "last-id", Label: "last", Description: "Other"},
	}
	model := NewModelSelectorModel(models)
	if model.selected != 1 {
		t.Fatalf("expected active model at index 1, got %d", model.selected)
	}

	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if model.selected != 2 {
		t.Fatalf("expected Down to select index 2, got %d", model.selected)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	if model.selected != 1 {
		t.Fatalf("expected k to select index 1, got %d", model.selected)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if model.selected != 0 {
		t.Fatalf("expected Up to select index 0, got %d", model.selected)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if model.selected != 0 {
		t.Fatalf("expected navigation to stop at index 0, got %d", model.selected)
	}

	model, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected Enter to emit a selection")
	}
	msg, ok := cmd().(ModelSelectorSelectedMsg)
	if !ok {
		t.Fatalf("expected ModelSelectorSelectedMsg, got %T", cmd())
	}
	if msg.OptionID != "first-id" {
		t.Fatalf("expected selected option %q, got %q", "first-id", msg.OptionID)
	}
}

func TestModelSelectorCancel(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{{ID: "only-id", Label: "only"}})
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("expected Esc to emit cancellation")
	}
	if _, ok := cmd().(ModelSelectorCanceledMsg); !ok {
		t.Fatalf("expected ModelSelectorCanceledMsg, got %T", cmd())
	}
}

func TestModelSelectorRespectsNonCancellableRequest(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{{ID: "one", Label: "One"}})
	model.Cancellable = false
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd != nil {
		t.Fatal("Esc canceled a non-cancellable selection")
	}
}

func TestModelSelectorSkipsAndRejectsDisabledOptions(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{
		{ID: "disabled", Label: "Unavailable", Selected: true, Disabled: true},
		{ID: "available", Label: "Available"},
	})
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("selector confirmed a disabled option")
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("selector did not allow the available option")
	}
	if selected, ok := cmd().(ModelSelectorSelectedMsg); !ok || selected.OptionID != "available" {
		t.Fatalf("selected option = %#v", selected)
	}
}

func TestModelSelectorRendersRowsAndActiveMarker(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{
		{ID: "alpha-id", Label: "alpha", Description: "Local"},
		{ID: "beta-id", Label: "beta", Description: "Remote", Selected: true},
	})
	view := model.View()
	for _, expected := range []string{"alpha (Local)", "> beta (Remote) *"} {
		if !strings.Contains(view, expected) {
			t.Errorf("expected selector view to contain %q, got %q", expected, view)
		}
	}
}

func TestModelSelectorRendersLoadingMessage(t *testing.T) {
	model := NewModelSelectorModel(nil)
	model.LoadingMessage = "Loading models..."
	if !strings.Contains(model.View(), "Loading models...") {
		t.Fatalf("expected loading message in selector view, got %q", model.View())
	}
}

func TestModelSelectorRendersDiagnosticDescriptionAndExpands(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{{ID: "back", Label: "Back"}})
	model.Description = "broken.md:2:1: unknown field\n2 | unknown: true\n  | ^"
	model.SetSize(120, 40)
	if model.Width != 88 || model.Height != 22 {
		t.Fatalf("expanded selector size = %dx%d, want 88x22", model.Width, model.Height)
	}
	view := model.View()
	for _, text := range []string{"broken.md:2:1: unknown field", "2 | unknown: true", "^", "Back"} {
		if !strings.Contains(view, text) {
			t.Errorf("selector view missing %q: %q", text, view)
		}
	}
}

func TestModelSelectorHandlesEmptyAndSingleItemLists(t *testing.T) {
	empty := NewModelSelectorModel(nil)
	if empty.View() == "" {
		t.Fatal("expected empty selector to render")
	}
	updated, cmd := empty.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil || updated.selected != 0 {
		t.Fatal("expected Enter on an empty selector to do nothing")
	}

	single := NewModelSelectorModel([]agent.SelectionOption{{ID: "only-id", Label: "only"}})
	single, _ = single.Update(tea.KeyMsg{Type: tea.KeyDown})
	single, _ = single.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if single.selected != 0 {
		t.Fatalf("expected single-item selection to remain at index 0, got %d", single.selected)
	}
	single.SetSize(500, 500)
	if single.Width != modelSelectorMaxWidth || single.Height != modelSelectorMaxHeight {
		t.Fatalf("expected size capped at %dx%d, got %dx%d", modelSelectorMaxWidth, modelSelectorMaxHeight, single.Width, single.Height)
	}
}
