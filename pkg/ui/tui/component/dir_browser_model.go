package component

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const dirBrowserHorizontalPadding = 2

// DirBrowserTab identifies the active tab inside DirBrowserModel.
type DirBrowserTab int

const (
	DirBrowserTabBrowse DirBrowserTab = iota
	DirBrowserTabRecent
)

// DirBrowserEntry represents one subdirectory inside the inline Directory Browser.
type DirBrowserEntry struct {
	Name   string
	Path   string
	Hidden bool
}

// DirBrowserRecentEntry describes one suggested working directory from hub sessions.
type DirBrowserRecentEntry struct {
	Path         string
	SessionCount int
	ActiveCount  int
	RunningCount int
	LastUsedAt   time.Time
	LatestTitle  string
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

// DirBrowserRecentLoadedMsg delivers one hub_recent_dirs response back to the browser.
type DirBrowserRecentLoadedMsg struct {
	Request uint64
	Home    string
	Entries []DirBrowserRecentEntry
	Err     error
}

// DirBrowserMkdirMsg asks the owner to create a single child directory inside Parent.
type DirBrowserMkdirMsg struct {
	Request uint64
	Parent  string
	Name    string
}

// DirBrowserMkdirResultMsg delivers the outcome of a hub_mkdir call.
type DirBrowserMkdirResultMsg struct {
	Request uint64
	Path    string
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
	Tab              DirBrowserTab
	UserSwitchedTab  bool
	Recent           []DirBrowserRecentEntry
	RecentLoaded     bool
	CurrentDirectory string
	CreatingDir      bool
	NewDirName       string
	Now              func() time.Time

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
		Tab:      DirBrowserTabBrowse,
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
	dirRowNewDir
	dirRowParent
	dirRowSubdir
	dirRowRecentDir
	dirRowBrowseFilesystem
)

type dirBrowserRow struct {
	kind   dirBrowserRowKind
	label  string
	path   string
	recent *DirBrowserRecentEntry
}

func (m DirBrowserModel) visibleBrowseRows() []dirBrowserRow {
	rows := make([]dirBrowserRow, 0, len(m.Entries)+3)
	rows = append(rows, dirBrowserRow{
		kind:  dirRowUseCurrent,
		label: "✓ Use this directory",
		path:  m.Path,
	})
	rows = append(rows, dirBrowserRow{
		kind:  dirRowNewDir,
		label: "+ New directory",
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

func (m DirBrowserModel) visibleRecentRows() []dirBrowserRow {
	rows := make([]dirBrowserRow, 0, len(m.Recent)+1)
	filterLower := strings.ToLower(strings.TrimSpace(m.Filter))
	directJump := strings.HasPrefix(filterLower, "/") || strings.HasPrefix(filterLower, "~")
	for i := range m.Recent {
		entry := m.Recent[i]
		if filterLower != "" && !directJump {
			short := strings.ToLower(m.shortenPath(entry.Path))
			full := strings.ToLower(entry.Path)
			title := strings.ToLower(entry.LatestTitle)
			if !strings.Contains(short, filterLower) && !strings.Contains(full, filterLower) && !strings.Contains(title, filterLower) {
				continue
			}
		}
		e := entry
		rows = append(rows, dirBrowserRow{
			kind:   dirRowRecentDir,
			label:  m.shortenPath(entry.Path),
			path:   entry.Path,
			recent: &e,
		})
	}
	rows = append(rows, dirBrowserRow{
		kind:  dirRowBrowseFilesystem,
		label: "Browse filesystem…",
	})
	return rows
}

func (m DirBrowserModel) visibleRows() []dirBrowserRow {
	if m.Tab == DirBrowserTabRecent {
		return m.visibleRecentRows()
	}
	return m.visibleBrowseRows()
}

// VisibleRowCount reports how many body lines the active tab currently needs,
// allowing the parent layout to size the inline picker accurately.
func (m DirBrowserModel) VisibleRowCount() int {
	count := len(m.visibleRows())
	if m.Tab == DirBrowserTabBrowse && m.CreatingDir {
		count++
	}
	return count
}

func (m DirBrowserModel) Update(msg tea.Msg) (DirBrowserModel, tea.Cmd) {
	switch msg := msg.(type) {
	case DirBrowserRecentLoadedMsg:
		if msg.Request != 0 && msg.Request < m.Request {
			return m, nil
		}
		m.RecentLoaded = true
		if msg.Home != "" && m.Home == "" {
			m.Home = msg.Home
		}
		if msg.Err != nil {
			return m, nil
		}
		m.Recent = msg.Entries
		if len(msg.Entries) > 0 && !m.UserSwitchedTab && !m.CreatingDir && m.Filter == "" {
			m.Tab = DirBrowserTabRecent
			m.Selected = 0
		}
		return m, nil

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
		m.Status = ""
		if m.Tab == DirBrowserTabBrowse {
			m.Filter = ""
			m.Warning = ""
			m.Selected = 0
		}
		return m, nil

	case DirBrowserMkdirResultMsg:
		if msg.Request < m.Request {
			return m, nil
		}
		m.Loading = false
		m.Status = ""
		if msg.Err != nil {
			m.CreatingDir = true
			m.Warning = msg.Err.Error()
			return m, nil
		}
		m.CreatingDir = false
		m.NewDirName = ""
		m.Warning = ""
		return m, m.LoadCmd(msg.Path)

	case tea.KeyMsg:
		if m.Tab == DirBrowserTabBrowse && m.CreatingDir {
			return m.updateCreatingDirKey(msg)
		}
		if m.Tab == DirBrowserTabRecent {
			return m.updateRecentKey(msg)
		}
		return m.updateBrowseKey(msg)
	}
	return m, nil
}

func (m DirBrowserModel) updateCreatingDirKey(msg tea.KeyMsg) (DirBrowserModel, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.CreatingDir = false
		m.NewDirName = ""
		m.Warning = ""
		return m, nil

	case "backspace":
		if m.NewDirName != "" {
			runes := []rune(m.NewDirName)
			m.NewDirName = string(runes[:len(runes)-1])
		}
		m.Warning = ""
		return m, nil

	case "enter":
		name := strings.TrimSpace(m.NewDirName)
		switch {
		case name == "":
			m.Warning = "Directory name cannot be empty"
			return m, nil
		case name == "." || name == "..":
			m.Warning = "Directory name cannot be '.' or '..'"
			return m, nil
		case strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, '\x00'):
			m.Warning = "Directory name must be a single folder name (no path separators)"
			return m, nil
		}
		m.Request++
		m.Loading = true
		m.Warning = ""
		m.Status = "Creating " + name + "/…"
		req := m.Request
		parent := m.Path
		return m, func() tea.Msg {
			return DirBrowserMkdirMsg{
				Request: req,
				Parent:  parent,
				Name:    name,
			}
		}
	}

	if msg.Type == tea.KeySpace {
		m.NewDirName += " "
		m.Warning = ""
		return m, nil
	}
	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		m.NewDirName += string(msg.Runes)
		m.Warning = ""
		return m, nil
	}
	return m, nil
}

func (m DirBrowserModel) switchToBrowse() (DirBrowserModel, tea.Cmd) {
	m.Tab = DirBrowserTabBrowse
	m.UserSwitchedTab = true
	m.Filter = ""
	m.Warning = ""
	m.Selected = 0
	if m.Path == "" && len(m.Entries) == 0 && !m.Loading {
		return m, m.LoadCmd("")
	}
	return m, nil
}

func (m DirBrowserModel) updateRecentKey(msg tea.KeyMsg) (DirBrowserModel, tea.Cmd) {
	rows := m.visibleRecentRows()
	count := len(rows)
	if count == 0 {
		count = 1
	}

	switch msg.String() {
	case "tab":
		return m.switchToBrowse()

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

	case "backspace":
		if m.Filter != "" {
			runes := []rune(m.Filter)
			m.Filter = string(runes[:len(runes)-1])
			m.Warning = ""
			m.Selected = min(m.Selected, max(0, len(m.visibleRecentRows())-1))
		}
		return m, nil

	case "enter":
		trimmedFilter := strings.TrimSpace(m.Filter)
		if strings.HasPrefix(trimmedFilter, "/") || strings.HasPrefix(trimmedFilter, "~") {
			m.Tab = DirBrowserTabBrowse
			m.UserSwitchedTab = true
			m.Filter = ""
			m.Warning = ""
			m.Selected = 0
			return m, m.LoadCmd(trimmedFilter)
		}
		if m.Selected < 0 || m.Selected >= len(rows) {
			return m, nil
		}
		chosen := rows[m.Selected]
		switch chosen.kind {
		case dirRowRecentDir:
			if chosen.path == "" {
				return m, nil
			}
			selected := chosen.path
			return m, func() tea.Msg { return DirBrowserSelectMsg{Directory: selected} }
		case dirRowBrowseFilesystem:
			return m.switchToBrowse()
		}
		return m, nil
	}

	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		m.Filter += string(msg.Runes)
		m.Warning = ""
		m.Selected = min(m.Selected, max(0, len(m.visibleRecentRows())-1))
		return m, nil
	}
	return m, nil
}

