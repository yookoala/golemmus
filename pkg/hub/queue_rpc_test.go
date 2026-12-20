package hub

// Tests for the wired queue path: real connections over a supervised,
// persistence-bound runtime exercising queue RPCs and the notifier-driven
// session save. These cover the path the bare-Queue tests in queue_test.go
// cannot: the wired notifier fires after queueMu is released, and its
// coordinator save re-encodes the queue — a regression to the old
// fire-under-lock design would hang every mutating queue RPC on a real
// daemon, which is exactly what mustRPC's 15-second deadline catches.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

// okMockServer answers every request with a plain completion so the runtime
// can be driven without any tool or turn semantics.
func okMockServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writeExecutorCompletion(writer, map[string]any{"content": "ok"}, "stop")
	}))
}

// decodeQueueResult decodes one queue RPC result.
func decodeQueueResult(t *testing.T, frame rawWireFrame) wire.QueueUpdateResult {
	t.Helper()
	var result wire.QueueUpdateResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode queue result: %v (raw %s)", err, frame.Result)
	}
	return result
}

// persistedQueue is the on-disk encoding of the queue (queue.go queuePersisted)
// decoded just enough for assertions.
type persistedQueue struct {
	Paused bool `json:"paused"`
	Items  []struct {
		ID    string `json:"id"`
		Text  string `json:"text"`
		State string `json:"state"`
	} `json:"items"`
}

// TestQueueRPCsOverSupervisedRuntime drives queue_add / queue_set_paused /
// queue_remove over a real connection against a supervised runtime with a
// live SQLite-backed coordinator, asserting no hang (the notifier path takes
// coordinatorMu and Save() re-encodes the queue) and correct results, plus the
// viewer role gate.
func TestQueueRPCsOverSupervisedRuntime(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	mustRPC(t, controller, "sub-ctrl", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: created.SessionID})

	// queue_add succeeds over the wired notifier → broadcast + save path.
	added := decodeQueueResult(t, mustRPC(t, controller, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "first task"}))
	if !added.Paused {
		t.Fatal("fresh session queue should default to paused (decision 012)")
	}
	if len(added.Items) != 1 || added.Items[0].Text != "first task" {
		t.Fatalf("add result items = %+v", added.Items)
	}

	// Unpause, then add another item.
	mustRPC(t, controller, "q-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})
	afterAdd := decodeQueueResult(t, mustRPC(t, controller, "q-add2", wire.MethodQueueAdd, wire.QueueAddParams{Text: "second task"}))
	if len(afterAdd.Items) != 2 {
		t.Fatalf("after two adds, queue has %d items: %+v", len(afterAdd.Items), afterAdd.Items)
	}
	firstID := afterAdd.Items[0].ID
	secondID := afterAdd.Items[1].ID

	// queue_remove discards the first item.
	mustRPC(t, controller, "q-remove", wire.MethodQueueRemove, wire.QueueRemoveParams{ID: firstID})
	afterRemove := decodeQueueResult(t, mustRPC(t, controller, "q-list", wire.MethodQueueList, struct{}{}))
	if len(afterRemove.Items) != 2 || afterRemove.Items[0].State != wire.ItemStateDiscarded || afterRemove.Items[1].ID != secondID {
		t.Fatalf("after remove, queue = %+v", afterRemove.Items)
	}

	// A viewer may list but not mutate.
	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "view", wire.MethodSessionsView, wire.SessionsAttachParams{SessionID: created.SessionID})
	if listFrame := rpcRoundTrip(t, viewer, "viewer-list", wire.MethodQueueList, struct{}{}); listFrame.Error != "" {
		t.Fatalf("viewer queue_list should succeed: %q", listFrame.Error)
	}
	if frame := rpcRoundTrip(t, viewer, "viewer-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "viewer write"}); frame.Error == "" {
		t.Fatal("viewer queue_add should be rejected by the role gate")
	}
}

