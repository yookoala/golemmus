package component

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestOutputBoxUsesSessionTitle(t *testing.T) {
	model := NewOutputBoxModel()
	if model.Title != "" {
		t.Fatalf("default title = %q, want empty", model.Title)
	}
	model.SetSize(38, 6)
	model.Viewport.Height = model.Height + 1
	withoutTitle := ansi.Strip(model.View())
	if strings.Contains(withoutTitle, "OUTPUT") {
		t.Fatalf("untitled view contains fallback title: %q", withoutTitle)
	}
	withoutTitleRows := strings.Split(withoutTitle, "\n")
	if len(withoutTitleRows) != model.Height+1 {
		t.Fatalf("untitled view height = %d, want %d", len(withoutTitleRows), model.Height+1)
	}
	for index, line := range withoutTitleRows {
		if width := ansi.StringWidth(line); width != model.Width+2 {
			t.Errorf("untitled view row %d width = %d, want allocated main width %d: %q", index, width, model.Width+2, line)
		}
	}
	model.Title = "Session title"
	withTitle := ansi.Strip(model.View())
	withTitleRows := strings.Split(withTitle, "\n")
	if len(withTitleRows) != model.Height+2 {
		t.Fatalf("titled view height = %d, want %d", len(withTitleRows), model.Height+2)
	}
	for index, line := range withTitleRows {
		if width := ansi.StringWidth(line); width != model.Width+2 {
			t.Errorf("titled view row %d width = %d, want allocated main width %d: %q", index, width, model.Width+2, line)
		}
	}
	if !strings.HasPrefix(withTitleRows[0], " Session title") || strings.Contains(withTitle, "OUTPUT") {
		t.Fatalf("view title = %q, want Session title indented one column and no fallback", withTitle)
	}
	for _, border := range []string{"╭", "╮", "╰", "╯", "│", "─"} {
		if strings.Contains(withTitle, border) {
			t.Fatalf("border character %q found in output view: %q", border, withTitle)
		}
	}
}

func TestOutputBoxRendersVisibleAgentEvents(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(40, 8)
	model.AppendEvent(&agent.Event{Type: agent.EventTypeToolCallRequest, Content: "hidden"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeReasoning, Content: "thinking"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "answer"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeToolCallResponse, Content: "tool ran"})

	for _, expected := range []string{"Thinking...", "thinking", "answer", "tool ran"} {
		if !strings.Contains(model.Content, expected) {
			t.Errorf("expected output to contain %q, got %q", expected, model.Content)
		}
	}
	if strings.Contains(model.Content, "hidden") {
		t.Fatalf("tool call request should not be rendered: %q", model.Content)
	}
}

func TestOutputBoxGlobalReasoningCollapsedSetting(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(60, 10)
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateStarted})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "detailed chain of thought"})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateSucceeded})

	visible := ansi.Strip(model.Content)
	if !strings.Contains(visible, "Thought (") || !strings.Contains(visible, "detailed chain of thought") {
		t.Fatalf("expected expanded reasoning by default, got %q", visible)
	}

	model.SetReasoningCollapsed(true)
	collapsed := ansi.Strip(model.Content)
	if !strings.Contains(collapsed, "Thought (") || strings.Contains(collapsed, "detailed chain of thought") || strings.Contains(collapsed, "[collapsed]") {
		t.Fatalf("expected single-line collapsed reasoning after SetReasoningCollapsed(true), got %q", collapsed)
	}

	model.FocusItem(string(model.Transcript.Snapshot().Items[0].ID))
	model.ActivateFocusedLine()
	if toggled := ansi.Strip(model.Content); !strings.Contains(toggled, "Thought (") || !strings.Contains(toggled, "detailed chain of thought") {
		t.Fatalf("expected focused reasoning to toggle open under global collapse, got %q", toggled)
	}

	model.SetReasoningCollapsed(true)
	if recollapsed := ansi.Strip(model.Content); !strings.Contains(recollapsed, "Thought (") || strings.Contains(recollapsed, "detailed chain of thought") {
		t.Fatalf("expected global setting to clear per-item overrides, got %q", recollapsed)
	}

	model.SetReasoningCollapsed(false)
	if reexpanded := ansi.Strip(model.Content); !strings.Contains(reexpanded, "Thought (") || !strings.Contains(reexpanded, "detailed chain of thought") {
		t.Fatalf("expected re-expanded reasoning after SetReasoningCollapsed(false), got %q", reexpanded)
	}
}

func TestOutputBoxReducesStructuredEventsToTranscriptItems(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(80, 12)
	if err := model.AppendUserMessageForTurn("prompt", "turn-1", "question", "qwen3-coder", "llama-remote"); err != nil {
		t.Fatal(err)
	}
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "thinking "})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "carefully"})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "answer"})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateSucceeded})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.txt"}`, Intent: `Read file "a.txt"`, State: agent.ToolCallStateStarted},
	})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeOperation,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.txt"}`, Intent: `Read file "a.txt"`, Result: "file contents", State: agent.ToolCallStateSucceeded},
	})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Phase: agent.TurnPhaseCompleted, End: true})

	snapshot := model.Transcript.Snapshot()
	if len(snapshot.Items) != 4 {
		t.Fatalf("transcript items = %+v", snapshot.Items)
	}
	if snapshot.Items[0].Kind != transcript.KindUserMessage || snapshot.Items[0].Text != "question" {
		t.Fatalf("prompt item = %+v", snapshot.Items[0])
	}
	if snapshot.Items[0].Model != "qwen3-coder" || snapshot.Items[0].Provider != "llama-remote" {
		t.Fatalf("prompt model/provider = %q/%q", snapshot.Items[0].Model, snapshot.Items[0].Provider)
	}
	if snapshot.Items[1].Kind != transcript.KindReasoning || snapshot.Items[1].Text != "thinking carefully" || snapshot.Items[1].State != transcript.StateSucceeded {
		t.Fatalf("reasoning item = %+v", snapshot.Items[1])
	}
	if snapshot.Items[2].Kind != transcript.KindAssistantText || snapshot.Items[2].Text != "answer" || snapshot.Items[2].State != transcript.StateSucceeded {
		t.Fatalf("assistant item = %+v", snapshot.Items[2])
	}
	toolItem := snapshot.Items[3]
	if toolItem.Kind != transcript.KindToolInvocation || toolItem.Tool.Arguments != `{"path":"a.txt"}` || toolItem.Tool.Intent != `Read file "a.txt"` || toolItem.Tool.Result != "file contents" || toolItem.State != transcript.StateSucceeded {
		t.Fatalf("tool item = %+v", toolItem)
	}
	visible := ansi.Strip(model.Content)
	for _, expected := range []string{"question", "○ Thought (", "thinking carefully", "answer", `● Read file "a.txt"`} {
		if !strings.Contains(visible, expected) {
			t.Errorf("derived transcript rendering missing %q: %q", expected, visible)
		}
	}
	if !strings.Contains(visible, "○ Thought (<1s, ~5 tokens)\n  \n  thinking carefully") {
		t.Fatalf("reasoning blank bar line + body missing: %q", visible)
	}
	if strings.Contains(visible, "file contents") || strings.Contains(visible, `{"path":"a.txt"}`) {
		t.Fatalf("tool payload should remain structured and not be rendered as raw text: %q", visible)
	}
}

