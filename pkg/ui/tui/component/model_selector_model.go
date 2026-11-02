package component

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/agent"
)

const (
	modelSelectorDefaultWidth        = 48
	modelSelectorDefaultHeight       = 12
	modelSelectorMaxWidth            = 64
	modelSelectorMaxHeight           = 12
	modelSelectorDiagnosticMaxWidth  = 88
	modelSelectorDiagnosticMaxHeight = 22
)

type ModelSelectorSelectedMsg struct {
	OptionID string
}

type ModelSelectorCanceledMsg struct{}

type ModelSelectorDeleteMsg struct {
	OptionID string
}

type ModelSelectorModel struct {
	Options        []agent.SelectionOption
	Width          int
	Height         int
	Focused        bool
	LoadingMessage string
	Title          string
	Description    string
	Cancellable    bool

	selected int
	first    int
}

func NewModelSelectorModel(options []agent.SelectionOption) ModelSelectorModel {
	items := append([]agent.SelectionOption(nil), options...)
	model := ModelSelectorModel{
		Options:     items,
		Width:       modelSelectorDefaultWidth,
		Height:      modelSelectorDefaultHeight,
		Focused:     true,
		Title:       "Select an option",
		Cancellable: true,
	}
	for i, entry := range items {
		if entry.Selected {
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
		if len(m.Options) == 0 || m.Options[m.selected].Disabled {
			return m, nil
		}
		optionID := m.Options[m.selected].ID
		return m, func() tea.Msg { return ModelSelectorSelectedMsg{OptionID: optionID} }
	case "delete", "backspace":
		if len(m.Options) == 0 || m.Options[m.selected].Disabled {
			return m, nil
		}
		optionID := m.Options[m.selected].ID
		return m, func() tea.Msg { return ModelSelectorDeleteMsg{OptionID: optionID} }
	case "esc":
		if m.Cancellable {
			return m, func() tea.Msg { return ModelSelectorCanceledMsg{} }
		}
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
	if m.Description != "" {
		m.Width = min(max(1, width-2), modelSelectorDiagnosticMaxWidth)
		m.Height = min(max(1, height-2), modelSelectorDiagnosticMaxHeight)
		m.keepSelectionVisible()
		return
	}
	m.Width = min(max(1, width), modelSelectorMaxWidth)
	m.Height = min(max(1, height), modelSelectorMaxHeight)
	m.keepSelectionVisible()
}

func (m ModelSelectorModel) View() string {
	innerWidth := max(1, m.Width-2)
	innerHeight := max(1, m.Height-2)
	visibleRows := max(0, innerHeight-1-m.descriptionHeight())
	end := min(len(m.Options), m.first+visibleRows)
	lines := []string{modelSelectorTitle.Render(strings.ToUpper(m.Title))}
	if m.Description != "" {
		lines = append(lines, "", m.Description, "")
	}
	if m.LoadingMessage != "" {
		lines = append(lines, m.LoadingMessage)
	} else {
		for i := m.first; i < end; i++ {
			entry := m.Options[i]
			marker := "  "
			if i == m.selected && m.Focused {
				marker = "> "
			}
			row := marker + entry.Label
			if entry.Description != "" {
				row += " (" + entry.Description + ")"
			}
			if entry.Selected {
				row += " *"
			}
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
	if len(m.Options) == 0 {
		return
	}
	for i := m.selected + delta; i >= 0 && i < len(m.Options); i += delta {
		if !m.Options[i].Disabled {
			m.selected = i
			break
		}
	}
	m.keepSelectionVisible()
}

func (m *ModelSelectorModel) keepSelectionVisible() {
	visibleRows := max(1, m.Height-3-m.descriptionHeight())
	if m.selected < m.first {
		m.first = m.selected
	}
	if m.selected >= m.first+visibleRows {
		m.first = m.selected - visibleRows + 1
	}
}

func (m ModelSelectorModel) descriptionHeight() int {
	if m.Description == "" {
		return 0
	}
	return len(strings.Split(m.Description, "\n")) + 2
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
