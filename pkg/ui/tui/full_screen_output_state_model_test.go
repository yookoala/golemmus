package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestFullScreenCtrlPPersistsTokenPeekSetting(t *testing.T) {
	database := newTestPromptDatabase(t)
	global := GlobalState{
		Data:             database,
		Conversation:     component.NewConversationModel(),
		TokenPeekVisible: true,
	}
	full := NewFullScreenOutputStateModel(global, component.NewOutputBoxModel())
	updated, command := full.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	full = updated.(FullScreenOutputStateModel)
	if full.TokenPeekVisible || command == nil {
		t.Fatalf("Ctrl+P did not toggle and persist token peek: visible=%t command=%t", full.TokenPeekVisible, command != nil)
	}
	message, ok := command().(tuiSettingSaveMsg)
	if !ok || message.err != nil {
		t.Fatalf("Ctrl+P persistence result = %#v", message)
	}
	settings, err := database.GetTUISettings()
	if err != nil || settings[component.SettingKeyTokenPeek] != "false" {
		t.Fatalf("persisted token peek setting = %#v, %v", settings, err)
	}
}

func TestFullScreenOutputSwitchesSubagentConversations(t *testing.T) {
	primary := component.NewConversationModel()
	primary.AppendUserMessage("primary transcript", "", "")
	childConversation := component.NewConversationModel()
	childConversation.AppendUserMessage("child transcript", "", "")
	global := GlobalState{
		Conversation: primary,
		Subagents: []*SubagentTabState{{
			ID: "child-1", Name: "researcher", Conversation: childConversation,
		}},
		ActiveTabID: "child-1",
	}
	full := NewFullScreenOutputStateModel(global, component.NewOutputBoxModelWithConversation(primary))
	if full.OutputBox.Conversation != childConversation || !strings.Contains(full.OutputBox.Content, "child transcript") {
		t.Fatalf("full-screen output did not bind selected subagent: conversation=%p content=%q", full.OutputBox.Conversation, full.OutputBox.Content)
	}

	updated, _ := full.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	full = updated.(FullScreenOutputStateModel)
	if full.ActiveTabID != "" || full.OutputBox.Conversation != primary || !strings.Contains(full.OutputBox.Content, "primary transcript") {
		t.Fatalf("Ctrl+B did not switch full-screen output to primary: active=%q content=%q", full.ActiveTabID, full.OutputBox.Content)
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	full = updated.(FullScreenOutputStateModel)
	if full.ActiveTabID != "child-1" || full.OutputBox.Conversation != childConversation {
		t.Fatalf("Ctrl+N did not switch full-screen output to subagent: active=%q", full.ActiveTabID)
	}
}

func TestFullScreenOutputWrapsContentAndReturnsToBasic(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 80
	model.ViewHeight = 5
	model.SetInput("unsent draft")
	model.OutputBox.AppendUserMessage(strings.Repeat("copyable output ", 8), "", "")
	model.resize(model.ViewWidth, model.ViewHeight)

	updated, command := model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	full, ok := updated.(FullScreenOutputStateModel)
	if !ok || command == nil {
		t.Fatalf("Ctrl+F = %T command:%t, want full-screen model and enterFocusModeCmd (tea.EnterAltScreen)", updated, command != nil)
	}
	if !strings.Contains(full.OutputBox.Content, "\n") {
		t.Fatalf("full-screen output was not application-wrapped: %q", full.OutputBox.Content)
	}
	for row, line := range strings.Split(ansi.Strip(full.View()), "\n") {
		if width := ansi.StringWidth(line); width > full.ViewWidth {
			t.Errorf("view row %d width = %d, want at most %d: %q", row, width, full.ViewWidth, line)
		}
	}
	if !strings.Contains(ansi.Strip(full.View()), "Ready") || !strings.Contains(ansi.Strip(full.View()), "Mouse  Peek  Help [?]") {
		t.Fatalf("full-screen status bar missing: %q", full.View())
	}

	updated, command = full.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	returned, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("Ctrl+C = %T, want basic model", updated)
	}
	if command == nil {
		t.Fatalf("Ctrl+C exiting Focus Mode should emit exitFocusModeCmd (tea.DisableMouse)")
	}
	if returned.InputBox.Value() != "unsent draft" || returned.PromptDraft != "unsent draft" {
		t.Fatalf("return lost draft: widget=%q shared=%q", returned.InputBox.Value(), returned.PromptDraft)
	}
}

func TestFullScreenOutputScrollsAndTracksSharedStatus(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := NewBasicStateModel()
	model.Receiving = true
	model.Initialized = true
	model.ViewWidth = 80
	model.ViewHeight = 4
	for index := 0; index < 8; index++ {
		model.OutputBox.AppendUserMessage(strings.Repeat("output ", 20), "", "")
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
		Content: "\x1b[31munsafe token\x1b[0m",
	}})
	full = updated.(FullScreenOutputStateModel)
	status := ansi.Strip(full.statusBar())
	latestTokenRetained := full.LatestToken == "\x1b[31munsafe token\x1b[0m"
	initialPeekFrame := full.peekFrame
	peekFrame := strings.TrimSpace(fullScreenPeekFrames[full.peekFrame])
	statusVisible := strings.Contains(status, peekFrame+" Streaming")
	peekBlinking := hasANSIBlink(full.statusSegment(full.ViewWidth))
	tokenHidden := !strings.Contains(status, "unsafe token")
	if !latestTokenRetained || !statusVisible || peekBlinking || !tokenHidden {
		t.Fatalf("streaming status/token peek was not retained: latest=%t status=%t blink=%t token-hidden=%t state=%q view=%q", latestTokenRetained, statusVisible, peekBlinking, tokenHidden, full.LatestToken, full.View())
	}
	updated, command := full.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	full = updated.(FullScreenOutputStateModel)
	if full.TokenPeekVisible || full.MouseMode || command != nil || !strings.Contains(ansi.Strip(full.statusSegment(full.ViewWidth)), "● Streaming") || !hasANSIBlink(full.statusSegment(full.ViewWidth)) {
		t.Fatalf("Ctrl+P changed active indication: visible=%t mouse=%t command:%t view=%q", full.TokenPeekVisible, full.MouseMode, command != nil, full.View())
	}
	updated, command = full.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	full = updated.(FullScreenOutputStateModel)
	if !full.MouseMode || command == nil || !strings.Contains(ansi.Strip(full.View()), "Mouse  Peek  Help [?]") {
		t.Fatalf("Ctrl+E did not update shared mouse state: mouse=%t command:%t view=%q", full.MouseMode, command != nil, full.View())
	}
	updated, command = full.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	full = updated.(FullScreenOutputStateModel)
	if !full.TokenPeekVisible || !full.MouseMode || command != nil {
		t.Fatalf("Ctrl+P did not restore peeking: visible=%t mouse=%t command:%t", full.TokenPeekVisible, full.MouseMode, command != nil)
	}
	updated, _ = full.Update(agentEventMsg{event: &agent.Event{Phase: agent.TurnPhaseStreamingText, Content: "next"}})
	full = updated.(FullScreenOutputStateModel)
	peekFrame = strings.TrimSpace(fullScreenPeekFrames[full.peekFrame])
	if full.peekFrame == initialPeekFrame || !strings.Contains(ansi.Strip(full.statusSegment(full.ViewWidth)), peekFrame+" Streaming") || hasANSIBlink(full.statusSegment(full.ViewWidth)) {
		t.Fatalf("active phase lost peek animation: status=%q", full.statusSegment(full.ViewWidth))
	}
}

func TestFullScreenStatusIndicatorFollowsTurnPhases(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	activePhases := []agent.TurnPhase{
		agent.TurnPhaseConnecting,
		agent.TurnPhaseStreamingText,
		agent.TurnPhaseStreamingReasoning,
		agent.TurnPhaseStreamingToolCall,
		agent.TurnPhaseExecutingTool,
		agent.TurnPhaseWaitingForModel,
		agent.TurnPhaseCheckingProvider,
		agent.TurnPhaseProviderReachable,
		agent.TurnPhaseProviderUnavailable,
		agent.TurnPhaseCompacting,
	}
	for _, phase := range activePhases {
		model := NewBasicStateModel()
		model.Receiving = true
		model.TurnPhase = phase
		model.TokenPeekVisible = false
		full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
		indicator := full.activityCell()
		if !strings.Contains(ansi.Strip(indicator), "●") || !hasANSIBlink(indicator) || ansi.StringWidth(indicator) != 1 {
			t.Errorf("phase %q indicator = %q, want one-cell blinking dot", phase, indicator)
		}
		if !strings.Contains(ansi.Strip(full.statusSegment(30)), "●") {
			t.Errorf("phase %q lost active indicator with peek disabled", phase)
		}
	}

	cases := []struct {
		name       string
		phase      agent.TurnPhase
		receiving  bool
		cancel     bool
		sessionErr string
		peek       bool
		wantGlyph  string
		wantStatus string
		wantBlink  bool
		wantColor  string
	}{
		{name: "canceling", phase: agent.TurnPhaseStreamingText, receiving: true, cancel: true, wantGlyph: "●", wantStatus: "Canceling", wantBlink: true, wantColor: "38;2;245;245;245;"},
		{name: "stalled", phase: agent.TurnPhaseNoRecentActivity, receiving: true, wantStatus: "No activity"},
		{name: "inactive provider diagnostic", phase: agent.TurnPhaseProviderUnavailable, wantStatus: "Waiting for model"},
		{name: "ready", phase: agent.TurnPhaseCompleted, wantGlyph: "✓", wantStatus: "Ready", wantColor: "38;2;73;222;128;"},
		{name: "compacted ready", phase: agent.TurnPhaseCompacted, wantGlyph: "✓", wantStatus: "Ready", wantColor: "38;2;73;222;128;"},
		{name: "ready while peeking", phase: agent.TurnPhaseCompleted, peek: true, wantGlyph: "✓", wantStatus: "Ready", wantColor: "38;2;73;222;128;"},
		{name: "initial ready", wantGlyph: "✓", wantStatus: "Ready", wantColor: "38;2;73;222;128;"},
		{name: "canceled", phase: agent.TurnPhaseCanceled, wantStatus: "Canceled"},
		{name: "failed phase", phase: agent.TurnPhaseFailed, wantGlyph: "✕", wantStatus: "Failed", wantColor: "38;2;248;113;113;"},
		{name: "failed while peeking", phase: agent.TurnPhaseFailed, peek: true, wantGlyph: "✕", wantStatus: "Failed", wantColor: "38;2;248;113;113;"},
		{name: "session error wins", phase: agent.TurnPhaseStreamingText, receiving: true, sessionErr: "stream failed", wantGlyph: "✕", wantStatus: "Failed", wantColor: "38;2;248;113;113;"},
		{name: "session error while peeking", phase: agent.TurnPhaseStreamingText, receiving: true, sessionErr: "stream failed", peek: true, wantGlyph: "✕", wantStatus: "Failed", wantColor: "38;2;248;113;113;"},
		{name: "inactive while peeking", phase: agent.TurnPhaseNoRecentActivity, receiving: true, peek: true, wantStatus: "No activity"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			model := NewBasicStateModel()
			model.Receiving = test.receiving
			model.CancelRequested = test.cancel
			model.SessionError = test.sessionErr
			model.TurnPhase = test.phase
			model.TokenPeekVisible = test.peek
			if test.peek {
				model.LatestToken = "latest token"
			}
			full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
			indicator := full.activityCell()
			if ansi.Strip(indicator) != test.wantGlyph || hasANSIBlink(indicator) != test.wantBlink {
				t.Errorf("indicator = %q, want glyph %q blink=%t", indicator, test.wantGlyph, test.wantBlink)
			}
			wantWidth := 0
			if test.wantGlyph != "" {
				wantWidth = 1
			}
			if width := ansi.StringWidth(indicator); width != wantWidth {
				t.Errorf("indicator width = %d, want %d cells", width, wantWidth)
			}
			segment := full.statusSegment(30)
			if !strings.Contains(ansi.Strip(segment), test.wantStatus) {
				t.Errorf("status segment %q missing %q", ansi.Strip(segment), test.wantStatus)
			}
			if test.wantGlyph != "" && !strings.Contains(indicator, test.wantColor) {
				t.Errorf("indicator %q missing expected style for %q", indicator, test.wantGlyph)
			}
		})
	}
}

