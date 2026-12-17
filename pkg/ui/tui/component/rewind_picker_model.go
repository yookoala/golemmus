package component

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

const (
	RewindModeRewind      = "rewind"
	RewindModeFastForward = "fast-forward"
)

type RewindPickerEntry struct {
	ID     string
	Kind   string
	Prompt string
	TurnID string
	ItemID string
}

type RewindConfirmMsg struct {
	TargetID string
	Mode     string
}

type RewindPreviewRequestMsg struct {
	Entry RewindPickerEntry
}

type RewindCancelMsg struct{}

// RewindQueueEditMsg / RewindQueueSendMsg are plan §9's rewind-mode actions
// on a queued instruction: the queued row is never a rewind target, but
// left/right on it opens the /queue editor (Edit) or manually sends the item
// (Send, wire.MethodQueueSend). The tui-side flow turns them into the queue
// overlay's edit mode and a queue_send RPC.
type RewindQueueEditMsg struct{ Entry RewindPickerEntry }
type RewindQueueSendMsg struct{ Entry RewindPickerEntry }

type rewindRow struct {
	entry      RewindPickerEntry
	selectable bool
	queued     bool
	isCurrent  bool
	isHead     bool
	label      string
}

type RewindPickerModel struct {
	Mode       string
	Entries    []RewindPickerEntry
	Queued     []RewindPickerEntry
	Position   int
	HasForward bool
	Width      int
	Height     int
	rows       []rewindRow
	cursor     int
	scroll     int
}

func NewRewindPickerModel(mode string, entries []RewindPickerEntry, position int, hasForward bool) RewindPickerModel {
	m := RewindPickerModel{
		Mode:       mode,
		Entries:    append([]RewindPickerEntry(nil), entries...),
		Position:   position,
		HasForward: hasForward,
		Width:      72,
		Height:     18,
		cursor:     -1,
	}
	m.buildRows()
	return m
}

// SetQueued installs the non-selectable "queued" section (decision 012:
// queued instructions are never checkpoints). Rows are rebuilt because the
// queued rows render after the timeline rows and before the current marker.
func (m *RewindPickerModel) SetQueued(queued []RewindPickerEntry) {
	m.Queued = append([]RewindPickerEntry(nil), queued...)
	m.buildRows()
}

func (m *RewindPickerModel) buildRows() {
	m.rows = make([]rewindRow, 0, len(m.Entries)+1)
	promptNum := 0
	for i, e := range m.Entries {
		if e.Kind == session.CheckpointKindCompaction {
			m.rows = append(m.rows, rewindRow{
				entry:      e,
				selectable: false,
				label:      "── Conversation compacted ──",
			})
			continue
		}
		promptNum++
		selectable := false
		if m.Mode == RewindModeRewind {
			selectable = i < m.Position
		} else if m.Mode == RewindModeFastForward {
			selectable = i > m.Position
		}
		isCurrent := m.HasForward && i == m.Position
		m.rows = append(m.rows, rewindRow{
			entry:      e,
			selectable: selectable,
			isCurrent:  isCurrent,
			label:      fmt.Sprintf("%d. %s", promptNum, summarizeRewindPrompt(e.Prompt)),
		})
	}
	// The queued section (plan §7/§9): queued instructions render after the
	// timeline; they are never rewind targets (the queue exists outside the
	// timeline) but they ARE actionable in place: left/right on a queued row
	// opens the /queue editor (Edit) or manually sends the item (Send,
	// wire.MethodQueueSend). They are not rewind-row selectable, so the
	// up/down cursor search skips them, but the queued block is reachable by
	// moving up from the head/current marker (see move).
	if len(m.Queued) > 0 {
		m.rows = append(m.rows, rewindRow{
			selectable: false,
			label:      "── Queued (← edit · → send) ──",
		})
		for _, q := range m.Queued {
			m.rows = append(m.rows, rewindRow{
				entry:  q,
				queued: true,
				label:  "  ⧉ " + summarizeRewindPrompt(q.Prompt),
			})
		}
	}
	if m.HasForward {
		m.rows = append(m.rows, rewindRow{
			entry: RewindPickerEntry{
				ID:   session.RewindHeadTargetID,
				Kind: session.CheckpointKindPrompt,
			},
			selectable: m.Mode == RewindModeFastForward,
			isHead:     true,
			label:      "Latest (before rewind)",
		})
	} else if len(m.rows) > 0 {
		// Mark the bottom of the timeline as current when at Head.
		m.rows = append(m.rows, rewindRow{
			selectable: false,
			isCurrent:  true,
			label:      "● Latest (current)",
		})
	}

	m.cursor = -1
	if m.Mode == RewindModeRewind {
		for i := len(m.rows) - 1; i >= 0; i-- {
			if m.rows[i].selectable {
				m.cursor = i
				break
			}
		}
	} else {
		for i := 0; i < len(m.rows); i++ {
			if m.rows[i].selectable {
				m.cursor = i
				break
			}
		}
	}
	m.ensureCursorVisible()
}

