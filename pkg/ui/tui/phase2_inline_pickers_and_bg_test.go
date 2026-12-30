package tui

import (
	"encoding/json"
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

func cmdEmitsMsgType[T any](cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	raw := cmd()
	if _, ok := raw.(T); ok {
		return true
	}
	if batch, ok := raw.(tea.BatchMsg); ok {
		for _, sub := range batch {
			if cmdEmitsMsgType[T](sub) {
				return true
			}
		}
	}
	return false
}

func TestInlinePickersRenderInlineAndRespectHeightCap(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	maxCap := m.inlinePickerMaxHeight(24)
	if maxCap != 12 {
		t.Fatalf("inlinePickerMaxHeight(24) = %d, want 12", maxCap)
	}

	// 1. SettingsPalette renders inline with InputBox & FooterBar visible and total lines <= ViewHeight.
	m, _ = m.openSettingsPalette()
	if m.SettingsPalette.Height > maxCap {
		t.Fatalf("SettingsPalette.Height = %d > cap %d", m.SettingsPalette.Height, maxCap)
	}
	settingsView := ansi.Strip(m.View())
	settingsLines := strings.Split(settingsView, "\n")
	if !strings.Contains(settingsView, "Enter Key Mode") || len(settingsLines) == 0 || strings.TrimSpace(settingsLines[len(settingsLines)-1]) != "-" {
		t.Fatalf("inline SettingsPalette view missing expected chrome:\n%s", settingsView)
	}
	if lines := len(strings.Split(settingsView, "\n")); lines > m.ViewHeight {
		t.Fatalf("SettingsPalette inline view overflowed ViewHeight: %d > %d", lines, m.ViewHeight)
	}
	m, _ = m.closeSettingsPalette()

	// 2. ModelSelector (via agent SelectionRequest with many options) caps at inlinePickerMaxHeight(24)=12.
	opts := make([]agent.SelectionOption, 0, 25)
	for i := 0; i < 25; i++ {
		opts = append(opts, agent.SelectionOption{ID: "opt-" + string(rune('a'+i)), Label: "Model Option"})
	}
	m.openModelSelector(&agent.SelectionRequest{
		CommandID:   "cmd-1",
		Name:        "models",
		Title:       "Select model",
		Cancellable: true,
		Options:     opts,
	})
	if m.ModelSelector.Height > maxCap {
		t.Fatalf("ModelSelector.Height = %d > cap %d", m.ModelSelector.Height, maxCap)
	}
	selectorView := ansi.Strip(m.View())
	selectorLines := strings.Split(selectorView, "\n")
	if !strings.Contains(selectorView, "Select model") || len(selectorLines) == 0 || strings.TrimSpace(selectorLines[len(selectorLines)-1]) != "-" {
		t.Fatalf("inline ModelSelector view missing expected chrome:\n%s", selectorView)
	}
	if lines := len(strings.Split(selectorView, "\n")); lines > m.ViewHeight {
		t.Fatalf("ModelSelector inline view overflowed ViewHeight: %d > %d", lines, m.ViewHeight)
	}
	m.ModelSelectorVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)

	// 3. BackgroundDrawer caps height and keeps total view <= ViewHeight.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-1",
		Subagent: &agent.SubagentEvent{SubagentID: "sub-1", Name: "worker", Status: agent.SubagentStatusRunning, Background: true},
	}})
	m = updated.(BasicStateModel)
	m.openBackgroundDrawer()
	if m.backgroundBarHeight() > maxCap {
		t.Fatalf("backgroundBarHeight() = %d > cap %d", m.backgroundBarHeight(), maxCap)
	}
	drawerView := ansi.Strip(m.View())
	if !strings.Contains(drawerView, "Subagents (1)") || !strings.Contains(drawerView, "1 subagent") {
		t.Fatalf("inline BackgroundDrawer view missing expected chrome:\n%s", drawerView)
	}
	if lines := len(strings.Split(drawerView, "\n")); lines > m.ViewHeight {
		t.Fatalf("BackgroundDrawer inline view overflowed ViewHeight: %d > %d", lines, m.ViewHeight)
	}
}

