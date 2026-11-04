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
	if palette.Width != 52 || palette.Height != len(palette.Items)+2 {
		t.Fatalf("expected default palette size 52x%d, got %dx%d", len(palette.Items)+2, palette.Width, palette.Height)
	}
	view := palette.View()
	for _, borderRune := range []string{"╭", "╮", "╰", "╯", "│", "─"} {
		if strings.Contains(view, borderRune) {
			t.Fatalf("settings palette must not use ASCII/rounded border rune %q: %q", borderRune, view)
		}
	}

	lines := strings.Split(view, "\n")
	if len(lines) != len(palette.Items)+2 {
		t.Fatalf("expected %d rendered rows including vertical padding, got %d", len(palette.Items)+2, len(lines))
	}
	darkPad := lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Render("  ")
	for _, line := range []string{lines[0], lines[len(lines)-1]} {
		if ansi.Strip(line) != strings.Repeat(" ", palette.Width) || !strings.Contains(line, "48;2;28;30;36") {
			t.Fatalf("expected blank full-width #1C1E24 vertical padding row, got %q", line)
		}
	}
	highlightedRows := 0
	for _, line := range lines[1 : len(lines)-1] {
		if !strings.HasPrefix(line, darkPad) || !strings.HasSuffix(line, darkPad) {
			t.Fatalf("expected each item row to have 2-character #1C1E24 left and right padding: %q", line)
		}
		if ansi.StringWidth(ansi.Strip(line)) != palette.Width {
			t.Fatalf("expected item row width %d including padding, got %d: %q", palette.Width, ansi.StringWidth(ansi.Strip(line)), line)
		}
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
