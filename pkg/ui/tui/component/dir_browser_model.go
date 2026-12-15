package component

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const dirBrowserHorizontalPadding = 2

// DirBrowserEntry represents one subdirectory inside the inline Directory Browser.
type DirBrowserEntry struct {
	Name   string
	Path   string
	Hidden bool
}

// DirBrowserLoadMsg asks the owner to fetch directory contents from the hub.
type DirBrowserLoadMsg struct {
	Request    uint64
	Path       string
	ShowHidden bool
}

// DirBrowserLoadedMsg delivers one hub_dirs response back to the browser.
type DirBrowserLoadedMsg struct {
	Request uint64
	Path    string
	Parent  string
	Home    string
	Entries []DirBrowserEntry
	Err     error
}

// DirBrowserSelectMsg reports that the user confirmed Directory as the working directory.
type DirBrowserSelectMsg struct {
	Directory string
}

// DirBrowserCloseMsg reports that the user dismissed the browser (only emitted
// when Required is false).
type DirBrowserCloseMsg struct{}

// DirBrowserRequiredNotice is displayed when the user presses Esc while
// Required is true (no session working directory set yet).
const DirBrowserRequiredNotice = "A session must have a working directory. Select a directory to continue (Ctrl+C to quit)."

// DirBrowserModel is the inline directory browser rendered below InputBox for
// `/chdir` and initial remote hub connection without `--dir`.
type DirBrowserModel struct {
	Path       string
	Parent     string
	Home       string
	Entries    []DirBrowserEntry
	ShowHidden bool
	Required   bool
	Filter     string
	Selected   int
	Loading    bool
	Request    uint64
	Status     string
	Warning    string
	Width      int
	Height     int
}

// NewDirBrowserModel constructs a Directory Browser initialized at initialPath.
func NewDirBrowserModel(initialPath string, required bool) DirBrowserModel {
	return DirBrowserModel{
		Path:     strings.TrimSpace(initialPath),
		Required: required,
		Loading:  true,
		Width:    68,
		Height:   10,
	}
}

// LoadCmd increments Request and returns a command requesting the owner to load
// path with the current ShowHidden setting.
func (m *DirBrowserModel) LoadCmd(path string) tea.Cmd {
	m.Request++
	m.Loading = true
	m.Warning = ""
	req := m.Request
	showHidden := m.ShowHidden
	return func() tea.Msg {
		return DirBrowserLoadMsg{
			Request:    req,
			Path:       path,
			ShowHidden: showHidden,
		}
	}
}

type dirBrowserRowKind int

const (
	dirRowUseCurrent dirBrowserRowKind = iota
	dirRowParent
	dirRowSubdir
)

type dirBrowserRow struct {
	kind  dirBrowserRowKind
	label string
	path  string
}

func (m DirBrowserModel) visibleRows() []dirBrowserRow {
	rows := make([]dirBrowserRow, 0, len(m.Entries)+2)
	rows = append(rows, dirBrowserRow{
		kind:  dirRowUseCurrent,
		label: "✓ Use this directory",
		path:  m.Path,
	})
	filterLower := strings.ToLower(strings.TrimSpace(m.Filter))
	if m.Parent != "" && filterLower == "" {
		rows = append(rows, dirBrowserRow{
			kind:  dirRowParent,
			label: "..",
			path:  m.Parent,
		})
	}
	for _, entry := range m.Entries {
		if filterLower != "" && !strings.HasPrefix(filterLower, "/") && !strings.HasPrefix(filterLower, "~") {
			if !strings.Contains(strings.ToLower(entry.Name), filterLower) {
				continue
			}
		}
		rows = append(rows, dirBrowserRow{
			kind:  dirRowSubdir,
			label: entry.Name + "/",
			path:  entry.Path,
		})
	}
	return rows
}

