package component

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Session-browser scopes. The current scope is the hub's own conversation
// directory (an empty directory argument means "the session I am attached to");
// the all scope lists every directory the hub holds rows in.
const (
	SessionBrowserScopeCurrent = ""
	SessionBrowserScopeAll     = "*"
)

// sessionBrowserHorizontalPadding is the popup's inner margin, matching the
// settings palette it follows.
const sessionBrowserHorizontalPadding = 2

// SessionBrowserRow is one conversation session as the hub's sessions_list
// reports it: where it lives, what it is, and its public activity state
// (State is "running", "attached", or "idle"; Live is true for "running" and
// "attached", and false for "idle").
type SessionBrowserRow struct {
	ID        string
	Directory string
	Title     string
	Preview   string
	State     string
	Live      bool
	Unread    bool
	UpdatedAt time.Time
}

// SessionBrowserClient is the hub listing surface the browser drives. Both
// calls are remote, so the model never blocks on them: it hands back a command
// and the results arrive as SessionBrowserRowsMsg.
type SessionBrowserClient interface {
	SessionsList(directory string) ([]SessionBrowserRow, error)
	SessionsDirectories() ([]string, error)
}

// SessionBrowserLoadMsg asks the owner of the browser to fetch one scope.
type SessionBrowserLoadMsg struct {
	Request   uint64
	Directory string
}

// SessionBrowserRowsMsg is one listing reply. Request echoes the load request
// it answers: a reply for a request the browser has already moved past is
// dropped rather than racing the newer listing.
type SessionBrowserRowsMsg struct {
	Request     uint64
	Directory   string
	Rows        []SessionBrowserRow
	Directories []string
	Error       error
}

// SessionBrowserAttachMsg dispatches an attach of one row: the owner decides
// closed-row restore handshakes from live joins (Row says which) and reports a
// refused live join back as SessionBrowserBusyMsg.
type SessionBrowserAttachMsg struct{ Row SessionBrowserRow }

// SessionBrowserViewMsg dispatches the read-only viewer role on one row.
type SessionBrowserViewMsg struct{ Row SessionBrowserRow }

// SessionBrowserDeleteMsg dispatches deletion of one confirmed closed row.
type SessionBrowserDeleteMsg struct{ Row SessionBrowserRow }

// SessionBrowserCreateMsg dispatches creation of a fresh session bound to
// Directory: the owner creates the row, claims the controller role on it, and
// swaps the view onto the new conversation.
type SessionBrowserCreateMsg struct{ Directory string }

// SessionBrowserBusyMsg reports that an attach was refused because another
// connection controls that session: the browser then offers the viewer role.
type SessionBrowserBusyMsg struct{ SessionID string }

// SessionBrowserStatusMsg shows one status line in the browser.
type SessionBrowserStatusMsg struct{ Text string }

// SessionBrowserCloseMsg ends the browser.
type SessionBrowserCloseMsg struct{}

// SessionBrowserModel is the sessions popup: a listed, scoped, badge-tagged
// conversation list whose Enter dispatches an attach (or the viewer offer when
// a session is busy).
type SessionBrowserModel struct {
	Client SessionBrowserClient
	// CurrentDirectory is the hub directory the browsing client is attached to;
	// it heads the selector, ahead of the other directories the hub lists.
	CurrentDirectory string
	// Scopes is the selector: the current scope, then each directory the hub
	// holds sessions in, then the all scope.
	Scopes []string
	Scope  int
	Rows   []SessionBrowserRow
	// Selected indexes the popup's selectable rows: 0 is the pinned "+ New
	// session" strip, and 1..len(Rows) are the sessions listed below it.
	Selected int
	Status   string
	// Busy is the session whose attach was refused; Enter now offers its
	// viewer role instead.
	Busy *SessionBrowserRow
	// ConfirmDelete is the closed session awaiting inline delete confirmation.
	ConfirmDelete *SessionBrowserRow
	Loading       bool
	Request       uint64
	Width         int
	Height        int
	Now           func() time.Time
	// TitleOverride, when non-empty, replaces the default "Sessions — <scope>"
	// header (used by the Step 2 workspace session picker).
	TitleOverride string
	// Required indicates that no session is attached yet; Esc still emits
	// SessionBrowserCloseMsg so the owner decides whether to navigate back to
	// DirBrowser or keep the picker open with a required hint.
	Required bool
	// BackToDir indicates that Esc navigates back to the Directory Browser.
	BackToDir bool
	spinner   spinner.Model
}

