----------------------------- MODULE TurnRunner -----------------------------

(*
  TLA+ specification of the golemmus turnRunner loop, opportunistic session
  pause state machine (active -> pausing -> paused -> active), and immediately
  connected subsystems:
    - pkg/agent/turn_runner.go (turnRunner.RunTurnWithOutcome): Checkpoints
      CP1 (pre-compaction / pre-route-resolve), CP2 (post-stream /
      pre-tool-batch), and tool execution rounds
    - pkg/agent/operation_gate.go (operationGate): out-of-band control ops
      (/pause, /unpause, Cancel)
    - pkg/agent/pause.go (PauseState, pauseController) & pkg/tool/pause.go
      (PauseScope, PauseParticipant, WithPauseScope, PauseScopeFrom) &
      pkg/agent/agent.go, pkg/agent/subagent.go: context-carried participant
      join/drain/pause/leave protocol
    - pkg/agent/stall.go (toolStallChecker): stall micro-judge lifecycle
    - pkg/hub/hook.go (turnHook): Checkpoint CP3 inter-turn hub control plane
      (hook deferral & buffered wakeups while paused)
    - pkg/db/session.go (RenewConversationSessionLease) &
      pkg/hub/persistence.go (coordinator): sleep-safe DB session lease
      renewal across LaptopSleep / LaptopWake

  Model with:
      tlc -workers auto -cleanup -config docs/specs/TurnRunner.cfg docs/specs/TurnRunner.tla
*)

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  ToolCalls,     \* Bounded set of tool call IDs, e.g. {t1, t2}
  Participants,  \* Bounded set of PauseScope participants (subagents / pause-aware tools), e.g. {p1}
  MaxRounds      \* Max LLM generation rounds per turn, e.g. 2

VARIABLES
  turnPhase,        \* Current turnRunner phase
  opActive,         \* operationGate busy flag
  cancelRequested,  \* Out-of-band Terminate / Ctrl+C requested
  pauseState,       \* "active" | "pausing" | "paused"
  unpauseIssued,    \* Explicit unpause signal waiting to resume
  round,            \* Generation round counter within a turn (0..MaxRounds)
  sessMessages,     \* Sequence of typed history entries
  pendingToolCalls, \* Tool call IDs held at CP2 before appending to history
  remainingTools,   \* Tool call IDs left to execute in current batch
  stallCheckActive, \* Whether toolStallChecker LLM micro-judge is active
  participantState, \* [Participants -> {"inactive", "active", "draining", "paused"}]
  hookPending,      \* Hub turnHook has work (branch-out / auto-advance)
  hookActive,       \* Hub turnHook is currently executing outbound work
  hookDeferred,     \* Hub turnHook deferred while paused
  bufferedWakeup,   \* Buffered subagent/bash completion wakeup while paused
  sleeping,         \* Host laptop is asleep
  leaseOwner,       \* "self" | "outsider"
  leaseExpired,     \* Wall-clock TTL expired (e.g. during sleep)
  outsiderStole,    \* Whether an outsider acquired the expired lease
  lostLease         \* coordinator.lostLease flag

vars == <<
  turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
  sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
  participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
  sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
>>

TurnPhases == {
  "idle",
  "cp1",
  "cp1_paused",
  "compacting",
  "resolving_route",
  "streaming",
  "validating_tools",
  "cp2_paused",
  "executing_tools",
  "turn_end",
  "canceled",
  "failed"
}

SafeParentPhases == {
  "idle", "cp1_paused", "cp2_paused", "turn_end", "canceled", "failed"
}

OutboundParentPhases == {
  "compacting", "resolving_route", "streaming", "executing_tools"
}

PauseStates == {"active", "pausing", "paused"}
ParticipantStates == {"inactive", "active", "draining", "paused"}