func (m DirBrowserModel) Update(msg tea.Msg) (DirBrowserModel, tea.Cmd) {
	switch msg := msg.(type) {
	case DirBrowserLoadedMsg:
		if msg.Request < m.Request {
			return m, nil
		}
		m.Request = msg.Request
		m.Loading = false
		if msg.Err != nil {
			m.Warning = msg.Err.Error()
			return m, nil
		}
		m.Path = msg.Path
		m.Parent = msg.Parent
		if msg.Home != "" {
			m.Home = msg.Home
		}
		m.Entries = msg.Entries
		m.Filter = ""
		m.Warning = ""
		m.Status = ""
		m.Selected = 0
		return m, nil

	case tea.KeyMsg:
		rows := m.visibleRows()
		count := len(rows)
		if count == 0 {
			count = 1
		}
		switch msg.String() {
		case "esc":
			if m.Filter != "" {
				m.Filter = ""
				m.Warning = ""
				m.Selected = 0
				return m, nil
			}
			if m.Required {
				m.Warning = DirBrowserRequiredNotice
				return m, nil
			}
			return m, func() tea.Msg { return DirBrowserCloseMsg{} }

		case "up":
			m.Warning = ""
			m.Selected = (m.Selected - 1 + count) % count
			return m, nil

		case "down":
			m.Warning = ""
			m.Selected = (m.Selected + 1) % count
			return m, nil

		case "k":
			if m.Filter == "" {
				m.Warning = ""
				m.Selected = (m.Selected - 1 + count) % count
				return m, nil
			}

		case "j":
			if m.Filter == "" {
				m.Warning = ""
				m.Selected = (m.Selected + 1) % count
				return m, nil
			}

		case "left":
			if m.Parent != "" {
				m.Filter = ""
				return m, m.LoadCmd(m.Parent)
			}
			return m, nil

		case "right":
			if m.Selected >= 0 && m.Selected < len(rows) && rows[m.Selected].kind == dirRowSubdir {
				target := rows[m.Selected].path
				m.Filter = ""
				return m, m.LoadCmd(target)
			}
			return m, nil

		case "backspace":
			if m.Filter != "" {
				runes := []rune(m.Filter)
				m.Filter = string(runes[:len(runes)-1])
				m.Warning = ""
				m.Selected = min(m.Selected, max(0, len(m.visibleRows())-1))
				return m, nil
			}
			if m.Parent != "" {
				return m, m.LoadCmd(m.Parent)
			}
			return m, nil

		case ".":
			if m.Filter == "" {
				m.ShowHidden = !m.ShowHidden
				return m, m.LoadCmd(m.Path)
			}

		case "~":
			if m.Filter == "" {
				target := m.Home
				if target == "" {
					target = "~"
				}
				return m, m.LoadCmd(target)
			}

		case "enter":
			trimmedFilter := strings.TrimSpace(m.Filter)
			if strings.HasPrefix(trimmedFilter, "/") || strings.HasPrefix(trimmedFilter, "~") {
				m.Filter = ""
				return m, m.LoadCmd(trimmedFilter)
			}
			if m.Selected < 0 || m.Selected >= len(rows) {
				return m, nil
			}
			chosen := rows[m.Selected]
			switch chosen.kind {
			case dirRowUseCurrent:
				if m.Path == "" {
					return m, nil
				}
				selected := m.Path
				return m, func() tea.Msg { return DirBrowserSelectMsg{Directory: selected} }
			case dirRowParent, dirRowSubdir:
				m.Filter = ""
				return m, m.LoadCmd(chosen.path)
			}
			return m, nil
		}

		if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
			m.Filter += string(msg.Runes)
			m.Warning = ""
			m.Selected = min(m.Selected, max(0, len(m.visibleRows())-1))
			return m, nil
		}
	}
	return m, nil
}

func (m DirBrowserModel) displayPath() string {
	p := strings.TrimSpace(m.Path)
	if p == "" {
		return "~"
	}
	if m.Home != "" {
		if p == m.Home {
			return "~"
		}
		prefix := m.Home + "/"
		if strings.HasPrefix(p, prefix) {
			return "~/" + strings.TrimPrefix(p, prefix)
		}
	}
	return p
}

func (m DirBrowserModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 68
	}
	inner := width
	if width >= dirBrowserHorizontalPadding*2+1 {
		inner = width - dirBrowserHorizontalPadding*2
	}

	rows := m.visibleRows()
	total := len(rows)
	showHeader := true
	showFooter := true
	visible := total
	if m.Height > 0 {
		switch m.Height {
		case 1:
			showHeader = false
			showFooter = false
			visible = 1
		case 2:
			showFooter = false
			visible = 1
		default:
			bodyBudget := m.Height - 2
			visible = min(total, max(1, bodyBudget))
		}
	}

	start := 0
	if visible < total {
		selected := min(max(0, m.Selected), total-1)
		start = min(selected, max(0, total-visible))
	}
	end := min(total, start+visible)

	lines := make([]string, 0, visible+2)
	if showHeader {
		header := fmt.Sprintf("Directory — %s", m.displayPath())
		if m.ShowHidden {
			header += " [hidden]"
		}
		if m.Loading {
			header += " (loading…)"
		}
		if m.Filter != "" {
			header += "  filter: " + m.Filter
		}
		lines = append(lines, dirBrowserStyledRow(header, width, browserHeaderStyle()))
	}

	for index := start; index < end; index++ {
		row := rows[index]
		selected := index == m.Selected
		if row.kind == dirRowUseCurrent {
			text := row.label
			if m.Path != "" {
				right := m.displayPath()
				maxRight := max(0, inner-ansi.StringWidth(text)-2)
				if maxRight > 0 {
					right = ansi.Truncate(right, maxRight, "…")
					gap := max(2, inner-ansi.StringWidth(text)-ansi.StringWidth(right))
					text = text + strings.Repeat(" ", gap) + right
				}
			}
			lines = append(lines, dirBrowserStyledRow(text, width, browserStripStyle(selected)))
			continue
		}
		lines = append(lines, dirBrowserStyledRow(row.label, width, browserRowStyle(selected)))
	}

	if showFooter {
		footer := "Enter open/select · ← parent · . hidden · ~ home · Esc cancel"
		style := browserFooterStyle()
		if m.Required {
			footer = "Enter open/select · ← parent · . hidden · ~ home · Ctrl+C quit"
		}
		if m.Status != "" {
			footer = m.Status
		}
		if m.Warning != "" {
			footer = m.Warning
			style = lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Foreground(lipgloss.Color("#F87171")).Bold(true)
		}
		lines = append(lines, dirBrowserStyledRow(footer, width, style))
	}
	return strings.Join(lines, "\n")
}

func dirBrowserStyledRow(text string, width int, style lipgloss.Style) string {
	prefix := ""
	rowWidth := width
	if width >= dirBrowserHorizontalPadding*2+1 {
		rowWidth = width - dirBrowserHorizontalPadding*2
		prefix = strings.Repeat(" ", dirBrowserHorizontalPadding)
	}
	text = ansi.Truncate(text, rowWidth, "…")
	return style.Render(prefix + text + strings.Repeat(" ", max(0, rowWidth-ansi.StringWidth(text))) + prefix)
}
