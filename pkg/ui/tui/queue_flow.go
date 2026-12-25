package tui

// Queue-side TUI plumbing (plan 2026-12-16.001 §9): the message types and RPC
// surface the /queue UI, the queue strip, the busy-state status line, the
// queue_send manual send, and the queue_update/queue_notice/queue_prompt
// notifications consume.

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// hubQueueUpdateMsg delivers one hub queue_update notification into the model
// (the client's notification handler sends it, like hubSessionStatusMsg). An
// optional error marks a failed queue_list refresh rather than a
// notification.
type hubQueueUpdateMsg struct {
	update wire.QueueUpdateParams
	err    error
}

// hubQueueNoticeMsg delivers one hub queue_notice notification into the model
// so live subscribed clients render ready/paused, cap-exhausted, branch-out
// failure, and busy-offer notices immediately without waiting for reconnect.
type hubQueueNoticeMsg wire.QueueNoticeParams

// hubQueuePromptMsg delivers one hub queue_prompt notification (auto-advance or
// manual queue_send) into the model so live subscribed clients render the user
// message idempotently before assistant tokens arrive.
type hubQueuePromptMsg wire.QueuePromptParams

// queueOverlayTickMsg refreshes elapsed doing durations while the /queue
// overlay is open with an active doing item.
type queueOverlayTickMsg time.Time

// queueCommandClient is the optional hub RPC surface the /queue UI drives:
// queue_list (open/refresh), queue_add, queue_edit, queue_remove,
// queue_reorder, queue_set_paused (the shared pause mechanism of the /queue
// toggle and /queue_pause /queue_unpause), and queue_send (the manual send of
// one queued item, plan §6). *RemoteAgentClient satisfies it through its
// generic Call; simulation clients do not, so the UI surfaces "requires a hub
// connection" instead of failing silently.
type queueCommandClient interface {
	Call(method string, params any, result any) error
}

// queuePausedSetMsg is one pause toggle outcome; the hub broadcasts the
// resulting queue_update, this only carries errors so the UI can show them.
type queuePausedSetMsg struct {
	paused bool
	err    error
}

// queueItemSentMsg is one queue_send outcome (the manual send's acceptance
// and the turn the item is sent with).
type queueItemSentMsg struct {
	itemID string
	turnID string
	err    error
}

// queueItemAddedMsg is one queue_add outcome from the /queue overlay's inline
// add mode.
type queueItemAddedMsg struct {
	err error
}

// queueItemEditedMsg is one queue_edit outcome; the queue_update
// notification carries the new state, this only carries the error.
type queueItemEditedMsg struct {
	itemID string
	err    error
}

// queueItemRemovedMsg is one queue_remove (discard) outcome.
type queueItemRemovedMsg struct {
	itemID string
	err    error
}

// queueItemReorderedMsg is one queue_reorder outcome.
type queueItemReorderedMsg struct {
	itemID string
	err    error
}

func (m *BasicStateModel) queueClient() queueCommandClient {
	if client, ok := m.Agent.(queueCommandClient); ok {
		return client
	}
	return nil
}

func (m *BasicStateModel) queueUnavailableErr() error {
	return errors.New("/queue requires a hub connection")
}

func (m *BasicStateModel) reportQueueError(err error) {
	if err == nil {
		return
	}
	m.OutputBox.AppendError(err)
	if m.QueueOverlayVisible {
		m.QueueOverlay.Status = "error: " + err.Error()
	}
}

func queueOverlayTickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(now time.Time) tea.Msg { return queueOverlayTickMsg(now) })
}

func (m *BasicStateModel) ensureQueueOverlayTick() tea.Cmd {
	if m.QueueOverlayVisible && m.QueueOverlay.HasDoingItem() {
		return queueOverlayTickCmd()
	}
	return nil
}