func TestAltScreenHeavyFlowsEnterExitAndNestedRewindPreview(t *testing.T) {
	// 1. SessionBrowser renders inline below InputBox (does NOT enter alt-screen).
	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	m, _ = m.openSessionBrowser()
	if !m.SessionBrowserVisible || m.InAltScreenOverlay {
		t.Fatalf("openSessionBrowser state = visible:%t alt:%t, want true/false (inline)", m.SessionBrowserVisible, m.InAltScreenOverlay)
	}
	m, _ = m.closeSessionBrowser()
	if m.SessionBrowserVisible || m.InAltScreenOverlay {
		t.Fatalf("closeSessionBrowser state = visible:%t alt:%t, want false/false", m.SessionBrowserVisible, m.InAltScreenOverlay)
	}

	// 2. ExecutorsPopup enters/exits alt-screen cleanly.
	m, execOpenCmd := m.openExecutorsPopup()
	if !m.ExecutorsPopupVisible || !m.InAltScreenOverlay {
		t.Fatalf("openExecutorsPopup state = visible:%t alt:%t, want true/true", m.ExecutorsPopupVisible, m.InAltScreenOverlay)
	}
	if execOpenCmd == nil {
		t.Fatal("openExecutorsPopup returned nil cmd; expected tea.EnterAltScreen")
	}
	m, execCloseCmd := m.closeExecutorsPopup()
	if m.ExecutorsPopupVisible || m.InAltScreenOverlay {
		t.Fatalf("closeExecutorsPopup state = visible:%t alt:%t, want false/false", m.ExecutorsPopupVisible, m.InAltScreenOverlay)
	}
	if execCloseCmd == nil {
		t.Fatal("closeExecutorsPopup returned nil cmd; expected tea.ExitAltScreen")
	}

	// 3. Nested RewindPicker -> Focus Mode preview -> back to RewindPicker -> close RewindPicker.
	conv := component.NewConversationModel()
	if err := conv.AppendUserMessageForTurn("user-1", "turn-1", "first prompt", "", ""); err != nil {
		t.Fatal(err)
	}
	rawSnap, err := json.Marshal(conv.Transcript.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	m.MouseMode = true
	m, rewindOpenCmd := m.handleRewindTimelineLoaded(rewindTimelineLoadedMsg{
		mode: component.RewindModeRewind,
		timeline: wire.RewindTimelineResult{
			Position: 2,
			Entries: []wire.RewindEntry{
				{ID: "cp-1", Prompt: "first prompt", TurnID: "turn-1", ItemID: "user-1"},
				{ID: "cp-2", Prompt: "second prompt", TurnID: "turn-2", ItemID: "user-2"},
			},
		},
	})
	if !m.RewindPickerVisible || !m.InAltScreenOverlay || rewindOpenCmd == nil {
		t.Fatalf("RewindPicker open state = visible:%t alt:%t cmd:%t", m.RewindPickerVisible, m.InAltScreenOverlay, rewindOpenCmd != nil)
	}
	// Transition into Focus Mode rewind preview: InAltScreenOverlay must stay true.
	previewModel, previewCmd := m.handleRewindPreviewLoaded(rewindPreviewLoadedMsg{
		entry:   component.RewindPickerEntry{ItemID: "user-1", Prompt: "first prompt"},
		preview: wire.RewindPreviewResult{Transcript: rawSnap},
	})
	fs, ok := previewModel.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("rewind preview returned %T, want FullScreenOutputStateModel", previewModel)
	}
	if !fs.InAltScreenOverlay {
		t.Fatal("rewind preview dropped InAltScreenOverlay")
	}
	if previewCmd == nil {
		t.Fatal("rewind preview with MouseMode=true should emit enterFocusModeCmd")
	}
	// Return from Focus Mode rewind preview back to RewindPicker: InAltScreenOverlay must stay true!
	backModel, _ := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m, ok = backModel.(BasicStateModel)
	if !ok {
		t.Fatalf("Esc from rewind preview returned %T, want BasicStateModel", backModel)
	}
	if !m.RewindPickerVisible || !m.InAltScreenOverlay {
		t.Fatalf("returning from rewind preview state = visible:%t alt:%t, want true/true", m.RewindPickerVisible, m.InAltScreenOverlay)
	}
	// Finally closing RewindPicker exits alt-screen cleanly once.
	m, rewindCloseCmd := m.closeRewindPicker()
	if m.RewindPickerVisible || m.InAltScreenOverlay || rewindCloseCmd == nil {
		t.Fatalf("closing RewindPicker state = visible:%t alt:%t cmd:%t", m.RewindPickerVisible, m.InAltScreenOverlay, rewindCloseCmd != nil)
	}
}

