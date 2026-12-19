package tui

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type scrollbackRecord struct {
	kind string // "clear", "print", "enter_alt", "exit_alt"
	text string
}

// runCmdRecording walks Bubble Tea commands (including BatchMsg and sequenceMsg)
// and executes them in order so tests can assert exact ordering of alt-screen,
// clear, and println emissions.
func runCmdRecording(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if msg == nil {
		return
	}
	switch m := msg.(type) {
	case tea.BatchMsg:
		for _, sub := range m {
			runCmdRecording(sub)
		}
	default:
		unwrapSequenceAndRun(msg)
	}
}

func unwrapSequenceAndRun(msg tea.Msg) {
	v := reflect.ValueOf(msg)
	if v.Kind() != reflect.Slice {
		return
	}
	cmdType := reflect.TypeOf((tea.Cmd)(nil))
	if !v.Type().Elem().AssignableTo(cmdType) {
		return
	}
	for i := 0; i < v.Len(); i++ {
		if sub, ok := v.Index(i).Interface().(tea.Cmd); ok && sub != nil {
			runCmdRecording(sub)
		}
	}
}

func installScrollbackRecorder(t *testing.T) *[]scrollbackRecord {
	t.Helper()
	var log []scrollbackRecord
	origPrint := mainBufferPrintln
	origClear := mainBufferClear
	mainBufferPrintln = func(args ...interface{}) tea.Cmd {
		var parts []string
		for _, a := range args {
			if s, ok := a.(string); ok {
				parts = append(parts, s)
			}
		}
		text := strings.Join(parts, " ")
		return func() tea.Msg {
			log = append(log, scrollbackRecord{kind: "print", text: text})
			return nil
		}
	}
	mainBufferClear = func() tea.Cmd {
		return func() tea.Msg {
			log = append(log, scrollbackRecord{kind: "clear", text: mainBufferClearSeq})
			return nil
		}
	}
	t.Cleanup(func() {
		mainBufferPrintln = origPrint
		mainBufferClear = origClear
	})
	return &log
}

func TestMainBufferWatermarkFlushesFinalizedBlocksOnceInOrder(t *testing.T) {
	log := installScrollbackRecorder(t)

	m := NewBasicStateModel()
	updated, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 1 || !strings.Contains(ansi.Strip((*log)[0].text), "Go Lemmus") {
		t.Fatalf("expected welcome banner printed once on init, got %+v", *log)
	}
	*log = nil

	// 1. User message is finalized immediately -> flushed once.
	if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-1", "hello world", "", ""); err != nil {
		t.Fatal(err)
	}
	runCmdRecording(m.flushFinalizedScrollbackCmd())
	if len(*log) != 1 || (*log)[0].kind != "print" || !strings.Contains(ansi.Strip((*log)[0].text), "hello world") {
		t.Fatalf("expected user message flushed once, got %+v", *log)
	}

	// 2. Streaming assistant text stays in active tail (NOT flushed yet).
	m.Receiving = true
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		GenerationState: agent.GenerationStateStarted,
		Phase:           agent.TurnPhaseStreamingText,
		Content:         "partial answer",
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 1 {
		t.Fatalf("streaming assistant item must not be flushed early, got %+v", *log)
	}
	if !strings.Contains(ansi.Strip(m.View()), "partial answer") {
		t.Fatalf("streaming assistant item missing from active tail View():\n%s", ansi.Strip(m.View()))
	}

	// 3. Turn finishes -> assistant message and turn-end timestamp flushed once; subsequent flush is a no-op.
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseCompleted, End: true,
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 3 || !strings.Contains(ansi.Strip((*log)[1].text), "partial answer") || strings.TrimSpace(ansi.Strip((*log)[2].text)) == "" {
		t.Fatalf("expected completed assistant message and turn-end timestamp flushed, got %+v", *log)
	}
	runCmdRecording(m.flushFinalizedScrollbackCmd())
	if len(*log) != 3 {
		t.Fatalf("re-flushing produced duplicate prints: %+v", *log)
	}

	// 4. Background bash starts -> flushed with frozen ◌ icon; finishes -> completion notice flushed once.
	if err := m.Conversation.AppendUserMessageForTurn("u2", "turn-2", "start bg", "", ""); err != nil {
		t.Fatal(err)
	}
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-2", GenerationID: "gen-2",
		GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-bg-1", Name: "bash", Arguments: `{"command":"make"}`,
			Intent: "Build project", State: agent.ToolCallStateStarted,
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID: "job-bg-1", CallID: "call-bg-1", Command: "make",
			Description: "Build project", State: "running", Background: true, StartedAt: time.Now(),
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	// Turn-2 completes while the background bash job continues running ->
	// the starting bash widget flushes to scrollback with the frozen ◌ icon.
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-2", GenerationID: "gen-2",
		Phase: agent.TurnPhaseCompleted, End: true,
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	foundBgIcon := false
	for _, rec := range *log {
		if rec.kind == "print" && strings.Contains(ansi.Strip(rec.text), "◌") && strings.Contains(ansi.Strip(rec.text), "Build project") {
			foundBgIcon = true
		}
	}
	if !foundBgIcon {
		t.Fatalf("expected frozen background bash widget with ◌ icon in scrollback, got %+v", *log)
	}

	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID: "job-bg-1", CallID: "call-bg-1", Command: "make",
			Description: "Build project", State: "succeeded", Background: true,
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	foundNotice := false
	for _, rec := range *log {
		if rec.kind == "print" && strings.Contains(ansi.Strip(rec.text), "Background bash finished (succeeded)") {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Fatalf("expected background completion notice flushed to scrollback, got %+v", *log)
	}
}

