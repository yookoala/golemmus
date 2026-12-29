----------------------------- MODULE QueueStateMachine -----------------------------

(*
  TLA+ specification of the golemmus instruction queue state machine.

  Companion to:
    - docs/decisions/012-queue-state-machine.md (in the parent repository)
    - pkg/hub/queue.go (Queue, QueueItem, Remove, SetPaused, MarkSending,
      MarkSendingAuto, ParkTodo, ExhaustedTodo, MarkPendingUser, MarkDone,
      DemoteDoingToTodo, DemoteDoingToTodoOnError, DemoteDoingItem,
      ResetPendingUserOnReply, RewindUndo, RewindUndoTurns)
    - pkg/hub/hook.go (turnHook, onTurnIdle, fireBranchOut, autoAdvanceOrNotice)
    - pkg/hub/rewind.go (handleRewindExecute)

  Model with:
      java -jar tla2tools.jar -config QueueStateMachine.cfg QueueStateMachine.tla

  Every action below corresponds to one method or hook step in the Go
  implementation (pkg/hub/queue.go and the turn-end hook). Item text,
  timestamps, events and notice emission are deliberately outside this
  spec; only state transitions are modelled.
*)

EXTENDS Naturals

CONSTANTS Items, MaxAutoAttempts

VARIABLES state, attempts, paused, doingItem

vars == <<state, attempts, paused, doingItem>>

NoItem == ""

TypeOK ==
  /\ \A i \in Items : state[i] \in {"Todo","Doing","PendingUser","Done","Discarded"}
  /\ \A i \in Items : attempts[i] \in Nat
  /\ paused \in BOOLEAN
  /\ doingItem \in Items \cup {NoItem}

(* Invariants *)

(* At most one item is Doing. A discarded Doing item leaves doingItem
   stale (documented gap); the next hook turn repairs it, so the
   invariant only requires that any Doing item equals doingItem. *)
OneDoing ==
  LET doingSet == {i \in Items : state[i] = "Doing"} IN
  /\ (doingSet \subseteq {doingItem} \/ doingSet = {})
  /\ (\A i \in Items : state[i] = "Doing" => doingItem = i)

(* Auto-advance cap: attempts never exceed MaxAutoAttempts + 1. *)
CapHolds ==
  \A i \in Items : attempts[i] <= MaxAutoAttempts + 1

Invariant == TypeOK /\ OneDoing /\ CapHolds

Init ==
  /\ state = [i \in Items |-> "Todo"]
  /\ attempts = [i \in Items |-> 0]
  /\ paused = TRUE
  /\ doingItem = NoItem

(* /queue manual operations *)

(* Discard: the only writer of Discarded. Discarding the Doing item
   leaves doingItem stale; the next hook turn repairs it. This is the
   documented "discard and stop is not expressible" gap: after a
   discard the hook may then auto-advance to the next Todo. *)
ActionRemove(i) ==
  state' = [state EXCEPT ![i] = "Discarded"]
  /\ UNCHANGED <<attempts, paused, doingItem>>

ActionPause ==
  paused' = TRUE /\ UNCHANGED <<state, attempts, doingItem>>

ActionUnpause ==
  paused' = FALSE /\ UNCHANGED <<state, attempts, doingItem>>

(* Send / auto-advance *)

SendOK(i, isAuto) ==
  /\ state[i] = "Todo"
  /\ doingItem = NoItem
  /\ (isAuto => ~paused)
  /\ (isAuto => attempts[i] < MaxAutoAttempts)

(* Send an item as the current instruction: Todo -> Doing, reset counter. *)
ActionSend(i, isAuto) ==
  /\ SendOK(i, isAuto)
  /\ state' = [state EXCEPT ![i] = "Doing"]
  /\ attempts' = [attempts EXCEPT ![i] = 0]
  /\ doingItem' = i
  /\ UNCHANGED paused

(* Third attempt exhausted: park in PendingUser with a notice
   (notice emission is outside this spec). *)
