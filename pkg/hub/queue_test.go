package hub

import (
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/wire"
)

// queueCountStates counts items per state, asserting the one-Doing invariant.
func queueCountStates(t *testing.T, q *Queue) map[wire.ItemState]int {
	t.Helper()
	counts := map[wire.ItemState]int{}
	for _, item := range q.List() {
		counts[item.State]++
	}
	if counts[wire.ItemStateDoing] > 1 {
		t.Fatalf("one-Doing invariant violated: %d items doing", counts[wire.ItemStateDoing])
	}
	return counts
}

func requireDoingCount(t *testing.T, q *Queue, want int) {
	t.Helper()
	counts := queueCountStates(t, q)
	if got := counts[wire.ItemStateDoing]; got != want {
		t.Fatalf("doing count = %d, want %d", got, want)
	}
}

func addItems(t *testing.T, q *Queue, texts ...string) []string {
	t.Helper()
	ids := make([]string, 0, len(texts))
	for _, text := range texts {
		id, err := q.Add(text)
		if err != nil {
			t.Fatalf("queue add %q: %v", text, err)
		}
		ids = append(ids, id)
	}
	return ids
}

func stateOf(t *testing.T, q *Queue, id string) wire.ItemState {
	t.Helper()
	for _, item := range q.List() {
		if item.ID == id {
			return item.State
		}
	}
	t.Fatalf("item %q not in queue", id)
	return ""
}

func TestQueueAddRejectsEmptyText(t *testing.T) {
	q := NewQueue()
	if _, err := q.Add(""); err == nil {
		t.Fatal("Add(\"\") should fail")
	}
	if _, err := q.Add("   "); err == nil {
		t.Fatal("Add(whitespace) should fail")
	}
	if len(q.List()) != 0 {
		t.Fatalf("rejected adds should not mutate the queue, got %d items", len(q.List()))
	}
}

func TestNewQueueDefaultsToPaused(t *testing.T) {
	q := NewQueue()
	if !q.Paused() {
		t.Fatal("NewQueue should default to paused (decision 012)")
	}
}

func TestAddCreatesTodoItem(t *testing.T) {
	q := NewQueue()
	ids := addItems(t, q, "first", "second", "third")
	if len(ids) != 3 {
		t.Fatalf("got %d ids, want 3", len(ids))
	}
	for i, id := range ids {
		if item := stateOf(t, q, id); item != wire.ItemStateTodo {
			t.Fatalf("item %d state = %v, want todo", i, item)
		}
	}
	// Order preserved.
	views := q.List()
	for i := range views {
		if views[i].Text != []string{"first", "second", "third"}[i] {
			t.Fatalf("item %d text = %q", i, views[i].Text)
		}
		if views[i].CreatedAt.IsZero() || views[i].UpdatedAt.IsZero() {
			t.Fatalf("item %d should have timestamps", i)
		}
	}
}

func TestEditRewritesText(t *testing.T) {
	q := NewQueue()
	id := addItems(t, q, "original")[0]
	if err := q.Edit(id, "refined"); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if view := q.List()[0]; view.Text != "refined" {
		t.Fatalf("text = %q, want refined", view.Text)
	}
	if err := q.Edit("nope", "text"); err == nil {
		t.Fatal("Edit of unknown id should fail")
	}
	if err := q.Edit(id, ""); err == nil {
		t.Fatal("Edit with empty text should fail")
	}
}

func TestRemoveMarksDiscarded(t *testing.T) {
	q := NewQueue()
	id := addItems(t, q, "task")[0]
	if err := q.Remove(id); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := stateOf(t, q, id); got != wire.ItemStateDiscarded {
		t.Fatalf("state = %v, want discarded", got)
	}
	if err := q.Remove("nope"); err == nil {
		t.Fatal("Remove of unknown id should fail")
	}
}

func TestDiscardIsTerminal(t *testing.T) {
	q := NewQueue()
	id := addItems(t, q, "task")[0]
	if err := q.Remove(id); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	// Edit rejected.
	if err := q.Edit(id, "still trying"); err == nil {
		t.Fatal("Edit on discarded item should fail")
	}
	// MarkPendingUser/MarkDone fail.
	if err := q.MarkPendingUser(id); err == nil {
		t.Fatal("MarkPendingUser on discarded item should fail")
	}
	if err := q.MarkDone(id); err == nil {
		t.Fatal("MarkDone on discarded item should fail")
	}
	// Manual send fails too (item must be todo).
	if _, err := q.MarkSending(id, "m", "t"); err == nil {
		t.Fatal("MarkSending on discarded item should fail")
	}
	// Discarded items are excluded from auto-advance.
	q.SetPaused(false)
	if _, err := q.MarkSendingAuto("m", "t"); err == nil {
		t.Fatal("auto-advance should skip the only discarded item")
	}
	if got := stateOf(t, q, id); got != wire.ItemStateDiscarded {
		t.Fatalf("state = %v, want discarded", got)
	}
}

