package hub

// The turn-end hook (decision 012 "Automatic transitions", plan §4): driven
// by the runtime's existing main-turn event stream — the recorder's view of
// agent events (Kind turn, main conversation only) where the in-flight turn
// is already tracked — NOT by the TUI. When a main turn goes idle the hook
// applies the decision-012 rule order in sequence:
//
//	1. cancelled/errored turn with a doing item → DemoteDoingToTodo, no branch-out;
//	2. a doing item exists → fire the branch-out before anything else;
//	3. reply reset: pending_user item + a user message just sent → back to doing
//	   (the branch-out fires on the reply's own turn boundary via rule 2 — the
//	   designed self-correction step);
//	4. user input arrived within the grace window → user wins; skip auto-advance;
//	5. auto-advance: nothing doing, not paused, todo with budget → claim and
//	   dispatch it; otherwise emit the "ready / paused" notice exactly once
//	   (no re-emit while the situation is unchanged).
//
// Event sources, all pre-existing, reused rather than reinvented:
//
//   - turn outcome: the turn runner's own terminal events (phase
//     completed/canceled/failed, End true) as the hub recorder already sees
//     them; the hook is attached next to the recorder in supervisor.adopt;
//   - user input: Runtime.noteUserInput, called from handleSend — the hub's
//     canonical user-prompt entry point (it mirrors the TUI's submitPrompt
//     bookkeeping, so it observes exactly what the TUI submits, including
//     mid-turn prompts that used to be silently dropped);
//   - notice emission: the canonical projector transcript notice (the same
//     mechanism subagent/bash completion notices use), so TUI and WebUI
//     render identically after (re)attach.
//
// Concurrency: the hook runs on the recorder goroutine, so every blocking
// step (branch-out LLM call, dispatch) moves off it onto a goroutine.
// Branch-outs are serialised per runtime; the fired-turn dedupe is bounded.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// userInputGraceWindow is how long after the hook fires a user prompt still
// counts as "arrived" (decision 012 user-input supremacy: user input
// pre-empts auto-advance and a concurrent branch-out response is discarded).
const userInputGraceWindow = 2 * time.Second

// maxHookFiredTurns bounds the fired-turn dedupe set; pruning is FIFO so a
// long-lived session never accumulates unbounded keys.
const maxHookFiredTurns = 256

// turnHook is the queue's reaction to main-turn idle boundaries on one
// runtime. Its collaborators are injected so the decision order can be
// unit-tested without an agent; production wiring fills them from the runtime
// (see startTurnHook and Runtime.dispatchAutoSend).
type turnHook struct {
	// queue is the instruction queue the hook acts on (nil disables it).
	queue *Queue
	// dispatch claims-and-sends one todo item as an instruction. nil disables
	// auto-advance dispatch; notices still fire.
	dispatch func(item QueueItem, turnID string) error
	// branchOut runs one bounded branch-out for the doing item (production:
	// Runtime.runBranchOutWithStaleCheck) and reports whether the item cleanly
	// transitioned to done. isStale reports whether user input intervened or a
	// new turn became active mid-flight. nil disables branch-out.
	branchOut func(item QueueItem, isStale func() bool) (appliedDone bool)
	// notice renders a one-line control notice to the canonical transcript
	// (production: Runtime.emitQueueNotice). nil discards notices.
	notice func(text string)
	// isPaused reports whether the owning session is opportunistically paused
	// or pausing (CP3 gate). When true, branch-out and auto-advance are
	// deferred until onUnpause().
	isPaused func() bool
	// isTurnActive reports whether a main-conversation turn is currently active
	// on the runtime (production: Runtime.isTurnActive). nil assumes idle.
	isTurnActive func() bool

	mu sync.Mutex
	// deferredIdle records an idle turn boundary skipped while paused so
	// onUnpause() re-evaluates branch-out / auto-advance once active again.
	deferredIdle   bool
	deferredTurnID string
	deferredPhase  agent.TurnPhase
	// lastUserInputAt/lastUserInputTurnID mirror the runtime's user-input
	// tracking (noteUserInput) so rules 3–4 test against one clock source.
	// userInputGen increments monotonically on every real user submission so
	// in-flight branch-outs and async dispatches can detect concurrent user
	// input cleanly.
	lastUserInputAt     time.Time
	lastUserInputTurnID string
	userInputGen        uint64
	// lastNoticeKey is the state the ready/paused notice was last emitted
	// for; the notice fires exactly once per unchanged situation. The empty
	// key means "the situation changed, the next notice is eligible".
	lastNoticeKey string
	// fired dedupes hook runs per turn id (the recorder can see the same
	// terminal frame through replay-adjacent paths).
	fired      map[string]bool
	firedOrder []string
	// branchOutInFlight serialises branch-outs: two idle boundaries never
	// stack a second LLM call on the same doing item. Guarded by mu.
	branchOutInFlight bool
	// dispatchInFlight serialises async auto-advance dispatches so concurrent
	// triggers (turn end, branch-out completion, unpause) cannot double-dispatch.
	dispatchInFlight bool
}

