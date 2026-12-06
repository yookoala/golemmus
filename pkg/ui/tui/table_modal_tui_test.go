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

	// Switch to OutputBox focus, focus the table subwidget, and press Enter.
	model.Focus = FocusOutputBox
	model.OutputBox.Focused = true
	model.InputBox.Blur()
	wantTableID := component.TableSubwidgetID(textItemID, 0)
	model.OutputBox.FocusItem(wantTableID)
	if model.OutputBox.FocusedItemID() != wantTableID {
		t.Fatalf("FocusedItemID = %q, want %q", model.OutputBox.FocusedItemID(), wantTableID)
	}

	// Press Enter -> selects inline table (no popup modal).
	var cmd tea.Cmd
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if cmd != nil {
		t.Fatalf("expected inline table selection (no modal cmd), got %T", cmd())
	}
	if model.TableModalVisible {
		t.Fatal("expected inline table interaction, not TableModalVisible popup")
	}
	if model.OutputBox.SelectedItemID != wantTableID {
		t.Fatalf("SelectedItemID = %q, want %q", model.OutputBox.SelectedItemID, wantTableID)
	}
	if view := ansi.Strip(model.View()); !strings.Contains(view, "[◀]") && !strings.Contains(view, "[<]") {
		t.Fatalf("BasicStateModel.View() missing inline table pan controls:\n%s", view)
	}

	// Pan right with → and verify horizontal offset changed.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRight})
	model = updated.(BasicStateModel)
	if st := model.OutputBox.InlineTables[wantTableID]; st == nil || st.ScrollX == 0 {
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
	updated, _ = model.Update(agentEventMsg{event: ev})
	model = updated.(BasicStateModel)
	if !strings.Contains(ansi.Strip(model.OutputBox.Content), "ap-east-1") {
		t.Fatalf("live streamed table row missing from inline table:\n%s", ansi.Strip(model.OutputBox.Content))
	}

	// Esc deselects inline table (keeping FocusOutputBox).
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.OutputBox.SelectedItemID != "" || model.Focus != FocusOutputBox {
		t.Fatalf("expected Esc to deselect inline table and keep FocusOutputBox, got selected=%q focus=%v", model.OutputBox.SelectedItemID, model.Focus)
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

	// 1. Left-click on table selects it, second click opens TableModal.
	tableID := component.TableSubwidgetID(textItemID, 0)
	span, ok := fs.OutputBox.ItemRows[tableID]
	if !ok {
		t.Fatalf("missing table span %q in full-screen OutputBox", tableID)
	}
	fs.OutputBox.Viewport.SetYOffset(0)
	clickMsg := tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 4, Y: span.Start + 1}

	m, cmd := fs.Update(clickMsg)
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.SelectedItemID != tableID {
		t.Fatalf("click selected %q, want %q", fs.OutputBox.SelectedItemID, tableID)
	}
	if cmd != nil {
		t.Fatalf("expected inline table selection (no modal cmd), got %T", cmd())
	}
	if fs.TableModalVisible {
		t.Fatal("expected inline table selection without TableModalVisible popup")
	}
	if view := ansi.Strip(fs.View()); !strings.Contains(view, "[◀]") && !strings.Contains(view, "[<]") {
		t.Fatalf("full-screen View() missing inline table pan controls:\n%s", view)
	}

	// Second click on table deselects it cleanly.
	m, _ = fs.Update(clickMsg)
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.SelectedItemID != "" {
		t.Fatalf("expected second click to deselect inline table, got %q", fs.OutputBox.SelectedItemID)
	}

	// 2. Keyboard Tab selects the inline table cleanly (no modal popup).
	fs.OutputBox.SelectedItemID = ""
	m, _ = fs.Update(tea.KeyMsg{Type: tea.KeyTab})
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.SelectedItemID != tableID {
		t.Fatalf("Tab selected %q, want %q", fs.OutputBox.SelectedItemID, tableID)
	}
	if fs.TableModalVisible {
		t.Fatal("expected inline table interaction without TableModalVisible popup")
	}

	// 3. Rewind preview guard disables table selection/modal opening.
	preview := NewRewindPreviewFullScreenModel(global, conv, "user-1", component.RewindPickerModel{})
	m, cmd = preview.Update(tea.KeyMsg{Type: tea.KeyTab})
	preview = m.(FullScreenOutputStateModel)
	if preview.OutputBox.SelectedItemID != "" {
		t.Fatalf("rewind preview should ignore Tab selection, got %q", preview.OutputBox.SelectedItemID)
	}
	m, cmd = preview.Update(component.OpenTableModalMsg{ItemID: textItemID, TableIndex: 0})
	preview = m.(FullScreenOutputStateModel)
	if preview.TableModalVisible || cmd != nil {
		t.Fatal("rewind preview must not open TableModal")
	}
}
