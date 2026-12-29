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
	// Container surface is transparent (no #1C1E24 background anywhere).
	if strings.Contains(view, "48;2;28;30;36") {
		t.Fatalf("model selector must not paint #1C1E24 container background: %q", view)
	}
	// Search bar is hidden while search input is empty.
	if strings.Contains(stripped, "Type to filter...") || strings.Contains(view, "48;2;42;46;56") {
		t.Fatalf("search row should be hidden when query is empty:\n%s", stripped)
	}

	plainPad := "  "
	blankRow := strings.Repeat(" ", model.Width)
	for _, padLine := range []string{lines[0], lines[len(lines)-1]} {
		if padLine != blankRow {
			t.Fatalf("expected plain transparent vertical padding row, got %q", padLine)
		}
	}

	unfocusedDescStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8"))
	highlightedDescStyle := lipgloss.NewStyle().Background(lipgloss.Color("#E2E8F0")).Foreground(lipgloss.Color("#475569"))
	unfocusedDescSample := unfocusedDescStyle.Render("Local")
	highlightedDescSample := highlightedDescStyle.Render("Remote")

	foundUnfocusedOption := false
	foundHighlightedOption := false
	for idx, line := range lines[1 : len(lines)-1] {
		lineIdx := idx + 1
		if w := ansi.StringWidth(line); w != model.Width {
			t.Fatalf("expected row %d width %d, got %d: %q", lineIdx, model.Width, w, ansi.Strip(line))
		}
		if line == blankRow {
			continue
		}
		if !strings.HasPrefix(line, plainPad) || !strings.HasSuffix(line, plainPad) {
			t.Fatalf("expected 2-char transparent horizontal padding on row %q", line)
		}
		plain := ansi.Strip(line)
		if strings.Contains(plain, "alpha") && strings.Contains(plain, "Local") {
			foundUnfocusedOption = true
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
	if !foundUnfocusedOption || !foundHighlightedOption {
		t.Fatalf("missing expected rows: unfocused=%t highlighted=%t\n%s", foundUnfocusedOption, foundHighlightedOption, stripped)
	}

	// Typing reveals the search row with #2A2E38 background and transparent separator rows; Backspace hides it again.
	typed := typeKeys(model, "a")
	typedView := typed.View()
	typedLines := strings.Split(typedView, "\n")
	searchIdx := -1
	for i, line := range typedLines {
		if strings.Contains(line, "48;2;42;46;56") {
			searchIdx = i
			break
		}
	}
	if searchIdx <= 1 || searchIdx >= len(typedLines)-2 {
		t.Fatalf("typed search row not found at expected position (idx=%d) in:\n%s", searchIdx, ansi.Strip(typedView))
	}
	if typedLines[searchIdx-1] != blankRow || typedLines[searchIdx+1] != blankRow {
		t.Fatalf("expected transparent blank separator rows around search row (idx=%d):\nbefore=%q\nafter=%q", searchIdx, typedLines[searchIdx-1], typedLines[searchIdx+1])
	}
	cleared, _ := typed.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if strings.Contains(cleared.View(), "48;2;42;46;56") {
		t.Fatalf("search row should hide again after query is cleared")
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
	if model.Width != 120 || model.Height != 22 {
		t.Fatalf("expanded selector size = %dx%d, want 120x22", model.Width, model.Height)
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
			lines := strings.Split(view, "\n")
			if len(lines) > tc.height {
				t.Fatalf("line count %d exceeds limit %d", len(lines), tc.height)
			}
			for i, line := range lines {
				if w := ansi.StringWidth(line); w != tc.width {
					t.Fatalf("line %d width %d != expected %d: %q", i, w, tc.width, ansi.Strip(line))
				}
			}
		})
	}
}