func newTurnHook(queue *Queue) *turnHook {
	return &turnHook{queue: queue, fired: make(map[string]bool)}
}

// startTurnHook builds the runtime's production hook wiring: branch-out and
// notice go through the runtime itself, dispatch claims-and-sends through the
// hub send path, and user input is recorded from handleSend.
func startTurnHook(rt *Runtime) *turnHook {
	hook := newTurnHook(rt.Queue)
	hook.isTurnActive = rt.isTurnActive
	hook.branchOut = func(item QueueItem, isStale func() bool) bool {
		_, appliedDone, _ := rt.runBranchOutWithStaleCheck(item, rt.branchOutTimeout(), nil, isStale)
		return appliedDone
	}
	hook.notice = rt.emitQueueNotice
	hook.dispatch = func(item QueueItem, turnID string) error {
		return rt.dispatchAutoSend(item, turnID)
	}
	hook.isPaused = rt.IsPausedOrPausing
	return hook
}

// onUnpause re-evaluates an idle boundary that was deferred while the session
// was paused or pausing.
func (hook *turnHook) onUnpause() {
	if hook == nil || hook.queue == nil {
		return
	}
	hook.mu.Lock()
	if !hook.deferredIdle {
		hook.mu.Unlock()
		return
	}
	turnID, phase := hook.deferredTurnID, hook.deferredPhase
	hook.deferredIdle = false
	hook.deferredTurnID = ""
	hook.deferredPhase = ""
	hook.mu.Unlock()
	hook.onTurnIdle(turnID, phase)
}

// noteUserInput records that a user prompt was submitted (rules 3–4 key on
// it) and applies the reply reset at submission time: a user message sent
// while an item is pending_user flips that item back to doing, bound to the
// reply's turn (decision 012 rule 2: "when the user submits a message while
// an item is pending_user, that item automatically returns to doing"). Pause
// never blocks the reset — an actively replying user is always honoured —
// and the reply's own turn boundary later branch-outs on the item (rule 2),
// the designed self-correction step for a false promotion.
//
// Called from the hub send path (handleSend) after Agent.Send succeeds, i.e.
// from the canonical human user-prompt entry point.
func (hook *turnHook) noteUserInput(turnID string) {
	hook.mu.Lock()
	hook.lastUserInputAt = time.Now()
	hook.lastUserInputTurnID = turnID
	hook.userInputGen++
	hook.mu.Unlock()
	if hook.queue == nil {
		return
	}
	if _, ok := hook.queue.FirstPendingUser(); ok {
		if _, flipped := hook.queue.ResetPendingUserOnReply("user:"+turnID, turnID); flipped {
			hook.rememberNotice("")
		}
	}
}

func (hook *turnHook) userInputGeneration() uint64 {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return hook.userInputGen
}

// clearUserInput expires the user-input-supremacy grace window without
// touching the queue. The busy-state offer path (plan §6, handleSend) calls
// it after a prompt was routed to the instruction queue: that prompt never
// reached the agent, so it must not keep rule 4's grace window open at the
// busy turn's boundary — the queued item must auto-advance there instead of
// being skipped as "the user just spoke".
func (hook *turnHook) clearUserInput() {
	hook.mu.Lock()
	hook.lastUserInputAt = time.Time{}
	hook.lastUserInputTurnID = ""
	hook.mu.Unlock()
}

