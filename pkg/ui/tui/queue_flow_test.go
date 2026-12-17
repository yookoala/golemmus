package tui

// Tests for the plan §9 queue TUI wiring: the queue_update notification path
// into GlobalState, the busy-state "queue: N (paused)" status line, the queue
// strip under the input box, and the /queue command entry points driving the
// hub RPCs (pause toggle, discard, edit, reorder, manual send).

import (
	"encoding/json"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// queueCallTestClient records the wire calls the queue flow issues, standing
// in for *RemoteAgentClient's generic Call surface (queueCommandClient).
type queueCallTestClient struct {
	*testAgentClient
	calls   []wire.Request
	callErr error
}

func (c *queueCallTestClient) Call(method string, params any, _ any) error {
	encoded, err := json.Marshal(params)
	if err != nil {
		c.callErr = err
		return err
	}
	c.calls = append(c.calls, wire.Request{Method: method, Params: encoded})
	return c.callErr
}

func newQueueFlowTestModel(t *testing.T, client *queueCallTestClient) BasicStateModel {
	t.Helper()
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.Agent = client
	return model
}

func sampleQueueUpdate() wire.QueueUpdateParams {
	return wire.QueueUpdateParams{
		Paused: false,
		Items: []wire.QueueItemView{
			{ID: "q-1", Text: "fix the parser", State: wire.ItemStateTodo},
			{ID: "q-2", Text: "run the tests", State: wire.ItemStateTodo},
			{ID: "q-3", Text: "write the report", State: wire.ItemStateDoing},
		},
	}
}

// TestQueueUpdateNotificationAppliesState: a hub queue_update notification
// lands in GlobalState verbatim — full ordered items plus the pause flag.
func TestQueueUpdateNotificationAppliesState(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	updated, _ := model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)
	if model.QueuePaused {
		t.Fatal("queue must not be paused by a non-paused notification")
	}
	if len(model.QueueItems) != 3 {
		t.Fatalf("queue items = %+v, want three", model.QueueItems)
	}
	if model.QueueItems[1].ID != "q-2" {
		t.Fatalf("items = %+v, want the notification's order", model.QueueItems)
	}
	// A paused notification flips the flag.
	updated, _ = model.Update(hubQueueUpdateMsg{update: wire.QueueUpdateParams{Paused: true, Items: model.QueueItems}})
	model = updated.(BasicStateModel)
	if !model.QueuePaused {
		t.Fatal("paused notification must set the pause flag")
	}
}

// TestQueueStatusLineWhileReceiving: while receiving with queued items, the
// status line shows "queue: N"; with the pause flag it shows "queue: N
// (paused)". Idle renders no queue status; an empty queue renders none.
func TestQueueStatusLineWhileReceiving(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	updated, _ := model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)

	// Idle: no queue status regardless of contents.
	model.updateTurnStatus(model.now())
	if strings.Contains(model.StatusText, "queue:") {
		t.Fatalf("idle status = %q, must carry no queue summary", model.StatusText)
	}

	// Busy, unpaused.
	model.Receiving = true
	model.updateTurnStatus(model.now())
	if model.StatusText != "queue: 3" {
		t.Fatalf("busy status = %q, want \"queue: 3\" (two todo + one doing)", model.StatusText)
	}

	// Busy, paused: the done/done items still count as live, the flag shows.
	updated, _ = model.Update(hubQueueUpdateMsg{update: wire.QueueUpdateParams{Paused: true, Items: sampleQueueUpdate().Items}})
	model = updated.(BasicStateModel)
	model.updateTurnStatus(model.now())
	if model.StatusText != "queue: 3 (paused)" {
		t.Fatalf("busy paused status = %q, want \"queue: 3 (paused)\"", model.StatusText)
	}

	// Discarded items never count as live queue positions.
	updated, _ = model.Update(hubQueueUpdateMsg{update: wire.QueueUpdateParams{
		Items: append(sampleQueueUpdate().Items, wire.QueueItemView{ID: "q-4", Text: "old", State: wire.ItemStateDiscarded}),
	}})
	model = updated.(BasicStateModel)
	if text := queueStatusText(model.GlobalState); text != "queue: 3" {
		t.Fatalf("status with a discarded item = %q, want \"queue: 3\"", text)
	}
}