// applyQueueUpdate applies one queue_update notification to the global state
// (the strip and the busy-state status line render from it) and refreshes any
// open /queue overlay in place — the notification is the authoritative view
// after every mutation, so no re-list is needed.
func (m *BasicStateModel) applyQueueUpdate(update wire.QueueUpdateParams) (BasicStateModel, tea.Cmd) {
	g := &m.GlobalState
	hadDoing := m.QueueOverlayVisible && m.QueueOverlay.HasDoingItem()
	g.QueuePaused = update.Paused
	g.QueueItems = append([]wire.QueueItemView(nil), update.Items...)
	m.resize(m.ViewWidth, m.ViewHeight)
	var cmd tea.Cmd
	if m.QueueOverlayVisible {
		m.QueueOverlay.SetItems(g.QueueItems, g.QueuePaused)
		if !hadDoing && m.QueueOverlay.HasDoingItem() {
			cmd = queueOverlayTickCmd()
		}
	}
	// A paused queue that just received a ready todo, or one that was
	// unpaused, must refresh the busy-state status text immediately.
	m.updateTurnStatus(m.now())
	return *m, cmd
}

// applyQueueNotice renders one hub-originated queue control notice into the
// live transcript immediately.
func (m *BasicStateModel) applyQueueNotice(msg hubQueueNoticeMsg) (BasicStateModel, tea.Cmd) {
	if msg.SessionID != "" && m.SessionID != "" && msg.SessionID != m.SessionID {
		return *m, nil
	}
	if strings.TrimSpace(msg.Text) == "" {
		return *m, nil
	}
	m.ensureConversation()
	m.Conversation.AppendNoticeWithTarget(msg.Text, transcript.StateSucceeded, "")
	m.bindActiveConversation(false)
	return *m, m.flushFinalizedScrollbackCmd()
}

// applyQueuePrompt renders one hub-originated user prompt (auto-advance or
// manual queue_send) into the live transcript idempotently (keyed by ItemID =
// "user:"+TurnID) so live clients show the prompt before assistant tokens
// stream in without duplicating local submissions.
func (m *BasicStateModel) applyQueuePrompt(msg hubQueuePromptMsg) (BasicStateModel, tea.Cmd) {
	if msg.SessionID != "" && m.SessionID != "" && msg.SessionID != m.SessionID {
		return *m, nil
	}
	if strings.TrimSpace(msg.Text) == "" {
		return *m, nil
	}
	m.ensureConversation()
	itemID := msg.ItemID
	if itemID == "" && msg.TurnID != "" {
		itemID = "user:" + msg.TurnID
	}
	if itemID != "" {
		for _, existing := range m.Conversation.Snapshot().Items {
			if string(existing.ID) == itemID {
				return *m, nil
			}
		}
	}
	modelID := msg.ModelID
	if modelID == "" {
		modelID = m.ModelID
	}
	providerName := msg.ProviderName
	if providerName == "" {
		providerName = m.ProviderName
	}
	if err := m.Conversation.AppendUserMessageForTurnWithAuthor(itemID, msg.TurnID, msg.Text, modelID, providerName, msg.AuthorID, msg.AuthorName); err != nil {
		m.Conversation.AppendError(err)
	}
	if !m.Receiving {
		m.Receiving = true
		m.ActiveTurnID = msg.TurnID
		m.LastActivity = m.now()
	}
	m.bindActiveConversation(false)
	m.updateTurnStatus(m.now())
	cmds := make([]tea.Cmd, 0, 3)
	if flush := m.flushFinalizedScrollbackCmd(); flush != nil {
		cmds = append(cmds, flush)
	}
	if tick := m.ensureActivityTick(); tick != nil {
		cmds = append(cmds, tick)
	}
	if spin := m.ensureSpinnerTick(); spin != nil {
		cmds = append(cmds, spin)
	}
	return *m, tea.Batch(cmds...)
}

// queueReorderTarget translates a reorder delta into the destination index
// the queue_reorder RPC takes. The hub's reorder indexes the full item list
// (discarded items included), so this finds the full-list index of the
// adjacent visible (non-discarded) neighbor so interleaved discarded items
// never swallow a reorder key press.
func (m *BasicStateModel) queueReorderTarget(itemID string, delta int) int {
	items := m.GlobalState.QueueItems
	liveIndices := make([]int, 0, len(items))
	livePos := -1
	for i, item := range items {
		if item.State == wire.ItemStateDiscarded {
			continue
		}
		if item.ID == itemID {
			livePos = len(liveIndices)
		}
		liveIndices = append(liveIndices, i)
	}
	if livePos < 0 || len(liveIndices) == 0 {
		return 0
	}
	targetLive := min(max(0, livePos+delta), len(liveIndices)-1)
	return liveIndices[targetLive]
}