// TestQueuePausePersistedThroughCoordinator covers the wired persistence:
// after queue_set_paused the coordinator has saved synchronously, so the
// stored ConversationSession.Queue row carries the flipped pause flag (and the
// added items), and flipping back to paused persists paused=true.
func TestQueuePausePersistedThroughCoordinator(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	sessionID := created.SessionID

	// Add an item while paused (default), then park it in pending_user so
	// unpausing tests pause-flag persistence cleanly without auto-advancing
	// during teardown (auto-advance on unpause is tested separately in
	// TestQueueUnpauseAutoAdvancesWhenIdle).
	added := decodeQueueResult(t, mustRPC(t, controller, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "persist me"}))
	rt := h.sup.runtimeFor(sessionID)
	if _, err := rt.Queue.MarkSending(added.Items[0].ID, "user:seed", "seed"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	if err := rt.Queue.MarkPendingUser(added.Items[0].ID); err != nil {
		t.Fatalf("MarkPendingUser: %v", err)
	}
	mustRPC(t, controller, "q-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})

	row := queueRow(t, database, sessionID)
	var stored persistedQueue
	if err := json.Unmarshal(row.Queue, &stored); err != nil {
		t.Fatalf("decode stored queue: %v (raw %s)", err, row.Queue)
	}
	if stored.Paused {
		t.Fatal("stored queue should carry paused=false after queue_set_paused(false)")
	}
	if len(stored.Items) != 1 || stored.Items[0].Text != "persist me" || stored.Items[0].State != string(wire.ItemStatePendingUser) {
		t.Fatalf("stored queue items = %+v", stored.Items)
	}

	// Pause again: paused=true must land in the row.
	mustRPC(t, controller, "q-pause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: true})
	row2 := queueRow(t, database, sessionID)
	stored2 := persistedQueue{}
	if err := json.Unmarshal(row2.Queue, &stored2); err != nil {
		t.Fatalf("decode stored queue after re-pause: %v", err)
	}
	if !stored2.Paused {
		t.Fatal("stored queue should carry paused=true after queue_set_paused(true)")
	}
}

// queueRow refetches the session row until it appears (the row is created
// synchronously by sessions_create, but a re-query through a second DB handle
// keeps the assertion honest about what is actually stored).
func queueRow(t *testing.T, database *db.DB, sessionID string) db.ConversationSession {
	t.Helper()
	var row db.ConversationSession
	waitFor(t, "session row in database", func() bool {
		var err error
		row, err = database.GetConversationSession(sessionID, "")
		return err == nil
	})
	return row
}

// TestDecodeQueueStateRepairsMultipleStaleDoing exercises the one-Doing
// invariant at restore: a corrupted payload with two stale Doing items decodes
// with the first kept doing and the extra one demoted to todo.
func TestDecodeQueueStateRepairsMultipleStaleDoing(t *testing.T) {
	payload := `{"paused":false,"next_id":3,"items":[
		{"id":"q-0","text":"first","state":"doing","auto_count":1,"created_at":"2026-01-01T00:00:00Z","doing_since":"2026-01-01T00:00:01Z","sent_message_id":"m-1","sent_turn_id":"t-1"},
		{"id":"q-1","text":"stale second","state":"doing","auto_count":2,"created_at":"2026-01-02T00:00:00Z","doing_since":"2026-01-02T00:00:01Z"},
		{"id":"q-2","text":"third","state":"todo","auto_count":0,"created_at":"2026-01-03T00:00:00Z"}
	]}`

	q, err := DecodeQueueState([]byte(payload))
	if err != nil {
		t.Fatalf("DecodeQueueState: %v", err)
	}
	views := q.List()
	if len(views) != 3 {
		t.Fatalf("decoded %d items, want 3", len(views))
	}
	if views[0].State != wire.ItemStateDoing || views[0].DoingSince.IsZero() {
		t.Fatalf("first doing item should stay doing with doing_since: %+v", views[0])
	}
	if views[1].State != wire.ItemStateTodo {
		t.Fatalf("stale second doing item should be demoted to todo, got %v", views[1].State)
	}
	if !views[1].DoingSince.IsZero() {
		t.Fatalf("demoted item should clear doing_since: %+v", views[1])
	}
	if views[2].State != wire.ItemStateTodo {
		t.Fatalf("third item state = %v, want todo", views[2].State)
	}
	requireDoingCount(t, q, 1)

	// A single doing item still round-trips untouched.
	single, err := DecodeQueueState([]byte(`{"paused":true,"items":[{"id":"q-0","text":"only","state":"doing","doing_since":"2026-01-01T00:00:00Z"}]}`))
	if err != nil {
		t.Fatalf("DecodeQueueState single: %v", err)
	}
	if !single.Paused() || stateOf(t, single, "q-0") != wire.ItemStateDoing {
		t.Fatal("single doing payload should decode untouched")
	}
}

// TestUnpauseDoesNotAutoSendParkedItem covers that auto-attempt exhaustion is
// sticky: after an item parks in pending_user, flipping the pause flag on does
// not auto-send it — MarkSendingAuto still refuses and the item stays parked
// until a human decision.
func TestUnpauseDoesNotAutoSendParkedItem(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	id := addItems(t, q, "stuck task")[0]

	// Burn the auto budget: two allowed attempts, then the third parks the
	// item (same demotion dance as TestAutoAdvanceCapParksItem).
	if _, err := q.MarkSendingAuto("m1", "t1"); err != nil {
		t.Fatalf("auto attempt 1: %v", err)
	}
	q.mu.Lock()
	q.items[q.indexLocked(id)].State = wire.ItemStateTodo
	q.items[q.indexLocked(id)].DoingSince = time.Time{}
	q.mu.Unlock()
	if _, err := q.MarkSendingAuto("m2", "t2"); err != nil {
		t.Fatalf("auto attempt 2: %v", err)
	}
	q.mu.Lock()
	q.items[q.indexLocked(id)].State = wire.ItemStateTodo
	q.items[q.indexLocked(id)].DoingSince = time.Time{}
	q.mu.Unlock()
	if _, err := q.MarkSendingAuto("m3", "t3"); err == nil {
		t.Fatal("third auto attempt should park the item")
	}
	if got := stateOf(t, q, id); got != wire.ItemStatePendingUser {
		t.Fatalf("state after cap = %v, want pending_user", got)
	}

	// Now pause and unpause the queue: a parked item must not be auto-sent.
	q.SetPaused(true)
	q.SetPaused(false)
	if _, err := q.MarkSendingAuto("m4", "t4"); err == nil {
		t.Fatal("auto-advance after unpause should not send a parked item")
	}
	if got := stateOf(t, q, id); got != wire.ItemStatePendingUser {
		t.Fatalf("parked item state after unpause = %v, want pending_user", got)
	}
	requireDoingCount(t, q, 0)

	// The only way out is the reply reset (manual decision path).
	flipped, ok := q.ResetPendingUserOnReply("m5", "t5")
	if !ok || flipped.ID != id {
		t.Fatalf("ResetPendingUserOnReply = %+v, ok=%v, want the parked item", flipped, ok)
	}
}

// TestQueueUnpauseAutoAdvancesWhenIdle verifies H2: transitioning paused from
// true to false on an idle session immediately claims and dispatches a todo
// item, while a pending_user item remains parked.
func TestQueueUnpauseAutoAdvancesWhenIdle(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	rt := h.sup.runtimeFor(created.SessionID)
	mustRPC(t, controller, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "run when unpaused"})
	mustRPC(t, controller, "q-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})

	waitFor(t, "unpause auto-advances and settles waiting todo item", func() bool {
		items := rt.Queue.List()
		return len(items) == 1 && items[0].State == wire.ItemStatePendingUser
	})
	waitFor(t, "turn and branch-out idle", func() bool {
		rt.turnMu.Lock()
		busy := rt.activeTurnID != ""
		rt.turnMu.Unlock()
		return !busy && !rt.hook.isBranchOutInFlight()
	})

	// Pending_user item stays parked on pause->unpause.
	mustRPC(t, controller, "q-pause-2", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: true})
	journalBefore := rt.Journal.lastSeq()
	mustRPC(t, controller, "q-unpause-2", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})
	time.Sleep(150 * time.Millisecond)
	if items := rt.Queue.List(); items[0].State != wire.ItemStatePendingUser {
		t.Fatalf("pending_user item should remain parked on unpause, got %+v", items[0].State)
	}
	if rt.Journal.lastSeq() != journalBefore {
		t.Fatal("unpausing with only pending_user should not dispatch a turn")
	}
}