func assertEveryCellHasBackground(t *testing.T, row string, expectedWidth int, allowedBgs map[string]bool) {
	t.Helper()
	if got := ansi.StringWidth(row); got != expectedWidth {
		t.Fatalf("row width = %d, want %d; row=%q", got, expectedWidth, row)
	}
	activeBg := ""
	cellIdx := 0
	for i := 0; i < len(row); {
		if row[i] == 0x1b && i+1 < len(row) && row[i+1] == '[' {
			end := i + 2
			for end < len(row) && (row[end] < 0x40 || row[end] > 0x7e) {
				end++
			}
			if end < len(row) && row[end] == 'm' {
				params := row[i+2 : end]
				if params == "" || params == "0" {
					activeBg = ""
				} else {
					parts := strings.Split(params, ";")
					for p := 0; p < len(parts); p++ {
						if parts[p] == "0" || parts[p] == "49" {
							activeBg = ""
						} else if parts[p] == "48" && p+4 < len(parts) && parts[p+1] == "2" {
							activeBg = strings.Join(parts[p:p+5], ";")
							p += 4
						}
					}
				}
				i = end + 1
				continue
			}
		}
		if !allowedBgs[activeBg] {
			t.Fatalf("unstyled or unexpected background %q at cell %d (byte %d, char %q) in row %q", activeBg, cellIdx, i, row[i], row)
		}
		// Advance by one UTF-8 rune.
		_, size := utf8DecodeRuneInString(row[i:])
		i += size
		cellIdx++
	}
}

func utf8DecodeRuneInString(s string) (rune, int) {
	for _, r := range s {
		return r, len(string(r))
	}
	return 0, 1
}

func TestModelSelectorSearchRowHasNoUnstyledCells(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	searchAllowed := map[string]bool{
		"48;2;42;46;56":    true, // #2A2E38 search field bg
		"48;2;226;232;240": true, // #E2E8F0 cursor bg
	}

	options := []agent.SelectionOption{
		{ID: "anth-sonnet", Label: "claude-sonnet-4", Description: "Anthropic"},
		{ID: "oai-gpt4", Label: "gpt-4o", Description: "OpenAI"},
	}

	t.Run("search hidden when empty and styled when typed", func(t *testing.T) {
		model := NewModelSelectorModel(options)
		innerWidth := model.Width - modelSelectorHorizontalPadding*2
		innerRow := model.renderSearchRow(innerWidth)
		assertEveryCellHasBackground(t, innerRow, innerWidth, searchAllowed)

		// Empty query hides the search row.
		if strings.Contains(model.View(), "48;2;42;46;56") {
			t.Fatalf("expected empty search row to be hidden in View()")
		}

		// Typing reveals the search row with transparent separator rows.
		model = typeKeys(model, "c")
		lines := strings.Split(model.View(), "\n")
		blankRow := strings.Repeat(" ", model.Width)
		searchIdx := -1
		for i, line := range lines {
			if strings.Contains(line, "48;2;42;46;56") {
				searchIdx = i
			}
		}
		if searchIdx <= 0 || searchIdx >= len(lines)-1 {
			t.Fatalf("search row not found at expected position (idx=%d)", searchIdx)
		}
		if lines[searchIdx-1] != blankRow || lines[searchIdx+1] != blankRow {
			t.Fatalf("expected transparent separator rows around search row")
		}
	})

	t.Run("typed query with trailing spaces", func(t *testing.T) {
		model := NewModelSelectorModel(options)
		model = typeKeys(model, "claude   ")
		innerWidth := model.Width - modelSelectorHorizontalPadding*2
		innerRow := model.renderSearchRow(innerWidth)
		assertEveryCellHasBackground(t, innerRow, innerWidth, searchAllowed)
		if !strings.Contains(ansi.Strip(innerRow), "claude   ") {
			t.Fatalf("expected typed query with trailing spaces in search row, got %q", ansi.Strip(innerRow))
		}
	})

	t.Run("blurred state", func(t *testing.T) {
		model := NewModelSelectorModel(options)
		model.Blur()
		innerWidth := model.Width - modelSelectorHorizontalPadding*2
		innerRow := model.renderSearchRow(innerWidth)
		assertEveryCellHasBackground(t, innerRow, innerWidth, map[string]bool{"48;2;42;46;56": true})
	})

	t.Run("narrow inner width", func(t *testing.T) {
		model := NewModelSelectorModel(options)
		for _, w := range []int{1, 2, 3, 5} {
			innerRow := model.renderSearchRow(w)
			assertEveryCellHasBackground(t, innerRow, w, searchAllowed)
		}
	})
}

