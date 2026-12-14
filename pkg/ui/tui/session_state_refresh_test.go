package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// listingCountingBrowserClient counts sessions_list calls on top of the
// browser-flow fake so the live-refresh path can be pinned to make none.
type listingCountingBrowserClient struct {
	*browserFlowTestClient
	listCalls int
}

func (c *listingCountingBrowserClient) SessionsList(directory string) ([]component.SessionBrowserRow, error) {
	c.listCalls++
	return c.browserFlowTestClient.SessionsList(directory)
}

func browserRefreshRow(t *testing.T, m BasicStateModel, id string) component.SessionBrowserRow {
	t.Helper()
	for _, row := range m.SessionBrowser.Rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("browser rows = %+v, want a row for %s", m.SessionBrowser.Rows, id)
	return component.SessionBrowserRow{}
}

// TestBrowserRowsRefreshFromSessionState pins F6: while the session browser is
// open, hub session_state notifications mutate the matching row in place
// (badge state + live flag) with no re-list RPC.
func TestBrowserRowsRefreshFromSessionState(t *testing.T) {
	client := &listingCountingBrowserClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true
	model.ViewWidth, model.ViewHeight = 120, 40

	opened, loadCmd := model.openSessionBrowser()
	model = opened
	if loadCmd == nil {
		t.Fatal("opening the browser emitted no listing command")
	}
	model = feedBrowserListing(t, model, loadCmd)
	// The browser opens on the current scope, which lists the single row the
	// hub holds in this directory.
	if len(model.SessionBrowser.Rows) != 1 || client.listCalls != 1 {
		t.Fatalf("browser rows = %+v after %d list calls, want the listed row from one request",
			model.SessionBrowser.Rows, client.listCalls)
	}
	if row := browserRefreshRow(t, model, "row-a"); !row.Live || row.State != wire.SessionStateAttached {
		t.Fatalf("listed row-a = %+v, want attached", row)
	}

	// The hub runtime behind row-a starts running: the open row follows it.
	updated, _ := model.Update(hubSessionStateMsg{SessionID: "row-a", Role: "controller", State: wire.SessionStateRunning})
	model = updated.(BasicStateModel)
	if row := browserRefreshRow(t, model, "row-a"); row.State != wire.SessionStateRunning || !row.Live {
		t.Fatalf("row-a after running = %+v, want state=running live=true", row)
	}

	// Set a stale Busy offer on row-a, then transition to idle with Unread=true:
	// the open row flips to idle (Live=false, Unread=true), clears Busy, and
	// does NOT set a detached warning.
	busyRow := browserRefreshRow(t, model, "row-a")
	model.SessionBrowser.Busy = &busyRow
	updated, _ = model.Update(hubSessionStateMsg{SessionID: "row-a", State: wire.SessionStateIdle, Unread: true})
	model = updated.(BasicStateModel)
	if row := browserRefreshRow(t, model, "row-a"); row.State != wire.SessionStateIdle || row.Live || !row.Unread {
		t.Fatalf("row-a after idle+unread = %+v, want state=idle live=false unread=true", row)
	}
	if model.SessionBrowser.Busy != nil {
		t.Fatalf("stale Busy offer not cleared on idle: %+v", model.SessionBrowser.Busy)
	}
	if model.SessionError != "" {
		t.Fatalf("SessionError = %q after idle state notification, want empty (no detached warning)", model.SessionError)
	}

	// A notification for a session the browser does not list stays harmless,
	// and none of the refreshes re-ran the listing.
	updated, _ = model.Update(hubSessionStateMsg{SessionID: "unlisted-session", State: wire.SessionStateAttached})
	model = updated.(BasicStateModel)
	if client.listCalls != 1 {
		t.Fatalf("sessions_list calls = %d after live refreshes, want exactly the one initial request", client.listCalls)
	}
	if len(model.SessionBrowser.Rows) != 1 {
		t.Fatalf("browser rows = %+v, want the unlisted notification to add nothing", model.SessionBrowser.Rows)
	}

	// A browser-hidden model ignores the refresh entirely.
	hidden, _ := model.closeSessionBrowser()
	refreshed, _ := hidden.Update(hubSessionStateMsg{SessionID: "row-a", State: wire.SessionStateAttached})
	if row := browserRefreshRow(t, refreshed.(BasicStateModel), "row-a"); row.State != wire.SessionStateIdle {
		t.Fatalf("hidden browser row-a = %+v, want no refresh while the browser is closed", row)
	}
}