func TestBackgroundCompletionNoticesDeduplicateAndJumpBackInFocusMode(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Seed a turn with both a bash tool call and a spawn_subagent tool call.
	if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-1", "run bg work", "", ""); err != nil {
		t.Fatal(err)
	}
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-bash-bg", Name: "bash", Arguments: `{"command":"make test"}`,
			Intent: "Run tests", State: agent.ToolCallStateStarted,
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-sub-bg", Name: "spawn_subagent", Arguments: `{"prompt":"audit"}`,
			Intent: "Audit codebase", State: agent.ToolCallStateStarted,
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-sub-bg", Name: "spawn_subagent",
			Result: `{"subagent_id":"sub-bg-1"}`, State: agent.ToolCallStateSucceeded,
		},
	}})
	m = updated.(BasicStateModel)

	// Background bash starts running -> finishes -> duplicate terminal event ignored.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID: "job-bg-1", CallID: "call-bash-bg", Command: "make test",
			Description: "Run tests", State: "running", Background: true, StartedAt: time.Now(),
		},
	}})
	m = updated.(BasicStateModel)
	for i := 0; i < 2; i++ {
		updated, _ = m.Update(agentEventMsg{event: &agent.Event{
			Kind: agent.EventKindBash,
			Bash: &agent.BashEvent{
				JobID: "job-bg-1", CallID: "call-bash-bg", Command: "make test",
				Description: "Run tests", State: "succeeded", Background: true,
			},
		}})
		m = updated.(BasicStateModel)
	}

	// Background subagent starts running -> finishes -> duplicate terminal event ignored.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-bg-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-bg-1", Name: "auditor", Status: agent.SubagentStatusRunning, Background: true,
		},
	}})
	m = updated.(BasicStateModel)
	for i := 0; i < 2; i++ {
		updated, _ = m.Update(agentEventMsg{event: &agent.Event{
			Kind: agent.EventKindSubagent, SubagentID: "sub-bg-1",
			Subagent: &agent.SubagentEvent{
				SubagentID: "sub-bg-1", Name: "auditor", Status: agent.SubagentStatusSucceeded, Background: true,
			},
		}})
		m = updated.(BasicStateModel)
	}

	var bashNotices, subNotices []transcript.Item
	for _, it := range m.Conversation.Transcript.Snapshot().Items {
		if it.Kind != transcript.KindNotice {
			continue
		}
		if strings.Contains(it.Text, "Background bash finished") {
			bashNotices = append(bashNotices, it)
		}
		if strings.Contains(it.Text, "Background subagent finished") {
			subNotices = append(subNotices, it)
		}
	}
	if len(bashNotices) != 1 || bashNotices[0].TargetItemID == "" {
		t.Fatalf("expected exactly 1 bash completion notice with TargetItemID, got %+v", bashNotices)
	}
	if len(subNotices) != 1 || subNotices[0].TargetItemID == "" {
		t.Fatalf("expected exactly 1 subagent completion notice with TargetItemID, got %+v", subNotices)
	}

	// Enter Focus Mode, focus the subagent completion notice, verify bottom bar hint, press Enter to jump back.
	fsModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := fsModel.(FullScreenOutputStateModel)
	fs.OutputBox.FocusItem(string(subNotices[0].ID))
	if view := ansi.Strip(fs.View()); !strings.Contains(view, "Jump to widget") {
		t.Fatalf("Focus Mode bottom bar missing Jump to widget hint:\n%s", view)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.FocusedItemID() != string(subNotices[0].TargetItemID) {
		t.Fatalf("Enter on subagent notice focused %q, want %q", fs.OutputBox.FocusedItemID(), subNotices[0].TargetItemID)
	}
}

