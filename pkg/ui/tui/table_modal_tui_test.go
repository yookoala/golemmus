package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func seedConversationWithTable(t *testing.T, conv *component.ConversationModel, finish bool) string {
	t.Helper()
	if err := conv.AppendUserMessageForTurn("user-1", "turn-1", "show table", "gpt-5", "openai"); err != nil {
		t.Fatal(err)
	}
	if err := conv.AppendEvent(&agent.Event{
		Kind:            agent.EventKindTurn,
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
		Phase:           agent.TurnPhaseStreamingText,
	}); err != nil {
		t.Fatal(err)
	}
	tableMD := strings.Join([]string{
		"# Service Metrics",
		"",
		"| Service | Region | Latency P50 | Latency P99 | Status | Notes |",
		"|---|---|---:|---:|---|---|",
		"| api-gateway | us-east-1 | 12ms | 84ms | healthy | primary-ingress |",
		"| auth-worker | us-west-2 | 9ms | 45ms | healthy | token-verifier |",
		"| billing-svc | eu-west-1 | 21ms | 130ms | degraded | retry-queue-high |",
	}, "\n")
	if err := conv.AppendEvent(&agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeText,
		Content:      tableMD,
		Phase:        agent.TurnPhaseStreamingText,
	}); err != nil {
		t.Fatal(err)
	}
	if finish {
		if err := conv.AppendEvent(&agent.Event{
			Kind:            agent.EventKindTurn,
			TurnID:          "turn-1",
			GenerationID:    "gen-1",
			GenerationState: agent.GenerationStateSucceeded,
			Phase:           agent.TurnPhaseCompleted,
			End:             true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range conv.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindAssistantText {
			return string(item.ID)
		}
	}
	t.Fatal("assistant text item not created")
	return ""
}

func TestBasicStateModel_TableModalOpenPanLiveSyncResizeAndClose(t *testing.T) {
	conv := component.NewConversationModel()
	textItemID := seedConversationWithTable(t, conv, false)

	model := NewBasicStateModel()
	model.Conversation = conv
	model.OutputBox.Conversation = conv
	model.OutputBox.Transcript = conv.Transcript
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 70, Height: 24})
	model = updated.(BasicStateModel)
	model.OutputBox.Refresh()

	// Enter Focus Mode via Ctrl+F, focus the table subwidget, and press Enter.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+F did not enter Focus Mode, got %T", updated)
	}
	wantTableID := component.TableSubwidgetID(textItemID, 0)
	fs.OutputBox.FocusItem(wantTableID)
	if fs.OutputBox.FocusedItemID() != wantTableID {
		t.Fatalf("FocusedItemID = %q, want %q", fs.OutputBox.FocusedItemID(), wantTableID)
	}

	// Press Enter -> captures overflowing inline table (no popup modal).
	var cmd tea.Cmd
	updated, cmd = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if cmd != nil {
		t.Fatalf("expected inline table capture (no modal cmd), got %T", cmd())
	}
	if fs.TableModalVisible {
		t.Fatal("expected inline table interaction, not TableModalVisible popup")
	}
	if fs.OutputBox.CapturedItemID != wantTableID {
		t.Fatalf("CapturedItemID = %q, want %q", fs.OutputBox.CapturedItemID, wantTableID)
	}
	if view := ansi.Strip(fs.View()); !strings.Contains(view, "[◀]") && !strings.Contains(view, "[<]") {
		t.Fatalf("Focus Mode View() missing inline table pan controls:\n%s", view)
	}

	// Pan right with → and verify horizontal offset changed.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
	fs = updated.(FullScreenOutputStateModel)
	if st := fs.OutputBox.InlineTables[wantTableID]; st == nil || st.ScrollX == 0 {
		t.Fatalf("expected InlineTables[%q].ScrollX > 0 after panning right, got %+v", wantTableID, st)
	}

	// Live streaming update appends a 4th data row to the active generation.
	ev := &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeText,
		Content:      "\n| search-idx | ap-east-1 | 15ms | 92ms | healthy | shard-rebalanced |",
		Phase:        agent.TurnPhaseStreamingText,
	}
	updated, _ = fs.Update(agentEventMsg{event: ev})
	fs = updated.(FullScreenOutputStateModel)
	if !strings.Contains(ansi.Strip(fs.OutputBox.Content), "ap-east-1") {
		t.Fatalf("live streamed table row missing from inline table:\n%s", ansi.Strip(fs.OutputBox.Content))
	}

	// First Esc releases table capture (keeping Focus Mode); second Esc exits to BasicStateModel.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	fs, ok = updated.(FullScreenOutputStateModel)
	if !ok || fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("expected Esc to release inline table capture in Focus Mode, got (%T, captured=%q)", updated, fs.OutputBox.CapturedItemID)
	}
	updated, exitCmd := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model, ok = updated.(BasicStateModel)
	if !ok || model.Focus != FocusInputBox || exitCmd == nil {
		t.Fatalf("expected second Esc to return to BasicStateModel with exitFocusModeCmd, got %T cmd=%v", updated, exitCmd != nil)
	}
}

