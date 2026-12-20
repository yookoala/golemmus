package hub

// Hook-ordering matrix for the turn-end hook (decision 012, plan 2026-12-16.001
// phase 2 deliverable A): each rule verified in isolation and in combination.
// The hook is driven directly with stubbed collaborators (branch-out, notice,
// dispatch), so these are deterministic without an agent or an LLM.

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// hookHarness is the deterministic test rig for the turn-end hook: a real
// Queue with injected stub branch-out/notice/dispatch collaborators and a
// shared recorder of what the hook fired.
type hookHarness struct {
	t     *testing.T
	hook  *turnHook
	queue *Queue

	mu           sync.Mutex
	branchOuts   []QueueItem
	notices      []string
	dispatches   []QueueItem
	branchErr    error
	dispatchErr  error
	branchDone   chan struct{}
	dispatchDone chan struct{}
}

func newHookHarness(t *testing.T, pause bool) *hookHarness {
	t.Helper()
	h := &hookHarness{
		t:            t,
		branchDone:   make(chan struct{}, 8),
		dispatchDone: make(chan struct{}, 8),
	}
	h.queue = NewQueue()
	if !pause {
		h.queue.SetPaused(false)
	}
	h.hook = newTurnHook(h.queue)
	h.hook.branchOut = func(item QueueItem, isStale func() bool) bool {
		h.mu.Lock()
		h.branchOuts = append(h.branchOuts, item)
		err := h.branchErr
		h.mu.Unlock()
		h.branchDone <- struct{}{}
		if isStale != nil && isStale() {
			return false
		}
		if err != nil {
			h.applyOutcome(item, BranchOutOutcome{}, err)
		}
		return false
	}
	h.hook.notice = func(text string) {
		h.mu.Lock()
		h.notices = append(h.notices, text)
		h.mu.Unlock()
	}
	h.hook.dispatch = func(item QueueItem, turnID string) error {
		h.mu.Lock()
		h.dispatches = append(h.dispatches, item)
		err := h.dispatchErr
		h.mu.Unlock()
		h.dispatchDone <- struct{}{}
		_ = turnID
		return err
	}
	return h
}

// applyOutcome mirrors the production applyBranchOutOutcome for the stub.
func (h *hookHarness) applyOutcome(item QueueItem, outcome BranchOutOutcome, err error) {
	if err == nil && (outcome.Result == agent.QueueStatusDone || outcome.Result == agent.QueueStatusPendingUser) {
		var writeErr error
		if outcome.Result == agent.QueueStatusDone {
			writeErr = h.queue.MarkDone(item.ID)
		} else {
			writeErr = h.queue.MarkPendingUser(item.ID)
		}
		if writeErr == nil {
			return
		}
		err = writeErr
	}
	_ = h.queue.MarkPendingUser(item.ID)
}

func (h *hookHarness) noticesSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.notices...)
}

func (h *hookHarness) fireEnd(t *testing.T, turnID string, phase agent.TurnPhase) {
	t.Helper()
	h.hook.onTurnEvent(&agent.Event{Kind: agent.EventKindTurn, TurnID: turnID, End: true, Phase: phase})
}

func (h *hookHarness) waitBranchOuts(want int) {
	h.t.Helper()
	for i := 0; i < want; i++ {
		select {
		case <-h.branchDone:
		case <-time.After(2 * time.Second):
			h.t.Fatalf("timed out waiting for %d branch-outs (got %d)", want, len(h.branchOuts))
		}
	}
}

func (h *hookHarness) waitDispatches(want int) {
	h.t.Helper()
	for i := 0; i < want; i++ {
		select {
		case <-h.dispatchDone:
		case <-time.After(2 * time.Second):
			h.mu.Lock()
			got := len(h.dispatches)
			h.mu.Unlock()
			h.t.Fatalf("timed out waiting for %d dispatches (got %d)", want, got)
		}
	}
}

func (h *hookHarness) dispatchesSnapshot() []QueueItem {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]QueueItem(nil), h.dispatches...)
}

func (h *hookHarness) addItems(texts ...string) []string {
	h.t.Helper()
	ids := make([]string, 0, len(texts))
	for _, text := range texts {
		id, err := h.queue.Add(text)
		if err != nil {
			h.t.Fatalf("queue add %q: %v", text, err)
		}
		ids = append(ids, id)
	}
	return ids
}

