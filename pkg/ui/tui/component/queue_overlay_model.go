package component

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/wire"
)

// Queue overlay messages (plan §9): the /queue UI's key handling emits these
// and the tui-side flow turns them into hub RPCs. Every applied mutation
// arrives back as a queue_update notification, so the overlay only needs to
// render the state it is given.
type QueueOverlayCloseMsg struct{}
type QueueOverlayReorderMsg struct {
	ID    string
	Delta int
}
type QueueOverlayDiscardMsg struct{ ID string }
type QueueOverlayPauseToggleMsg struct{}
type QueueOverlaySendMsg struct{ ID string }
type QueueOverlayAddMsg struct{ Text string }
type QueueOverlayEditSubmitMsg struct {
	ID   string
	Text string
}

// QueueOverlayMode selects the overlay's sub-view: list mode shows the items
// with their action hints; edit mode is an inline single-line editor for one
// item (the /queue editor the rewind mode's Edit action reuses); add mode
// lets the user enqueue a new instruction inline.
type QueueOverlayMode int

const (
	QueueOverlayModeList QueueOverlayMode = iota
	QueueOverlayModeEdit
	QueueOverlayModeAdd
)

// QueueOverlayModel is the inline /queue overlay: an ordered item list with
// state chips, reorder arrows, discard, inline add/edit, pause toggle, and
// manual send. It is a pure renderer plus key router — every mutation it emits
// travels to the hub as an RPC and comes back as the authoritative queue_update.
type QueueOverlayModel struct {
	Mode       QueueOverlayMode
	Items      []wire.QueueItemView
	Paused     bool
	Width      int
	Height     int
	Status     string
	Cursor     int
	Scroll     int
	EditTarget string
	Now        func() time.Time
	editing    textinput.Model
}

func NewQueueOverlayModel() QueueOverlayModel {
	input := textinput.New()
	input.Prompt = "✎ "
	input.CharLimit = 4096
	input.Width = 60
	m := QueueOverlayModel{editing: input, Now: time.Now}
	m.SetSize(80, 24)
	return m
}

func (m QueueOverlayModel) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// HasDoingItem reports whether any live item is currently in the doing state
// with a valid DoingSince timestamp (so the caller knows whether to run a 1 Hz
// elapsed-time tick while the overlay is open).
func (m QueueOverlayModel) HasDoingItem() bool {
	for _, item := range m.Items {
		if item.State == wire.ItemStateDoing && !item.DoingSince.IsZero() {
			return true
		}
	}
	return false
}

// SetItems installs the authoritative queue view (one notification's worth)
// and clamps the cursor and scroll offset to the live items.
func (m *QueueOverlayModel) SetItems(items []wire.QueueItemView, paused bool) {
	m.Items = append([]wire.QueueItemView(nil), items...)
	m.Paused = paused
	live := m.liveCount()
	if live == 0 {
		m.Cursor = 0
		m.Scroll = 0
		return
	}
	if m.Cursor >= live {
		m.Cursor = live - 1
	} else if m.Cursor < 0 {
		m.Cursor = 0
	}
	m.ensureCursorVisible()
}

// liveCount is the number of items the cursor may rest on: everything except
// discarded items (the terminal sink is history, not a queue position).
func (m QueueOverlayModel) liveCount() int {
	count := 0
	for _, item := range m.Items {
		if item.State != wire.ItemStateDiscarded {
			count++
		}
	}
	return count
}

// liveIndex translates a cursor position (over live items) into the item
// index in the full list.
func (m QueueOverlayModel) liveIndex(cursor int) int {
	seen := 0
	for i, item := range m.Items {
		if item.State == wire.ItemStateDiscarded {
			continue
		}
		if seen == cursor {
			return i
		}
		seen++
	}
	return -1
}

func (m QueueOverlayModel) CursorItem() (wire.QueueItemView, bool) {
	if m.Cursor < 0 || m.Cursor >= m.liveCount() {
		return wire.QueueItemView{}, false
	}
	return m.Items[m.liveIndex(m.Cursor)], true
}

func (m *QueueOverlayModel) move(delta int) {
	live := m.liveCount()
	if live == 0 {
		return
	}
	m.Cursor = (m.Cursor + delta + live) % live
	m.ensureCursorVisible()
}

func (m QueueOverlayModel) visibleRows() int {
	reserved := 3 // title, hint bar, divider
	if m.Status != "" {
		reserved++
	}
	return max(1, m.Height-reserved)
}

func (m *QueueOverlayModel) ensureCursorVisible() {
	live := m.liveCount()
	visible := m.visibleRows()
	if live == 0 {
		m.Scroll = 0
		return
	}
	if m.Cursor < m.Scroll {
		m.Scroll = m.Cursor
	}
	if m.Cursor >= m.Scroll+visible {
		m.Scroll = m.Cursor - visible + 1
	}
	maxScroll := max(0, live-visible)
	if m.Scroll > maxScroll {
		m.Scroll = maxScroll
	}
	if m.Scroll < 0 {
		m.Scroll = 0
	}
}

