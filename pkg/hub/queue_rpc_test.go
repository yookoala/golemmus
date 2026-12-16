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
	"testing"
	"time"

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

	// Add an item while paused (default), then unpause: both mutations must
	// have driven the notifier → coordinator save.
	mustRPC(t, controller, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "persist me"})
	mustRPC(t, controller, "q-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})

	row := queueRow(t, database, sessionID)
	var stored persistedQueue
	if err := json.Unmarshal(row.Queue, &stored); err != nil {
		t.Fatalf("decode stored queue: %v (raw %s)", err, row.Queue)
	}
	if stored.Paused {
		t.Fatal("stored queue should carry paused=false after queue_set_paused(false)")
	}
	if len(stored.Items) != 1 || stored.Items[0].Text != "persist me" || stored.Items[0].State != string(wire.ItemStateTodo) {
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
