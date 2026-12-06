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

	// Switch to OutputBox focus, select the table subwidget, and press Enter.
	model.Focus = FocusOutputBox
	model.OutputBox.Focused = true
	model.InputBox.Blur()
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	wantTableID := component.TableSubwidgetID(textItemID, 0)
	if model.OutputBox.SelectedItemID != wantTableID {
		t.Fatalf("SelectedItemID = %q, want %q", model.OutputBox.SelectedItemID, wantTableID)
	}

	var cmd tea.Cmd
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected OpenTableModalMsg cmd on Enter")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if !model.TableModalVisible || model.Focus != FocusTableModal {
		t.Fatalf("expected TableModalVisible=true FocusTableModal, got visible=%v focus=%v", model.TableModalVisible, model.Focus)
	}
	if !strings.Contains(ansi.Strip(model.View()), "Table Viewer") {
		t.Fatalf("BasicStateModel.View() missing Table Viewer overlay:\n%s", ansi.Strip(model.View()))
	}

	// Pan right with $ and verify horizontal offset changed.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'$'}})
	model = updated.(BasicStateModel)
	if model.TableModal.ScrollX == 0 {
		t.Fatal("expected TableModal.ScrollX > 0 after panning right")
	}

	// Resize while modal is open.
	updated, _ = model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	if model.TableModal.Width != 94 {
		t.Fatalf("TableModal.Width after resize = %d, want 94", model.TableModal.Width)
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
	if len(model.TableModal.Data.Table.Rows) != 4 {
		t.Fatalf("live sync row count = %d, want 4", len(model.TableModal.Data.Table.Rows))
	}

	// Esc closes TableModal and restores FocusOutputBox.
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected TableModalCloseMsg cmd on Esc")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.TableModalVisible || model.Focus != FocusOutputBox {
		t.Fatalf("expected modal closed and FocusOutputBox restored, got visible=%v focus=%v", model.TableModalVisible, model.Focus)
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
	if cmd != nil {
		t.Fatalf("first click should select without opening, got cmd %v", cmd)
	}
	if fs.OutputBox.SelectedItemID != tableID {
		t.Fatalf("first click selected %q, want %q", fs.OutputBox.SelectedItemID, tableID)
	}

	m, cmd = fs.Update(clickMsg)
	fs = m.(FullScreenOutputStateModel)
	if cmd == nil {
		t.Fatal("second click should emit OpenTableModalMsg")
	}
	m, _ = fs.Update(cmd())
	fs = m.(FullScreenOutputStateModel)
	if !fs.TableModalVisible {
		t.Fatal("expected TableModalVisible=true in full-screen view")
	}
	if !strings.Contains(ansi.Strip(fs.View()), "Table Viewer") {
		t.Fatalf("full-screen View() missing Table Viewer overlay:\n%s", ansi.Strip(fs.View()))
	}

	// Close with q.
	m, cmd = fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	fs = m.(FullScreenOutputStateModel)
	if cmd == nil {
		t.Fatal("expected TableModalCloseMsg on q")
	}
	m, _ = fs.Update(cmd())
	fs = m.(FullScreenOutputStateModel)
	if fs.TableModalVisible {
		t.Fatal("expected TableModalVisible=false after closing")
	}

	// 2. Keyboard Tab + Enter opens TableModal cleanly.
	fs.OutputBox.SelectedItemID = ""
	m, _ = fs.Update(tea.KeyMsg{Type: tea.KeyTab})
	fs = m.(FullScreenOutputStateModel)
	if fs.OutputBox.SelectedItemID != tableID {
		t.Fatalf("Tab selected %q, want %q", fs.OutputBox.SelectedItemID, tableID)
	}
	m, cmd = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = m.(FullScreenOutputStateModel)
	if cmd == nil {
		t.Fatal("Enter on selected table in full-screen should emit OpenTableModalMsg")
	}
	m, _ = fs.Update(cmd())
	fs = m.(FullScreenOutputStateModel)
	if !fs.TableModalVisible {
		t.Fatal("expected TableModalVisible=true after Tab+Enter")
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