func (m DirBrowserModel) updateBrowseKey(msg tea.KeyMsg) (DirBrowserModel, tea.Cmd) {
	rows := m.visibleBrowseRows()
	count := len(rows)
	if count == 0 {
		count = 1
	}

	switch msg.String() {
	case "tab":
		if len(m.Recent) > 0 {
			m.Tab = DirBrowserTabRecent
			m.UserSwitchedTab = true
			m.Filter = ""
			m.Warning = ""
			m.Selected = 0
		}
		return m, nil

	case "ctrl+n":
		m.UserSwitchedTab = true
		m.CreatingDir = true
		m.NewDirName = ""
		m.Filter = ""
		m.Warning = ""
		return m, nil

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
		m.UserSwitchedTab = true
		m.Warning = ""
		m.Selected = (m.Selected - 1 + count) % count
		return m, nil

	case "down":
		m.UserSwitchedTab = true
		m.Warning = ""
		m.Selected = (m.Selected + 1) % count
		return m, nil

	case "k":
		if m.Filter == "" {
			m.UserSwitchedTab = true
			m.Warning = ""
			m.Selected = (m.Selected - 1 + count) % count
			return m, nil
		}

	case "j":
		if m.Filter == "" {
			m.UserSwitchedTab = true
			m.Warning = ""
			m.Selected = (m.Selected + 1) % count
			return m, nil
		}

	case "left":
		if m.Parent != "" {
			m.UserSwitchedTab = true
			m.Filter = ""
			return m, m.LoadCmd(m.Parent)
		}
		return m, nil

	case "right":
		if m.Selected >= 0 && m.Selected < len(rows) && rows[m.Selected].kind == dirRowSubdir {
			m.UserSwitchedTab = true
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
			m.Selected = min(m.Selected, max(0, len(m.visibleBrowseRows())-1))
			return m, nil
		}
		if m.Parent != "" {
			m.UserSwitchedTab = true
			return m, m.LoadCmd(m.Parent)
		}
		return m, nil

	case ".":
		if m.Filter == "" {
			m.UserSwitchedTab = true
			m.ShowHidden = !m.ShowHidden
			return m, m.LoadCmd(m.Path)
		}

	case "~":
		if m.Filter == "" {
			m.UserSwitchedTab = true
			target := m.Home
			if target == "" {
				target = "~"
			}
			return m, m.LoadCmd(target)
		}

	case "enter":
		trimmedFilter := strings.TrimSpace(m.Filter)
		if strings.HasPrefix(trimmedFilter, "/") || strings.HasPrefix(trimmedFilter, "~") {
			m.UserSwitchedTab = true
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
		case dirRowNewDir:
			m.UserSwitchedTab = true
			m.CreatingDir = true
			m.NewDirName = ""
			m.Filter = ""
			m.Warning = ""
			return m, nil
		case dirRowParent, dirRowSubdir:
			m.UserSwitchedTab = true
			m.Filter = ""
			return m, m.LoadCmd(chosen.path)
		}
		return m, nil
	}

	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		m.UserSwitchedTab = true
		m.Filter += string(msg.Runes)
		m.Warning = ""
		m.Selected = min(m.Selected, max(0, len(m.visibleBrowseRows())-1))
		return m, nil
	}
	return m, nil
}

