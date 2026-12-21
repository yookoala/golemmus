package component

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

// InspectPanelCloseMsg signals BasicStateModel to dismiss the inline
// /skills or /tools inspection panel.
type InspectPanelCloseMsg struct{}

// InspectPanelKind distinguishes /skills and /tools views.
type InspectPanelKind int

const (
	InspectPanelSkills InspectPanelKind = iota
	InspectPanelTools
)

// InspectPanelItem is one row in InspectPanelModel.
type InspectPanelItem struct {
	Name        string
	Description string
	Badge       string // e.g. "project", "config", "global"
	Detail      string // optional secondary detail (e.g. shortened SKILL.md path)
}

// InspectPanelModel renders a read-only, filterable, scrollable inline
// inspection panel below InputBox for /skills and /tools.
type InspectPanelModel struct {
	Kind         InspectPanelKind
	Title        string
	Subtitle     string
	Home         string
	SearchedDirs []string
	Items        []InspectPanelItem
	Filter       string
	Selected     int
	ScrollOffset int
	Width        int
	MaxHeight    int
}

// NewSkillsPanelModel builds an InspectPanelModel for /skills.
func NewSkillsPanelModel(snapshot agent.SkillsSnapshot) InspectPanelModel {
	items := make([]InspectPanelItem, 0, len(snapshot.Skills))
	for _, s := range snapshot.Skills {
		items = append(items, InspectPanelItem{
			Name:        s.Name,
			Description: strings.TrimSpace(s.Description),
			Badge:       s.Scope,
			Detail:      shortenHomePath(s.Path, snapshot.Home),
		})
	}
	subtitle := shortenHomePath(snapshot.Directory, snapshot.Home)
	searched := make([]string, 0, len(snapshot.SearchedDirs))
	for _, dir := range snapshot.SearchedDirs {
		searched = append(searched, shortenHomePath(dir, snapshot.Home))
	}
	return InspectPanelModel{
		Kind:         InspectPanelSkills,
		Title:        "Skills",
		Subtitle:     subtitle,
		Home:         snapshot.Home,
		SearchedDirs: searched,
		Items:        items,
		Width:        72,
		MaxHeight:    14,
	}
}

// NewToolsPanelModel builds an InspectPanelModel for /tools.
func NewToolsPanelModel(snapshot agent.ToolsSnapshot) InspectPanelModel {
	items := make([]InspectPanelItem, 0, len(snapshot.Tools))
	for _, t := range snapshot.Tools {
		items = append(items, InspectPanelItem{
			Name:        t.Name,
			Description: strings.TrimSpace(t.Description),
		})
	}
	var subParts []string
	if profile := strings.TrimSpace(snapshot.AgentProfile); profile != "" {
		subParts = append(subParts, "profile: "+profile)
	}
	if exec := strings.TrimSpace(snapshot.Executor); exec != "" {
		subParts = append(subParts, "executor: "+exec)
	}
	return InspectPanelModel{
		Kind:      InspectPanelTools,
		Title:     "Tools",
		Subtitle:  strings.Join(subParts, " · "),
		Items:     items,
		Width:     72,
		MaxHeight: 14,
	}
}

func (m *InspectPanelModel) SetSize(width, maxHeight int) {
	if width > 0 {
		m.Width = width
	}
	if maxHeight >= 0 {
		m.MaxHeight = maxHeight
	}
}

func (m InspectPanelModel) FilteredItems() []InspectPanelItem {
	query := strings.ToLower(strings.TrimSpace(m.Filter))
	if query == "" {
		return m.Items
	}
	out := make([]InspectPanelItem, 0, len(m.Items))
	for _, item := range m.Items {
		if strings.Contains(strings.ToLower(item.Name), query) ||
			strings.Contains(strings.ToLower(item.Description), query) ||
			strings.Contains(strings.ToLower(item.Badge), query) {
			out = append(out, item)
		}
	}
	return out
}