func TestOutputBoxAppendUserMessageStoresModelAndProvider(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendUserMessage("question", "model-a", "provider-a")
	items := model.Transcript.Snapshot().Items
	if len(items) != 1 || items[0].Text != "question" || items[0].Model != "model-a" || items[0].Provider != "provider-a" {
		t.Fatalf("appended user message = %+v", items)
	}
}

func TestOutputBoxAnimatesRunningToolWithDotSpinner(t *testing.T) {
	model := NewOutputBoxModel()
	if err := model.AppendUserMessageForTurn("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Intent: `Read file "a.txt"`, State: agent.ToolCallStateStarted},
	})
	initialFrame := model.toolSpinner.View()
	if !strings.Contains(model.Content, initialFrame) || strings.Contains(model.Content, "[runner]") {
		t.Fatalf("running tool did not render dot spinner: %q", model.Content)
	}
	model.AdvanceToolSpinner()
	if nextFrame := model.toolSpinner.View(); nextFrame == initialFrame || !strings.Contains(model.Content, nextFrame) {
		t.Fatalf("running tool spinner did not advance: before=%q after=%q content=%q", initialFrame, nextFrame, model.Content)
	}
}

func TestOutputBoxCoalescesLegacyStreamingChunks(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendUserMessage("question", "", "")
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "first "})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "second"})

	items := model.Transcript.Snapshot().Items
	if len(items) != 2 || items[1].Kind != transcript.KindAssistantText || items[1].Text != "first second" {
		t.Fatalf("legacy chunks did not coalesce into one run: %+v", items)
	}
}

func TestConversationModelKeepsStreamingAssemblyAcrossOutputViews(t *testing.T) {
	conversation := NewConversationModel()
	firstView := NewOutputBoxModelWithConversation(conversation)
	if err := firstView.AppendUserMessageForTurn("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	firstView.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	if err := firstView.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "first "}); err != nil {
		t.Fatal(err)
	}

	secondView := NewOutputBoxModelWithConversation(conversation)
	if err := secondView.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "second"}); err != nil {
		t.Fatal(err)
	}

	items := conversation.Transcript.Snapshot().Items
	if len(items) != 2 || items[1].Kind != transcript.KindAssistantText || items[1].Text != "first second" {
		t.Fatalf("stream assembly did not survive replacing the output view: %+v", items)
	}
}

func TestOutputBoxResizePreservesManualScrollItemAndRelativeRow(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(20, 5)
	model.AppendUserMessage("question", "", "")
	for index := 0; index < 4; index++ {
		if err := model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: strings.Repeat("long transcript row ", 4)}); err != nil {
			t.Fatal(err)
		}
	}

	items := model.Transcript.Snapshot().Items
	anchorID := string(items[2].ID)
	before := model.ItemRows[anchorID]
	model.Viewport.SetYOffset(before.Start + 1)
	if model.Viewport.YOffset != before.Start+1 {
		t.Fatalf("could not position viewport within anchor item: offset=%d span=%+v", model.Viewport.YOffset, before)
	}

	model.SetSize(8, 5)
	after := model.ItemRows[anchorID]
	wantOffset := after.Start + 1
	if model.Viewport.YOffset != wantOffset {
		t.Fatalf("resize moved viewport away from item row: offset=%d want=%d item=%+v", model.Viewport.YOffset, wantOffset, after)
	}
}

func TestOutputBoxKeyboardSelectionAndExpansion(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendUserMessageForTurn("prompt", "turn-1", "question", "", "")
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "private reasoning"})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateSucceeded})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.txt"}`, Intent: `Read file "a.txt"`, State: agent.ToolCallStateStarted},
	})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeOperation,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.txt"}`, Intent: `Read file "a.txt"`, Result: "file contents", State: agent.ToolCallStateSucceeded},
	})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Phase: agent.TurnPhaseCompleted, End: true})
	before := model.Transcript.Snapshot()
	reasoningID := string(before.Items[1].ID)

	model.FocusItem(reasoningID)
	if model.FocusedItemID() != reasoningID {
		t.Fatalf("first focus = %q, want reasoning item %q", model.FocusedItemID(), reasoningID)
	}
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, "○ Thought (") || !strings.Contains(visible, "private reasoning") {
		t.Fatalf("focused reasoning label/content rows are missing: %q", visible)
	}
	if strings.Contains(ansi.Strip(model.Content), "* ") {
		t.Fatalf("focused reasoning retained the old prefix: %q", ansi.Strip(model.Content))
	}
	// Enter on already-expanded reasoning collapses it to 1 line.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if collapsed := ansi.Strip(model.Content); !strings.Contains(collapsed, "○ Thought (") || strings.Contains(collapsed, "private reasoning") || strings.Contains(collapsed, "[collapsed]") {
		t.Fatalf("reasoning did not collapse to single title line: %q", collapsed)
	}
	// Moving down from 1-line collapsed reasoning moves directly to the collapsed tool (0 blank gap rows).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	toolID := string(before.Items[2].ID)
	if model.FocusedItemID() != toolID {
		t.Fatalf("second focus = %q, want tool item %q", model.FocusedItemID(), toolID)
	}
	if strings.Contains(model.Content, `{"path":"a.txt"}`) || strings.Contains(model.Content, "file contents") {
		t.Fatalf("tool details should be collapsed initially: %q", model.Content)
	}
	// Enter on collapsed tool Line 0 expands it without capturing.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.CapturedItemID != "" {
		t.Fatalf("Enter on collapsed tool should not capture, got %q", model.CapturedItemID)
	}
	visible := ansi.Strip(model.Content)
	if !strings.Contains(visible, `{"path":"a.txt"}`) || !strings.Contains(visible, "file contents") {
		t.Fatalf("expanded tool details missing: %q", visible)
	}
	// Moving down onto a plain body line: Enter is a no-op (does not collapse).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(ansi.Strip(model.Content), "file contents") {
		t.Fatalf("Enter on plain body line should not collapse expanded tool")
	}
	// '\'' on a plain body line collapses the enclosing expanded tool and focuses its title row.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'\''}})
	if strings.Contains(model.Content, `{"path":"a.txt"}`) || strings.Contains(model.Content, "file contents") {
		t.Fatalf("'\\'' on body line did not collapse tool details: %q", model.Content)
	}
	if model.FocusedRow != model.TitleRows[toolID] {
		t.Fatalf("'\\'' did not focus title row %d, got %d", model.TitleRows[toolID], model.FocusedRow)
	}
	// '/' does not toggle expansion; '\'' on Line 0 expands, and Enter on Line 0 collapses.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	if strings.Contains(ansi.Strip(model.Content), "file contents") {
		t.Fatalf("'/' should no longer toggle expansion")
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'\''}})
	if model.CapturedItemID != "" || !strings.Contains(ansi.Strip(model.Content), "file contents") {
		t.Fatalf("'\\'' should expand without capturing: captured=%q", model.CapturedItemID)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if strings.Contains(ansi.Strip(model.Content), "file contents") {
		t.Fatalf("Enter on expanded tool Line 0 should collapse tool details")
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if model.FocusedItemID() != toolID {
		t.Fatalf("focus moved past last row: %q", model.FocusedItemID())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	if model.FocusedItemID() != reasoningID {
		t.Fatalf("focus did not return to reasoning item: %q", model.FocusedItemID())
	}
	if got := model.Transcript.Snapshot(); !reflect.DeepEqual(got, before) {
		t.Fatal("selection/expansion mutated transcript data")
	}
}

func TestOutputBoxCaptureSurvivesStreamingAndResize(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(30, 10)
	model.AppendUserMessageForTurn("prompt", "turn-1", "show wide table", "", "")
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText,
		Content: "| ColumnAlphaLong | ColumnBetaLong | ColumnGammaLong |\n|---|---|---|\n| val-alpha-1 | val-beta-1 | val-gamma-1 |\n",
	})
	var tableID string
	for id := range model.ItemRows {
		if _, _, ok := ParseTableSubwidgetID(id); ok {
			tableID = id
			break
		}
	}
	if tableID == "" {
		t.Fatal("missing wide table subwidget")
	}
	model.FocusItem(tableID)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.CapturedItemID != tableID {
		t.Fatalf("expected wide table %q captured, got %q", tableID, model.CapturedItemID)
	}
	model.SetSize(24, 6)
	if model.CapturedItemID != tableID || model.ItemRows[tableID].End <= model.ItemRows[tableID].Start {
		t.Fatalf("capture did not survive resize: captured=%q rows=%+v", model.CapturedItemID, model.ItemRows)
	}
	span := model.ItemRows[tableID]
	top, bottom := model.Viewport.YOffset, model.Viewport.YOffset+model.Viewport.Height
	if span.End-span.Start > model.Viewport.Height {
		if span.Start != top {
			t.Fatalf("resize did not position oversized captured table at viewport start: span=%+v viewport=%d..%d", span, top, bottom)
		}
	} else if span.Start < top || span.End > bottom {
		t.Fatalf("resize hid captured table: span=%+v viewport=%d..%d", span, top, bottom)
	}
}