func TestFullScreenOutputStateModel_TableModalClickKeyboardAndRewindGuard(t *testing.T) {
	conv := component.NewConversationModel()
	textItemID := seedConversationWithTable(t, conv, true)

	global := GlobalState{
		Initialized:  true,
		ViewWidth:    70,
		ViewHeight:   24,
		MouseMode:    true,
		Conversation: conv,
	}
	output := component.NewOutputBoxModelWithConversation(conv)
	fs := NewFullScreenOutputStateModel(global, output)

	// 1. Left-click on overflowing table captures it cleanly.
	tableID := component.TableSubwidgetID(textItemID, 0)
	span, ok := fs.OutputBox.ItemRows[tableID]
	if !ok {
		t.Fatalf("missing table span %q in full-screen OutputBox", tableID)
	}
	fs.OutputBox.Viewport.SetYOffset(0)
	clickMsg := tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 4, Y: span.Start + 1}

	m, cmd := fs.Update(clickMsg)
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("click captured %q, want %q", fs.OutputBox.CapturedItemID, tableID)
	}
	if cmd != nil {
		t.Fatalf("expected inline table capture (no modal cmd), got %T", cmd())
	}
	if fs.TableModalVisible {
		t.Fatal("expected inline table capture without TableModalVisible popup")
	}
	if view := ansi.Strip(fs.View()); !strings.Contains(view, "[◀]") && !strings.Contains(view, "[<]") {
		t.Fatalf("full-screen View() missing inline table pan controls:\n%s", view)
	}
	if bar := ansi.Strip(fs.statusBar()); !strings.Contains(bar, "[Esc] Release") {
		t.Fatalf("captured table statusBar missing [Esc] Release: %q", bar)
	}

	// Clicking inside captured table keeps it captured; clicking outside releases capture.
	m, _ = fs.Update(clickMsg)
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("clicking inside captured table should keep it captured, got %q", fs.OutputBox.CapturedItemID)
	}
	outsideClick := tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 4, Y: 1}
	m, _ = fs.Update(outsideClick)
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("expected outside click to release table capture, got %q", fs.OutputBox.CapturedItemID)
	}

	// 2. Keyboard Enter on focused overflowing table captures it; Esc releases capture.
	fs.OutputBox.FocusItem(tableID)
	m, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != tableID {
		t.Fatalf("Enter captured %q, want %q", fs.OutputBox.CapturedItemID, tableID)
	}
	m, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.CapturedItemID != "" {
		t.Fatalf("Esc did not release table capture, got %q", fs.OutputBox.CapturedItemID)
	}

	// 3. Rewind preview guard disables table capture/modal opening.
	preview := NewRewindPreviewFullScreenModel(global, conv, "user-1", component.RewindPickerModel{})
	m, cmd = preview.Update(tea.KeyMsg{Type: tea.KeyEnter})
	preview = m.(FullScreenOutputStateModel)
	if preview.OutputBox.CapturedItemID != "" {
		t.Fatalf("rewind preview should ignore Enter capture, got %q", preview.OutputBox.CapturedItemID)
	}
	m, cmd = preview.Update(component.OpenTableModalMsg{ItemID: textItemID, TableIndex: 0})
	preview = m.(FullScreenOutputStateModel)
	if preview.TableModalVisible || cmd != nil {
		t.Fatal("rewind preview must not open TableModal")
	}
}
