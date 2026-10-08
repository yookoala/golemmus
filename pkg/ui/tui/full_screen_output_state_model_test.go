package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestFullScreenOutputWrapsContentAndReturnsToBasic(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 80
	model.ViewHeight = 5
	model.SetInput("unsent draft")
	model.OutputBox.AppendUserMessage(strings.Repeat("copyable output ", 8))
	model.resize(model.ViewWidth, model.ViewHeight)

	updated, command := model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	full, ok := updated.(FullScreenOutputStateModel)
	if !ok || command != nil {
		t.Fatalf("Ctrl+F = %T command:%t, want full-screen model and no command", updated, command != nil)
	}
	if !strings.Contains(full.OutputBox.Content, "\n") {
		t.Fatalf("full-screen output was not application-wrapped: %q", full.OutputBox.Content)
	}
	for row, line := range strings.Split(ansi.Strip(full.View()), "\n") {
		if width := ansi.StringWidth(line); width > full.ViewWidth {
			t.Errorf("view row %d width = %d, want at most %d: %q", row, width, full.ViewWidth, line)
		}
	}
	if !strings.Contains(ansi.Strip(full.View()), "Ready") || !strings.Contains(ansi.Strip(full.View()), "Esc/q/^C back") {
		t.Fatalf("full-screen status bar missing: %q", full.View())
	}

	updated, command = full.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	returned, ok := updated.(BasicStateModel)
	if !ok || command != nil {
		t.Fatalf("Ctrl+C = %T command:%t, want basic model and no command", updated, command != nil)
	}
	if returned.InputBox.Value() != "unsent draft" || returned.PromptDraft != "unsent draft" {
		t.Fatalf("return lost draft: widget=%q shared=%q", returned.InputBox.Value(), returned.PromptDraft)
	}
}

func TestFullScreenOutputScrollsAndTracksSharedStatus(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 80
	model.ViewHeight = 4
	for index := 0; index < 8; index++ {
		model.OutputBox.AppendUserMessage(strings.Repeat("output ", 20))
	}
	model.resize(model.ViewWidth, model.ViewHeight)
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)

	updated, _ := full.Update(tea.KeyMsg{Type: tea.KeyHome})
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.Viewport.YOffset != 0 || !strings.Contains(ansi.Strip(full.View()), "0%") {
		t.Fatalf("home did not reach top: offset=%d view=%q", full.OutputBox.Viewport.YOffset, full.View())
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyEnd})
	full = updated.(FullScreenOutputStateModel)
	if !full.OutputBox.Viewport.AtBottom() || !strings.Contains(ansi.Strip(full.View()), "100%") {
		t.Fatalf("end did not reach bottom: offset=%d view=%q", full.OutputBox.Viewport.YOffset, full.View())
	}

	updated, _ = full.Update(agentEventMsg{event: &agent.Event{
		Phase:   agent.TurnPhaseStreamingText,
		Content: "latest token",
	}})
	full = updated.(FullScreenOutputStateModel)
	if full.LatestToken != "latest token" || !strings.Contains(ansi.Strip(full.View()), "Streaming [latest token]") {
		t.Fatalf("streaming status/token was not retained: state=%q view=%q", full.LatestToken, full.View())
	}
	updated, command := full.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	full = updated.(FullScreenOutputStateModel)
	if !full.MouseMode || command == nil || !strings.Contains(ansi.Strip(full.View()), "Mouse: On ^P") {
		t.Fatalf("Ctrl+P did not update shared mouse state: mouse=%t command:%t view=%q", full.MouseMode, command != nil, full.View())
	}
}

func TestFullScreenOutputReturnsToSelectorForSelectionRequest(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 80
	model.ViewHeight = 24
	events := make(chan *agent.Event, 1)
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	selection := &agent.SelectionRequest{
		Name:        agent.CommandModel,
		CommandID:   "model-request",
		Title:       "Select model",
		Options:     []agent.SelectionOption{{ID: "model-a", Label: "Model A"}},
		Cancellable: true,
	}

	updated, command := full.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: selection}, events: events})
	returned, ok := updated.(BasicStateModel)
	if !ok || command == nil {
		t.Fatalf("selection event = %T command:%t, want basic selector and stream-read command", updated, command != nil)
	}
	if !returned.ModelSelectorVisible || returned.Selection == nil || returned.Selection.CommandID != selection.CommandID || returned.ModelSelector.Title != selection.Title || returned.Focus != FocusModelSelector {
		t.Fatalf("selection was not restored to basic mode: %+v", returned)
	}

	events <- &agent.Event{TurnID: "selection-turn", Phase: agent.TurnPhaseStreamingText, Content: "continued stream"}
	next, ok := command().(agentEventMsg)
	if !ok || next.event == nil || next.event.Content != "continued stream" {
		t.Fatalf("selection continuation = %#v, want next stream event", command())
	}
	updated, _ = returned.Update(next)
	returned = updated.(BasicStateModel)
	if returned.LatestToken != "continued stream" || !strings.Contains(returned.OutputBox.Content, "continued stream") {
		t.Fatalf("continued stream was lost after selection return: token=%q output=%q", returned.LatestToken, returned.OutputBox.Content)
	}
}