func TestOutputBoxFocusScrollsFocusedRowIntoView(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(30, 5)
	if err := model.AppendUserMessageForTurn("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 6; index++ {
		generationID := fmt.Sprintf("generation-%d", index)
		model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: generationID, GenerationState: agent.GenerationStateStarted})
		model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: generationID, Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "reasoning"})
		model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: generationID, GenerationState: agent.GenerationStateSucceeded})
		if model.Transcript.Snapshot().Items[len(model.Transcript.Snapshot().Items)-1].ID == "" {
			t.Fatalf("reasoning item %d was not created", index)
		}
	}
	model.Viewport.SetYOffset(0)
	for i := 0; i < 8; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	}
	top := model.Viewport.YOffset
	bottom := top + model.Viewport.Height
	if model.FocusedRow < top || model.FocusedRow >= bottom {
		t.Fatalf("focused row is not in viewport: row=%d viewport=%d..%d", model.FocusedRow, top, bottom)
	}
}

func TestOutputBoxNavigationHandlesEmptyTranscript(t *testing.T) {
	model := NewOutputBoxModel()
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if model.CapturedItemID != "" || model.FocusedRow != -1 {
		t.Fatalf("empty transcript captured=%q focusedRow=%d", model.CapturedItemID, model.FocusedRow)
	}
}

func TestOutputBoxRendersOnlyPhaseMilestones(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseNoRecentActivity, Detail: "12s"})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseCheckingProvider})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseProviderReachable})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseProviderUnavailable, Detail: "connection refused"})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseStreamingText, Content: "token"})
	for _, unexpected := range []string{"No activity for 12s", "Checking provider reachability", "Provider reachable"} {
		if strings.Contains(model.Content, unexpected) {
			t.Errorf("transient waiting notice %q should not be persisted in output: %q", unexpected, model.Content)
		}
	}
	for _, expected := range []string{"Provider unavailable: connection refused", "token"} {
		if !strings.Contains(model.Content, expected) {
			t.Errorf("output missing %q: %q", expected, model.Content)
		}
	}
}

func TestOutputBoxLiveStatusMorphsAnimatesAndDisappearsWithoutMutatingTranscript(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(60, 10)
	model.AppendUserMessage("hello", "gpt-4", "openai")
	itemsBefore := len(model.Transcript.Snapshot().Items)
	rowsBefore := len(model.ItemRows)

	model.SetLiveStatus("Waiting for provider...")
	if got := len(model.Transcript.Snapshot().Items); got != itemsBefore {
		t.Fatalf("transcript items = %d, want %d", got, itemsBefore)
	}
	if got := len(model.ItemRows); got != rowsBefore {
		t.Fatalf("ItemRows count = %d, want %d", got, rowsBefore)
	}
	firstFrame := strings.TrimSpace(ansi.Strip(model.toolSpinner.View()))
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, firstFrame+" Waiting for provider...") {
		t.Fatalf("live status missing spinner + text: %q", visible)
	}

	model.AdvanceToolSpinner()
	nextFrame := strings.TrimSpace(ansi.Strip(model.toolSpinner.View()))
	if nextFrame == firstFrame {
		t.Fatalf("expected spinner frame to advance from %q", firstFrame)
	}
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, nextFrame+" Waiting for provider...") {
		t.Fatalf("live status did not update spinner frame to %q: %q", nextFrame, visible)
	}

	model.SetLiveStatus("Waiting for provider (checking reachability)...")
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, "Waiting for provider (checking reachability)...") || strings.Contains(visible, "Waiting for provider...") {
		t.Fatalf("live status did not morph cleanly: %q", visible)
	}

	model.SetLiveStatus("")
	if visible := ansi.Strip(model.Content); strings.Contains(visible, "Waiting for provider") {
		t.Fatalf("live status did not disappear when cleared: %q", visible)
	}
	// Advancing spinner when idle should be a no-op.
	frameAfterClear := model.toolSpinner.View()
	model.AdvanceToolSpinner()
	if model.toolSpinner.View() != frameAfterClear {
		t.Fatalf("spinner advanced while idle: got %q, want %q", model.toolSpinner.View(), frameAfterClear)
	}
}

func TestOutputBoxSeparatesAndHighlightsFailures(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "partial answer"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Phase: agent.TurnPhaseFailed, Content: "truncated response"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeError, Content: "read_file (call_a): missing filename"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeError, Content: "requesting correction 1/2"})
	for _, expected := range []string{"● \x1b[31mtruncated response", "● \x1b[31mread_file (call_a): missing filename", "● \x1b[31mrequesting correction 1/2"} {
		if !strings.Contains(model.Content, expected) {
			t.Errorf("missing visible failure %q: %q", expected, model.Content)
		}
	}
	if strings.Count(model.Content, "\n") < 4 {
		t.Errorf("expected failures to be rendered on separate lines: %q", model.Content)
	}
}