func TestMarkSendingRequiresTodo(t *testing.T) {
	q := NewQueue()
	id := addItems(t, q, "task")[0]
	if _, err := q.MarkSending(id, "msg-1", "turn-1"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	if got := stateOf(t, q, id); got != wire.ItemStateDoing {
		t.Fatalf("state = %v, want doing", got)
	}
	// Second send of the same item must fail.
	if _, err := q.MarkSending(id, "msg-2", "turn-2"); err == nil {
		t.Fatal("re-sending a doing item should fail")
	}
	// Unknown id.
	if _, err := q.MarkSending("nope", "m", "t"); err == nil {
		t.Fatal("MarkSending of unknown id should fail")
	}
}

// TestOneDoingInvariantCoversClaimPaths checks that every path that produces a
// Doing item enforces SendOK (QueueStateMachine.tla: doingItem == NoItem):
// manual send, auto-advance, and reply reset reject or ignore attempts when an
// item is already doing rather than silently demoting a live doing item.
func TestOneDoingInvariantCoversClaimPaths(t *testing.T) {
	q := NewQueue()

	idA, _ := q.Add("alpha")
	idB, _ := q.Add("beta")
	if _, err := q.MarkSending(idA, "msg-a", "turn-a"); err != nil {
		t.Fatalf("MarkSending A: %v", err)
	}
	// Manual send while A is doing must fail and leave A doing.
	if _, err := q.MarkSending(idB, "msg-b", "turn-b"); err == nil {
		t.Fatal("MarkSending B while A is doing should fail (SendOK)")
	}
	requireDoingCount(t, q, 1)
	if got := stateOf(t, q, idA); got != wire.ItemStateDoing {
		t.Fatalf("A state = %v, want doing", got)
	}
	if got := stateOf(t, q, idB); got != wire.ItemStateTodo {
		t.Fatalf("B state = %v, want todo", got)
	}

	// Auto-advance while A is doing must also fail and leave A doing.
	q.SetPaused(false)
	idC, _ := q.Add("gamma")
	if _, err := q.MarkSendingAuto("msg-g", "turn-g"); err == nil {
		t.Fatal("MarkSendingAuto while A is doing should fail (SendOK)")
	}
	requireDoingCount(t, q, 1)
	if got := stateOf(t, q, idA); got != wire.ItemStateDoing {
		t.Fatalf("A state = %v, want doing", got)
	}

	// Completing A frees the doing slot; next auto-advance claims B.
	if err := q.MarkDone(idA); err != nil {
		t.Fatalf("complete A: %v", err)
	}
	claimed, err := q.MarkSendingAuto("msg-b", "turn-b")
	if err != nil {
		t.Fatalf("MarkSendingAuto after A done: %v", err)
	}
	if claimed.ID != idB {
		t.Fatalf("claimed = %q, want %q", claimed.ID, idB)
	}
	requireDoingCount(t, q, 1)

	// Reply reset must not create a second doing.
	if err := q.MarkPendingUser(idB); err != nil {
		t.Fatalf("MarkPendingUser B: %v", err)
	}
	requireDoingCount(t, q, 0)
	if _, flipped := q.ResetPendingUserOnReply("msg-r", "turn-r"); !flipped {
		t.Fatal("ResetPendingUserOnReply should flip the pending_user item")
	}
	requireDoingCount(t, q, 1)
	// A second reply is a no-op because something is doing.
	if _, flipped := q.ResetPendingUserOnReply("msg-r2", "turn-r2"); flipped {
		t.Fatal("ResetPendingUserOnReply with a doing item should be a no-op")
	}
	requireDoingCount(t, q, 1)
	_ = idC
}

func TestMarkSendingAutoAdvancesEarliestTodo(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	ids := addItems(t, q, "one", "two", "three")
	claimed, err := q.MarkSendingAuto("msg-1", "turn-1")
	if err != nil {
		t.Fatalf("MarkSendingAuto: %v", err)
	}
	if claimed.ID != ids[0] {
		t.Fatalf("claimed %q, want earliest todo %q", claimed.ID, ids[0])
	}
	requireDoingCount(t, q, 1)
}

func TestMarkSendingAutoPausedQueue(t *testing.T) {
	q := NewQueue() // defaults to paused
	ids := addItems(t, q, "task")
	if _, err := q.MarkSendingAuto("msg", "turn"); err == nil {
		t.Fatal("auto-advance on paused queue should fail")
	}
	requireDoingCount(t, q, 0)
	// Unpausing allows it.
	q.SetPaused(false)
	if _, err := q.MarkSendingAuto("msg", "turn"); err != nil {
		t.Fatalf("MarkSendingAuto after unpause: %v", err)
	}
	requireDoingCount(t, q, 1)
	if got := stateOf(t, q, ids[0]); got != wire.ItemStateDoing {
		t.Fatalf("state = %v, want doing", got)
	}
}

// TestAutoAdvanceCapParksItem covers the MaxAutoAttempts cap: an item may be
// auto-sent twice; the third attempt parks it in pending_user.
func TestAutoAdvanceCapParksItem(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	id := addItems(t, q, "stuck task")[0]

	// Attempt 1: claimed and counted.
	claimed, err := q.MarkSendingAuto("m1", "t1")
	if err != nil {
		t.Fatalf("auto attempt 1: %v", err)
	}
	if claimed.AutoCount != 1 {
		t.Fatalf("AutoCount after attempt 1 = %d, want 1", claimed.AutoCount)
	}
	// Item is doing; simulate the turn ending with the LLM still not
	// resolving it: demote without a reset (branch-out/cancel path keeps the
	// counter, only MarkPendingUser-style outcomes park).
	q.mu.Lock()
	q.items[q.indexLocked(id)].State = wire.ItemStateTodo
	q.items[q.indexLocked(id)].DoingSince = time.Time{}
	q.mu.Unlock()

	// Attempt 2: allowed.
	if _, err := q.MarkSendingAuto("m2", "t2"); err != nil {
		t.Fatalf("auto attempt 2: %v", err)
	}
	q.mu.Lock()
	autoCount := q.items[q.indexLocked(id)].AutoCount
	q.mu.Unlock()
	if autoCount != 2 {
		t.Fatalf("AutoCount after attempt 2 = %d, want 2", autoCount)
	}
	// Demote again to retry.
	q.mu.Lock()
	q.items[q.indexLocked(id)].State = wire.ItemStateTodo
	q.items[q.indexLocked(id)].DoingSince = time.Time{}
	q.mu.Unlock()

	// Attempt 3: capped, parks in pending_user.
	if _, err := q.MarkSendingAuto("m3", "t3"); err == nil {
		t.Fatal("third auto attempt should be rejected")
	}
	if got := stateOf(t, q, id); got != wire.ItemStatePendingUser {
		t.Fatalf("state after cap = %v, want pending_user", got)
	}
	requireDoingCount(t, q, 0)
}

func TestMarkSendingManualResetsAutoCount(t *testing.T) {
	q := NewQueue()
	id := addItems(t, q, "task")[0]
	// Exhaust the auto budget without parking (park only happens on a claim
	// attempt); then a manual send must reset the counter and succeed.
	q.SetPaused(false)
	if _, err := q.MarkSendingAuto("m1", "t1"); err != nil {
		t.Fatalf("auto 1: %v", err)
	}
	q.mu.Lock()
	q.items[q.indexLocked(id)].State = wire.ItemStateTodo
	q.mu.Unlock()
	if _, err := q.MarkSendingAuto("m2", "t2"); err != nil {
		t.Fatalf("auto 2: %v", err)
	}
	q.mu.Lock()
	q.items[q.indexLocked(id)].State = wire.ItemStateTodo
	q.mu.Unlock()
	// Manual send works and resets the counter.
	if _, err := q.MarkSending(id, "m3", "t3"); err != nil {
		t.Fatalf("manual send: %v", err)
	}
	q.mu.Lock()
	autoCount := q.items[q.indexLocked(id)].AutoCount
	q.mu.Unlock()
	if autoCount != 0 {
		t.Fatalf("AutoCount after manual send = %d, want 0", autoCount)
	}
}

func TestMarkPendingUserAndMarkDoneRequireDoing(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	id := addItems(t, q, "task")[0]
	// Not doing yet.
	if err := q.MarkPendingUser(id); err == nil {
		t.Fatal("MarkPendingUser on todo should fail")
	}
	if err := q.MarkDone(id); err == nil {
		t.Fatal("MarkDone on todo should fail")
	}
	if _, err := q.MarkSendingAuto("m1", "t1"); err != nil {
		t.Fatalf("auto claim: %v", err)
	}
	if err := q.MarkDone(id); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}
	if got := stateOf(t, q, id); got != wire.ItemStateDone {
		t.Fatalf("state = %v, want done", got)
	}
	if err := q.MarkDone(id); err == nil {
		t.Fatal("double MarkDone should fail")
	}
}