// FilterRunningOrUnreadSessions returns rows that are currently running
// (State == "running") or marked unread (Unread == true), ordered with running
// rows first, then unread rows, preserving newest-first UpdatedAt order within
// each group.
func FilterRunningOrUnreadSessions(rows []SessionBrowserRow) []SessionBrowserRow {
	var filtered []SessionBrowserRow
	for _, row := range rows {
		if row.State == "running" || row.Unread {
			filtered = append(filtered, row)
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		iRunning := filtered[i].State == "running"
		jRunning := filtered[j].State == "running"
		if iRunning != jRunning {
			return iRunning
		}
		if !filtered[i].UpdatedAt.Equal(filtered[j].UpdatedAt) {
			return filtered[i].UpdatedAt.After(filtered[j].UpdatedAt)
		}
		return false
	})
	return filtered
}

// HasRunningOrUnreadSessions reports whether rows contains at least one
// running or unread session.
func HasRunningOrUnreadSessions(rows []SessionBrowserRow) bool {
	for _, row := range rows {
		if row.State == "running" || row.Unread {
			return true
		}
	}
	return false
}

// NewWorkspaceSessionPickerModel builds a preloaded inline session picker for
// Step 2 (after directory selection or `--dir` startup), listing the already-
// fetched running/unread sessions alongside the pinned "+ New session [n]"
// strip without requiring a second sessions_list round-trip.
func NewWorkspaceSessionPickerModel(client SessionBrowserClient, directory string, rows []SessionBrowserRow, required bool, backToDir bool) SessionBrowserModel {
	scopes := []string{SessionBrowserScopeCurrent, SessionBrowserScopeAll}
	title := "Active / Unread Sessions"
	if directory != "" {
		scopes = []string{directory, SessionBrowserScopeAll}
		title = fmt.Sprintf("Active / Unread Sessions — %s", directory)
	}
	copied := append([]SessionBrowserRow(nil), rows...)
	selected := 1
	if len(copied) == 0 {
		selected = 0
	}
	return SessionBrowserModel{
		Client:           client,
		CurrentDirectory: directory,
		Scopes:           scopes,
		Scope:            0,
		Rows:             copied,
		Selected:         selected,
		Loading:          false,
		Width:            68,
		Height:           10,
		TitleOverride:    title,
		Required:         required,
		BackToDir:        backToDir,
		spinner:          spinner.New(spinner.WithSpinner(ClockwiseDot)),
	}
}

// NewSessionBrowserModel builds the browser for one client-attached directory.
// The listing itself is fetched by Init's command, never here.
func NewSessionBrowserModel(client SessionBrowserClient, currentDirectory string) SessionBrowserModel {
	scopes := []string{SessionBrowserScopeCurrent}
	if currentDirectory != "" {
		scopes = append(scopes, currentDirectory)
	}
	return SessionBrowserModel{
		Client:           client,
		CurrentDirectory: currentDirectory,
		Scopes:           scopes,
		Selected:         1, // first session; the create strip sits above it
		Width:            68,
		Height:           10,
		spinner:          spinner.New(spinner.WithSpinner(ClockwiseDot)),
	}
}

// HasRunningRow reports whether any listed session row is currently running.
func (m SessionBrowserModel) HasRunningRow() bool {
	for _, row := range m.Rows {
		if row.State == "running" {
			return true
		}
	}
	return false
}

// AdvanceSpinner advances the running-row spinner by one frame.
func (m *SessionBrowserModel) AdvanceSpinner() {
	if len(m.spinner.Spinner.Frames) == 0 {
		m.spinner = spinner.New(spinner.WithSpinner(ClockwiseDot))
	}
	m.spinner, _ = m.spinner.Update(m.spinner.Tick())
}

