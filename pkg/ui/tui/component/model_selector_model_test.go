package component

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

func typeKeys(model ModelSelectorModel, text string) ModelSelectorModel {
	for _, r := range text {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return model
}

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
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if model.selected != 1 {
		t.Fatalf("expected Up to select index 1, got %d", model.selected)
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

func TestModelSelectorPageNavigation(t *testing.T) {
	options := make([]agent.SelectionOption, 20)
	for i := range options {
		options[i] = agent.SelectionOption{
			ID:          fmt.Sprintf("id-%02d", i),
			Label:       fmt.Sprintf("model-%02d", i),
			Description: "Provider",
		}
	}
	model := NewModelSelectorModel(options)
	model.SetSize(64, 10)

	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if model.selected == 0 {
		t.Fatal("expected PgDown to advance selection")
	}
	afterPgDown := model.selected

	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	if model.selected >= afterPgDown {
		t.Fatalf("expected PgUp to move selection back from %d, got %d", afterPgDown, model.selected)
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

func TestModelSelectorRendersBorderlessSurfaceHighlightAndGreyProvider(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	model := NewModelSelectorModel([]agent.SelectionOption{
		{ID: "alpha-id", Label: "alpha", Description: "Local"},
		{ID: "beta-id", Label: "beta", Description: "Remote", Selected: true},
	})
	model.Title = "Select model"
	view := model.View()

	for _, borderRune := range []string{"╭", "╮", "╰", "╯", "│", "─"} {
		if strings.Contains(view, borderRune) {
			t.Fatalf("model selector must not use border rune %q: %q", borderRune, view)
		}
	}
	stripped := ansi.Strip(view)
	for _, forbidden := range []string{"> ", "(Local)", "(Remote)"} {
		if strings.Contains(stripped, forbidden) {
			t.Fatalf("model selector must not contain %q, got:\n%s", forbidden, stripped)
		}
	}

	lines := strings.Split(view, "\n")
	if len(lines) > model.Height {
		t.Fatalf("rendered height %d exceeds model height %d", len(lines), model.Height)
	}
	darkPad := lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Render("  ")
	// Top and bottom vertical padding rows in #1C1E24 (48;2;28;30;36).
	for _, padLine := range []string{lines[0], lines[len(lines)-1]} {
		if ansi.Strip(padLine) != strings.Repeat(" ", model.Width) || !strings.Contains(padLine, "48;2;28;30;36") {
			t.Fatalf("expected full-width #1C1E24 vertical padding row, got %q", padLine)
		}
	}

	unfocusedDescStyle := lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Foreground(lipgloss.Color("#94A3B8"))
	highlightedDescStyle := lipgloss.NewStyle().Background(lipgloss.Color("#E2E8F0")).Foreground(lipgloss.Color("#475569"))
	unfocusedDescSample := unfocusedDescStyle.Render("Local")
	highlightedDescSample := highlightedDescStyle.Render("Remote")

	foundSearch := false
	foundUnfocusedOption := false
	foundHighlightedOption := false
	for _, line := range lines[1 : len(lines)-1] {
		if !strings.HasPrefix(line, darkPad) || !strings.HasSuffix(line, darkPad) {
			t.Fatalf("expected 2-char #1C1E24 horizontal padding on row %q", line)
		}
		if w := ansi.StringWidth(ansi.Strip(line)); w != model.Width {
			t.Fatalf("expected row width %d, got %d: %q", model.Width, w, ansi.Strip(line))
		}
		plain := ansi.Strip(line)
		if strings.Contains(plain, "Type to filter...") {
			foundSearch = true
			if !strings.Contains(line, "48;2;38;38;38") {
				t.Fatalf("search row missing #262626 background: %q", line)
			}
		}
		if strings.Contains(plain, "alpha") && strings.Contains(plain, "Local") {
			foundUnfocusedOption = true
			if !strings.Contains(line, "48;2;28;30;36") {
				t.Fatalf("unfocused option row missing #1C1E24 background: %q", line)
			}
			// Check the exact #94A3B8 on #1C1E24 SGR prefix produced by lipgloss.
			if prefix := strings.Split(unfocusedDescSample, "Local")[0]; !strings.Contains(line, prefix) {
				t.Fatalf("unfocused option row missing #94A3B8 grey provider text (%q): %q", prefix, line)
			}
		}
		if strings.Contains(plain, "beta *") && strings.Contains(plain, "Remote") {
			foundHighlightedOption = true
			// #E2E8F0 bright highlight bg: 48;2;226;232;240
			if !strings.Contains(line, "48;2;226;232;240") {
				t.Fatalf("highlighted option row missing #E2E8F0 background: %q", line)
			}
			// #0F172A dark foreground: 38;2;15;23;42
			if !strings.Contains(line, "38;2;15;23;42") {
				t.Fatalf("highlighted option row missing #0F172A dark label foreground: %q", line)
			}
			if prefix := strings.Split(highlightedDescSample, "Remote")[0]; !strings.Contains(line, prefix) {
				t.Fatalf("highlighted option row missing #475569 grey provider text on highlight (%q): %q", prefix, line)
			}
		}
	}
	if !foundSearch || !foundUnfocusedOption || !foundHighlightedOption {
		t.Fatalf("missing expected rows: search=%t unfocused=%t highlighted=%t\n%s", foundSearch, foundUnfocusedOption, foundHighlightedOption, stripped)
	}
}

func TestModelSelectorSearchAsYouTypeFiltering(t *testing.T) {
	options := []agent.SelectionOption{
		{ID: "anth-sonnet", Label: "claude-sonnet-4", Description: "Anthropic"},
		{ID: "anth-haiku", Label: "claude-haiku-3", Description: "Anthropic"},
		{ID: "oai-gpt4", Label: "gpt-4o", Description: "OpenAI", Selected: true},
		{ID: "oai-joker", Label: "joker-k1", Description: "OpenAI"},
	}
	model := NewModelSelectorModel(options)

	// Typing 'j' and 'k' must filter rather than move selection.
	model = typeKeys(model, "jk")
	if len(model.filtered) != 0 {
		t.Fatalf("expected 0 matches for %q, got %d", "jk", len(model.filtered))
	}
	if !strings.Contains(ansi.Strip(model.View()), "No matching options") {
		t.Fatalf("expected empty-match message in view, got:\n%s", ansi.Strip(model.View()))
	}
	if _, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil {
		t.Fatal("expected Enter on empty filter results to emit no command")
	}

	// Backspace twice clears query back to all options.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if len(model.filtered) != len(options) {
		t.Fatalf("expected all %d options after clearing query, got %d", len(options), len(model.filtered))
	}

	// Filter by provider name (case-insensitive).
	model = typeKeys(model, "anthropic")
	if len(model.filtered) != 2 {
		t.Fatalf("expected 2 Anthropic options, got %d", len(model.filtered))
	}

	// Multi-token query matching both provider and model ID.
	model = typeKeys(model, " haiku")
	if len(model.filtered) != 1 || model.Options[model.filtered[0]].ID != "anth-haiku" {
		t.Fatalf("expected only anth-haiku to match, got filtered=%v", model.filtered)
	}

	// Enter selects the highlighted filtered match.
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected Enter to emit ModelSelectorSelectedMsg")
	}
	msg, ok := cmd().(ModelSelectorSelectedMsg)
	if !ok || msg.OptionID != "anth-haiku" {
		t.Fatalf("expected ModelSelectorSelectedMsg{OptionID: anth-haiku}, got %#v", cmd())
	}
}

func TestModelSelectorRendersLoadingMessage(t *testing.T) {
	model := NewModelSelectorModel(nil)
	model.LoadingMessage = "Loading models..."
	view := ansi.Strip(model.View())
	if !strings.Contains(view, "Loading models...") {
		t.Fatalf("expected loading message in selector view, got %q", view)
	}
	if strings.Contains(view, "Type to filter...") {
		t.Fatalf("loading view should not show search input: %q", view)
	}
}

func TestModelSelectorRendersDiagnosticDescriptionAndExpands(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{{ID: "back", Label: "Back"}})
	model.Description = "broken.md:2:1: unknown field\n2 | unknown: true\n  | ^"
	model.SetSize(120, 40)
	if model.Width != 88 || model.Height != 22 {
		t.Fatalf("expanded selector size = %dx%d, want 88x22", model.Width, model.Height)
	}
	view := ansi.Strip(model.View())
	for _, text := range []string{"broken.md:2:1: unknown field", "2 | unknown: true", "^", "Back"} {
		if !strings.Contains(view, text) {
			t.Errorf("selector view missing %q: %q", text, view)
		}
	}
	if strings.Contains(view, "Type to filter...") {
		t.Fatalf("diagnostic view should not show search input: %q", view)
	}
}

func TestModelSelectorStrictlyRespectsDimensions(t *testing.T) {
	cases := []struct {
		name        string
		width       int
		height      int
		description string
		options     []agent.SelectionOption
	}{
		{
			name:   "narrow terminal with long unicode labels",
			width:  14,
			height: 6,
			options: []agent.SelectionOption{
				{ID: "1", Label: "超级长的模型名称-very-long-model-id", Description: "供应商-VeryLongProviderName", Selected: true},
				{ID: "2", Label: "another-extremely-long-model", Description: "AnotherLongProvider"},
			},
		},
		{
			name:   "tiny 1x1",
			width:  1,
			height: 1,
			options: []agent.SelectionOption{
				{ID: "1", Label: "model-a", Description: "Provider A"},
			},
		},
		{
			name:   "short height 3",
			width:  40,
			height: 3,
			options: []agent.SelectionOption{
				{ID: "1", Label: "model-a", Description: "Provider A"},
			},
		},
		{
			name:        "diagnostic overflow",
			width:       30,
			height:      6,
			description: "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8",
			options: []agent.SelectionOption{
				{ID: "back", Label: "Back"},
			},
		},
		{
			name:    "empty options",
			width:   32,
			height:  8,
			options: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := NewModelSelectorModel(tc.options)
			model.Title = "Select a model with a very long title that must truncate"
			model.Description = tc.description
			model.Width = tc.width
			model.Height = tc.height

			view := model.View()
			if w := lipgloss.Width(view); w > tc.width {
				t.Fatalf("view width %d exceeds limit %d:\n%s", w, tc.width, ansi.Strip(view))
			}
			if h := lipgloss.Height(view); h > tc.height {
				t.Fatalf("view height %d exceeds limit %d:\n%s", h, tc.height, ansi.Strip(view))
			}
		})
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
	if single.selected != 0 {
		t.Fatalf("expected single-item selection to remain at index 0, got %d", single.selected)
	}
	single.SetSize(500, 500)
	if single.Width != modelSelectorMaxWidth || single.Height != modelSelectorMaxHeight {
		t.Fatalf("expected size capped at %dx%d, got %dx%d", modelSelectorMaxWidth, modelSelectorMaxHeight, single.Width, single.Height)
	}
}