// TestQueueSendRejectedWhileTurnActive verifies B6 on the hub RPC path:
// queue_send is rejected while an active turn is in flight.
func TestQueueSendRejectedWhileTurnActive(t *testing.T) {
	server := slowCompletionServer(t, "still busy", 2, 500*time.Millisecond)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	rt := h.sup.runtimeFor(created.SessionID)
	added := decodeQueueResult(t, mustRPC(t, controller, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "queued while busy"}))
	itemID := added.Items[0].ID

	mustRPC(t, controller, "send-1", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "busy turn", TurnID: "busy-turn-1"},
	})
	waitFor(t, "turn active", func() bool {
		rt.turnMu.Lock()
		defer rt.turnMu.Unlock()
		return rt.activeTurnID != ""
	})

	resp := rpcRoundTrip(t, controller, "q-send", wire.MethodQueueSend, wire.QueueSendParams{ID: itemID})
	if resp.Error == "" || !strings.Contains(resp.Error, "turn is already in progress") {
		t.Fatalf("queue_send while busy error = %q, want turn-in-progress rejection", resp.Error)
	}
	if got := stateOf(t, rt.Queue, itemID); got != wire.ItemStateTodo {
		t.Fatalf("item state after rejected queue_send = %v, want todo", got)
	}
}