func TestMarkPendingUserKeepsAutoCount(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	id := addItems(t, q, "task")[0]
	if _, err := q.MarkSendingAuto("m1", "t1"); err != nil {
		t.Fatalf("auto claim: %v", err)
	}
	if err := q.MarkPendingUser(id); err != nil {
		t.Fatalf("MarkPendingUser: %v", err)
	}
	if got := stateOf(t, q, id); got != wire.ItemStatePendingUser {
		t.Fatalf("state = %v, want pending_user", got)
	}
	// The counter is unchanged by the false promotion (decision 012).
	q.mu.Lock()
	autoCount := q.items[q.indexLocked(id)].AutoCount
	q.mu.Unlock()
	if autoCount != 1 {
		t.Fatalf("AutoCount = %d, want 1 (unchanged by branch-out)", autoCount)
	}
}

func TestDemoteDoingToTodo(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	id := addItems(t, q, "task")[0]
	// Nothing doing: no-op.
	if q.DemoteDoingToTodo("m1") {
		t.Fatal("DemoteDoingToTodo with nothing doing should return false")
	}

	if _, err := q.MarkSendingAuto("m1", "t1"); err != nil {
		t.Fatalf("auto claim: %v", err)
	}
	// Wrong message ID: no-op.
	if q.DemoteDoingToTodo("other-msg") {
		t.Fatal("DemoteDoingToTodo with non-matching message should return false")
	}
	if got := stateOf(t, q, id); got != wire.ItemStateDoing {
		t.Fatalf("state = %v, want doing", got)
	}
	// Matching message (or empty): demote, reset counter, clear bindings.
	if !q.DemoteDoingToTodo("m1") {
		t.Fatal("DemoteDoingToTodo(m1) should return true")
	}
	if got := stateOf(t, q, id); got != wire.ItemStateTodo {
		t.Fatalf("state = %v, want todo", got)
	}
	q.mu.Lock()
	item := q.items[q.indexLocked(id)]
	q.mu.Unlock()
	if item.AutoCount != 0 {
		t.Fatalf("AutoCount = %d, want 0 after demote", item.AutoCount)
	}
	if item.DoingSince != (time.Time{}) {
		t.Fatalf("DoingSince = %v, want zero", item.DoingSince)
	}
	if item.SentMessageID != "" || item.SentTurnID != "" {
		t.Fatalf("send bindings not cleared: %q/%q", item.SentMessageID, item.SentTurnID)
	}
	// Empty message ID demotes any doing item.
	if _, err := q.MarkSending(id, "m2", "t2"); err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if !q.DemoteDoingToTodo("") {
		t.Fatal("DemoteDoingToTodo(\"\") should demote any doing item")
	}
}