// TestSessionStateRefreshNoOpWithoutHubKeepsFields pins that the refresh uses
// the notification's own data only: an empty session id matches no row and a
// notification never fabricates a row for a scope that was never listed.
func TestSessionStateRefreshIgnoresUnmatchedNotifications(t *testing.T) {
	client := &listingCountingBrowserClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true

	opened, loadCmd := model.openSessionBrowser()
	model = opened
	updated, _ := model.Update(loadCmd())
	model = updated.(BasicStateModel)
	before := model.SessionBrowser.Rows

	updated, _ = model.Update(hubSessionStateMsg{State: wire.SessionStateIdle})
	model = updated.(BasicStateModel)
	after := model.SessionBrowser.Rows
	if len(before) != len(after) {
		t.Fatalf("rows changed for an empty-session notification: %+v", after)
	}
}

func TestSessionBrowserSpinnerTicksWhileCurrentSessionIdle(t *testing.T) {
	client := &listingCountingBrowserClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true
	model.ViewWidth, model.ViewHeight = 100, 30
	model.Receiving = false

	opened, loadCmd := model.openSessionBrowser()
	model = opened
	model = feedBrowserListing(t, model, loadCmd)

	// Mark listed row-a as running via hubSessionStateMsg while current session is idle.
	updated, tickCmd := model.Update(hubSessionStateMsg{SessionID: "row-a", State: wire.SessionStateRunning})
	model = updated.(BasicStateModel)
	if tickCmd == nil {
		t.Fatal("expected spinner tick command when open browser row enters running state")
	}
	viewBefore := ansi.Strip(model.SessionBrowser.View())
	if !strings.Contains(viewBefore, spinner.Dot.Frames[0]) {
		t.Fatalf("expected initial spinner frame in browser view:\n%s", viewBefore)
	}

	// Deliver spinnerTickMsg: spinner advances and reschedules another tick.
	updated, nextTick := model.Update(spinnerTickMsg(time.Now()))
	model = updated.(BasicStateModel)
	if nextTick == nil {
		t.Fatal("expected spinnerTickMsg to reschedule next tick while browser has running row")
	}
	viewAfter := ansi.Strip(model.SessionBrowser.View())
	if !strings.Contains(viewAfter, spinner.Dot.Frames[1]) {
		t.Fatalf("expected advanced spinner frame in browser view:\n%s", viewAfter)
	}
}

func TestBroadcastSessionStateForOtherSessionDoesNotOverwriteCurrentSessionState(t *testing.T) {
	model := NewBasicStateModel()
	model.Initialized = true
	model.ViewWidth, model.ViewHeight = 100, 30
	model.SessionID = "session-current"
	model.SessionRole = "controller"
	model.SessionState = wire.SessionStateAttached

	// Broadcast state for another session enters running: must NOT clobber current SessionState,
	// but MUST record the other session in RunningSessions.
	updated, _ := model.Update(hubSessionStateMsg{
		SessionID: "session-other",
		State:     wire.SessionStateRunning,
	})
	model = updated.(BasicStateModel)
	if model.SessionState != wire.SessionStateAttached {
		t.Fatalf("SessionState overwritten by other session broadcast: got %q, want %q", model.SessionState, wire.SessionStateAttached)
	}
	if !model.RunningSessions["session-other"] || !model.hasRunningSession() {
		t.Fatalf("RunningSessions = %+v, want session-other tracked as running", model.RunningSessions)
	}

	// Broadcast state for another session finishing as idle+unread: still does not clobber
	// current SessionState, and clears session-other from RunningSessions.
	updated, _ = model.Update(hubSessionStateMsg{
		SessionID: "session-other",
		State:     wire.SessionStateIdle,
		Unread:    true,
	})
	model = updated.(BasicStateModel)
	if model.SessionState != wire.SessionStateAttached {
		t.Fatalf("SessionState overwritten by other session idle broadcast: got %q, want %q", model.SessionState, wire.SessionStateAttached)
	}
	if model.hasRunningSession() {
		t.Fatalf("hasRunningSession() = true after other session went idle: RunningSessions=%+v", model.RunningSessions)
	}
}