func TestOutputBoxFollowsBottomButPreservesManualScroll(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(40, 5)
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: strings.Repeat("line\n", 12)})
	if !model.Viewport.AtBottom() {
		t.Fatal("expected output viewport to follow initial content to the bottom")
	}

	model.Viewport.ScrollUp(2)
	manualOffset := model.Viewport.YOffset
	if model.Viewport.AtBottom() {
		t.Fatal("expected viewport to be above the bottom after scrolling up")
	}

	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "new output\n"})
	if model.Viewport.YOffset != manualOffset {
		t.Fatalf("expected manual scroll offset %d to remain stable, got %d", manualOffset, model.Viewport.YOffset)
	}

	model.Viewport.GotoBottom()
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "latest output\n"})
	if !model.Viewport.AtBottom() {
		t.Fatal("expected viewport at bottom to follow newly appended output")
	}
}

func TestOutputBoxWrapsLongANSIStyledOutput(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(8, 5)
	model.AppendEvent(&agent.Event{Type: agent.EventTypeError, Content: "abcdefghijklmnopq"})

	for _, line := range strings.Split(model.Viewport.View(), "\n") {
		if width := ansi.StringWidth(line); width > 8 {
			t.Fatalf("expected wrapped line width <= 8, got %d: %q", width, line)
		}
	}
	visibleOutput := strings.ReplaceAll(strings.ReplaceAll(ansi.Strip(model.Viewport.View()), "\n", ""), " ", "")
	if !strings.Contains(visibleOutput, "abcdefghijklmnopq") {
		t.Fatalf("expected wrapped viewport to retain output, got %q", model.Viewport.View())
	}
}

func TestOutputBoxPreservesReasoningANSIFormattingWhenScrolledPastBlockStart(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := NewOutputBoxModel()
	model.SetSize(20, 4)
	if err := model.AppendUserMessageForTurn("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1",
		Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning,
		Content: "line one of thinking\nline two of thinking\nline three of thinking\nline four of thinking",
	})
	model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateSucceeded})

	var reasoningID string
	for _, item := range model.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning {
			reasoningID = string(item.ID)
			break
		}
	}
	span := model.ItemRows[reasoningID]
	model.Viewport.SetYOffset(span.Start + 3)

	viewportLines := strings.Split(model.Viewport.View(), "\n")
	if strings.Contains(ansi.Strip(model.Viewport.View()), "Thought") {
		t.Fatalf("expected block start to be scrolled out of viewport, got %q", model.Viewport.View())
	}
	for index, line := range viewportLines {
		if strings.TrimSpace(ansi.Strip(line)) == "" {
			continue
		}
		if !strings.Contains(line, "\x1b[38;5;245m") || !strings.HasSuffix(strings.TrimRight(line, " "), "\x1b[0m") {
			t.Fatalf("scrolled viewport line %d lost reasoning ANSI formatting: %q", index, line)
		}
	}
	panelView := model.View()
	if strings.Count(panelView, "\x1b[38;5;245m") < len(viewportLines) {
		t.Fatalf("expected OutputBox.View() to preserve grey SGR on every visible scrolled line, got %q", panelView)
	}
}

func hasAdjacentOutputLines(content, first, second string) bool {
	lines := strings.Split(content, "\n")
	for index := 0; index+1 < len(lines); index++ {
		if strings.Contains(lines[index], first) && strings.Contains(lines[index+1], second) {
			return true
		}
	}
	return false
}

func TestOutputBoxSyncViewportHeightKeepsBottomPinnedWithoutTrailingBlanks(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(60, 10)
	model.SyncViewportHeight()

	var sb strings.Builder
	for i := 1; i <= 25; i++ {
		sb.WriteString("line ")
		sb.WriteString(strings.Repeat("x", 10))
		sb.WriteString("\n")
	}
	sb.WriteString("FINAL-BOTTOM-LINE")
	if err := model.BeginTurn("turn-1"); err != nil {
		t.Fatalf("begin turn: %v", err)
	}
	if err := model.AppendEvent(&agent.Event{
		TurnID:  "turn-1",
		Type:    agent.EventTypeText,
		Phase:   agent.TurnPhaseStreamingText,
		Content: sb.String(),
	}); err != nil {
		t.Fatalf("append event: %v", err)
	}

	// Simulate basic-mode resize: SetSize followed by SyncViewportHeight.
	model.SetSize(60, 10)
	model.SyncViewportHeight()
	if !model.Viewport.AtBottom() {
		t.Fatal("expected viewport to remain at bottom after SetSize + SyncViewportHeight")
	}
	lines := strings.Split(ansi.Strip(model.View()), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[len(lines)-1]) != "" || strings.TrimSpace(lines[len(lines)-2]) != "FINAL-BOTTOM-LINE" {
		t.Fatalf("last two visible rows after SetSize + SyncViewportHeight = %q / %q, want %q / %q (all rows: %q)", lines[len(lines)-2], lines[len(lines)-1], "FINAL-BOTTOM-LINE", "", lines)
	}

	// Simulate session title appearing (viewport shrinks by 1 row).
	model.Title = "Session Title"
	model.SyncViewportHeight()
	if !model.Viewport.AtBottom() {
		t.Fatal("expected viewport to remain at bottom when title appears")
	}
	lines = strings.Split(ansi.Strip(model.View()), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[len(lines)-1]) != "" || strings.TrimSpace(lines[len(lines)-2]) != "FINAL-BOTTOM-LINE" {
		t.Fatalf("last two visible rows after title appears = %q / %q, want %q / %q", lines[len(lines)-2], lines[len(lines)-1], "FINAL-BOTTOM-LINE", "")
	}

	// Simulate manual scroll up: SyncViewportHeight must preserve non-bottom offset.
	model.Viewport.SetYOffset(3)
	model.Title = ""
	model.SyncViewportHeight()
	if model.Viewport.YOffset != 3 {
		t.Fatalf("manual scroll YOffset = %d, want 3", model.Viewport.YOffset)
	}
}

