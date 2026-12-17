package component

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestOutputBoxPauseStateStopsSpinnerAndRendersPauseIcons(t *testing.T) {
	origProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(origProfile)

	conv := NewConversationModel()
	if err := conv.Transcript.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartTool("tool-bash-1", "turn-1", "gen-1", "call-bash-1", "bash", `{"command":"make test"}`, "Run tests"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartTool("tool-sub-1", "turn-1", "gen-1", "call-sub-1", "spawn_subagent", `{"prompt":"inspect"}`, "Inspect repo"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishTool("tool-sub-1", `{"subagent_id":"sub-1","status":"spawned"}`, "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	model := NewOutputBoxModelWithConversation(conv)
	model.SetSize(80, 20)
	model.SetLiveStatus("Waiting for model...")
	model.SetBashStates(map[string]BashWidgetStatus{
		"call-bash-1": {JobID: "job-1", State: "running", Background: true},
	})
	model.SetSubagentInfos(map[string]SubagentWidgetInfo{
		"sub-1": {SubagentID: "sub-1", Status: "running", Background: true},
	})

	// Active: spinner is active and advances.
	if !model.hasActiveSpinner() {
		t.Fatal("expected active spinner when running")
	}
	initialFrame := model.toolSpinner.View()
	model.AdvanceToolSpinner()
	if model.toolSpinner.View() == initialFrame {
		t.Fatal("expected spinner to advance while active")
	}

	// Pausing: spinner stays active and renders in yellow (#F59E0B).
	model.SetPauseState(agent.PauseStatePausing)
	if !model.hasActiveSpinner() {
		t.Fatal("expected active spinner while pausing")
	}
	if !strings.Contains(model.Content, "38;2;245;158;11") {
		t.Fatalf("expected yellow pausing spinner in OutputBox content: %q", model.Content)
	}

	// Paused: spinner stops completely and widgets render ⏸.
	model.SetPauseState(agent.PauseStatePaused)
	if model.hasActiveSpinner() {
		t.Fatal("expected hasActiveSpinner() == false when paused")
	}
	pausedFrame := model.toolSpinner.View()
	model.AdvanceToolSpinner()
	if model.toolSpinner.View() != pausedFrame {
		t.Fatal("expected AdvanceToolSpinner() to be a no-op when paused")
	}

	stripped := ansi.Strip(model.Content)
	for _, want := range []string{"⏸ Run tests", "⏸ Inspect repo", "⏸ Waiting for model..."} {
		if !strings.Contains(stripped, want) {
			t.Fatalf("paused OutputBox missing %q in:\n%s", want, stripped)
		}
	}
}
