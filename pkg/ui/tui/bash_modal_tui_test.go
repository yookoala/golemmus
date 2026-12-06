package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type bashFlowTestClient struct {
	*browserFlowTestClient
	backgroundBashCalled bool
	terminatedJobID      string
}

func (c *bashFlowTestClient) BackgroundSubagents() bool { return false }

func (c *bashFlowTestClient) BackgroundBash() bool {
	c.backgroundBashCalled = true
	return true
}

func (c *bashFlowTestClient) BashJobTerminate(jobID, callID string) error {
	c.terminatedJobID = jobID
	return nil
}

func TestBasicStateModel_CtrlOFocusToggleCtrlBAndBashModalFlow(t *testing.T) {
	client := &bashFlowTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.Initialized = true
	model.ViewWidth, model.ViewHeight = 120, 36
	model.resize(120, 36)

	// Add a bash tool invocation to the transcript.
	model.OutputBox.AppendUserMessage("run it", "model-a", "provider-a")
	_ = model.OutputBox.AppendEvent(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
	})
	_ = model.OutputBox.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-b1",
			Name:      "bash",
			Arguments: `{"command":"echo live-out","description":"Live job","background":true}`,
			Intent:    "Run background bash command: Live job",
			State:     agent.ToolCallStateStarted,
		},
	})
	_ = model.OutputBox.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-b1",
			Name:      "bash",
			Arguments: `{"command":"echo live-out","description":"Live job","background":true}`,
			Intent:    "Run background bash command: Live job",
			Result:    `{"status":"success","job_id":"bash-99","state":"running","background":true}`,
			State:     agent.ToolCallStateSucceeded,
			BashJobID: "bash-99",
			BashState: "running",
		},
	})

	// Deliver live EventKindBash (running background job).
	evCh := make(chan *agent.Event, 4)
	updated, _ := model.Update(agentEventMsg{
		events: evCh,
		event: &agent.Event{
			Kind: agent.EventKindBash,
			Bash: &agent.BashEvent{
				JobID:       "bash-99",
				CallID:      "call-b1",
				Command:     "echo live-out",
				Description: "Live job",
				Background:  true,
				State:       "running",
				StartedAt:   time.Now(),
				Reset:       true,
				Chunks:      []agent.BashEventChunk{{Seq: 0, Stream: "stdout", Data: "live-out\n"}},
			},
		},
	})
	model = updated.(BasicStateModel)

	// Sidebar shows running background bash count.
	if model.Sidebar.BgBashCount != 1 {
		t.Fatalf("Sidebar.BgBashCount = %d, want 1", model.Sidebar.BgBashCount)
	}
	if !strings.Contains(ansi.Strip(model.Sidebar.View()), "1 running") {
		t.Fatalf("expected sidebar to show '1 running' for BG BASH")
	}

	// Tab in FocusInputBox still keeps focus in FocusInputBox.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox {
		t.Fatalf("Tab should keep focus in FocusInputBox, got %v", model.Focus)
	}

	// Ctrl+B while receiving falls back to BackgroundBash().
	model.Receiving = true
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	model = updated.(BasicStateModel)
	if !client.backgroundBashCalled {
		t.Fatal("expected Ctrl+B while receiving to invoke BackgroundBash()")
	}
	model.Receiving = false

	// Ctrl+O toggles focus to FocusOutputBox and selects the last widget.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	model = updated.(BasicStateModel)
	if model.Focus != FocusOutputBox {
		t.Fatalf("Focus after Ctrl+O = %v, want FocusOutputBox", model.Focus)
	}
	if model.OutputBox.SelectedItemID == "" {
		t.Fatal("expected last widget to be selected when entering FocusOutputBox")
	}

	// Press Enter in FocusOutputBox -> emits OpenBashModalMsg -> opens BashModal in Monitor mode.
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected OpenBashModalMsg cmd on Enter")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if !model.BashModalVisible || model.Focus != FocusBashModal {
		t.Fatalf("expected BashModalVisible=true and FocusBashModal, got visible=%v focus=%v", model.BashModalVisible, model.Focus)
	}
	if model.BashModal.Mode != component.BashModalModeMonitor {
		t.Fatalf("BashModal.Mode = %q, want monitor", model.BashModal.Mode)
	}
	if !strings.Contains(ansi.Strip(model.View()), "live-out") {
		t.Fatalf("expected modal overlay to render live-out")
	}

	// Press x then y as controller -> calls BashJobTerminate.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	model = updated.(BasicStateModel)
	updated, termCmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	model = updated.(BasicStateModel)
	if termCmd == nil {
		t.Fatal("expected terminate cmd on 'y'")
	}
	updated, rpcCmd := model.Update(termCmd())
	model = updated.(BasicStateModel)
	if rpcCmd == nil {
		t.Fatal("expected rpc cmd from BashModalTerminateMsg")
	}
	_ = rpcCmd()
	if client.terminatedJobID != "bash-99" {
		t.Fatalf("terminatedJobID = %q, want bash-99", client.terminatedJobID)
	}

	// Deliver terminal EventKindBash -> modal transitions in-place to Review mode.
	exitCode := 0
	finished := time.Now()
	updated, _ = model.Update(agentEventMsg{
		events: evCh,
		event: &agent.Event{
			Kind: agent.EventKindBash,
			Bash: &agent.BashEvent{
				JobID:      "bash-99",
				CallID:     "call-b1",
				State:      "succeeded",
				ExitCode:   &exitCode,
				FinishedAt: &finished,
			},
		},
	})
	model = updated.(BasicStateModel)
	if model.BashModal.Mode != component.BashModalModeReview {
		t.Fatalf("BashModal.Mode after finish = %q, want review", model.BashModal.Mode)
	}
	if model.Sidebar.BgBashCount != 0 {
		t.Fatalf("Sidebar.BgBashCount after finish = %d, want 0", model.Sidebar.BgBashCount)
	}

	// Esc closes BashModal back to FocusOutputBox, then Esc returns to FocusInputBox.
	updated, closeCmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if closeCmd != nil {
		updated, _ = model.Update(closeCmd())
		model = updated.(BasicStateModel)
	}
	if model.BashModalVisible || model.Focus != FocusOutputBox {
		t.Fatalf("expected modal closed and FocusOutputBox restored, got visible=%v focus=%v", model.BashModalVisible, model.Focus)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox {
		t.Fatalf("expected Esc in FocusOutputBox to return to FocusInputBox, got %v", model.Focus)
	}
}