func (m SessionBrowserModel) spinnerGlyph() string {
	if len(m.spinner.Spinner.Frames) == 0 {
		return ClockwiseDot.Frames[0]
	}
	glyph := ansi.Strip(m.spinner.View())
	if glyph == "" {
		return ClockwiseDot.Frames[0]
	}
	return glyph
}

func (m SessionBrowserModel) currentTime() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Init asks for the first listing.
func (m SessionBrowserModel) Init() tea.Cmd {
	return m.loadCmd()
}

// ScopeDirectory reports the directory argument the current scope lists.
func (m SessionBrowserModel) ScopeDirectory() string {
	if m.Scope < 0 || m.Scope >= len(m.Scopes) {
		return SessionBrowserScopeCurrent
	}
	return m.Scopes[m.Scope]
}

// ScopeLabel names the current scope for the browser header.
func (m SessionBrowserModel) ScopeLabel() string {
	switch directory := m.ScopeDirectory(); directory {
	case SessionBrowserScopeCurrent:
		return "current"
	case SessionBrowserScopeAll:
		return "all directories"
	default:
		return directory
	}
}

// cycleScope steps the directory selector: current → each directory → all →
// current.
func (m *SessionBrowserModel) cycleScope(delta int) {
	if len(m.Scopes) == 0 {
		m.Scopes = []string{SessionBrowserScopeCurrent}
	}
	m.Scope = (m.Scope + delta + len(m.Scopes)) % len(m.Scopes)
	m.Selected = 1 // first session of the new scope; clamped once it lists
	m.Busy = nil
	m.ConfirmDelete = nil
}

// setScopes rebuilds the selector from the directories the hub reports, keeping
// the current selection.
func (m *SessionBrowserModel) setScopes(directories []string) {
	scopes := []string{SessionBrowserScopeCurrent}
	seen := map[string]bool{SessionBrowserScopeCurrent: true, SessionBrowserScopeAll: true}
	for _, directory := range directories {
		if directory == "" || seen[directory] {
			continue
		}
		seen[directory] = true
		scopes = append(scopes, directory)
	}
	if m.CurrentDirectory != "" && !seen[m.CurrentDirectory] {
		seen[m.CurrentDirectory] = true
		scopes = append(scopes, m.CurrentDirectory)
	}
	scopes = append(scopes, SessionBrowserScopeAll)
	if index := indexOfScope(scopes, m.ScopeDirectory()); index >= 0 {
		// The scope a listing was requested for stays selected while its
		// directories arrive.
		m.Scope = index
	} else {
		m.Scope = 0
	}
	m.Scopes = scopes
}

func indexOfScope(scopes []string, directory string) int {
	for index, scope := range scopes {
		if scope == directory {
			return index
		}
	}
	return -1
}

// loadCmd fetches the current scope through the client.
func (m SessionBrowserModel) loadCmd() tea.Cmd {
	client := m.Client
	directory := m.ScopeDirectory()
	request := m.Request + 1
	if client == nil {
		return func() tea.Msg {
			return SessionBrowserRowsMsg{Request: request, Directory: directory}
		}
	}
	return func() tea.Msg {
		rows, err := client.SessionsList(directory)
		directories, dirsErr := client.SessionsDirectories()
		if dirsErr != nil {
			directories = nil
		}
		return SessionBrowserRowsMsg{Request: request, Directory: directory, Rows: rows, Directories: directories, Error: err}
	}
}