func TestFullScreenStatusIndicatorStopsBlinkingOnCompletion(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := NewBasicStateModel()
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseStreamingText
	model.TokenPeekVisible = false
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	if !hasANSIBlink(full.activityCell()) {
		t.Fatal("streaming indicator is not blinking before completion")
	}

	updated, _ := full.Update(agentEventMsg{event: &agent.Event{
		Phase: agent.TurnPhaseCompleted,
		End:   true,
	}})
	full = updated.(FullScreenOutputStateModel)
	indicator := full.activityCell()
	if full.Receiving || ansi.Strip(indicator) != "✓" || hasANSIBlink(indicator) {
		t.Fatalf("completion did not settle indicator: receiving=%t indicator=%q", full.Receiving, indicator)
	}
}

func hasANSIBlink(text string) bool {
	return strings.Contains(text, "\x1b[5m") || strings.Contains(text, "\x1b[5;") || strings.Contains(text, ";5m") || strings.Contains(text, ";5;")
}

func TestFullScreenStatusSegmentRestoresBackgroundAfterActivityCell(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := NewBasicStateModel()
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseStreamingText
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)

	segment := full.statusSegment(20)
	want := full.activityCell() + fullScreenStatusBarStyle.Render(" ") + fullScreenStatusBarStyle.Render("Streaming")
	if !strings.Contains(segment, want) {
		t.Fatalf("status text does not restore the bar background after activity: %q", segment)
	}
}

func TestFullScreenOutputStatusBarSegmentsAndHelp(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 90
	model.ViewHeight = 14
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseStreamingText
	model.OutputBox.AppendUserMessage(strings.Repeat("transcript line ", 16), "", "")
	model.resize(model.ViewWidth, model.ViewHeight)
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)

	left, center, right := fullScreenStatusColumnWidths(full.ViewWidth)
	if left != 30 || center != 30 || right != 30 {
		t.Fatalf("status widths = %d,%d,%d, want equal thirds", left, center, right)
	}
	bar := ansi.Strip(full.statusBar())
	rightColumn := ansi.Cut(bar, left+center, full.ViewWidth)
	if ansi.StringWidth(bar) != full.ViewWidth || !strings.Contains(ansi.Cut(bar, 0, left), "Streaming") || !strings.Contains(ansi.Cut(bar, left, left+center), "100%") || strings.TrimSpace(rightColumn) != "Mouse  Peek  Help [?]" || !strings.HasSuffix(rightColumn, "Mouse  Peek  Help [?]") {
		t.Fatalf("unexpected status bar segments: %q", bar)
	}
	if fullScreenStatusBarStyle.GetBackground() != lipgloss.Color("#4A4A4A") {
		t.Fatalf("status segment lacks dark-grey ANSI styling: %q", full.statusSegment(left))
	}
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })
	rightModes := full.mouseHelpSegment(right)
	if !strings.Contains(rightModes, fullScreenStatusInactiveStyle.Render("Mouse")) || !strings.Contains(rightModes, fullScreenStatusActiveStyle.Render("Peek")) {
		t.Fatalf("unexpected inactive/active mode colors: %q", rightModes)
	}
	full.MouseMode = true
	full.TokenPeekVisible = false
	rightModes = full.mouseHelpSegment(right)
	if !strings.Contains(rightModes, fullScreenStatusActiveStyle.Render("Mouse")) || !strings.Contains(rightModes, fullScreenStatusInactiveStyle.Render("Peek")) {
		t.Fatalf("unexpected active/inactive mode colors: %q", rightModes)
	}
	full.MouseMode = false
	full.TokenPeekVisible = true
	if strings.Contains(full.statusBar(), "[7m") {
		t.Fatalf("status bar uses inverse styling: %q", full.statusBar())
	}
	full.TokenPeekVisible = false
	updated, _ := full.Update(tea.WindowSizeMsg{Width: 61, Height: 14})
	full = updated.(FullScreenOutputStateModel)
	updated, _ = full.Update(agentEventMsg{event: &agent.Event{Phase: agent.TurnPhaseStreamingText, Content: "resized stream"}})
	full = updated.(FullScreenOutputStateModel)
	left, center, right = fullScreenStatusColumnWidths(full.ViewWidth)
	if left != 20 || center != 20 || right != 21 || ansi.StringWidth(ansi.Strip(full.statusBar())) != full.ViewWidth || !strings.Contains(ansi.Strip(full.statusSegment(left)), "●") || !hasANSIBlink(full.statusSegment(left)) {
		t.Fatalf("resized streaming bar is invalid: widths=%d,%d,%d bar=%q", left, center, right, full.statusBar())
	}

	offsetBeforeHelp := full.OutputBox.Viewport.YOffset
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	full = updated.(FullScreenOutputStateModel)
	help := ansi.Strip(full.View())
	if !full.HelpVisible || !strings.Contains(help, "FOCUS MODE KEYS") || !strings.Contains(help, "Esc") || !strings.Contains(help, "q Ctrl+C") || !strings.Contains(help, "Ctrl+P") || !strings.Contains(help, "Ctrl+E") || !strings.Contains(help, "?") || !strings.Contains(help, "'") || !strings.Contains(help, "Up/k Down/j") || !strings.Contains(help, "PgUp/PgDn Home/End") {
		t.Fatalf("? did not open help: %q", full.View())
	}
	if full.OutputBox.Viewport.YOffset != offsetBeforeHelp || full.MouseMode {
		t.Fatalf("opening help changed local output state: offset=%d mouse=%t", full.OutputBox.Viewport.YOffset, full.MouseMode)
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	full = updated.(FullScreenOutputStateModel)
	if full.HelpVisible {
		t.Fatal("? did not close help")
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	full = updated.(FullScreenOutputStateModel)
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyEsc})
	full = updated.(FullScreenOutputStateModel)
	if full.HelpVisible {
		t.Fatal("Esc did not close help")
	}
	for _, key := range []tea.KeyMsg{{Type: tea.KeyCtrlC}, {Type: tea.KeyRunes, Runes: []rune{'q'}}} {
		updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
		full = updated.(FullScreenOutputStateModel)
		updated, command := full.Update(key)
		if _, ok := updated.(BasicStateModel); !ok || command == nil {
			t.Fatalf("%s from help = %T command:%t, want basic model and exitFocusModeCmd", key.String(), updated, command != nil)
		}
		full = NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	}
}

func TestFullScreenOutputStatusBarFitsNarrowAndOneRowWindows(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 18
	model.ViewHeight = 3
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseStreamingText
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	for _, size := range []tea.WindowSizeMsg{{Width: 18, Height: 3}, {Width: 3, Height: 1}, {Width: 0, Height: 0}} {
		updated, _ := full.Update(size)
		full = updated.(FullScreenOutputStateModel)
		view := ansi.Strip(full.View())
		if size.Width == 0 || size.Height == 0 {
			if view != "" {
				t.Fatalf("zero-sized view = %q, want empty", view)
			}
			continue
		}
		for row, line := range strings.Split(view, "\n") {
			if width := ansi.StringWidth(line); width > size.Width {
				t.Errorf("%dx%d row %d width = %d, want <= %d: %q", size.Width, size.Height, row, width, size.Width, line)
			}
		}
		if size.Height == 1 && strings.Contains(view, "\n") {
			t.Fatalf("one-row view has transcript rows: %q", view)
		}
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
		Description: "diagnostic details",
		Options:     []agent.SelectionOption{{ID: "model-a", Label: "Model A"}},
		Cancellable: true,
	}

	updated, command := full.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: selection}, events: events})
	returned, ok := updated.(BasicStateModel)
	if !ok || command == nil {
		t.Fatalf("selection event = %T command:%t, want basic selector and stream-read command", updated, command != nil)
	}
	if !returned.ModelSelectorVisible || returned.Selection == nil || returned.Selection.CommandID != selection.CommandID || returned.ModelSelector.Title != selection.Title || returned.ModelSelector.Description != selection.Description || returned.Focus != FocusModelSelector {
		t.Fatalf("selection was not restored to basic mode: %+v", returned)
	}

	events <- &agent.Event{TurnID: "selection-turn", Phase: agent.TurnPhaseStreamingText, Content: "continued stream"}
	var next agentEventMsg
	var found bool
	msg := command()
	if batch, isBatch := msg.(tea.BatchMsg); isBatch {
		for _, subCmd := range batch {
			if subCmd == nil {
				continue
			}
			if ev, ok := subCmd().(agentEventMsg); ok {
				next = ev
				found = true
				break
			}
		}
	} else if ev, ok := msg.(agentEventMsg); ok {
		next = ev
		found = true
	}
	if !found || next.event == nil || next.event.Content != "continued stream" {
		t.Fatalf("selection continuation = %#v, want next stream event", msg)
	}
	updated, _ = returned.Update(next)
	returned = updated.(BasicStateModel)
	if returned.LatestToken != "continued stream" || !strings.Contains(returned.OutputBox.Content, "continued stream") {
		t.Fatalf("continued stream was lost after selection return: token=%q output=%q", returned.LatestToken, returned.OutputBox.Content)
	}
}

func TestFullScreenOutputPreservesReasoningANSIFormattingWhenScrolledPastBlockStart(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 40
	model.ViewHeight = 4
	model.OutputBox.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1",
		Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning,
		Content: "first thinking row\nsecond thinking row\nthird thinking row\nfourth thinking row",
	})
	model.resize(model.ViewWidth, model.ViewHeight)
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	gotLines := strings.Split(ansi.Strip(full.OutputBox.Content), "\n")
	var rStart int
	found := false
	for _, span := range full.OutputBox.ItemRows {
		rStart = span.Start
		found = true
		break
	}
	if !found || len(gotLines) < rStart+3 || !strings.Contains(gotLines[rStart], "Thinking...") || gotLines[rStart+1] != "▎ " || gotLines[rStart+2] != "▎ first thinking row" {
		t.Fatalf("full-screen reasoning label + blank bar line mismatch: %q", ansi.Strip(full.OutputBox.Content))
	}
	full.OutputBox.Viewport.SetYOffset(rStart + 2)

	viewLines := strings.Split(full.View(), "\n")
	contentLines := viewLines[:full.contentHeight()]
	if strings.Contains(ansi.Strip(strings.Join(contentLines, "\n")), "Thinking...") {
		t.Fatalf("expected Thinking... prefix to be scrolled above view, got %q", contentLines)
	}
	for row, line := range contentLines {
		if strings.TrimSpace(ansi.Strip(line)) == "" {
			continue
		}
		if !strings.HasPrefix(ansi.Strip(line), "▎ ") || !strings.Contains(line, "\x1b[38;5;245m") || !strings.HasSuffix(line, "\x1b[0m") {
			t.Fatalf("full-screen row %d lost reasoning ANSI formatting: %q", row, line)
		}
	}
}