// TestQueueStripRendersUnderInputBox: with queued items the one-line strip
// renders under the input box; with an empty queue it vanishes.
func TestQueueStripRendersUnderInputBox(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	if height := model.queueStripHeight(); height != 0 {
		t.Fatalf("empty queue strip height = %d, want 0", height)
	}
	updated, _ := model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)
	if height := model.queueStripHeight(); height != 1 {
		t.Fatalf("queue strip height = %d, want 1", height)
	}
	strip := model.queueStripView(80)
	if !strings.Contains(strip, "3 queued") || !strings.Contains(strip, "2 todo") || !strings.Contains(strip, "1 doing") {
		t.Fatalf("strip = %q, want the queued/todo/doing summary", strip)
	}
	if strings.Contains(strip, "paused") {
		t.Fatalf("unpaused strip must not claim a pause: %q", strip)
	}
	// The pause flag marks the strip.
	updated, _ = model.Update(hubQueueUpdateMsg{update: wire.QueueUpdateParams{Paused: true, Items: sampleQueueUpdate().Items}})
	model = updated.(BasicStateModel)
	if strip := model.queueStripView(80); !strings.Contains(strip, "paused") {
		t.Fatalf("paused strip = %q, want the pause marker", strip)
	}
}

// TestQueuePauseCommandsShareOneMechanism: /queue_pause and /queue_unpause
// both route to the one toggle (queue_set_paused) — decision 012 "Commands".
func TestQueuePauseCommandsShareOneMechanism(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/queue_pause"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("/queue_pause produced no command")
	}
	_ = cmd()
	if len(client.calls) != 1 || client.calls[0].Method != wire.MethodQueueSetPaused {
		t.Fatalf("calls = %+v, want exactly one queue_set_paused", client.calls)
	}
	var params wire.QueueSetPausedParams
	if err := json.Unmarshal(client.calls[0].Params, &params); err != nil {
		t.Fatalf("decode queue_set_paused: %v", err)
	}
	if !params.Paused {
		t.Fatalf("/queue_pause sent paused = %t, want true", params.Paused)
	}

	// While paused, /queue_pause is a no-op (the flag already matches).
	model.QueuePaused = true
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/queue_pause"})
	model = updated.(BasicStateModel)
	if cmd != nil {
		_ = cmd()
	}
	if len(client.calls) != 1 {
		t.Fatalf("a redundant /queue_pause must not re-issue: calls = %+v", client.calls)
	}

	// /queue_unpause flips it back.
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/queue_unpause"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("/queue_unpause produced no command")
	}
	_ = cmd()
	if len(client.calls) != 2 || client.calls[1].Method != wire.MethodQueueSetPaused {
		t.Fatalf("calls = %+v, want the second call to be queue_set_paused", client.calls)
	}
	if err := json.Unmarshal(client.calls[1].Params, &params); err != nil {
		t.Fatalf("decode second queue_set_paused: %v", err)
	}
	if params.Paused {
		t.Fatal("/queue_unpause must send paused = false")
	}
}

