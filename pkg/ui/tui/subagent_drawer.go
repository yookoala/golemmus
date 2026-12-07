package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

const maxBackgroundDrawerRows = 6

type subagentControlResultMsg struct {
	subagentID   string
	action       string // "terminate" or "background"
	backgrounded bool
	err          error
}

type backgroundDrawerTab int

const (
	bgDrawerTabSubagents backgroundDrawerTab = iota
	bgDrawerTabBash
)

type backgroundDrawerItemKind int

const (
	bgDrawerSubagent backgroundDrawerItemKind = iota
	bgDrawerBash
)

type backgroundDrawerItem struct {
	Kind       backgroundDrawerItemKind
	SubagentID string
	JobID      string
	CallID     string
	Label      string
	Detail     string
	Status     string
	Running    bool
	Background bool
	Finished   bool
}

func isSubagentActive(status agent.SubagentStatus) bool {
	return status == agent.SubagentStatusRunning || status == agent.SubagentStatusWaitingForSubagent
}

func isSubagentFinished(status agent.SubagentStatus) bool {
	return status == agent.SubagentStatusSucceeded || status == agent.SubagentStatusFailed || status == agent.SubagentStatusCanceled || status == agent.SubagentStatus("incomplete")
}

func (m BasicStateModel) runningSubagentCount() int {
	count := 0
	for _, tab := range m.VisibleSubagents() {
		if tab != nil && isSubagentActive(tab.Status) {
			count++
		}
	}
	return count
}

func (m BasicStateModel) endedSubagentCount() int {
	count := 0
	for _, tab := range m.VisibleSubagents() {
		if tab != nil && isSubagentFinished(tab.Status) {
			count++
		}
	}
	return count
}

func (m BasicStateModel) endedBackgroundBashCount() int {
	count := 0
	for _, job := range m.visibleBackgroundBashJobs() {
		if job != nil && job.State != "running" {
			count++
		}
	}
	return count
}

func (m BasicStateModel) hasAnyBackgroundEntries() bool {
	return len(m.VisibleSubagents()) > 0 || len(m.visibleBackgroundBashJobs()) > 0
}

func (m BasicStateModel) defaultBackgroundDrawerTab() backgroundDrawerTab {
	if m.runningSubagentCount() > 0 {
		return bgDrawerTabSubagents
	}
	if m.runningBackgroundBashCount() > 0 {
		return bgDrawerTabBash
	}
	if len(m.VisibleSubagents()) > 0 {
		return bgDrawerTabSubagents
	}
	return bgDrawerTabBash
}

func (m *BasicStateModel) openBackgroundDrawer() {
	m.BackgroundDrawerOpen = true
	m.BackgroundDrawerTab = m.defaultBackgroundDrawerTab()
	m.BackgroundDrawerIndex = 0
	m.BackgroundDrawerShowEnded = false
	m.Focus = FocusBackgroundDrawer
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
}

func (m *BasicStateModel) subagentStopConfirmActive(subagentID string, now time.Time) bool {
	return subagentID != "" && m.SubagentStopConfirmID == subagentID && !m.SubagentStopConfirmUntil.IsZero() && now.Before(m.SubagentStopConfirmUntil)
}

func (g *GlobalState) cycleSubagentOnly(delta int) bool {
	visible := g.VisibleSubagents()
	if len(visible) <= 1 || delta == 0 {
		return false
	}
	current := -1
	for index, tab := range visible {
		if tab != nil && tab.ID == g.ActiveTabID {
			current = index
			break
		}
	}
	if current < 0 {
		return g.SelectTab(visible[0].ID)
	}
	next := (current + delta%len(visible) + len(visible)) % len(visible)
	return g.SelectTab(visible[next].ID)
}