func TestFullScreenOutputPreservesSandboxInitiatingStatusAndGating(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth = 100
	model.ViewHeight = 20

	updated, _ := model.Update(agentEventMsg{
		event: &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    "fs-init-1",
				Label: "Go Dev (Light Sandbox)",
				State: agent.SandboxStateRunning,
				Text:  "Starting sandbox Go Dev...",
			},
		},
	})
	model = updated.(BasicStateModel)

	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	if !fullScreenTurnIsActive(full.GlobalState) || fullScreenTurnIsReady(full.GlobalState) {
		t.Fatal("expected full-screen view to reflect active sandbox initiation")
	}
	if got := fullScreenTurnStatus(full.GlobalState); got != "Starting sandbox" {
		t.Fatalf("fullScreenTurnStatus = %q, want Starting sandbox", got)
	}
	if got := compactFullScreenTurnStatus(full.GlobalState); got != "Sandbox" {
		t.Fatalf("compactFullScreenTurnStatus = %q, want Sandbox", got)
	}

	// Terminal event received while in full-screen view unlocks state when returning to basic
	updatedFull, _ := full.Update(agentEventMsg{
		event: &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    "fs-init-1",
				Label: "Go Dev (Light Sandbox)",
				State: agent.SandboxStateSucceeded,
				Text:  "Sandbox ready",
			},
		},
	})
	full = updatedFull.(FullScreenOutputStateModel)
	if full.GlobalState.isSandboxInitiating() {
		t.Fatal("expected sandboxInitiating cleared in full-screen view on succeeded event")
	}
}

func TestFullScreenOutputStateModelSyncsProviderLiveStatus(t *testing.T) {
	start := time.Date(2026, 12, 5, 10, 30, 0, 0, time.Local)
	global := GlobalState{
		Initialized:  true,
		ViewWidth:    80,
		ViewHeight:   20,
		Conversation: component.NewConversationModel(),
		nowFunc:      func() time.Time { return time.Date(2026, 12, 5, 10, 30, 15, 0, time.Local) },
		TurnState: TurnState{
			Receiving:    true,
			ActiveTurnID: "turn-1",
			TurnPhase:    agent.TurnPhaseConnecting,
			LastActivity: start,
		},
	}
	full := NewFullScreenOutputStateModel(global, component.NewOutputBoxModelWithConversation(global.Conversation))
	updated, _ := full.Update(activityTickMsg(start.Add(6 * time.Second)))
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.LiveStatus != "Connecting... 6s" {
		t.Fatalf("full-screen LiveStatus = %q, want %q", full.OutputBox.LiveStatus, "Connecting... 6s")
	}

	updated, _ = full.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeOperation,
		Phase:      agent.TurnPhaseProviderReachable,
		OccurredAt: time.Date(2026, 12, 5, 10, 30, 15, 0, time.Local),
	}})
	full = updated.(FullScreenOutputStateModel)
	full.syncLiveStatus(start.Add(15 * time.Second))
	if full.OutputBox.LiveStatus != "⚠ Waiting for provider (reachable at 10:30)... 15s" {
		t.Fatalf("full-screen LiveStatus when reachable = %q", full.OutputBox.LiveStatus)
	}

	updated, _ = full.Update(agentEventMsg{event: &agent.Event{
		TurnID: "turn-1",
		Phase:  agent.TurnPhaseCompleted,
		End:    true,
	}})
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.LiveStatus != "" {
		t.Fatalf("full-screen LiveStatus after turn completion = %q, want empty", full.OutputBox.LiveStatus)
	}
}

func TestFullScreenRewindPreviewCentersHighlightAndReturnsToPicker(t *testing.T) {
	previewConv := component.NewConversationModel()
	for i := 1; i <= 12; i++ {
		turnID := "t" + string(rune('a'+i-1))
		previewConv.AppendUserMessageForTurn("user:"+turnID, turnID, "Prompt number "+turnID, "", "")
		previewConv.AppendEvent(&agent.Event{
			TurnID:  turnID,
			Type:    agent.EventTypeText,
			Content: strings.Repeat("reply line\n", 4),
		})
	}

	entries := []component.RewindPickerEntry{
		{ID: "cp-1", Kind: "prompt", Prompt: "Prompt number ta", TurnID: "ta", ItemID: "user:ta"},
		{ID: "cp-6", Kind: "prompt", Prompt: "Prompt number tf", TurnID: "tf", ItemID: "user:tf"},
		{ID: "cp-12", Kind: "prompt", Prompt: "Prompt number tl", TurnID: "tl", ItemID: "user:tl"},
	}
	picker := component.NewRewindPickerModel(component.RewindModeRewind, entries, 3, false)
	picker, _ = picker.Update(tea.KeyMsg{Type: tea.KeyUp}) // highlight cp-6

	global := GlobalState{
		Initialized:  true,
		ViewWidth:    80,
		ViewHeight:   20,
		Conversation: component.NewConversationModel(),
	}
	full := NewRewindPreviewFullScreenModel(global, previewConv, "user:tf", picker)

	view := ansi.Strip(full.View())
	if !strings.Contains(view, "REWIND TARGET") {
		t.Fatalf("preview view missing REWIND TARGET highlight:\n%s", view)
	}
	if !strings.Contains(view, "REWIND PREVIEW") {
		t.Fatalf("preview status bar missing REWIND PREVIEW label:\n%s", view)
	}
	if full.OutputBox.Viewport.YOffset == 0 {
		t.Fatal("preview viewport did not scroll to center middle prompt user:tf")
	}

	// Enter inside preview must NOT confirm or exit preview.
	updated, cmd := full.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if _, stillFull := updated.(FullScreenOutputStateModel); !stillFull || cmd != nil {
		t.Fatalf("Enter in rewind preview returned (%T, %v), want FullScreenOutputStateModel and nil cmd", updated, cmd)
	}

	// Esc exits preview back to BasicStateModel with RewindPicker still open on cp-6.
	updated, _ = updated.Update(tea.KeyMsg{Type: tea.KeyEsc})
	basic, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("Esc in rewind preview returned %T, want BasicStateModel", updated)
	}
	if !basic.RewindPickerVisible {
		t.Fatal("Esc from rewind preview did not reopen RewindPicker")
	}
	hl, ok := basic.RewindPicker.HighlightedEntry()
	if !ok || hl.ID != "cp-6" {
		t.Fatalf("reopened picker highlight = %+v (ok=%t), want cp-6", hl, ok)
	}
}

func TestUnifiedFocusModeSubagentControlsAndWidgetHints(t *testing.T) {
	client := &subagentControlTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = updated.(BasicStateModel)

	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-1", Name: "researcher", Status: agent.SubagentStatusRunning, Background: false,
			Setup: &agent.SubagentSetup{
				ProfileName: "researcher", ModelID: "gpt-5", ProviderName: "OpenAI",
				Prompt: "Inspect focus mode", AllowedTools: []string{"read"},
			},
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-2",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-2", Name: "reviewer", Status: agent.SubagentStatusSucceeded, Background: true,
		},
	}})
	m = updated.(BasicStateModel)

	// Open sub-1 via Ctrl+N -> enters unified Focus Mode (hides InputBox & Sidebar).
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+N to subagent returned %T, want FullScreenOutputStateModel", updated)
	}
	view := ansi.Strip(fs.View())
	for _, want := range []string{"Subagent: researcher [running fg]", "[x] Stop", "[b] Background", "[←/→] Switch", "[Esc] Back"} {
		if !strings.Contains(view, want) {
			t.Fatalf("subagent Focus Mode missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "STATUS / API") {
		t.Fatalf("Focus Mode should hide Sidebar:\n%s", view)
	}

	// 'b' backgrounds foreground running subagent.
	updated, bgCmd := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}})
	fs = updated.(FullScreenOutputStateModel)
	if bgCmd == nil {
		t.Fatal("expected backgroundSubagentCmd on 'b'")
	}
	updated, _ = fs.Update(bgCmd())
	fs = updated.(FullScreenOutputStateModel)
	if client.backgroundedID != "sub-1" {
		t.Fatalf("backgroundedID = %q, want sub-1", client.backgroundedID)
	}

	// 'x' twice terminates subagent.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	fs = updated.(FullScreenOutputStateModel)
	if !strings.Contains(ansi.Strip(fs.statusBar()), "Press [x] again to stop researcher") {
		t.Fatalf("missing stop confirm bar: %q", ansi.Strip(fs.statusBar()))
	}
	updated, stopCmd := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	fs = updated.(FullScreenOutputStateModel)
	if stopCmd == nil {
		t.Fatal("expected terminateSubagentCmd on second 'x'")
	}
	updated, _ = fs.Update(stopCmd())
	fs = updated.(FullScreenOutputStateModel)
	if client.terminatedID != "sub-1" {
		t.Fatalf("terminatedID = %q, want sub-1", client.terminatedID)
	}

	// Right arrow switches to finished sub-2, showing [d] Dismiss; 'd' dismisses it.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-2" || !strings.Contains(ansi.Strip(fs.statusBar()), "[d] Dismiss") {
		t.Fatalf("expected sub-2 with [d] Dismiss, got tab=%q bar=%q", fs.ActiveTabID, ansi.Strip(fs.statusBar()))
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if _, isBasic := updated.(BasicStateModel); !isBasic {
		t.Fatalf("dismissing active sub-2 should return to Primary BasicStateModel, got %T", updated)
	}

	// Selecting an inline bash widget in Focus Mode switches bottom bar to widget-specific hints; Esc deselects without exiting.
	basic := updated.(BasicStateModel)
	basic.OutputBox.AppendUserMessage("run cmd", "gpt-5", "openai")
	_ = basic.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
	_ = basic.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-bash", Name: "bash", Arguments: `{"command":"echo hi"}`, Intent: "Run echo",
			State: agent.ToolCallStateStarted,
		},
	})
	_ = basic.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-bash", Name: "bash", Arguments: `{"command":"echo hi"}`, Intent: "Run echo",
			Result: `{"status":"success","stdout":"hi\n"}`, State: agent.ToolCallStateSucceeded,
		},
	})
	updated, _ = basic.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs = updated.(FullScreenOutputStateModel)
	bashID := fs.OutputBox.FocusedItemID()
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if !fs.OutputBox.ExpandedItems[bashID] || fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("expected bash widget expanded without capture on Enter in Focus Mode, expanded=%v captured=%q", fs.OutputBox.ExpandedItems[bashID], fs.OutputBox.CapturedItemID)
	}
	// Single Esc exits Focus Mode immediately when not captured!
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if _, isBasic := updated.(BasicStateModel); !isBasic {
		t.Fatalf("single Esc should exit Focus Mode to BasicStateModel when not captured, got %T", updated)
	}
}