func (m *RewindPickerModel) SetSize(width, height int) {
	if width > 0 {
		m.Width = min(max(44, width-6), 88)
	}
	if height > 0 {
		m.Height = min(max(10, height-4), 24)
	}
	m.ensureCursorVisible()
}

func (m RewindPickerModel) HasSelectable() bool {
	for _, r := range m.rows {
		if r.selectable {
			return true
		}
	}
	return false
}

func (m RewindPickerModel) HighlightedEntry() (RewindPickerEntry, bool) {
	if m.cursor < 0 || m.cursor >= len(m.rows) || !m.rows[m.cursor].selectable {
		return RewindPickerEntry{}, false
	}
	return m.rows[m.cursor].entry, true
}

func (m RewindPickerModel) Update(msg tea.Msg) (RewindPickerModel, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "esc":
		return m, func() tea.Msg { return RewindCancelMsg{} }
	case "up", "k":
		m.move(-1)
		return m, nil
	case "down", "j":
		m.move(1)
		return m, nil
	case "left", "h":
		return m.handleQueueAction("edit")
	case "right", "l":
		return m.handleQueueAction("send")
	case " ", "space", "v":
		if entry, ok := m.HighlightedEntry(); ok && entry.ID != session.RewindHeadTargetID {
			return m, func() tea.Msg { return RewindPreviewRequestMsg{Entry: entry} }
		}
		return m, nil
	case "enter":
		if entry, ok := m.HighlightedEntry(); ok {
			mode := m.Mode
			return m, func() tea.Msg { return RewindConfirmMsg{TargetID: entry.ID, Mode: mode} }
		}
		return m, nil
	}
	return m, nil
}

// move walks the cursor across the picker's rows. Queued rows are cursor
// -restable but never rewind targets: plan §9 makes them left/right
// navigable (Edit/Send), and the queued block sits between the timeline and
// the head marker, so down from the last timeline row must be able to reach
// them. Confirm (enter) and preview (space/v) still skip them — HighlightedEntry
// refuses an unselectable row, so a queued row can never rewind.
func (m *RewindPickerModel) move(delta int) {
	if m.cursor < 0 || len(m.rows) == 0 {
		return
	}
	for next := m.cursor + delta; next >= 0 && next < len(m.rows); next += delta {
		if m.rows[next].selectable || m.rows[next].queued {
			m.cursor = next
			m.ensureCursorVisible()
			return
		}
	}
}