// rpcRoundTripCollecting sends one RPC request and returns its response along
// with any notifications delivered before the response frame.
func rpcRoundTripCollecting(t *testing.T, client *rawWireClient, id, method string, params any) (rawWireFrame, []rawWireFrame) {
	t.Helper()
	if err := client.send(hubRequest(id, method, params)); err != nil {
		t.Fatalf("%s send: %v", method, err)
	}
	var notes []rawWireFrame
	deadline := time.After(15 * time.Second)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				t.Fatalf("%s response: the hub closed the stream", method)
			}
			if frame.ID == id {
				return frame, notes
			}
			if frame.ID == "" {
				notes = append(notes, frame)
			}
		case <-deadline:
			t.Fatalf("%s: no response within the deadline", method)
		}
	}
}

// findOrWaitNotification returns the first matching notification from prior or
// waits for one to arrive on client.frames.
func findOrWaitNotification(t *testing.T, client *rawWireClient, prior []rawWireFrame, method string) rawWireFrame {
	t.Helper()
	for _, f := range prior {
		if f.Method == method {
			return f
		}
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				t.Fatalf("stream closed while waiting for %s notification", method)
			}
			if frame.ID == "" && frame.Method == method {
				return frame
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s notification", method)
		}
	}
}

// TestQueueRestorePreservesHookAndBroadcasts verifies B2: after persisting
// queued items, closing the hub, and restoring the session on a fresh hub,
// rt.hook stays attached to rt.Queue (pointer preserved via RestoreFrom),
// clients receive queue_update, and user replies act on the restored queue.
func TestQueueRestorePreservesHookAndBroadcasts(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Hub 1: create session, add a pending_user item + todo item, close.
	h1, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("hub 1: %v", err)
	}
	ctrl1 := dialRawHub(t, h1)
	created := decodeAttachResult(t, mustRPC(t, ctrl1, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	sessionID := created.SessionID
	rt1 := h1.sup.runtimeFor(sessionID)

	added := decodeQueueResult(t, mustRPC(t, ctrl1, "q-add-1", wire.MethodQueueAdd, wire.QueueAddParams{Text: "needs reply"}))
	pendingID := added.Items[0].ID
	if _, err := rt1.Queue.MarkSending(pendingID, "user:old-turn", "old-turn"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	if err := rt1.Queue.MarkPendingUser(pendingID); err != nil {
		t.Fatalf("MarkPendingUser: %v", err)
	}
	mustRPC(t, ctrl1, "q-add-2", wire.MethodQueueAdd, wire.QueueAddParams{Text: "second task"})
	// Also record a prompt so session has history too.
	mustRPC(t, ctrl1, "send-seed", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "hello", TurnID: "seed-turn"},
	})
	waitFor(t, "seed turn finishes", func() bool {
		rt1.turnMu.Lock()
		busy := rt1.activeTurnID != ""
		rt1.turnMu.Unlock()
		return !busy && !rt1.hook.isBranchOutInFlight()
	})
	// Re-park pendingID as pending_user (seed-turn reply flipped it -> branch-out parked it back to pending_user).
	waitFor(t, "pending item settled in pending_user", func() bool {
		return stateOf(t, rt1.Queue, pendingID) == wire.ItemStatePendingUser
	})
	h1.Close()

	// Hub 2: cold-attach and restore_commit.
	h2, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("hub 2: %v", err)
	}
	defer h2.Close()

	ctrl2 := dialRawHub(t, h2)
	attachRes := decodeAttachResult(t, mustRPC(t, ctrl2, "attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID}))
	if attachRes.AttachID == "" {
		t.Fatal("expected cold attach with non-empty AttachID")
	}
	commitResp, notes := rpcRoundTripCollecting(t, ctrl2, "commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attachRes.AttachID})
	if commitResp.Error != "" {
		t.Fatalf("restore_commit: %q", commitResp.Error)
	}

	// Verify queue_update notification was pushed with the restored items.
	notif := findOrWaitNotification(t, ctrl2, notes, wire.NotifyQueueUpdate)
	var update wire.QueueUpdateParams
	if err := json.Unmarshal(notif.Params, &update); err != nil {
		t.Fatalf("decode queue_update notification: %v", err)
	}
	if len(update.Items) != 2 || update.Items[0].ID != pendingID || update.Items[0].State != wire.ItemStatePendingUser {
		t.Fatalf("restored queue_update items = %+v", update.Items)
	}

	// Verify rt2.hook.queue points to rt2.Queue and acts on the restored queue.
	rt2 := h2.sup.runtimeFor(sessionID)
	if rt2 == nil || rt2.hook == nil || rt2.hook.queue != rt2.Queue {
		t.Fatal("rt.hook.queue must stay attached to rt.Queue after restore")
	}
	// A user reply flips the restored pending_user item to doing via rt2.hook.
	rt2.noteUserInput("after-restore-turn")
	if got := stateOf(t, rt2.Queue, pendingID); got != wire.ItemStateDoing {
		t.Fatalf("restored pending_user item state after reply = %v, want doing", got)
	}
}

// TestHandleSendFailureDoesNotMutatePendingUser verifies H7: when Agent.Send
// returns an error, handleSend does not call noteUserInput and leaves any
// pending_user item untouched.
func TestHandleSendFailureDoesNotMutatePendingUser(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	rt := h.sup.runtimeFor(created.SessionID)
	added := decodeQueueResult(t, mustRPC(t, controller, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "waiting"}))
	itemID := added.Items[0].ID
	if _, err := rt.Queue.MarkSending(itemID, "user:t1", "t1"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	if err := rt.Queue.MarkPendingUser(itemID); err != nil {
		t.Fatalf("MarkPendingUser: %v", err)
	}

	// Stop the agent so Agent.Send returns an error ("agent is done").
	_ = rt.Agent.Exit()

	resp := rpcRoundTrip(t, controller, "send-fail", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "reply that fails", TurnID: "failed-reply"},
	})
	if resp.Error == "" {
		t.Fatal("expected send to fail after agent exit")
	}
	if got := stateOf(t, rt.Queue, itemID); got != wire.ItemStatePendingUser {
		t.Fatalf("failed send mutated pending_user item to %v", got)
	}
	if rt.hook.userInputRecently() {
		t.Fatal("failed send must not open the user-input grace window")
	}
}