// Update drives navigation, the selector cycle, and the listing replies.
func (m SessionBrowserModel) Update(msg tea.Msg) (SessionBrowserModel, tea.Cmd) {
	switch msg := msg.(type) {
	case SessionBrowserRowsMsg:
		if msg.Request < m.Request {
			// A leftover reply from a scope the selector already left behind.
			return m, nil
		}
		m.Request = msg.Request
		m.Loading = false
		if msg.Error != nil {
			m.Status = fmt.Sprintf("listing failed: %v", msg.Error)
			return m, nil
		}
		m.Rows = msg.Rows
		if msg.Directories != nil {
			m.setScopes(msg.Directories)
		}
		m.Selected = min(m.Selected, max(0, len(m.Rows)))
		if m.Busy != nil {
			m.Busy = matchingBrowserRow(m.Rows, m.Busy.ID)
		}
		if m.ConfirmDelete != nil {
			m.ConfirmDelete = matchingBrowserRow(m.Rows, m.ConfirmDelete.ID)
		}
		if m.Status == "no sessions" && len(m.Rows) > 0 {
			m.Status = ""
		}
		if len(m.Rows) == 0 {
			m.Status = "no sessions"
		}
		return m, nil
	case SessionBrowserBusyMsg:
		m.ConfirmDelete = nil
		row := matchingBrowserRow(m.Rows, msg.SessionID)
		if row == nil {
			m.Status = "session busy"
			return m, nil
		}
		m.Busy = row
		m.Selected = browserRowIndex(m.Rows, row.ID) + 1
		m.Status = "session busy — press enter to view"
		return m, nil
	case SessionBrowserStatusMsg:
		m.Status = msg.Text
		return m, nil
	case tea.KeyMsg:
		if m.ConfirmDelete != nil {
			switch msg.String() {
			case "y", "Y", "enter":
				row := *m.ConfirmDelete
				m.ConfirmDelete = nil
				m.Status = ""
				return m, func() tea.Msg { return SessionBrowserDeleteMsg{Row: row} }
			case "n", "N", "esc":
				m.ConfirmDelete = nil
				m.Status = ""
				return m, nil
			case "ctrl+g":
				m.ConfirmDelete = nil
				return m, func() tea.Msg { return SessionBrowserCloseMsg{} }
			}
			return m, nil
		}
		count := m.selectableCount()
		switch msg.String() {
		case "esc", "ctrl+g":
			return m, func() tea.Msg { return SessionBrowserCloseMsg{} }
		case "up":
			m.Selected = (m.Selected - 1 + count) % count
		case "down":
			m.Selected = (m.Selected + 1) % count
		case "n":
			return m, func() tea.Msg { return SessionBrowserCreateMsg{Directory: m.createDirectory()} }
		case "tab", "shift+tab":
			delta := 1
			if msg.String() == "shift+tab" {
				delta = -1
			}
			m.TitleOverride = ""
			m.cycleScope(delta)
			m.Status = ""
			m.Loading = true
			return m, m.loadCmd()
		case "v":
			if row := m.selectedRow(); row != nil {
				target := row
				if m.Busy != nil {
					target = m.Busy
				}
				return m, func() tea.Msg { return SessionBrowserViewMsg{Row: *target} }
			}
		case "d", "backspace", "delete":
			row := m.selectedRow()
			if row == nil {
				return m, nil
			}
			if row.Live || (row.State != "" && row.State != "idle") {
				m.Status = "cannot delete an active session"
				return m, nil
			}
			copyRow := *row
			m.ConfirmDelete = &copyRow
			m.Busy = nil
			m.Status = fmt.Sprintf("delete %s? (y/enter confirm · n/esc cancel)", sessionBrowserRowLabel(*row))
			return m, nil
		case "enter":
			if m.createSelected() {
				return m, func() tea.Msg { return SessionBrowserCreateMsg{Directory: m.createDirectory()} }
			}
			row := m.selectedRow()
			if row == nil {
				return m, nil
			}
			if m.Busy != nil && m.Busy.ID == row.ID {
				return m, func() tea.Msg { return SessionBrowserViewMsg{Row: *row} }
			}
			return m, func() tea.Msg { return SessionBrowserAttachMsg{Row: *row} }
		}
	}
	return m, nil
}

// selectableCount is the number of selectable rows: the pinned create strip
// plus every listed session.
func (m SessionBrowserModel) selectableCount() int { return len(m.Rows) + 1 }

// createSelected reports whether the pinned "+ New session" strip is selected.
func (m SessionBrowserModel) createSelected() bool { return m.Selected == 0 }