(* History entry constructors *)
UserMsg == [kind |-> "user", ids |-> {}, id |-> ""]
AssistantTextMsg == [kind |-> "assistant_text", ids |-> {}, id |-> ""]
AssistantToolCallsMsg(ids) == [kind |-> "assistant_tool_calls", ids |-> ids, id |-> ""]
ToolResponseMsg(tid) == [kind |-> "tool_response", ids |-> {}, id |-> tid]

HistoryEntries ==
  {UserMsg, AssistantTextMsg}
  \cup {AssistantToolCallsMsg(S) : S \in ((SUBSET ToolCalls) \ {{}})}
  \cup {ToolResponseMsg(t) : t \in ToolCalls}

(* Control-op enabling predicates — deliberately independent of opActive *)
CanIssuePause   == ~sleeping /\ pauseState = "active"
CanIssueUnpause == ~sleeping /\ pauseState \in {"pausing", "paused"}
CanIssueCancel  == ~sleeping /\ opActive /\ ~cancelRequested

(* ========================================================================= *)
(* Safety Invariants                                                         *)
(* ========================================================================= *)

TypeOK ==
  /\ turnPhase \in TurnPhases
  /\ opActive \in BOOLEAN
  /\ cancelRequested \in BOOLEAN
  /\ pauseState \in PauseStates
  /\ unpauseIssued \in BOOLEAN
  /\ round \in 0..MaxRounds
  /\ sessMessages \in Seq(HistoryEntries)
  /\ pendingToolCalls \subseteq ToolCalls
  /\ remainingTools \subseteq ToolCalls
  /\ stallCheckActive \in BOOLEAN
  /\ participantState \in [Participants -> ParticipantStates]
  /\ hookPending \in BOOLEAN
  /\ hookActive \in BOOLEAN
  /\ hookDeferred \in BOOLEAN
  /\ bufferedWakeup \in BOOLEAN
  /\ sleeping \in BOOLEAN
  /\ leaseOwner \in {"self", "outsider"}
  /\ leaseExpired \in BOOLEAN
  /\ outsiderStole \in BOOLEAN
  /\ lostLease \in BOOLEAN

(* Every assistant_tool_calls(ids) entry in sessMessages is immediately
   followed by matching tool_response(id) entries for all id \in ids
   whenever we are not mid-batch in executing_tools. *)
HistoryToolCallInvariant ==
  (turnPhase /= "executing_tools") =>
    \A i \in 1..Len(sessMessages) :
      sessMessages[i].kind = "assistant_tool_calls" =>
        LET ids == sessMessages[i].ids
            k   == Cardinality(ids)
        IN  /\ i + k <= Len(sessMessages)
            /\ \A j \in (i + 1)..(i + k) : sessMessages[j].kind = "tool_response"
            /\ {sessMessages[j].id : j \in (i + 1)..(i + k)} = ids

(* While paused, no outbound LLM call, compaction, tool execution, stall
   check, or hub turnHook (branch-out / auto-advance) is active. *)
NoOutboundWhilePaused ==
  (pauseState = "paused") =>
    /\ turnPhase \notin OutboundParentPhases
    /\ ~stallCheckActive
    /\ ~hookActive

(* Root only reports paused once every joined PauseScope participant has
   either reported paused or left the scope. *)
SubtreePauseConsistency ==
  (pauseState = "paused") =>
    \A p \in Participants : participantState[p] \in {"inactive", "paused"}

(* Waking from LaptopSleep without an outsider stealing the expired lease
   never triggers lostLease. *)
LeaseSurvivesSameHolderSleep ==
  (~outsiderStole) => (~lostLease)

(* ========================================================================= *)
(* Initial State                                                             *)
(* ========================================================================= *)

Init ==
  /\ turnPhase = "idle"
  /\ opActive = FALSE
  /\ cancelRequested = FALSE
  /\ pauseState = "active"
  /\ unpauseIssued = FALSE
  /\ round = 0
  /\ sessMessages = << >>
  /\ pendingToolCalls = {}
  /\ remainingTools = {}
  /\ stallCheckActive = FALSE
  /\ participantState = [p \in Participants |-> "inactive"]
  /\ hookPending = FALSE
  /\ hookActive = FALSE
  /\ hookDeferred = FALSE
  /\ bufferedWakeup = FALSE
  /\ sleeping = FALSE
  /\ leaseOwner = "self"
  /\ leaseExpired = FALSE
  /\ outsiderStole = FALSE
  /\ lostLease = FALSE