// TestQueueOverlayActionsIssueRPCs: the overlay's keys (discard x, reorder
// arrows, edit submit) all reach the hub through the shared flow methods.
func TestQueueOverlayActionsIssueRPCs(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)

	updated, _ := model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)

	// Discard q-1.
	updated, cmd := model.Update(component.QueueOverlayDiscardMsg{ID: "q-1"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("discard produced no command")
	}
	_ = cmd()
	if len(client.calls) != 1 || client.calls[0].Method != wire.MethodQueueRemove {
		t.Fatalf("calls = %+v, want queue_remove", client.calls)
	}

	// Reorder q-3 down by one.
	updated, cmd = model.Update(component.QueueOverlayReorderMsg{ID: "q-3", Delta: 1})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("reorder produced no command")
	}
	_ = cmd()
	if len(client.calls) != 2 || client.calls[1].Method != wire.MethodQueueReorder {
		t.Fatalf("calls = %+v, want queue_reorder", client.calls)
	}
	var params wire.QueueReorderParams
	if err := json.Unmarshal(client.calls[1].Params, &params); err != nil {
		t.Fatalf("decode queue_reorder: %v", err)
	}
	if params.ID != "q-3" || params.To != 2 {
		t.Fatalf("reorder params = %+v, want q-3 to index 2", params)
	}

	// Edit q-2 (the overlay's editor submits through editQueueItem).
	updated, cmd = model.Update(component.QueueOverlayEditSubmitMsg{ID: "q-2", Text: "run all the tests"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("edit submit produced no command")
	}
	_ = cmd()
	if len(client.calls) != 3 || client.calls[2].Method != wire.MethodQueueEdit {
		t.Fatalf("calls = %+v, want queue_edit", client.calls)
	}
	var edit wire.QueueEditParams
	if err := json.Unmarshal(client.calls[2].Params, &edit); err != nil {
		t.Fatalf("decode queue_edit: %v", err)
	}
	if edit.ID != "q-2" || edit.Text != "run all the tests" {
		t.Fatalf("edit params = %+v", edit)
	}

	// Manual send of the doing item is refused client-side (only todo sends);
	// the flow still issues the RPC and surfaces the hub's rejection.
	updated, cmd = model.Update(component.QueueOverlaySendMsg{ID: "q-3"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("send produced no command")
	}
	_ = cmd()
	if len(client.calls) != 4 || client.calls[3].Method != wire.MethodQueueSend {
		t.Fatalf("calls = %+v, want queue_send", client.calls)
	}
}

// TestQueueSendFromViewerlessClientSurfacesError: without a hub client the
// send surfaces "requires a hub connection" instead of failing silently.
func TestQueueSendFromViewerlessClientSurfacesError(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	updated, cmd := model.sendQueueItem("q-9")
	if cmd != nil {
		t.Fatal("a hub-less client must not produce an RPC command")
	}
	if !strings.Contains(updated.OutputBox.Content, "hub connection") {
		t.Fatalf("output = %q, want a hub-connection error", updated.OutputBox.Content)
	}
}

// TestQueueReorderTargetClamps: reorder targets stay within the full item
// list and never produce a negative index.
func TestQueueReorderTargetClamps(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	updated, _ := model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)
	if got := model.queueReorderTarget("q-1", -1); got != 0 {
		t.Fatalf("reorder target for the first item down = %d, want 0", got)
	}
	if got := model.queueReorderTarget("q-3", 1); got != 2 {
		t.Fatalf("reorder target for the last item = %d, want 2 (clamped)", got)
	}
	if got := model.queueReorderTarget("missing", 1); got != 0 {
		t.Fatalf("reorder target for an unknown item = %d, want 0", got)
	}
}// TestQueueOverlayRendersOnView: the phase-4 review finding — the overlay was
// wired into Update but View() never rendered it, so /queue showed nothing
// while its keystrokes were swallowed. Opening /queue must render the overlay
// content full-screen (centred placement like the ExecutorsPopup); closing
// returns to the plain inline view.
func TestQueueOverlayRendersOnView(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/queue"})
	model = updated.(BasicStateModel)
	if !model.QueueOverlayVisible || model.Focus != FocusQueueOverlay {
		t.Fatalf("/queue state = visible:%t focus:%d, want visible and FocusQueueOverlay", model.QueueOverlayVisible, model.Focus)
	}
	_ = cmd()

	view := model.View()
	if view == "" || view == "Starting..." {
		t.Fatalf("View() while /queue is open = %q, want the overlay rendered", view)
	}
	if !strings.Contains(view, "Instruction Queue") {
		t.Fatalf("View() while /queue is open must render the overlay header, got:\n%s", view)
	}
	if !strings.Contains(view, "fix the parser") {
		t.Fatalf("View() while /queue is open must render queued items, got:\n%s", view)
	}
	// The overlay is a heavy full-screen flow: it must replace the inline view,
	// not stack on top of it.
	if strings.Contains(view, "InputBox") || strings.Contains(view, "footer") {
		t.Fatalf("View() while /queue is open must not stack the overlay on the inline view:\n%s", view)
	}

	// Esc closes it (the overlay emits QueueOverlayCloseMsg) and the view
	// returns to the plain inline layout.
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("Esc in the /queue overlay must emit the close message")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.QueueOverlayVisible {
		t.Fatal("esc must dismiss the /queue overlay")
	}
	closedView := model.View()
	if strings.Contains(closedView, "Instruction Queue") {
		t.Fatalf("view after closing /queue still renders the overlay:\n%s", closedView)
	}
}