func TestOutputBoxAdvanceSpinnerAnimatesLatestStreamingItem(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(60, 12)
	model.AppendEvent(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeText,
		Phase:        agent.TurnPhaseStreamingText,
		Content:      "streaming reply",
	})

	firstFrame := strings.TrimSpace(ansi.Strip(model.toolSpinner.View()))
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, firstFrame+" streaming reply") {
		t.Fatalf("streaming item missing top-left spinner %q: %q", firstFrame, visible)
	}

	model.AdvanceToolSpinner()
	nextFrame := strings.TrimSpace(ansi.Strip(model.toolSpinner.View()))
	if nextFrame == firstFrame {
		t.Fatalf("expected spinner to advance during streaming text")
	}
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, nextFrame+" streaming reply") {
		t.Fatalf("streaming item did not update to next spinner frame %q: %q", nextFrame, visible)
	}

	// Completing the turn removes the spinner and makes AdvanceToolSpinner a no-op.
	model.AppendEvent(&agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseCompleted, End: true})
	if visible := ansi.Strip(model.Content); strings.Contains(visible, nextFrame) || !strings.Contains(visible, "streaming reply") {
		t.Fatalf("completed item should not retain spinner: %q", visible)
	}
	frameAfterDone := model.toolSpinner.View()
	model.AdvanceToolSpinner()
	if model.toolSpinner.View() != frameAfterDone {
		t.Fatalf("spinner advanced after turn completed: got %q, want %q", model.toolSpinner.View(), frameAfterDone)
	}
}

func TestOutputBoxToolGroupNavigationExpandDrilldownAndLiveGrowth(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(80, 16)
	if err := model.AppendUserMessageForTurn("user-1", "turn-1", "inspect files", "gpt-4", "openai"); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateStarted}); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "gen-1",
		Type:     agent.EventTypeToolCallRequest,
		ToolCall: &agent.ToolCallEvent{CallID: "c1", Name: "read", Arguments: `{"filename":"a.go"}`, Intent: `Read file "a.go"`, State: agent.ToolCallStateStarted},
	}); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "gen-1",
		Type:     agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "c1", Name: "read", Arguments: `{"filename":"a.go"}`, Intent: `Read file "a.go"`, Result: "package a", State: agent.ToolCallStateSucceeded},
	}); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "gen-1",
		Type:     agent.EventTypeToolCallRequest,
		ToolCall: &agent.ToolCallEvent{CallID: "c2", Name: "read", Arguments: `{"filename":"b.go"}`, Intent: `Read file "b.go"`, State: agent.ToolCallStateStarted},
	}); err != nil {
		t.Fatal(err)
	}

	// Running 2-call explore group is collapsed by default and animates spinner.
	initialFrame := strings.TrimSpace(ansi.Strip(model.toolSpinner.View()))
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, initialFrame+" Exploring 2 files (a.go, b.go)...") {
		t.Fatalf("expected collapsed running explore group, got:\n%s", visible)
	}
	model.AdvanceToolSpinner()
	nextFrame := strings.TrimSpace(ansi.Strip(model.toolSpinner.View()))
	if nextFrame == initialFrame || !strings.Contains(ansi.Strip(model.Content), nextFrame+" Exploring 2 files") {
		t.Fatalf("expected running tool group spinner to advance from %q to %q", initialFrame, nextFrame)
	}

	// Finish call c2 and focus the group.
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "gen-1",
		Type:     agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "c2", Name: "read", Arguments: `{"filename":"b.go"}`, Intent: `Read file "b.go"`, Result: "package b", State: agent.ToolCallStateSucceeded},
	})
	var groupID string
	for id := range model.ItemRows {
		if strings.HasPrefix(id, "group:") {
			groupID = id
			break
		}
	}
	if groupID == "" {
		t.Fatalf("expected group:* in ItemRows, got %+v", model.ItemRows)
	}
	model.FocusItem(groupID)

	// Press Enter to expand the group.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, "● Explored 2 files (a.go, b.go)") || !strings.Contains(visible, `Read a.go`) {
		t.Fatalf("group did not expand on Enter:\n%s", visible)
	}

	// Appending a 3rd consecutive read keeps the same stable group ID expanded.
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "gen-1",
		Type:     agent.EventTypeToolCallRequest,
		ToolCall: &agent.ToolCallEvent{CallID: "c3", Name: "read", Arguments: `{"filename":"c.go"}`, Intent: `Read file "c.go"`, State: agent.ToolCallStateStarted},
	})
	model.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "gen-1",
		Type:     agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "c3", Name: "read", Arguments: `{"filename":"c.go"}`, Intent: `Read file "c.go"`, Result: "package c", State: agent.ToolCallStateSucceeded},
	})
	if !model.ExpandedItems[groupID] {
		t.Fatalf("group %q did not stay expanded after growing", groupID)
	}
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, "● Explored 3 files (a.go, b.go, c.go)") {
		t.Fatalf("grown group did not stay expanded with 3 files:\n%s", visible)
	}

	// Press 'j' to step into the first child tool, then Enter to expand its Arguments/Result.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if strings.HasPrefix(model.FocusedItemID(), "group:") || model.FocusedItemID() == "" {
		t.Fatalf("expected 'j' to step into child tool, got %q", model.FocusedItemID())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, "package a") || (!strings.Contains(visible, "1 | package a") && !strings.Contains(visible, "1 │ package a")) {
		t.Fatalf("expected expanded child tool details:\n%s", visible)
	}

	// Single mouse click on group header (Line 0) immediately collapses the expanded group.
	headerRow := model.ItemRows[groupID].Start - model.Viewport.YOffset
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: headerRow})
	if visible := ansi.Strip(model.Content); !strings.Contains(visible, "● Explored 3 files (a.go, b.go, c.go)") || strings.Contains(visible, "package a") {
		t.Fatalf("mouse click did not collapse expanded group:\n%s", visible)
	}

	// Completing the turn makes AdvanceToolSpinner a no-op.
	model.AppendEvent(&agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseCompleted, End: true})
	frameDone := model.toolSpinner.View()
	model.AdvanceToolSpinner()
	if model.toolSpinner.View() != frameDone {
		t.Fatalf("spinner advanced after grouped tools completed")
	}
}

func TestOutputBoxSubagentSetupCollapsible(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(80, 24)
	model.Conversation.EnsureSubagentSetup(&agent.SubagentSetup{
		SessionID:          "sub-sess-99",
		ProfileName:        "researcher",
		ProfileDescription: "Read-only codebase explorer",
		TaskDescription:    "Analyze subagent flow",
		Prompt:             "Find all subagent RPC handlers",
		ProviderName:       "OpenAI",
		ModelID:            "gpt-5",
		ContextSize:        128000,
		AllowedTools:       []string{"glob", "grep", "read"},
		Permissions:        []string{"allow read(pkg/**)"},
		Background:         false,
		ExecutorID:         "local",
	})
	model.Refresh()

	expanded := ansi.Strip(model.Content)
	for _, want := range []string{
		"● Subagent Setup",
		"Session ID",
		"sub-sess-99",
		"Profile",
		"researcher",
		"Task",
		"Analyze subagent flow",
		"Model",
		"gpt-5",
		"OpenAI",
		"128k ctx",
		"Mode",
		"foreground",
		"Tools (3)",
		"glob, grep, read",
		"Permissions",
		"allow read(pkg/**)",
		"Prompt  Find all subagent RPC handlers",
	} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded setup missing %q:\n%s", want, expanded)
		}
	}
	if strings.Contains(expanded, "┌") || strings.Contains(expanded, "+--") {
		t.Fatalf("expanded setup should use label-content layout without ASCII table borders:\n%s", expanded)
	}
	// Must have an empty line keeping the leading vertical bar after title.
	if !strings.Contains(expanded, "● Subagent Setup\n  \n") {
		t.Fatalf("expanded setup missing blank bar line after title:\n%q", expanded)
	}

	// Focus the setup block and collapse with Enter.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if model.FocusedItemID() != "subagent-setup" {
		t.Fatalf("FocusedItemID = %q, want subagent-setup", model.FocusedItemID())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	collapsed := ansi.Strip(model.Content)
	if !strings.Contains(collapsed, "● Subagent Find all subagent RPC handlers") {
		t.Fatalf("collapsed setup header mismatch:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "128k ctx") {
		t.Fatalf("collapsed setup should hide detail table:\n%s", collapsed)
	}

	// Toggle back open with '\''.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'\''}})
	reexpanded := ansi.Strip(model.Content)
	if !strings.Contains(reexpanded, "● Subagent Setup") || !strings.Contains(reexpanded, "sub-sess-99") {
		t.Fatalf("'\\'' did not re-expand setup block:\n%s", reexpanded)
	}
}

