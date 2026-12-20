package tui

// Tests for the plan §9 queue TUI wiring: the queue_update notification path
// into GlobalState, the busy-state "queue: N (paused)" status line, the queue
// strip under the input box, and the /queue command entry points driving the
// hub RPCs (pause toggle, discard, edit, reorder, manual send).

import (
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// queueCallTestClient records the wire calls the queue flow issues, standing
// in for *RemoteAgentClient's generic Call surface (queueCommandClient).
type queueCallTestClient struct {
	*testAgentClient
	mu      sync.Mutex
	calls   []wire.Request
	callErr error
}

func (c *queueCallTestClient) Call(method string, params any, _ any) error {
	encoded, err := json.Marshal(params)
	if err != nil {
		c.mu.Lock()
		c.callErr = err
		c.mu.Unlock()
		return err
	}
	c.mu.Lock()
	c.calls = append(c.calls, wire.Request{Method: method, Params: encoded})
	callErr := c.callErr
	c.mu.Unlock()
	return callErr
}

func (c *queueCallTestClient) snapshotCalls() []wire.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wire.Request(nil), c.calls...)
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
// Fresh models default to QueuePaused=true, and explicit /queue_pause or
// /queue_unpause commands always send the RPC so the hub remains authoritative.
func TestQueuePauseCommandsShareOneMechanism(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)
	if !model.QueuePaused {
		t.Fatal("fresh BasicStateModel should default to QueuePaused=true (decision 012)")
	}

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

	// Explicit /queue_pause while local QueuePaused is already true still sends
	// the RPC (no client-side equality short-circuit — hub is authoritative).
	model.QueuePaused = true
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/queue_pause"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("explicit /queue_pause must always send queue_set_paused")
	}
	_ = cmd()
	if len(client.calls) != 2 {
		t.Fatalf("explicit /queue_pause must issue RPC: calls = %+v", client.calls)
	}

	// /queue_unpause flips it back.
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/queue_unpause"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("/queue_unpause produced no command")
	}
	_ = cmd()
	if len(client.calls) != 3 || client.calls[2].Method != wire.MethodQueueSetPaused {
		t.Fatalf("calls = %+v, want the third call to be queue_set_paused", client.calls)
	}
	if err := json.Unmarshal(client.calls[2].Params, &params); err != nil {
		t.Fatalf("decode third queue_set_paused: %v", err)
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
}

// TestQueueOverlayRendersOnView: the phase-4 review finding — the overlay was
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
	// handleRewindQueueEdit batches the editor's focus/blink cmd + refreshQueue
	// while preserving the existing alt-screen hold (enterAltScreenOverlayCmd is
	// a no-op because the picker already holds it).
	if cmd == nil {
		t.Fatal("handleRewindQueueEdit should batch editor focus and queue refresh commands")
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

// TestQueueHydrationOnInitAndSessionSwitch verifies B9 (TUI): Init() triggers
// queue_list refresh, and completeBrowserAttach resets stale queue state and
// fires a fresh queue_list refresh.
func TestQueueHydrationOnInitAndSessionSwitch(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)

	initCmd := model.Init()
	if initCmd == nil {
		t.Fatal("Init() should return batched commands including refreshQueue")
	}
	// Execute batched Init commands (with bounded wait since Init also
	// includes long-lived cmds like waitForAgentEventStream and blink) and
	// confirm queue_list was issued.
	executeBatchCmdsBounded(initCmd)
	sawList := false
	for _, call := range client.snapshotCalls() {
		if call.Method == wire.MethodQueueList {
			sawList = true
		}
	}
	if !sawList {
		t.Fatalf("Init() did not call queue_list; calls = %+v", client.snapshotCalls())
	}

	// Populate stale queue state and open overlay before session switch.
	client.mu.Lock()
	client.calls = nil
	client.mu.Unlock()
	model.QueueItems = sampleQueueUpdate().Items
	model.QueuePaused = false
	model.QueueOverlayVisible = true

	switched, attachCmd := model.completeBrowserAttach(sessionBrowserAttachResultMsg{
		Row:    component.SessionBrowserRow{ID: "sess-2"},
		Attach: wire.SessionsAttachResult{SessionID: "sess-2", Role: "controller"},
		Window: wire.Window{},
	})
	if len(switched.QueueItems) != 0 || !switched.QueuePaused || switched.QueueOverlayVisible {
		t.Fatalf("completeBrowserAttach did not reset queue state: items=%d paused=%t visible=%t",
			len(switched.QueueItems), switched.QueuePaused, switched.QueueOverlayVisible)
	}
	executeBatchCmdsBounded(attachCmd)
	sawListAfterSwitch := false
	for _, call := range client.snapshotCalls() {
		if call.Method == wire.MethodQueueList {
			sawListAfterSwitch = true
		}
	}
	if !sawListAfterSwitch {
		t.Fatalf("completeBrowserAttach did not call queue_list; calls = %+v", client.snapshotCalls())
	}
}