func (m InspectPanelModel) Update(msg tea.Msg) (InspectPanelModel, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	filtered := m.FilteredItems()
	switch key.Type {
	case tea.KeyEsc:
		if m.Filter != "" {
			m.Filter = ""
			m.Selected = 0
			m.ScrollOffset = 0
			return m, nil
		}
		return m, func() tea.Msg { return InspectPanelCloseMsg{} }
	case tea.KeyUp:
		if m.Selected > 0 {
			m.Selected--
		}
		m.clampScroll(len(filtered))
		return m, nil
	case tea.KeyDown:
		if m.Selected+1 < len(filtered) {
			m.Selected++
		}
		m.clampScroll(len(filtered))
		return m, nil
	case tea.KeyBackspace:
		if m.Filter != "" {
			runes := []rune(m.Filter)
			m.Filter = string(runes[:len(runes)-1])
			m.Selected = 0
			m.ScrollOffset = 0
		}
		return m, nil
	case tea.KeySpace:
		m.Filter += " "
		m.Selected = 0
		m.ScrollOffset = 0
		return m, nil
	case tea.KeyRunes:
		if len(key.Runes) == 1 && m.Filter == "" {
			switch key.Runes[0] {
			case 'k':
				if m.Selected > 0 {
					m.Selected--
				}
				m.clampScroll(len(filtered))
				return m, nil
			case 'j':
				if m.Selected+1 < len(filtered) {
					m.Selected++
				}
				m.clampScroll(len(filtered))
				return m, nil
			case 'q':
				return m, func() tea.Msg { return InspectPanelCloseMsg{} }
			}
		}
		m.Filter += string(key.Runes)
		m.Selected = 0
		m.ScrollOffset = 0
		return m, nil
	}
	return m, nil
}

func (m *InspectPanelModel) clampScroll(itemCount int) {
	if itemCount <= 0 {
		m.Selected = 0
		m.ScrollOffset = 0
		return
	}
	if m.Selected < 0 {
		m.Selected = 0
	}
	if m.Selected >= itemCount {
		m.Selected = itemCount - 1
	}
	maxVisible := m.maxVisibleRows()
	if m.Selected < m.ScrollOffset {
		m.ScrollOffset = m.Selected
	}
	if maxVisible > 0 && m.Selected >= m.ScrollOffset+maxVisible {
		m.ScrollOffset = m.Selected - maxVisible + 1
	}
	if m.ScrollOffset < 0 {
		m.ScrollOffset = 0
	}
}

func (m InspectPanelModel) maxVisibleRows() int {
	budget := m.MaxHeight
	if budget <= 0 {
		budget = 14
	}
	// Reserve 1 line header + 1 line detail + 1 line footer (+ 2 lines vertical padding when tall enough).
	reserved := 3
	if budget >= 8 {
		reserved += 2
	}
	rows := budget - reserved
	if rows < 1 {
		return 1
	}
	return rows
}

// Height returns the exact number of lines View() will render for the current
// Width and MaxHeight.
func (m InspectPanelModel) Height() int {
	view := m.View()
	if view == "" {
		return 0
	}
	return strings.Count(view, "\n") + 1
}

