package component

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/agent"
)

const (
	modelSelectorDefaultWidth  = 48
	modelSelectorDefaultHeight = 12
	modelSelectorMaxWidth      = 64
	modelSelectorMaxHeight     = 12
)

type ModelSelectorSelectedMsg struct {
	Model agent.ModelInfo
}

type ModelSelectorCanceledMsg struct{}

type ModelSelectorModel struct {
	Models         []agent.ModelInfo
	Width          int
	Height         int
	Focused        bool
	LoadingMessage string

	selected int
	first    int
}

func NewModelSelectorModel(models []agent.ModelInfo) ModelSelectorModel {
	items := append([]agent.ModelInfo(nil), models...)
	model := ModelSelectorModel{
		Models:  items,
		Width:   modelSelectorDefaultWidth,
		Height:  modelSelectorDefaultHeight,
		Focused: true,
	}
	for i, entry := range items {
		if entry.IsActive {
			model.selected = i
			break
		}
	}
	return model
}

func (m ModelSelectorModel) Init() tea.Cmd {
	return nil
}

func (m ModelSelectorModel) Update(msg tea.Msg) (ModelSelectorModel, tea.Cmd) {
	if !m.Focused {
		return m, nil
	}
	keyMsg, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}

	switch keyMsg.String() {
	case "up", "k":
		m.move(-1)
	case "down", "j":
		m.move(1)
	case "enter":
		if len(m.Models) == 0 {
			return m, nil
		}
		entry := m.Models[m.selected]
		return m, func() tea.Msg { return ModelSelectorSelectedMsg{Model: entry} }
	case "esc":
		return m, func() tea.Msg { return ModelSelectorCanceledMsg{} }
	}
	return m, nil
}

func (m *ModelSelectorModel) Focus() {
	m.Focused = true
}

func (m *ModelSelectorModel) Blur() {
	m.Focused = false
}

func (m *ModelSelectorModel) SetSize(width, height int) {
	m.Width = min(max(1, width), modelSelectorMaxWidth)
	m.Height = min(max(1, height), modelSelectorMaxHeight)
	m.keepSelectionVisible()
}

func (m ModelSelectorModel) View() string {
	innerWidth := max(1, m.Width-2)
	innerHeight := max(1, m.Height-2)
	visibleRows := max(0, innerHeight-1)
	end := min(len(m.Models), m.first+visibleRows)
	lines := []string{modelSelectorTitle.Render("SELECT MODEL")}
	if m.LoadingMessage != "" {
		lines = append(lines, m.LoadingMessage)
	} else {
		for i := m.first; i < end; i++ {
			entry := m.Models[i]
			marker := "  "
			if i == m.selected && m.Focused {
				marker = "> "
			}
			active := " "
			if entry.IsActive {
				active = " *"
			}
			row := marker + entry.ID + " (" + entry.ProviderName + ")" + active
			if i == m.selected && m.Focused {
				row = modelSelectorSelected.Render(row)
			}
			lines = append(lines, row)
		}
	}
	content := strings.Join(lines, "\n")
	return modelSelectorStyle.
		Width(innerWidth).
		Height(innerHeight).
		Render(content)
}

func (m *ModelSelectorModel) move(delta int) {
	if len(m.Models) == 0 {
		return
	}
	m.selected = min(max(0, m.selected+delta), len(m.Models)-1)
	m.keepSelectionVisible()
}

func (m *ModelSelectorModel) keepSelectionVisible() {
	visibleRows := max(1, m.Height-3)
	if m.selected < m.first {
		m.first = m.selected
	}
	if m.selected >= m.first+visibleRows {
		m.first = m.selected - visibleRows + 1
	}
}

var (
	modelSelectorStyle = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.AdaptiveColor{Light: "#64748B", Dark: "#64748B"})
	modelSelectorTitle = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
				Bold(true)
	modelSelectorSelected = lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "#0F766E", Dark: "#5EEAD4"}).
				Bold(true)
)
