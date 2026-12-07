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

	// Enter on Line 0 expands the bash widget inline (no modal, no capture).
	box.SetBashLiveData(map[string]BashModalData{
		"call-bash-1": {
			JobID:        "bash-42",
			CallID:       "call-bash-1",
			Command:      "echo SECRET_RAW_CMD",
			Description:  "Greet user",
			State:        "running",
			Background:   true,
			CanTerminate: true,
			Chunks: []BashModalChunk{
				{Stream: "stdout", Data: "hello stdout\n"},
				{Stream: "stderr", Data: "warn stderr\n"},
			},
		},
	}, true)
	bashItemID := box.FocusedItemID()
	box, cmd = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatalf("expected inline expansion (no modal cmd) on Enter, got %T", cmd())
	}
	if !box.ExpandedItems[bashItemID] || box.CapturedItemID != "" {
		t.Fatalf("expected bash widget expanded without capture, got expanded=%v captured=%q", box.ExpandedItems[bashItemID], box.CapturedItemID)
	}
	expandedView := ansi.Strip(box.View())
	for _, want := range []string{"[Mixed]", "[Stdout]", "[Stderr]", "[Follow]", "[Cmd]", "[Stop]", "SECRET_RAW_CMD", "hello stdout", "warn stderr"} {
		if !strings.Contains(expandedView, want) {
			t.Fatalf("expanded inline bash missing %q:\n%s", want, expandedView)
		}
	}

	// Move down to the action bar row and cycle stream filter buttons via Right + Enter.
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !box.IsOnActionBarRow() {
		t.Fatalf("expected Down from title to land on action bar row, got row=%d", box.FocusedRow)
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight}) // Stdout
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	stdoutView := ansi.Strip(box.View())
	if !strings.Contains(stdoutView, "hello stdout") || strings.Contains(stdoutView, "warn stderr") {
		t.Fatalf("stdout filter failed:\n%s", stdoutView)
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight}) // Stderr
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	stderrView := ansi.Strip(box.View())
	if !strings.Contains(stderrView, "warn stderr") || strings.Contains(stderrView, "hello stdout") {
		t.Fatalf("stderr filter failed:\n%s", stderrView)
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyLeft}) // Stdout
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyLeft}) // Mixed
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})

	// Navigate to [Stop] button, press Enter -> asks confirmation, 'y' emits BashModalTerminateMsg.
	for box.InlineBash[bashItemID].FocusedChip != 7 {
		box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight})
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(ansi.Strip(box.View()), "Terminate?") {
		t.Fatalf("expected inline terminate confirmation:\n%s", ansi.Strip(box.View()))
	}
	box, cmd = box.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if cmd == nil {
		t.Fatal("expected BashModalTerminateMsg on 'y'")
	}
	termMsg, ok := cmd().(BashModalTerminateMsg)
	if !ok || termMsg.JobID != "bash-42" || termMsg.CallID != "call-bash-1" {
		t.Fatalf("unexpected terminate msg: %#v", termMsg)
	}

	// Widget remains expanded after stop confirmation finishes.
	if !strings.Contains(ansi.Strip(box.View()), "hello stdout") {
		t.Fatalf("inline bash widget should remain expanded")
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

func TestOutputBox_InlineBashAndTableHitRegionsAndScrolling(t *testing.T) {
	box := NewOutputBoxModel()
	box.SetSize(70, 24)
	box.AppendUserMessage("check output", "gpt-5", "openai")
	_ = box.AppendEvent(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-inline-1",
			Name:      "bash",
			Arguments: `{"command":"seq 1 20","description":"Count lines","background":true}`,
			Intent:    "Run bash: Count lines",
			State:     agent.ToolCallStateStarted,
		},
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-inline-1",
			Name:      "bash",
			Arguments: `{"command":"seq 1 20","description":"Count lines","background":true}`,
			Intent:    "Run bash: Count lines",
			Result:    `{"status":"success","job_id":"job-1","state":"running","background":true}`,
			State:     agent.ToolCallStateSucceeded,
			BashJobID: "job-1",
			BashState: "running",
		},
	})
	var bigOut strings.Builder
	for i := 1; i <= 20; i++ {
		bigOut.WriteString("out-line\n")
	}
	box.SetBashStates(map[string]BashWidgetStatus{
		"call-inline-1": {JobID: "job-1", State: "running", Background: true},
	})
	box.SetBashLiveData(map[string]BashModalData{
		"call-inline-1": {
			JobID:        "job-1",
			CallID:       "call-inline-1",
			Command:      "seq 1 20",
			State:        "running",
			Background:   true,
			CanTerminate: true,
			Chunks: []BashModalChunk{
				{Stream: "stdout", Data: bigOut.String()},
				{Stream: "stderr", Data: "err-only\n"},
			},
		},
	}, true)

	itemID := box.FindBashItemID("job-1", "call-inline-1")
	if itemID == "" {
		t.Fatal("FindBashItemID failed to locate bash item")
	}
	if !box.ExpandAndFocusItem(itemID) {
		t.Fatal("ExpandAndFocusItem failed")
	}
	// Click [Stderr] hit region directly.
	var stderrHit MouseHitRegion
	for _, h := range box.HitRegions {
		if h.ItemID == itemID && h.Action == "bash_filter_stderr" {
			stderrHit = h
			break
		}
	}
	if stderrHit.Action == "" {
		t.Fatalf("missing bash_filter_stderr hit region: %+v", box.HitRegions)
	}
	box.ClickAt(stderrHit.StartX, stderrHit.Row)
	if box.InlineBash[itemID].Filter != BashStreamFilterStderr {
		t.Fatalf("clicking [Stderr] set filter=%q, want stderr", box.InlineBash[itemID].Filter)
	}
	if !strings.Contains(ansi.Strip(box.Content), "err-only") || strings.Contains(ansi.Strip(box.Content), "out-line") {
		t.Fatalf("stderr filter content mismatch:\n%s", ansi.Strip(box.Content))
	}

	// Click [Mixed] then scroll up via [▲] hit region.
	for _, h := range box.HitRegions {
		if h.ItemID == itemID && h.Action == "bash_filter_mixed" {
			box.ClickAt(h.StartX, h.Row)
			break
		}
	}
	beforeScroll := box.InlineBash[itemID].ScrollY
	for _, h := range box.HitRegions {
		if h.ItemID == itemID && h.Action == "bash_scroll_up" {
			box.ClickAt(h.StartX, h.Row)
			break
		}
	}
	if box.InlineBash[itemID].ScrollY >= beforeScroll || box.InlineBash[itemID].AutoFollow {
		t.Fatalf("clicking [▲] did not scroll up & pause follow: before=%d after=%d follow=%v", beforeScroll, box.InlineBash[itemID].ScrollY, box.InlineBash[itemID].AutoFollow)
	}

	// Add wide markdown table and test clickable [▶] / [◀] hit regions.
	_ = box.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeText,
		Phase:        agent.TurnPhaseStreamingText,
		Content:      "| ColumnAlphaLong | ColumnBetaLong | ColumnGammaLong | ColumnDeltaLong |\n|---|---|---|---|\n| value-alpha-1 | value-beta-1 | value-gamma-1 | value-delta-1 |\n",
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateSucceeded,
	})
	var tableID string
	for id := range box.ItemRows {
		if _, _, ok := ParseTableSubwidgetID(id); ok {
			tableID = id
			break
		}
	}
	if tableID == "" {
		t.Fatal("missing table subwidget in ItemRows")
	}
	box.FocusItem(tableID)
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if box.CapturedItemID != tableID {
		t.Fatalf("expected overflowing table %q captured, got %q", tableID, box.CapturedItemID)
	}
	var rightHit MouseHitRegion
	for _, h := range box.HitRegions {
		if h.ItemID == tableID && h.Action == "table_right" {
			rightHit = h
			break
		}
	}
	if rightHit.Action == "" {
		t.Fatalf("missing table_right hit region: %+v", box.HitRegions)
	}
	box.ClickAt(rightHit.StartX, rightHit.Row)
	if st := box.InlineTables[tableID]; st == nil || st.ScrollX == 0 {
		t.Fatalf("clicking [▶] did not pan table right: %+v", st)
	}
}

