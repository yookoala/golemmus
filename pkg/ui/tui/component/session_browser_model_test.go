package component

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// browserTestClient is the fake hub listing surface the session browser drives.
type browserTestClient struct {
	rows        map[string][]SessionBrowserRow
	directories []string
	listCalls   []string
}

func (c *browserTestClient) SessionsList(directory string) ([]SessionBrowserRow, error) {
	c.listCalls = append(c.listCalls, directory)
	return c.rows[directory], nil
}

func (c *browserTestClient) SessionsDirectories() ([]string, error) {
	return c.directories, nil
}

func browserRow(id, directory, title, state string, live bool) SessionBrowserRow {
	return SessionBrowserRow{
		ID: id, Directory: directory, Title: title, Preview: "preview of " + title,
		State: state, Live: live, UpdatedAt: time.Date(2026, 11, 30, 9, 15, 0, 0, time.UTC),
	}
}

func sendBrowserKey(t *testing.T, m SessionBrowserModel, key string) (SessionBrowserModel, tea.Cmd) {
	t.Helper()
	msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	switch key {
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEscape}
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "up":
		msg = tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		msg = tea.KeyMsg{Type: tea.KeyDown}
	case "tab":
		msg = tea.KeyMsg{Type: tea.KeyTab}
	case "shift+tab":
		msg = tea.KeyMsg{Type: tea.KeyShiftTab}
	}
	return m.Update(msg)
}

// runBrowserCmd runs a browser command and returns the message it produced.
func runBrowserCmd(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("the browser produced no command")
	}
	return cmd()
}

