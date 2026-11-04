package component

import (
	"strings"
	"testing"
)

func TestSidebarShowsMouseModeAndShortcut(t *testing.T) {
	model := NewSidebarModel()
	model.SetSize(24, 24)
	if view := model.View(); !strings.Contains(view, "MOUSE") || !strings.Contains(view, "Off · Ctrl+E") {
		t.Fatalf("mouse-off indicator missing: %q", view)
	}
	model.MouseMode = true
	if view := model.View(); !strings.Contains(view, "On · Ctrl+E") {
		t.Fatalf("mouse-on indicator missing: %q", view)
	}
}

func TestSidebarShowsActiveAgent(t *testing.T) {
	model := NewSidebarModel()
	model.AgentName = "planner"
	view := model.View()
	if !strings.Contains(view, "AGENT") || !strings.Contains(view, "planner") {
		t.Fatalf("active agent missing from sidebar: %q", view)
	}
}

func TestSidebarRendersSubagentSummary(t *testing.T) {
	model := NewSidebarModel()
	if model.SubagentSummary != "-" {
		t.Fatalf("default subagent summary = %q, want -", model.SubagentSummary)
	}
	model.SubagentSummary = "1 running · 2 done"
	view := model.View()
	if !strings.Contains(view, "SUBAGENTS") || !strings.Contains(view, "1 running · 2 done") {
		t.Fatalf("subagent summary missing from sidebar: %q", view)
	}
}

func TestSidebarSpinnerAdvancesOnlyWhileActive(t *testing.T) {
	model := NewSidebarModel()
	initialView := model.spinner.View()
	model.AdvanceSpinner()
	if got := model.spinner.View(); got != initialView {
		t.Fatalf("inactive spinner view = %q, want %q", got, initialView)
	}
	model.Active = true
	model.AdvanceSpinner()
	if got := model.spinner.View(); got == initialView {
		t.Fatalf("active spinner view = %q, want it to advance from %q", got, initialView)
	}
}

func TestSidebarTokenPeekCyclesColorsAndFormatsControlCharacters(t *testing.T) {
	model := NewSidebarModel()
	model.SetTokenPeek("first")
	firstColor := model.peekColor
	if model.peekToken != "first" {
		t.Fatalf("peek token = %q, want first", model.peekToken)
	}
	model.SetTokenPeek("\n")
	if model.peekToken != "\\n" {
		t.Fatalf("escaped peek token = %q, want \\n", model.peekToken)
	}
	if model.peekColor == firstColor {
		t.Fatal("new streamed token should use the next peek color")
	}
	model.SetTokenPeek("1234567890123456789")
	if model.peekToken != "123456789012345..." {
		t.Fatalf("long peek token = %q", model.peekToken)
	}
	model.SetSize(10, 20)
	if got := truncateTokenPeek(model.peekToken, model.Width-2); got != "12345..." {
		t.Fatalf("compact peek token = %q", got)
	}
}