func (h *hookHarness) state(id string) wire.ItemState {
	h.t.Helper()
	for _, item := range h.queue.List() {
		if item.ID == id {
			return item.State
		}
	}
	h.t.Fatalf("item %q not in queue", id)
	return ""
}

// TestHookCancelDemoteBeatsBranchOut: rule 1 — a cancelled or errored turn
// with a doing item demotes it to todo and fires no branch-out, even though a
// doing item exists (rule 2 would otherwise fire). User cancellations reset
// AutoCount to 0, while turn failures preserve AutoCount so repeated failures
// can hit MaxAutoAttempts (B7).
func TestHookCancelDemoteBeatsBranchOut(t *testing.T) {
	for _, tc := range []struct {
		phase     agent.TurnPhase
		wantCount int
	}{
		{phase: agent.TurnPhaseCanceled, wantCount: 0},
		{phase: agent.TurnPhaseFailed, wantCount: MaxAutoAttempts},
	} {
		h := newHookHarness(t, true)
		ids := h.addItems("first", "second")
		if _, err := h.queue.MarkSending(ids[0], "user:turn-1", "turn-1"); err != nil {
			t.Fatalf("mark sending: %v", err)
		}
		h.queue.mu.Lock()
		h.queue.items[0].AutoCount = MaxAutoAttempts
		h.queue.mu.Unlock()

		h.fireEnd(t, "turn-1", tc.phase)
		h.waitNoBranchOut(t)

		if got := h.state(ids[0]); got != wire.ItemStateTodo {
			t.Fatalf("%s turn: item state = %v, want todo", tc.phase, got)
		}
		h.queue.mu.Lock()
		attempts := h.queue.items[0].AutoCount
		h.queue.mu.Unlock()
		if attempts != tc.wantCount {
			t.Fatalf("%s turn: auto count = %d, want %d", tc.phase, attempts, tc.wantCount)
		}
		// Rule 2 must not fire; nothing doing means no auto-advance either
		// (paused harness). No notice about the doing item.
		for _, notice := range h.noticesSnapshot() {
			if len(notice) > 0 && contains(notice, ids[0]) {
				t.Fatalf("unexpected notice about doing item: %q", notice)
			}
		}
	}
}

// TestHookStaleCancelDoesNotDemoteNewerDoing: a cancel/errored frame for a
// turn that is not the doing item's bound send turn must not demote a newer
// doing item. The newer item was claimed by a later turn; the stale frame's
// turn id matches no binding, so no demote happens and the doing item
// survives (the unbound demote would have wrongly flipped it to todo).
func TestHookStaleCancelDoesNotDemoteNewerDoing(t *testing.T) {
	for _, phase := range []agent.TurnPhase{agent.TurnPhaseCanceled, agent.TurnPhaseFailed} {
		h := newHookHarness(t, true)
		ids := h.addItems("newer instruction")
		// The newer item is bound to turn-2 ("user:turn-2"), as the reply
		// reset / manual-send paths bind it.
		if _, err := h.queue.MarkSending(ids[0], "user:turn-2", "turn-2"); err != nil {
			t.Fatalf("mark sending: %v", err)
		}
		// A stale cancel frame for the earlier, unrelated turn-1 arrives.
		h.fireEnd(t, "turn-1", phase)
		h.waitNoBranchOut(t)

		if got := h.state(ids[0]); got != wire.ItemStateDoing {
			t.Fatalf("stale cancel: item state = %v, want doing (unbound)", got)
		}
	}
}

// waitNoBranchOut asserts no branch-out goroutine fires within a short window.
func (h *hookHarness) waitNoBranchOut(t *testing.T) {
	t.Helper()
	select {
	case <-h.branchDone:
		t.Fatal("branch-out fired on a cancelled/errored turn (rule 1 violation)")
	case <-time.After(150 * time.Millisecond):
	}
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && strings.Index(haystack, needle) >= 0
}