func executeBatchCmdsBounded(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	done := make(chan tea.Msg, 1)
	go func() {
		done <- cmd()
	}()
	select {
	case msg := <-done:
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				executeBatchCmdsBounded(sub)
			}
		}
	case <-time.After(50 * time.Millisecond):
	}
}

// TestRewindQueueEditFallsBackToEntryPromptWhenUnhydrated verifies B9 (TUI):
// if QueueItems has not been hydrated yet, handleRewindQueueEdit seeds the
// editor with msg.Entry.Prompt and requests a queue refresh.
func TestRewindQueueEditFallsBackToEntryPromptWhenUnhydrated(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)
	model.RewindPickerVisible = true

	updated, cmd := model.Update(component.RewindQueueEditMsg{
		Entry: component.RewindPickerEntry{ID: "q-unhydrated", Prompt: "fallback prompt text"},
	})
	model = updated.(BasicStateModel)
	if !model.QueueOverlayVisible || model.QueueOverlay.Mode != component.QueueOverlayModeEdit {
		t.Fatalf("expected edit overlay open, visible=%t mode=%v", model.QueueOverlayVisible, model.QueueOverlay.Mode)
	}
	// Submitting immediately with Enter must submit the fallback text.
	_, submitCmd := model.QueueOverlay.Update(tea.KeyMsg{Type: tea.KeyEnter})
	submitMsg, ok := submitCmd().(component.QueueOverlayEditSubmitMsg)
	if !ok || submitMsg.ID != "q-unhydrated" || submitMsg.Text != "fallback prompt text" {
		t.Fatalf("submitMsg = %#v, want fallback prompt text", submitMsg)
	}
	executeBatchCmdsBounded(cmd)
	sawList := false
	for _, call := range client.snapshotCalls() {
		if call.Method == wire.MethodQueueList {
			sawList = true
		}
	}
	if !sawList {
		t.Fatalf("handleRewindQueueEdit did not kick off refreshQueue; calls = %+v", client.snapshotCalls())
	}
}