(* ========================================================================= *)
(* Out-of-Band Control Operations (bypass operationGate)                     *)
(* ========================================================================= *)

RequestPause ==
  /\ CanIssuePause
  /\ IF turnPhase \in SafeParentPhases
        /\ ~hookActive
        /\ ~stallCheckActive
        /\ (\A p \in Participants : participantState[p] \in {"inactive", "paused"})
     THEN pauseState' = "paused"
     ELSE pauseState' = "pausing"
  /\ unpauseIssued' = FALSE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, round, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* User issues /unpause while pausing or paused *)
IssueUnpause ==
  /\ CanIssueUnpause
  /\ ~unpauseIssued
  /\ unpauseIssued' = TRUE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, round, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Complete unpause: return to active, resume paused participants, re-arm deferred hook *)
CompleteUnpause ==
  /\ ~sleeping
  /\ unpauseIssued
  /\ pauseState \in {"pausing", "paused"}
  /\ pauseState' = "active"
  /\ unpauseIssued' = FALSE
  /\ participantState' = [p \in Participants |->
       IF participantState[p] \in {"draining", "paused"} THEN "active" ELSE participantState[p]]
  /\ hookPending' = (hookPending \/ hookDeferred)
  /\ hookDeferred' = FALSE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, round, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, hookActive,
       bufferedWakeup, sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

RequestCancel ==
  /\ CanIssueCancel
  /\ cancelRequested' = TRUE
  /\ UNCHANGED <<
       turnPhase, opActive, pauseState, unpauseIssued, round, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Settle pausing -> paused once root, hook, stall check, and all participants are parked *)
SettlePaused ==
  /\ ~sleeping
  /\ pauseState = "pausing"
  /\ turnPhase \in SafeParentPhases
  /\ ~hookActive
  /\ ~stallCheckActive
  /\ \A p \in Participants : participantState[p] \in {"inactive", "paused"}
  /\ pauseState' = "paused"
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, unpauseIssued, round, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* ========================================================================= *)
(* turnRunner Lifecycle Actions                                              *)
(* ========================================================================= *)

(* Start a new user turn (only while active and idle; rejected while paused) *)
StartTurn ==
  /\ ~sleeping
  /\ pauseState = "active"
  /\ turnPhase = "idle"
  /\ ~opActive
  /\ ~hookActive
  /\ opActive' = TRUE
  /\ cancelRequested' = FALSE
  /\ turnPhase' = "cp1"
  /\ round' = 0
  /\ sessMessages' = << UserMsg >>
  /\ pendingToolCalls' = {}
  /\ remainingTools' = {}
  /\ UNCHANGED <<
       pauseState, unpauseIssued, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Drain a buffered subagent/bash wakeup once active and idle *)
DrainBufferedWakeup ==
  /\ ~sleeping
  /\ pauseState = "active"
  /\ turnPhase = "idle"
  /\ ~opActive
  /\ ~hookActive
  /\ bufferedWakeup
  /\ bufferedWakeup' = FALSE
  /\ opActive' = TRUE
  /\ cancelRequested' = FALSE
  /\ turnPhase' = "cp1"
  /\ round' = 0
  /\ sessMessages' = << UserMsg >>
  /\ pendingToolCalls' = {}
  /\ remainingTools' = {}
  /\ UNCHANGED <<
       pauseState, unpauseIssued, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* CP1: Top of turnRunner loop, before compaction & ResolveInferenceRoute *)
CP1Park ==
  /\ ~sleeping
  /\ turnPhase = "cp1"
  /\ ~cancelRequested
  /\ pauseState \in {"pausing", "paused"}
  /\ turnPhase' = "cp1_paused"
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