func (m InspectPanelModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 72
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii

	padWidth := 0
	innerWidth := width
	if width >= contextPanelHorizontalPadding*2+12 {
		padWidth = contextPanelHorizontalPadding
		innerWidth = width - padWidth*2
	}

	budget := m.MaxHeight
	if budget <= 0 {
		budget = 14
	}
	verticalPad := budget >= 8
	contentBudget := budget
	if verticalPad {
		contentBudget -= 2
	}

	filtered := m.FilteredItems()
	selected := m.Selected
	if selected >= len(filtered) {
		selected = max(0, len(filtered)-1)
	}
	scrollOffset := m.ScrollOffset
	if scrollOffset > selected {
		scrollOffset = selected
	}

	headerLine := m.renderHeader(len(filtered), len(m.Items), innerWidth, ascii)
	footerLine := m.renderFooter(innerWidth, ascii)

	var content []string
	content = append(content, headerLine)

	if contentBudget == 1 {
		content = content[:1]
	} else if contentBudget == 2 {
		content = append(content, footerLine)
	} else {
		// Reserve 1 line for footer.
		remaining := contentBudget - 2

		if len(m.Items) == 0 {
			// Empty state.
			if m.Kind == InspectPanelSkills {
				content = append(content, m.renderMutedLine("No skills loaded.", innerWidth, ascii))
				remaining--
				if remaining > 0 && len(m.SearchedDirs) > 0 {
					content = append(content, m.renderMutedLine("Searched directories:", innerWidth, ascii))
					remaining--
					for _, dir := range m.SearchedDirs {
						if remaining <= 0 {
							break
						}
						content = append(content, m.renderMutedLine("  "+dir, innerWidth, ascii))
						remaining--
					}
				}
			} else {
				content = append(content, m.renderMutedLine("No tools available.", innerWidth, ascii))
			}
		} else if len(filtered) == 0 {
			label := "skills"
			if m.Kind == InspectPanelTools {
				label = "tools"
			}
			content = append(content, m.renderMutedLine(fmt.Sprintf("No matching %s for %q.", label, m.Filter), innerWidth, ascii))
		} else {
			// Reserve 1 line for selected-item detail when we have room for at least 1 row + detail.
			showDetail := remaining >= 2
			rowBudget := remaining
			if showDetail {
				rowBudget--
			}
			if rowBudget < 1 {
				rowBudget = 1
			}
			if selected >= scrollOffset+rowBudget {
				scrollOffset = selected - rowBudget + 1
			}
			end := min(len(filtered), scrollOffset+rowBudget)

			// Compute name column width from visible items.
			nameColW := 10
			for _, item := range filtered[scrollOffset:end] {
				if w := ansi.StringWidth(item.Name); w > nameColW {
					nameColW = w
				}
			}
			maxNameW := max(10, innerWidth/3)
			if nameColW > maxNameW {
				nameColW = maxNameW
			}

			for i := scrollOffset; i < end; i++ {
				content = append(content, m.renderItemRow(filtered[i], i == selected, nameColW, innerWidth, ascii))
			}

			if showDetail {
				content = append(content, m.renderDetailLine(filtered[selected], innerWidth, ascii))
			}
		}
		content = append(content, footerLine)
	}

	lines := make([]string, 0, len(content)+2)
	if verticalPad {
		lines = append(lines, renderContextPanelBlankRow(width, ascii))
	}
	for _, line := range content {
		lines = append(lines, renderContextPanelRow(line, width, padWidth, innerWidth, ascii))
	}
	if verticalPad {
		lines = append(lines, renderContextPanelBlankRow(width, ascii))
	}
	if m.MaxHeight > 0 && len(lines) > m.MaxHeight {
		lines = lines[:m.MaxHeight]
	}
	return strings.Join(lines, "\n")
}

func (m InspectPanelModel) renderHeader(shown, total, innerWidth int, ascii bool) string {
	countStr := fmt.Sprintf("(%d)", total)
	if strings.TrimSpace(m.Filter) != "" {
		countStr = fmt.Sprintf("(%d/%d)", shown, total)
	}
	title := m.Title + " " + countStr
	if m.Subtitle != "" {
		title += " — " + m.Subtitle
	}
	if m.Filter != "" {
		title += " · filter: " + m.Filter
	}
	if ascii {
		return ansi.Truncate(title, innerWidth, "")
	}
	return contextStyle("#E2E8F0", true).Render(ansi.Truncate(title, innerWidth, ""))
}