func TestMouseHoverClickInlineControlsAndFocusModeBottomBar(t *testing.T) {
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prevProfile) })

	client := &subagentControlTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = updated.(BasicStateModel)
	m.MouseMode = true

	m.OutputBox.AppendUserMessage("hello", "gpt-5", "openai")
	_ = m.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
	_ = m.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-bash-mouse", Name: "bash", Arguments: `{"command":"echo out && echo err >&2"}`, Intent: "Run mouse test",
			State: agent.ToolCallStateStarted,
		},
	})
	_ = m.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-bash-mouse", Name: "bash", Arguments: `{"command":"echo out && echo err >&2"}`, Intent: "Run mouse test",
			Result: `{"status":"success","stdout":"out\n","stderr":"err\n"}`, State: agent.ToolCallStateSucceeded,
		},
	})
	bashItemID := m.OutputBox.FindBashItemID("", "c-bash-mouse")
	if bashItemID == "" {
		t.Fatal("missing bash item in transcript")
	}

	// 1. Main UI retires mouse mode: mouse motion in BasicStateModel is ignored and never sets Hovered.
	bashRow := m.OutputBox.ItemRows[bashItemID].Start
	updated, _ = m.Update(tea.MouseMsg{X: 4, Y: bashRow, Action: tea.MouseActionMotion})
	m = updated.(BasicStateModel)
	if m.OutputBox.Hovered || strings.Contains(ansi.Strip(m.OutputBox.Content), "▌") {
		t.Fatalf("Main UI should ignore mouse motion: hovered=%v", m.OutputBox.Hovered)
	}

	// 2. Enter Focus Mode (emits EnableMouseAllMotion when MouseMode is on) and test hover, click-to-expand, inline [Stderr] hit click, and bottom-bar click.
	updated, enterCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	if enterCmd == nil {
		t.Fatal("expected Ctrl+F with MouseMode=true to emit enterFocusModeCmd")
	}
	fs := updated.(FullScreenOutputStateModel)
	fs.MouseMode = true

	// Hover over the first real transcript row (user message Line 0, below the welcome banner).
	firstTranscriptRow := -1
	for r, owner := range fs.OutputBox.RowOwners {
		if owner != "" {
			firstTranscriptRow = r
			break
		}
	}
	if firstTranscriptRow <= 0 {
		t.Fatalf("expected non-empty transcript row below welcome banner, got %d", firstTranscriptRow)
	}
	updated, _ = fs.Update(tea.MouseMsg{X: 3, Y: firstTranscriptRow - fs.OutputBox.Viewport.YOffset, Action: tea.MouseActionMotion})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.FocusedRow != firstTranscriptRow {
		t.Fatalf("Focus Mode hover row = %d, want %d", fs.OutputBox.FocusedRow, firstTranscriptRow)
	}

	// Click collapsed bash Line 0 -> expands it without capturing.
	bashRow = fs.OutputBox.ItemRows[bashItemID].Start
	updated, _ = fs.Update(tea.MouseMsg{X: 5, Y: bashRow - fs.OutputBox.Viewport.YOffset, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != "" || !fs.OutputBox.ExpandedItems[bashItemID] {
		t.Fatalf("clicking collapsed bash did not expand without capturing: captured=%q expanded=%v", fs.OutputBox.CapturedItemID, fs.OutputBox.ExpandedItems[bashItemID])
	}

	// Click [Stderr] inline control inside the expanded bash widget -> filters stderr without collapsing!
	var stderrHit component.MouseHitRegion
	for _, h := range fs.OutputBox.HitRegions {
		if h.ItemID == bashItemID && h.Action == "bash_filter_stderr" {
			stderrHit = h
			break
		}
	}
	if stderrHit.Action == "" {
		t.Fatalf("missing bash_filter_stderr hit region in Focus Mode")
	}
	updated, _ = fs.Update(tea.MouseMsg{X: stderrHit.StartX, Y: stderrHit.Row - fs.OutputBox.Viewport.YOffset, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.InlineBash[bashItemID].Filter != component.BashStreamFilterStderr || !fs.OutputBox.ExpandedItems[bashItemID] {
		t.Fatalf("clicking [Stderr] failed: filter=%q expanded=%v", fs.OutputBox.InlineBash[bashItemID].Filter, fs.OutputBox.ExpandedItems[bashItemID])
	}

	// Click Help [?] chip on Primary Focus Mode bottom bar -> opens help modal!
	primaryBar := ansi.Strip(fs.statusBar())
	helpIdx := strings.Index(primaryBar, "Help [?]")
	if helpIdx < 0 {
		t.Fatalf("missing Help [?] in primary Focus Mode bar: %q", primaryBar)
	}
	updated, _ = fs.Update(tea.MouseMsg{X: ansi.StringWidth(primaryBar[:helpIdx]) + 1, Y: fs.contentHeight(), Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	fs = updated.(FullScreenOutputStateModel)
	if !fs.HelpVisible {
		t.Fatal("clicking Help [?] chip did not open help overlay")
	}
}

func TestFocusModeCtrlNCtrlBClearsCaptureAndFocusesNewTabLastRow(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = updated.(BasicStateModel)

	m.OutputBox.AppendUserMessage("primary prompt", "gpt-5", "openai")
	_ = m.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
	_ = m.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText,
		Content: "| ColumnAlphaVeryLongHeader | ColumnBetaVeryLongHeader | ColumnGammaVeryLongHeader | ColumnDeltaVeryLongHeader | ColumnEpsilonVeryLongHeader |\n|---|---|---|---|---|\n| val-alpha-long-1 | val-beta-long-2 | val-gamma-long-3 | val-delta-long-4 | val-epsilon-long-5 |\n",
	})
	_ = m.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateSucceeded})
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-tab-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-tab-1", Name: "researcher", Status: agent.SubagentStatusRunning,
			Setup: &agent.SubagentSetup{ProfileName: "researcher", Prompt: "Check tabs"},
		},
	}})
	m = updated.(BasicStateModel)

	// Enter Focus Mode on Primary and capture the overflowing markdown table.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := updated.(FullScreenOutputStateModel)
	var tableID string
	for id := range fs.OutputBox.CapturableItems {
		tableID = id
		break
	}
	if tableID == "" {
		t.Fatal("expected overflowing table in CapturableItems")
	}
	fs.OutputBox.FocusItem(tableID)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("expected table %q captured before Ctrl+N, got %q", tableID, fs.OutputBox.CapturedItemID)
	}
	if !strings.Contains(ansi.Strip(fs.statusBar()), "[Esc] Release") {
		t.Fatalf("expected captured table hints before Ctrl+N, got %q", ansi.Strip(fs.statusBar()))
	}

	// Ctrl+N switches to sub-tab-1: must clear CapturedItemID, focus last row of sub-tab-1, and show subagent session hints.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-tab-1" {
		t.Fatalf("ActiveTabID = %q, want sub-tab-1", fs.ActiveTabID)
	}
	if fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("Ctrl+N retained stale capture: id=%q", fs.OutputBox.CapturedItemID)
	}
	if fs.OutputBox.FocusedRow < 0 || fs.OutputBox.FocusedItemID() == "" {
		t.Fatalf("Ctrl+N did not focus last row of subagent tab: row=%d owner=%q", fs.OutputBox.FocusedRow, fs.OutputBox.FocusedItemID())
	}
	if bar := ansi.Strip(fs.statusBar()); !strings.Contains(bar, "[x] Stop") || !strings.Contains(bar, "[Esc] Back") {
		t.Fatalf("Ctrl+N did not restore subagent session hints: %q", bar)
	}

	// Simulate capture on sub-tab-1 and Ctrl+B back to Primary.
	fs.OutputBox.CapturedItemID = "table:sub:0"
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "" {
		t.Fatalf("ActiveTabID after Ctrl+B = %q, want primary", fs.ActiveTabID)
	}
	if fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("Ctrl+B retained stale capture: id=%q", fs.OutputBox.CapturedItemID)
	}
	if fs.OutputBox.FocusedRow < 0 || fs.OutputBox.FocusedItemID() == "" {
		t.Fatalf("Ctrl+B did not focus last row of primary tab: row=%d owner=%q", fs.OutputBox.FocusedRow, fs.OutputBox.FocusedItemID())
	}
	if bar := ansi.Strip(fs.statusBar()); !strings.Contains(bar, "Help [?]") {
		t.Fatalf("Ctrl+B did not restore primary session bar: %q", bar)
	}
}

func TestSessionSwitchClearsOutputBoxCaptureFocusHoverAndInlineStates(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	m.OutputBox.AppendUserMessage("old session prompt", "gpt-5", "openai")
	m.OutputBox.CapturedItemID = "table:old:0"
	m.OutputBox.FocusedRow = 42
	m.OutputBox.Hovered = true
	m.OutputBox.InlineBash["old-bash"] = &component.InlineBashState{Filter: component.BashStreamFilterStderr}
	m.OutputBox.InlineTables["table:old:0"] = &component.InlineTableState{ScrollX: 8}
	m.OutputBox.SetBashLiveData(map[string]component.BashModalData{
		"old-call": {JobID: "old-job", CallID: "old-call", State: "running"},
	}, true)

	// Switch to a new session via sessionBrowserAttachResultMsg.
	updated, _ = m.Update(sessionBrowserAttachResultMsg{
		Row: component.SessionBrowserRow{ID: "sess-new", Title: "New Session"},
		Attach: wire.SessionsAttachResult{
			SessionID: "sess-new",
			Role:      "viewer",
		},
		Window: wire.Window{},
	})
	m = updated.(BasicStateModel)

	if m.OutputBox.CapturedItemID != "" {
		t.Fatalf("session switch retained capture: id=%q", m.OutputBox.CapturedItemID)
	}
	if m.OutputBox.FocusedRow != -1 {
		t.Fatalf("session switch retained FocusedRow=%d, want -1", m.OutputBox.FocusedRow)
	}
	if m.OutputBox.Hovered {
		t.Fatal("session switch retained Hovered=true")
	}
	if len(m.OutputBox.BashLiveData) != 0 {
		t.Fatalf("session switch retained BashLiveData=%+v", m.OutputBox.BashLiveData)
	}
	if m.OutputBox.CanTerminateBash {
		t.Fatal("session switch to viewer role retained CanTerminateBash=true")
	}
	if len(m.OutputBox.InlineBash) != 0 || len(m.OutputBox.InlineTables) != 0 {
		t.Fatalf("session switch retained inline states: bash=%+v tables=%+v", m.OutputBox.InlineBash, m.OutputBox.InlineTables)
	}

	// Verify refreshTranscript also defensively prunes stale CapturedItemID and out-of-range FocusedRow.
	m.OutputBox.CapturedItemID = "table:nonexistent:0"
	m.OutputBox.FocusedRow = 999
	m.OutputBox.Refresh()
	if m.OutputBox.CapturedItemID != "" {
		t.Fatalf("refreshTranscript did not prune stale capture: id=%q", m.OutputBox.CapturedItemID)
	}
	if m.OutputBox.FocusedRow >= len(m.OutputBox.RowOwners) {
		t.Fatalf("refreshTranscript did not clamp FocusedRow=%d (len=%d)", m.OutputBox.FocusedRow, len(m.OutputBox.RowOwners))
	}
}