CP1Cancel ==
  /\ ~sleeping
  /\ turnPhase \in {"cp1", "cp1_paused"}
  /\ cancelRequested
  /\ turnPhase' = "canceled"
  /\ opActive' = FALSE
  /\ cancelRequested' = FALSE
  /\ UNCHANGED <<
       pauseState, unpauseIssued, round, sessMessages, pendingToolCalls,
       remainingTools, stallCheckActive, participantState, hookPending, hookActive,
       hookDeferred, bufferedWakeup, sleeping, leaseOwner, leaseExpired,
       outsiderStole, lostLease
     >>

CP1Resume ==
  /\ ~sleeping
  /\ turnPhase = "cp1_paused"
  /\ ~cancelRequested
  /\ pauseState = "active"
  /\ turnPhase' = "cp1"
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

CP1StartCompacting ==
  /\ ~sleeping
  /\ turnPhase = "cp1"
  /\ ~cancelRequested
  /\ pauseState = "active"
  /\ turnPhase' = "compacting"
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

CompactingFinish ==
  /\ ~sleeping
  /\ turnPhase = "compacting"
  /\ IF cancelRequested THEN
       /\ turnPhase' = "canceled"
       /\ opActive' = FALSE
       /\ cancelRequested' = FALSE
     ELSE
       /\ turnPhase' = "resolving_route"
       /\ UNCHANGED <<opActive, cancelRequested>>
  /\ UNCHANGED <<
       pauseState, unpauseIssued, round, sessMessages, pendingToolCalls,
       remainingTools, stallCheckActive, participantState, hookPending, hookActive,
       hookDeferred, bufferedWakeup, sleeping, leaseOwner, leaseExpired,
       outsiderStole, lostLease
     >>

CP1StartRouteResolve ==
  /\ ~sleeping
  /\ turnPhase = "cp1"
  /\ ~cancelRequested
  /\ pauseState = "active"
  /\ turnPhase' = "resolving_route"
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

RouteResolveFinish ==
  /\ ~sleeping
  /\ turnPhase = "resolving_route"
  /\ turnPhase' = "streaming"
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Streaming finishes: text-only response, tool-call response, cancel, or error *)
StreamFinishText ==
  /\ ~sleeping
  /\ turnPhase = "streaming"
  /\ ~cancelRequested
  /\ turnPhase' = "turn_end"
  /\ opActive' = FALSE
  /\ sessMessages' = Append(sessMessages, AssistantTextMsg)
  /\ hookPending' = TRUE
  /\ UNCHANGED <<
       cancelRequested, pauseState, unpauseIssued, round, pendingToolCalls,
       remainingTools, stallCheckActive, participantState, hookActive, hookDeferred,
       bufferedWakeup, sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

StreamFinishWithTools ==
  /\ ~sleeping
  /\ turnPhase = "streaming"
  /\ ~cancelRequested
  /\ round < MaxRounds
  /\ turnPhase' = "validating_tools"
  /\ round' = round + 1
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

StreamCancel ==
  /\ ~sleeping
  /\ turnPhase = "streaming"
  /\ cancelRequested
  /\ turnPhase' = "canceled"
  /\ opActive' = FALSE
  /\ cancelRequested' = FALSE
  /\ sessMessages' = Append(sessMessages, AssistantTextMsg)
  /\ UNCHANGED <<
       pauseState, unpauseIssued, round, pendingToolCalls, remainingTools,
       stallCheckActive, participantState, hookPending, hookActive, hookDeferred,
       bufferedWakeup, sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

StreamFail ==
  /\ ~sleeping
  /\ turnPhase = "streaming"
  /\ ~cancelRequested
  /\ turnPhase' = "failed"
  /\ opActive' = FALSE
  /\ UNCHANGED <<
       cancelRequested, pauseState, unpauseIssued, round, sessMessages,
       pendingToolCalls, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* CP2: Post-stream / pre-tool-batch.
   If pausing/paused, hold pendingToolCalls WITHOUT appending to sessMessages. *)