// openQueueOverlay opens the /queue overlay: state chips, reorder arrows,
// inline add/edit, discard, pause toggle, and send controls.
func (m *BasicStateModel) openQueueOverlay() (BasicStateModel, tea.Cmd) {
	if m.DirBrowserVisible && m.DirBrowser.Required && strings.TrimSpace(m.SessionDirectory) == "" {
		return *m, nil
	}
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.BackgroundDrawerOpen = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.SessionBrowserVisible = false
	m.DirBrowserVisible = false
	m.RenamePromptVisible = false
	m.QueueOverlay = component.NewQueueOverlayModel()
	m.QueueOverlay.SetItems(m.GlobalState.QueueItems, m.GlobalState.QueuePaused)
	m.QueueOverlay.SetSize(m.ViewWidth, m.ViewHeight)
	m.QueueOverlayVisible = true
	m.Focus = FocusQueueOverlay
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, tea.Batch(m.enterAltScreenOverlayCmd(), m.refreshQueue(), m.ensureQueueOverlayTick())
}

// closeQueueOverlay dismisses the /queue overlay and, when the overlay was
// the alt-screen holder (e.g. opened by the rewind mode's Edit action),
// exits the alternate screen buffer exactly the way closeRewindPicker and
// closeExecutorsPopup do — otherwise the terminal stays stuck on it.
func (m *BasicStateModel) closeQueueOverlay() (BasicStateModel, tea.Cmd) {
	m.QueueOverlayVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, tea.Batch(m.exitAltScreenOverlayCmd(), m.InputBox.Focus())
}

func (m *BasicStateModel) refreshQueue() tea.Cmd {
	client := m.queueClient()
	if client == nil {
		return nil
	}
	if m.DirBrowserVisible && m.DirBrowser.Required && strings.TrimSpace(m.SessionDirectory) == "" {
		return nil
	}
	if idProvider, ok := m.Agent.(interface{ SessionID() string }); ok &&
		strings.TrimSpace(m.SessionID) == "" && strings.TrimSpace(idProvider.SessionID()) == "" {
		return nil
	}
	return func() tea.Msg {
		var update wire.QueueUpdateResult
		if err := client.Call(wire.MethodQueueList, nil, &update); err != nil {
			return hubQueueUpdateMsg{err: err}
		}
		return hubQueueUpdateMsg{update: wire.QueueUpdateParams{Paused: update.Paused, Items: update.Items}}
	}
}

// toggleQueuePause is the single mechanism /queue's pause toggle and
// /queue_pause /queue_unpause share (decision 012 "Commands"), so they cannot
// drift. Explicit commands always send the RPC so the hub remains authoritative
// even before initial hydration completes.
func (m *BasicStateModel) toggleQueuePause(paused bool) (BasicStateModel, tea.Cmd) {
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return *m, nil
	}
	return *m, func() tea.Msg {
		var update wire.QueueUpdateResult
		err := client.Call(wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: paused}, &update)
		return queuePausedSetMsg{paused: paused, err: err}
	}
}

func (m *BasicStateModel) handleQueuePausedSet(msg queuePausedSetMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.reportQueueError(msg.err)
		return *m, nil
	}
	if m.QueueOverlayVisible {
		m.QueueOverlay.Status = queueOverlayPausedStatusText(msg.paused)
	}
	return *m, nil
}

func queueOverlayPausedStatusText(paused bool) string {
	if paused {
		return "queue paused — auto-advance will not claim items"
	}
	return "queue resumed — auto-advance claims the earliest todo"
}

// addQueueItem enqueues a new instruction from the /queue overlay's inline add
// mode.
func (m *BasicStateModel) addQueueItem(text string) (BasicStateModel, tea.Cmd) {
	if strings.TrimSpace(text) == "" {
		m.reportQueueError(errors.New("queue add: instruction text cannot be empty"))
		return *m, nil
	}
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return *m, nil
	}
	return *m, func() tea.Msg {
		var update wire.QueueUpdateResult
		err := client.Call(wire.MethodQueueAdd, wire.QueueAddParams{Text: text}, &update)
		return queueItemAddedMsg{err: err}
	}
}