func (g *GlobalState) terminateSubagentCmd(subagentID, reason string) tea.Cmd {
	client, ok := g.hubClient()
	if !ok {
		return func() tea.Msg {
			return subagentControlResultMsg{subagentID: subagentID, action: "terminate", err: fmt.Errorf("hub client unavailable")}
		}
	}
	return func() tea.Msg {
		err := client.TerminateSubagent(subagentID, reason)
		return subagentControlResultMsg{subagentID: subagentID, action: "terminate", err: err}
	}
}

func (g *GlobalState) backgroundSubagentCmd(subagentID string) tea.Cmd {
	client, ok := g.hubClient()
	if !ok {
		return func() tea.Msg {
			return subagentControlResultMsg{subagentID: subagentID, action: "background", err: fmt.Errorf("hub client unavailable")}
		}
	}
	return func() tea.Msg {
		backgrounded, err := client.BackgroundSubagent(subagentID)
		return subagentControlResultMsg{subagentID: subagentID, action: "background", backgrounded: backgrounded, err: err}
	}
}

func (m BasicStateModel) backgroundDrawerItemsForTab(tab backgroundDrawerTab, showEnded bool) []backgroundDrawerItem {
	switch tab {
	case bgDrawerTabBash:
		bashJobs := m.visibleBackgroundBashJobs()
		active := make([]backgroundDrawerItem, 0, len(bashJobs))
		ended := make([]backgroundDrawerItem, 0, len(bashJobs))
		for _, job := range bashJobs {
			if job == nil {
				continue
			}
			label := strings.TrimSpace(job.Description)
			if label == "" {
				label = strings.TrimSpace(job.Command)
			}
			if label == "" {
				label = job.JobID
			}
			item := backgroundDrawerItem{
				Kind:       bgDrawerBash,
				JobID:      job.JobID,
				CallID:     job.CallID,
				Label:      label,
				Status:     job.State,
				Running:    job.State == "running",
				Background: true,
				Finished:   job.State != "running",
			}
			if item.Running {
				active = append(active, item)
			} else if showEnded {
				ended = append(ended, item)
			}
		}
		return append(active, ended...)
	default:
		subagents := m.VisibleSubagents()
		active := make([]backgroundDrawerItem, 0, len(subagents))
		ended := make([]backgroundDrawerItem, 0, len(subagents))
		for _, sub := range subagents {
			if sub == nil {
				continue
			}
			label := strings.TrimSpace(sub.Name)
			if label == "" {
				label = "subagent"
			}
			detail := strings.TrimSpace(sub.ModelID)
			if sub.Setup != nil && strings.TrimSpace(sub.Setup.TaskDescription) != "" {
				detail = strings.TrimSpace(sub.Setup.TaskDescription)
			}
			item := backgroundDrawerItem{
				Kind:       bgDrawerSubagent,
				SubagentID: sub.ID,
				Label:      label,
				Detail:     detail,
				Status:     string(sub.Status),
				Running:    isSubagentActive(sub.Status),
				Background: sub.Background,
				Finished:   isSubagentFinished(sub.Status),
			}
			if item.Running {
				active = append(active, item)
			} else if showEnded {
				ended = append(ended, item)
			}
		}
		return append(active, ended...)
	}
}

func (m BasicStateModel) backgroundDrawerItems() []backgroundDrawerItem {
	return m.backgroundDrawerItemsForTab(m.BackgroundDrawerTab, m.BackgroundDrawerShowEnded)
}

func (m BasicStateModel) backgroundBarHeight() int {
	if m.ActiveSubagentTab() != nil {
		return 0
	}
	if !m.BackgroundDrawerOpen {
		if m.runningSubagentCount() > 0 || m.runningBackgroundBashCount() > 0 {
			return 1
		}
		return 0
	}
	items := m.backgroundDrawerItems()
	bodyRows := max(1, min(len(items), maxBackgroundDrawerRows))
	return 1 + bodyRows + 1
}