func TestModelSelectorSearchMatchHighlighting(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	unfocusedMatchStyle := lipgloss.NewStyle().
		Foreground(lipgloss.Color("#5EEAD4")).
		Bold(true)
	highlightedMatchStyle := lipgloss.NewStyle().
		Background(lipgloss.Color("#E2E8F0")).
		Foreground(lipgloss.Color("#0F766E")).
		Bold(true)

	options := []agent.SelectionOption{
		{ID: "anth-sonnet", Label: "claude-sonnet-4", Description: "Anthropic", Selected: true},
		{ID: "anth-haiku", Label: "claude-haiku-3", Description: "Anthropic"},
	}

	t.Run("empty query has no match highlighting", func(t *testing.T) {
		model := NewModelSelectorModel(options)
		view := model.View()
		if strings.Contains(view, "38;2;94;234;212") || strings.Contains(view, "38;2;15;118;110") {
			t.Fatalf("expected no match highlight colors when query is empty, got:\n%q", view)
		}
	})

	t.Run("multi-token query highlights label and description on both unfocused and highlighted rows", func(t *testing.T) {
		model := NewModelSelectorModel(options)
		model = typeKeys(model, "CLAUDE anth")
		lines := strings.Split(model.View(), "\n")

		foundHighlighted := false
		foundUnfocused := false
		for _, line := range lines {
			if w := ansi.StringWidth(line); w != model.Width {
				t.Fatalf("row width %d != %d: %q", w, model.Width, ansi.Strip(line))
			}
			plain := ansi.Strip(line)
			if strings.Contains(plain, "claude-sonnet-4 *") && strings.Contains(plain, "Anthropic") {
				foundHighlighted = true
				if !strings.Contains(line, highlightedMatchStyle.Render("claude")) {
					t.Fatalf("highlighted row missing #0F766E bold match on label %q: %q", "claude", line)
				}
				if !strings.Contains(line, highlightedMatchStyle.Render("Anth")) {
					t.Fatalf("highlighted row missing #0F766E bold match on description %q: %q", "Anth", line)
				}
			}
			if strings.Contains(plain, "claude-haiku-3") && strings.Contains(plain, "Anthropic") {
				foundUnfocused = true
				if !strings.Contains(line, unfocusedMatchStyle.Render("claude")) {
					t.Fatalf("unfocused row missing #5EEAD4 bold match on label %q: %q", "claude", line)
				}
				if !strings.Contains(line, unfocusedMatchStyle.Render("Anth")) {
					t.Fatalf("unfocused row missing #5EEAD4 bold match on description %q: %q", "Anth", line)
				}
			}
		}
		if !foundHighlighted || !foundUnfocused {
			t.Fatalf("missing expected option rows: highlighted=%t unfocused=%t\n%s", foundHighlighted, foundUnfocused, ansi.Strip(model.View()))
		}
	})

	t.Run("overlapping tokens merge cleanly and preserve Unicode", func(t *testing.T) {
		baseStyle := lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Foreground(lipgloss.Color("#E2E8F0"))
		got := renderHighlightedText("Claude-模型-Sonnet", []string{"clau", "aude", "模型"}, baseStyle, unfocusedMatchStyle)
		want := unfocusedMatchStyle.Render("Claude") + baseStyle.Render("-") + unfocusedMatchStyle.Render("模型") + baseStyle.Render("-Sonnet")
		if got != want {
			t.Fatalf("renderHighlightedText mismatch:\ngot:  %q\nwant: %q", got, want)
		}
		if ansi.Strip(got) != "Claude-模型-Sonnet" {
			t.Fatalf("stripped text changed: %q", ansi.Strip(got))
		}
	})

	t.Run("active marker is excluded from match highlighting", func(t *testing.T) {
		entry := agent.SelectionOption{ID: "beta", Label: "beta", Description: "Remote", Selected: true}
		row := renderModelSelectorOptionRow(entry, 12, 10, 22, false, []string{"*"})
		if ansi.StringWidth(row) != 22 {
			t.Fatalf("row width = %d, want 22", ansi.StringWidth(row))
		}
		if strings.Contains(row, "38;2;94;234;212") {
			t.Fatalf("active marker ' *' should not be highlighted: %q", row)
		}
	})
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
	single.SetSize(160, 500)
	if single.Width != 160 || single.Height != modelSelectorMaxHeight {
		t.Fatalf("expected full width 160 and height capped at %d, got %dx%d", modelSelectorMaxHeight, single.Width, single.Height)
	}
}

