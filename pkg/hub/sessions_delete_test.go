package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestSessionsDeleteLifecycleAndGuards(t *testing.T) {
	server := streamingMockServer(t, "delete test reply")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)

	closedRow := createConversationRow(t, database, dirA, "closed row")
	leasedRow := createConversationRow(t, database, dirB, "leased row")
	if _, err := database.LeaseConversationSession(leasedRow.ID, dirB, "external-holder", time.Minute); err != nil {
		t.Fatalf("lease row: %v", err)
	}

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirA))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := connectHub(t, h)
	defer controller.Close()
	created, err := controller.CreateSession(dirA)
	if err != nil {
		t.Fatalf("create live session: %v", err)
	}

	// Empty session id is rejected.
	if err := controller.DeleteSession(""); err == nil {
		t.Fatal("DeleteSession(\"\") succeeded, want error")
	}

	// Live session cannot be deleted.
	if err := controller.DeleteSession(created.SessionID); err == nil || !strings.Contains(err.Error(), sessionBusyReason) {
		t.Fatalf("DeleteSession(live) = %v, want %s", err, sessionBusyReason)
	}

	// Closed row with an active DB lease cannot be deleted.
	if err := controller.DeleteSession(leasedRow.ID); err == nil || !strings.Contains(err.Error(), sessionBusyReason) {
		t.Fatalf("DeleteSession(leased) = %v, want %s", err, sessionBusyReason)
	}

	// Closed unleased row deletes cleanly and disappears from sessions_list.
	if err := controller.DeleteSession(closedRow.ID); err != nil {
		t.Fatalf("DeleteSession(closed): %v", err)
	}
	rows, err := controller.SessionsList("")
	if err != nil {
		t.Fatalf("SessionsList: %v", err)
	}
	for _, row := range rows {
		if row.ID == closedRow.ID {
			t.Fatalf("deleted session %s still appears in sessions_list", closedRow.ID)
		}
	}

	// Viewer joining a live session receives Session.Directory without needing
	// any controller-gated RPC.
	viewer := connectHub(t, h)
	defer viewer.Close()
	viewAttach, err := viewer.ViewSession(created.SessionID)
	if err != nil {
		t.Fatalf("ViewSession: %v", err)
	}
	if viewAttach.Session == nil || viewAttach.Session.Directory != dirA {
		t.Fatalf("ViewSession Session = %+v, want directory %q", viewAttach.Session, dirA)
	}
	if viewer.SessionDirectory() != dirA {
		t.Fatalf("viewer.SessionDirectory() = %q, want %q", viewer.SessionDirectory(), dirA)
	}

	// Viewer can also call sessions_delete on a closed session (hub-global RPC).
	closedForViewer := createConversationRow(t, database, dirA, "viewer delete")
	rawViewer := dialRawHub(t, h)
	frame := mustRPC(t, rawViewer, "del-1", wire.MethodSessionsDelete, wire.SessionsSessionParams{SessionID: closedForViewer.ID})
	var resp map[string]bool
	if err := json.Unmarshal(frame.Result, &resp); err != nil || !resp["deleted"] {
		t.Fatalf("sessions_delete result = %s (%v), want deleted:true", string(frame.Result), err)
	}
}

func TestSessionsDeleteEvictsIdleCooldownRuntime(t *testing.T) {
	server := slowStreamingMockServer(t, "delete cooldown reply", 6, 120*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = time.Minute // long cooldown so runtime stays warm
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()
	first, err := client.CreateSession(dir)
	if err != nil {
		t.Fatalf("CreateSession(first): %v", err)
	}
	// Switching to a second session leaves first warm in cooldown with no controller/viewers.
	second, err := client.CreateSession(dir)
	if err != nil {
		t.Fatalf("CreateSession(second): %v", err)
	}
	if h.sup.runtimeFor(first.SessionID) == nil {
		t.Fatal("expected first runtime to remain warm in cooldown")
	}

	// Deleting first during cooldown must evict its runtime and delete the DB row.
	if err := client.DeleteSession(first.SessionID); err != nil {
		t.Fatalf("DeleteSession(cooldown) = %v, want nil", err)
	}
	if h.sup.runtimeFor(first.SessionID) != nil {
		t.Fatal("deleted cooldown session still registered in supervisor")
	}
	if _, err := database.GetConversationSession(first.SessionID, dir); err == nil {
		t.Fatal("deleted cooldown session still exists in database")
	}

	// Deleting an attached session still rejects with session_busy.
	if err := client.DeleteSession(second.SessionID); err == nil || !strings.Contains(err.Error(), sessionBusyReason) {
		t.Fatalf("DeleteSession(attached) = %v, want %s", err, sessionBusyReason)
	}

	// Deleting a viewer-watched idle session still rejects with session_busy.
	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "v-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: second.SessionID})
	third, err := client.CreateSession(dir)
	if err != nil {
		t.Fatalf("CreateSession(third): %v", err)
	}
	if err := client.DeleteSession(second.SessionID); err == nil || !strings.Contains(err.Error(), sessionBusyReason) {
		t.Fatalf("DeleteSession(viewer-watched idle) = %v, want %s", err, sessionBusyReason)
	}
	viewer.conn.Close()

	// Deleting an unattached running session still rejects with session_busy.
	runner := dialRawHub(t, h)
	runningSession := decodeAttachResult(t, mustRPC(t, runner, "r-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	mustRPC(t, runner, "r-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "running delete guard", TurnID: "running-del-turn"},
	})
	waitFor(t, "runner session to enter running state", func() bool {
		rt := h.sup.runtimeFor(runningSession.SessionID)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateRunning
	})
	mustRPC(t, runner, "r-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: runningSession.SessionID})
	if err := client.DeleteSession(runningSession.SessionID); err == nil || !strings.Contains(err.Error(), sessionBusyReason) {
		t.Fatalf("DeleteSession(detached running) = %v, want %s", err, sessionBusyReason)
	}
	_ = third
}