// TestRewindQueueEditAltScreenHandoff: the review finding's second leak — the
// queue overlay was missing from hasAltScreenOverlayOpen, so closing it after
// the rewind picker's Edit action left the terminal stuck on the alternate
// screen. The overlay opens FROM the alt-screen picker and inherits the
// alt-screen hold (enterAltScreenOverlayCmd is a no-op), and closing it must
// exit the alt screen exactly once; Send exits it outright.
func TestRewindQueueEditAltScreenHandoff(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(hubQueueUpdateMsg{update: sampleQueueUpdate()})
	model = updated.(BasicStateModel)

	// Simulate the alt-screen state the rewind picker holds when its Edit
	// action fires.
	model.RewindPickerVisible = true
	model.InAltScreenOverlay = true
	if !model.hasAltScreenOverlayOpen() {
		t.Fatal("the alt-screen rewrite must register RewindPickerVisible as an alt-screen overlay")
	}

	updated, cmd := model.Update(component.RewindQueueEditMsg{Entry: component.RewindPickerEntry{ID: "q-1"}})
	model = updated.(BasicStateModel)
	// handleRewindQueueEdit ends with enterAltScreenOverlayCmd, which is a
	// no-op (returns nil) while the picker already holds the alt screen.
	if cmd != nil {
		_ = cmd()
		t.Fatal("handleRewindQueueEdit's enterAltScreenOverlayCmd must be a no-op while the picker holds the alt screen")
	}
	if !model.QueueOverlayVisible || model.RewindPickerVisible {
		t.Fatalf("rewind queue edit state = overlay:%t picker:%t, want overlay:true picker:false", model.QueueOverlayVisible, model.RewindPickerVisible)
	}
	if model.QueueOverlay.Mode != component.QueueOverlayModeEdit {
		t.Fatalf("rewind queue edit mode = %d, want the item's editor pre-installed", model.QueueOverlay.Mode)
	}
	if !model.InAltScreenOverlay {
		t.Fatal("the overlay must inherit the picker's alt-screen hold")
	}
	// While the overlay holds the screen, the plain exit helper must refuse —
	// this is the exact gap the review flagged.
	if cmd := model.exitAltScreenOverlayCmd(); cmd != nil {
		t.Fatal("exitAltScreenOverlayCmd must be refused while the /queue overlay holds the alt screen")
	}
	// Esc from the editor returns to list mode; a second Esc closes the
	// overlay (QueueOverlayCloseMsg -> closeQueueOverlay).
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd != nil {
		_ = cmd()
	}
	if model.QueueOverlay.Mode != component.QueueOverlayModeList || !model.QueueOverlayVisible {
		t.Fatalf("first esc = mode:%d visible:%t, want list mode with the overlay open", model.QueueOverlay.Mode, model.QueueOverlayVisible)
	}
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("esc in the rewind-edit overlay must emit the close message")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.QueueOverlayVisible || model.InAltScreenOverlay {
		t.Fatalf("closing the rewind-edit overlay: visible=%t alt=%t, want false/false", model.QueueOverlayVisible, model.InAltScreenOverlay)
	}
	if cmd := model.exitAltScreenOverlayCmd(); cmd != nil {
		t.Fatal("after the overlay closes, the alt screen must already have been exited")
	}
	// The overlay's own View() renders while it holds the alt screen; it
	// inherits the alt screen when the picker no longer holds it (the fresh
	// /queue open path).
	updated, cmd = model.Update(component.RewindQueueEditMsg{Entry: component.RewindPickerEntry{ID: "q-1"}})
	model = updated.(BasicStateModel)
	if cmd != nil {
		_ = cmd()
	}
	if !strings.Contains(model.View(), "Instruction Queue") {
		t.Fatalf("the rewind-edit overlay must render on View(), got:\n%s", model.View())
	}
	if !model.InAltScreenOverlay {
		t.Fatal("the overlay must inherit the alt screen when the picker no longer holds it (fresh /queue open path)")
	}

	// Send from the picker exits the alt screen outright — no overlay holds it.
	model.QueueOverlayVisible = false
	model.RewindPickerVisible = true
	model.InAltScreenOverlay = true
	updated, cmd = model.Update(component.RewindQueueSendMsg{Entry: component.RewindPickerEntry{ID: "q-2"}})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("rewind queue send must return a command")
	}
	_ = cmd()
	if model.QueueOverlayVisible || model.RewindPickerVisible || model.InAltScreenOverlay {
		t.Fatalf("rewind queue send state = overlay:%t picker:%t alt:%t, want all false", model.QueueOverlayVisible, model.RewindPickerVisible, model.InAltScreenOverlay)
	}
}