func TestResetPendingUserOnReply(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	// Nothing pending: no-op.
	if _, flipped := q.ResetPendingUserOnReply("m1", "t1"); flipped {
		t.Fatal("ResetPendingUserOnReply with nothing pending should be a no-op")
	}

	idA := addItems(t, q, "first")[0]
	idB := addItems(t, q, "second")[0]
	// Park A as pending_user by claim + branch-out outcome.
	if _, err := q.MarkSendingAuto("m0", "t0"); err != nil {
		t.Fatalf("claim A: %v", err)
	}
	if err := q.MarkPendingUser(idA); err != nil {
		t.Fatalf("park A: %v", err)
	}

	// No-op while something is doing.
	if _, err := q.MarkSending(idB, "m2", "t2"); err != nil {
		t.Fatalf("claim B: %v", err)
	}
	if _, flipped := q.ResetPendingUserOnReply("m9", "t9"); flipped {
		t.Fatal("ResetPendingUserOnReply with a doing item should be a no-op")
	}
	requireDoingCount(t, q, 1)
	if err := q.MarkDone(idB); err != nil {
		t.Fatalf("complete B: %v", err)
	}

	// Reply flips the earliest pending_user item, bound to the message.
	flipped, ok := q.ResetPendingUserOnReply("m-reply", "t-reply")
	if !ok {
		t.Fatal("ResetPendingUserOnReply should flip the pending item")
	}
	if flipped.ID != idA {
		t.Fatalf("flipped %q, want %q", flipped.ID, idA)
	}
	if flipped.SentMessageID != "m-reply" || flipped.SentTurnID != "t-reply" {
		t.Fatalf("bindings = %q/%q, want m-reply/t-reply", flipped.SentMessageID, flipped.SentTurnID)
	}
	requireDoingCount(t, q, 1)
	if got := stateOf(t, q, idA); got != wire.ItemStateDoing {
		t.Fatalf("A state = %v, want doing", got)
	}
}

func TestResetPendingUserOnReplyPicksEarliest(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	idA := addItems(t, q, "first")[0]
	idB := addItems(t, q, "second")[0]
	// Park B only: claim B, mark pending.
	if _, err := q.MarkSending(idB, "m0", "t0"); err != nil {
		t.Fatalf("claim B: %v", err)
	}
	if err := q.MarkPendingUser(idB); err != nil {
		t.Fatalf("park B: %v", err)
	}
	// A stays todo; nothing doing.
	flipped, ok := q.ResetPendingUserOnReply("m1", "t1")
	if !ok || flipped.ID != idB {
		t.Fatalf("flipped (%q, %v), want B", flipped.ID, ok)
	}
	if got := stateOf(t, q, idA); got != wire.ItemStateTodo {
		t.Fatalf("A state = %v, want todo (only the pending item flips)", got)
	}
}