func TestOutputBoxTableSubwidgetSelectionClickAndReasoningOverlap(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tr := transcript.New()
	if err := tr.AddUserMessage("user-1", "turn-1", "hi", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTextRun("reason-1", "turn-1", "gen-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("reason-1", "Inspecting metrics:\n\n| Metric | Value |\n|---|---:|\n| CPU | 42% |\n"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTextRun("text-1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("text-1", "# Report\n\n| ColumnAlphaLong | ColumnBetaLong | ColumnGammaLong | ColumnDeltaLong |\n|---|---|---|---|\n| prod-alpha-1 | ok-beta-1 | gamma-value-1 | delta-value-1 |\n"); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	conv := NewConversationModel()
	conv.Transcript = tr
	model := NewOutputBoxModelWithConversation(conv)
	model.SetSize(45, 30)

	rTableID := TableSubwidgetID("reason-1", 0)
	aTableID := TableSubwidgetID("text-1", 0)

	// 1. Non-overflowing reasoning table is NOT capturable; Enter and click are no-ops for capture.
	if model.IsTableCapturable(rTableID) {
		t.Fatalf("small reasoning table %q should not be capturable", rTableID)
	}
	model.FocusItem(rTableID)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.CapturedItemID != "" {
		t.Fatalf("Enter on non-overflowing table should not capture, got %q", model.CapturedItemID)
	}

	// 2. Overflowing assistant table IS capturable: Enter enters capture mode with pan controls.
	if !model.IsTableCapturable(aTableID) {
		t.Fatalf("wide assistant table %q should be capturable", aTableID)
	}
	var cmd tea.Cmd
	model.FocusItem(aTableID)
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatalf("expected inline table capture (no modal cmd), got %T", cmd())
	}
	if model.CapturedItemID != aTableID {
		t.Fatalf("Enter did not capture overflowing table %q, got %q", aTableID, model.CapturedItemID)
	}
	if !strings.Contains(ansi.Strip(model.Content), "[◀]") || !strings.Contains(ansi.Strip(model.Content), "[▶]") {
		t.Fatalf("captured inline table missing pan controls:\n%s", ansi.Strip(model.Content))
	}

	// 2b. While captured, mouse hover outside does not hijack focus; Right pans table; Esc releases capture.
	capturedRow := model.FocusedRow
	model.HoverAtRow(1)
	if model.FocusedRow != capturedRow || model.CapturedItemID != aTableID {
		t.Fatalf("mouse hover hijacked focus while captured: row=%d captured=%q", model.FocusedRow, model.CapturedItemID)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRight})
	if st := model.InlineTables[aTableID]; st == nil || st.ScrollX == 0 {
		t.Fatalf("Right did not pan captured table: %+v", st)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.CapturedItemID != "" {
		t.Fatalf("Esc did not release table capture: got %q", model.CapturedItemID)
	}

	// 3. Clicking overflowing table captures it; clicking outside releases capture without collapsing.
	aSpan := model.ItemRows[aTableID]
	model.Viewport.SetYOffset(0)
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: aSpan.Start + 1})
	if model.CapturedItemID != aTableID {
		t.Fatalf("click on overflowing table did not capture %q, got %q", aTableID, model.CapturedItemID)
	}
	rSpan := model.ItemRows["reason-1"]
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: rSpan.Start})
	if model.CapturedItemID != "" {
		t.Fatalf("click outside captured table should release capture, got %q", model.CapturedItemID)
	}
	if model.isReasoningCollapsed("reason-1") {
		t.Fatalf("click that releases capture should not also collapse reasoning")
	}

	// 4. Clicking reasoning Line 0 when not captured collapses it.
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: rSpan.Start})
	if !model.isReasoningCollapsed("reason-1") {
		t.Fatalf("click on reasoning Line 0 should collapse it")
	}
}