// createDirectory is the folder a new session starts in: the directory the
// current scope lists, falling back to the attached session's directory for
// the current and all scopes.
func (m SessionBrowserModel) createDirectory() string {
	directory := m.ScopeDirectory()
	switch directory {
	case SessionBrowserScopeCurrent, SessionBrowserScopeAll:
		return m.CurrentDirectory
	default:
		return directory
	}
}

// selectedRow returns the session row Selected points at, or nil when the
// create strip (or an index out of range) is selected.
func (m SessionBrowserModel) selectedRow() *SessionBrowserRow {
	if m.Selected < 1 || m.Selected > len(m.Rows) {
		return nil
	}
	return &m.Rows[m.Selected-1]
}

func matchingBrowserRow(rows []SessionBrowserRow, id string) *SessionBrowserRow {
	for index := range rows {
		if rows[index].ID == id {
			return &rows[index]
		}
	}
	return nil
}

func browserRowIndex(rows []SessionBrowserRow, id string) int {
	for index := range rows {
		if rows[index].ID == id {
			return index
		}
	}
	return 0
}

// View renders the popup: a scope header, the pinned "+ New session" strip,
// one row per session with its state badge, updated_at, and title, and the key
// hints (plus any status line). The create strip is selectable row 0.
func (m SessionBrowserModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 68
	}
	inner := width
	if width >= sessionBrowserHorizontalPadding*2+1 {
		inner = width - sessionBrowserHorizontalPadding*2
	}
	total := m.selectableCount()
	showHeader := true
	showFooter := true
	showEmptyLine := len(m.Rows) == 0
	visible := total
	if m.Height > 0 {
		switch m.Height {
		case 1:
			showHeader = false
			showFooter = false
			showEmptyLine = false
			visible = 1
		case 2:
			showFooter = false
			showEmptyLine = false
			visible = 1
		case 3:
			showEmptyLine = false
			visible = 1
		default:
			bodyBudget := m.Height - 2
			if len(m.Rows) == 0 {
				visible = 1
				showEmptyLine = bodyBudget >= 2
			} else {
				visible = min(total, bodyBudget)
			}
		}
	}
	start := 0
	if visible < total {
		selected := min(max(0, m.Selected), total-1)
		start = min(selected, max(0, total-visible))
	}
	end := min(total, start+visible)

	lines := make([]string, 0, visible+3)
	if showHeader {
		header := fmt.Sprintf("Sessions — %s", m.ScopeLabel())
		if m.TitleOverride != "" {
			header = m.TitleOverride
		}
		if m.Loading {
			header += "  (loading…)"
		}
		lines = append(lines, browserStyledRow(header, width, browserHeaderStyle()))
	}
	now := m.currentTime()
	spinGlyph := m.spinnerGlyph()
	for index := start; index < end; index++ {
		if index == 0 {
			lines = append(lines, browserStyledRow(renderSessionBrowserCreateRow(m.createDirectory(), inner), width, browserStripStyle(m.createSelected())))
			continue
		}
		lines = append(lines, renderStyledSessionBrowserRow(m.Rows[index-1], width, index == m.Selected, spinGlyph, now))
	}
	if showEmptyLine {
		lines = append(lines, browserStyledRow("no sessions", width, browserRowStyle(false)))
	}
	if showFooter {
		enterHint := "enter attach"
		if m.createSelected() {
			enterHint = "enter create"
		}
		var footer string
		switch {
		case m.BackToDir:
			footer = fmt.Sprintf("n new · %s · v view · d delete · tab scope · esc back", enterHint)
		case m.Required:
			footer = fmt.Sprintf("n new · %s · v view · tab scope · ctrl+c quit", enterHint)
		default:
			footer = fmt.Sprintf("n new · %s · v view · d delete · tab scope · esc close", enterHint)
		}
		if m.Status != "" {
			footer = m.Status
		}
		lines = append(lines, browserStyledRow(footer, width, browserFooterStyle()))
	}
	return strings.Join(lines, "\n")
}

// sessionBrowserStripKey is the shortcut hint rendered inside the create strip.
const sessionBrowserStripKey = "[n]"

