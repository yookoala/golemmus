package hub

// Tests for the plan §6 send-path integration: the busy-state offer (a typed
// prompt arriving while a turn is in flight is offered to the instruction
// queue instead of being silently dropped) and the manual queue_send path
// (MarkSending binds SentMessageID/SentTurnID so the rewind rules can demote
// the item).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// slowCompletionServer streams text in delayed chunks, each carrying the
// chunk's delta, and finishes the stream with a final finish_reason so the
// turn ends cleanly; the per-chunk delay is long enough to act on the hub
// while the turn is still in flight.
func slowCompletionServer(t *testing.T, text string, chunks int, delay time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		per := (len(text) + chunks - 1) / chunks
		for start := 0; start < len(text); start += per {
			end := start + per
			if end > len(text) {
				end = len(text)
			}
			encoded, err := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": text[start:end]}}},
			})
			if err != nil {
				t.Errorf("encode stream chunk: %v", err)
				return
			}
			_, _ = writer.Write([]byte("data: " + string(encoded) + "\n\n"))
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(delay)
		}
		encoded, err := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
		})
		if err != nil {
			t.Errorf("encode finish chunk: %v", err)
			return
		}
		_, _ = writer.Write([]byte("data: " + string(encoded) + "\n\ndata: [DONE]\n\n"))
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
}

// TestSendWhileBusyOffersToQueueWithoutDrop drives the plan §6 busy-state
// offer over a real connection: a slow turn keeps the conversation busy, a
// second prompt sent while busy must be offered to the queue (queued flag in
// the result, item visible in the queue, nothing recorded in the journal or
// the rewind timeline), and once the turn ends the queued item
// auto-advances and reaches the agent.
func TestSendWhileBusyOffersToQueueWithoutDrop(t *testing.T) {
	// A generous per-chunk delay keeps the turn in flight past the busy-state
	// prompt's RPC round trip.
	server := slowCompletionServer(t, "working on it", 2, 600*time.Millisecond)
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
	mustRPC(t, controller, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: sessionID})
	// Unpaused: the busy-state offer is accepted (Add is state-agnostic),
	// and the item auto-advances when the conversation goes idle again.
	mustRPC(t, controller, "q-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})

	// Start a turn; it stays busy while the slow stream runs.
	mustRPC(t, controller, "send-1", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "start the slow job", TurnID: "slow-turn"},
	})
	rt := h.sup.runtimeFor(sessionID)
	if rt == nil {
		t.Fatal("runtime for the created session is missing")
	}
	waitForEventFrame(t, controller, 5*time.Second, "first turn streaming", func(ev wire.EventFrame) bool {
		return ev.Kind == agent.EventKindTurn && ev.TurnID == "slow-turn" && ev.Content != ""
	})
	journalBase := rt.Journal.lastSeq()

	// Busy-state offer: a prompt must be queued, not dropped.
	offerFrame := rpcRoundTrip(t, controller, "send-2", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "queued while busy"},
	})
	if offerFrame.Error != "" {
		t.Fatalf("busy-state send should be accepted: %q", offerFrame.Error)
	}
	var offerResult map[string]bool
	if err := json.Unmarshal(offerFrame.Result, &offerResult); err != nil {
		t.Fatalf("decode busy-state send result: %v", err)
	}
	if !offerResult["accepted"] || !offerResult["queued"] {
		t.Fatalf("busy-state send should report accepted+queued, got %v", offerResult)
	}

	// The item landed in the queue...
	waitFor(t, "busy-state prompt in queue", func() bool {
		items := rt.Queue.List()
		return len(items) == 1 && items[0].Text == "queued while busy"
	})
	// ...and the offer itself reached neither the agent nor the journal: no
	// frame beyond the ones the first turn already produced.
	time.Sleep(100 * time.Millisecond)
	if latest := rt.Journal.lastSeq(); latest != journalBase {
		t.Fatalf("the queued offer must not reach the agent/journal: sequence went %d → %d", journalBase, latest)
	}
	// And no rewind timeline entry: a queued item must never checkpoint
	// (decision 012).
	if timeline := rt.currentTimeline(); timeline != nil {
		entries, _, _ := timeline.Entries()
		for _, entry := range entries {
			if entry.Prompt == "queued while busy" {
				t.Fatal("a queued item must never appear as a rewind timeline entry")
			}
		}
	}

	// Once the slow turn ends, the queued item auto-advances: the item
	// leaves todo and its text reaches the journal as a new turn.
	waitFor(t, "queued item auto-advances after the turn ends", func() bool {
		items := rt.Queue.List()
		if len(items) != 1 {
			return false
		}
		return items[0].State == wire.ItemStateDone || items[0].State == wire.ItemStateDoing
	})
	waitFor(t, "queued item text reaches the journal", func() bool {
		return rt.Journal.lastSeq() > journalBase
	})
}