func TestOutputBox_FreeCursorAndBashControlBarKeyboardNav(t *testing.T) {
	box := NewOutputBoxModel()
	box.SetSize(80, 24)
	box.ShowFocusIndicator = true
	box.AppendUserMessage("run bash", "gpt-5", "openai")
	_ = box.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
	_ = box.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-nav", Name: "bash", Arguments: `{"command":"echo out && echo err >&2"}`, Intent: "Nav test",
			State: agent.ToolCallStateStarted,
		},
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-nav", Name: "bash", Arguments: `{"command":"echo out && echo err >&2"}`, Intent: "Nav test",
			Result: `{"status":"success","job_id":"j-nav","state":"running","background":true}`,
			State:  agent.ToolCallStateSucceeded, BashJobID: "j-nav", BashState: "running",
		},
	})
	_ = box.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "after bash",
	})
	_ = box.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateSucceeded})
	box.SetBashLiveData(map[string]BashModalData{
		"c-nav": {
			JobID: "j-nav", CallID: "c-nav", Command: "echo out && echo err >&2",
			State: "running", Background: true, CanTerminate: true,
			Chunks: []BashModalChunk{{Stream: "stdout", Data: "out\n"}, {Stream: "stderr", Data: "err\n"}},
		},
	}, true)

	itemID := box.FindBashItemID("j-nav", "c-nav")
	if !box.ExpandAndFocusItem(itemID) {
		t.Fatal("ExpandAndFocusItem failed")
	}
	span := box.ItemRows[itemID]
	ctrlRow := box.TitleRows[itemID] + 1

	// 1. Free cursor: Up from title row leaves the bash widget freely (never trapped).
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyUp})
	if box.FocusedRow >= span.Start {
		t.Fatalf("Up from bash title should move freely above widget: row=%d span=%+v", box.FocusedRow, span)
	}
	box.HoverAtRow(ctrlRow)
	if box.FocusedRow != ctrlRow {
		t.Fatalf("HoverAtRow to control bar failed: row=%d want=%d", box.FocusedRow, ctrlRow)
	}

	// 2. Right x2 selects [Stderr]; Enter activates it!
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight}) // [Stdout]
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight}) // [Stderr]
	if box.InlineBash[itemID].FocusedChip != 2 {
		t.Fatalf("FocusedChip = %d, want 2 ([Stderr])", box.InlineBash[itemID].FocusedChip)
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if box.InlineBash[itemID].Filter != BashStreamFilterStderr {
		t.Fatalf("Enter on focused [Stderr] chip set filter=%q, want stderr", box.InlineBash[itemID].Filter)
	}

	// 2b. Navigate to [Stop] (last chip, index 7) and press Enter -> ConfirmTerminate active;
	// moving Down off the action bar automatically clears ConfirmTerminate!
	for box.InlineBash[itemID].FocusedChip != 7 {
		box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight})
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !box.InlineBash[itemID].ConfirmTerminate || box.InlineBash[itemID].FocusedChip != 0 {
		t.Fatalf("Enter on [Stop] did not enter ConfirmTerminate: confirm=%v chip=%d", box.InlineBash[itemID].ConfirmTerminate, box.InlineBash[itemID].FocusedChip)
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyDown})
	if box.InlineBash[itemID].ConfirmTerminate {
		t.Fatal("moving off action bar row did not clear ConfirmTerminate")
	}

	// 2c. Enter on plain body line of bash widget is a no-op (does not collapse or capture).
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !box.ExpandedItems[itemID] || box.CapturedItemID != "" {
		t.Fatalf("Enter on plain body line should be a no-op: expanded=%v captured=%q", box.ExpandedItems[itemID], box.CapturedItemID)
	}

	// 2d. Return to action bar, enter ConfirmTerminate, press Enter -> emits BashModalTerminateMsg.
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyUp})
	for box.InlineBash[itemID].FocusedChip != 7 {
		box, _ = box.Update(tea.KeyMsg{Type: tea.KeyRight})
	}
	box, _ = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	var stopCmd tea.Cmd
	box, stopCmd = box.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if stopCmd == nil {
		t.Fatal("Enter on focused Yes chip did not emit BashModalTerminateMsg")
	}
	if termMsg, ok := stopCmd().(BashModalTerminateMsg); !ok || termMsg.JobID != "j-nav" {
		t.Fatalf("unexpected terminate msg: %#v", termMsg)
	}

	// 3. Down repeatedly moves freely past the bash widget onto subsequent items.
	for i := 0; i < 15; i++ {
		box, _ = box.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	if box.FocusedRow < span.End {
		t.Fatalf("repeated Down should move freely past bash widget: row=%d span=%+v", box.FocusedRow, span)
	}
}