func (m *BasicStateModel) handleQueueItemAdded(msg queueItemAddedMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.reportQueueError(msg.err)
		return *m, nil
	}
	if m.QueueOverlayVisible {
		m.QueueOverlay.Status = "instruction queued"
	}
	return *m, nil
}

// discardQueueItem discards one item (terminal sink, written only through
// /queue): the hub broadcasts the resulting queue_update.
func (m *BasicStateModel) discardQueueItem(itemID string) (BasicStateModel, tea.Cmd) {
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return *m, nil
	}
	return *m, func() tea.Msg {
		var update wire.QueueUpdateResult
		err := client.Call(wire.MethodQueueRemove, wire.QueueRemoveParams{ID: itemID}, &update)
		return queueItemRemovedMsg{itemID: itemID, err: err}
	}
}

func (m *BasicStateModel) handleQueueItemRemoved(msg queueItemRemovedMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.reportQueueError(msg.err)
		return *m, nil
	}
	return *m, nil
}

// reorderQueueItem moves one item within the queue (reorder arrows).
func (m *BasicStateModel) reorderQueueItem(itemID string, to int) (BasicStateModel, tea.Cmd) {
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return *m, nil
	}
	return *m, func() tea.Msg {
		var update wire.QueueUpdateResult
		err := client.Call(wire.MethodQueueReorder, wire.QueueReorderParams{ID: itemID, To: to}, &update)
		return queueItemReorderedMsg{itemID: itemID, err: err}
	}
}

func (m *BasicStateModel) handleQueueItemReordered(msg queueItemReorderedMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.reportQueueError(msg.err)
		return *m, nil
	}
	return *m, nil
}

// editQueueItem rewrites one item's text — the /queue editor and the rewind
// mode's Edit button both land here. The queue_update notification carries
// the new state.
func (m *BasicStateModel) editQueueItem(itemID, text string) (BasicStateModel, tea.Cmd) {
	if strings.TrimSpace(text) == "" {
		m.reportQueueError(errors.New("queue edit: instruction text cannot be empty"))
		return *m, nil
	}
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return *m, nil
	}
	return *m, func() tea.Msg {
		var update wire.QueueUpdateResult
		err := client.Call(wire.MethodQueueEdit, wire.QueueEditParams{ID: itemID, Text: text}, &update)
		return queueItemEditedMsg{itemID: itemID, err: err}
	}
}

func (m *BasicStateModel) handleQueueItemEdited(msg queueItemEditedMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.reportQueueError(msg.err)
		return *m, nil
	}
	return *m, nil
}

// sendQueueItem performs the manual send of one queued item (plan §6): the
// hub claims the item (MarkSending binds SentMessageID/SentTurnID so rewind
// can demote it) and submits its text as a normal user prompt, which arrives
// back as a queue_prompt notification followed by turn events.
func (m *BasicStateModel) sendQueueItem(itemID string) (BasicStateModel, tea.Cmd) {
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return *m, nil
	}
	return *m, func() tea.Msg {
		var result wire.QueueSendResult
		err := client.Call(wire.MethodQueueSend, wire.QueueSendParams{ID: itemID}, &result)
		return queueItemSentMsg{itemID: result.ItemID, turnID: result.TurnID, err: err}
	}
}

func (m *BasicStateModel) handleQueueItemSent(msg queueItemSentMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.reportQueueError(msg.err)
		return *m, nil
	}
	if m.QueueOverlayVisible {
		return m.closeQueueOverlay()
	}
	return *m, nil
}

// queueStripHeight is the one-row queue strip under the input box: live queue
// items summarized, or nothing at all when the queue is empty (the strip is
// pure information — the /queue overlay owns interactions).
func (m BasicStateModel) queueStripHeight() int {
	if queueStripText(m.GlobalState.QueueItems) == "" {
		return 0
	}
	return 1
}