// handleQueueAction implements plan §9's rewind-mode actions on a queued
// instruction: left opens the /queue editor (Edit), right manually sends the
// item (Send). Queued rows are actionable only when the cursor rests on one;
// the up/down cursor skips them by design, so a queued row is reached by
// moving up from the timeline (see move).
func (m RewindPickerModel) handleQueueAction(action string) (RewindPickerModel, tea.Cmd) {
	if m.cursor < 0 || m.cursor >= len(m.rows) || !m.rows[m.cursor].queued {
		return m, nil
	}
	entry := m.rows[m.cursor].entry
	switch action {
	case "edit":
		return m, func() tea.Msg { return RewindQueueEditMsg{Entry: entry} }
	case "send":
		return m, func() tea.Msg { return RewindQueueSendMsg{Entry: entry} }
	}
	return m, nil
}

func (m RewindPickerModel) visibleRows() int {
	return max(3, m.Height-5)
}

func (m *RewindPickerModel) ensureCursorVisible() {
	visible := m.visibleRows()
	if m.cursor < 0 {
		m.scroll = 0
		return
	}
	if m.cursor < m.scroll {
		m.scroll = m.cursor
	}
	if m.cursor >= m.scroll+visible {
		m.scroll = m.cursor - visible + 1
	}
	maxScroll := max(0, len(m.rows)-visible)
	if m.scroll > maxScroll {
		m.scroll = maxScroll
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
}

func (m RewindPickerModel) View() string {
	innerWidth := max(30, m.Width-4)
	title := "Rewind Session"
	if m.Mode == RewindModeFastForward {
		title = "Fast-Forward Session"
	}
	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#F5F5F5"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	currentStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#F59E0B")).Bold(true)
	selectedStyle := lipgloss.NewStyle().Background(lipgloss.Color("#2D4F67")).Foreground(lipgloss.Color("#FFFFFF")).Bold(true)
	dividerStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("241"))

	lines := []string{
		titleStyle.Render(title),
		dimStyle.Render("Chronological prompts · rollback conversation before selected prompt"),
	}
	if len(m.Queued) > 0 {
		lines = append(lines, dimStyle.Render("Queued instructions: ← opens the editor · → sends the item — they are never rewind targets"))
	}

	visible := m.visibleRows()
	start := min(m.scroll, max(0, len(m.rows)-visible))
	end := min(len(m.rows), start+visible)
	for i := start; i < end; i++ {
		r := m.rows[i]
		prefix := "  "
		if i == m.cursor {
			prefix = "▸ "
		}
		suffix := ""
		if r.isCurrent && !strings.Contains(r.label, "current") {
			suffix = "  ← current"
		}
		maxLabel := max(8, innerWidth-ansi.StringWidth(prefix)-ansi.StringWidth(suffix))
		text := prefix + ansi.Truncate(r.label, maxLabel, "…") + suffix
		pad := max(0, innerWidth-ansi.StringWidth(text))
		padded := text + strings.Repeat(" ", pad)

		switch {
		case i == m.cursor:
			lines = append(lines, selectedStyle.Render(padded))
		case r.entry.Kind == wire.RewindEntryKindQueued:
			// Queued rows keep the divider treatment: non-selectable and
			// visually distinct from timeline prompts.
			lines = append(lines, dividerStyle.Render(padded))
		case r.entry.Kind == session.CheckpointKindCompaction:
			lines = append(lines, dividerStyle.Render(padded))
		case r.isCurrent:
			lines = append(lines, currentStyle.Render(padded))
		case !r.selectable:
			lines = append(lines, dimStyle.Render(padded))
		default:
			lines = append(lines, padded)
		}
	}
	for len(lines) < visible+2 {
		lines = append(lines, strings.Repeat(" ", innerWidth))
	}

	footer := "Enter confirm · Space/v preview · ↑/↓ move · ← edit queued · → send queued · Esc cancel"
	lines = append(lines, dimStyle.Render(ansi.Truncate(footer, innerWidth, "…")))

	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("#5EA1FF")).
		Padding(0, 1).
		Width(innerWidth + 2)
	return box.Render(strings.Join(lines, "\n"))
}

func summarizeRewindPrompt(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return "(empty prompt)"
	}
	return collapsed
}