// renderSessionBrowserCreateRow lays out the pinned create strip: the "+ New
// session" label with its shortcut, then the folder a new session starts in.
func renderSessionBrowserCreateRow(directory string, width int) string {
	left := "+ New session  " + sessionBrowserStripKey
	dir := directory
	if dir == "" {
		dir = "."
	}
	dir = ansi.Truncate(dir, max(1, width-ansi.StringWidth(left)-1), "")
	gap := max(1, width-ansi.StringWidth(left)-ansi.StringWidth(dir))
	return left + strings.Repeat(" ", gap) + dir
}

// browserStripStyle tints the create strip: a dark teal fill that brightens
// while the strip is the selected row.
func browserStripStyle(selected bool) lipgloss.Style {
	background := lipgloss.Color("#0F3B33")
	if selected {
		background = lipgloss.Color("#1A5C4F")
	}
	return lipgloss.NewStyle().Background(background).Foreground(lipgloss.Color("#5EEAD4")).Bold(selected)
}

func sessionBrowserRowLabel(row SessionBrowserRow) string {
	label := row.Title
	if label == "" {
		label = row.Preview
	}
	if label == "" {
		label = row.ID
	}
	return ansi.Truncate(label, 24, "")
}

// formatSessionBrowserTimestamp formats a session's UpdatedAt relative to now
// in now's local timezone using calendar-day boundaries (DST-safe):
//   - Today HH:MM
//   - Yesterday HH:MM
//   - N days ago HH:MM (for 2..10 days)
//   - YYYY-MM-DD HH:MM (for >10 days or future timestamps)
func formatSessionBrowserTimestamp(ts, now time.Time) string {
	if ts.IsZero() {
		return ""
	}
	tsLocal := ts.In(now.Location())
	nowY, nowM, nowD := now.Date()
	tsY, tsM, tsD := tsLocal.Date()
	todayUTC := time.Date(nowY, nowM, nowD, 0, 0, 0, 0, time.UTC)
	tsDayUTC := time.Date(tsY, tsM, tsD, 0, 0, 0, 0, time.UTC)
	days := int(todayUTC.Sub(tsDayUTC) / (24 * time.Hour))
	clock := tsLocal.Format("15:04")
	switch {
	case days == 0:
		return "Today " + clock
	case days == 1:
		return "Yesterday " + clock
	case days >= 2 && days <= 10:
		return fmt.Sprintf("%d days ago %s", days, clock)
	default:
		return tsLocal.Format("2006-01-02 15:04")
	}
}

func sessionBrowserDescription(row SessionBrowserRow) string {
	desc := row.Title
	if desc == "" {
		desc = row.Preview
	}
	if desc == "" {
		desc = row.ID
	}
	desc = strings.ReplaceAll(desc, "\r\n", " ")
	desc = strings.ReplaceAll(desc, "\n", " ")
	desc = strings.ReplaceAll(desc, "\t", " ")
	return strings.TrimSpace(desc)
}