// onTurnEvent is the hook's entry point from the runtime recorder: classify
// one main-conversation turn event and run the hook exactly once on its
// terminal frame.
func (hook *turnHook) onTurnEvent(event *agent.Event) {
	if hook.queue == nil || event == nil || !event.End || event.TurnID == "" {
		return
	}
	hook.mu.Lock()
	if hook.fired[event.TurnID] {
		hook.mu.Unlock()
		return
	}
	hook.fired[event.TurnID] = true
	hook.firedOrder = append(hook.firedOrder, event.TurnID)
	if len(hook.firedOrder) > maxHookFiredTurns {
		drop := hook.firedOrder[0]
		hook.firedOrder = hook.firedOrder[1:]
		delete(hook.fired, drop)
	}
	hook.mu.Unlock()
	hook.onTurnIdle(event.TurnID, event.Phase)
}

// deferIfSessionPaused enforces the CP3 inter-turn pause gate: if the owning
// session is opportunistically pausing or paused, record deferredIdle so
// onUnpause() re-evaluates branch-out / auto-advance once active again.
func (hook *turnHook) deferIfSessionPaused(turnID string, phase agent.TurnPhase) bool {
	if hook.isPaused == nil || !hook.isPaused() {
		return false
	}
	hook.mu.Lock()
	hook.deferredIdle = true
	if turnID != "" {
		hook.deferredTurnID = turnID
		hook.deferredPhase = phase
	}
	hook.mu.Unlock()
	return true
}

// onTurnIdle applies the decision-012 rule order at one idle boundary.
// cancelledOrErrored is derived from the turn's own terminal phase; turnID is
// the cancelled/errored turn's id, which rule 1 binds the demote to so a
// stale cancel frame can never demote a doing item a newer turn claimed.
func (hook *turnHook) onTurnIdle(turnID string, phase agent.TurnPhase) {
	queue := hook.queue

	// Rule 1: cancelled/errored turn with a doing item → demote to todo with
	// the counter reset; no branch-out. The demote is bound to the cancelled
	// turn's id (the queue keys the doing item's binding as "user:"+turnID):
	// a stale cancel of a turn that sent no queue item — or whose item was
	// already superseded by a newer turn — must not touch a newer doing item.
	if (phase == agent.TurnPhaseCanceled || phase == agent.TurnPhaseFailed) && queue.HasDoing() {
		if item, ok := queue.DoingItemBySentTurnID(turnID); ok {
			// Demote by the item, not by the message binding, so the binding
			// the manual-send path wrote (MarkSending with any message id)
			// still matches. Failed turns preserve AutoCount so repeated
			// failures hit MaxAutoAttempts and park in pending_user; explicit
			// cancellations reset AutoCount.
			var demoted bool
			if phase == agent.TurnPhaseFailed {
				demoted = queue.DemoteDoingItemOnError(item.ID)
			} else {
				demoted = queue.DemoteDoingItem(item.ID)
			}
			if demoted {
				hook.rememberNotice("")
			}
		}
		return
	}

	// CP3 (Inter-Turn Pause Gate): defer branch-out and auto-advance while
	// the session is pausing or paused; re-evaluate on /unpause.
	if hook.deferIfSessionPaused(turnID, phase) {
		return
	}

	// Rule 2: a doing item exists → branch out before anything else.
	if queue.HasDoing() {
		hook.fireBranchOut()
		return
	}

	// Rule 4 (user-input supremacy): a user prompt arrived within the grace
	// window → the user's message wins; skip auto-advance. (The reply reset
	// of rule 3 already happened at submission time in noteUserInput — the
	// flipped item is doing by now and rule 2 branch-outs on it, exactly the
	// self-correction loop decision 012 describes.)
	if hook.userInputRecently() {
		hook.rememberNotice("")
		return
	}

	// Rule 5: auto-advance, or the one-shot ready/paused notice.
	hook.autoAdvanceOrNotice()
}

