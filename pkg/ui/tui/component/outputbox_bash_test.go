package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestOutputBox_BashWidgetOpensModalAndSupportsArrowNavigation(t *testing.T) {
	box := NewOutputBoxModel()
	box.SetSize(80, 20)
	box.AppendUserMessage("run bash", "model-a", "provider-a")
	_ = box.AppendEvent(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-bash-1",
			Name:      "bash",
			Arguments: `{"command":"echo SECRET_RAW_CMD","description":"Greet user","background":true}`,
			Intent:    "Run background bash command: Greet user",
			State:     agent.ToolCallStateStarted,
		},
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-bash-1",
			Name:      "bash",
			Arguments: `{"command":"echo SECRET_RAW_CMD","description":"Greet user","background":true}`,
			Intent:    "Run background bash command: Greet user",
			Result:    `{"status":"success","job_id":"bash-42","state":"running","background":true}`,
			State:     agent.ToolCallStateSucceeded,
			BashJobID: "bash-42",
			BashState: "running",
		},
	})

	box.SetBashStates(map[string]BashWidgetStatus{
		"call-bash-1": {JobID: "bash-42", State: "running", Background: true},
	})

	rendered := ansi.Strip(box.View())
	if !strings.Contains(rendered, "Run background bash command: Greet user") || !strings.Contains(rendered, "[bg running]") {
		t.Fatalf("expected compact running bg bash widget, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "SECRET_RAW_CMD") {
		t.Fatalf("raw bash command must not leak inline into transcript:\n%s", rendered)
	}

	// Focus the bash widget via Arrow Down (line-by-line from user message to bash widget).
	var cmd tea.Cmd
	for i := 0; i < 12; i++ {
		box, cmd = box.Update(tea.KeyMsg{Type: tea.KeyDown})
		if cmd != nil {
			t.Fatalf("expected nil cmd on focus move")
		}
		if strings.Contains(box.FocusedItemID(), "tool") {
			break
		}
	}
	if !strings.Contains(box.FocusedItemID(), "tool") {
		t.Fatalf("expected bash widget to be focused after KeyDown, got %q", box.FocusedItemID())
	}

	// Enter emits OpenBashModalMsg and does NOT expand raw JSON inline.
	box, cmd = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected OpenBashModalMsg cmd on Enter")
	}
	openMsg, ok := cmd().(OpenBashModalMsg)
	if !ok {
		t.Fatalf("cmd() = %T, want OpenBashModalMsg", cmd())
	}
	if openMsg.CallID != "call-bash-1" || openMsg.JobID != "bash-42" {
		t.Fatalf("unexpected OpenBashModalMsg: %+v", openMsg)
	}
	if strings.Contains(ansi.Strip(box.View()), "SECRET_RAW_CMD") {
		t.Fatalf("raw bash command must never expand inline after Enter")
	}
}

func TestOutputBox_GroupedBashCallsReflectLiveRunningAndFailedStates(t *testing.T) {
	box := NewOutputBoxModel()
	box.SetSize(80, 20)
	box.AppendUserMessage("run two bash commands", "model-a", "provider-a")
	_ = box.AppendEvent(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
	})
	for _, callID := range []string{"call-g1", "call-g2"} {
		_ = box.AppendEvent(&agent.Event{
			TurnID:       "turn-1",
			GenerationID: "gen-1",
			ToolCall: &agent.ToolCallEvent{
				CallID:    callID,
				Name:      "bash",
				Arguments: `{"command":"echo hi","background":true}`,
				Intent:    "Run background bash command",
				State:     agent.ToolCallStateStarted,
			},
		})
		_ = box.AppendEvent(&agent.Event{
			TurnID:       "turn-1",
			GenerationID: "gen-1",
			ToolCall: &agent.ToolCallEvent{
				CallID:    callID,
				Name:      "bash",
				Arguments: `{"command":"echo hi","background":true}`,
				Intent:    "Run background bash command",
				Result:    `{"status":"success","state":"running","background":true}`,
				State:     agent.ToolCallStateSucceeded,
			},
		})
	}

	// One background bash is still running -> group header should say "Running 2 commands".
	box.SetBashStates(map[string]BashWidgetStatus{
		"call-g1": {JobID: "bash-1", State: "succeeded", Background: true},
		"call-g2": {JobID: "bash-2", State: "running", Background: true},
	})
	runningView := ansi.Strip(box.View())
	if !strings.Contains(runningView, "Running 2 commands") {
		t.Fatalf("expected grouped header 'Running 2 commands', got:\n%s", runningView)
	}

	// Background bash fails -> group header should say "Ran 2 commands (1 failed)".
	exitCode := 2
	box.SetBashStates(map[string]BashWidgetStatus{
		"call-g1": {JobID: "bash-1", State: "succeeded", Background: true},
		"call-g2": {JobID: "bash-2", State: "failed", Background: true, ExitCode: &exitCode},
	})
	failedView := ansi.Strip(box.View())
	if !strings.Contains(failedView, "Ran 2 commands (1 failed)") {
		t.Fatalf("expected grouped header 'Ran 2 commands (1 failed)', got:\n%s", failedView)
	}
}