ValidateToolsAndPauseAtCP2(ids) ==
  /\ ~sleeping
  /\ turnPhase = "validating_tools"
  /\ ids \in ((SUBSET ToolCalls) \ {{}})
  /\ pauseState \in {"pausing", "paused"}
  /\ turnPhase' = "cp2_paused"
  /\ pendingToolCalls' = ids
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, remainingTools, stallCheckActive, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

ValidateToolsAndExecute(ids) ==
  /\ ~sleeping
  /\ turnPhase = "validating_tools"
  /\ ids \in ((SUBSET ToolCalls) \ {{}})
  /\ pauseState = "active"
  /\ turnPhase' = "executing_tools"
  /\ sessMessages' = Append(sessMessages, AssistantToolCallsMsg(ids))
  /\ remainingTools' = ids
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       pendingToolCalls, stallCheckActive, participantState, hookPending, hookActive,
       hookDeferred, bufferedWakeup, sleeping, leaseOwner, leaseExpired,
       outsiderStole, lostLease
     >>

(* Resume from CP2 after /unpause: now append assistant_tool_calls and run batch *)
CP2Resume ==
  /\ ~sleeping
  /\ turnPhase = "cp2_paused"
  /\ ~cancelRequested
  /\ pauseState = "active"
  /\ turnPhase' = "executing_tools"
  /\ sessMessages' = Append(sessMessages, AssistantToolCallsMsg(pendingToolCalls))
  /\ remainingTools' = pendingToolCalls
  /\ pendingToolCalls' = {}
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       stallCheckActive, participantState, hookPending, hookActive, hookDeferred,
       bufferedWakeup, sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Cancel while paused at CP2: append only text (if any), NEVER unexecuted tool_calls *)
CP2Cancel ==
  /\ ~sleeping
  /\ turnPhase = "cp2_paused"
  /\ cancelRequested
  /\ turnPhase' = "canceled"
  /\ opActive' = FALSE
  /\ cancelRequested' = FALSE
  /\ pendingToolCalls' = {}
  /\ sessMessages' = Append(sessMessages, AssistantTextMsg)
  /\ UNCHANGED <<
       pauseState, unpauseIssued, round, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Execute one tool call in the current batch (or record canceled response) *)
ExecuteOneTool(t) ==
  /\ ~sleeping
  /\ turnPhase = "executing_tools"
  /\ t \in remainingTools
  /\ ~stallCheckActive
  /\ remainingTools' = remainingTools \ {t}
  /\ sessMessages' = Append(sessMessages, ToolResponseMsg(t))
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       pendingToolCalls, stallCheckActive, participantState, hookPending, hookActive,
       hookDeferred, bufferedWakeup, sleeping, leaseOwner, leaseExpired,
       outsiderStole, lostLease
     >>

(* toolStallChecker LLM micro-judge: suppressed once pausing or paused *)
StartStallCheck ==
  /\ ~sleeping
  /\ turnPhase = "executing_tools"
  /\ remainingTools /= {}
  /\ pauseState = "active"
  /\ ~stallCheckActive
  /\ stallCheckActive' = TRUE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

FinishStallCheck ==
  /\ ~sleeping
  /\ stallCheckActive
  /\ stallCheckActive' = FALSE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, participantState,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Finish tool batch and either cancel or loop back to CP1 *)
FinishToolBatch ==
  /\ ~sleeping
  /\ turnPhase = "executing_tools"
  /\ remainingTools = {}
  /\ ~stallCheckActive
  /\ IF cancelRequested THEN
       /\ turnPhase' = "canceled"
       /\ opActive' = FALSE
       /\ cancelRequested' = FALSE
     ELSE
       /\ turnPhase' = "cp1"
       /\ UNCHANGED <<opActive, cancelRequested>>
  /\ UNCHANGED <<
       pauseState, unpauseIssued, round, sessMessages, pendingToolCalls,
       remainingTools, stallCheckActive, participantState, hookPending, hookActive,
       hookDeferred, bufferedWakeup, sleeping, leaseOwner, leaseExpired,
       outsiderStole, lostLease
     >>