func TestSpawnSubagentOpenButtonEntersFocusMode(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	m.OutputBox.AppendUserMessage("spawn a helper", "gpt-5", "openai")
	_ = m.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
	_ = m.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-spawn", Name: "spawn_subagent", Intent: "Spawn researcher",
			Arguments: `{"agent":"researcher","prompt":"Check code"}`,
			State:     agent.ToolCallStateStarted,
		},
	})
	_ = m.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1",
		ToolCall: &agent.ToolCallEvent{
			CallID: "c-spawn", Name: "spawn_subagent", Intent: "Spawn researcher",
			Arguments: `{"agent":"researcher","prompt":"Check code"}`,
			Result:    `{"subagent_id":"sub-open-1","status":"succeeded","output":"Finished audit"}`,
			State:     agent.ToolCallStateSucceeded,
		},
	})
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-open-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-open-1", Name: "researcher", Status: agent.SubagentStatusSucceeded,
			Setup: &agent.SubagentSetup{SessionID: "sub-open-1", ProfileName: "researcher", Prompt: "Check code"},
		},
	}})
	m = updated.(BasicStateModel)

	// Enter Focus Mode, expand & select spawn_subagent, click [Open Subagent] -> steps into sub-open-1 Focus Mode.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := updated.(FullScreenOutputStateModel)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	var openHit component.MouseHitRegion
	for _, h := range fs.OutputBox.HitRegions {
		if h.Action == "open_subagent:sub-open-1" {
			openHit = h
			break
		}
	}
	if openHit.Action == "" {
		t.Fatalf("missing [Open Subagent] hit region in Focus Mode: %+v", fs.OutputBox.HitRegions)
	}
	updated, cmd := fs.Update(tea.MouseMsg{X: openHit.StartX, Y: openHit.Row - fs.OutputBox.Viewport.YOffset, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	fs = updated.(FullScreenOutputStateModel)
	if cmd == nil {
		t.Fatal("clicking [Open Subagent] did not emit OpenSubagentFocusMsg")
	}
	if raw := cmd(); raw != nil {
		if batch, isBatch := raw.(tea.BatchMsg); isBatch {
			for _, sub := range batch {
				if sub == nil {
					continue
				}
				if msg, ok := sub().(subagentTranscriptMsg); ok {
					updated, _ = fs.Update(msg)
					fs = updated.(FullScreenOutputStateModel)
					break
				}
			}
		} else {
			updated, _ = fs.Update(raw)
			fs = updated.(FullScreenOutputStateModel)
		}
	}
	if fs.ActiveTabID != "sub-open-1" {
		t.Fatalf("ActiveTabID = %q, want sub-open-1", fs.ActiveTabID)
	}
}

func TestFocusModeUnselectedActionBarAndDismissedSubagentOpen(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Add two subagent tabs: sub-1 (running, with an expanded bash tool) and sub-2 (ended & dismissed).
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-1", Name: "worker-1", Status: agent.SubagentStatusRunning,
			Setup: &agent.SubagentSetup{SessionID: "sub-1", ProfileName: "worker-1", Prompt: "Run bash"},
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-2",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-2", Name: "worker-2", Status: agent.SubagentStatusSucceeded,
			Setup: &agent.SubagentSetup{SessionID: "sub-2", ProfileName: "worker-2", Prompt: "Done"},
		},
	}})
	m = updated.(BasicStateModel)
	for _, tab := range m.Subagents {
		if tab.ID == "sub-2" {
			tab.Dismissed = true
		}
		if tab.ID == "sub-1" {
			_ = tab.Conversation.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
			_ = tab.Conversation.AppendEvent(&agent.Event{
				TurnID: "t1", GenerationID: "g1",
				ToolCall: &agent.ToolCallEvent{
					CallID: "c-sub-bash", Name: "bash", Arguments: `{"command":"echo sub"}`,
					State: agent.ToolCallStateStarted,
				},
			})
			_ = tab.Conversation.AppendEvent(&agent.Event{
				TurnID: "t1", GenerationID: "g1",
				ToolCall: &agent.ToolCallEvent{
					CallID: "c-sub-bash", Name: "bash", Arguments: `{"command":"echo sub"}`,
					Result: `{"status":"success","stdout":"sub\n"}`, State: agent.ToolCallStateSucceeded,
				},
			})
		}
	}

	// Open dismissed/ended sub-2 via OpenSubagentFocusMsg -> un-dismisses and activates it in Focus Mode.
	updated, _ = m.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-2"})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok || fs.ActiveTabID != "sub-2" {
		t.Fatalf("OpenSubagentFocusMsg on dismissed ended sub-2 failed: (%T, active=%q)", updated, fs.ActiveTabID)
	}

	// Switch to sub-1 in Focus Mode, expand bash WITHOUT selecting it, focus its action bar row, and press Right.
	// Right must move the bash button cursor (NOT cycle to sub-2)!
	updated, _ = fs.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-1"})
	fs = updated.(FullScreenOutputStateModel)
	bashID := fs.OutputBox.FindBashItemID("", "c-sub-bash")
	if bashID == "" {
		t.Fatal("missing bash item on sub-1")
	}
	fs.OutputBox.ExpandedItems[bashID] = true
	fs.OutputBox.Refresh()
	fs.OutputBox.FocusedRow = fs.OutputBox.TitleRows[bashID] + 1
	fs.OutputBox.Refresh()
	if fs.OutputBox.CapturedItemID != "" || !fs.OutputBox.IsOnActionBarRow() {
		t.Fatalf("expected action bar row without capture, captured=%q onBar=%v", fs.OutputBox.CapturedItemID, fs.OutputBox.IsOnActionBarRow())
	}

	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-1" {
		t.Fatalf("Right on unselected bash action bar cycled subagent tab to %q", fs.ActiveTabID)
	}
	if st := fs.OutputBox.InlineBash[bashID]; st == nil || st.FocusedChip != 1 {
		t.Fatalf("Right on unselected bash action bar did not advance FocusedChip: %+v", st)
	}
}

type subagentInspectTestClient struct {
	*browserFlowTestClient
	windows map[string]wire.Window
	calls   []string
}

func (c *subagentInspectTestClient) SubagentInspect(subagentID string, limit int, beforeItemID string) (wire.SubagentInspectResult, error) {
	c.calls = append(c.calls, subagentID)
	w, ok := c.windows[subagentID]
	if !ok {
		return wire.SubagentInspectResult{}, errors.New("subagent_unavailable")
	}
	return wire.SubagentInspectResult{SubagentID: subagentID, Window: w, TotalItems: len(w.Items)}, nil
}

func TestOpenSessionHydratesResumedSubagentAndShowsLegacyNotice(t *testing.T) {
	client := &subagentInspectTestClient{
		browserFlowTestClient: &browserFlowTestClient{},
		windows: map[string]wire.Window{
			"sub-resumed-1": {
				Turns:       []transcript.Turn{{ID: "st-1", State: transcript.StateSucceeded}},
				Generations: []transcript.Generation{{ID: "sg-1", TurnID: "st-1", State: transcript.StateSucceeded}},
				Items: []transcript.Item{
					{ID: "si-1", TurnID: "st-1", GenerationID: "sg-1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "Hydrated subagent report"},
				},
			},
		},
	}

	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// 1. Seed a resumed ended subagent (only metadata/setup, no transcript items yet).
	updated, _ = m.Update(subagentSeedMsg{
		Subagents: []wire.SubagentSummary{
			{
				ID:          "sub-resumed-1",
				Description: "researcher",
				State:       "succeeded",
				Setup:       &agent.SubagentSetup{SessionID: "sub-resumed-1", ProfileName: "researcher", Prompt: "Audit repo"},
			},
		},
	})
	m = updated.(BasicStateModel)

	// 2. Legacy unknown subagent_id in BasicStateModel shows clear unavailable notice.
	updated, cmd := m.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-legacy-missing"})
	m = updated.(BasicStateModel)
	if cmd != nil {
		t.Fatalf("expected nil cmd for missing legacy subagent")
	}
	if m.SessionError != subagentTranscriptUnavailableNotice {
		t.Fatalf("BasicStateModel SessionError = %q, want %q", m.SessionError, subagentTranscriptUnavailableNotice)
	}

	// 3. Opening resumed subagent enters Focus Mode and returns hydration cmd calling SubagentInspect.
	updated, cmd = m.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-resumed-1"})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok || fs.ActiveTabID != "sub-resumed-1" {
		t.Fatalf("expected Focus Mode on sub-resumed-1, got (%T, active=%q)", updated, fs.ActiveTabID)
	}
	if cmd == nil {
		t.Fatal("expected SubagentInspect hydration cmd when opening resumed subagent")
	}
	var hydratedMsg tea.Msg
	if raw := cmd(); raw != nil {
		if batch, isBatch := raw.(tea.BatchMsg); isBatch {
			for _, sub := range batch {
				if sub == nil {
					continue
				}
				if msg, ok := sub().(subagentTranscriptMsg); ok {
					hydratedMsg = msg
					break
				}
			}
		} else {
			hydratedMsg = raw
		}
	}
	if len(client.calls) != 1 || client.calls[0] != "sub-resumed-1" {
		t.Fatalf("SubagentInspect calls = %v, want [sub-resumed-1]", client.calls)
	}
	updated, _ = fs.Update(hydratedMsg)
	fs = updated.(FullScreenOutputStateModel)
	visible := ansi.Strip(fs.OutputBox.Content)
	if !strings.Contains(visible, "Hydrated subagent report") {
		t.Fatalf("hydrated Focus Mode transcript missing assistant output:\n%s", visible)
	}

	// 4. Legacy unknown subagent_id in Focus Mode also shows clear unavailable notice.
	updated, _ = fs.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-legacy-missing"})
	fs = updated.(FullScreenOutputStateModel)
	if fs.SessionError != subagentTranscriptUnavailableNotice {
		t.Fatalf("FullScreenOutputStateModel SessionError = %q, want %q", fs.SessionError, subagentTranscriptUnavailableNotice)
	}
}