func TestSelectionRequestDismissesAltScreenOverlaysAndInlinePickers(t *testing.T) {
	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Open ExecutorsPopup (alt-screen overlay) and verify SelectionRequest dismisses it and exits alt-screen.
	m, _ = m.openExecutorsPopup()
	if !m.ExecutorsPopupVisible || !m.InAltScreenOverlay {
		t.Fatalf("expected ExecutorsPopup open in alt-screen, got visible=%t alt=%t", m.ExecutorsPopupVisible, m.InAltScreenOverlay)
	}

	// Incoming SelectionRequest must dismiss ExecutorsPopup, exit alt-screen, and open ModelSelector inline.
	updated, cmd := m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSelection,
		Selection: &agent.SelectionRequest{
			CommandID:   "sel-1",
			Name:        "models",
			Title:       "Select model",
			Cancellable: true,
			Options:     []agent.SelectionOption{{ID: "m1", Label: "gpt-5"}},
		},
	}})
	m = updated.(BasicStateModel)
	if m.ExecutorsPopupVisible || m.InAltScreenOverlay || !m.ModelSelectorVisible || m.Focus != FocusModelSelector {
		t.Fatalf("SelectionRequest did not cleanly dismiss alt-screen overlay: exec=%t alt=%t selector=%t focus=%v",
			m.ExecutorsPopupVisible, m.InAltScreenOverlay, m.ModelSelectorVisible, m.Focus)
	}
	if cmd == nil {
		t.Fatal("expected tea.ExitAltScreen command when SelectionRequest dismissed alt-screen overlay")
	}

	// SelectionRequest also dismisses inline SessionBrowser cleanly.
	m.ModelSelectorVisible = false
	m, _ = m.openSessionBrowser()
	if !m.SessionBrowserVisible || m.InAltScreenOverlay {
		t.Fatalf("expected inline SessionBrowser open, got visible=%t alt=%t", m.SessionBrowserVisible, m.InAltScreenOverlay)
	}
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSelection,
		Selection: &agent.SelectionRequest{
			CommandID:   "sel-2",
			Name:        "models",
			Title:       "Select model",
			Cancellable: true,
			Options:     []agent.SelectionOption{{ID: "m1", Label: "gpt-5"}},
		},
	}})
	m = updated.(BasicStateModel)
	if m.SessionBrowserVisible || !m.ModelSelectorVisible {
		t.Fatalf("SelectionRequest did not dismiss inline SessionBrowser: browser=%t selector=%t", m.SessionBrowserVisible, m.ModelSelectorVisible)
	}

	// ctrl+g must be ignored while RewindPicker is open, and must close BackgroundDrawer when opening SessionBrowser.
	m.ModelSelectorVisible = false
	m.RewindPickerVisible = true
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlG})
	m = updated.(BasicStateModel)
	if m.SessionBrowserVisible {
		t.Fatal("ctrl+g should not open SessionBrowser while RewindPicker is open")
	}
	m.RewindPickerVisible = false
	m.BackgroundDrawerOpen = true
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlG})
	m = updated.(BasicStateModel)
	if !m.SessionBrowserVisible || m.BackgroundDrawerOpen {
		t.Fatalf("ctrl+g did not close BackgroundDrawer when opening SessionBrowser: browser=%t drawer=%t", m.SessionBrowserVisible, m.BackgroundDrawerOpen)
	}
}

func TestInlinePickersNeverOverflowShortTerminalsWithActiveStatusBar(t *testing.T) {
	for _, height := range []int{4, 5, 6, 7, 8} {
		for _, active := range []bool{false, true} {
			m := NewBasicStateModel()
			m.Receiving = active
			m.statusActive = active
			m.StatusText = "Streaming"
			updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: height})
			m = updated.(BasicStateModel)

			// 1. SettingsPalette
			m, _ = m.openSettingsPalette()
			if lines := len(strings.Split(m.View(), "\n")); lines > height {
				t.Fatalf("height=%d active=%t SettingsPalette overflowed: %d > %d", height, active, lines, height)
			}
			m, _ = m.closeSettingsPalette()

			// 2. ModelSelector
			m.openModelSelector(&agent.SelectionRequest{
				CommandID: "c1", Name: "models", Title: "Select model", Cancellable: true,
				Options: []agent.SelectionOption{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}, {ID: "c", Label: "C"}},
			})
			if lines := len(strings.Split(m.View(), "\n")); lines > height {
				t.Fatalf("height=%d active=%t ModelSelector overflowed: %d > %d", height, active, lines, height)
			}
			m.ModelSelectorVisible = false
			m.Focus = FocusInputBox
			m.resize(m.ViewWidth, m.ViewHeight)

			// 3. BackgroundDrawer
			m.Subagents = []*SubagentTabState{{ID: "s1", Name: "worker", Status: agent.SubagentStatusRunning, Background: true}}
			m.openBackgroundDrawer()
			if lines := len(strings.Split(m.View(), "\n")); lines > height {
				t.Fatalf("height=%d active=%t BackgroundDrawer overflowed: %d > %d (barH=%d)", height, active, lines, height, m.backgroundBarHeight())
			}
			m.BackgroundDrawerOpen = false

			// 4. SessionBrowser (inline below InputBox)
			m.Agent = &browserFlowTestClient{}
			m, _ = m.openSessionBrowser()
			if lines := len(strings.Split(m.View(), "\n")); lines > height {
				t.Fatalf("height=%d active=%t SessionBrowser overflowed: %d > %d", height, active, lines, height)
			}
		}
	}
}