// TestSessionWithLiveQueueItemNotDeletedOnClose verifies M5: a session with
// live (non-discarded) queued items is treated as non-empty on close and kept
// in persistence, whereas a session with only discarded items and no prompts
// is still cleaned up.
func TestSessionWithLiveQueueItemNotDeletedOnClose(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	h1, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("hub 1: %v", err)
	}
	ctrl1 := dialRawHub(t, h1)
	keepSession := decodeAttachResult(t, mustRPC(t, ctrl1, "c1", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})).SessionID
	mustRPC(t, ctrl1, "q1", wire.MethodQueueAdd, wire.QueueAddParams{Text: "keep this session"})

	ctrl2 := dialRawHub(t, h1)
	dropSession := decodeAttachResult(t, mustRPC(t, ctrl2, "c2", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})).SessionID
	addedDrop := decodeQueueResult(t, mustRPC(t, ctrl2, "q2", wire.MethodQueueAdd, wire.QueueAddParams{Text: "discard me"}))
	mustRPC(t, ctrl2, "q2-rm", wire.MethodQueueRemove, wire.QueueRemoveParams{ID: addedDrop.Items[0].ID})

	h1.Close()

	if _, err := database.GetConversationSession(keepSession, directory); err != nil {
		t.Fatalf("session with live queue item should survive close: %v", err)
	}
	if _, err := database.GetConversationSession(dropSession, directory); err == nil {
		t.Fatal("session with only discarded queue item and no prompts should be deleted on close")
	}
}