func (m BasicStateModel) backgroundDrawerWindow(total int) (start, end int) {
	if total <= 0 {
		return 0, 0
	}
	visible := min(total, maxBackgroundDrawerRows)
	idx := min(max(0, m.BackgroundDrawerIndex), total-1)
	start = 0
	if idx >= visible {
		start = idx - visible + 1
	}
	end = min(total, start+visible)
	return start, end
}

func (m BasicStateModel) backgroundStatusBarView(width int) string {
	runningSubs := m.runningSubagentCount()
	runningBash := m.runningBackgroundBashCount()
	if runningSubs == 0 && runningBash == 0 {
		return ""
	}
	var parts []string
	if runningSubs > 0 {
		noun := "subagents"
		if runningSubs == 1 {
			noun = "subagent"
		}
		parts = append(parts, fmt.Sprintf("%d %s running", runningSubs, noun))
	}
	if runningBash > 0 {
		parts = append(parts, fmt.Sprintf("%d bash running", runningBash))
	}
	line := "↓ " + strings.Join(parts, " · ") + "  [↓ browse]"
	innerWidth := max(1, width-bgStatusBarStyle.GetHorizontalFrameSize())
	return bgStatusBarStyle.Render(ansi.Truncate(line, innerWidth, "…"))
}

func (m BasicStateModel) backgroundDrawerView(width int) string {
	width = max(1, width)
	items := m.backgroundDrawerItems()

	subLabel := fmt.Sprintf("Subagents (%d)", m.runningSubagentCount())
	bashLabel := fmt.Sprintf("Bash (%d)", m.runningBackgroundBashCount())
	if m.BackgroundDrawerShowEnded {
		subTotal := len(m.backgroundDrawerItemsForTab(bgDrawerTabSubagents, true))
		bashTotal := len(m.backgroundDrawerItemsForTab(bgDrawerTabBash, true))
		subLabel = fmt.Sprintf("Subagents (%d)", subTotal)
		bashLabel = fmt.Sprintf("Bash (%d)", bashTotal)
	}
	var subTabStr, bashTabStr string
	if m.BackgroundDrawerTab == bgDrawerTabSubagents {
		subTabStr = bgDrawerActiveTabStyle.Render("[" + subLabel + "]")
		bashTabStr = bgDrawerInactiveTabStyle.Render(bashLabel)
	} else {
		subTabStr = bgDrawerInactiveTabStyle.Render(subLabel)
		bashTabStr = bgDrawerActiveTabStyle.Render("[" + bashLabel + "]")
	}
	headerInnerWidth := max(1, width-bgDrawerHeaderStyle.GetHorizontalFrameSize())
	header := bgDrawerHeaderStyle.Render(ansi.Truncate(subTabStr+"  "+bashTabStr, headerInnerWidth, "…"))

	rows := make([]string, 0, maxBackgroundDrawerRows+2)
	rows = append(rows, header)

	selectedIdx := 0
	if len(items) == 0 {
		emptyMsg := "  No subagents"
		if m.BackgroundDrawerTab == bgDrawerTabSubagents {
			if ended := m.endedSubagentCount(); ended > 0 && !m.BackgroundDrawerShowEnded {
				emptyMsg = fmt.Sprintf("  No active subagents — press Ctrl+A to show ended (%d)", ended)
			}
		} else {
			if ended := m.endedBackgroundBashCount(); ended > 0 && !m.BackgroundDrawerShowEnded {
				emptyMsg = fmt.Sprintf("  No active bash jobs — press Ctrl+A to show ended (%d)", ended)
			} else {
				emptyMsg = "  No background bash jobs"
			}
		}
		emptyInnerWidth := max(1, width-bgDrawerEmptyStyle.GetHorizontalFrameSize())
		rows = append(rows, bgDrawerEmptyStyle.Render(ansi.Truncate(emptyMsg, emptyInnerWidth, "…")))
	} else {
		selectedIdx = min(max(0, m.BackgroundDrawerIndex), len(items)-1)
		start, end := m.backgroundDrawerWindow(len(items))
		for i := start; i < end; i++ {
			item := items[i]
			prefix := "  "
			style := bgDrawerRowStyle
			if i == selectedIdx {
				prefix = "▸ "
				style = bgDrawerSelectedRowStyle
			}
			icon := subagentStatusIcon(agent.SubagentStatus(item.Status))
			if item.Kind == bgDrawerBash {
				icon = bashDrawerStatusIcon(item.Status)
			}
			modeBadge := ""
			if item.Kind == bgDrawerSubagent {
				if item.Background {
					modeBadge = " · bg"
				} else if item.Running {
					modeBadge = " · fg"
				}
			}
			label := strings.ReplaceAll(item.Label, "\n", " ")
			line := fmt.Sprintf("%s%s %s (%s%s)", prefix, icon, label, item.Status, modeBadge)
			if item.Detail != "" {
				detail := strings.ReplaceAll(item.Detail, "\n", " ")
				line += " — " + detail
			}
			rowInnerWidth := max(1, width-style.GetHorizontalFrameSize())
			rows = append(rows, style.Render(ansi.Truncate(line, rowInnerWidth, "…")))
		}
	}

	endedOnTab := m.endedSubagentCount()
	if m.BackgroundDrawerTab == bgDrawerTabBash {
		endedOnTab = m.endedBackgroundBashCount()
	}
	ctrlAHint := "Ctrl+A show ended"
	if m.BackgroundDrawerShowEnded {
		ctrlAHint = "Ctrl+A hide ended"
	} else if endedOnTab > 0 {
		ctrlAHint = fmt.Sprintf("Ctrl+A show ended (%d)", endedOnTab)
	}
	hintParts := []string{"↑/↓ select", "←/→ tab", ctrlAHint}
	if len(items) > 0 {
		hintParts = append(hintParts, "Enter open")
		if items[selectedIdx].Kind == bgDrawerSubagent && items[selectedIdx].Finished {
			hintParts = append(hintParts, "d dismiss")
		}
	}
	hintParts = append(hintParts, "Esc close")
	hint := strings.Join(hintParts, " · ")
	hintInnerWidth := max(1, width-bgDrawerHintStyle.GetHorizontalFrameSize())
	rows = append(rows, bgDrawerHintStyle.Render(ansi.Truncate(hint, hintInnerWidth, "…")))
	return strings.Join(rows, "\n")
}

