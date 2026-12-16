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
	// Runtime.runBranchOut). nil disables it.
	branchOut func(item QueueItem)
	// notice renders a one-line control notice to the canonical transcript
	// (production: Runtime.emitQueueNotice). nil discards notices.
	notice func(text string)

	mu sync.Mutex
	// lastUserInputAt/lastUserInputTurnID mirror the runtime's user-input
	// tracking (noteUserInput) so rules 3–4 test against one clock source.
	lastUserInputAt   time.Time
	lastUserInputTurnID string
	// lastNoticeKey is the state the ready/paused notice was last emitted
	// for; the notice fires exactly once per unchanged situation. The empty
	// key means "the situation changed, the next notice is eligible".
	lastNoticeKey string
	// fired dedupes hook runs per turn id (the recorder can see the same
	// terminal frame through replay-adjacent paths).
	fired      map[string]bool
	firedOrder []string
	// branchOutInFlight serialises branch-outs: two idle boundaries never
	// stack a second LLM call on the same doing item. It is guarded by mu.
	branchOutInFlight bool
}

func newTurnHook(queue *Queue) *turnHook {
	return &turnHook{queue: queue, fired: make(map[string]bool)}
}

// startTurnHook builds the runtime's production hook wiring: branch-out and
// notice go through the runtime itself, dispatch claims-and-sends through the
// hub send path, and user input is recorded from handleSend.
func startTurnHook(rt *Runtime) *turnHook {
	hook := newTurnHook(rt.Queue)
	hook.branchOut = func(item QueueItem) {
		_, _ = rt.runBranchOut(item, rt.branchOutTimeout(), nil)
	}
	hook.notice = rt.emitQueueNotice
	hook.dispatch = func(item QueueItem, turnID string) error {
		return rt.dispatchAutoSend(item, turnID)
	}
	return hook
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
// Called from the hub send path (handleSend) before the request reaches the
// agent, i.e. from the canonical user-prompt entry point.
func (hook *turnHook) noteUserInput(turnID string) {
	hook.mu.Lock()
	hook.lastUserInputAt = time.Now()
	hook.lastUserInputTurnID = turnID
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
		if queue.DemoteDoingToTodo("user:" + turnID) {
			hook.rememberNotice("")
		}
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
// other branch-outs of the same runtime.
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
	hook.mu.Unlock()
	go func() {
		defer func() {
			hook.mu.Lock()
			hook.branchOutInFlight = false
			hook.mu.Unlock()
		}()
		if hook.branchOut != nil {
			hook.branchOut(item)
		}
	}()
}

// autoAdvanceOrNotice applies rule 5.
func (hook *turnHook) autoAdvanceOrNotice() {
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
		if hook.rememberedNotice("dispatched:" + item.ID) {
			return
		}
		hook.rememberNotice("")
		if err := hook.dispatch(item, hook.turnID()); err != nil {
			slog.Warn("queue auto-advance dispatch failed", "item", item.ID, "error", err)
		}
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

// dispatchAutoSend is the production dispatcher for the hook's rule 5: claim
// the earliest todo as a new turn and send the instruction through the normal
// user-prompt path so it enters history, the transcript, the journal, and the
// rewind timeline exactly like a manual send. A send failure demotes the
// claim back to todo.
func (rt *Runtime) dispatchAutoSend(item QueueItem, turnID string) error {
	if rt.Queue == nil || rt.Agent == nil {
		return fmt.Errorf("queue auto-advance: runtime is not fully wired")
	}
	claimed, err := rt.Queue.MarkSendingAuto("user:"+turnID, turnID)
	if err != nil {
		return err
	}
	if _, err := rt.sendUserPrompt(turnID, claimed.Text); err != nil {
		rt.Queue.DemoteDoingToTodo("user:" + turnID)
		return err
	}
	return nil
}

// sendUserPrompt performs one hub-internal user-prompt submission: the same
// bookkeeping handleSend applies to a client "send" — history initialisation,
// the per-turn transcript commit, the agent send, and the rewind prompt
// checkpoint — so an auto-advanced queue item becomes a first-class turn of
// its own. It returns the submission's acceptance.
func (rt *Runtime) sendUserPrompt(turnID, text string) (accepted bool, err error) {
	if rt.Agent == nil || strings.TrimSpace(text) == "" {
		return false, fmt.Errorf("send user prompt: nothing to send")
	}
	if _, err := rt.ensureCoordinator(); err != nil {
		return false, err
	}
	rt.Agent.InitializeHistory()
	preHistory, _ := rt.Agent.EncodeHistory()
	rt.projMu.Lock()
	preSnap := rt.Projector.Snapshot()
	rt.projMu.Unlock()
	preTranscript, _ := json.Marshal(preSnap)
	model := rt.Agent.ActiveModelState()
	rt.projMu.Lock()
	if err := rt.Projector.AppendUserMessageForTurn("user:"+turnID, turnID, text, model.ModelID, model.ProviderName); err != nil {
		rt.Projector.AppendError(err)
	}
	rt.projMu.Unlock()
	if err := rt.Agent.Send(&agent.Request{Kind: agent.RequestKindUser, Content: text, TurnID: turnID}); err != nil {
		return false, err
	}
	rt.noteUserInput(turnID)
	if tl := rt.currentTimeline(); tl != nil {
		tl.RecordPrompt(turnID, text, preHistory, preTranscript)
	}
	return true, nil
}