// TestHookDoingFiresBranchOut: rule 2 — a clean turn end with a doing item
// fires the branch-out before anything else; no auto-advance, no reply reset,
// no ready/paused notice.
func TestHookDoingFiresBranchOut(t *testing.T) {
	h := newHookHarness(t, false) // unpaused: auto-advance would fire if no doing
	ids := h.addItems("the instruction")
	if _, err := h.queue.MarkSending(ids[0], "msg-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}

	h.fireEnd(t, "turn-2", agent.TurnPhaseCompleted)
	h.waitBranchOuts(1)

	if got := h.state(ids[0]); got != wire.ItemStateDoing {
		t.Fatalf("branch-out stub should leave the item doing, got %v", got)
	}
	if len(h.noticesSnapshot()) != 0 {
		t.Fatalf("no notice expected while doing, got %v", h.noticesSnapshot())
	}
	if len(h.dispatches) != 0 {
		t.Fatalf("no dispatch expected while doing, got %d", len(h.dispatches))
	}
}

// TestHookGraceWindowBeatsAutoAdvance: rules 3–4 — a user prompt within the
// grace window suppresses auto-advance even with a todo waiting and the queue
// unpaused.
func TestHookGraceWindowBeatsAutoAdvance(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("queued work")
	h.hook.noteUserInput("turn-user")

	h.fireEnd(t, "turn-idle", agent.TurnPhaseCompleted)
	h.waitNoBranchOut(t)

	if len(h.dispatches) != 0 {
		t.Fatalf("auto-advance must be suppressed by the grace window, got %d dispatches", len(h.dispatches))
	}
	if got := h.state(ids[0]); got != wire.ItemStateTodo {
		t.Fatalf("item state = %v, want todo", got)
	}
	if len(h.noticesSnapshot()) != 0 {
		t.Fatalf("no notice expected when the user wins, got %v", h.noticesSnapshot())
	}

	// Past the grace window the same state auto-advances.
	h.hook.mu.Lock()
	h.hook.lastUserInputAt = time.Now().Add(-2 * userInputGraceWindow)
	h.hook.mu.Unlock()
	h.fireEnd(t, "turn-idle-2", agent.TurnPhaseCompleted)
	h.waitDispatches(1)
	if len(h.dispatchesSnapshot()) != 1 {
		t.Fatalf("after the grace window, auto-advance should fire, got %d dispatches", len(h.dispatchesSnapshot()))
	}
}

// TestHookReplyReset: decision-012 rule 2 — a user message submitted while an
// item is pending_user flips it back to doing at submission time (pause
// never blocks it: an actively replying user is always honoured), bound to
// the reply's turn. The reply's own turn boundary then branch-outs on it
// (rule 2), the designed self-correction step for a false promotion.
func TestHookReplyReset(t *testing.T) {
	for _, pause := range []bool{false, true} {
		h := newHookHarness(t, pause)
		ids := h.addItems("waiting for an answer")
		// Park the item: claim then mark pending_user (as a branch-out would).
		if _, err := h.queue.MarkSending(ids[0], "msg-1", "turn-1"); err != nil {
			t.Fatalf("mark sending: %v", err)
		}
		if err := h.queue.MarkPendingUser(ids[0]); err != nil {
			t.Fatalf("mark pending user: %v", err)
		}

		// The user replies: the reset happens at submission time.
		h.hook.noteUserInput("turn-reply")
		h.waitNoBranchOut(t)

		if got := h.state(ids[0]); got != wire.ItemStateDoing {
			t.Fatalf("reply reset failed (pause=%v): state = %v, want doing", pause, got)
		}
		h.queue.mu.Lock()
		sentTurn, sentMessage := h.queue.items[0].SentTurnID, h.queue.items[0].SentMessageID
		h.queue.mu.Unlock()
		if sentTurn != "turn-reply" || sentMessage != "user:turn-reply" {
			t.Fatalf("reply reset should bind the reply turn, got turn %q message %q", sentTurn, sentMessage)
		}

		// The reply's turn ends with the item doing → branch-out fires (rule 2).
		h.fireEnd(t, "turn-reply", agent.TurnPhaseCompleted)
		h.waitBranchOuts(1)
	}
}

// TestHookReplyResetAtBoundaryDoesNotDoubleFlip: after the reply reset has
// already flipped the item at submission time, a later idle boundary must
// not flip anything again — the item stays doing (rule 2 branch-outs on it).
func TestHookReplyResetAtBoundaryDoesNotDoubleFlip(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("waiting")
	if _, err := h.queue.MarkSending(ids[0], "msg-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}
	if err := h.queue.MarkPendingUser(ids[0]); err != nil {
		t.Fatalf("mark pending user: %v", err)
	}
	h.hook.noteUserInput("turn-reply")

	// A boundary fires for the reply turn while the item is doing.
	h.fireEnd(t, "turn-reply", agent.TurnPhaseCompleted)
	h.waitBranchOuts(1)

	if got := h.state(ids[0]); got != wire.ItemStateDoing {
		t.Fatalf("item state = %v, want doing (branch-out stub leaves it)", got)
	}
}

// TestHookBusyOfferDoesNotClaimPendingUser is the Phase-3 review item A.2:
// a busy-state queue offer (handleSend's plan §6 path) is NOT a reply, so it
// must not claim a pending_user item back to doing. The handleSend ordering
// (offer check before noteUserInput) guarantees the reply reset never runs
// for an offer; this test pins the semantics at the hook level — the only
// path that may flip pending_user → doing is an actual submission, i.e.
// noteUserInput — so a regression that re-introduces an offer-triggered
// reset fails here.
//
// A queue offer's other user-input bookkeeping (clearing the grace window)
// is exercised end-to-end by the hub-level queue_send_test.go busy-offer
// test; hook.clearUserInput is the same method the offer path calls.
func TestHookBusyOfferDoesNotClaimPendingUser(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("waiting for an answer", "the offer")
	if _, err := h.queue.MarkSending(ids[0], "user:turn-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}
	if err := h.queue.MarkPendingUser(ids[0]); err != nil {
		t.Fatalf("mark pending user: %v", err)
	}

	// The busy-state offer: the pending_user item must stay pending_user.
	// handleSend calls hook.clearUserInput (never noteUserInput) for an
	// accepted offer; only noteUserInput (an actual submission) may reset.
	h.hook.clearUserInput()
	h.waitNoBranchOut(t)

	if got := h.state(ids[0]); got != wire.ItemStatePendingUser {
		t.Fatalf("offer reset semantics violated: state = %v, want pending_user", got)
	}
	// And an actual submission after it still flips the item (the reset is
	// scoped to replies, not to every prompt the user types).
	h.hook.noteUserInput("turn-reply")
	if got := h.state(ids[0]); got != wire.ItemStateDoing {
		t.Fatalf("after a real reply, state = %v, want doing", got)
	}
	_ = ids[1]
}

// TestHookAutoAdvanceSendsEarliestTodo: rule 5 — unpaused with a todo, a turn
// boundary claims and dispatches the earliest todo and no notice fires.
func TestHookAutoAdvanceSendsEarliestTodo(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("first task", "second task")

	h.fireEnd(t, "turn-idle", agent.TurnPhaseCompleted)
	h.waitDispatches(1)
	h.waitNoBranchOut(t)

	dispatches := h.dispatchesSnapshot()
	if len(dispatches) != 1 {
		t.Fatalf("dispatches = %d, want 1", len(dispatches))
	}
	if dispatches[0].ID != ids[0] {
		t.Fatalf("dispatched %q, want earliest todo %q", dispatches[0].ID, ids[0])
	}
	if len(h.noticesSnapshot()) != 0 {
		t.Fatalf("auto-advance should be silent, got %v", h.noticesSnapshot())
	}
}

// TestHookPausedReadyNoticeOnce: rule 5 — a paused queue with a ready todo
// emits the ready notice exactly once; repeated idle boundaries do not
// re-emit while the state is unchanged, and an unpause makes the notice
// eligible again.
func TestHookPausedReadyNoticeOnce(t *testing.T) {
	h := newHookHarness(t, true)
	ids := h.addItems("ready task")

	h.fireEnd(t, "turn-1", agent.TurnPhaseCompleted)
	h.waitNoBranchOut(t)
	h.fireEnd(t, "turn-2", agent.TurnPhaseCompleted)
	h.waitNoBranchOut(t)

	notices := h.noticesSnapshot()
	if len(notices) != 1 {
		t.Fatalf("notices = %v, want exactly one ready notice", notices)
	}
	if !contains(notices[0], ids[0]) || !contains(notices[0], "/queue_unpause") {
		t.Fatalf("notice text = %q", notices[0])
	}

	// Unpause changes the situation: the notice key must be eligible again.
	h.queue.SetPaused(false)
	h.fireEnd(t, "turn-3", agent.TurnPhaseCompleted)
	h.waitDispatches(1)
	if len(h.dispatchesSnapshot()) != 1 {
		t.Fatalf("after unpause auto-advance should fire, got %d dispatches", len(h.dispatchesSnapshot()))
	}
}

// TestHookExhaustedItemParksWithNotice: the auto-advance cap — an item at
// MaxAutoAttempts is parked in pending_user with a "needs a human decision"
// notice instead of being auto-sent a third time (QueueStateMachine.tla
// ActionPark; decision 012 "Auto-advance cap").
func TestHookExhaustedItemParksWithNotice(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("flaky task")
	if _, err := h.queue.MarkSending(ids[0], "msg-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}
	// Exhaust the budget: claim twice through the auto path (each attempt
	// bumps the counter), then fail the turn so it returns to todo.
	h.queue.mu.Lock()
	h.queue.items[0].AutoCount = 1
	h.queue.mu.Unlock()
	h.queue.DemoteDoingToTodo("")
	h.queue.mu.Lock()
	h.queue.items[0].AutoCount = MaxAutoAttempts
	h.queue.mu.Unlock()

	h.fireEnd(t, "turn-idle", agent.TurnPhaseCompleted)
	h.waitNoBranchOut(t)

	if got := h.state(ids[0]); got != wire.ItemStatePendingUser {
		t.Fatalf("exhausted item state = %v, want pending_user", got)
	}
	if len(h.dispatches) != 0 {
		t.Fatalf("exhausted item must not be auto-sent, got %d dispatches", len(h.dispatches))
	}
	notices := h.noticesSnapshot()
	if len(notices) != 1 || !contains(notices[0], "needs a human decision") {
		t.Fatalf("notices = %v, want one human-decision notice", notices)
	}
}

// TestHookRepeatedFailuresParkItemViaPublicAPI verifies B7 end-to-end without
// mutating Queue internals: two consecutive TurnPhaseFailed auto-advance runs
// preserve AutoCount across demotions, and the third idle boundary parks the
// item in pending_user with the human-decision notice.
func TestHookRepeatedFailuresParkItemViaPublicAPI(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("repeatedly failing task")
	var dispatchedTurns []string
	h.hook.dispatch = func(item QueueItem, turnID string) error {
		claimed, err := h.queue.MarkSendingAuto("user:"+turnID, turnID)
		if err != nil {
			return err
		}
		h.mu.Lock()
		h.dispatches = append(h.dispatches, claimed)
		dispatchedTurns = append(dispatchedTurns, turnID)
		h.mu.Unlock()
		return nil
	}

	// Idle boundary 1: auto-advance attempt 1 (AutoCount -> 1).
	h.hook.dispatch = func(item QueueItem, turnID string) error {
		claimed, err := h.queue.MarkSendingAuto("user:"+turnID, turnID)
		if err != nil {
			return err
		}
		h.mu.Lock()
		h.dispatches = append(h.dispatches, claimed)
		dispatchedTurns = append(dispatchedTurns, turnID)
		h.mu.Unlock()
		h.dispatchDone <- struct{}{}
		return nil
	}

	h.fireEnd(t, "prior-turn-1", agent.TurnPhaseCompleted)
	h.waitDispatches(1)
	h.mu.Lock()
	turn1 := dispatchedTurns[0]
	h.mu.Unlock()
	// Turn 1 fails: demotes back to todo keeping AutoCount = 1.
	h.fireEnd(t, turn1, agent.TurnPhaseFailed)
	if got := h.state(ids[0]); got != wire.ItemStateTodo {
		t.Fatalf("after 1st failure: state = %v, want todo", got)
	}

	// Idle boundary 2: auto-advance attempt 2 (AutoCount -> 2).
	h.fireEnd(t, "prior-turn-2", agent.TurnPhaseCompleted)
	h.waitDispatches(1)
	h.mu.Lock()
	turn2 := dispatchedTurns[1]
	h.mu.Unlock()
	// Turn 2 fails: demotes back to todo keeping AutoCount = 2.
	h.fireEnd(t, turn2, agent.TurnPhaseFailed)
	if got := h.state(ids[0]); got != wire.ItemStateTodo {
		t.Fatalf("after 2nd failure: state = %v, want todo", got)
	}

	// Idle boundary 3: AutoCount == MaxAutoAttempts -> parks in pending_user with notice.
	h.fireEnd(t, "prior-turn-3", agent.TurnPhaseCompleted)
	h.mu.Lock()
	totalDispatches := len(dispatchedTurns)
	h.mu.Unlock()
	if totalDispatches != 2 {
		t.Fatalf("exhausted item must not dispatch a 3rd time, got %d dispatches", totalDispatches)
	}
	if got := h.state(ids[0]); got != wire.ItemStatePendingUser {
		t.Fatalf("after 3rd boundary: state = %v, want pending_user", got)
	}
	notices := h.noticesSnapshot()
	if len(notices) != 1 || !contains(notices[0], "needs a human decision") {
		t.Fatalf("notices = %v, want one human-decision notice", notices)
	}
}

// TestHookBranchOutDoneAutoAdvancesNextItem verifies B1: when a doing item's
// branch-out cleanly marks it done, the next todo item auto-advances (when
// unpaused) or triggers the paused ready notice (when paused).
func TestHookBranchOutDoneAutoAdvancesNextItem(t *testing.T) {
	// Unpaused: q-0 done -> q-1 auto-advances.
	h := newHookHarness(t, false)
	ids := h.addItems("first item", "second item")
	if _, err := h.queue.MarkSending(ids[0], "user:turn-1", "turn-1"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	h.hook.branchOut = func(item QueueItem, isStale func() bool) bool {
		if isStale != nil && isStale() {
			return false
		}
		if err := h.queue.MarkDone(item.ID); err != nil {
			t.Errorf("MarkDone: %v", err)
			return false
		}
		h.branchDone <- struct{}{}
		return true
	}

	h.fireEnd(t, "turn-1", agent.TurnPhaseCompleted)
	h.waitBranchOuts(1)
	h.waitDispatches(1)

	if got := h.state(ids[0]); got != wire.ItemStateDone {
		t.Fatalf("q-0 state = %v, want done", got)
	}
	dispatches := h.dispatchesSnapshot()
	if len(dispatches) != 1 || dispatches[0].ID != ids[1] {
		t.Fatalf("dispatches = %+v, want [%s]", dispatches, ids[1])
	}

	// Paused: q-0 done -> emits paused ready notice for q-1 without dispatching.
	hp := newHookHarness(t, true)
	pids := hp.addItems("first paused", "second paused")
	if _, err := hp.queue.MarkSending(pids[0], "user:turn-p1", "turn-p1"); err != nil {
		t.Fatalf("MarkSending paused: %v", err)
	}
	hp.hook.branchOut = func(item QueueItem, isStale func() bool) bool {
		if isStale != nil && isStale() {
			return false
		}
		_ = hp.queue.MarkDone(item.ID)
		hp.branchDone <- struct{}{}
		return true
	}
	hp.fireEnd(t, "turn-p1", agent.TurnPhaseCompleted)
	hp.waitBranchOuts(1)
	waitFor(t, "paused notice after branch-out done", func() bool {
		return len(hp.noticesSnapshot()) == 1
	})
	if !contains(hp.noticesSnapshot()[0], pids[1]) {
		t.Fatalf("paused notice = %q, want item %s", hp.noticesSnapshot()[0], pids[1])
	}
	if len(hp.dispatchesSnapshot()) != 0 {
		t.Fatalf("paused queue must not dispatch, got %d", len(hp.dispatchesSnapshot()))
	}
}

// TestHookBranchOutConcurrentUserInputDiscardsOutcome verifies B1: when user
// input arrives while branch-out is in flight, isStale() becomes true, the
// branch-out outcome is discarded without mutating the queue, and rule 5
// auto-advance is suppressed.
func TestHookBranchOutConcurrentUserInputDiscardsOutcome(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("in-flight item", "waiting next item")
	if _, err := h.queue.MarkSending(ids[0], "user:turn-1", "turn-1"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	staleObserved := make(chan bool, 1)
	h.hook.branchOut = func(item QueueItem, isStale func() bool) bool {
		close(started)
		<-release
		stale := isStale != nil && isStale()
		staleObserved <- stale
		if stale {
			return false
		}
		_ = h.queue.MarkDone(item.ID)
		return true
	}

	h.fireEnd(t, "turn-1", agent.TurnPhaseCompleted)
	<-started
	// User submits a prompt while branch-out is in flight.
	h.hook.noteUserInput("user-preempt-turn")
	close(release)

	if !<-staleObserved {
		t.Fatal("expected branch-out to observe stale userInputGen")
	}
	waitFor(t, "branchOutInFlight clears", func() bool {
		return !h.hook.isBranchOutInFlight()
	})
	time.Sleep(80 * time.Millisecond)

	if got := h.state(ids[0]); got != wire.ItemStateDoing {
		t.Fatalf("pre-empted branch-out mutated q-0 to %v, want doing", got)
	}
	if len(h.dispatchesSnapshot()) != 0 {
		t.Fatalf("pre-empted branch-out must not auto-advance, got %d dispatches", len(h.dispatchesSnapshot()))
	}
}

// TestRecorderProjectsAndJournalsBeforeHookFires verifies B4: Runtime.record
// projects and journals the terminal turn event BEFORE calling rt.onTurnEvent,
// so notices emitted by the hook land strictly after the turn's assistant item
// in the projector snapshot and after the terminal frame in the journal.
func TestRecorderProjectsAndJournalsBeforeHookFires(t *testing.T) {
	rt := NewRuntime(agent.NewAgent())
	if _, err := rt.Queue.Add("queued work"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Keep paused so the turn-end hook emits a ready/paused notice synchronously.
	rt.hook = newTurnHook(rt.Queue)
	var journalSeqAtNotice uint64
	noticeFired := make(chan struct{}, 1)
	rt.hook.notice = func(text string) {
		journalSeqAtNotice = rt.Journal.lastSeq()
		rt.emitQueueNotice(text)
		noticeFired <- struct{}{}
	}

	events := make(chan *agent.Event, 4)
	done := make(chan struct{})
	go func() {
		rt.record(events)
		close(done)
	}()

	events <- &agent.Event{Seq: 1, Kind: agent.EventKindTurn, TurnID: "t-order", GenerationID: "gen-1", Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "final reply"}
	events <- &agent.Event{Seq: 2, Kind: agent.EventKindTurn, TurnID: "t-order", End: true, Phase: agent.TurnPhaseCompleted}
	close(events)
	<-done

	select {
	case <-noticeFired:
	case <-time.After(2 * time.Second):
		t.Fatal("expected paused ready notice to fire")
	}
	if journalSeqAtNotice < 2 {
		t.Fatalf("journal seq at notice = %d, want >= 2 (terminal frame must be journaled first)", journalSeqAtNotice)
	}
	rt.projMu.Lock()
	snap := rt.Projector.Snapshot()
	rt.projMu.Unlock()
	if len(snap.Items) < 2 {
		t.Fatalf("projector items = %+v, want assistant message followed by notice", snap.Items)
	}
	asstIdx, noticeIdx := -1, -1
	for i, it := range snap.Items {
		if it.Kind == transcript.KindAssistantText && it.Text == "final reply" {
			asstIdx = i
		}
		if it.Kind == transcript.KindNotice && strings.Contains(it.Text, "ready") {
			noticeIdx = i
		}
	}
	if asstIdx < 0 || noticeIdx < 0 || noticeIdx <= asstIdx {
		t.Fatalf("expected notice after assistant message (asstIdx=%d, noticeIdx=%d, items=%+v)", asstIdx, noticeIdx, snap.Items)
	}
	if snap.Items[asstIdx].State != transcript.StateSucceeded {
		t.Fatalf("assistant item state = %v, want succeeded", snap.Items[asstIdx].State)
	}
}

// TestHookAsyncDispatchConcurrentRace verifies B4 under -race: repeated
// consecutive idle boundaries and concurrent autoAdvanceOrNotice triggers
// serialize via dispatchInFlight without double-dispatching or racing.
func TestHookAsyncDispatchConcurrentRace(t *testing.T) {
	h := newHookHarness(t, false)
	for i := 0; i < 6; i++ {
		h.addItems(fmt.Sprintf("item-%d", i))
	}
	var dispatchMu sync.Mutex
	var activeDispatches int
	var maxConcurrent int
	h.hook.dispatch = func(item QueueItem, turnID string) error {
		dispatchMu.Lock()
		activeDispatches++
		if activeDispatches > maxConcurrent {
			maxConcurrent = activeDispatches
		}
		dispatchMu.Unlock()
		time.Sleep(5 * time.Millisecond)
		if claimed, err := h.queue.MarkSendingAuto("user:"+turnID, turnID); err == nil {
			_ = h.queue.MarkDone(claimed.ID)
		}
		dispatchMu.Lock()
		activeDispatches--
		dispatchMu.Unlock()
		return nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			h.fireEnd(t, fmt.Sprintf("race-turn-%d", n), agent.TurnPhaseCompleted)
		}(i)
	}
	wg.Wait()
	waitFor(t, "async dispatch finishes", func() bool {
		return !h.hook.isDispatchInFlight()
	})
	dispatchMu.Lock()
	mc := maxConcurrent
	dispatchMu.Unlock()
	if mc > 1 {
		t.Fatalf("max concurrent dispatches = %d, want <= 1 (dispatchInFlight guard)", mc)
	}
}

// TestHookBranchOutDoneDefersAutoAdvanceWhenSessionPaused verifies the CP3
// session pause gate during branch-out chaining: if the session enters
// pausing/paused while branch-out is in flight, completing q-0 as done must
// defer auto-advancing q-1 until hook.onUnpause() runs.
func TestHookBranchOutDoneDefersAutoAdvanceWhenSessionPaused(t *testing.T) {
	h := newHookHarness(t, false)
	ids := h.addItems("first item", "second item")
	if _, err := h.queue.MarkSending(ids[0], "user:turn-1", "turn-1"); err != nil {
		t.Fatalf("MarkSending: %v", err)
	}
	var pauseMu sync.Mutex
	sessionPaused := false
	h.hook.isPaused = func() bool {
		pauseMu.Lock()
		defer pauseMu.Unlock()
		return sessionPaused
	}

	started := make(chan struct{})
	release := make(chan struct{})
	h.hook.branchOut = func(item QueueItem, isStale func() bool) bool {
		close(started)
		<-release
		if isStale != nil && isStale() {
			return false
		}
		_ = h.queue.MarkDone(item.ID)
		h.branchDone <- struct{}{}
		return true
	}

	h.fireEnd(t, "turn-1", agent.TurnPhaseCompleted)
	<-started
	pauseMu.Lock()
	sessionPaused = true
	pauseMu.Unlock()
	close(release)
	h.waitBranchOuts(1)
	waitFor(t, "branchOutInFlight clears", func() bool {
		return !h.hook.isBranchOutInFlight()
	})
	time.Sleep(80 * time.Millisecond)

	if got := h.state(ids[0]); got != wire.ItemStateDone {
		t.Fatalf("q-0 state = %v, want done", got)
	}
	if got := len(h.dispatchesSnapshot()); got != 0 {
		t.Fatalf("session pause must defer q-1 auto-advance, got %d dispatches", got)
	}

	// Session /unpause clears pause and replays the deferred idle boundary.
	pauseMu.Lock()
	sessionPaused = false
	pauseMu.Unlock()
	h.hook.onUnpause()
	h.waitDispatches(1)

	dispatches := h.dispatchesSnapshot()
	if len(dispatches) != 1 || dispatches[0].ID != ids[1] {
		t.Fatalf("dispatches after session unpause = %+v, want [%s]", dispatches, ids[1])
	}
}

// TestHookQueueUnpauseDefersWhileSessionPausedAndRunsOnSessionUnpause verifies
// that /queue_unpause on an idle opportunistically-paused session defers
// auto-advance until session /unpause calls hook.onUnpause().
func TestHookQueueUnpauseDefersWhileSessionPausedAndRunsOnSessionUnpause(t *testing.T) {
	h := newHookHarness(t, true)
	ids := h.addItems("waiting task")

	var pauseMu sync.Mutex
	sessionPaused := true
	h.hook.isPaused = func() bool {
		pauseMu.Lock()
		defer pauseMu.Unlock()
		return sessionPaused
	}

	// Unpause the queue while the session itself is paused.
	h.queue.SetPaused(false)
	h.hook.autoAdvanceOrNotice()
	time.Sleep(80 * time.Millisecond)
	if got := len(h.dispatchesSnapshot()); got != 0 {
		t.Fatalf("queue unpause while session paused must not dispatch, got %d", got)
	}

	// Session /unpause triggers the deferred auto-advance immediately.
	pauseMu.Lock()
	sessionPaused = false
	pauseMu.Unlock()
	h.hook.onUnpause()
	h.waitDispatches(1)
	dispatches := h.dispatchesSnapshot()
	if len(dispatches) != 1 || dispatches[0].ID != ids[0] {
		t.Fatalf("dispatches after session unpause = %+v, want [%s]", dispatches, ids[0])
	}
}