// renderStyledSessionBrowserRow lays out one session row at exact popup width:
// a single leading status indicator (spinner for running, ● for unread, ○ for
// read), the session description truncated with "…" as needed, and the
// right-aligned relative date & time always kept visible.
func renderStyledSessionBrowserRow(row SessionBrowserRow, width int, selected bool, spinGlyph string, now time.Time) string {
	pad := ""
	inner := width
	if width >= sessionBrowserHorizontalPadding*2+1 {
		inner = width - sessionBrowserHorizontalPadding*2
		pad = strings.Repeat(" ", sessionBrowserHorizontalPadding)
	}

	bg := lipgloss.Color("#1C1E24")
	fg := lipgloss.Color("#E2E8F0")
	tsFg := lipgloss.Color("#94A3B8")
	glyphFg := lipgloss.Color("#64748B")
	if selected {
		bg = lipgloss.Color("#E2E8F0")
		fg = lipgloss.Color("#0F172A")
		tsFg = lipgloss.Color("#334155")
		glyphFg = lipgloss.Color("#0F172A")
	}

	glyph := "○"
	switch {
	case row.State == "running":
		glyph = spinGlyph
		if !selected {
			glyphFg = lipgloss.Color("#5EEAD4")
		}
	case row.Unread:
		glyph = "●"
		if !selected {
			glyphFg = lipgloss.Color("#5EEAD4")
		}
	}

	baseStyle := lipgloss.NewStyle().Background(bg).Foreground(fg).Bold(selected)
	glyphStyle := lipgloss.NewStyle().Background(bg).Foreground(glyphFg).Bold(selected || row.State == "running" || row.Unread)
	tsStyle := lipgloss.NewStyle().Background(bg).Foreground(tsFg).Bold(selected)

	tsText := formatSessionBrowserTimestamp(row.UpdatedAt, now)
	desc := sessionBrowserDescription(row)

	glyphWidth := ansi.StringWidth(glyph)
	tsWidth := ansi.StringWidth(tsText)

	if tsText != "" {
		// Always keep the timestamp visible when it fits; shrink description with "…".
		if inner <= glyphWidth+1+tsWidth {
			if inner <= tsWidth {
				return baseStyle.Render(pad) + tsStyle.Render(ansi.Truncate(tsText, inner, "")) + baseStyle.Render(pad)
			}
			// Show glyph + minimal padding + timestamp (no room for description).
			gap := inner - glyphWidth - tsWidth
			return baseStyle.Render(pad) + glyphStyle.Render(glyph) + baseStyle.Render(strings.Repeat(" ", gap)) + tsStyle.Render(tsText) + baseStyle.Render(pad)
		}
		minGap := 2
		if inner-glyphWidth-1-tsWidth < minGap+1 {
			minGap = 1
		}
		maxDesc := inner - glyphWidth - 1 - tsWidth - minGap
		if ansi.StringWidth(desc) > maxDesc {
			desc = ansi.Truncate(desc, maxDesc, "…")
		}
		gap := max(minGap, inner-glyphWidth-1-ansi.StringWidth(desc)-tsWidth)
		return baseStyle.Render(pad) +
			glyphStyle.Render(glyph) +
			baseStyle.Render(" "+desc+strings.Repeat(" ", gap)) +
			tsStyle.Render(tsText) +
			baseStyle.Render(pad)
	}

	maxDesc := max(0, inner-glyphWidth-1)
	if ansi.StringWidth(desc) > maxDesc {
		desc = ansi.Truncate(desc, maxDesc, "…")
	}
	trail := max(0, inner-glyphWidth-1-ansi.StringWidth(desc))
	return baseStyle.Render(pad) +
		glyphStyle.Render(glyph) +
		baseStyle.Render(" "+desc+strings.Repeat(" ", trail)) +
		baseStyle.Render(pad)
}

func browserHeaderStyle() lipgloss.Style {
	return lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Foreground(lipgloss.Color("#94A3B8")).Bold(true)
}

func browserRowStyle(selected bool) lipgloss.Style {
	background := lipgloss.Color("#1C1E24")
	foreground := lipgloss.Color("#E2E8F0")
	if selected {
		background = lipgloss.Color("#E2E8F0")
		foreground = lipgloss.Color("#0F172A")
	}
	return lipgloss.NewStyle().Background(background).Foreground(foreground).Bold(selected)
}

func browserFooterStyle() lipgloss.Style {
	return lipgloss.NewStyle().Background(lipgloss.Color("#1C1E24")).Foreground(lipgloss.Color("#94A3B8"))
}

// browserStyledRow renders one padded popup line at the popup's width.
func browserStyledRow(text string, width int, style lipgloss.Style) string {
	prefix := ""
	rowWidth := width
	if width >= sessionBrowserHorizontalPadding*2+1 {
		rowWidth = width - sessionBrowserHorizontalPadding*2
		prefix = strings.Repeat(" ", sessionBrowserHorizontalPadding)
	}
	text = ansi.Truncate(text, rowWidth, "")
	return style.Render(prefix + text + strings.Repeat(" ", max(0, rowWidth-ansi.StringWidth(text))) + prefix)
}