func TestDrawerOpenAndTabCycleHydrateResumedSubagentAndPreserveLiveItems(t *testing.T) {
	client := &subagentInspectTestClient{
		browserFlowTestClient: &browserFlowTestClient{},
		windows: map[string]wire.Window{
			"sub-inc-1": {
				Turns:       []transcript.Turn{{ID: "st-1", State: transcript.StateSucceeded}},
				Generations: []transcript.Generation{{ID: "sg-1", TurnID: "st-1", State: transcript.StateSucceeded}},
				Items: []transcript.Item{
					{ID: "si-1", TurnID: "st-1", GenerationID: "sg-1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "Hydrated from drawer"},
				},
			},
			"sub-next-2": {
				Turns:       []transcript.Turn{{ID: "st-2", State: transcript.StateSucceeded}},
				Generations: []transcript.Generation{{ID: "sg-2", TurnID: "st-2", State: transcript.StateSucceeded}},
				Items: []transcript.Item{
					{ID: "si-2", TurnID: "st-2", GenerationID: "sg-2", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "Hydrated from right cycle"},
				},
			},
		},
	}

	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	updated, _ = m.Update(subagentSeedMsg{
		Subagents: []wire.SubagentSummary{
			{ID: "sub-inc-1", Description: "crashed worker", State: "incomplete"},
			{ID: "sub-next-2", Description: "second worker", State: "succeeded"},
		},
	})
	m = updated.(BasicStateModel)

	// 1. "incomplete" subagent is counted as ended in Ctrl+A drawer.
	if got := m.endedSubagentCount(); got != 2 {
		t.Fatalf("endedSubagentCount() = %d, want 2 (incomplete + succeeded)", got)
	}

	// 2. Opening resumed subagent from Ctrl+A drawer returns hydration cmd.
	openedModel, cmd := m.openBackgroundDrawerItem(backgroundDrawerItem{Kind: bgDrawerSubagent, SubagentID: "sub-inc-1"})
	fs, ok := openedModel.(FullScreenOutputStateModel)
	if !ok || fs.ActiveTabID != "sub-inc-1" {
		t.Fatalf("drawer open did not enter Focus Mode on sub-inc-1: (%T, active=%q)", openedModel, fs.ActiveTabID)
	}
	if cmd == nil {
		t.Fatal("expected hydration cmd when opening resumed subagent from drawer")
	}
	if raw := cmd(); raw != nil {
		if batch, isBatch := raw.(tea.BatchMsg); isBatch {
			for _, sub := range batch {
				if sub == nil {
					continue
				}
				if msg, ok := sub().(subagentTranscriptMsg); ok {
					updated, _ = fs.Update(msg)
					fs = updated.(FullScreenOutputStateModel)
					break
				}
			}
		} else {
			updated, _ = fs.Update(raw)
			fs = updated.(FullScreenOutputStateModel)
		}
	}
	if !strings.Contains(ansi.Strip(fs.OutputBox.Content), "Hydrated from drawer") {
		t.Fatalf("drawer-opened subagent missing hydrated output:\n%s", ansi.Strip(fs.OutputBox.Content))
	}

	// 3. Cycling right to sub-next-2 in Focus Mode also triggers hydration cmd.
	updated, cmd = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-next-2" {
		t.Fatalf("ActiveTabID after Right = %q, want sub-next-2", fs.ActiveTabID)
	}
	if cmd == nil {
		t.Fatal("expected hydration cmd when cycling to unhydrated subagent tab")
	}

	// 4. Live-streamed items on a tab must NOT be clobbered by a late subagentTranscriptMsg.
	tab := fs.ActiveSubagentTab()
	_ = tab.Conversation.AppendEvent(&agent.Event{TurnID: "live-t", GenerationID: "live-g", GenerationState: agent.GenerationStateStarted})
	_ = tab.Conversation.AppendEvent(&agent.Event{TurnID: "live-t", GenerationID: "live-g", Content: "Live streamed text"})
	lateMsg := cmd()
	updated, _ = fs.Update(lateMsg)
	fs = updated.(FullScreenOutputStateModel)
	liveSnap := tab.Conversation.Snapshot()
	foundLive := false
	for _, it := range liveSnap.Items {
		if strings.Contains(it.Text, "Live streamed text") {
			foundLive = true
		}
		if strings.Contains(it.Text, "Hydrated from right cycle") {
			t.Fatalf("late subagentTranscriptMsg clobbered live-streamed transcript: %+v", liveSnap.Items)
		}
	}
	if !foundLive {
		t.Fatalf("expected live-streamed text preserved, got %+v", liveSnap.Items)
	}
}

func TestFocusModeNavigationHistoryStack(t *testing.T) {
	setupModel := func() BasicStateModel {
		m := NewBasicStateModel()
		updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m = updated.(BasicStateModel)
		m.OutputBox.AppendUserMessage("primary line 1\nprimary line 2", "gpt-5", "openai")
		updated, _ = m.Update(subagentSeedMsg{
			Subagents: []wire.SubagentSummary{
				{ID: "sub-A", Description: "worker A", State: "succeeded", Setup: &agent.SubagentSetup{SessionID: "sub-A", ProfileName: "worker-a", Prompt: "Task A"}},
				{ID: "sub-B", ParentID: "sub-A", Description: "worker B", State: "succeeded", Setup: &agent.SubagentSetup{SessionID: "sub-B", ProfileName: "worker-b", Prompt: "Task B"}},
			},
		})
		return updated.(BasicStateModel)
	}

	// 1. Primary Focus Mode -> Subagent A -> Esc returns to Primary Focus Mode (restoring focusedRow) -> Esc exits to BasicStateModel.
	m := setupModel()
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := updated.(FullScreenOutputStateModel)
	fs.OutputBox.FocusedRow = 1
	updated, _ = fs.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-A"})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-A" || len(fs.navStack) != 1 {
		t.Fatalf("after opening sub-A: active=%q stack=%+v", fs.ActiveTabID, fs.navStack)
	}
	// Re-opening already-active sub-A must not push a duplicate entry.
	updated, _ = fs.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-A"})
	fs = updated.(FullScreenOutputStateModel)
	if len(fs.navStack) != 1 {
		t.Fatalf("re-opening active sub-A pushed duplicate navStack entry: %+v", fs.navStack)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok || fs.ActiveTabID != "" {
		t.Fatalf("Esc in sub-A should return to Primary Focus Mode, got (%T, active=%q)", updated, fs.ActiveTabID)
	}
	if fs.OutputBox.FocusedRow != 1 {
		t.Fatalf("restored Primary Focus Mode FocusedRow = %d, want 1", fs.OutputBox.FocusedRow)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if _, isBasic := updated.(BasicStateModel); !isBasic {
		t.Fatalf("second Esc should exit to BasicStateModel, got %T", updated)
	}

	// 2. Primary Focus Mode -> Subagent A -> Sub-subagent B -> q returns to A -> Esc returns to Primary -> Esc exits to BasicStateModel.
	m2 := setupModel()
	updated, _ = m2.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs2 := updated.(FullScreenOutputStateModel)
	updated, _ = fs2.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-A"})
	fs2 = updated.(FullScreenOutputStateModel)
	fs2.OutputBox.FocusedRow = 1
	updated, _ = fs2.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-B"})
	fs2 = updated.(FullScreenOutputStateModel)
	if fs2.ActiveTabID != "sub-B" || len(fs2.navStack) != 2 {
		t.Fatalf("nested open sub-B: active=%q stack=%+v", fs2.ActiveTabID, fs2.navStack)
	}
	updated, _ = fs2.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	fs2, ok = updated.(FullScreenOutputStateModel)
	if !ok || fs2.ActiveTabID != "sub-A" || fs2.OutputBox.FocusedRow != 1 {
		t.Fatalf("q in sub-B should return to sub-A row 1, got (%T, active=%q, row=%d)", updated, fs2.ActiveTabID, fs2.OutputBox.FocusedRow)
	}
	updated, _ = fs2.Update(tea.KeyMsg{Type: tea.KeyEsc})
	fs2, ok = updated.(FullScreenOutputStateModel)
	if !ok || fs2.ActiveTabID != "" {
		t.Fatalf("Esc in sub-A should return to Primary Focus Mode, got (%T, active=%q)", updated, fs2.ActiveTabID)
	}
	updated, _ = fs2.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if _, isBasic := updated.(BasicStateModel); !isBasic {
		t.Fatalf("Esc in Primary Focus Mode should exit to BasicStateModel, got %T", updated)
	}

	// 3. Direct Subagent A (from BasicStateModel) -> Sub-subagent B -> Esc returns to A -> Esc exits to BasicStateModel.
	m3 := setupModel()
	updated, _ = m3.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-A"})
	fs3 := updated.(FullScreenOutputStateModel)
	if len(fs3.navStack) != 0 {
		t.Fatalf("direct Basic -> sub-A should start with empty navStack, got %+v", fs3.navStack)
	}
	updated, _ = fs3.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-B"})
	fs3 = updated.(FullScreenOutputStateModel)
	updated, _ = fs3.Update(tea.KeyMsg{Type: tea.KeyEsc})
	fs3, ok = updated.(FullScreenOutputStateModel)
	if !ok || fs3.ActiveTabID != "sub-A" {
		t.Fatalf("Esc in sub-B should return to sub-A, got (%T, active=%q)", updated, fs3.ActiveTabID)
	}
	updated, _ = fs3.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if _, isBasic := updated.(BasicStateModel); !isBasic {
		t.Fatalf("Esc in directly-opened sub-A should exit to BasicStateModel, got %T", updated)
	}

	// 4. Ctrl+C exits straight to BasicStateModel even with non-empty navStack.
	m4 := setupModel()
	updated, _ = m4.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs4 := updated.(FullScreenOutputStateModel)
	updated, _ = fs4.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-A"})
	fs4 = updated.(FullScreenOutputStateModel)
	updated, _ = fs4.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if _, isBasic := updated.(BasicStateModel); !isBasic {
		t.Fatalf("Ctrl+C should exit straight to BasicStateModel, got %T", updated)
	}

	// 5. Dismissing finished sub-A with 'd' pops navStack back to Primary Focus Mode.
	m5 := setupModel()
	updated, _ = m5.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs5 := updated.(FullScreenOutputStateModel)
	updated, _ = fs5.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-A"})
	fs5 = updated.(FullScreenOutputStateModel)
	updated, _ = fs5.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	fs5, ok = updated.(FullScreenOutputStateModel)
	if !ok || fs5.ActiveTabID != "" {
		t.Fatalf("dismissing sub-A opened from Primary Focus Mode should pop back to Primary Focus Mode, got (%T, active=%q)", updated, fs5.ActiveTabID)
	}
}

func TestFocusModeLineFirstNavStackSingleButtonBarAndReleaseClick(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 130, Height: 24})
	m = updated.(BasicStateModel)

	m.OutputBox.AppendUserMessage("primary", "gpt-5", "openai")
	_ = m.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted})
	_ = m.OutputBox.AppendEvent(&agent.Event{
		TurnID: "t1", GenerationID: "g1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText,
		Content: "| ColumnAlphaVeryLongHeaderName | ColumnBetaVeryLongHeaderName | ColumnGammaVeryLongHeaderName | ColumnDeltaVeryLongHeaderName | ColumnEpsilonVeryLongHeaderName |\n|---|---|---|---|---|\n| val-1 | val-2 | val-3 | val-4 | val-5 |\n",
	})
	_ = m.OutputBox.AppendEvent(&agent.Event{TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateSucceeded})

	for _, id := range []string{"sub-1", "sub-2"} {
		updated, _ = m.Update(agentEventMsg{event: &agent.Event{
			Kind: agent.EventKindSubagent, SubagentID: id,
			Subagent: &agent.SubagentEvent{
				SubagentID: id, Name: id, Status: agent.SubagentStatusRunning,
				Setup: &agent.SubagentSetup{ProfileName: id, Prompt: "work"},
			},
		}})
		m = updated.(BasicStateModel)
	}
	// Add a spawn_subagent tool inside sub-1 so it has a single-button [Open Session] action bar.
	for _, tab := range m.Subagents {
		if tab.ID == "sub-1" {
			_ = tab.Conversation.AppendEvent(&agent.Event{TurnID: "ts", GenerationID: "gs", GenerationState: agent.GenerationStateStarted})
			_ = tab.Conversation.AppendEvent(&agent.Event{
				TurnID: "ts", GenerationID: "gs",
				ToolCall: &agent.ToolCallEvent{
					CallID: "c-nested", Name: "spawn_subagent", Arguments: `{"agent":"sub-2","prompt":"nested"}`,
					State: agent.ToolCallStateStarted,
				},
			})
			_ = tab.Conversation.AppendEvent(&agent.Event{
				TurnID: "ts", GenerationID: "gs",
				ToolCall: &agent.ToolCallEvent{
					CallID: "c-nested", Name: "spawn_subagent", Arguments: `{"agent":"sub-2","prompt":"nested"}`,
					Result: `{"subagent_id":"sub-2","output":"ok"}`, State: agent.ToolCallStateSucceeded,
				},
			})
			_ = tab.Conversation.AppendEvent(&agent.Event{TurnID: "ts", GenerationID: "gs", GenerationState: agent.GenerationStateSucceeded})
		}
	}

	// 1. Primary Focus Mode: capture overflowing table, then click [Esc] Release on bottom bar.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := updated.(FullScreenOutputStateModel)
	var tableID string
	for id := range fs.OutputBox.CapturableItems {
		tableID = id
		break
	}
	if tableID == "" {
		t.Fatal("missing overflowing table in CapturableItems")
	}
	fs.OutputBox.FocusItem(tableID)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("expected table captured, got %q", fs.OutputBox.CapturedItemID)
	}
	barText := ansi.Strip(fs.statusBar())
	releaseIdx := strings.Index(barText, "[Esc] Release")
	if releaseIdx < 0 {
		t.Fatalf("missing [Esc] Release in captured table bar: %q", barText)
	}
	updated, _ = fs.Update(tea.MouseMsg{X: ansi.StringWidth(barText[:releaseIdx]) + 1, Y: fs.contentHeight(), Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("clicking [Esc] Release did not release table capture: %q", fs.OutputBox.CapturedItemID)
	}

	// 2. Open sub-1 from Primary Focus Mode, expand nested spawn_subagent, focus its single-button [Open Session] row.
	// Pressing Left/Right must be consumed as no-op and NOT switch to sibling sub-2!
	updated, _ = fs.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-1"})
	fs = updated.(FullScreenOutputStateModel)
	var spawnID string
	for _, item := range fs.OutputBox.Transcript.Snapshot().Items {
		if item.Tool != nil && item.Tool.Name == "spawn_subagent" {
			spawnID = string(item.ID)
			break
		}
	}
	if spawnID == "" {
		t.Fatal("missing spawn_subagent item in sub-1")
	}
	fs.OutputBox.FocusItem(spawnID)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter}) // expand spawn_subagent on Line 0
	fs = updated.(FullScreenOutputStateModel)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyDown}) // move onto [Open Session] action bar row
	fs = updated.(FullScreenOutputStateModel)
	if !fs.OutputBox.IsOnActionBarRow() {
		t.Fatalf("expected FocusedRow on Open Session action bar row, got %d", fs.OutputBox.FocusedRow)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-1" {
		t.Fatalf("Right on single-button action bar switched subagent tab to %q", fs.ActiveTabID)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyLeft})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-1" {
		t.Fatalf("Left on single-button action bar switched subagent tab to %q", fs.ActiveTabID)
	}

	// Clicking [←/→] Switch on the bottom bar while focused on the action bar row MUST still switch to sub-2!
	subBar := ansi.Strip(fs.statusBar())
	switchIdx := strings.Index(subBar, "[←/→] Switch")
	if switchIdx < 0 {
		t.Fatalf("missing [←/→] Switch in subagent Focus Mode bar: %q", subBar)
	}
	updated, _ = fs.Update(tea.MouseMsg{X: ansi.StringWidth(subBar[:switchIdx]) + 1, Y: fs.contentHeight(), Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-2" {
		t.Fatalf("clicking [←/→] Switch on bottom bar while on action bar row did not switch to sub-2, got %q", fs.ActiveTabID)
	}

	// 3. Single Esc unwinds navStack back to Primary Focus Mode in one press (no double-Esc)!
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok || fs.ActiveTabID != "" {
		t.Fatalf("single Esc did not pop navStack back to Primary Focus Mode: (%T, active=%q)", updated, fs.ActiveTabID)
	}

	// 4. Exiting Primary Focus Mode via Ctrl+C while a table is captured clears CapturedItemID.
	fs.OutputBox.FocusItem(tableID)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("expected table captured before Ctrl+C, got %q", fs.OutputBox.CapturedItemID)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	basicAfterCtrlC, isBasic := updated.(BasicStateModel)
	if !isBasic {
		t.Fatalf("Ctrl+C in Primary Focus Mode did not exit to BasicStateModel, got %T", updated)
	}
	if basicAfterCtrlC.OutputBox.CapturedItemID != "" {
		t.Fatalf("Ctrl+C from Primary Focus Mode left stale CapturedItemID=%q", basicAfterCtrlC.OutputBox.CapturedItemID)
	}
}

