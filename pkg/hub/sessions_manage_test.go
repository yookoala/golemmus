package hub

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubSessionsRenamePersistsAndRejectsViewerAndEmptyTitle(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	ag := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go ag.Run()
	rt, err := NewRuntimeWithPersistence(ag, database, directory)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer h.Close()

	ctrl := dialRawHub(t, h)
	defer ctrl.conn.Close()
	if resp := rawCall(t, ctrl, wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()}); resp.Error != "" {
		t.Fatalf("attach: %s", resp.Error)
	}
	if resp := rawCall(t, ctrl, wire.MethodEventsSubscribe, wire.EventsSubscribeParams{}); resp.Error != "" {
		t.Fatalf("subscribe: %s", resp.Error)
	}
	if resp := rawCall(t, ctrl, wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, TurnID: "t1", Content: "hello"},
	}); resp.Error != "" {
		t.Fatalf("send: %s", resp.Error)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame := <-ctrl.frames:
			if frame.Method == wire.NotifyEvent {
				var ev wire.EventFrame
				if json.Unmarshal(frame.Params, &ev) == nil && ev.End {
					goto sent
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn end")
		}
	}
sent:

	// Viewer cannot rename.
	viewer := dialRawHub(t, h)
	defer viewer.conn.Close()
	if resp := rawCall(t, viewer, wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: rt.SessionID()}); resp.Error != "" {
		t.Fatalf("viewer attach: %s", resp.Error)
	}
	if resp := rawCall(t, viewer, wire.MethodSessionsRename, wire.SessionsRenameParams{Title: "Viewer Title"}); resp.Error == "" {
		t.Fatal("expected viewer sessions_rename to be rejected")
	}

	// Blank title rejected.
	if resp := rawCall(t, ctrl, wire.MethodSessionsRename, wire.SessionsRenameParams{Title: "   "}); resp.Error == "" {
		t.Fatal("expected blank sessions_rename to be rejected")
	}

	// Controller renames cleanly and persists to SQLite.
	resp := rawCall(t, ctrl, wire.MethodSessionsRename, wire.SessionsRenameParams{Title: "  Refactor   Hub  "})
	if resp.Error != "" {
		t.Fatalf("sessions_rename: %s", resp.Error)
	}
	var renamed wire.SessionsRenameResult
	if err := json.Unmarshal(resp.Result, &renamed); err != nil {
		t.Fatalf("decode rename result: %v", err)
	}
	if renamed.Title != "Refactor Hub" {
		t.Fatalf("renamed title = %q, want %q", renamed.Title, "Refactor Hub")
	}
	row, err := database.GetConversationSession(rt.SessionID(), directory)
	if err != nil {
		t.Fatalf("GetConversationSession: %v", err)
	}
	if row.Title != "Refactor Hub" {
		t.Fatalf("persisted DB title = %q, want %q", row.Title, "Refactor Hub")
	}
}

func TestHubEmptySessionsHiddenAndForgottenOnClose(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()
	database := openTestDatabase(t)
	dirEmpty := testSessionDirectory(t)
	dirUsed := testSessionDirectory(t)

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirUsed))
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}

	client := connectHub(t, h)
	// Create an empty session in dirEmpty (no prompt sent).
	emptyCreated, err := client.CreateSession(dirEmpty)
	if err != nil {
		t.Fatalf("CreateSession(empty): %v", err)
	}
	// Empty session must be hidden from sessions_list, sessions_directories, and sessions_newest_available.
	listed, err := client.SessionsList("")
	if err != nil {
		t.Fatalf("SessionsList: %v", err)
	}
	for _, row := range listed {
		if row.ID == emptyCreated.SessionID {
			t.Fatalf("empty session %s appeared in sessions_list: %+v", emptyCreated.SessionID, listed)
		}
	}
	dirs, err := client.SessionsDirectories()
	if err != nil {
		t.Fatalf("SessionsDirectories: %v", err)
	}
	for _, d := range dirs {
		if d == dirEmpty {
			t.Fatalf("empty-only directory %s appeared in sessions_directories: %v", dirEmpty, dirs)
		}
	}
	if _, avail, err := client.NewestAvailableSession(dirEmpty); err != nil || avail {
		t.Fatalf("NewestAvailableSession(empty dir) = avail:%t err:%v, want false/nil", avail, err)
	}

	// Create a real session in dirUsed and send a prompt.
	usedCreated, err := client.CreateSession(dirUsed)
	if err != nil {
		t.Fatalf("CreateSession(used): %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{Kind: agent.RequestKindUser, TurnID: "t-used", Content: "real prompt"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("waitForTurnEnd: %v", err)
	}

	// Close hub -> empty session row must be deleted ("forgotten"), used session row kept.
	client.Close()
	h.Close()

	if _, err := database.GetConversationSession(emptyCreated.SessionID, dirEmpty); err == nil {
		t.Fatalf("empty session %s was not deleted from DB on close", emptyCreated.SessionID)
	}
	if _, err := database.GetConversationSession(usedCreated.SessionID, dirUsed); err != nil {
		t.Fatalf("non-empty session %s missing from DB after close: %v", usedCreated.SessionID, err)
	}
}