func bashDrawerStatusIcon(state string) string {
	switch state {
	case "running":
		return "●"
	case "succeeded":
		return "✓"
	case "terminated", "canceled":
		return "×"
	case "failed", "incomplete":
		return "!"
	default:
		return "○"
	}
}

func (m BasicStateModel) subagentActionBarView(width int) string {
	tab := m.ActiveSubagentTab()
	if tab == nil {
		return ""
	}
	width = max(1, width)
	now := time.Now()
	if m.subagentStopConfirmActive(tab.ID, now) {
		msg := "⚠ Press x again to stop subagent · Esc back to Primary"
		innerWidth := max(1, width-subagentConfirmBarStyle.GetHorizontalFrameSize())
		return subagentConfirmBarStyle.Render(ansi.Truncate(msg, innerWidth, "…"))
	}

	mode := "fg"
	if tab.Background {
		mode = "bg"
	}
	badge := fmt.Sprintf("%s %s (%s)", subagentStatusIcon(tab.Status), tab.Status, mode)
	shortcuts := []string{badge}
	if isSubagentActive(tab.Status) && m.SessionRole != "viewer" {
		shortcuts = append(shortcuts, "[x] Stop")
		if !tab.Background {
			shortcuts = append(shortcuts, "[b] Background")
		}
	}
	if isSubagentFinished(tab.Status) {
		shortcuts = append(shortcuts, "[d] Dismiss")
	}
	shortcuts = append(shortcuts, "[Esc] Primary")
	if len(m.VisibleSubagents()) > 1 {
		shortcuts = append(shortcuts, "[←/→] Switch")
	}
	shortcuts = append(shortcuts, "[Enter] Toggle", "[Ctrl+F] Full")

	innerWidth := max(1, width-subagentActionBarStyle.GetHorizontalFrameSize())
	return subagentActionBarStyle.Render(ansi.Truncate(strings.Join(shortcuts, " · "), innerWidth, "…"))
}