func TestCommandUIsRenderBelowInputBoxAndAboveFooter(t *testing.T) {
	assertBelowInputAboveFooter := func(t *testing.T, label, view, inputNeedle, pickerNeedle string) {
		t.Helper()
		plain := ansi.Strip(view)
		inputIdx := strings.Index(plain, inputNeedle)
		pickerIdx := strings.Index(plain, pickerNeedle)
		footerIdx := strings.LastIndex(plain, "\n -")
		if inputIdx < 0 || pickerIdx < 0 || footerIdx < 0 {
			t.Fatalf("%s missing expected sections (input=%d picker=%d footer=%d):\n%s", label, inputIdx, pickerIdx, footerIdx, plain)
		}
		if !(inputIdx < pickerIdx && pickerIdx < footerIdx) {
			t.Fatalf("%s order mismatch: want input(%d) < picker(%d) < footer(%d):\n%s", label, inputIdx, pickerIdx, footerIdx, plain)
		}
	}

	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// 1. '/' autosuggestions directly below InputBox and above footer.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	m = updated.(BasicStateModel)
	assertBelowInputAboveFooter(t, "/ palette", m.View(), "/", "/sessions")

	// Clear '/' draft.
	m.SetInput("")

	// 2. '/models' (ModelSelector) below InputBox and above footer, with live filtering.
	m.openModelSelector(&agent.SelectionRequest{
		CommandID:   "cmd-m",
		Name:        agent.CommandModel,
		Title:       "Select model",
		Cancellable: true,
		Options: []agent.SelectionOption{
			{ID: "gpt-5", Label: "gpt-5", Description: "openai"},
			{ID: "claude-sonnet", Label: "claude-sonnet", Description: "anthropic"},
		},
	})
	assertBelowInputAboveFooter(t, "/models", m.View(), "Type a prompt", "Select model")
	// Type 'c','l' to filter live.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	m = updated.(BasicStateModel)
	filteredView := ansi.Strip(m.View())
	if !strings.Contains(filteredView, "claude-sonnet") || strings.Contains(filteredView, "gpt-5") {
		t.Fatalf("/models live filtering did not narrow options:\n%s", filteredView)
	}
	assertBelowInputAboveFooter(t, "/models filtered", m.View(), "Type a prompt", "claude-sonnet")

	// 3. '/sessions' (SessionBrowser) inline below InputBox and above footer (no alt-screen).
	m, _ = m.openSessionBrowser()
	if m.InAltScreenOverlay || m.ModelSelectorVisible {
		t.Fatalf("openSessionBrowser should stay inline and dismiss ModelSelector: alt=%t modelSel=%t", m.InAltScreenOverlay, m.ModelSelectorVisible)
	}
	m, _ = m.routeSessionBrowserMsg(component.SessionBrowserRowsMsg{
		Request: 1,
		Rows: []component.SessionBrowserRow{
			{ID: "s-1", Directory: "/work/demo", Title: "Demo session", State: wire.SessionStateIdle},
		},
	})
	assertBelowInputAboveFooter(t, "/sessions", m.View(), "Type a prompt", "+ New session")
	assertBelowInputAboveFooter(t, "/sessions row", m.View(), "+ New session", "Demo session")

	// 4. SettingsPalette below InputBox and above footer (dismissing SessionBrowser).
	m, _ = m.openSettingsPalette()
	if m.SessionBrowserVisible || !m.SettingsPaletteVisible {
		t.Fatalf("openSettingsPalette should dismiss SessionBrowser: browser=%t settings=%t", m.SessionBrowserVisible, m.SettingsPaletteVisible)
	}
	assertBelowInputAboveFooter(t, "/settings", m.View(), "Type a prompt", "Enter Key Mode")
}