// TestQueueLiveNoticeAndPromptDelivery verifies B3 (TUI): live hub queue_notice
// and queue_prompt notifications render immediately and idempotently, and
// RemoteAgentClient dispatches both wire notifications to registered handlers.
func TestQueueLiveNoticeAndPromptDelivery(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.SessionID = "sess-1"

	// Live notice appends to transcript.
	updated, _ := model.Update(hubQueueNoticeMsg{
		SessionID: "sess-1",
		Text:      "queue: item q-0 ready — /queue_unpause to start, or open /queue",
	})
	model = updated.(BasicStateModel)
	foundNotice := false
	for _, it := range model.Conversation.Snapshot().Items {
		if strings.Contains(it.Text, "item q-0 ready") {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Fatalf("hubQueueNoticeMsg did not append notice to Conversation: %+v", model.Conversation.Snapshot().Items)
	}

	// Live prompt appends idempotently keyed by "user:"+turnID.
	promptMsg := hubQueuePromptMsg{
		SessionID: "sess-1",
		TurnID:    "turn-auto-1",
		ItemID:    "user:turn-auto-1",
		Text:      "auto-advanced instruction",
	}
	updated, _ = model.Update(promptMsg)
	model = updated.(BasicStateModel)
	updated, _ = model.Update(promptMsg) // duplicate delivery must be ignored
	model = updated.(BasicStateModel)

	promptCount := 0
	for _, it := range model.Conversation.Snapshot().Items {
		if string(it.ID) == "user:turn-auto-1" && it.Text == "auto-advanced instruction" {
			promptCount++
		}
	}
	if promptCount != 1 {
		t.Fatalf("prompt count for user:turn-auto-1 = %d, want 1", promptCount)
	}

	// Verify RemoteAgentClient dispatches wire queue_notice and queue_prompt.
	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()
	remote := NewRemoteAgentClient(clientSide)
	defer remote.Close()

	noticeCh := make(chan wire.QueueNoticeParams, 1)
	promptCh := make(chan wire.QueuePromptParams, 1)
	remote.SetQueueNoticeHandler(func(n wire.QueueNoticeParams) { noticeCh <- n })
	remote.SetQueuePromptHandler(func(p wire.QueuePromptParams) { promptCh <- p })

	_, _ = serverSide.Write([]byte(`{"method":"queue_notice","params":{"session_id":"s1","text":"hello notice"}}` + "\n"))
	_, _ = serverSide.Write([]byte(`{"method":"queue_prompt","params":{"session_id":"s1","turn_id":"t1","item_id":"user:t1","text":"hello prompt"}}` + "\n"))

	select {
	case got := <-noticeCh:
		if got.Text != "hello notice" {
			t.Fatalf("RemoteAgentClient notice = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queue_notice")
	}
	select {
	case got := <-promptCh:
		if got.ItemID != "user:t1" || got.Text != "hello prompt" {
			t.Fatalf("RemoteAgentClient prompt = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queue_prompt")
	}
}

// TestQueueReorderTargetSkipsDiscardedNeighbors verifies H3 (TUI): reorder
// targets compute the full-list index of the adjacent visible (non-discarded)
// neighbor so discarded items between live rows never absorb a move.
func TestQueueReorderTargetSkipsDiscardedNeighbors(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.QueueItems = []wire.QueueItemView{
		{ID: "q-0", Text: "first", State: wire.ItemStateTodo},
		{ID: "q-1", Text: "dropped-a", State: wire.ItemStateDiscarded},
		{ID: "q-2", Text: "second", State: wire.ItemStateTodo},
		{ID: "q-3", Text: "dropped-b", State: wire.ItemStateDiscarded},
		{ID: "q-4", Text: "third", State: wire.ItemStateTodo},
	}
	if got := model.queueReorderTarget("q-0", 1); got != 2 {
		t.Fatalf("q-0 +1 = %d, want 2", got)
	}
	if got := model.queueReorderTarget("q-2", -1); got != 0 {
		t.Fatalf("q-2 -1 = %d, want 0", got)
	}
	if got := model.queueReorderTarget("q-2", 1); got != 4 {
		t.Fatalf("q-2 +1 = %d, want 4", got)
	}
	if got := model.queueReorderTarget("q-4", -1); got != 2 {
		t.Fatalf("q-4 -1 = %d, want 2", got)
	}
	if got := model.queueReorderTarget("q-0", -1); got != 0 {
		t.Fatalf("q-0 -1 = %d, want 0 (clamped)", got)
	}
	if got := model.queueReorderTarget("q-4", 1); got != 4 {
		t.Fatalf("q-4 +1 = %d, want 4 (clamped)", got)
	}
}

// TestQueueOverlayAddIssuesQueueAddRPC verifies H4 (TUI): QueueOverlayAddMsg
// routes to wire.MethodQueueAdd.
func TestQueueOverlayAddIssuesQueueAddRPC(t *testing.T) {
	client := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	model := newQueueFlowTestModel(t, client)
	updated, cmd := model.Update(component.QueueOverlayAddMsg{Text: "add from overlay"})
	_ = updated
	if cmd == nil {
		t.Fatal("QueueOverlayAddMsg produced no command")
	}
	_ = cmd()
	if len(client.calls) != 1 || client.calls[0].Method != wire.MethodQueueAdd {
		t.Fatalf("calls = %+v, want queue_add", client.calls)
	}
	var p wire.QueueAddParams
	if err := json.Unmarshal(client.calls[0].Params, &p); err != nil || p.Text != "add from overlay" {
		t.Fatalf("queue_add params = %+v (err=%v)", p, err)
	}
}

// TestQueueOverlayH5Fixes verifies H5 (TUI): CancelRequested precedes queue
// status text, openModelSelector dismisses QueueOverlay and releases alt-screen,
// RPC errors surface in QueueOverlay.Status when open, and successful manual
// queue_send closes the overlay.
func TestQueueOverlayH5Fixes(t *testing.T) {
	// 1. CancelRequested wins over queueStatusText.
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.QueueItems = sampleQueueUpdate().Items
	model.Receiving = true
	model.CancelRequested = true
	model.updateTurnStatus(model.now())
	if model.StatusText != "Canceling" {
		t.Fatalf("StatusText when CancelRequested=true = %q, want Canceling", model.StatusText)
	}

	// 2. openModelSelector closes QueueOverlayVisible and exits alt screen.
	model.QueueOverlayVisible = true
	model.InAltScreenOverlay = true
	exitCmd := model.openModelSelector(&agent.SelectionRequest{
		Name:    agent.CommandModel,
		Title:   "Models",
		Options: []agent.SelectionOption{{ID: "m1", Label: "m1"}},
	})
	if model.QueueOverlayVisible {
		t.Fatal("openModelSelector must clear QueueOverlayVisible")
	}
	if model.InAltScreenOverlay || exitCmd == nil {
		t.Fatalf("openModelSelector must exit alt screen when QueueOverlay held it (alt=%t cmd=%v)", model.InAltScreenOverlay, exitCmd != nil)
	}

	// 3. Queue RPC errors surface in QueueOverlay.Status when open.
	model.QueueOverlay = component.NewQueueOverlayModel()
	model.QueueOverlayVisible = true
	for _, msg := range []tea.Msg{
		queueItemRemovedMsg{itemID: "q-1", err: errors.New("remove failed")},
		queueItemReorderedMsg{itemID: "q-1", err: errors.New("reorder failed")},
		queueItemEditedMsg{itemID: "q-1", err: errors.New("edit failed")},
		queueItemSentMsg{itemID: "q-1", err: errors.New("send failed")},
		queuePausedSetMsg{paused: false, err: errors.New("pause failed")},
		queueItemAddedMsg{err: errors.New("add failed")},
	} {
		model.QueueOverlay.Status = ""
		updated, _ := model.Update(msg)
		model = updated.(BasicStateModel)
		if !strings.Contains(model.QueueOverlay.Status, "failed") {
			t.Fatalf("error msg %T did not populate QueueOverlay.Status: %q", msg, model.QueueOverlay.Status)
		}
	}

	// 4. Successful queue_send closes QueueOverlay and releases alt-screen.
	model.QueueOverlayVisible = true
	model.InAltScreenOverlay = true
	updated, closeCmd := model.Update(queueItemSentMsg{itemID: "q-1", turnID: "t-1"})
	model = updated.(BasicStateModel)
	if model.QueueOverlayVisible || model.InAltScreenOverlay || closeCmd == nil {
		t.Fatalf("successful queue_send should close overlay and exit alt screen (visible=%t alt=%t cmd=%v)",
			model.QueueOverlayVisible, model.InAltScreenOverlay, closeCmd != nil)
	}
}

// unattachedQueueTestClient implements both queueCommandClient and SessionID()
// so tests can simulate deferred remote SSH startup before a session exists.
type unattachedQueueTestClient struct {
	*queueCallTestClient
	sessionID string
}

func (c *unattachedQueueTestClient) SessionID() string { return c.sessionID }

// TestQueueInitSkipsRefreshWhenUnattachedDeferredStartup verifies that Init()
// does not issue a doomed queue_list RPC when the TUI starts in deferred
// directory-selection mode (unattached hub client), and that switching into a
// session via completeDirBrowserSwitch resets stale queue state and refreshes.
func TestQueueInitSkipsRefreshWhenUnattachedDeferredStartup(t *testing.T) {
	base := &queueCallTestClient{testAgentClient: &testAgentClient{}}
	client := &unattachedQueueTestClient{queueCallTestClient: base}
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.Agent = client
	model.DirBrowser = component.NewDirBrowserModel("", true)
	model.DirBrowserVisible = true

	// Init must skip queue_list while unattached in required startup DirBrowser.
	executeBatchCmdsBounded(model.Init())
	if calls := base.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("unattached Init() issued unexpected queue RPCs: %+v", calls)
	}

	// /queue must not open while required startup DirBrowser is blocking.
	opened, _ := model.openQueueOverlay()
	if opened.QueueOverlayVisible {
		t.Fatal("openQueueOverlay must not open while required startup DirBrowser is active")
	}

	// Once a session attaches via completeDirBrowserSwitch, queue state resets
	// and queue_list runs cleanly.
	model.QueueItems = sampleQueueUpdate().Items
	model.QueuePaused = false
	client.sessionID = "sess-chdir"
	switched, cmd := model.completeDirBrowserSwitch(dirBrowserSwitchResultMsg{
		Directory: "/work/project",
		Attach:    wire.SessionsAttachResult{SessionID: "sess-chdir", Role: "controller"},
		Window:    wire.Window{},
	})
	if len(switched.QueueItems) != 0 || !switched.QueuePaused || switched.QueueOverlayVisible {
		t.Fatalf("completeDirBrowserSwitch did not reset queue state: items=%d paused=%t visible=%t",
			len(switched.QueueItems), switched.QueuePaused, switched.QueueOverlayVisible)
	}
	executeBatchCmdsBounded(cmd)
	sawList := false
	for _, call := range base.snapshotCalls() {
		if call.Method == wire.MethodQueueList {
			sawList = true
		}
	}
	if !sawList {
		t.Fatalf("completeDirBrowserSwitch did not call queue_list; calls = %+v", base.snapshotCalls())
	}
}

// TestQueueStatusSessionPauseOutranksQueueStatus verifies that opportunistic
// session pause (/pause) status outranks queue: N status in updateTurnStatus.
func TestQueueStatusSessionPauseOutranksQueueStatus(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.QueueItems = sampleQueueUpdate().Items
	model.Receiving = true
	model.PauseState = agent.PauseStatePausing
	model.updateTurnStatus(model.now())
	if !strings.Contains(model.StatusText, "Pausing") {
		t.Fatalf("StatusText while pausing = %q, want Pausing", model.StatusText)
	}
	model.PauseState = agent.PauseStatePaused
	model.updateTurnStatus(model.now())
	if !strings.Contains(model.StatusText, "Paused") {
		t.Fatalf("StatusText while paused = %q, want Paused", model.StatusText)
	}
}

func cmdContainsExitAltScreen(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	want := tea.ExitAltScreen()
	var visit func(c tea.Cmd) bool
	visit = func(c tea.Cmd) bool {
		if c == nil {
			return false
		}
		done := make(chan tea.Msg, 1)
		go func() { done <- c() }()
		var msg tea.Msg
		select {
		case msg = <-done:
		case <-time.After(50 * time.Millisecond):
			return false
		}
		if msg == want {
			return true
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				if visit(sub) {
					return true
				}
			}
		}
		return false
	}
	return visit(cmd)
}

// TestQueueAltScreenExitOnDirBrowserAndSessionAttach verifies that dismissing
// an open /queue overlay via openDirBrowser (both hub-connected and hub-error
// paths) or applyAttachedSession / completeDirBrowserSwitch releases the
// alt-screen hold and emits tea.ExitAltScreen.
func TestQueueAltScreenExitOnDirBrowserAndSessionAttach(t *testing.T) {
	// 1. openDirBrowser without a hub connection (error path) must still exit alt screen.
	noHub := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	noHub.QueueOverlayVisible = true
	noHub.InAltScreenOverlay = true
	afterErr, errCmd := noHub.openDirBrowser("/tmp", false, "")
	if afterErr.QueueOverlayVisible || afterErr.InAltScreenOverlay {
		t.Fatalf("openDirBrowser (no hub) leaked overlay/alt state: overlay=%t alt=%t",
			afterErr.QueueOverlayVisible, afterErr.InAltScreenOverlay)
	}
	if !cmdContainsExitAltScreen(errCmd) {
		t.Fatalf("openDirBrowser (no hub) did not return ExitAltScreen cmd")
	}

	// 2. openDirBrowser with a hub connection must release alt screen and batch ExitAltScreen.
	hubClient := newDirBrowserFlowTestClient()
	hubClient.sessionID = "sess-1"
	withHub := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	withHub.Agent = hubClient
	withHub.QueueOverlayVisible = true
	withHub.InAltScreenOverlay = true
	afterOpen, openCmd := withHub.openDirBrowser("/tmp", false, "")
	if afterOpen.QueueOverlayVisible || afterOpen.InAltScreenOverlay || !afterOpen.DirBrowserVisible {
		t.Fatalf("openDirBrowser (hub) unexpected state: overlay=%t alt=%t dirBrowser=%t",
			afterOpen.QueueOverlayVisible, afterOpen.InAltScreenOverlay, afterOpen.DirBrowserVisible)
	}
	if !cmdContainsExitAltScreen(openCmd) {
		t.Fatalf("openDirBrowser (hub) did not return ExitAltScreen cmd")
	}

	// 3. completeDirBrowserSwitch / applyAttachedSession must release alt screen and emit ExitAltScreen.
	attaching := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	attaching.Agent = hubClient
	attaching.QueueOverlayVisible = true
	attaching.InAltScreenOverlay = true
	afterSwitch, switchCmd := attaching.completeDirBrowserSwitch(dirBrowserSwitchResultMsg{
		Directory: "/work/next",
		Attach:    wire.SessionsAttachResult{SessionID: "sess-2", Role: "controller"},
		Window:    wire.Window{},
	})
	if afterSwitch.QueueOverlayVisible || afterSwitch.InAltScreenOverlay {
		t.Fatalf("completeDirBrowserSwitch leaked overlay/alt state: overlay=%t alt=%t",
			afterSwitch.QueueOverlayVisible, afterSwitch.InAltScreenOverlay)
	}
	if !cmdContainsExitAltScreen(switchCmd) {
		t.Fatalf("completeDirBrowserSwitch did not return ExitAltScreen cmd")
	}
}