// TestHubInitialQueuePushOnCreateAttachTakeoverView verifies B9 (hub):
// sessions_create, warm sessions_attach, warm sessions_takeover, and
// sessions_view each push an initial queue_update notification immediately.
func TestHubInitialQueuePushOnCreateAttachTakeoverView(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// 1. sessions_create pushes initial queue_update (paused=true, empty).
	ctrl1 := dialRawHub(t, h)
	createResp, createNotes := rpcRoundTripCollecting(t, ctrl1, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})
	if createResp.Error != "" {
		t.Fatalf("sessions_create: %s", createResp.Error)
	}
	created := decodeAttachResult(t, createResp)
	createNotif := findOrWaitNotification(t, ctrl1, createNotes, wire.NotifyQueueUpdate)
	var createQueue wire.QueueUpdateParams
	if err := json.Unmarshal(createNotif.Params, &createQueue); err != nil {
		t.Fatalf("decode create queue_update: %v", err)
	}
	if !createQueue.Paused || len(createQueue.Items) != 0 {
		t.Fatalf("create initial queue_update = %+v, want paused=true items=[]", createQueue)
	}

	// Add an item so subsequent attach/view/takeover pushes carry it.
	mustRPC(t, ctrl1, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "visible on join"})

	// 2. sessions_view pushes current queue state.
	viewer := dialRawHub(t, h)
	viewResp, viewNotes := rpcRoundTripCollecting(t, viewer, "view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: created.SessionID})
	if viewResp.Error != "" {
		t.Fatalf("sessions_view: %s", viewResp.Error)
	}
	viewNotif := findOrWaitNotification(t, viewer, viewNotes, wire.NotifyQueueUpdate)
	var viewQueue wire.QueueUpdateParams
	if err := json.Unmarshal(viewNotif.Params, &viewQueue); err != nil {
		t.Fatalf("decode view queue_update: %v", err)
	}
	if len(viewQueue.Items) != 1 || viewQueue.Items[0].Text != "visible on join" {
		t.Fatalf("view initial queue_update = %+v", viewQueue)
	}

	// 3. warm sessions_takeover pushes current queue state.
	ctrl2 := dialRawHub(t, h)
	takeResp, takeNotes := rpcRoundTripCollecting(t, ctrl2, "takeover", wire.MethodSessionsTakeover, wire.SessionsTakeoverParams{SessionID: created.SessionID})
	if takeResp.Error != "" {
		t.Fatalf("sessions_takeover: %s", takeResp.Error)
	}
	takeNotif := findOrWaitNotification(t, ctrl2, takeNotes, wire.NotifyQueueUpdate)
	var takeQueue wire.QueueUpdateParams
	if err := json.Unmarshal(takeNotif.Params, &takeQueue); err != nil {
		t.Fatalf("decode takeover queue_update: %v", err)
	}
	if len(takeQueue.Items) != 1 || takeQueue.Items[0].Text != "visible on join" {
		t.Fatalf("takeover initial queue_update = %+v", takeQueue)
	}

	// 4. detach ctrl2, then warm sessions_attach from ctrl3 pushes current queue state.
	mustRPC(t, ctrl2, "detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: created.SessionID})
	ctrl3 := dialRawHub(t, h)
	attachResp, attachNotes := rpcRoundTripCollecting(t, ctrl3, "attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: created.SessionID})
	if attachResp.Error != "" {
		t.Fatalf("warm sessions_attach: %s", attachResp.Error)
	}
	attachNotif := findOrWaitNotification(t, ctrl3, attachNotes, wire.NotifyQueueUpdate)
	var attachQueue wire.QueueUpdateParams
	if err := json.Unmarshal(attachNotif.Params, &attachQueue); err != nil {
		t.Fatalf("decode warm attach queue_update: %v", err)
	}
	if len(attachQueue.Items) != 1 || attachQueue.Items[0].Text != "visible on join" {
		t.Fatalf("warm attach initial queue_update = %+v", attachQueue)
	}
}

// TestHubLiveQueueNoticeAndPromptNotifications verifies B3 on the hub side:
// emitQueueNotice broadcasts queue_notice and sendUserPrompt (via queue_send)
// broadcasts queue_prompt to live connected clients without duplicating entries
// in the canonical transcript_tail snapshot.
func TestHubLiveQueueNoticeAndPromptNotifications(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	ctrl := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, ctrl, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	rt := h.sup.runtimeFor(created.SessionID)

	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: created.SessionID})

	// 1. Hub-emitted queue notice reaches live viewer immediately.
	rt.emitQueueNotice("queue: item q-0 ready — /queue_unpause to start, or open /queue")
	noticeFrame := findOrWaitNotification(t, viewer, nil, wire.NotifyQueueNotice)
	var notice wire.QueueNoticeParams
	if err := json.Unmarshal(noticeFrame.Params, &notice); err != nil {
		t.Fatalf("decode queue_notice: %v", err)
	}
	if !strings.Contains(notice.Text, "item q-0 ready") {
		t.Fatalf("queue_notice text = %q", notice.Text)
	}

	// 2. Manual queue_send (sendUserPrompt) broadcasts queue_prompt to live clients.
	added := decodeQueueResult(t, mustRPC(t, ctrl, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "run diagnostic"}))
	sendResp, sendNotes := rpcRoundTripCollecting(t, ctrl, "q-send", wire.MethodQueueSend, wire.QueueSendParams{
		ID:     added.Items[0].ID,
		TurnID: "turn-live-prompt",
	})
	if sendResp.Error != "" {
		t.Fatalf("queue_send: %s", sendResp.Error)
	}
	promptFrame := findOrWaitNotification(t, ctrl, sendNotes, wire.NotifyQueuePrompt)
	var prompt wire.QueuePromptParams
	if err := json.Unmarshal(promptFrame.Params, &prompt); err != nil {
		t.Fatalf("decode queue_prompt: %v", err)
	}
	if prompt.TurnID != "turn-live-prompt" || prompt.ItemID != "user:turn-live-prompt" || prompt.Text != "run diagnostic" {
		t.Fatalf("queue_prompt = %+v", prompt)
	}

	// Wait for the turn to finish and confirm canonical transcript_tail has
	// exactly one user message for user:turn-live-prompt (no duplicates).
	waitFor(t, "queue_send turn settles", func() bool {
		return rt.isIdleForAutoAdvance()
	})
	tailResp := mustRPC(t, ctrl, "tail", wire.MethodTranscriptTail, wire.TranscriptTailParams{Limit: 50})
	var tail wire.TranscriptTailResult
	if err := json.Unmarshal(tailResp.Result, &tail); err != nil {
		t.Fatalf("decode transcript_tail: %v", err)
	}
	promptCount, noticeCount := 0, 0
	for _, it := range tail.Window.Items {
		if it.ID == "user:turn-live-prompt" {
			promptCount++
		}
		if strings.Contains(it.Text, "item q-0 ready") {
			noticeCount++
		}
	}
	if promptCount != 1 || noticeCount != 1 {
		t.Fatalf("transcript_tail counts: prompt=%d notice=%d, want 1 and 1", promptCount, noticeCount)
	}
}