func TestMainBufferSuppressesPrintlnInAltScreenAndCatchesUpOnReturn(t *testing.T) {
	log := installScrollbackRecorder(t)

	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	updated, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	*log = nil

	// 1. Enter Focus Mode: finalized turns arriving while in Focus Mode MUST NOT call tea.Println.
	fsModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := fsModel.(FullScreenOutputStateModel)
	if err := fs.Conversation.AppendUserMessageForTurn("u-fs", "turn-fs", "asked in focus", "", ""); err != nil {
		t.Fatal(err)
	}
	fsUpdated, fsCmd := fs.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-fs", GenerationID: "gen-fs",
		GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseStreamingText,
		Content: "answered in focus",
	}})
	fs = fsUpdated.(FullScreenOutputStateModel)
	runCmdRecording(fsCmd)
	fsUpdated, fsCmd = fs.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-fs", GenerationID: "gen-fs",
		Phase: agent.TurnPhaseCompleted, End: true,
	}})
	fs = fsUpdated.(FullScreenOutputStateModel)
	runCmdRecording(fsCmd)
	if len(*log) != 0 {
		t.Fatalf("expected ZERO scrollback prints while in Focus Mode, got %+v", *log)
	}

	// Exit Focus Mode -> catches up flushing blocks + turn-end timestamp in exact order!
	backModel, exitCmd := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = backModel.(BasicStateModel)
	runCmdRecording(exitCmd)
	if len(*log) != 3 || !strings.Contains(ansi.Strip((*log)[0].text), "asked in focus") || !strings.Contains(ansi.Strip((*log)[1].text), "answered in focus") || strings.TrimSpace(ansi.Strip((*log)[2].text)) == "" {
		t.Fatalf("Focus Mode exit did not catch up in exact order: %+v", *log)
	}

	// 2. Open alt-screen overlay (ExecutorsPopup): finalized items MUST NOT print until overlay closes.
	beforeCount := len(*log)
	m, _ = m.openExecutorsPopup()
	if !m.InAltScreenOverlay {
		t.Fatal("expected InAltScreenOverlay=true while ExecutorsPopup is open")
	}
	if err := m.Conversation.AppendUserMessageForTurn("u-ov", "turn-ov", "arrived during overlay", "", ""); err != nil {
		t.Fatal(err)
	}
	runCmdRecording(m.flushFinalizedScrollbackCmd())
	if len(*log) != beforeCount {
		t.Fatalf("expected ZERO scrollback prints while InAltScreenOverlay=true, got %+v", (*log)[beforeCount:])
	}

	// Closing overlay exits alt-screen and catches up immediately.
	m, closeCmd := m.closeExecutorsPopup()
	runCmdRecording(closeCmd)
	if len(*log) != beforeCount+1 || !strings.Contains(ansi.Strip((*log)[beforeCount].text), "arrived during overlay") {
		t.Fatalf("closing alt-screen overlay did not catch up scrollback: %+v", (*log)[beforeCount:])
	}
}