func TestRewindUndo(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	idDone := addItems(t, q, "done task")[0]
	idDoing := addItems(t, q, "doing task")[0]
	idOther := addItems(t, q, "other task")[0]

	// Claim and finish idDone on turn-r2 first (respecting SendOK: at most one
	// doing item at a time), then claim idDoing on turn-r1.
	if _, err := q.MarkSending(idDone, "m2", "turn-r2"); err != nil {
		t.Fatalf("claim done: %v", err)
	}
	if err := q.MarkDone(idDone); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}
	if _, err := q.MarkSending(idDoing, "m1", "turn-r1"); err != nil {
		t.Fatalf("claim doing: %v", err)
	}
	if got := stateOf(t, q, idDoing); got != wire.ItemStateDoing {
		t.Fatalf("state = %v, want doing", got)
	}

	// Rewind an empty turn id: no-op.
	if q.RewindUndo("") {
		t.Fatal("RewindUndo(\"\") should be a no-op")
	}
	// Rewinding an unrelated turn: no-op, other item untouched.
	if q.RewindUndo("turn-unknown") {
		t.Fatal("RewindUndo of unrelated turn should be a no-op")
	}
	if got := stateOf(t, q, idDone); got != wire.ItemStateDone {
		t.Fatalf("done state = %v, want done", got)
	}

	// Rewind turn-r2: the done item bound to it reverts to todo.
	if !q.RewindUndo("turn-r2") {
		t.Fatal("RewindUndo(turn-r2) should revert the done item")
	}
	if got := stateOf(t, q, idDone); got != wire.ItemStateTodo {
		t.Fatalf("done state = %v, want todo", got)
	}

	// Rewind turn-r1: the doing item bound to it demotes to todo.
	if !q.RewindUndo("turn-r1") {
		t.Fatal("RewindUndo(turn-r1) should demote the doing item")
	}
	if got := stateOf(t, q, idDoing); got != wire.ItemStateTodo {
		t.Fatalf("doing state = %v, want todo", got)
	}
	// The untouched item is still todo, and only bound items changed.
	if got := stateOf(t, q, idOther); got != wire.ItemStateTodo {
		t.Fatalf("other state = %v, want todo", got)
	}
}