// TestQueueSendRejectedWhileSessionPaused verifies that manual queue_send
// respects the opportunistic session pause gate (CP3) just like handleSend,
// and /queue_unpause while paused defers auto-advance until /unpause.
func TestQueueSendRejectedWhileSessionPaused(t *testing.T) {
	server := okMockServer(t)
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	ctrl := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, ctrl, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	rt := h.sup.runtimeFor(created.SessionID)

	added := decodeQueueResult(t, mustRPC(t, ctrl, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "paused task"}))
	itemID := added.Items[0].ID

	// Pause the session.
	mustRPC(t, ctrl, "pause", wire.MethodPause, struct{}{})

	// Manual queue_send must be rejected while session is paused.
	sendResp := rpcRoundTrip(t, ctrl, "q-send", wire.MethodQueueSend, wire.QueueSendParams{ID: itemID})
	if sendResp.Error == "" || !strings.Contains(sendResp.Error, "session is paused") {
		t.Fatalf("queue_send while session paused error = %q, want session-paused rejection", sendResp.Error)
	}
	if got := stateOf(t, rt.Queue, itemID); got != wire.ItemStateTodo {
		t.Fatalf("item state after rejected queue_send = %v, want todo", got)
	}

	// Queue unpause while session is paused must defer auto-advance until session /unpause.
	mustRPC(t, ctrl, "q-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})
	time.Sleep(100 * time.Millisecond)
	if got := stateOf(t, rt.Queue, itemID); got != wire.ItemStateTodo {
		t.Fatalf("queue_unpause while session paused dispatched early: state = %v, want todo", got)
	}

	// Session /unpause replays the deferred idle boundary and claims the item.
	mustRPC(t, ctrl, "unpause", wire.MethodUnpause, struct{}{})
	waitFor(t, "deferred item claimed after session /unpause", func() bool {
		return stateOf(t, rt.Queue, itemID) != wire.ItemStateTodo
	})
}
