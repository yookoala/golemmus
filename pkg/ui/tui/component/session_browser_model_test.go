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
	liveRow := browserRow("session-live", dirA, "live session", "live", true)
	detachedRow := browserRow("session-detached", dirB, "detached session", "detached", true)
	closedRow := browserRow("session-closed", dirB, "closed session", "closed", false)
	client := &browserTestClient{
		rows: map[string][]SessionBrowserRow{
			SessionBrowserScopeCurrent: {liveRow},
			dirA:                       {liveRow},
			dirB:                       {detachedRow, closedRow},
			SessionBrowserScopeAll:     {liveRow, detachedRow, closedRow},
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
	if !strings.Contains(view, "[live]") || !strings.Contains(view, "live session") {
		t.Fatalf("browser view omits the live session row:\n%s", view)
	}
	if strings.Contains(view, "closed session") {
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
		{dirB, 3, "[detached]"},
		{SessionBrowserScopeAll, 4, "[closed]"},
		{SessionBrowserScopeCurrent, 5, "[live]"},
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

	// Enter on a closed row dispatches the closed-row (restore) attach.
	selectBrowserRow(t, &m, closedRow.ID)
	m, cmd = sendBrowserKey(t, m, "enter")
	attachMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserAttachMsg)
	if !ok {
		t.Fatal("enter on a closed row did not dispatch an attach")
	}
	if attachMsg.Row.ID != closedRow.ID || attachMsg.Row.Live {
		t.Fatalf("closed-row attach dispatch = %+v, want the closed row", attachMsg.Row)
	}

	// Enter on a live row dispatches the same attach message shape; the caller
	// resolves live joins, and a refused one comes back as busy.
	selectBrowserRow(t, &m, liveRow.ID)
	m, cmd = sendBrowserKey(t, m, "enter")
	attachMsg, ok = runBrowserCmd(t, cmd).(SessionBrowserAttachMsg)
	if !ok || attachMsg.Row.ID != liveRow.ID || !attachMsg.Row.Live {
		t.Fatalf("live-row attach dispatch = %+v, want the live row", attachMsg.Row)
	}
	m, _ = m.Update(SessionBrowserBusyMsg{SessionID: liveRow.ID})
	view = m.View()
	if !strings.Contains(view, "busy") || !strings.Contains(view, "view") {
		t.Fatalf("busy attach did not offer the viewer role:\n%s", view)
	}
	m, cmd = sendBrowserKey(t, m, "enter")
	viewMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserViewMsg)
	if !ok || viewMsg.Row.ID != liveRow.ID {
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
	liveRow := browserRow("session-live", dirA, "live work", "live", true)
	closedRow := browserRow("session-closed", dirA, "old work", "closed", false)
	client := &browserTestClient{
		rows: map[string][]SessionBrowserRow{
			SessionBrowserScopeCurrent: {liveRow, closedRow},
		},
		directories: []string{dirA},
	}
	m := NewSessionBrowserModel(client, dirA)
	m, _ = m.Update(runBrowserCmd(t, m.Init()))

	// Pressing d on a live row refuses to delete and does not enter confirmation.
	selectBrowserRow(t, &m, liveRow.ID)
	var cmd tea.Cmd
	m, cmd = sendBrowserKey(t, m, "d")
	if cmd != nil {
		t.Fatalf("deleting a live row emitted a command: %v", cmd)
	}
	if m.ConfirmDelete != nil {
		t.Fatalf("live row entered ConfirmDelete: %+v", m.ConfirmDelete)
	}
	if !strings.Contains(m.Status, "cannot delete a live session") {
		t.Fatalf("live delete status = %q, want refusal message", m.Status)
	}

	// Pressing d on a closed row opens inline confirmation; n/esc cancels.
	selectBrowserRow(t, &m, closedRow.ID)
	m, cmd = sendBrowserKey(t, m, "d")
	if cmd != nil {
		t.Fatalf("opening delete confirmation emitted a command: %v", cmd)
	}
	if m.ConfirmDelete == nil || m.ConfirmDelete.ID != closedRow.ID {
		t.Fatalf("ConfirmDelete = %+v, want %s", m.ConfirmDelete, closedRow.ID)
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
	if m.ConfirmDelete == nil || m.ConfirmDelete.ID != closedRow.ID {
		t.Fatalf("backspace did not open ConfirmDelete: %+v", m.ConfirmDelete)
	}
	m, cmd = sendBrowserKey(t, m, "y")
	deleteMsg, ok := runBrowserCmd(t, cmd).(SessionBrowserDeleteMsg)
	if !ok || deleteMsg.Row.ID != closedRow.ID {
		t.Fatalf("confirm delete msg = %#v, want SessionBrowserDeleteMsg for %s", deleteMsg, closedRow.ID)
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
			SessionBrowserScopeCurrent: {browserRow("session-live", dirA, "live session", "live", true)},
			SessionBrowserScopeAll:     {browserRow("session-other", "/work/z", "other session", "closed", false)},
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

var errBrowserTest = browserTestError("listing failed")

type browserTestError string

func (e browserTestError) Error() string { return string(e) }

// selectBrowserRow selects one listed row.
func selectBrowserRow(t *testing.T, m *SessionBrowserModel, id string) {
	t.Helper()
	for index := range m.Rows {
		if m.Rows[index].ID == id {
			m.Selected = index
			return
		}
	}
	t.Fatalf("the browser does not list row %s: %+v", id, m.Rows)
}