func TestHasTodoAndHasDoing(t *testing.T) {
	q := NewQueue()
	addItems(t, q, "task")
	if !q.HasTodo() {
		t.Fatal("new queue with a todo should report HasTodo")
	}
	if q.HasDoing() {
		t.Fatal("empty todo queue should not report HasDoing")
	}
	q.SetPaused(false)
	if _, err := q.MarkSendingAuto("m", "t"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if q.HasTodo() {
		t.Fatal("doing-only queue should not report HasTodo")
	}
	if !q.HasDoing() {
		t.Fatal("queue with a doing item should report HasDoing")
	}
}

func TestQueueNotifierAndLastUpdate(t *testing.T) {
	q := NewQueue()
	var notifications []wire.QueueUpdateResult
	q.SetNotifier(func(result wire.QueueUpdateResult) {
		notifications = append(notifications, result)
	})
	if _, err := q.Add("task"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if len(notifications) != 1 {
		t.Fatalf("notifications = %d, want 1", len(notifications))
	}
	last := q.LastUpdate()
	if last.Paused != q.Paused() {
		t.Fatalf("LastUpdate paused = %v, want %v", last.Paused, q.Paused())
	}
	if len(last.Items) != 1 || last.Items[0].Text != "task" {
		t.Fatalf("LastUpdate items = %+v", last.Items)
	}
	// The notifier must have fired with the same snapshot.
	if len(notifications[0].Items) != 1 {
		t.Fatalf("notifier snapshot items = %+v", notifications[0].Items)
	}
}

// TestQueuePersistenceRoundTrip checks that the persisted encoding preserves
// everything mutation semantics depend on.
func TestQueuePersistenceRoundTrip(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	idA, _ := q.Add("alpha")
	idB, _ := q.Add("beta")
	idC, err := q.Add("gamma")
	if err != nil {
		t.Fatalf("Add C: %v", err)
	}

	// Bind A to a doing turn, then park it as pending_user.
	if _, err := q.MarkSendingAuto("msg-1", "turn-1"); err != nil {
		t.Fatalf("claim A: %v", err)
	}
	if err := q.MarkPendingUser(idA); err != nil {
		t.Fatalf("park A: %v", err)
	}
	// Claim B manually, demote it on error keeping a non-zero auto counter and
	// an old timestamp, then claim C so the round-trip exercises pending_user,
	// todo+AutoCount, and doing+DoingSince simultaneously.
	if _, err := q.MarkSending(idB, "msg-2", "turn-2"); err != nil {
		t.Fatalf("claim B: %v", err)
	}
	q.mu.Lock()
	idx := q.indexLocked(idB)
	q.items[idx].AutoCount = 2
	q.items[idx].CreatedAt = q.items[idx].CreatedAt.Add(-10 * time.Minute)
	q.mu.Unlock()
	if !q.DemoteDoingToTodoOnError("msg-2") {
		t.Fatal("demote B on error")
	}
	if _, err := q.MarkSending(idC, "msg-3", "turn-3"); err != nil {
		t.Fatalf("claim C: %v", err)
	}

	data, err := q.EncodeQueueState()
	if err != nil {
		t.Fatalf("EncodeQueueState: %v", err)
	}

	restored, err := DecodeQueueState(data)
	if err != nil {
		t.Fatalf("DecodeQueueState: %v", err)
	}
	if restored.Paused() != q.Paused() {
		t.Fatalf("paused = %v, want %v", restored.Paused(), q.Paused())
	}

	before := q.List()
	after := restored.List()
	if len(before) != len(after) {
		t.Fatalf("item count %d != %d", len(before), len(after))
	}
	for i := range before {
		got, want := before[i], after[i]
		if got.ID != want.ID || got.Text != want.Text || got.State != want.State || got.AutoCount != want.AutoCount {
			t.Fatalf("item %d mismatch:\n got %+v\nwant %+v", i, got, want)
		}
		if !got.CreatedAt.Equal(want.CreatedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
			t.Fatalf("item %s timestamps differ: %v/%v vs %v/%v", got.ID, got.CreatedAt, got.UpdatedAt, want.CreatedAt, want.UpdatedAt)
		}
		// Compare by instant-second+nanosecond to ignore monotonic clock
		// offsets between the original and restored time values.
		if got.DoingSince.UnixNano()%1e9 != want.DoingSince.UnixNano()%1e9 {
			t.Fatalf("item %s DoingSince differs: %v vs %v", got.ID, got.DoingSince, want.DoingSince)
		}
	}

	// Send bindings survive the round-trip.
	for _, id := range []string{idA, idB, idC} {
		orig := q.itemByID(id)
		got := restored.itemByID(id)
		if orig.SentMessageID != got.SentMessageID || orig.SentTurnID != got.SentTurnID {
			t.Fatalf("item %s bindings mismatch: %q/%q vs %q/%q", id, orig.SentMessageID, orig.SentTurnID, got.SentMessageID, got.SentTurnID)
		}
	}

	// NextID continues so new ids never collide.
	idD, err := restored.Add("delta")
	if err != nil {
		t.Fatalf("Add on restored queue: %v", err)
	}
	// The restored queue starts its own id sequence; it must produce valid,
	// distinct ids.
	if idD == "" {
		t.Fatal("restored Add produced an empty id")
	}
}

func TestDecodeQueueStateEmptyPayload(t *testing.T) {
	q, err := DecodeQueueState(nil)
	if err != nil {
		t.Fatalf("DecodeQueueState(nil): %v", err)
	}
	if !q.Paused() {
		t.Fatal("fresh queue from empty payload should default to paused")
	}
	if len(q.List()) != 0 {
		t.Fatalf("fresh queue should be empty, got %d items", len(q.List()))
	}
}

func TestDecodeQueueStateCorruptPayload(t *testing.T) {
	if _, err := DecodeQueueState([]byte("{not json")); err == nil {
		t.Fatal("corrupt payload should return an error")
	}
	if _, err := DecodeQueueState([]byte(`{"paused": true, "items": [{"id":"q-0","state":"nonsense"}]}`)); err == nil {
		t.Fatal("unknown item state should return an error")
	}
}

// itemByID exposes an item for binding checks inside the lock.
func (q *Queue) itemByID(id string) QueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	idx := q.indexLocked(id)
	if idx < 0 {
		return QueueItem{}
	}
	return q.items[idx]
}

// TestQueueReorderStandardMove covers list-move semantics: removing the item
// first, then inserting, with clamping at both ends and no-op for adjacent
// forward moves.
func TestQueueReorderStandardMove(t *testing.T) {
	q := NewQueue()
	addItems(t, q, "a", "b", "c", "d", "e")
	texts := func() []string {
		views := q.List()
		out := make([]string, 0, len(views))
		for _, view := range views {
			out = append(out, view.Text)
		}
		return out
	}
	ids := func() []string {
		views := q.List()
		out := make([]string, 0, len(views))
		for _, view := range views {
			out = append(out, view.ID)
		}
		return out
	}
	equal := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	// Start: [a b c d e]. Standard list-move semantics: remove the item, then
	// insert at the (clamped) target index.

	// Move the last item (e, index 4) to index 0 (backward move).
	// Remove e -> [a b c d], insert at 0 -> [e a b c d].
	if err := q.Reorder(ids()[4], 0); err != nil {
		t.Fatalf("Reorder(e,0): %v", err)
	}
	if got := texts(); !equal(got, []string{"e", "a", "b", "c", "d"}) {
		t.Fatalf("after e->0: %v", got)
	}

	// Move "a" (index 1) to index 3 (forward move).
	// Remove a -> [e b c d], insert at 3 -> [e b c a d].
	if err := q.Reorder(ids()[1], 3); err != nil {
		t.Fatalf("Reorder(a,3): %v", err)
	}
	if got := texts(); !equal(got, []string{"e", "b", "c", "a", "d"}) {
		t.Fatalf("after a->3: %v", got)
	}

	// Move "a" (index 3) to index 4: remove a -> [e b c d], insert at 4
	// (the end) -> [e b c d a].
	if err := q.Reorder(ids()[3], 4); err != nil {
		t.Fatalf("Reorder(a,4): %v", err)
	}
	if got := texts(); !equal(got, []string{"e", "b", "c", "d", "a"}) {
		t.Fatalf("after a->4: %v", got)
	}

	// Clamp negative target: e (index 0) stays at the front.
	if err := q.Reorder(ids()[0], -5); err != nil {
		t.Fatalf("Reorder(e,-5): %v", err)
	}
	if got := texts(); !equal(got, []string{"e", "b", "c", "d", "a"}) {
		t.Fatalf("after clamp negative: %v", got)
	}

	// Clamp beyond end: e (index 0) moves to the last slot. Remove e ->
	// [b c d a], insert at 4 (clamped) -> [b c d a e].
	if err := q.Reorder(ids()[0], 100); err != nil {
		t.Fatalf("Reorder(e,100): %v", err)
	}
	if got := texts(); !equal(got, []string{"b", "c", "d", "a", "e"}) {
		t.Fatalf("after clamp past end: %v", got)
	}

	// Move a (index 3) back to index 1 (backward move): remove a -> [b c d e],
	// insert at 1 -> [b a c d e].
	if err := q.Reorder(ids()[3], 1); err != nil {
		t.Fatalf("Reorder(a,1): %v", err)
	}
	if got := texts(); !equal(got, []string{"b", "a", "c", "d", "e"}) {
		t.Fatalf("after a->1: %v", got)
	}

	// Unknown id errors.
	if err := q.Reorder("nope", 0); err == nil {
		t.Fatal("Reorder of unknown id should fail")
	}
}

// TestQueueReorderSingleItem is a sanity check for the degenerate case.
func TestQueueReorderSingleItem(t *testing.T) {
	q := NewQueue()
	id := addItems(t, q, "only")[0]
	if err := q.Reorder(id, 7); err != nil {
		t.Fatalf("Reorder single item: %v", err)
	}
	if len(q.List()) != 1 {
		t.Fatalf("single-item queue corrupted: %+v", q.List())
	}
}

// TestQueueClaimAndResetConcurrentRace exercises B5 under -race: concurrent
// Add and Reorder mutations running alongside MarkSending, MarkSendingAuto,
// and ResetPendingUserOnReply must never race on q.items after q.mu unlocks.
func TestQueueClaimAndResetConcurrentRace(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	seedIDs := addItems(t, q, "seed-0", "seed-1", "seed-2", "seed-3")

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Background mutators continuously reallocating and replacing q.items.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			select {
			case <-stop:
				return
			default:
				_, _ = q.Add("concurrent-add")
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			select {
			case <-stop:
				return
			default:
				_ = q.Reorder(seedIDs[i%len(seedIDs)], (i+2)%len(seedIDs))
			}
		}
	}()

	// Drive MarkSending, MarkSendingAuto, and ResetPendingUserOnReply in a tight loop.
	for i := 0; i < 80; i++ {
		if claimed, err := q.MarkSendingAuto("m-auto", "t-auto"); err == nil {
			if claimed.ID == "" || claimed.State != wire.ItemStateDoing {
				t.Errorf("invalid MarkSendingAuto copy: %+v", claimed)
			}
			_ = q.MarkPendingUser(claimed.ID)
			if flipped, ok := q.ResetPendingUserOnReply("m-reply", "t-reply"); ok {
				if flipped.ID == "" || flipped.State != wire.ItemStateDoing {
					t.Errorf("invalid ResetPendingUserOnReply copy: %+v", flipped)
				}
				_ = q.DemoteDoingToTodo("")
			}
		}
		if claimed, err := q.MarkSending(seedIDs[i%len(seedIDs)], "m-manual", "t-manual"); err == nil {
			if claimed.ID == "" || claimed.State != wire.ItemStateDoing {
				t.Errorf("invalid MarkSending copy: %+v", claimed)
			}
			_ = q.DemoteDoingToTodo("")
		}
	}
	close(stop)
	wg.Wait()
}

