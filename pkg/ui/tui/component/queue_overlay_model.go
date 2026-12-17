package component

import (
	"fmt"
	"strings"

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
type QueueOverlayMoveMsg struct{ ID string }
type QueueOverlayReorderMsg struct {
	ID    string
	Delta int
}
type QueueOverlayDiscardMsg struct{ ID string }
type QueueOverlayPauseToggleMsg struct{}
type QueueOverlaySendMsg struct{ ID string }
type QueueOverlayEditSubmitMsg struct {
	ID   string
	Text string
}

// QueueOverlayMode selects the overlay's sub-view: list mode shows the items
// with their action hints; edit mode is an inline single-line editor for one
// item (the /queue editor the rewind mode's Edit action reuses).
type QueueOverlayMode int

const (
	QueueOverlayModeList QueueOverlayMode = iota
	QueueOverlayModeEdit
)

// QueueOverlayModel is the inline /queue overlay: an ordered item list with
// state chips, reorder arrows, discard, the pause toggle, and the manual send.
// It is a pure renderer plus key router — every mutation it emits travels to
// the hub as an RPC and comes back as the authoritative queue_update.
type QueueOverlayModel struct {
	Mode       QueueOverlayMode
	Items      []wire.QueueItemView
	Paused     bool
	Width      int
	Height     int
	Status     string
	Cursor     int
	EditTarget string
	editing    textinput.Model
}

func NewQueueOverlayModel() QueueOverlayModel {
	input := textinput.New()
	input.Prompt = "✎ "
	input.CharLimit = 4096
	input.Width = 60
	m := QueueOverlayModel{editing: input}
	m.SetSize(80, 24)
	return m
}

// SetItems installs the authoritative queue view (one notification's worth)
// and clamps the cursor to the live items.
func (m *QueueOverlayModel) SetItems(items []wire.QueueItemView, paused bool) {
	m.Items = append([]wire.QueueItemView(nil), items...)
	m.Paused = paused
	live := m.liveCount()
	if live == 0 {
		m.Cursor = 0
	} else if m.Cursor >= live {
		m.Cursor = live - 1
	} else if m.Cursor < 0 {
		m.Cursor = 0
	}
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
}

// openEdit installs the inline editor for one item — the /queue editor the
// rewind mode's Edit action reuses on a queued instruction.
func (m *QueueOverlayModel) openEdit(itemID string) {
	m.Mode = QueueOverlayModeEdit
	m.EditTarget = itemID
	for _, item := range m.Items {
		if item.ID == itemID {
			m.editing.SetValue(item.Text)
			break
		}
	}
	m.editing.CursorEnd()
}

// OpenEditorFor installs the inline editor for one item (the /queue editor
// the rewind mode's Edit action reuses on a queued instruction) and returns
// the focus command so the caller can batch it.
func (m *QueueOverlayModel) OpenEditorFor(itemID string) tea.Cmd {
	m.openEdit(itemID)
	return m.editing.Focus()
}

func (m *QueueOverlayModel) closeEdit() {
	m.Mode = QueueOverlayModeList
	m.EditTarget = ""
}

func (m *QueueOverlayModel) SetSize(width, height int) {
	if width > 0 {
		m.Width = min(max(56, width-8), 100)
	}
	if height > 0 {
		m.Height = min(max(10, height-6), 28)
	}
	m.editing.Width = max(20, m.Width-10)
}

func (m QueueOverlayModel) Update(msg tea.Msg) (QueueOverlayModel, tea.Cmd) {
	if m.Mode == QueueOverlayModeEdit {
		if key, ok := msg.(tea.KeyMsg); ok {
			switch key.String() {
			case "esc":
				m.closeEdit()
				return m, nil
			case "enter":
				// The editor accepts one collapsed line; multi-line text is
				// trimmed on submit (the hub normalises whitespace anyway).
				target := m.EditTarget
				text := strings.Join(strings.Fields(m.editing.Value()), " ")
				m.closeEdit()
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
	case "x", "d":
		if hasCursor && item.State != wire.ItemStateDone {
			return m, func() tea.Msg { return QueueOverlayDiscardMsg{ID: item.ID} }
		}
		return m, nil
	case "e":
		if hasCursor && queueItemEditable(item) {
			m.openEdit(item.ID)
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
	lines = append(lines, dimStyle.Render("↑/↓ move · ←/→ reorder · x discard · e edit · s send · p pause · Esc close"))
	lines = append(lines, dimStyle.Render(strings.Repeat("─", innerWidth)))

	if m.Mode == QueueOverlayModeEdit {
		lines = append(lines, dimStyle.Render("editing: "+summarizeQueuePrompt(m.itemText(m.EditTarget))))
		lines = append(lines, m.editing.View())
		for len(lines) < max(4, m.Height-4) {
			lines = append(lines, strings.Repeat(" ", innerWidth))
		}
	} else {
		row := 0
		number := 0
		for _, item := range m.Items {
			if item.State == wire.ItemStateDiscarded {
				continue
			}
			number++
			prefix := "  "
			if row == m.Cursor {
				prefix = "▸ "
			}
			chip := stateChip(item.State)
			text := fmt.Sprintf("%d. %s %s", number, chip, summarizeQueuePrompt(item.Text))
			lines = append(lines, queueRowRender(innerWidth, prefix, text, chip, row == m.Cursor))
			row++
		}
		if row == 0 {
			lines = append(lines, dimStyle.Render("queue is empty — type while the conversation is busy to queue instructions"))
		}
	}
	if m.Status != "" {
		lines = append(lines, dimStyle.Render(m.Status))
	}
	for len(lines) < m.Height {
		lines = append(lines, strings.Repeat(" ", innerWidth))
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