// TestSessionBrowserFlow drives the whole browser against a fake hub listing:
// initial load, list rendering with live/detached badges, the directory
// selector cycle (current → each directory → all), closed-versus-live attach
// dispatch, the busy-to-view offer, and close.
func TestSessionBrowserFlow(t *testing.T) {
	dirA := "/work/a"
	dirB := "/work/b"
	attachedRow := browserRow("session-attached", dirA, "attached work", "attached", true)
	runningRow := browserRow("session-running", dirB, "running work", "running", true)
	idleRow := browserRow("session-idle", dirB, "idle work", "idle", false)
	client := &browserTestClient{
		rows: map[string][]SessionBrowserRow{
			SessionBrowserScopeCurrent: {attachedRow},
			dirA:                       {attachedRow},
			dirB:                       {runningRow, idleRow},
			SessionBrowserScopeAll:     {attachedRow, runningRow, idleRow},
		},
		directories: []string{dirA, dirB},
	}

	m := NewSessionBrowserModel(client, dirA)
	if m.ScopeDirectory() != SessionBrowserScopeCurrent {
		t.Fatalf("initial scope = %q, want the current-session scope", m.ScopeDirectory())
	}
	cmd := m.Init()
	if cmd == nil {
		t.Fatal("the browser did not ask for its first listing")
	}
	result := runBrowserCmd(t, cmd)
	rowsMsg, ok := result.(SessionBrowserRowsMsg)
	if !ok {
		t.Fatalf("first listing produced %T, want SessionBrowserRowsMsg", result)
	}
	if rowsMsg.Directory != SessionBrowserScopeCurrent || len(client.listCalls) != 1 {
		t.Fatalf("first listing = %+v (calls %v), want the current scope", rowsMsg, client.listCalls)
	}
	m, _ = m.Update(rowsMsg)
	view := m.View()
	if !strings.Contains(view, "[attached]") || !strings.Contains(view, "attached work") {
		t.Fatalf("browser view omits the attached session row:\n%s", view)
	}
	if strings.Contains(view, "idle work") {
		t.Fatalf("the current-scope listing leaked another directory's rows:\n%s", view)
	}

	// The selector cycles current → each directory → all → current.
	type scopeStep struct {
		scope string
		calls int
		badge string
	}
	steps := []scopeStep{
		{dirA, 2, ""},
		{dirB, 3, "[running]"},
		{SessionBrowserScopeAll, 4, "[idle]"},
		{SessionBrowserScopeCurrent, 5, "[attached]"},
	}
	for index, step := range steps {
		m, cmd = sendBrowserKey(t, m, "tab")
		if m.ScopeDirectory() != step.scope {
			t.Fatalf("scope after %d cycles = %q, want %q", index+1, m.ScopeDirectory(), step.scope)
		}
		result = runBrowserCmd(t, cmd)
		rowsMsg, ok = result.(SessionBrowserRowsMsg)
		if !ok || rowsMsg.Directory != step.scope {
			t.Fatalf("cycle %d listing = %+v, want the %s scope", index+1, result, step.scope)
		}
		if len(client.listCalls) != step.calls {
			t.Fatalf("listing calls = %v, want %d by now", client.listCalls, step.calls)
		}
		m, _ = m.Update(rowsMsg)
		view = m.View()
		if step.badge != "" && !strings.Contains(view, step.badge) {
			t.Fatalf("the %s listing omits the %s badge:\n%s", step.scope, step.badge, view)
		}
	}
	if !strings.Contains(view, "2026-11-30") {
		t.Fatalf("listing omits the updated_at column:\n%s", view)
	}

	// Back to the all scope, which holds both a closed and a live row.
	for m.ScopeDirectory() != SessionBrowserScopeAll {
		m, cmd = sendBrowserKey(t, m, "tab")
		result = runBrowserCmd(t, cmd)
		rowsMsg, ok = result.(SessionBrowserRowsMsg)
		if !ok {
			t.Fatalf("scope reload produced %T, want SessionBrowserRowsMsg", result)
		}
		m, _ = m.Update(rowsMsg)
	}

	// Enter on an idle row dispatches the idle-row attach.
	selectBrowserRow(t, &m, idleRow.ID)
	m, cmd = sendBrowserKey(t, m, "enter")
	attachMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserAttachMsg)
	if !ok {
		t.Fatal("enter on an idle row did not dispatch an attach")
	}
	if attachMsg.Row.ID != idleRow.ID || attachMsg.Row.Live {
		t.Fatalf("idle-row attach dispatch = %+v, want the idle row", attachMsg.Row)
	}

	// Enter on an attached row dispatches the same attach message shape; the caller
	// resolves live joins, and a refused one comes back as busy.
	selectBrowserRow(t, &m, attachedRow.ID)
	m, cmd = sendBrowserKey(t, m, "enter")
	attachMsg, ok = runBrowserCmd(t, cmd).(SessionBrowserAttachMsg)
	if !ok || attachMsg.Row.ID != attachedRow.ID || !attachMsg.Row.Live {
		t.Fatalf("attached-row attach dispatch = %+v, want the attached row", attachMsg.Row)
	}
	m, _ = m.Update(SessionBrowserBusyMsg{SessionID: attachedRow.ID})
	view = m.View()
	if !strings.Contains(view, "busy") || !strings.Contains(view, "view") {
		t.Fatalf("busy attach did not offer the viewer role:\n%s", view)
	}
	m, cmd = sendBrowserKey(t, m, "enter")
	viewMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserViewMsg)
	if !ok || viewMsg.Row.ID != attachedRow.ID {
		t.Fatalf("busy attach follow-up = %+v, want the viewer offer", viewMsg)
	}

	// esc closes.
	m, cmd = sendBrowserKey(t, m, "esc")
	if _, ok := runBrowserCmd(t, cmd).(SessionBrowserCloseMsg); !ok {
		t.Fatal("esc did not close the browser")
	}
}

