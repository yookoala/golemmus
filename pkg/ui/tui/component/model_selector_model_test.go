package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestModelSelectorNavigationAndSelection(t *testing.T) {
	models := []agent.ModelInfo{
		{ID: "first", ProviderName: "Local"},
		{ID: "active", ProviderName: "Remote", IsActive: true},
		{ID: "last", ProviderName: "Other"},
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
	if msg.Model.ID != "first" {
		t.Fatalf("expected selected model %q, got %q", "first", msg.Model.ID)
	}
}

func TestModelSelectorCancel(t *testing.T) {
	model := NewModelSelectorModel([]agent.ModelInfo{{ID: "only"}})
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("expected Esc to emit cancellation")
	}
	if _, ok := cmd().(ModelSelectorCanceledMsg); !ok {
		t.Fatalf("expected ModelSelectorCanceledMsg, got %T", cmd())
	}
}

func TestModelSelectorRendersRowsAndActiveMarker(t *testing.T) {
	model := NewModelSelectorModel([]agent.ModelInfo{
		{ID: "alpha", ProviderName: "Local"},
		{ID: "beta", ProviderName: "Remote", IsActive: true},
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

func TestModelSelectorHandlesEmptyAndSingleItemLists(t *testing.T) {
	empty := NewModelSelectorModel(nil)
	if empty.View() == "" {
		t.Fatal("expected empty selector to render")
	}
	updated, cmd := empty.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil || updated.selected != 0 {
		t.Fatal("expected Enter on an empty selector to do nothing")
	}

	single := NewModelSelectorModel([]agent.ModelInfo{{ID: "only"}})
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
