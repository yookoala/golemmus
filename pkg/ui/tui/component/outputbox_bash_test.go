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

	// Arrow Down selects the widget.
	box, cmd := box.Update(tea.KeyMsg{Type: tea.KeyDown})
	if cmd != nil {
		t.Fatalf("expected nil cmd on selection move")
	}
	if box.SelectedItemID == "" {
		t.Fatalf("expected bash widget to be selected after KeyDown")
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