func TestFocusModeAltScreenTransitionsAndRewindPreviewLifecycle(t *testing.T) {
	m := NewBasicStateModel()
	m.MouseMode = true
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// Ctrl+F from Main UI emits EnterAltScreen (+ EnableMouseAllMotion when MouseMode=true).
	fsModel, enterCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs, ok := fsModel.(FullScreenOutputStateModel)
	if !ok || enterCmd == nil {
		t.Fatalf("Ctrl+F returned (%T, cmd=%t), want FullScreenOutputStateModel + cmd", fsModel, enterCmd != nil)
	}
	// Esc returns to Main UI with DisableMouse + ExitAltScreen.
	backModel, exitCmd := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m, ok = backModel.(BasicStateModel)
	if !ok || exitCmd == nil {
		t.Fatalf("Esc returned (%T, cmd=%t), want BasicStateModel + cmd", backModel, exitCmd != nil)
	}

	// RewindPicker -> Rewind Preview (MouseMode=false -> nil cmd, no redundant EnterAltScreen) -> Esc -> close.
	conv := component.NewConversationModel()
	if err := conv.AppendUserMessageForTurn("user-1", "turn-1", "p1", "", ""); err != nil {
		t.Fatal(err)
	}
	rawSnap, err := json.Marshal(conv.Transcript.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	m.MouseMode = false
	m, openCmd := m.handleRewindTimelineLoaded(rewindTimelineLoadedMsg{
		mode: component.RewindModeRewind,
		timeline: wire.RewindTimelineResult{
			Position: 2,
			Entries: []wire.RewindEntry{
				{ID: "cp-1", Prompt: "p1", TurnID: "turn-1", ItemID: "user-1"},
				{ID: "cp-2", Prompt: "p2", TurnID: "turn-2", ItemID: "user-2"},
			},
		},
	})
	if !m.InAltScreenOverlay || openCmd == nil {
		t.Fatalf("RewindPicker did not enter alt-screen: alt=%t cmd=%t", m.InAltScreenOverlay, openCmd != nil)
	}
	prevModel, prevCmd := m.handleRewindPreviewLoaded(rewindPreviewLoadedMsg{
		entry:   component.RewindPickerEntry{ItemID: "user-1", Prompt: "p1"},
		preview: wire.RewindPreviewResult{Transcript: rawSnap},
	})
	fs = prevModel.(FullScreenOutputStateModel)
	if prevCmd != nil {
		t.Fatal("entering Rewind Preview from RewindPicker with MouseMode=false should not emit redundant EnterAltScreen")
	}
	backModel, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = backModel.(BasicStateModel)
	if !m.RewindPickerVisible || !m.InAltScreenOverlay {
		t.Fatalf("Esc from Rewind Preview should preserve RewindPicker and InAltScreenOverlay: visible=%t alt=%t", m.RewindPickerVisible, m.InAltScreenOverlay)
	}
	m, closeCmd := m.closeRewindPicker()
	if m.InAltScreenOverlay || closeCmd == nil {
		t.Fatalf("closing RewindPicker should exit alt-screen: alt=%t cmd=%t", m.InAltScreenOverlay, closeCmd != nil)
	}
}

func TestMainBufferViewStrictlyRespectsHeightCapUnderHeavyStreamingAndPickers(t *testing.T) {
	huge := strings.Repeat("streaming output line with details\n", 150)
	for _, height := range []int{6, 12, 24} {
		m := NewBasicStateModel()
		updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		m = updated.(BasicStateModel)

		if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-1", "go", "", ""); err != nil {
			t.Fatal(err)
		}
		m.Receiving = true
		updated, _ = m.Update(agentEventMsg{event: &agent.Event{
			Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
			GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseStreamingText,
			Content: huge,
		}})
		m = updated.(BasicStateModel)
		m.SetInput("line 1\nline 2\nline 3")

		// 1. Plain streaming view: strictly <= height and shows truncation indicator.
		view := ansi.Strip(m.View())
		if lines := len(strings.Split(view, "\n")); lines > height {
			t.Fatalf("height=%d streaming View() overflowed: %d > %d", height, lines, height)
		}
		if height >= 12 && !strings.Contains(view, "Ctrl+F for full view") {
			t.Fatalf("height=%d truncated active tail missing Ctrl+F indicator:\n%s", height, view)
		}

		// 2. With SettingsPalette open inline.
		m, _ = m.openSettingsPalette()
		if lines := len(strings.Split(m.View(), "\n")); lines > height {
			t.Fatalf("height=%d streaming+SettingsPalette overflowed: %d > %d", height, lines, height)
		}
		m, _ = m.closeSettingsPalette()

		// 3. With ModelSelector open inline.
		m.openModelSelector(&agent.SelectionRequest{
			CommandID: "c1", Name: "models", Title: "Select model", Cancellable: true,
			Options: []agent.SelectionOption{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
		})
		if lines := len(strings.Split(m.View(), "\n")); lines > height {
			t.Fatalf("height=%d streaming+ModelSelector overflowed: %d > %d", height, lines, height)
		}
		m.ModelSelectorVisible = false
		m.Focus = FocusInputBox
		m.resize(m.ViewWidth, m.ViewHeight)

		// 4. With BackgroundDrawer open inline.
		m.Subagents = []*SubagentTabState{{ID: "s1", Name: "worker", Status: agent.SubagentStatusRunning, Background: true}}
		m.openBackgroundDrawer()
		if lines := len(strings.Split(m.View(), "\n")); lines > height {
			t.Fatalf("height=%d streaming+BackgroundDrawer overflowed: %d > %d", height, lines, height)
		}
	}
}

func TestSessionRewriteClearsMainBufferAndReRendersTargetSession(t *testing.T) {
	log := installScrollbackRecorder(t)

	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	updated, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	*log = nil

	// 1. Session switch (completeBrowserAttach) clears main buffer + re-renders target finalized blocks,
	// while keeping any live streaming item in View().
	targetWindow := wire.Window{
		Turns: []transcript.Turn{
			{ID: "t1", State: transcript.StateSucceeded},
			{ID: "t2", State: transcript.StateRunning},
		},
		Generations: []transcript.Generation{
			{ID: "g1", TurnID: "t1", State: transcript.StateSucceeded},
			{ID: "g2", TurnID: "t2", State: transcript.StateRunning},
		},
		Items: []transcript.Item{
			{ID: "u1", TurnID: "t1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "old finalized prompt"},
			{ID: "a1", TurnID: "t1", GenerationID: "g1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "old finalized reply"},
			{ID: "a2", TurnID: "t2", GenerationID: "g2", Kind: transcript.KindAssistantText, State: transcript.StateStreaming, Text: "live streaming tail"},
		},
	}
	m, attachCmd := m.completeBrowserAttach(sessionBrowserAttachResultMsg{
		Row:    component.SessionBrowserRow{ID: "sess-2", Title: "Target Session"},
		Attach: wire.SessionsAttachResult{SessionID: "sess-2", Role: "controller"},
		Window: targetWindow,
	})
	runCmdRecording(attachCmd)
	if len(*log) < 4 || (*log)[0].kind != "clear" || (*log)[0].text != mainBufferClearSeq {
		t.Fatalf("expected clear sequence first on session switch, got %+v", *log)
	}
	if !strings.Contains(ansi.Strip((*log)[1].text), "Go Lemmus") || !strings.Contains(ansi.Strip((*log)[2].text), "old finalized prompt") || !strings.Contains(ansi.Strip((*log)[3].text), "old finalized reply") {
		t.Fatalf("expected welcome banner then target finalized blocks re-emitted in order, got %+v", *log)
	}
	if !strings.Contains(ansi.Strip(m.View()), "live streaming tail") {
		t.Fatalf("expected still-streaming item to render live in View():\n%s", ansi.Strip(m.View()))
	}

	// 2. Rewind from RewindPicker (InAltScreenOverlay=true) clears main buffer and re-emits rewound history.
	*log = nil
	m.RewindPickerVisible = true
	m.InAltScreenOverlay = true
	rewoundWindow := wire.Window{
		Turns: []transcript.Turn{{ID: "rt1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{{ID: "ru1", TurnID: "rt1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "rewound prompt"}},
	}
	m, rewindCmd := m.handleRewindExecuted(rewindExecutedMsg{
		mode: component.RewindModeRewind,
		result: wire.RewindExecuteResult{
			Prompt: "rewound prompt",
			Window: rewoundWindow,
		},
	})
	if m.InAltScreenOverlay {
		t.Fatal("handleRewindExecuted did not clear InAltScreenOverlay")
	}
	runCmdRecording(rewindCmd)
	if len(*log) != 3 || (*log)[0].kind != "clear" || !strings.Contains(ansi.Strip((*log)[1].text), "Go Lemmus") || !strings.Contains(ansi.Strip((*log)[2].text), "rewound prompt") {
		t.Fatalf("rewind did not clear + re-render welcome banner and target history cleanly: %+v", *log)
	}
}

func TestMainBufferDoesNotPrematurelyFlushGrowingToolGroup(t *testing.T) {
	log := installScrollbackRecorder(t)

	m := NewBasicStateModel()
	updated, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	*log = nil

	if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-1", "inspect files", "", ""); err != nil {
		t.Fatal(err)
	}
	runCmdRecording(m.flushFinalizedScrollbackCmd())
	if len(*log) != 1 {
		t.Fatalf("expected user message flushed once, got %d", len(*log))
	}

	// Tool #1 starts and completes while the turn is still receiving -> MUST stay in active tail
	// because a second read_file could merge with it into a 2-tool group.
	m.Receiving = true
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.go"}`,
			Intent: "Read a.go", State: agent.ToolCallStateStarted,
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-1", Name: "read_file", Result: "ok", State: agent.ToolCallStateSucceeded,
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 1 {
		t.Fatalf("completed tool #1 during active turn was prematurely flushed standalone: %+v", *log)
	}

	// Tool #2 of the same category starts and completes -> still in active tail until turn closes.
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-2", Name: "read_file", Arguments: `{"path":"b.go"}`,
			Intent: "Read b.go", State: agent.ToolCallStateStarted,
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-2", Name: "read_file", Result: "ok", State: agent.ToolCallStateSucceeded,
		},
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 1 {
		t.Fatalf("growing 2-tool group should not flush while turn is still receiving: %+v", *log)
	}

	// Turn completes -> merged 2-tool group flushes ONCE with no duplicate tool #1!
	updated, cmd = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseCompleted, End: true,
	}})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 3 {
		t.Fatalf("expected prompt, merged tool-group, and turn-end timestamp after turn completion (total 3), got %d: %+v", len(*log), *log)
	}
	groupText := ansi.Strip((*log)[1].text)
	if !strings.Contains(groupText, "2") {
		t.Fatalf("expected merged 2-tool group summary in scrollback, got %q", groupText)
	}
}