func TestSessionBrowserDeleteConfirmation(t *testing.T) {
	dirA := "/work/a"
	runningRow := browserRow("session-running", dirA, "running work", "running", true)
	attachedRow := browserRow("session-attached", dirA, "attached work", "attached", true)
	idleRow := browserRow("session-idle", dirA, "old work", "idle", false)
	client := &browserTestClient{
		rows: map[string][]SessionBrowserRow{
			SessionBrowserScopeCurrent: {runningRow, attachedRow, idleRow},
		},
		directories: []string{dirA},
	}
	m := NewSessionBrowserModel(client, dirA)
	m, _ = m.Update(runBrowserCmd(t, m.Init()))

	// Pressing d on a running or attached row refuses to delete and does not enter confirmation.
	var cmd tea.Cmd
	for _, active := range []SessionBrowserRow{runningRow, attachedRow} {
		selectBrowserRow(t, &m, active.ID)
		m, cmd = sendBrowserKey(t, m, "d")
		if cmd != nil {
			t.Fatalf("deleting an active row (%s) emitted a command: %v", active.State, cmd)
		}
		if m.ConfirmDelete != nil {
			t.Fatalf("active row (%s) entered ConfirmDelete: %+v", active.State, m.ConfirmDelete)
		}
		if m.Status != "cannot delete an active session" {
			t.Fatalf("active delete status (%s) = %q, want %q", active.State, m.Status, "cannot delete an active session")
		}
	}

	// Pressing d on an idle row opens inline confirmation; n/esc cancels.
	selectBrowserRow(t, &m, idleRow.ID)
	m, cmd = sendBrowserKey(t, m, "d")
	if cmd != nil {
		t.Fatalf("opening delete confirmation emitted a command: %v", cmd)
	}
	if m.ConfirmDelete == nil || m.ConfirmDelete.ID != idleRow.ID {
		t.Fatalf("ConfirmDelete = %+v, want %s", m.ConfirmDelete, idleRow.ID)
	}
	if !strings.Contains(m.View(), "confirm") {
		t.Fatalf("confirmation prompt missing from view:\n%s", m.View())
	}
	m, cmd = sendBrowserKey(t, m, "n")
	if cmd != nil || m.ConfirmDelete != nil || m.Status != "" {
		t.Fatalf("canceling delete left state: cmd=%v confirm=%+v status=%q", cmd, m.ConfirmDelete, m.Status)
	}

	// Confirming with y emits SessionBrowserDeleteMsg for that row.
	m, _ = sendBrowserKey(t, m, "backspace")
	if m.ConfirmDelete == nil || m.ConfirmDelete.ID != idleRow.ID {
		t.Fatalf("backspace did not open ConfirmDelete: %+v", m.ConfirmDelete)
	}
	m, cmd = sendBrowserKey(t, m, "y")
	deleteMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserDeleteMsg)
	if !ok || deleteMsg.Row.ID != idleRow.ID {
		t.Fatalf("confirm delete msg = %#v, want SessionBrowserDeleteMsg for %s", deleteMsg, idleRow.ID)
	}
	if m.ConfirmDelete != nil {
		t.Fatalf("ConfirmDelete was not cleared after confirmation: %+v", m.ConfirmDelete)
	}
}

// TestSessionBrowserStaleListingIgnored pins that a listing that comes back for
// a scope the browser has since left behind does not replace the current rows.
func TestSessionBrowserStaleListingIgnored(t *testing.T) {
	dirA := "/work/a"
	client := &browserTestClient{
		rows: map[string][]SessionBrowserRow{
			SessionBrowserScopeCurrent: {browserRow("session-attached", dirA, "attached session", "attached", true)},
			SessionBrowserScopeAll:     {browserRow("session-other", "/work/z", "other session", "idle", false)},
		},
		directories: []string{dirA, "/work/z"},
	}
	m := NewSessionBrowserModel(client, dirA)
	// The first listing request is 1; a reply stamped for an older request is a
	// leftover from a scope the browser already moved on from.
	var cmd tea.Cmd
	m, cmd = sendBrowserKey(t, m, "tab")
	current := runBrowserCmd(t, cmd).(SessionBrowserRowsMsg)
	m, _ = m.Update(SessionBrowserRowsMsg{Request: 1, Directory: SessionBrowserScopeAll, Rows: client.rows[SessionBrowserScopeAll]})
	m, _ = m.Update(SessionBrowserRowsMsg{Request: current.Request - 1, Directory: SessionBrowserScopeCurrent, Rows: client.rows[SessionBrowserScopeCurrent]})
	if len(m.Rows) != 1 {
		t.Fatalf("rows after stale replies = %+v, want the pending request's rows only", m.Rows)
	}
	m, _ = m.Update(SessionBrowserRowsMsg{Request: current.Request, Directory: current.Directory, Rows: client.rows[SessionBrowserScopeAll]})
	if len(m.Rows) != 1 || m.Rows[0].ID != "session-other" {
		t.Fatalf("rows after the matching reply = %+v, want the all-scope rows", m.Rows)
	}
	m, _ = m.Update(SessionBrowserRowsMsg{Request: current.Request, Directory: current.Directory, Error: errBrowserTest})
	if !strings.Contains(m.View(), "listing failed") {
		t.Fatalf("a failed listing is not reported:\n%s", m.View())
	}
}