// fireBranchOut runs one bounded branch-out for the doing item on its own
// goroutine (the LLM call must not hold the recorder), serialised against
// other branch-outs of the same runtime. It snapshots userInputGen before
// launching; if user input arrived or a new turn started mid-flight, the
// branch-out outcome is discarded. When the branch-out cleanly marks the item
// done and no user input intervened, rule 5 runs so the next queued item
// auto-advances (or emits the paused notice).
func (hook *turnHook) fireBranchOut() {
	item, ok := hook.queue.DoingItem()
	if !ok {
		return
	}
	hook.mu.Lock()
	if hook.branchOutInFlight {
		hook.mu.Unlock()
		return
	}
	hook.branchOutInFlight = true
	startGen := hook.userInputGen
	hook.mu.Unlock()
	isStale := func() bool {
		if hook.userInputGeneration() != startGen {
			return true
		}
		if hook.isTurnActive != nil && hook.isTurnActive() {
			return true
		}
		return false
	}
	go func() {
		var appliedDone bool
		defer func() {
			hook.mu.Lock()
			hook.branchOutInFlight = false
			genChanged := hook.userInputGen != startGen
			hook.mu.Unlock()
			if !appliedDone || genChanged {
				return
			}
			if hook.isTurnActive != nil && hook.isTurnActive() {
				return
			}
			if hook.deferIfSessionPaused("", "") {
				return
			}
			hook.autoAdvanceOrNotice()
		}()
		if hook.branchOut != nil {
			appliedDone = hook.branchOut(item, isStale)
		}
	}()
}

// autoAdvanceOrNotice applies rule 5. Dispatch runs asynchronously off the
// recorder goroutine with an in-flight guard so concurrent triggers cannot
// double-dispatch and blocking sends never stall event recording.
func (hook *turnHook) autoAdvanceOrNotice() {
	if hook.deferIfSessionPaused("", "") {
		return
	}
	queue := hook.queue
	if queue.Paused() {
		if item, ok := queue.FirstTodo(); ok {
			if hook.rememberedNotice("paused:" + item.ID) {
				return
			}
			hook.emitNotice("queue: item " + item.ID + " ready — /queue_unpause to start, or open /queue")
			hook.rememberNotice("paused:" + item.ID)
		}
		return
	}
	if item, ok := queue.FirstTodo(); ok {
		if item.AutoCount >= MaxAutoAttempts {
			// Auto-advance cap (decision 012): the item failed repeatedly and
			// needs a human decision — park it and notice once.
			if err := queue.ParkTodo(item.ID); err == nil {
				hook.emitNotice("queue: item " + item.ID + " failed repeatedly and needs a human decision (/queue)")
				hook.rememberNotice("exhausted:" + item.ID)
			}
			return
		}
		if hook.dispatch == nil {
			hook.rememberNotice("no-dispatch:" + item.ID)
			return
		}
		hook.mu.Lock()
		if hook.dispatchInFlight {
			hook.mu.Unlock()
			return
		}
		hook.dispatchInFlight = true
		startGen := hook.userInputGen
		hook.lastNoticeKey = ""
		hook.mu.Unlock()
		go func() {
			defer func() {
				hook.mu.Lock()
				hook.dispatchInFlight = false
				hook.mu.Unlock()
			}()
			if hook.userInputGeneration() != startGen {
				return
			}
			if hook.isTurnActive != nil && hook.isTurnActive() {
				return
			}
			if hook.deferIfSessionPaused("", "") {
				return
			}
			if queue.Paused() || queue.HasDoing() {
				return
			}
			if err := hook.dispatch(item, hook.turnID()); err != nil {
				slog.Warn("queue auto-advance dispatch failed", "item", item.ID, "error", err)
			}
		}()
		return
	}
	// Nothing to send and nothing doing: an idle queue needs no notice at
	// all; the empty key keeps a later situation change eligible.
	hook.rememberNotice("")
}

// turnID mints the turn id for an auto-advanced dispatch (the same uuid
// generation the TUI's submitPrompt uses).
func (hook *turnHook) turnID() string { return uuid.NewString() }

// emitNotice renders a one-line control notice to the canonical transcript
// through the injected notice sink.
func (hook *turnHook) emitNotice(text string) {
	if hook.notice == nil {
		return
	}
	hook.notice(text)
}