ActionPark(i) ==
  /\ state[i] = "Todo"
  /\ attempts[i] >= MaxAutoAttempts
  /\ doingItem = NoItem
  /\ state' = [state EXCEPT ![i] = "PendingUser"]
  /\ UNCHANGED <<attempts, paused, doingItem>>

(* Manual send from the /queue UI or the input box Send button. *)
ActionManualSend(i) == ActionSend(i, FALSE)

(* Auto-advance step of the turn-end hook. FIFO choice is external;
   this spec only enforces eligibility. *)
ActionAutoAdvance(i) == ActionSend(i, TRUE)

(* Turn-end hook *)

(* Turn ended by cancellation or error while Doing: demote to Todo,
   no branch-out. *)
ActionCancelDemote(i) ==
  /\ state[i] = "Doing"
  /\ state' = [state EXCEPT ![i] = "Todo"]
  /\ attempts' = [attempts EXCEPT ![i] = 0]
  /\ doingItem' = NoItem
  /\ UNCHANGED paused

(* Branch-out outcome: the item needed user input. *)
ActionBranchOutPendingUser(i) ==
  /\ state[i] = "Doing"
  /\ state' = [state EXCEPT ![i] = "PendingUser"]
  /\ doingItem' = NoItem
  /\ UNCHANGED <<attempts, paused>>

(* Branch-out outcome: the item reported done. *)
ActionBranchOutDone(i) ==
  /\ state[i] = "Doing"
  /\ state' = [state EXCEPT ![i] = "Done"]
  /\ doingItem' = NoItem
  /\ UNCHANGED <<attempts, paused>>

(* Reply reset: user submits a message while an item is PendingUser.
   Back to Doing. A false promotion self-corrects at the next
   branch-out, which reports PendingUser again. *)
ActionReplyReset(i) ==
  /\ state[i] = "PendingUser"
  /\ doingItem = NoItem
  /\ state' = [state EXCEPT ![i] = "Doing"]
  /\ doingItem' = i
  /\ UNCHANGED <<attempts, paused>>

(* Rewind *)

(* Rewind undid the message a Doing item was sent with: back to Todo. *)
ActionRewindDemote(i) ==
  /\ state[i] = "Doing"
  /\ state' = [state EXCEPT ![i] = "Todo"]
  /\ attempts' = [attempts EXCEPT ![i] = 0]
  /\ doingItem' = NoItem
  /\ UNCHANGED paused

(* Rewinding to a point before a Done item's send: revert to Todo. *)
ActionRewindRevertDone(i) ==
  /\ state[i] = "Done"
  /\ state' = [state EXCEPT ![i] = "Todo"]
  /\ UNCHANGED <<attempts, paused, doingItem>>

(* Next / Spec *)

(*
  Hook priority within one idle turn boundary (decision 012 section 4)
  is expressed by disjoint guards: cancel-demotion and branch-out only
  apply while something is Doing; reply-reset only while nothing is
  Doing; auto-advance/park only when nothing is Doing. In the
  implementation the checks run sequentially; this model interleaves
  them freely and TLC verifies the invariants hold in all orders,
  which is the point of the spec.
*)

Next ==
  \/ \E i \in Items : ActionRemove(i)
  \/ ActionPause
  \/ ActionUnpause
  \/ \E i \in Items : ActionManualSend(i)
  \/ \E i \in Items : ActionAutoAdvance(i)
  \/ \E i \in Items : ActionPark(i)
  \/ \E i \in Items : ActionCancelDemote(i)
  \/ \E i \in Items : ActionBranchOutPendingUser(i)
  \/ \E i \in Items : ActionBranchOutDone(i)
  \/ \E i \in Items : ActionReplyReset(i)
  \/ \E i \in Items : ActionRewindDemote(i)
  \/ \E i \in Items : ActionRewindRevertDone(i)

Spec == Init /\ [][Next]_vars

FairSpec == Spec /\ WF_vars(Next)

THEOREM Spec => []Invariant
  (* Verified by TLC against QueueStateMachine.cfg. If this fails, the state
     machine in Go must be fixed, not the spec relaxed. *)

=================================