func (m BasicStateModel) queueStripView(width int) string {
	text := queueStripText(m.GlobalState.QueueItems)
	if text == "" {
		return ""
	}
	style := lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	if m.GlobalState.QueuePaused {
		text += " (paused)"
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#F59E0B"))
	}
	return style.Render(ansi.Truncate("▸ "+text, max(1, width), "…"))
}

// queueStripText summarizes the live queue into the one-line strip:
// "3 queued: 2 todo · 1 doing" plus "(paused)" when the scheduler flag is set.
// Discarded and done items never count — they are history.
func queueStripText(items []wire.QueueItemView) string {
	var todo, doing, pending int
	for _, item := range items {
		switch item.State {
		case wire.ItemStateTodo:
			todo++
		case wire.ItemStateDoing:
			doing++
		case wire.ItemStatePendingUser:
			pending++
		}
	}
	total := todo + doing + pending
	if total == 0 {
		return ""
	}
	parts := make([]string, 0, 3)
	if doing > 0 {
		parts = append(parts, fmt.Sprintf("%d doing", doing))
	}
	if todo > 0 {
		parts = append(parts, fmt.Sprintf("%d todo", todo))
	}
	if pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending_user", pending))
	}
	return fmt.Sprintf("%d queued: %s", total, strings.Join(parts, " · "))
}

// handleRewindQueueEdit implements plan §9's rewind-mode Edit action: the
// /queue overlay opens with the queued item's editor pre-installed, the
// rewind picker steps aside, and the edit lands through the shared
// queue_edit path (editQueueItem). This is the same editor the /queue overlay
// itself uses — the two entry points cannot drift. The overlay becomes the
// alt-screen holder: enterAltScreenOverlayCmd is a no-op here because the
// picker already holds it, keeping InAltScreenOverlay set across the swap so
// closing the overlay exits exactly once (closeQueueOverlay).
func (m *BasicStateModel) handleRewindQueueEdit(msg component.RewindQueueEditMsg) (BasicStateModel, tea.Cmd) {
	m.RewindPickerVisible = false
	m.QueueOverlay = component.NewQueueOverlayModel()
	m.QueueOverlay.SetItems(m.GlobalState.QueueItems, m.GlobalState.QueuePaused)
	m.QueueOverlay.SetSize(m.ViewWidth, m.ViewHeight)
	m.QueueOverlayVisible = true
	focusCmd := m.QueueOverlay.OpenEditorFor(msg.Entry.ID, msg.Entry.Prompt)
	m.Focus = FocusQueueOverlay
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, tea.Batch(m.enterAltScreenOverlayCmd(), focusCmd, m.refreshQueue(), m.ensureQueueOverlayTick())
}

// handleRewindQueueSend implements plan §9's rewind-mode Send action: the
// queued item is manually sent through wire.MethodQueueSend (the hub claims
// it with MarkSending so rewind can demote it, then submits its text as a
// normal prompt — the resulting turn arrives back as an event).
func (m *BasicStateModel) handleRewindQueueSend(msg component.RewindQueueSendMsg) (BasicStateModel, tea.Cmd) {
	m.RewindPickerVisible = false
	sendCmd := m.sendQueueItemNow(msg.Entry.ID)
	exitCmd := m.exitAltScreenOverlayCmd()
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	cmds := make([]tea.Cmd, 0, 2)
	if exitCmd != nil {
		cmds = append(cmds, exitCmd)
	}
	if sendCmd != nil {
		cmds = append(cmds, sendCmd)
	}
	return *m, tea.Batch(cmds...)
}

// sendQueueItemNow fires one queue_send RPC immediately (used by the
// rewind-mode Send action, where the picker has already closed).
func (m *BasicStateModel) sendQueueItemNow(itemID string) tea.Cmd {
	client := m.queueClient()
	if client == nil {
		m.reportQueueError(m.queueUnavailableErr())
		return nil
	}
	return func() tea.Msg {
		var result wire.QueueSendResult
		err := client.Call(wire.MethodQueueSend, wire.QueueSendParams{ID: itemID}, &result)
		return queueItemSentMsg{itemID: result.ItemID, turnID: result.TurnID, err: err}
	}
}