func TestFocusModeBottomBreathingRoomAndMidTranscriptFullHeight(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	model = updated.(BasicStateModel)

	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		if i > 1 {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "transcript line %d", i)
	}
	if err := model.Conversation.AppendUserMessageForTurn("u1", "turn-1", "show lines", "", ""); err != nil {
		t.Fatal(err)
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		GenerationState: agent.GenerationStateStarted, Phase: agent.TurnPhaseStreamingText,
		Content: sb.String(),
	}})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1",
		Phase: agent.TurnPhaseCompleted, End: true,
	}})
	model = updated.(BasicStateModel)

	fsModel, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := fsModel.(FullScreenOutputStateModel)

	assertBottomBreathingRoom := func(label string, m FullScreenOutputStateModel) {
		t.Helper()
		rows := strings.Split(ansi.Strip(m.View()), "\n")
		if len(rows) != m.ViewHeight {
			t.Fatalf("%s: view rows = %d, want %d", label, len(rows), m.ViewHeight)
		}
		// rows[len-1] is statusBar(); rows[len-2] must be the empty breathing-room line;
		// rows[len-3] is the right-aligned turn-end timestamp;
		// rows[len-4] must be the last transcript line ("transcript line 40").
		if strings.TrimSpace(rows[len(rows)-2]) != "" {
			t.Fatalf("%s: expected empty breathing-room line directly above statusBar, got %q", label, rows[len(rows)-2])
		}
		if strings.TrimSpace(rows[len(rows)-3]) == "" || !strings.HasPrefix(rows[len(rows)-3], " ") {
			t.Fatalf("%s: expected right-aligned turn-end timestamp above breathing-room line, got %q", label, rows[len(rows)-3])
		}
		if !strings.Contains(rows[len(rows)-4], "transcript line 40") {
			t.Fatalf("%s: expected last transcript line above turn-end timestamp, got %q", label, rows[len(rows)-4])
		}
		if pct := m.scrollPercent(); pct != "100%" {
			t.Fatalf("%s: scrollPercent() = %q, want 100%%", label, pct)
		}
	}

	// 1. Initial entry (FocusLastRow -> MoveFocusToEnd -> GotoBottom).
	assertBottomBreathingRoom("initial FocusLastRow", fs)

	// 2. Scroll to top, then press End -> reveals bottom breathing-room line.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyHome})
	fs = updated.(FullScreenOutputStateModel)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnd})
	fs = updated.(FullScreenOutputStateModel)
	assertBottomBreathingRoom("End key", fs)

	// 3. Step up from last row, scroll viewport so last row is at bottom edge, then press Down onto last row -> reveals breathing room.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyUp})
	fs = updated.(FullScreenOutputStateModel)
	fs.scroll(-1)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyDown})
	fs = updated.(FullScreenOutputStateModel)
	assertBottomBreathingRoom("Down onto last row", fs)

	// 4. Mouse wheel down to bottom -> reveals breathing room.
	fs.scroll(-10)
	fs.scroll(100)
	assertBottomBreathingRoom("mouse wheel down", fs)

	// 5. Mid-transcript scrolling uses ALL contentHeight() rows (no wasted blank line at bottom).
	fs.OutputBox.Viewport.SetYOffset(10)
	midRows := strings.Split(ansi.Strip(fs.View()), "\n")
	if strings.TrimSpace(midRows[len(midRows)-2]) == "" {
		t.Fatalf("mid-transcript view wasted bottom content row: %q", midRows)
	}

	// 6. Hovering and clicking the trailing blank line (row == len(RowOwners)) is a safe no-op.
	fs.scroll(100)
	prevFocus := fs.OutputBox.FocusedRow
	trailingRow := len(fs.OutputBox.RowOwners)
	fs.OutputBox.HoverAtRow(trailingRow)
	_ = fs.OutputBox.ClickAt(4, trailingRow)
	if fs.OutputBox.FocusedRow != prevFocus {
		t.Fatalf("hover/click on trailing blank line changed FocusedRow from %d to %d", prevFocus, fs.OutputBox.FocusedRow)
	}
}