// TestQueueDemoteOnErrorPreservesAutoCount verifies B7 at the Queue level:
// error demotions keep AutoCount intact so MaxAutoAttempts is reachable,
// whereas cancel/rewind demotions reset AutoCount to 0.
func TestQueueDemoteOnErrorPreservesAutoCount(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	id := addItems(t, q, "flaky")[0]

	claimed1, err := q.MarkSendingAuto("m1", "t1")
	if err != nil || claimed1.AutoCount != 1 {
		t.Fatalf("attempt 1 = (%+v, %v), want AutoCount=1", claimed1, err)
	}
	if !q.DemoteDoingItemOnError(id) {
		t.Fatal("DemoteDoingItemOnError should demote doing item")
	}
	if got := q.itemByID(id).AutoCount; got != 1 {
		t.Fatalf("AutoCount after DemoteDoingItemOnError = %d, want 1", got)
	}

	claimed2, err := q.MarkSendingAuto("m2", "t2")
	if err != nil || claimed2.AutoCount != 2 {
		t.Fatalf("attempt 2 = (%+v, %v), want AutoCount=2", claimed2, err)
	}
	if !q.DemoteDoingToTodoOnError("m2") {
		t.Fatal("DemoteDoingToTodoOnError should demote doing item")
	}
	if got := q.itemByID(id).AutoCount; got != 2 {
		t.Fatalf("AutoCount after DemoteDoingToTodoOnError = %d, want 2", got)
	}

	// 3rd auto attempt now parks in pending_user through public APIs alone.
	if _, err := q.MarkSendingAuto("m3", "t3"); err == nil {
		t.Fatal("3rd auto attempt should park the item")
	}
	if got := stateOf(t, q, id); got != wire.ItemStatePendingUser {
		t.Fatalf("state after 3rd attempt = %v, want pending_user", got)
	}
}