(* Return terminal turn phases to idle *)
ReturnToIdle ==
  /\ ~sleeping
  /\ turnPhase \in {"turn_end", "canceled", "failed"}
  /\ turnPhase' = "idle"
  /\ UNCHANGED <<
       opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* ========================================================================= *)
(* Context-Carried PauseScope / PauseParticipant Actions                     *)
(* ========================================================================= *)

(* A subagent or pause-aware tool joins the session PauseScope *)
ParticipantJoin(p) ==
  /\ ~sleeping
  /\ turnPhase = "executing_tools"
  /\ pauseState = "active"
  /\ participantState[p] = "inactive"
  /\ participantState' = [participantState EXCEPT ![p] = "active"]
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Participant observes PauseScope.RequestPause and reports SetDraining *)
ParticipantDrain(p) ==
  /\ ~sleeping
  /\ participantState[p] = "active"
  /\ pauseState \in {"pausing", "paused"}
  /\ participantState' = [participantState EXCEPT ![p] = "draining"]
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Participant reaches a safe checkpoint and reports SetPaused *)
ParticipantPause(p) ==
  /\ ~sleeping
  /\ participantState[p] \in {"active", "draining"}
  /\ pauseState \in {"pausing", "paused"}
  /\ participantState' = [participantState EXCEPT ![p] = "paused"]
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* Participant completes and calls defer Leave() *)
ParticipantLeave(p) ==
  /\ ~sleeping
  /\ participantState[p] \in {"active", "draining"}
  /\ participantState' = [participantState EXCEPT ![p] = "inactive"]
  /\ bufferedWakeup' = IF pauseState \in {"pausing", "paused"} THEN TRUE ELSE bufferedWakeup
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       hookPending, hookActive, hookDeferred,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* ========================================================================= *)
(* CP3: Hub turnHook (branch-out & auto-advance)                             *)
(* ========================================================================= *)

HookStart ==
  /\ ~sleeping
  /\ hookPending
  /\ ~hookActive
  /\ ~opActive
  /\ pauseState = "active"
  /\ hookPending' = FALSE
  /\ hookActive' = TRUE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

HookDeferWhilePaused ==
  /\ ~sleeping
  /\ hookPending
  /\ ~hookActive
  /\ pauseState \in {"pausing", "paused"}
  /\ hookPending' = FALSE
  /\ hookDeferred' = TRUE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookActive, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

HookFinish ==
  /\ ~sleeping
  /\ hookActive
  /\ hookActive' = FALSE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookDeferred, bufferedWakeup,
       sleeping, leaseOwner, leaseExpired, outsiderStole, lostLease
     >>

(* ========================================================================= *)
(* DB Session Lease & Laptop Sleep / Wake                                    *)
(* ========================================================================= *)

LaptopSleep ==
  /\ ~sleeping
  /\ pauseState = "paused"
  /\ sleeping' = TRUE
  /\ leaseExpired' = TRUE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       leaseOwner, outsiderStole, lostLease
     >>

OutsiderStealLease ==
  /\ sleeping
  /\ leaseExpired
  /\ leaseOwner = "self"
  /\ leaseOwner' = "outsider"
  /\ outsiderStole' = TRUE
  /\ leaseExpired' = FALSE
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       sleeping, lostLease
     >>