// TestSessionBrowserCreateStrip drives the pinned create strip: it renders
// above the sessions carrying the browsed folder, both the n key and Enter on
// the strip dispatch a create for that folder, and navigation wraps through
// the strip.
func TestSessionBrowserCreateStrip(t *testing.T) {
	dirA := "/work/a"
	attachedRow := browserRow("session-attached", dirA, "attached session", "attached", true)
	client := &browserTestClient{
		rows:        map[string][]SessionBrowserRow{SessionBrowserScopeCurrent: {attachedRow}},
		directories: []string{dirA},
	}
	m := NewSessionBrowserModel(client, dirA)
	m, _ = m.Update(runBrowserCmd(t, m.Init()))

	view := m.View()
	if !strings.Contains(view, "+ New session") {
		t.Fatalf("create strip missing from view:\n%s", view)
	}
	if !strings.Contains(view, dirA) {
		t.Fatalf("create strip omits the target folder:\n%s", view)
	}

	// n dispatches a create for the browsed folder from anywhere in the list.
	_, cmd := sendBrowserKey(t, m, "n")
	createMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserCreateMsg)
	if !ok || createMsg.Directory != dirA {
		t.Fatalf("n dispatch = %#v, want a create for %q", createMsg, dirA)
	}

	// Enter on the strip (row 0) dispatches the same create.
	m.Selected = 0
	_, cmd = sendBrowserKey(t, m, "enter")
	createMsg, ok = runBrowserCmd(t, cmd).(SessionBrowserCreateMsg)
	if !ok || createMsg.Directory != dirA {
		t.Fatalf("enter-on-strip dispatch = %#v, want a create for %q", createMsg, dirA)
	}

	// Up from the first session lands on the strip; down wraps back to it.
	selectBrowserRow(t, &m, attachedRow.ID)
	m, _ = sendBrowserKey(t, m, "up")
	if !m.createSelected() {
		t.Fatalf("up from the first session selected row %d, want the strip", m.Selected)
	}
	m, _ = sendBrowserKey(t, m, "down")
	if row := m.selectedRow(); row == nil || row.ID != attachedRow.ID {
		t.Fatalf("down from the strip selected %+v, want the attached row", m.selectedRow())
	}

	// The footer advertises the create action while the strip is selected and
	// the attach action otherwise.
	m.Selected = 0
	if view := m.View(); !strings.Contains(view, "enter create") {
		t.Fatalf("footer on the strip omits the create hint:\n%s", view)
	}
	m.Selected = 1
	if view := m.View(); !strings.Contains(view, "enter attach") {
		t.Fatalf("footer on a session row omits the attach hint:\n%s", view)
	}
}