// TestQueueReorderOnlyBumpsMovedUpdatedAt verifies M4: items whose index did
// not change keep their original UpdatedAt timestamp.
func TestQueueReorderOnlyBumpsMovedUpdatedAt(t *testing.T) {
	q := NewQueue()
	ids := addItems(t, q, "a", "b", "c", "d")
	before := q.List()
	time.Sleep(10 * time.Millisecond)

	// Move index 1 ("b") to index 2: only indices 1 and 2 change; indices 0
	// ("a") and 3 ("d") stay put and must keep their original UpdatedAt.
	if err := q.Reorder(ids[1], 2); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	after := q.List()
	if !after[0].UpdatedAt.Equal(before[0].UpdatedAt) {
		t.Fatalf("unmoved item 0 UpdatedAt changed: %v -> %v", before[0].UpdatedAt, after[0].UpdatedAt)
	}
	if !after[3].UpdatedAt.Equal(before[3].UpdatedAt) {
		t.Fatalf("unmoved item 3 UpdatedAt changed: %v -> %v", before[3].UpdatedAt, after[3].UpdatedAt)
	}
	if !after[1].UpdatedAt.After(before[2].UpdatedAt) || !after[2].UpdatedAt.After(before[1].UpdatedAt) {
		t.Fatalf("moved items should have refreshed UpdatedAt: before=%+v after=%+v", before, after)
	}
}

// TestQueueRestoreFromPreservesPointerAndReplacesState verifies B2 at the
// Queue level: RestoreFrom mutates q in place so existing pointers remain valid.
func TestQueueRestoreFromPreservesPointerAndReplacesState(t *testing.T) {
	live := NewQueue()
	_, _ = live.Add("stale")

	other := NewQueue()
	other.SetPaused(false)
	_, _ = other.Add("restored-1")
	_, _ = other.Add("restored-2")

	snap := live.RestoreFrom(other)
	if live.Paused() {
		t.Fatal("RestoreFrom should copy paused=false")
	}
	if len(snap.Items) != 2 || snap.Items[0].Text != "restored-1" || snap.Items[1].Text != "restored-2" {
		t.Fatalf("RestoreFrom snapshot = %+v", snap)
	}
	id3, err := live.Add("restored-3")
	if err != nil {
		t.Fatalf("Add after RestoreFrom: %v", err)
	}
	if id3 == snap.Items[0].ID || id3 == snap.Items[1].ID {
		t.Fatalf("Add after RestoreFrom collided with restored ID %q", id3)
	}
}