func (m DirBrowserModel) shortenPath(p string) string {
	p = strings.TrimSpace(p)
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

func (m DirBrowserModel) displayPath() string {
	return m.shortenPath(m.Path)
}

func (m DirBrowserModel) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func formatRecentAge(at, now time.Time) string {
	if at.IsZero() {
		return ""
	}
	d := now.Sub(at)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	default:
		return at.Local().Format("2006-01-02")
	}
}

func (m DirBrowserModel) renderRecentRowText(entry DirBrowserRecentEntry, inner int) string {
	left := m.shortenPath(entry.Path)
	if m.CurrentDirectory != "" && entry.Path == m.CurrentDirectory {
		left += " (current)"
	}
	var metaParts []string
	if entry.RunningCount > 0 {
		metaParts = append(metaParts, "● running")
	} else if entry.ActiveCount > 0 {
		metaParts = append(metaParts, "● active")
	}
	if entry.SessionCount == 1 {
		metaParts = append(metaParts, "1 session")
	} else if entry.SessionCount > 1 {
		metaParts = append(metaParts, fmt.Sprintf("%d sessions", entry.SessionCount))
	}
	if age := formatRecentAge(entry.LastUsedAt, m.now()); age != "" {
		metaParts = append(metaParts, age)
	}
	right := strings.Join(metaParts, " · ")
	if right == "" || inner <= 0 {
		return left
	}
	rightW := ansi.StringWidth(right)
	if rightW+4 >= inner {
		return left
	}
	maxLeft := inner - rightW - 2
	left = ansi.Truncate(left, maxLeft, "…")
	gap := max(2, inner-ansi.StringWidth(left)-rightW)
	return left + strings.Repeat(" ", gap) + right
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
	showCreatePrompt := m.Tab == DirBrowserTabBrowse && m.CreatingDir
	visible := total
	if m.Height > 0 {
		switch m.Height {
		case 1:
			showHeader = false
			showFooter = false
			if showCreatePrompt {
				visible = 0
			} else {
				visible = 1
			}
		case 2:
			showFooter = false
			if showCreatePrompt {
				visible = 0
			} else {
				visible = 1
			}
		default:
			overhead := 2
			if showCreatePrompt {
				overhead = 3
			}
			bodyBudget := m.Height - overhead
			if bodyBudget <= 0 {
				visible = 0
			} else {
				visible = min(total, bodyBudget)
			}
		}
	}

	start := 0
	if visible > 0 && visible < total {
		selected := min(max(0, m.Selected), total-1)
		start = min(selected, max(0, total-visible))
	}
	end := min(total, start+visible)

	lines := make([]string, 0, visible+3)
	if showHeader {
		var header string
		if m.Tab == DirBrowserTabRecent {
			header = "Working Directory  [Recent]  Browse"
			if m.Filter != "" {
				header += "  filter: " + m.Filter
			}
		} else {
			if len(m.Recent) > 0 {
				header = fmt.Sprintf("Working Directory  Recent  [Browse] — %s", m.displayPath())
			} else {
				header = fmt.Sprintf("Directory — %s", m.displayPath())
			}
			if m.ShowHidden {
				header += " [hidden]"
			}
			if m.Loading {
				header += " (loading…)"
			}
			if m.Filter != "" {
				header += "  filter: " + m.Filter
			}
		}
		lines = append(lines, dirBrowserStyledRow(header, width, browserHeaderStyle()))
	}

	if showCreatePrompt {
		prompt := fmt.Sprintf("New directory in %s/: %s█", strings.TrimSuffix(m.displayPath(), "/"), m.NewDirName)
		if m.displayPath() == "/" {
			prompt = fmt.Sprintf("New directory in /: %s█", m.NewDirName)
		}
		lines = append(lines, dirBrowserStyledRow(prompt, width, browserStripStyle(true)))
	}

	for index := start; index < end; index++ {
		row := rows[index]
		selected := index == m.Selected && !showCreatePrompt
		switch row.kind {
		case dirRowUseCurrent:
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
		case dirRowNewDir, dirRowBrowseFilesystem:
			lines = append(lines, dirBrowserStyledRow(row.label, width, browserStripStyle(selected)))
		case dirRowRecentDir:
			text := row.label
			if row.recent != nil {
				text = m.renderRecentRowText(*row.recent, inner)
			}
			lines = append(lines, dirBrowserStyledRow(text, width, browserRowStyle(selected)))
		default:
			lines = append(lines, dirBrowserStyledRow(row.label, width, browserRowStyle(selected)))
		}
	}

	if showFooter {
		var footer string
		style := browserFooterStyle()
		switch {
		case showCreatePrompt:
			footer = "Enter create · Esc cancel"
		case m.Tab == DirBrowserTabRecent:
			if m.Required {
				footer = "Enter select · Tab browse · Ctrl+C quit"
			} else {
				footer = "Enter select · Tab browse · Esc cancel"
			}
		default:
			tabHint := ""
			if len(m.Recent) > 0 {
				tabHint = " · Tab recent"
			}
			if m.Required {
				footer = "Enter open/select · Ctrl+N new dir · ← parent · . hidden · ~ home" + tabHint + " · Ctrl+C quit"
			} else {
				footer = "Enter open/select · Ctrl+N new dir · ← parent · . hidden · ~ home" + tabHint + " · Esc cancel"
			}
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