func TestOutputBox_SubagentCollapsibleSubfieldsInteraction(t *testing.T) {
	tr := transcript.New()
	if err := tr.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTool("spawn-1", "turn-1", "gen-1", "call-1", "spawn_subagent", `{"agent":"researcher","description":"Audit auth","prompt":"Inspect auth middleware and check token refresh edge cases."}`); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishTool("spawn-1", `{"subagent_id":"sub-1","output":"All auth checks passed cleanly with zero regressions."}`, "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	conv := NewConversationModel()
	conv.Transcript = tr
	model := NewOutputBoxModelWithConversation(conv)
	model.SetSize(80, 30)

	// Expand spawn-1 via Enter on Line 0 (no capture, no trap).
	model.FocusItem("spawn-1")
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.ExpandedItems["spawn-1"] || model.CapturedItemID != "" {
		t.Fatalf("expected spawn-1 expanded without capture, got expanded=%v captured=%q", model.ExpandedItems["spawn-1"], model.CapturedItemID)
	}

	promptID := SubfieldSubwidgetID("spawn-1", "prompt")
	resultID := SubfieldSubwidgetID("spawn-1", "result")
	promptSpan, ok := model.ItemRows[promptID]
	if !ok {
		t.Fatalf("expected prompt subfield span %q in ItemRows", promptID)
	}
	resultSpan, ok := model.ItemRows[resultID]
	if !ok {
		t.Fatalf("expected result subfield span %q in ItemRows", resultID)
	}
	if promptSpan.End-promptSpan.Start != 1 || resultSpan.End-resultSpan.Start != 1 {
		t.Fatalf("expected collapsed subfields to be 1 line each, got prompt=%+v result=%+v", promptSpan, resultSpan)
	}
	if resultSpan.Start != promptSpan.End {
		t.Fatalf("expected 0 blank lines between consecutive collapsed subfields, got prompt=%+v result=%+v", promptSpan, resultSpan)
	}

	// Press ' on PROMPT Line 0: toggles expansion.
	model.FocusedRow = promptSpan.Start
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'\''}})
	if !model.ExpandedItems[promptID] {
		t.Fatalf("expected PROMPT subfield to be expanded after '")
	}
	// Move onto PROMPT body line (>0): Enter is a no-op, ' collapses PROMPT and focuses its Line 0.
	promptBodyRow := model.ItemRows[promptID].Start + 1
	model.FocusedRow = promptBodyRow
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.ExpandedItems[promptID] {
		t.Fatalf("Enter on PROMPT body line should be a no-op")
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'\''}})
	if model.ExpandedItems[promptID] {
		t.Fatalf("expected PROMPT subfield to be collapsed after ' on body line")
	}
	if model.FocusedRow != model.TitleRows[promptID] {
		t.Fatalf("expected focus on PROMPT title row %d, got %d", model.TitleRows[promptID], model.FocusedRow)
	}

	// Move to collapsed RESULT Line 0 and press Enter: expands RESULT without capturing.
	resultSpan = model.ItemRows[resultID]
	model.FocusedRow = resultSpan.Start
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.ExpandedItems[resultID] || model.CapturedItemID != "" {
		t.Fatalf("expected RESULT subfield to expand without capture: expanded=%v captured=%q", model.ExpandedItems[resultID], model.CapturedItemID)
	}

	// Mouse click on expanded RESULT body line focuses it without collapsing.
	resultSpan = model.ItemRows[resultID]
	model.Viewport.SetYOffset(0)
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: resultSpan.Start + 1})
	if !model.ExpandedItems[resultID] || model.FocusedRow != resultSpan.Start+1 {
		t.Fatalf("clicking RESULT body line should focus only: expanded=%v row=%d", model.ExpandedItems[resultID], model.FocusedRow)
	}

	// Mouse click on expanded RESULT title row (Line 0) collapses it.
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, Y: resultSpan.Start})
	if model.ExpandedItems[resultID] {
		t.Fatalf("expected clicking expanded RESULT title row to collapse it")
	}

	// Collapsing parent spawn-1 hides child subfield from ItemRows.
	model.setWidgetExpanded("spawn-1", false)
	model.refreshTranscript(false, 0)
	if _, ok := model.ItemRows[resultID]; ok {
		t.Fatalf("collapsing parent should hide child subfield %q from ItemRows", resultID)
	}
}

func TestOutputBox_UnselectedActionBarInteraction(t *testing.T) {
	tr := transcript.New()
	if err := tr.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTool("spawn-1", "turn-1", "gen-1", "call-spawn", "spawn_subagent", `{"agent":"researcher","description":"Audit auth","prompt":"Inspect auth"}`); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishTool("spawn-1", `{"subagent_id":"sub-42","output":"Done"}`, "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTool("bash-1", "turn-1", "gen-1", "call-bash", "bash", `{"command":"echo hi"}`); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishTool("bash-1", `{"exit_code":0,"stdout":"hi\n","stderr":"warn\n"}`, "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	conv := NewConversationModel()
	conv.Transcript = tr
	model := NewOutputBoxModelWithConversation(conv)
	model.ExpandedItems["spawn-1"] = true
	model.ExpandedItems["bash-1"] = true
	model.SetSize(80, 30)

	// 1. Expanded spawn_subagent: move cursor to Open Session row, Enter emits OpenSubagentFocusMsg.
	if model.CapturedItemID != "" {
		t.Fatalf("expected CapturedItemID empty, got %q", model.CapturedItemID)
	}
	spawnActionRow := model.TitleRows["spawn-1"] + 1
	model.FocusedRow = spawnActionRow
	model.refreshTranscript(false, 0)
	if !model.IsOnActionBarRow() {
		t.Fatalf("expected IsOnActionBarRow() true on spawn_subagent action bar row %d", spawnActionRow)
	}
	var cmd tea.Cmd
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("expected OpenSubagentFocusMsg cmd from Enter on unselected Open Session row")
	}
	openMsg, ok := cmd().(OpenSubagentFocusMsg)
	if !ok || openMsg.SubagentID != "sub-42" {
		t.Fatalf("unexpected msg from Enter on Open Session: %#v", cmd())
	}

	// Clicking Open Session while unselected also emits OpenSubagentFocusMsg.
	var spawnHit MouseHitRegion
	for _, h := range model.HitRegions {
		if h.ItemID == "spawn-1" && h.Action == "open_subagent:sub-42" {
			spawnHit = h
			break
		}
	}
	cmd = model.ClickAt(spawnHit.StartX+1, spawnHit.Row)
	if cmd == nil {
		t.Fatalf("expected OpenSubagentFocusMsg cmd from click on unselected Open Session button")
	}
	if msg, ok := cmd().(OpenSubagentFocusMsg); !ok || msg.SubagentID != "sub-42" {
		t.Fatalf("unexpected msg from click on Open Session: %#v", msg)
	}

	// 2. Simply expanded (unselected) bash: move cursor to control bar, Right moves to Stdout, Enter switches filter.
	bashActionRow := model.TitleRows["bash-1"] + 1
	model.FocusedRow = bashActionRow
	model.refreshTranscript(false, 0)
	if !model.IsOnActionBarRow() {
		t.Fatalf("expected IsOnActionBarRow() true on bash action bar row %d", bashActionRow)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRight})
	st := model.ensureInlineBashState("bash-1")
	if st.FocusedChip != 1 {
		t.Fatalf("FocusedChip after Right = %d, want 1 (Stdout)", st.FocusedChip)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if st.Filter != BashStreamFilterStdout {
		t.Fatalf("Filter after Enter on Stdout = %q, want %q", st.Filter, BashStreamFilterStdout)
	}
	// Clicking Follow while unselected toggles AutoFollow.
	var followHit MouseHitRegion
	for _, h := range model.HitRegions {
		if h.ItemID == "bash-1" && h.Action == "bash_toggle_follow" {
			followHit = h
			break
		}
	}
	prevFollow := st.AutoFollow
	_ = model.ClickAt(followHit.StartX+1, followHit.Row)
	if st.AutoFollow == prevFollow {
		t.Fatalf("expected clicking Follow while unselected to toggle AutoFollow")
	}
}