// TestSessionBrowserNavigationWrapAndScopeDirectory pins the navigation wrap
// across the strip and the create directory per scope: a directory scope
// creates in that directory, and the all scope falls back to the attached one.
func TestSessionBrowserNavigationWrapAndScopeDirectory(t *testing.T) {
	dirA, dirB := "/work/a", "/work/b"
	rows := []SessionBrowserRow{
		browserRow("row-a", dirA, "row a", "idle", false),
		browserRow("row-b", dirB, "row b", "idle", false),
	}
	client := &browserTestClient{
		rows:        map[string][]SessionBrowserRow{dirA: rows},
		directories: []string{dirA, dirB},
	}
	m := NewSessionBrowserModel(client, dirA)
	m, _ = m.Update(SessionBrowserRowsMsg{Request: 1, Directory: SessionBrowserScopeCurrent, Rows: rows, Directories: []string{dirA, dirB}})

	// Scopes are now current, dirA, dirB, all.
	if got := m.createDirectory(); got != dirA {
		t.Fatalf("current scope create directory = %q, want %q", got, dirA)
	}
	m, _ = sendBrowserKey(t, m, "tab") // dirA
	if got := m.createDirectory(); got != dirA {
		t.Fatalf("dirA scope create directory = %q, want %q", got, dirA)
	}
	m, _ = sendBrowserKey(t, m, "tab") // dirB
	if got := m.createDirectory(); got != dirB {
		t.Fatalf("dirB scope create directory = %q, want %q", got, dirB)
	}
	m, _ = sendBrowserKey(t, m, "tab") // all
	if got := m.createDirectory(); got != dirA {
		t.Fatalf("all scope create directory = %q, want the attached %q", got, dirA)
	}

	// With two sessions, down from the last wraps back to the strip and up
	// from the strip returns to the last row.
	selectBrowserRow(t, &m, "row-b")
	m, _ = sendBrowserKey(t, m, "down")
	if !m.createSelected() {
		t.Fatalf("down from the last session selected row %d, want the strip", m.Selected)
	}
	m, _ = sendBrowserKey(t, m, "up")
	if row := m.selectedRow(); row == nil || row.ID != "row-b" {
		t.Fatalf("up from the strip selected %+v, want the last row", m.selectedRow())
	}
}

var errBrowserTest = browserTestError("listing failed")

type browserTestError string

func (e browserTestError) Error() string { return string(e) }

// selectBrowserRow selects one listed row; the create strip occupies row 0.
func selectBrowserRow(t *testing.T, m *SessionBrowserModel, id string) {
	t.Helper()
	for index := range m.Rows {
		if m.Rows[index].ID == id {
			m.Selected = index + 1
			return
		}
	}
	t.Fatalf("the browser does not list row %s: %+v", id, m.Rows)
}

func TestSessionBrowserModelStrictHeightCap(t *testing.T) {
	empty := NewSessionBrowserModel(nil, "/work/a")
	empty.Width = 60
	for _, h := range []int{1, 2, 3, 4, 6} {
		empty.Height = h
		lines := strings.Split(empty.View(), "\n")
		if len(lines) > h {
			t.Fatalf("empty browser Height=%d emitted %d lines > %d:\n%s", h, len(lines), h, empty.View())
		}
		if !strings.Contains(empty.View(), "+ New session") {
			t.Fatalf("empty browser Height=%d hid + New session strip:\n%s", h, empty.View())
		}
	}

	populated := NewSessionBrowserModel(nil, "/work/a")
	populated.Width = 60
	populated.Rows = []SessionBrowserRow{
		browserRow("s1", "/work/a", "first", "idle", false),
		browserRow("s2", "/work/a", "second", "idle", false),
		browserRow("s3", "/work/a", "third", "idle", false),
		browserRow("s4", "/work/a", "fourth", "idle", false),
	}
	populated.Selected = 3 // "third"
	for _, h := range []int{1, 2, 3, 4, 6} {
		populated.Height = h
		view := populated.View()
		lines := strings.Split(view, "\n")
		if len(lines) > h {
			t.Fatalf("populated browser Height=%d emitted %d lines > %d:\n%s", h, len(lines), h, view)
		}
		if !strings.Contains(view, "third") {
			t.Fatalf("populated browser Height=%d hid selected row 'third':\n%s", h, view)
		}
	}
}