func TestModelSelectorInspectDetailPage(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	options := []agent.SelectionOption{
		{ID: "opt-1", Label: "qwen3-1m", Description: "Local Router", ProviderKey: "llama", ModelID: "qwen3-1m", Selected: true},
		{ID: "opt-2", Label: "gpt-5", Description: "OpenAI", ProviderKey: "openai", ModelID: "gpt-5"},
	}
	model := NewModelSelectorModel(options)
	model.Title = "Select model"
	model.InspectEnabled = true
	model.SetSize(120, 12)

	// List footer advertises → info.
	if got := ansi.Strip(model.View()); !strings.Contains(got, "→ info") {
		t.Fatalf("list footer missing → info:\n%s", got)
	}

	// Typing filter text, moving cursor left inside query -> right arrow moves cursor instead of opening detail view.
	model = typeKeys(model, "qwen")
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyLeft})
	model, midCmd := model.Update(tea.KeyMsg{Type: tea.KeyRight})
	if model.IsInspecting() {
		t.Fatalf("right arrow mid-search should move cursor, not open inspect view")
	}
	if midCmd != nil {
		if _, isInspect := midCmd().(ModelSelectorInspectMsg); isInspect {
			t.Fatalf("right arrow mid-search should not emit ModelSelectorInspectMsg")
		}
	}

	// Now cursor is at end of search text -> right arrow opens detail view and emits ModelSelectorInspectMsg.
	model, inspectCmd := model.Update(tea.KeyMsg{Type: tea.KeyRight})
	if !model.IsInspecting() || inspectCmd == nil {
		t.Fatal("right arrow at end of search did not open inspect view")
	}
	inspectMsg, ok := inspectCmd().(ModelSelectorInspectMsg)
	if !ok || inspectMsg.OptionID != "opt-1" || inspectMsg.ProviderKey != "llama" || inspectMsg.ModelID != "qwen3-1m" {
		t.Fatalf("unexpected inspect msg: %+v", inspectMsg)
	}

	// Loading view renders loading message and back footer.
	loadingView := ansi.Strip(model.View())
	if !strings.Contains(loadingView, "Model info · qwen3-1m *") || !strings.Contains(loadingView, "Loading model information...") || !strings.Contains(loadingView, "←/esc back") {
		t.Fatalf("unexpected loading inspect view:\n%s", loadingView)
	}

	// Populate details and verify formatted metadata, scrolling, and width safety.
	model.SetInspectDetails("opt-1", agent.ModelDetails{
		ProviderKey:  "llama",
		ProviderName: "Local Router",
		ProviderType: "llama-server",
		ModelID:      "qwen3-1m",
		ContextSize:  1048576,
		Attributes: map[string]any{
			"status":      "loaded",
			"model_path":  "/models/qwen3.gguf",
			"total_slots": 4,
			"args":        []string{"--ctx-size", "1048576"},
		},
	})
	loadedView := ansi.Strip(model.View())
	for _, want := range []string{"Model: qwen3-1m", "Provider: Local Router (llama-server)", "Context: 1,048,576 tokens (1.0M)", "status: loaded", "total_slots: 4"} {
		if !strings.Contains(loadedView, want) {
			t.Errorf("detail view missing %q:\n%s", want, loadedView)
		}
	}

	// Width safety across narrow (40) and wide (160) terminals.
	for _, w := range []int{40, 160} {
		model.SetSize(w, 10)
		for i, line := range strings.Split(model.View(), "\n") {
			if lw := ansi.StringWidth(line); lw > w {
				t.Fatalf("detail view width=%d row %d exceeded width (%d): %q", w, i, lw, line)
			}
		}
	}

	// Typing keys in detail view does NOT mutate search text.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}})
	// Scrolling works without panic.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})

	// Enter from detail view selects the inspected model.
	_, enterCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if enterCmd == nil {
		t.Fatal("enter in detail view returned nil cmd")
	}
	if sel, ok := enterCmd().(ModelSelectorSelectedMsg); !ok || sel.OptionID != "opt-1" {
		t.Fatalf("enter in detail view returned %T %+v, want opt-1", enterCmd(), sel)
	}

	// Left / Esc exits detail view back to list preserving filter "qwen".
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if model.IsInspecting() {
		t.Fatal("left arrow did not exit detail view")
	}
	if model.searchInput.Value() != "qwen" {
		t.Fatalf("filter text changed after returning from detail view: %q", model.searchInput.Value())
	}

	// Re-open and exit with Esc (must return to list, NOT close selector).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRight})
	model, escCmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.IsInspecting() || escCmd != nil {
		t.Fatalf("esc in detail view should return to list without canceling selector: inspecting=%t cmd=%v", model.IsInspecting(), escCmd)
	}
}