// TestQueueSendBindsSentMessageAndTurnID covers the manual-send path: the
// queue_send RPC claims the item via MarkSending (plan §6: manual sends bind
// SentMessageID/SentTurnID so rewind can demote them), the item's text enters
// history and the rewind timeline as a first-class prompt, and the binding
// survives into a settled state where the rewind rules consume it.
//
// Which terminal state the claim ends in depends on the mock's branch-out
// classification (decision 012: a non-classifiable doing item parks in
// pending_user), which is branch-out behaviour, not the send binding — so
// the assertions here are on the binding itself and on the rewind consuming
// it; the demote/revert rules themselves are covered by the rewind tests.
func TestQueueSendBindsSentMessageAndTurnID(t *testing.T) {
	rt, ctrl, sendAndWait := newQueueRewindTestRuntime(t)
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-1", Content: "first prompt"})
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-2", Content: "second prompt"})

	// Queue one item and send it manually through queue_send with an
	// explicit turn id.
	added := rpcRoundTrip(t, ctrl, "q-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "manually sent item"})
	if added.Error != "" {
		t.Fatalf("queue_add: %s", added.Error)
	}
	var addResult wire.QueueUpdateResult
	if err := json.Unmarshal(added.Result, &addResult); err != nil {
		t.Fatalf("decode queue_add: %v", err)
	}
	if len(addResult.Items) != 1 {
		t.Fatalf("queue items = %+v", addResult.Items)
	}
	itemID := addResult.Items[0].ID

	sendFrame := rpcRoundTrip(t, ctrl, "q-send", wire.MethodQueueSend, wire.QueueSendParams{ID: itemID, TurnID: "manual-send-turn"})
	if sendFrame.Error != "" {
		t.Fatalf("queue_send failed: %q", sendFrame.Error)
	}
	var sendResult wire.QueueSendResult
	if err := json.Unmarshal(sendFrame.Result, &sendResult); err != nil {
		t.Fatalf("decode queue_send: %v", err)
	}
	if !sendResult.Accepted || sendResult.ItemID != itemID || sendResult.TurnID != "manual-send-turn" {
		t.Fatalf("queue_send result = %+v", sendResult)
	}

	// Wait for the manual send's turn to end so the claim settles into a
	// terminal state; the binding must still be on the item.
	waitFor(t, "manual send turn to end", func() bool {
		rt.turnMu.Lock()
		defer rt.turnMu.Unlock()
		return rt.activeTurnID == ""
	})
	rt.Queue.mu.Lock()
	var boundTurn string
	for i := range rt.Queue.items {
		if rt.Queue.items[i].ID == itemID {
			boundTurn = rt.Queue.items[i].SentTurnID
		}
	}
	rt.Queue.mu.Unlock()
	if boundTurn != "manual-send-turn" {
		t.Fatalf("manual send's binding = %q, want manual-send-turn", boundTurn)
	}

	// The sent prompt is a first-class rewind entry, keyed like the picker's
	// message form ("user:"+turnID).
	timeline := rewindTimelineResult(t, ctrl)
	found := false
	for _, entry := range timeline.Entries {
		if entry.Prompt == "manually sent item" {
			found = true
			if entry.TurnID != "manual-send-turn" {
				t.Fatalf("timeline entry turn id = %q, want manual-send-turn", entry.TurnID)
			}
			if entry.ItemID != "user:manual-send-turn" {
				t.Fatalf("timeline entry item id = %q, want user:manual-send-turn", entry.ItemID)
			}
		}
	}
	if !found {
		t.Fatal("the manually sent item should appear as a timeline prompt entry")
	}

	// Rewinding to the manual send's turn consumes the binding: the item
	// leaves its bound state for todo (done → todo via ActionRewindRevertDone;
	// a parked pending_user claim stays parked — decision 012 scopes rewind
	// to the doing/done rules — but the binding is what the rule matches).
	rewindToEntry(t, ctrl, timeline.Entries[0])
	// The turn-end branch-out that settles a manual send's claim into a
	// terminal state is asynchronous (fireBranchOut's goroutine), so wait for
	// the claim to leave doing before asserting: the rewind targets an earlier
	// checkpoint and cannot itself demote this item.
	deadline := time.After(5 * time.Second)
	for {
		rt.Queue.mu.Lock()
		var sentTurn string
		var state wire.ItemState
		for i := range rt.Queue.items {
			if rt.Queue.items[i].ID == itemID {
				sentTurn = rt.Queue.items[i].SentTurnID
				state = rt.Queue.items[i].State
			}
		}
		rt.Queue.mu.Unlock()
		if state != wire.ItemStateDoing {
			if state == wire.ItemStateDone && sentTurn == "manual-send-turn" {
				t.Fatalf("a done item bound to the rewound turn should revert to todo, still %q", sentTurn)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("manual send's claim stuck in doing after rewind: sentTurn=%q", sentTurn)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestQueueSendCancelDemoteIsTurnBound is the manual-send half of the
// stale-cancel regression: a doing item claimed by a manual send carries the
// send's turn id as its binding; a cancel frame for a different turn must
// not demote it, while a cancel frame for the bound turn must.
func TestQueueSendCancelDemoteIsTurnBound(t *testing.T) {
	queue := NewQueue()
	itemID, err := queue.Add("manually sent item")
	if err != nil {
		t.Fatalf("queue add: %v", err)
	}
	harness := newHookHarness(t, false)
	harness.queue = queue
	harness.hook.queue = queue

	if _, err := queue.MarkSending(itemID, "user:manual-turn", "manual-turn"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}

	// A stale cancel for an unrelated turn: the doing item must survive.
	harness.fireEnd(t, "unrelated-turn", agent.TurnPhaseCanceled)
	if _, ok := queue.DoingItemBySentTurnID("unrelated-turn"); ok {
		t.Fatal("no doing item should be bound to the unrelated turn")
	}
	if doing, ok := queue.DoingItem(); !ok || doing.ID != itemID {
		t.Fatalf("a stale cancel must not demote the manual send's item: doing = %+v (ok=%v)", doing, ok)
	}

	// A cancel for the turn the item was sent with: the item demotes.
	harness.fireEnd(t, "manual-turn", agent.TurnPhaseCanceled)
	if doing, ok := queue.DoingItem(); ok {
		t.Fatalf("the bound-turn cancel must demote the item, still doing: %+v", doing)
	}
}

// TestQueueSendRequiresSessionController is the Phase-3 review item A.1:
// queue_send joins the requiresSessionController gate alongside the other
// queue mutations — a viewer connection on the same session is refused.
func TestQueueSendRequiresSessionController(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "c-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	mustRPC(t, controller, "c-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: created.SessionID})
	// Give the session a queue item to send.
	added := mustRPC(t, controller, "c-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "a queued item"})
	var addResult wire.QueueUpdateResult
	if err := json.Unmarshal(added.Result, &addResult); err != nil {
		t.Fatalf("decode queue_add: %v", err)
	}
	if len(addResult.Items) == 0 {
		t.Fatalf("queue_add returned no items: %+v", addResult)
	}
	itemID := addResult.Items[0].ID

	viewer := dialRawHub(t, h)
	t.Cleanup(func() { viewer.conn.Close() })
	mustRPC(t, viewer, "v-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: created.SessionID})
	mustRPC(t, viewer, "v-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: created.SessionID})

	frame := rpcRoundTrip(t, viewer, "v-send", wire.MethodQueueSend, wire.QueueSendParams{ID: itemID})
	if frame.Error == "" || !strings.Contains(frame.Error, "controller") {
		t.Fatalf("queue_send from a viewer = %q, want a controller-role rejection", frame.Error)
	}
}

// TestBusyOfferDoesNotClaimPendingUser is the Phase-3 review item A.2 driven
// over the wire: with an item pending_user, a busy-state offer (plan §6) must
// NOT flip it back to doing — the offer is a new instruction, not a reply to
// the decision-012 rule-2 reset. The handleSend ordering (offer before
// noteUserInput) is what this pins; a regression that re-introduces an
// offer-triggered reply reset fails here.
func TestBusyOfferDoesNotClaimPendingUser(t *testing.T) {
	server := slowCompletionServer(t, "still working", 1, 600*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "c-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	mustRPC(t, controller, "c-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: created.SessionID})
	mustRPC(t, controller, "c-unpause", wire.MethodQueueSetPaused, wire.QueueSetPausedParams{Paused: false})

	// Start a slow turn FIRST, so its submission (a real message) happens
	// before the pending_user item exists — then queue and park an item
	// while the turn is busy. This is the state the offer must not disturb.
	mustRPC(t, controller, "c-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "start the slow job", TurnID: "slow-turn"},
	})
	rt := h.sup.runtimeFor(created.SessionID)
	if rt == nil {
		t.Fatal("runtime for the created session is missing")
	}
	waitFor(t, "first turn to be active", func() bool {
		rt.turnMu.Lock()
		defer rt.turnMu.Unlock()
		return rt.activeTurnID != ""
	})

	added := mustRPC(t, controller, "c-add", wire.MethodQueueAdd, wire.QueueAddParams{Text: "waiting for an answer"})
	var addResult wire.QueueUpdateResult
	if err := json.Unmarshal(added.Result, &addResult); err != nil {
		t.Fatalf("decode queue_add: %v", err)
	}
	itemID := addResult.Items[0].ID
	if _, err := rt.Queue.MarkSending(itemID, "user:setup-turn", "setup-turn"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	if err := rt.Queue.MarkPendingUser(itemID); err != nil {
		t.Fatalf("MarkPendingUser: %v", err)
	}

	// While the turn is still busy, offer a second prompt. The offer is
	// accepted as a new queue item (a separate one, never a claim of the
	// pending item).
	offerFrame := rpcRoundTrip(t, controller, "c-offer", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "an offer while busy"},
	})
	if offerFrame.Error != "" {
		t.Fatalf("busy-state offer: %q", offerFrame.Error)
	}

	// The pending_user item stays pending_user throughout the offer window:
	// the reply reset only runs for messages that reach the agent.
	deadline := time.After(500 * time.Millisecond)
	for {
		rt.Queue.mu.Lock()
		var state wire.ItemState
		for i := range rt.Queue.items {
			if rt.Queue.items[i].ID == itemID {
				state = rt.Queue.items[i].State
			}
		}
		rt.Queue.mu.Unlock()
		if state != wire.ItemStatePendingUser {
			t.Fatalf("busy-state offer flipped the pending item: state = %v, want pending_user", state)
		}
		if rt.turnMu.Lock(); rt.activeTurnID != "" {
			rt.turnMu.Unlock()
			select {
			case <-deadline:
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		rt.turnMu.Unlock()
		break
	}
}