func TestMainUIBreathingRoomWithFlushedScrollbackAndTruncatedActiveTail(t *testing.T) {
	_ = installScrollbackRecorder(t)

	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	m = updated.(BasicStateModel)

	// 1. After flushing finalized transcript history (activeTail == ""), Main UI prepends
	// 1 empty breathing-room line before InputBox.
	if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-1", "hello", "", ""); err != nil {
		t.Fatal(err)
	}
	runCmdRecording(m.flushFinalizedScrollbackCmd())
	idleRows := strings.Split(ansi.Strip(m.View()), "\n")
	if len(idleRows) == 0 || strings.TrimSpace(idleRows[0]) != "" {
		t.Fatalf("expected leading blank breathing-room line after flushed scrollback, got row 0 = %q", idleRows[0])
	}
	if len(idleRows) > m.ViewHeight {
		t.Fatalf("idle view with breathing room overflowed ViewHeight: %d > %d", len(idleRows), m.ViewHeight)
	}

	// 2. Huge truncated streaming activeTail still preserves 1 empty breathing-room line right
	// before ActiveStatusBar / InputBox, while strictly respecting <= ViewHeight on short terminals.
	huge := strings.Repeat("streaming output line\n", 120)
	for _, height := range []int{6, 10, 16, 24} {
		m2 := NewBasicStateModel()
		updated, _ := m2.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		m2 = updated.(BasicStateModel)
		if err := m2.Conversation.AppendUserMessageForTurn("u1", "turn-1", "go", "", ""); err != nil {
			t.Fatal(err)
		}
		m2.Receiving = true
		updated, _ = m2.Update(agentEventMsg{event: &agent.Event{
			Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
			GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseStreamingText,
			Content: huge,
		}})
		m2 = updated.(BasicStateModel)
		rows := strings.Split(ansi.Strip(m2.View()), "\n")
		if len(rows) > height {
			t.Fatalf("height=%d view overflowed: %d > %d", height, len(rows), height)
		}
		if height >= 10 {
			// Find the ActiveStatusBar row ("Streaming") and verify the row immediately above it is blank.
			statusIdx := -1
			for i, r := range rows {
				if strings.Contains(r, "Streaming") {
					statusIdx = i
					break
				}
			}
			if statusIdx <= 0 {
				t.Fatalf("height=%d expected ActiveStatusBar after active tail, rows=%q", height, rows)
			}
			if strings.TrimSpace(rows[statusIdx-1]) != "" {
				t.Fatalf("height=%d expected blank breathing-room row immediately above ActiveStatusBar, got %q", height, rows[statusIdx-1])
			}
		}
	}
}