func TestModelSelectorInspectRendersCatalogMetadata(t *testing.T) {
	model := NewModelSelectorModel([]agent.SelectionOption{
		{
			ID:          "opt-1",
			Label:       "Qwen4 35B A3B [UD_IQ3_XXS]",
			Description: "local · UD_IQ3_XXS · unsloth",
			ProviderKey: "local",
			ModelID:     "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
		},
	})
	model.InspectEnabled = true
	model.SetSize(100, 14)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRight})

	// Enriched details render Name, Family, and Tags.
	model.SetInspectDetails("opt-1", agent.ModelDetails{
		ProviderKey:  "local",
		ProviderName: "local",
		ProviderType: "llama-server",
		ModelID:      "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
		DisplayName:  "Qwen4 35B A3B",
		Family:       "qwen4",
		Tags: map[string]string{
			"uncensored": "true",
			"vendor":     "unsloth",
			"quant":      "UD_IQ3_XXS",
		},
		ContextSize: 262144,
	})
	enriched := ansi.Strip(strings.Join(model.inspectBodyLines(90), "\n"))
	for _, want := range []string{
		"Name: Qwen4 35B A3B",
		"Model: unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
		"Family: qwen4",
		"Tags: UD_IQ3_XXS · unsloth · uncensored",
	} {
		if !strings.Contains(enriched, want) {
			t.Errorf("enriched inspectBodyLines missing %q:\n%s", want, enriched)
		}
	}

	// Unenriched details omit Name, Family, and Tags cleanly.
	model.SetInspectDetails("opt-1", agent.ModelDetails{
		ProviderKey:  "openai",
		ProviderName: "OpenAI",
		ModelID:      "gpt-4o",
	})
	plain := ansi.Strip(strings.Join(model.inspectBodyLines(90), "\n"))
	for _, forbidden := range []string{"Name:", "Family:", "Tags:"} {
		if strings.Contains(plain, forbidden) {
			t.Errorf("plain inspectBodyLines unexpectedly contained %q:\n%s", forbidden, plain)
		}
	}
}