// openEdit installs the inline editor for one item — the /queue editor the
// rewind mode's Edit action reuses on a queued instruction.
func (m *QueueOverlayModel) openEdit(itemID string, fallbackText string) {
	m.Mode = QueueOverlayModeEdit
	m.EditTarget = itemID
	m.editing.Prompt = "✎ "
	initial := ""
	for _, item := range m.Items {
		if item.ID == itemID {
			initial = item.Text
			break
		}
	}
	if initial == "" {
		initial = fallbackText
	}
	m.editing.SetValue(initial)
	m.editing.CursorEnd()
}

// OpenEditorFor installs the inline editor for one item (the /queue editor
// the rewind mode's Edit action reuses on a queued instruction) and returns
// the focus command so the caller can batch it. An optional fallback text is
// used when the item is not yet hydrated in m.Items.
func (m *QueueOverlayModel) OpenEditorFor(itemID string, fallbackText ...string) tea.Cmd {
	fb := ""
	if len(fallbackText) > 0 {
		fb = fallbackText[0]
	}
	m.openEdit(itemID, fb)
	return m.editing.Focus()
}

func (m *QueueOverlayModel) openAdd() tea.Cmd {
	m.Mode = QueueOverlayModeAdd
	m.EditTarget = ""
	m.editing.Prompt = "+ "
	m.editing.SetValue("")
	m.editing.CursorEnd()
	return m.editing.Focus()
}

func (m *QueueOverlayModel) closeInputMode() {
	m.Mode = QueueOverlayModeList
	m.EditTarget = ""
	m.editing.Blur()
}

func (m *QueueOverlayModel) SetSize(width, height int) {
	if width > 0 {
		m.Width = min(max(56, width-8), 100)
	}
	if height > 0 {
		m.Height = min(max(10, height-6), 28)
	}
	m.editing.Width = max(20, m.Width-10)
	m.ensureCursorVisible()
}

func (m QueueOverlayModel) Update(msg tea.Msg) (QueueOverlayModel, tea.Cmd) {
	if m.Mode == QueueOverlayModeEdit || m.Mode == QueueOverlayModeAdd {
		if key, ok := msg.(tea.KeyMsg); ok {
			switch key.String() {
			case "esc":
				m.closeInputMode()
				return m, nil
			case "enter":
				text := strings.TrimSpace(m.editing.Value())
				if m.Mode == QueueOverlayModeAdd {
					m.closeInputMode()
					return m, func() tea.Msg { return QueueOverlayAddMsg{Text: text} }
				}
				target := m.EditTarget
				m.closeInputMode()
				return m, func() tea.Msg { return QueueOverlayEditSubmitMsg{ID: target, Text: text} }
			}
		}
		var cmd tea.Cmd
		m.editing, cmd = m.editing.Update(msg)
		return m, cmd
	}
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	item, hasCursor := m.CursorItem()
	switch key.String() {
	case "esc":
		return m, func() tea.Msg { return QueueOverlayCloseMsg{} }
	case "up", "k":
		m.move(-1)
		return m, nil
	case "down", "j":
		m.move(1)
		return m, nil
	case "left", "h":
		if hasCursor && queueItemEditable(item) {
			return m, func() tea.Msg { return QueueOverlayReorderMsg{ID: item.ID, Delta: -1} }
		}
		return m, nil
	case "right", "l":
		if hasCursor && queueItemEditable(item) {
			return m, func() tea.Msg { return QueueOverlayReorderMsg{ID: item.ID, Delta: 1} }
		}
		return m, nil
	case "a":
		return m, m.openAdd()
	case "x", "d":
		if hasCursor && item.State != wire.ItemStateDone {
			return m, func() tea.Msg { return QueueOverlayDiscardMsg{ID: item.ID} }
		}
		return m, nil
	case "e":
		if hasCursor && queueItemEditable(item) {
			m.openEdit(item.ID, "")
			return m, m.editing.Focus()
		}
		return m, nil
	case "s":
		if hasCursor && item.State == wire.ItemStateTodo {
			return m, func() tea.Msg { return QueueOverlaySendMsg{ID: item.ID} }
		}
		return m, nil
	case "p":
		return m, func() tea.Msg { return QueueOverlayPauseToggleMsg{} }
	}
	return m, nil
}

// queueItemEditable reports whether the item can be reordered, edited, or
// sent: done and discarded items are terminal from the user's perspective
// (rewind undoes done items; discard is a manual re-add).
func queueItemEditable(item wire.QueueItemView) bool {
	return item.State != wire.ItemStateDone && item.State != wire.ItemStateDiscarded
}