func TestMainBufferCollapsedVsExpandedGapsAndRewriteReset(t *testing.T) {
	log := installScrollbackRecorder(t)

	m := NewBasicStateModel()
	updated, cmd := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)

	// Welcome banner was printed first.
	if len(*log) != 1 || (*log)[0].kind != "print" || !strings.Contains(ansi.Strip((*log)[0].text), "Go Lemmus") {
		t.Fatalf("expected welcome banner println first, got %+v", *log)
	}
	*log = nil

	// Build a transcript with:
	// 1. Collapsed notice ("n1") -> first block after banner: gets leading "\n"
	// 2. Collapsed notice ("n2") -> consecutive collapsed after collapsed: NO leading "\n" (0 blank rows!)
	// 3. Expanded user message ("u1") -> expanded after collapsed: gets leading "\n" (1 blank row)
	// 4. Collapsed tool ("t1") -> collapsed after expanded: gets leading "\n" (1 blank row)
	// 5. Collapsed notice ("n3") -> consecutive collapsed after collapsed tool: NO leading "\n" (0 blank rows!)
	if err := m.Conversation.Transcript.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.AddNotice("n1", "turn-1", "[Notice one]"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.AddNotice("n2", "turn-1", "[Notice two]"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.FinishTurn("turn-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-2", "hello world", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.StartGeneration("turn-2", "gen-2"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.StartTool("t1", "turn-2", "gen-2", "c1", "read_file", `{"path":"a.go"}`, "Read a.go"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.FinishTool("t1", "ok", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.AddNotice("n3", "turn-2", "[Notice three]"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.FinishGeneration("turn-2", "gen-2", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.FinishTurn("turn-2", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	runCmdRecording(m.flushFinalizedScrollbackCmd())

	if len(*log) != 7 {
		t.Fatalf("expected 7 flushed block printlns (5 items + 2 turn-end timestamps), got %d: %+v", len(*log), *log)
	}
	// 1. n1 (first block after banner): leading "\n"
	if !strings.HasPrefix((*log)[0].text, "\n") {
		t.Fatalf("first block after banner should start with leading newline, got %q", (*log)[0].text)
	}
	// 2. n2 (collapsed after collapsed n1): NO leading "\n"
	if strings.HasPrefix((*log)[1].text, "\n") {
		t.Fatalf("consecutive collapsed block n2 should have 0 blank lines before it, got %q", (*log)[1].text)
	}
	// 3. turn-end:turn-1 (compact after collapsed n2): NO leading "\n"
	if strings.HasPrefix((*log)[2].text, "\n") {
		t.Fatalf("turn-end timestamp after collapsed n2 should have 0 blank lines before it, got %q", (*log)[2].text)
	}
	// 4. u1 (expanded after turn-end:turn-1): leading "\n"
	if !strings.HasPrefix((*log)[3].text, "\n") {
		t.Fatalf("expanded user block u1 should have 1 blank line before it, got %q", (*log)[3].text)
	}
	// 5. t1 (collapsed after expanded u1): leading "\n"
	if !strings.HasPrefix((*log)[4].text, "\n") {
		t.Fatalf("collapsed tool t1 after expanded u1 should have 1 blank line before it, got %q", (*log)[4].text)
	}
	// 6. n3 (collapsed after collapsed t1): NO leading "\n"
	if strings.HasPrefix((*log)[5].text, "\n") {
		t.Fatalf("consecutive collapsed block n3 after collapsed t1 should have 0 blank lines before it, got %q", (*log)[5].text)
	}
	// 7. turn-end:turn-2 (compact after collapsed n3): NO leading "\n"
	if strings.HasPrefix((*log)[6].text, "\n") {
		t.Fatalf("turn-end timestamp after collapsed n3 should have 0 blank lines before it, got %q", (*log)[6].text)
	}

	// Active tail alignment: a running tool right after collapsed n3 has NO leading blank line.
	if err := m.Conversation.Transcript.StartTurn("turn-3"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.StartGeneration("turn-3", "gen-3"); err != nil {
		t.Fatal(err)
	}
	if err := m.Conversation.Transcript.StartTool("t-live", "turn-3", "gen-3", "c2", "bash", `{"command":"sleep 1"}`, "Sleep"); err != nil {
		t.Fatal(err)
	}
	m.Receiving = true
	tail := m.activeTailView(80, 10)
	if strings.HasPrefix(tail, "\n") {
		t.Fatalf("collapsed active tail following collapsed finalized block should have 0 leading blank rows, got %q", tail)
	}

	// Collapsed multi-line streaming KindReasoning following a collapsed finalized block must also have 0 leading blank rows.
	mReason := NewBasicStateModel()
	mReason.ReasoningCollapsed = true
	updated, cmd = mReason.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	mReason = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if err := mReason.Conversation.Transcript.StartTurn("t-r1"); err != nil {
		t.Fatal(err)
	}
	if err := mReason.Conversation.Transcript.AddNotice("n-r1", "t-r1", "[Notice before reasoning]"); err != nil {
		t.Fatal(err)
	}
	if err := mReason.Conversation.Transcript.FinishTurn("t-r1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	runCmdRecording(mReason.flushFinalizedScrollbackCmd())
	if err := mReason.Conversation.Transcript.StartTurn("t-r2"); err != nil {
		t.Fatal(err)
	}
	if err := mReason.Conversation.Transcript.StartGeneration("t-r2", "g-r2"); err != nil {
		t.Fatal(err)
	}
	if err := mReason.Conversation.Transcript.StartTextRun("r-live", "t-r2", "g-r2", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := mReason.Conversation.Transcript.AppendText("r-live", "line one\nline two\nline three"); err != nil {
		t.Fatal(err)
	}
	mReason.Receiving = true
	collapsedReasonTail := mReason.activeTailView(80, 10)
	if strings.HasPrefix(collapsedReasonTail, "\n") {
		t.Fatalf("collapsed multi-line reasoning active tail after collapsed block should have 0 leading blank rows, got %q", collapsedReasonTail)
	}
	mReason.ReasoningCollapsed = false
	expandedReasonTail := mReason.activeTailView(80, 10)
	if !strings.HasPrefix(expandedReasonTail, "\n") {
		t.Fatalf("expanded multi-line reasoning active tail should have 1 leading blank row, got %q", expandedReasonTail)
	}

	// rewriteMainBufferCmd resets HasFlushedBlock / LastFlushedBlockExpanded and re-flushes cleanly.
	m.Receiving = false
	*log = nil
	m.InAltScreenOverlay = true
	_ = m.rewriteMainBufferCmd()
	if m.HasFlushedBlock || m.LastFlushedBlockExpanded || m.FlushedBlockKeys != nil {
		t.Fatalf("rewriteMainBufferCmd did not reset flush gap state: has=%v lastExp=%v keys=%v", m.HasFlushedBlock, m.LastFlushedBlockExpanded, m.FlushedBlockKeys)
	}
}