func (m InspectPanelModel) renderItemRow(item InspectPanelItem, selected bool, nameColW, innerWidth int, ascii bool) string {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	nameText := ansi.Truncate(item.Name, nameColW, "…")
	namePad := max(0, nameColW-ansi.StringWidth(nameText))

	badgePlain := ""
	if item.Badge != "" {
		badgePlain = "[" + item.Badge + "] "
	}

	used := ansi.StringWidth(prefix) + ansi.StringWidth(nameText) + namePad + 2 + ansi.StringWidth(badgePlain)
	descBudget := max(0, innerWidth-used)
	descText := ""
	if descBudget > 0 && item.Description != "" {
		descText = ansi.Truncate(item.Description, descBudget, "…")
	}

	if ascii {
		line := prefix + nameText + strings.Repeat(" ", namePad+2) + badgePlain + descText
		return ansi.Truncate(line, innerWidth, "")
	}

	nameFg := "#E2E8F0"
	if selected {
		nameFg = contextColorAssistant
	}
	prefixStyle := contextStyle(nameFg, selected)
	nameStyle := contextStyle(nameFg, selected)
	gapStyle := contextStyle("#94A3B8", false)
	descStyle := contextStyle("#94A3B8", false)
	if selected {
		descStyle = contextStyle("#CBD5E1", false)
	}

	var b strings.Builder
	b.WriteString(prefixStyle.Render(prefix))
	b.WriteString(nameStyle.Render(nameText))
	b.WriteString(gapStyle.Render(strings.Repeat(" ", namePad+2)))
	if item.Badge != "" {
		badgeFg := "#60A5FA"
		switch item.Badge {
		case "project":
			badgeFg = contextColorAssistant
		case "config":
			badgeFg = contextColorToolSchema
		case "global":
			badgeFg = contextColorSystem
		}
		b.WriteString(contextStyle(badgeFg, false).Render("[" + item.Badge + "]"))
		b.WriteString(gapStyle.Render(" "))
	}
	if descText != "" {
		b.WriteString(descStyle.Render(descText))
	}
	return ansi.Truncate(b.String(), innerWidth, "")
}

func (m InspectPanelModel) renderDetailLine(item InspectPanelItem, innerWidth int, ascii bool) string {
	parts := make([]string, 0, 2)
	if item.Description != "" {
		parts = append(parts, item.Description)
	}
	if item.Detail != "" {
		parts = append(parts, item.Detail)
	}
	text := strings.Join(parts, " · ")
	if text == "" {
		text = item.Name
	}
	if ascii {
		return ansi.Truncate(text, innerWidth, "…")
	}
	return contextStyle("#94A3B8", false).Render(ansi.Truncate(text, innerWidth, "…"))
}

func (m InspectPanelModel) renderMutedLine(text string, innerWidth int, ascii bool) string {
	if ascii {
		return ansi.Truncate(text, innerWidth, "…")
	}
	return contextStyle("#94A3B8", false).Render(ansi.Truncate(text, innerWidth, "…"))
}

func (m InspectPanelModel) renderFooter(innerWidth int, ascii bool) string {
	text := "↑/↓ move · type to filter · Esc close"
	if m.Filter != "" {
		text = "↑/↓ move · Backspace edit · Esc clear filter"
	}
	if ascii {
		return ansi.Truncate(text, innerWidth, "")
	}
	return contextStyle("#64748B", false).Render(ansi.Truncate(text, innerWidth, ""))
}

func shortenHomePath(p, home string) string {
	if p == "" {
		return ""
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return p
	}
	cleanP := filepath.Clean(p)
	cleanHome := filepath.Clean(home)
	if cleanP == cleanHome {
		return "~"
	}
	prefix := cleanHome
	if !strings.HasSuffix(prefix, string(os.PathSeparator)) {
		prefix += string(os.PathSeparator)
	}
	if strings.HasPrefix(cleanP, prefix) {
		return "~" + string(os.PathSeparator) + strings.TrimPrefix(cleanP, prefix)
	}
	return cleanP
}