func (m QueueOverlayModel) View() string {
	innerWidth := max(40, m.Width-4)
	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#F5F5F5"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	pausedStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#F59E0B")).Bold(true)

	lines := make([]string, 0, m.Height)
	header := "Instruction Queue"
	if m.Paused {
		header += "  " + pausedStyle.Render("[PAUSED]")
	}
	lines = append(lines, titleStyle.Render(header))
	lines = append(lines, dimStyle.Render(ansi.Truncate("↑/↓ move · ←/→ reorder · a add · x discard · e edit · s send · p pause · Esc close", innerWidth, "…")))
	lines = append(lines, dimStyle.Render(strings.Repeat("─", innerWidth)))

	bodySlots := m.visibleRows()
	switch m.Mode {
	case QueueOverlayModeEdit:
		label := m.itemText(m.EditTarget)
		if label == "" {
			label = m.editing.Value()
		}
		lines = append(lines, dimStyle.Render(ansi.Truncate("editing: "+summarizeQueuePrompt(label), innerWidth, "…")))
		lines = append(lines, m.editing.View())
	case QueueOverlayModeAdd:
		lines = append(lines, dimStyle.Render("new instruction (Enter to queue · Esc to cancel):"))
		lines = append(lines, m.editing.View())
	default:
		liveItems := make([]wire.QueueItemView, 0, len(m.Items))
		for _, item := range m.Items {
			if item.State != wire.ItemStateDiscarded {
				liveItems = append(liveItems, item)
			}
		}
		if len(liveItems) == 0 {
			lines = append(lines, dimStyle.Render(ansi.Truncate("queue is empty — press a to add or type while busy", innerWidth, "…")))
		} else {
			start := min(max(0, m.Scroll), max(0, len(liveItems)-bodySlots))
			if m.Cursor < start {
				start = m.Cursor
			} else if m.Cursor >= start+bodySlots {
				start = m.Cursor - bodySlots + 1
			}
			end := min(len(liveItems), start+bodySlots)
			now := m.now()
			for row := start; row < end; row++ {
				item := liveItems[row]
				prefix := "  "
				if row == m.Cursor {
					prefix = "▸ "
				}
				chip := itemStateChip(item, now)
				authorTag := ""
				if item.AuthorName != "" && item.AuthorName != "local" {
					authorTag = " [" + item.AuthorName + "]"
				}
				text := fmt.Sprintf("%d. %s %s%s", row+1, chip, summarizeQueuePrompt(item.Text), authorTag)
				lines = append(lines, queueRowRender(innerWidth, prefix, text, chip, row == m.Cursor))
			}
		}
	}

	targetBeforeStatus := m.Height
	if m.Status != "" {
		targetBeforeStatus = max(len(lines), m.Height-1)
	}
	for len(lines) < targetBeforeStatus {
		lines = append(lines, strings.Repeat(" ", innerWidth))
	}
	if m.Status != "" {
		lines = append(lines, dimStyle.Render(ansi.Truncate(m.Status, innerWidth, "…")))
	}
	if len(lines) > m.Height {
		lines = lines[:m.Height]
	}

	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("#5EA1FF")).
		Padding(0, 1).
		Width(innerWidth + 2)
	return box.Render(strings.Join(lines, "\n"))
}

func queueRowRender(innerWidth int, prefix, text, chip string, selected bool) string {
	line := prefix + text
	pad := max(0, innerWidth-ansi.StringWidth(line))
	if pad == 0 {
		line = ansi.Truncate(line, innerWidth, "…")
		pad = 0
	} else {
		line = line + strings.Repeat(" ", pad)
	}
	if selected {
		return lipgloss.NewStyle().Background(lipgloss.Color("#2D4F67")).Foreground(lipgloss.Color("#FFFFFF")).Render(line)
	}
	return lipgloss.NewStyle().Render(line)
}

func (m QueueOverlayModel) itemText(id string) string {
	for _, item := range m.Items {
		if item.ID == id {
			return item.Text
		}
	}
	return ""
}

func itemStateChip(item wire.QueueItemView, now time.Time) string {
	if item.State == wire.ItemStateDoing && !item.DoingSince.IsZero() {
		return fmt.Sprintf("[doing %s]", formatDoingElapsed(item.DoingSince, now))
	}
	return stateChip(item.State)
}

func formatDoingElapsed(since, now time.Time) string {
	d := now.Sub(since)
	if d < 0 {
		d = 0
	}
	totalSeconds := int(d / time.Second)
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", hours, minutes, seconds)
	}
	if minutes > 0 {
		return fmt.Sprintf("%dm%02ds", minutes, seconds)
	}
	return fmt.Sprintf("%ds", seconds)
}

func stateChip(state wire.ItemState) string {
	switch state {
	case wire.ItemStateTodo:
		return "[todo]"
	case wire.ItemStateDoing:
		return "[doing]"
	case wire.ItemStatePendingUser:
		return "[pending_user]"
	case wire.ItemStateDone:
		return "[done]"
	default:
		return "  "
	}
}

func summarizeQueuePrompt(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return "(empty instruction)"
	}
	return collapsed
}
