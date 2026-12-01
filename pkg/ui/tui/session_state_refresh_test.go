package tui

import (
	"testing"

	"github.com/yookoala/golemmus/pkg/ui/tui/component"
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
	updated, _ := model.Update(loadCmd())
	model = updated.(BasicStateModel)
	// The browser opens on the current scope, which lists the single row the
	// hub holds in this directory.
	if len(model.SessionBrowser.Rows) != 1 || client.listCalls != 1 {
		t.Fatalf("browser rows = %+v after %d list calls, want the listed row from one request",
			model.SessionBrowser.Rows, client.listCalls)
	}
	if row := browserRefreshRow(t, model, "row-a"); !row.Live || row.State != "live" {
		t.Fatalf("listed row-a = %+v, want live", row)
	}

	// The hub runtime behind row-a went detached: the open row follows it.
	updated, _ = model.Update(hubSessionStateMsg{SessionID: "row-a", Role: "controller", State: "detached"})
	model = updated.(BasicStateModel)
	if row := browserRefreshRow(t, model, "row-a"); row.State != "detached" || !row.Live {
		t.Fatalf("row-a after detach = %+v, want state=detached live=true", row)
	}

	// A closed runtime flips its row to the closed badge.
	updated, _ = model.Update(hubSessionStateMsg{SessionID: "row-a", State: "closed"})
	model = updated.(BasicStateModel)
	if row := browserRefreshRow(t, model, "row-a"); row.State != "closed" || row.Live {
		t.Fatalf("row-a after close = %+v, want state=closed live=false", row)
	}

	// A notification for a session the browser does not list stays harmless,
	// and none of the refreshes re-ran the listing.
	updated, _ = model.Update(hubSessionStateMsg{SessionID: "unlisted-session", State: "live"})
	model = updated.(BasicStateModel)
	if client.listCalls != 1 {
		t.Fatalf("sessions_list calls = %d after live refreshes, want exactly the one initial request", client.listCalls)
	}
	if len(model.SessionBrowser.Rows) != 1 {
		t.Fatalf("browser rows = %+v, want the unlisted notification to add nothing", model.SessionBrowser.Rows)
	}

	// A browser-hidden model ignores the refresh entirely.
	hidden, _ := model.closeSessionBrowser()
	refreshed, _ := hidden.Update(hubSessionStateMsg{SessionID: "row-a", State: "live"})
	if row := browserRefreshRow(t, refreshed.(BasicStateModel), "row-a"); row.State != "closed" {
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

	updated, _ = model.Update(hubSessionStateMsg{State: "detached"})
	model = updated.(BasicStateModel)
	after := model.SessionBrowser.Rows
	if len(before) != len(after) {
		t.Fatalf("rows changed for an empty-session notification: %+v", after)
	}
}
