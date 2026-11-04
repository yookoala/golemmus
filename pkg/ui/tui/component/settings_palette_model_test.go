package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func TestSettingsPaletteRendersBorderlessUniformBackgroundAndSingleRowHighlight(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	palette := NewSettingsPaletteModel([]SettingsPaletteItem{
		{Key: SettingKeyEnterMode, Label: "Enter Key Mode", Value: "Enter submits"},
		{Key: SettingKeyReasoningOutput, Label: "Reasoning Output", Value: "Expanded"},
		{Key: SettingKeySidebarVisible, Label: "Sidebar", Value: "Shown"},
	})
	view := palette.View()
	for _, borderRune := range []string{"╭", "╮", "╰", "╯", "│", "─"} {
		if strings.Contains(view, borderRune) {
			t.Fatalf("settings palette must not use ASCII/rounded border rune %q: %q", borderRune, view)
		}
	}

	lines := strings.Split(view, "\n")
	highlightedRows := 0
	for _, line := range lines {
		// #E2E8F0 light highlight background: 48;2;226;232;240
		if strings.Contains(line, "48;2;226;232;240") {
			highlightedRows++
			if strings.Count(line, "48;2;226;232;240") < 2 {
				t.Fatalf("highlighted label and value segments must both retain their background: %q", line)
			}
			if !strings.Contains(ansi.Strip(line), "Enter Key Mode") {
				t.Fatalf("unexpected highlighted row content: %q", ansi.Strip(line))
			}
		} else if !strings.Contains(line, "48;2;28;30;36") {
			t.Fatalf("non-highlighted row missing uniform #1C1E24 dark grey background: %q", line)
		} else if strings.Count(line, "48;2;28;30;36") < 2 {
			t.Fatalf("unfocused label and value segments must both retain their background: %q", line)
		}
	}
	if highlightedRows != 1 {
		t.Fatalf("expected exactly 1 highlighted row for focused item, got %d", highlightedRows)
	}

	updated, cmd := palette.Update(tea.KeyMsg{Type: tea.KeyDown})
	if updated.Selected != 1 || cmd != nil {
		t.Fatalf("expected Down to select index 1, got %d", updated.Selected)
	}
	_, toggleCmd := updated.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if toggleCmd == nil {
		t.Fatal("expected Enter on setting item to emit SettingsPaletteToggleMsg")
	}
	msg, ok := toggleCmd().(SettingsPaletteToggleMsg)
	if !ok || msg.Key != SettingKeyReasoningOutput {
		t.Fatalf("expected SettingsPaletteToggleMsg for %q, got %#v", SettingKeyReasoningOutput, toggleCmd())
	}
}