func (m *BasicStateModel) closeBackgroundDrawer() (BasicStateModel, tea.Cmd) {
	m.BackgroundDrawerOpen = false
	m.Focus = FocusInputBox
	m.OutputBox.Focused = false
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

func (m *BasicStateModel) openBackgroundDrawerItem(item backgroundDrawerItem) (tea.Model, tea.Cmd) {
	m.BackgroundDrawerOpen = false
	switch item.Kind {
	case bgDrawerSubagent:
		if m.SelectTab(item.SubagentID) {
			m.OutputBox.ResetSelection()
			m.OutputBox.FocusedRow = -1
			return NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox), m.loadSubagentTranscriptCmd(item.SubagentID)
		}
		m.Focus = FocusInputBox
		m.resize(m.ViewWidth, m.ViewHeight)
		return *m, m.InputBox.Focus()
	case bgDrawerBash:
		if itemID := m.OutputBox.FindBashItemID(item.JobID, item.CallID); itemID != "" {
			m.Focus = FocusOutputBox
			m.OutputBox.Focused = true
			m.InputBox.Blur()
			m.resize(m.ViewWidth, m.ViewHeight)
			m.OutputBox.SetBashLiveData(m.bashLiveDataMap(m.canTerminateBash()), m.canTerminateBash())
			m.OutputBox.ExpandAndSelectItem(itemID)
			return *m, nil
		}
		m.Focus = FocusInputBox
		m.resize(m.ViewWidth, m.ViewHeight)
		return m.openBashModal(component.OpenBashModalMsg{JobID: item.JobID, CallID: item.CallID})
	default:
		return m.closeBackgroundDrawer()
	}
}

func (m *BasicStateModel) handleBackgroundDrawerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	items := m.backgroundDrawerItems()
	if m.BackgroundDrawerIndex < 0 {
		m.BackgroundDrawerIndex = 0
	}
	if len(items) == 0 {
		m.BackgroundDrawerIndex = 0
	} else if m.BackgroundDrawerIndex >= len(items) {
		m.BackgroundDrawerIndex = len(items) - 1
	}

	switch msg.String() {
	case "left", "right":
		if m.BackgroundDrawerTab == bgDrawerTabSubagents {
			m.BackgroundDrawerTab = bgDrawerTabBash
		} else {
			m.BackgroundDrawerTab = bgDrawerTabSubagents
		}
		m.BackgroundDrawerIndex = 0
		m.resize(m.ViewWidth, m.ViewHeight)
		return *m, nil
	case "ctrl+a":
		m.BackgroundDrawerShowEnded = !m.BackgroundDrawerShowEnded
		updatedItems := m.backgroundDrawerItems()
		if len(updatedItems) == 0 {
			m.BackgroundDrawerIndex = 0
		} else if m.BackgroundDrawerIndex >= len(updatedItems) {
			m.BackgroundDrawerIndex = len(updatedItems) - 1
		}
		m.resize(m.ViewWidth, m.ViewHeight)
		return *m, nil
	case "up", "k":
		if len(items) == 0 || m.BackgroundDrawerIndex == 0 {
			return m.closeBackgroundDrawer()
		}
		m.BackgroundDrawerIndex--
		return *m, nil
	case "down", "j":
		if m.BackgroundDrawerIndex < len(items)-1 {
			m.BackgroundDrawerIndex++
		}
		return *m, nil
	case "esc":
		return m.closeBackgroundDrawer()
	case "enter":
		if len(items) == 0 {
			return *m, nil
		}
		return m.openBackgroundDrawerItem(items[m.BackgroundDrawerIndex])
	case "d":
		if len(items) > 0 {
			item := items[m.BackgroundDrawerIndex]
			if item.Kind == bgDrawerSubagent && item.Finished {
				if m.DismissSubagent(item.SubagentID) {
					if !m.hasAnyBackgroundEntries() {
						return m.closeBackgroundDrawer()
					}
					remaining := m.backgroundDrawerItems()
					if len(remaining) == 0 {
						m.BackgroundDrawerIndex = 0
					} else if m.BackgroundDrawerIndex >= len(remaining) {
						m.BackgroundDrawerIndex = len(remaining) - 1
					}
					m.resize(m.ViewWidth, m.ViewHeight)
				}
			}
		}
		return *m, nil
	default:
		return *m, nil
	}
}