func TestFullScreenWelcomeBannerAndPrimaryTableHint(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	SetAppVersion("v1.2.3-test")
	t.Cleanup(func() { SetAppVersion(defaultAppVersion) })

	conv := component.NewConversationModel()
	if err := conv.AppendUserMessageForTurn("u1", "turn-1", "show wide table", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartTextRun("a1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	wideTable := "Summary:\n\n| ColumnAlpha | ColumnBeta | ColumnGamma | ColumnDelta | ColumnEpsilon |\n|---|---|---|---|---|\n| value-11111 | value-22222 | value-33333 | value-44444 | value-55555 |"
	if err := conv.Transcript.AppendText("a1", wideTable); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	subConv := component.NewConversationModel()
	if err := subConv.AppendUserMessageForTurn("su1", "sturn-1", "subagent task", "", ""); err != nil {
		t.Fatal(err)
	}

	global := GlobalState{
		Initialized:      true,
		ViewWidth:        50,
		ViewHeight:       24,
		SessionDirectory: "/tmp/demo-project",
		Conversation:     conv,
		Subagents: []*SubagentTabState{{
			ID:           "sub-1",
			Name:         "researcher",
			Status:       agent.SubagentStatusRunning,
			Conversation: subConv,
		}},
	}
	fs := NewFullScreenOutputStateModel(global, component.NewOutputBoxModelWithConversation(conv))

	// 1. Primary Focus Mode includes Go Lemmus welcome banner at top with non-focusable RowOwners == "".
	if fs.OutputBox.HeaderBanner == "" {
		t.Fatal("expected primary Focus Mode to populate HeaderBanner")
	}
	bannerLines := strings.Split(fs.OutputBox.HeaderBanner, "\n")
	if !strings.Contains(ansi.Strip(fs.OutputBox.Content), "Go Lemmus") || !strings.Contains(ansi.Strip(fs.OutputBox.Content), "v1.2.3-test") {
		t.Fatalf("Focus Mode content missing welcome banner text:\n%s", ansi.Strip(fs.OutputBox.Content))
	}
	for r := 0; r <= len(bannerLines); r++ {
		if r >= len(fs.OutputBox.RowOwners) || fs.OutputBox.RowOwners[r] != "" {
			t.Fatalf("banner/separator row %d should have empty RowOwner, got %q", r, fs.OutputBox.RowOwners[r])
		}
	}

	// 2. FocusFirstRow skips banner rows and lands on first real transcript row; clicking banner is a no-op.
	fs.OutputBox.FocusFirstRow()
	firstWidgetRow := len(bannerLines) + 1
	if fs.OutputBox.FocusedRow != firstWidgetRow {
		t.Fatalf("FocusFirstRow() = %d, want first transcript row %d", fs.OutputBox.FocusedRow, firstWidgetRow)
	}
	_ = fs.OutputBox.ClickAt(4, 2)
	if fs.OutputBox.FocusedRow != firstWidgetRow {
		t.Fatalf("clicking banner row moved FocusedRow to %d, want %d", fs.OutputBox.FocusedRow, firstWidgetRow)
	}

	// 3. Focusing an overflowing Markdown Table row in Primary Focus Mode surfaces [Enter] Pan Table in statusBar().
	tableID := component.TableSubwidgetID("a1", 0)
	tableSpan, ok := fs.OutputBox.ItemRows[tableID]
	if !ok || !fs.OutputBox.IsTableCapturable(tableID) {
		t.Fatalf("expected overflowing table %q to be capturable at width 50", tableID)
	}
	fs.OutputBox.FocusedRow = tableSpan.Start
	fs.OutputBox.Refresh()
	if !fs.OutputBox.IsOnCapturableTableRow() {
		t.Fatal("expected IsOnCapturableTableRow() == true on overflowing table row")
	}
	barPlain := ansi.Strip(fs.statusBar())
	if !strings.Contains(barPlain, "[Enter] Pan Table") {
		t.Fatalf("Primary Focus Mode statusBar() = %q, want [Enter] Pan Table", barPlain)
	}
	// Clicking [Enter] Pan Table on the bottom bar enters table capture.
	panX := strings.Index(barPlain, "[Enter] Pan Table")
	updated, _ := fs.handleBottomBarClick(panX + 1)
	fs = updated.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("clicking [Enter] Pan Table did not capture table %q, got %q", tableID, fs.OutputBox.CapturedItemID)
	}
	fs.OutputBox.ClearCapture()

	// 4. Switching to a subagent tab hides HeaderBanner; switching back restores it.
	fs.SelectTab("sub-1")
	fs.bindActiveConversation()
	if fs.OutputBox.HeaderBanner != "" || strings.Contains(ansi.Strip(fs.OutputBox.Content), "Go Lemmus") {
		t.Fatalf("subagent Focus Mode should hide HeaderBanner, got %q", fs.OutputBox.HeaderBanner)
	}
	fs.SelectTab("")
	fs.bindActiveConversation()
	if fs.OutputBox.HeaderBanner == "" || !strings.Contains(ansi.Strip(fs.OutputBox.Content), "Go Lemmus") {
		t.Fatal("returning to primary Focus Mode did not restore HeaderBanner")
	}

	// 5. Rewind preview hides HeaderBanner.
	preview := NewRewindPreviewFullScreenModel(global, conv, "u1", component.RewindPickerModel{})
	if preview.OutputBox.HeaderBanner != "" || strings.Contains(ansi.Strip(preview.OutputBox.Content), "Go Lemmus") {
		t.Fatalf("rewind preview should hide HeaderBanner, got %q", preview.OutputBox.HeaderBanner)
	}

	// 6. Returning to BasicStateModel clears OutputBox.HeaderBanner so it does not leak back into BasicStateModel.
	basic := fs.returnToBasic(nil)
	if basic.OutputBox.HeaderBanner != "" || strings.Contains(ansi.Strip(basic.OutputBox.Content), "Go Lemmus") {
		t.Fatalf("returnToBasic did not clear HeaderBanner: banner=%q", basic.OutputBox.HeaderBanner)
	}
}

func TestFocusModeForceQuitPrompt(t *testing.T) {
	t.Cleanup(ResetForceQuit)

	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)
	m.Receiving = true
	m.CancelRequested = true

	fs := NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox)
	// Ctrl+C while stuck canceling in Focus Mode opens Force-Quit [ Yes ] / [ No ] bar.
	next, cmd := fs.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	fs = next.(FullScreenOutputStateModel)
	if !fs.ForceQuitPromptVisible || cmd != nil {
		t.Fatalf("expected ForceQuitPromptVisible in Focus Mode, got visible=%v cmd=%v", fs.ForceQuitPromptVisible, cmd)
	}
	bar := ansi.Strip(fs.statusBar())
	if !strings.Contains(bar, "[ Yes ]") || !strings.Contains(bar, "[ No ]") || !strings.Contains(bar, "Cancellation") {
		t.Fatalf("Focus Mode force-quit bar = %q", bar)
	}
	// Esc dismisses prompt.
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEscape})
	fs = next.(FullScreenOutputStateModel)
	if fs.ForceQuitPromptVisible {
		t.Fatal("Esc did not dismiss Focus Mode Force-Quit prompt")
	}
	// Ctrl+D opens Force-Quit prompt and 'y' confirms immediate force quit.
	ResetForceQuit()
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	fs = next.(FullScreenOutputStateModel)
	if !fs.ForceQuitPromptVisible {
		t.Fatal("Ctrl+D did not open Focus Mode Force-Quit prompt")
	}
	_, quitCmd := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if quitCmd == nil {
		t.Fatal("pressing y in Focus Mode Force-Quit prompt did not return tea.Quit")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", quitCmd())
	}
	if !WasForceQuit() {
		t.Fatal("expected WasForceQuit() == true after Focus Mode force quit")
	}

	// TableModalVisible must not swallow Ctrl+D or hide the Force-Quit prompt in View().
	fs.closeForceQuitPrompt()
	fs.TableModalVisible = true
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	fs = next.(FullScreenOutputStateModel)
	if !fs.ForceQuitPromptVisible {
		t.Fatal("TableModalVisible swallowed Ctrl+D before force-quit gate")
	}
	modalView := ansi.Strip(fs.View())
	if !strings.Contains(modalView, "[ Yes ]") || !strings.Contains(modalView, "[ No ]") {
		t.Fatalf("Focus Mode TableModal View() hid Force-Quit prompt:\n%s", modalView)
	}
}

func TestFocusModeFollowPillVisibilityInteractionAndStability(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 14})
	model = updated.(BasicStateModel)

	if err := model.Conversation.AppendUserMessageForTurn("u1", "turn-1", "long transcript", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.Conversation.Transcript.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.Conversation.Transcript.StartTextRun("a1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for i := 1; i <= 40; i++ {
		lines = append(lines, fmt.Sprintf("focus line %d", i))
	}
	if err := model.Conversation.Transcript.AppendText("a1", strings.Join(lines, "\n")); err != nil {
		t.Fatal(err)
	}
	if err := model.Conversation.Transcript.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.Conversation.Transcript.FinishTurn("turn-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	model.OutputBox.Refresh()

	fsModel, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs := fsModel.(FullScreenOutputStateModel)
	fs.MouseMode = true

	// 1. At bottom initially -> pill is hidden.
	if fs.showFollowPill() {
		t.Fatal("follow pill must be hidden when at bottom")
	}
	bottomView := ansi.Strip(fs.View())
	if strings.Contains(bottomView, "Jump to bottom") || strings.Contains(bottomView, "Follow latest") {
		t.Fatalf("unexpected follow pill when at bottom:\n%s", bottomView)
	}

	// 2. Scroll 1 line up from bottom -> idle pill appears directly above statusBar(), no square brackets, exact ViewHeight rows.
	fs.scroll(-1)
	if !fs.showFollowPill() {
		t.Fatal("expected follow pill when scrolled 1 line up from bottom")
	}
	idleRows := strings.Split(ansi.Strip(fs.View()), "\n")
	if len(idleRows) != fs.ViewHeight {
		t.Fatalf("idle pill view rows = %d, want %d", len(idleRows), fs.ViewHeight)
	}
	pillRow := idleRows[len(idleRows)-2]
	if !strings.Contains(pillRow, "↓ Jump to bottom (End / G)") {
		t.Fatalf("idle follow pill row = %q, want ↓ Jump to bottom (End / G)", pillRow)
	}
	if strings.ContainsAny(pillRow, "[]") {
		t.Fatalf("follow pill must not contain square brackets: %q", pillRow)
	}
	// Verify no oscillation when scrolling 1 line back down.
	fs.scroll(1)
	if fs.showFollowPill() {
		t.Fatal("scrolling 1 line back down to bottom should hide follow pill without oscillation")
	}

	// 3. Active streaming shows distinct pill text "↓ Follow latest (End / G)".
	fs.Receiving = true
	fs.scroll(-5)
	activeRows := strings.Split(ansi.Strip(fs.View()), "\n")
	activePill := activeRows[len(activeRows)-2]
	if !strings.Contains(activePill, "↓ Follow latest (End / G)") {
		t.Fatalf("active follow pill row = %q, want ↓ Follow latest (End / G)", activePill)
	}
	if strings.ContainsAny(activePill, "[]") {
		t.Fatalf("active follow pill must not contain square brackets: %q", activePill)
	}

	// 4. Pressing 'G' jumps to bottom and hides the pill.
	next, _ := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
	fs = next.(FullScreenOutputStateModel)
	if fs.showFollowPill() || !fs.OutputBox.Viewport.AtBottom() {
		t.Fatalf("pressing G should jump to bottom and hide pill: show=%v atBottom=%v", fs.showFollowPill(), fs.OutputBox.Viewport.AtBottom())
	}

	// 5. Pressing End jumps to bottom and hides the pill.
	fs.scroll(-8)
	if !fs.showFollowPill() {
		t.Fatal("expected follow pill after scrolling up")
	}
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnd})
	fs = next.(FullScreenOutputStateModel)
	if fs.showFollowPill() || !fs.OutputBox.Viewport.AtBottom() {
		t.Fatalf("pressing End should jump to bottom and hide pill: show=%v atBottom=%v", fs.showFollowPill(), fs.OutputBox.Viewport.AtBottom())
	}

	// 6. Clicking the pill row in mouse mode jumps to bottom and hides the pill.
	fs.scroll(-6)
	if !fs.showFollowPill() {
		t.Fatal("expected follow pill before mouse click")
	}
	next, _ = fs.Update(tea.MouseMsg{
		Action: tea.MouseActionPress,
		Button: tea.MouseButtonLeft,
		X:      fs.ViewWidth / 2,
		Y:      fs.ViewHeight - 2,
	})
	fs = next.(FullScreenOutputStateModel)
	if fs.showFollowPill() || !fs.OutputBox.Viewport.AtBottom() {
		t.Fatalf("clicking pill row in mouse mode should jump to bottom and hide pill: show=%v atBottom=%v", fs.showFollowPill(), fs.OutputBox.Viewport.AtBottom())
	}

	// 7. Regression: navigating downward with j/down and pgdown while scrolled up
	// never occludes FocusedRow behind the follow pill.
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyHome})
	fs = next.(FullScreenOutputStateModel)
	if !fs.showFollowPill() {
		t.Fatal("expected follow pill when scrolled to top")
	}
	assertFocusedRowVisibleAbovePill := func(step string, m FullScreenOutputStateModel) {
		t.Helper()
		ch := m.contentHeight()
		if m.OutputBox.FocusedRow < m.OutputBox.Viewport.YOffset || m.OutputBox.FocusedRow >= m.OutputBox.Viewport.YOffset+ch {
			t.Fatalf("%s: FocusedRow=%d outside visible slice [%d, %d) (showPill=%v)", step, m.OutputBox.FocusedRow, m.OutputBox.Viewport.YOffset, m.OutputBox.Viewport.YOffset+ch, m.showFollowPill())
		}
		allLines := m.displayLines()
		wantLine := ansi.Strip(allLines[m.OutputBox.FocusedRow])
		viewRows := strings.Split(ansi.Strip(m.View()), "\n")
		contentRows := viewRows[:ch]
		rel := m.OutputBox.FocusedRow - m.OutputBox.Viewport.YOffset
		if contentRows[rel] != wantLine {
			t.Fatalf("%s: rendered content row[%d] = %q, want focused line %q", step, rel, contentRows[rel], wantLine)
		}
	}
	// Step down enough times to cross YOffset+contentHeight()-1 several times with both 'j' and KeyDown.
	for i := 0; i < fs.ViewHeight+5; i++ {
		key := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}}
		if i%2 == 1 {
			key = tea.KeyMsg{Type: tea.KeyDown}
		}
		next, _ = fs.Update(key)
		fs = next.(FullScreenOutputStateModel)
		assertFocusedRowVisibleAbovePill(fmt.Sprintf("step-down-%d", i), fs)
	}
	// Jump back to top and press PgDown -> focused row must remain visible above the follow pill.
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyHome})
	fs = next.(FullScreenOutputStateModel)
	next, _ = fs.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	fs = next.(FullScreenOutputStateModel)
	if !fs.showFollowPill() {
		t.Fatal("expected follow pill to remain visible after single PgDown on 40-line transcript")
	}
	assertFocusedRowVisibleAbovePill("pgdown", fs)
}
