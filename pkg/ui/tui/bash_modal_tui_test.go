package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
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

	// Footer bar shows running background bash count.
	if model.runningBackgroundBashCount() != 1 {
		t.Fatalf("runningBackgroundBashCount() = %d, want 1", model.runningBackgroundBashCount())
	}
	if !strings.Contains(ansi.Strip(model.footerBarView(model.ViewWidth)), "bg: 1 bash") {
		t.Fatalf("expected footer to show 'bg: 1 bash', got %q", ansi.Strip(model.footerBarView(model.ViewWidth)))
	}

	// Tab and retired Ctrl+O keep focus in FocusInputBox.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox {
		t.Fatalf("Tab should keep focus in FocusInputBox, got %v", model.Focus)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox {
		t.Fatalf("retired Ctrl+O should keep focus in FocusInputBox, got %v", model.Focus)
	}

	// Ctrl+B while receiving falls back to BackgroundBash() asynchronously for hub clients.
	model.Receiving = true
	updated, bgCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	model = updated.(BasicStateModel)
	if client.backgroundBashCalled {
		t.Fatal("expected Ctrl+B on hub client to dispatch BackgroundBash() asynchronously, not synchronously in Update")
	}
	if bgCmd == nil {
		t.Fatal("expected Ctrl+B while receiving on hub client to return an async tea.Cmd")
	}
	for _, msg := range collectBatchMsgs(bgCmd) {
		updated, _ = model.Update(msg)
		model = updated.(BasicStateModel)
	}
	if !client.backgroundBashCalled {
		t.Fatal("expected Ctrl+B while receiving to invoke BackgroundBash()")
	}
	model.Receiving = false

	// Ctrl+F enters Focus Mode with last row (bash widget) focused.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+F did not enter Focus Mode, got %T", updated)
	}
	if fs.OutputBox.FocusedItemID() == "" {
		t.Fatal("expected last row to be focused when entering Focus Mode")
	}

	// Press Enter in Focus Mode -> expands inline bash widget (no popup, no capture).
	bashItemID := fs.OutputBox.FocusedItemID()
	updated, cmd := fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if cmd != nil {
		t.Fatalf("expected inline bash expansion (no modal cmd), got %T", cmd())
	}
	if !fs.OutputBox.ExpandedItems[bashItemID] || fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("expected inline bash widget expanded without capture, got expanded=%v captured=%q", fs.OutputBox.ExpandedItems[bashItemID], fs.OutputBox.CapturedItemID)
	}
	if !strings.Contains(ansi.Strip(fs.View()), "live-out") {
		t.Fatalf("expected inline bash widget to render live-out")
	}

	// Move down onto the Bash action bar, select [Stop], press Enter -> confirm, then 'y' -> calls BashJobTerminate.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyDown})
	fs = updated.(FullScreenOutputStateModel)
	for fs.OutputBox.InlineBash[bashItemID].FocusedChip != 7 {
		updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
		fs = updated.(FullScreenOutputStateModel)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	updated, termCmd := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	fs = updated.(FullScreenOutputStateModel)
	if termCmd == nil {
		t.Fatal("expected terminate cmd on 'y'")
	}
	updated, rpcCmd := fs.Update(termCmd())
	fs = updated.(FullScreenOutputStateModel)
	if rpcCmd == nil {
		t.Fatal("expected rpc cmd from BashModalTerminateMsg")
	}
	_ = rpcCmd()
	if client.terminatedJobID != "bash-99" {
		t.Fatalf("terminatedJobID = %q, want bash-99", client.terminatedJobID)
	}

	// Deliver terminal EventKindBash -> inline bash widget updates in-place to succeeded state.
	exitCode := 0
	finished := time.Now()
	updated, _ = fs.Update(agentEventMsg{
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
	fs = updated.(FullScreenOutputStateModel)
	if fs.runningBackgroundBashCount() != 0 {
		t.Fatalf("runningBackgroundBashCount() after finish = %d, want 0", fs.runningBackgroundBashCount())
	}

	// Single Esc in Focus Mode returns immediately to BasicStateModel.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model, ok = updated.(BasicStateModel)
	if !ok || model.Focus != FocusInputBox {
		t.Fatalf("expected single Esc in Focus Mode to return to BasicStateModel, got %T", updated)
	}
}

func TestBasicStateModel_SubagentBashEventIgnoredOnPrimaryBashJobs(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth, model.ViewHeight = 120, 36
	model.resize(120, 36)

	evCh := make(chan *agent.Event, 2)
	updated, _ := model.Update(agentEventMsg{
		events: evCh,
		event: &agent.Event{
			Kind:       agent.EventKindBash,
			SubagentID: "sub-1",
			Bash: &agent.BashEvent{
				JobID:      "bash-sub-1",
				CallID:     "call-sub-1",
				Command:    "echo from-subagent",
				Background: true,
				State:      "running",
				StartedAt:  time.Now(),
				Reset:      true,
			},
		},
	})
	model = updated.(BasicStateModel)

	if len(model.BashJobs) != 0 {
		t.Fatalf("expected subagent EventKindBash to be ignored on primary BashJobs, got %+v", model.BashJobs)
	}
	if model.runningBackgroundBashCount() != 0 {
		t.Fatalf("expected runningBackgroundBashCount=0 for subagent bash event, got %d", model.runningBackgroundBashCount())
	}
}