func TestOutputBox_OutsideClickBelowCapturedTableAdjustsFocusedRow(t *testing.T) {
	tr := transcript.New()
	if err := tr.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTextRun("text-1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("text-1", "| ColumnAlphaLong | ColumnBetaLong | ColumnGammaLong | ColumnDeltaLong |\n|---|---|---|---|\n| val-1 | val-2 | val-3 | val-4 |\n\nLine after table"); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := tr.AddUserMessage("user-after", "turn-2", "follow-up prompt", "gpt-5", "openai"); err != nil {
		t.Fatal(err)
	}

	conv := NewConversationModel()
	conv.Transcript = tr
	model := NewOutputBoxModelWithConversation(conv)
	model.SetSize(45, 30)

	tableID := TableSubwidgetID("text-1", 0)
	model.FocusItem(tableID)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.CapturedItemID != tableID {
		t.Fatalf("expected table %q captured, got %q", tableID, model.CapturedItemID)
	}

	// Click the title row of user-after BELOW the captured table while the 1-row pan control bar is visible.
	capturedUserStart := model.ItemRows["user-after"].Start
	model.Viewport.SetYOffset(0)
	model, _ = model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 3, Y: capturedUserStart})

	if model.CapturedItemID != "" {
		t.Fatalf("expected outside click below table to release capture, got %q", model.CapturedItemID)
	}
	wantRow := model.ItemRows["user-after"].Start
	if wantRow != capturedUserStart-1 {
		t.Fatalf("expected user-after start to shift up by 1 after releasing table control bar: before=%d after=%d", capturedUserStart, wantRow)
	}
	if model.FocusedRow != wantRow {
		t.Fatalf("FocusedRow = %d, want exact shifted row %d (owner=%q)", model.FocusedRow, wantRow, model.FocusedItemID())
	}
}

func TestRenderFrozenBackgroundStartedIconVsLiveSpinner(t *testing.T) {
	bashItem := transcript.Item{
		ID:    "tool-bash-1",
		Kind:  transcript.KindToolInvocation,
		State: transcript.StateRunning,
		Tool: &transcript.ToolInvocation{
			CallID:    "call-bash-1",
			Name:      "bash",
			Intent:    "Run long build",
			BashJobID: "job-1",
			BashState: "running",
		},
	}
	bashStates := map[string]BashWidgetStatus{
		"call-bash-1": {JobID: "job-1", State: "running", Background: true},
	}
	frozenBash := ansi.Strip(RenderFrozenTranscriptItem(bashItem, 80, bashStates, nil))
	if !strings.Contains(frozenBash, "◌") || !strings.Contains(frozenBash, "Run long build") {
		t.Fatalf("frozen background bash should render ◌ icon: %q", frozenBash)
	}

	subItem := transcript.Item{
		ID:    "tool-sub-1",
		Kind:  transcript.KindToolInvocation,
		State: transcript.StateSucceeded,
		Tool: &transcript.ToolInvocation{
			CallID: "call-sub-1",
			Name:   "spawn_subagent",
			Intent: "Audit repo",
			Result: `{"subagent_id":"sub-bg-1"}`,
		},
	}
	subInfos := map[string]SubagentWidgetInfo{
		"sub-bg-1": {SubagentID: "sub-bg-1", Status: "running", Background: true},
	}
	frozenSub := ansi.Strip(RenderFrozenTranscriptItem(subItem, 80, nil, subInfos))
	if !strings.Contains(frozenSub, "◌") || !strings.Contains(frozenSub, "Audit repo") {
		t.Fatalf("frozen background subagent should render ◌ icon: %q", frozenSub)
	}

	// In Focus Mode (non-frozen), the starting widget keeps its live spinner while running
	// and updates to a solid status dot when finished.
	conv := NewConversationModel()
	if err := conv.Transcript.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartTool("tool-sub-1", "turn-1", "gen-1", "call-sub-1", "spawn_subagent", `{"prompt":"audit"}`, "Audit repo"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishTool("tool-sub-1", `{"subagent_id":"sub-bg-1"}`, "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	model := NewOutputBoxModelWithConversation(conv)
	model.SetSubagentInfos(subInfos)
	model.SetSize(80, 20)
	if !model.hasActiveSpinner() {
		t.Fatal("expected Focus Mode OutputBox to keep spinner active while background subagent is running")
	}
	liveView := ansi.Strip(model.Content)
	if strings.Contains(liveView, "◌") || !strings.Contains(liveView, "[bg running]") {
		t.Fatalf("Focus Mode should render live spinner (not ◌) for running background subagent: %q", liveView)
	}
	// Advancing spinner tick must invalidate render cache and animate the running background subagent icon.
	model.AdvanceToolSpinner()
	if ansi.Strip(model.Content) == liveView {
		t.Fatalf("AdvanceToolSpinner did not animate running background spawn_subagent widget: %q", liveView)
	}

	// Mark subagent succeeded -> solid dot, no [bg running].
	subInfos["sub-bg-1"] = SubagentWidgetInfo{SubagentID: "sub-bg-1", Status: "succeeded", Background: true}
	model.SetSubagentInfos(subInfos)
	model.Refresh()
	doneView := ansi.Strip(model.Content)
	if strings.Contains(doneView, "[bg running]") || !strings.Contains(doneView, "●") {
		t.Fatalf("finished background subagent should update to solid status dot: %q", doneView)
	}
}

func TestOutputBoxJumpToItemFromCompletionNoticeEnterClickAndCollapsedGroup(t *testing.T) {
	conv := NewConversationModel()
	if err := conv.Transcript.StartTurn("turn-a"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartGeneration("turn-a", "gen-a"); err != nil {
		t.Fatal(err)
	}
	// Two consecutive tool calls form a collapsible tool group (collapsed by default).
	if err := conv.Transcript.StartTool("tool-read-1", "turn-a", "gen-a", "call-1", "read_file", `{}`, "Read config"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishTool("tool-read-1", "ok", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.StartTool("tool-bash-1", "turn-a", "gen-a", "call-2", "bash", `{"command":"make"}`, "Run make"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishTool("tool-bash-1", "bg", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishGeneration("turn-a", "gen-a", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishTurn("turn-a", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	noticeID := conv.AppendNoticeWithTarget("Background bash finished (succeeded): Run make", transcript.StateSucceeded, "tool-bash-1")
	if noticeID == "" {
		t.Fatal("AppendNoticeWithTarget returned empty item ID")
	}

	model := NewOutputBoxModelWithConversation(conv)
	model.SetSize(80, 20)

	// Focus the completion notice row and check hint + Enter jump-back.
	model.FocusItem(string(noticeID))
	hints := model.FocusedLineHints()
	foundJumpHint := false
	for _, h := range hints {
		if h.Key == "Enter" && h.Label == "Jump to widget" {
			foundJumpHint = true
			break
		}
	}
	if !foundJumpHint {
		t.Fatalf("expected Jump to widget hint on completion notice, got %+v", hints)
	}
	_ = model.ActivateFocusedLine()
	if model.FocusedItemID() != "tool-bash-1" {
		t.Fatalf("Enter on completion notice focused %q, want tool-bash-1", model.FocusedItemID())
	}
	if titleRow, ok := model.TitleRows["tool-bash-1"]; !ok || model.FocusedRow != titleRow {
		t.Fatalf("Enter did not land on tool-bash-1 Line 0: focused=%d titleRow=%d ok=%t", model.FocusedRow, titleRow, ok)
	}

	// Clicking the completion notice also jumps back to tool-bash-1 Line 0.
	noticeRow := model.ItemRows[string(noticeID)].Start
	_ = model.ClickAt(4, noticeRow)
	if model.FocusedItemID() != "tool-bash-1" {
		t.Fatalf("Click on completion notice focused %q, want tool-bash-1", model.FocusedItemID())
	}
}