// rememberedNotice reports whether the dedupe key was already emitted and is
// still current (the notice fires exactly once per unchanged situation).
func (hook *turnHook) rememberedNotice(key string) bool {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return hook.lastNoticeKey == key
}

// rememberNotice updates the notice-dedupe key; the empty key means "the
// situation changed, the next notice is eligible".
func (hook *turnHook) rememberNotice(key string) {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	hook.lastNoticeKey = key
}

// userInputRecently reports whether a user prompt arrived within the grace
// window (decision 012 user-input supremacy over auto-advance).
func (hook *turnHook) userInputRecently() bool {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return !hook.lastUserInputAt.IsZero() && time.Since(hook.lastUserInputAt) <= userInputGraceWindow
}

// lastUserInputTurnID returns the turn id of the most recent user prompt.
func (hook *turnHook) latestUserInputTurn() string {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return hook.lastUserInputTurnID
}

// onTurnEvent feeds one recorder event into the queue hook (called from
// Runtime.record for main-conversation turn-kind events).
func (rt *Runtime) onTurnEvent(event *agent.Event) {
	if rt.hook == nil {
		return
	}
	rt.hook.onTurnEvent(event)
}

// noteUserInput records a user prompt submission for the hook's
// user-input-supremacy and reply-reset rules (called from handleSend).
func (rt *Runtime) noteUserInput(turnID string) {
	if rt.hook == nil {
		return
	}
	rt.hook.noteUserInput(turnID)
}

// isBranchOutInFlight reports whether a branch-out LLM call is currently running.
func (hook *turnHook) isBranchOutInFlight() bool {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return hook.branchOutInFlight
}

// isDispatchInFlight reports whether an async auto-advance dispatch is running.
func (hook *turnHook) isDispatchInFlight() bool {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return hook.dispatchInFlight
}

// isTurnActive reports whether a main-conversation turn is currently active.
func (rt *Runtime) isTurnActive() bool {
	if rt == nil {
		return false
	}
	rt.turnMu.Lock()
	defer rt.turnMu.Unlock()
	return rt.activeTurnID != ""
}

// isIdleForAutoAdvance reports whether the runtime has no active turn, no
// doing queue item, no in-flight branch-out, no in-flight dispatch, and is
// not opportunistically pausing or paused.
func (rt *Runtime) isIdleForAutoAdvance() bool {
	if rt == nil || rt.Queue == nil {
		return false
	}
	if rt.isTurnActive() || rt.Queue.HasDoing() || rt.IsPausedOrPausing() {
		return false
	}
	if rt.hook != nil && (rt.hook.isBranchOutInFlight() || rt.hook.isDispatchInFlight()) {
		return false
	}
	return true
}

// triggerAutoAdvanceIfIdle asynchronously runs the hook's rule 5 when the
// session is idle (used when queue_set_paused transitions paused to false so
// waiting todo items start immediately without needing another turn boundary).
// When the session is opportunistically pausing or paused (CP3), it defers
// the evaluation until session /unpause calls hook.onUnpause().
func (rt *Runtime) triggerAutoAdvanceIfIdle() {
	if rt == nil || rt.hook == nil {
		return
	}
	if rt.IsPausedOrPausing() {
		rt.hook.deferIfSessionPaused("", "")
		return
	}
	if !rt.isIdleForAutoAdvance() {
		return
	}
	go func() {
		if rt.IsPausedOrPausing() {
			rt.hook.deferIfSessionPaused("", "")
			return
		}
		if !rt.isIdleForAutoAdvance() {
			return
		}
		rt.hook.autoAdvanceOrNotice()
	}()
}

// dispatchAutoSend is the production dispatcher for the hook's rule 5: claim
// the earliest todo as a new turn and send the instruction through the normal
// user-prompt path so it enters history, the transcript, the journal, and the
// rewind timeline exactly like a manual send. A send failure demotes the
// claim back to todo.
func (rt *Runtime) dispatchAutoSend(item QueueItem, turnID string) error {
	if rt.Agent == nil {
		return fmt.Errorf("queue auto-advance: runtime is not fully wired")
	}
	claimed, err := rt.Queue.MarkSendingAuto("user:"+turnID, turnID)
	if err != nil {
		return err
	}
	return rt.dispatchClaimed(rt.Queue, claimed, turnID)
}