func (m *BasicStateModel) handleSubagentViewKey(msg tea.KeyMsg) (BasicStateModel, tea.Cmd) {
	tab := m.ActiveSubagentTab()
	if tab == nil {
		return *m, nil
	}
	switch msg.String() {
	case "esc":
		m.SelectTab("")
		m.activateCurrentTab()
		return *m, nil
	case "left":
		if m.cycleSubagentOnly(-1) {
			m.activateCurrentTab()
			return *m, m.loadSubagentTranscriptCmd(m.ActiveTabID)
		}
		return *m, nil
	case "right":
		if m.cycleSubagentOnly(1) {
			m.activateCurrentTab()
			return *m, m.loadSubagentTranscriptCmd(m.ActiveTabID)
		}
		return *m, nil
	case "x":
		if isSubagentActive(tab.Status) && m.SessionRole != "viewer" {
			now := time.Now()
			if m.subagentStopConfirmActive(tab.ID, now) {
				m.SubagentStopConfirmID = ""
				m.SubagentStopConfirmUntil = time.Time{}
				return *m, m.terminateSubagentCmd(tab.ID, "terminated by user")
			}
			m.SubagentStopConfirmID = tab.ID
			m.SubagentStopConfirmUntil = now.Add(stopConfirmationWindow)
		}
		return *m, nil
	case "b":
		if isSubagentActive(tab.Status) && !tab.Background && m.SessionRole != "viewer" {
			return *m, m.backgroundSubagentCmd(tab.ID)
		}
		return *m, nil
	case "d":
		if isSubagentFinished(tab.Status) {
			if m.DismissSubagent(tab.ID) {
				m.activateCurrentTab()
			}
		}
		return *m, nil
	}
	var cmd tea.Cmd
	m.OutputBox, cmd = m.OutputBox.Update(msg)
	return *m, cmd
}

var (
	bgStatusBarStyle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#475569", Dark: "#94A3B8"}).
				Padding(0, 1)
	bgDrawerHeaderStyle = lipgloss.NewStyle().
				Padding(0, 1)
	bgDrawerActiveTabStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("#0F172A")).
				Background(lipgloss.Color("#5EEAD4"))
	bgDrawerInactiveTabStyle = lipgloss.NewStyle().
					Foreground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#94A3B8"})
	bgDrawerRowStyle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#CBD5E1"}).
				Padding(0, 1)
	bgDrawerSelectedRowStyle = lipgloss.NewStyle().
					Bold(true).
					Foreground(lipgloss.Color("#0F172A")).
					Background(lipgloss.Color("#5EEAD4")).
					Padding(0, 1)
	bgDrawerEmptyStyle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"}).
				Padding(0, 1)
	bgDrawerHintStyle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"}).
				Padding(0, 1)
	subagentActionBarStyle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#CBD5E1"}).
				Background(lipgloss.AdaptiveColor{Light: "#E2E8F0", Dark: "#1E293B"}).
				Padding(0, 1)
	subagentConfirmBarStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("#FEF08A")).
				Background(lipgloss.Color("#7F1D1D")).
				Padding(0, 1)
)