(* Same-token renewal succeeds after sleep if leaseOwner is still "self" *)
LaptopWake ==
  /\ sleeping
  /\ sleeping' = FALSE
  /\ IF leaseOwner = "self" THEN
       /\ leaseExpired' = FALSE
       /\ UNCHANGED lostLease
     ELSE
       /\ lostLease' = TRUE
       /\ UNCHANGED leaseExpired
  /\ UNCHANGED <<
       turnPhase, opActive, cancelRequested, pauseState, unpauseIssued, round,
       sessMessages, pendingToolCalls, remainingTools, stallCheckActive,
       participantState, hookPending, hookActive, hookDeferred, bufferedWakeup,
       leaseOwner, outsiderStole
     >>

(* ========================================================================= *)
(* Next / Fairness / Specification                                           *)
(* ========================================================================= *)

Next ==
  \/ RequestPause
  \/ IssueUnpause
  \/ CompleteUnpause
  \/ RequestCancel
  \/ SettlePaused
  \/ StartTurn
  \/ DrainBufferedWakeup
  \/ CP1Park
  \/ CP1Cancel
  \/ CP1Resume
  \/ CP1StartCompacting
  \/ CompactingFinish
  \/ CP1StartRouteResolve
  \/ RouteResolveFinish
  \/ StreamFinishText
  \/ StreamFinishWithTools
  \/ StreamCancel
  \/ StreamFail
  \/ \E ids \in ((SUBSET ToolCalls) \ {{}}) : ValidateToolsAndPauseAtCP2(ids)
  \/ \E ids \in ((SUBSET ToolCalls) \ {{}}) : ValidateToolsAndExecute(ids)
  \/ CP2Resume
  \/ CP2Cancel
  \/ \E t \in ToolCalls : ExecuteOneTool(t)
  \/ StartStallCheck
  \/ FinishStallCheck
  \/ FinishToolBatch
  \/ ReturnToIdle
  \/ \E p \in Participants : ParticipantJoin(p)
  \/ \E p \in Participants : ParticipantDrain(p)
  \/ \E p \in Participants : ParticipantPause(p)
  \/ \E p \in Participants : ParticipantLeave(p)
  \/ HookStart
  \/ HookDeferWhilePaused
  \/ HookFinish
  \/ LaptopSleep
  \/ OutsiderStealLease
  \/ LaptopWake

(* Fairness on progress actions required for liveness *)
Fairness ==
  /\ WF_vars(SettlePaused)
  /\ SF_vars(CompleteUnpause)
  /\ WF_vars(CP1Park)
  /\ WF_vars(CP1Cancel)
  /\ WF_vars(CompactingFinish)
  /\ WF_vars(RouteResolveFinish)
  /\ WF_vars(StreamFinishText)
  /\ WF_vars(StreamFinishWithTools)
  /\ WF_vars(StreamCancel)
  /\ WF_vars(\E ids \in ((SUBSET ToolCalls) \ {{}}) : ValidateToolsAndPauseAtCP2(ids))
  /\ WF_vars(\E t \in ToolCalls : ExecuteOneTool(t))
  /\ WF_vars(FinishStallCheck)
  /\ WF_vars(FinishToolBatch)
  /\ WF_vars(\E p \in Participants : ParticipantPause(p))
  /\ WF_vars(HookFinish)
  /\ WF_vars(LaptopWake)

Spec == Init /\ [][Next]_vars /\ Fairness

(* ========================================================================= *)
(* Temporal / Liveness Properties                                            *)
(* ========================================================================= *)

(* Out-of-band control ops are never blocked by operationGate (opActive).
   Checked over the actual action definitions using ENABLED. *)
ControlOpsNeverBlocked ==
  []( /\ (~sleeping /\ pauseState = "active") => ENABLED RequestPause
      /\ (~sleeping /\ pauseState \in {"pausing", "paused"} /\ ~unpauseIssued) => ENABLED IssueUnpause
      /\ (~sleeping /\ opActive /\ ~cancelRequested) => ENABLED RequestCancel )

PausingEventuallySettles ==
  (pauseState = "pausing") ~> (pauseState = "paused" \/ pauseState = "active")

UnpauseEventuallyResumes ==
  (pauseState = "paused" /\ unpauseIssued) ~> (pauseState = "active")

=============================================================================