// dispatchClaimed sends one already-claimed item (its SentTurnID binding is
// recorded) through the canonical user-prompt path so it becomes a
// first-class turn. A send failure demotes the claim back to todo so the
// item can retry; it is shared by the auto-advance and manual-send dispatch
// paths.
func (rt *Runtime) dispatchClaimed(queue *Queue, item QueueItem, turnID string) error {
	if _, err := rt.sendUserPromptWithAuthor(turnID, item.Text, item.AuthorID, item.AuthorName); err != nil {
		queue.DemoteDoingToTodoOnError("user:" + turnID)
		return err
	}
	return nil
}

// sendUserPrompt performs one hub-internal user-prompt submission.
func (rt *Runtime) sendUserPrompt(turnID, text string) (accepted bool, err error) {
	return rt.sendUserPromptWithAuthor(turnID, text, "", "")
}

func (rt *Runtime) sendUserPromptWithAuthor(turnID, text, authorID, authorName string) (accepted bool, err error) {
	if rt.Agent == nil || strings.TrimSpace(text) == "" {
		return false, fmt.Errorf("send user prompt: nothing to send")
	}
	if _, err := rt.ensureCoordinator(); err != nil {
		return false, err
	}
	rt.sendMu.Lock()
	defer rt.sendMu.Unlock()
	if rt.hasActiveMainTurn() {
		return false, fmt.Errorf("send user prompt: a turn is already in progress")
	}
	rt.turnMu.Lock()
	rt.activeTurnID = turnID
	rt.turnMu.Unlock()

	rt.Agent.InitializeHistory()
	preHistory, _ := rt.Agent.EncodeHistory()
	rt.projMu.Lock()
	preSnap := rt.Projector.Snapshot()
	rt.projMu.Unlock()
	preTranscript, _ := json.Marshal(preSnap)
	now := time.Now()
	itemID := "user:" + turnID
	model := rt.Agent.ActiveModelState()
	rt.projMu.Lock()
	if err := rt.Projector.AppendUserMessageForTurnWithAuthor(itemID, turnID, text, model.ModelID, model.ProviderName, authorID, authorName); err != nil {
		rt.Projector.AppendError(err)
	}
	rt.projMu.Unlock()
	rt.notifyQueuePrompt(wire.QueuePromptParams{
		SessionID:    rt.SessionID(),
		TurnID:       turnID,
		ItemID:       itemID,
		Text:         text,
		ModelID:      model.ModelID,
		ProviderName: model.ProviderName,
		AuthorID:     authorID,
		AuthorName:   authorName,
		CreatedAt:    now,
	})
	if err := rt.Agent.Send(&agent.Request{Kind: agent.RequestKindUser, Content: text, TurnID: turnID}); err != nil {
		rt.turnMu.Lock()
		if rt.activeTurnID == turnID {
			rt.activeTurnID = ""
		}
		rt.turnMu.Unlock()
		return false, err
	}
	if tl := rt.currentTimeline(); tl != nil {
		tl.RecordPrompt(turnID, text, preHistory, preTranscript)
	}
	return true, nil
}

// OfferPromptToQueue routes a human prompt that arrived while the main
// conversation is busy to the instruction queue instead of the agent.
func (rt *Runtime) OfferPromptToQueue(text string) (offered bool) {
	return rt.OfferPromptToQueueWithAuthor(text, "", "")
}

// OfferPromptToQueueWithAuthor routes a busy human prompt to the instruction
// queue with optional author attribution.
func (rt *Runtime) OfferPromptToQueueWithAuthor(text, authorID, authorName string) (offered bool) {
	if rt.Queue == nil {
		return false
	}
	rt.turnMu.Lock()
	busy := rt.activeTurnID != ""
	rt.turnMu.Unlock()
	if !busy {
		return false
	}
	itemID, err := rt.Queue.AddWithAuthor(text, authorID, authorName)
	if err != nil {
		return false
	}
	rt.emitQueueNotice("queue: instruction queued (" + itemID + "); it will be sent when the current turn ends")
	return true
}
