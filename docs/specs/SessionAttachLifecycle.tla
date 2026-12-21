-------------------------- MODULE SessionAttachLifecycle --------------------------

(*
  TLA+ specification of the golemmus hub session attach lifecycle and TUI
  receiving / sandbox-init state synchronization.

  Companion to:
    - docs/plans/2026-12-22.001-fix-attach-receiving-stuck-and-tla-spec-plan.md
      (in the parent repository)
    - docs/plans/2026-12-22.002-fix-session-attach-tla-conformance-gaps-plan.md
      (in the parent repository)
    - pkg/hub/journal.go (atomic attachSnapshot + bounded ring buffer)
    - pkg/hub/hub.go (handleSessionsCreate/Attach/Takeover/View, handleSubscribe)
    - pkg/hub/supervisor.go (Runtime.hasActiveWork, publicState)
    - pkg/ui/tui/session_browser_flow.go (applyAttachedSession, watchSessionCmd, handleWatchSessionResult)
    - pkg/ui/tui/session_update.go (hubSessionStateMsg, agentEventMsg)

  Key design invariants modeled:
  1. The hub's public session state ("running" vs "attached") aggregates
     multiple distinct activities (active main LLM turn, Light Sandbox startup,
     background bash jobs, background subagents). A client attaching to a
     session MUST NOT infer m.Receiving solely from publicState = "running".
     Instead, the hub atomically snapshots (journalSeq, activeTurnID != "",
     sandboxInitiating) under the journal mutex, and the TUI initializes
     clientReceiving from turnRunning and clientSandboxInit from
     sandboxStarting before subscribing to subsequent journal events with
     seq > attachSeq.
  2. When the bounded journal ring buffer (size JournalWindow) evicts frames
     between attach and events_subscribe (OldestBufferedSeq > clientSeq),
     events_subscribe returns the fresh atomic journal snapshot so the TUI
     reconciles clientReceiving, clientHasTurnID, and clientSandboxInit.
  3. On an unsequenced session_state notification, the TUI only clears
     clientReceiving defensively when it has no known active turn ID
     (~clientHasTurnID), matching session_update.go.
*)

EXTENDS Naturals

CONSTANTS MaxSeq, JournalWindow

VARIABLES
  \* Hub runtime & journal state
  turnRunning,
  sandboxStarting,
  bgWork,
  journalSeq,
  lastTurnEndSeq,
  lastSandboxChangeSeq,
  journalEvent,
  \* TUI client state
  clientAttached,
  clientSeq,
  clientReceiving,
  clientHasTurnID,
  clientSandboxInit,
  clientPublicState

vars == <<
  turnRunning,
  sandboxStarting,
  bgWork,
  journalSeq,
  lastTurnEndSeq,
  lastSandboxChangeSeq,
  journalEvent,
  clientAttached,
  clientSeq,
  clientReceiving,
  clientHasTurnID,
  clientSandboxInit,
  clientPublicState
>>

EventKinds == {"none", "turn_start", "turn_end", "sandbox_start", "sandbox_end"}
PublicStates == {"none", "attached", "running"}

PublicState ==
  IF turnRunning \/ sandboxStarting \/ bgWork
    THEN "running"
    ELSE "attached"

OldestBufferedSeq ==
  IF journalSeq = 0 THEN 0
  ELSE IF journalSeq <= JournalWindow THEN 1
  ELSE journalSeq - JournalWindow + 1

HasEvictionGap ==
  /\ journalSeq > 0
  /\ \/ (clientSeq > 0 /\ clientSeq < OldestBufferedSeq)
     \/ (clientSeq = 0 /\ OldestBufferedSeq > 1)

TypeOK ==
  /\ turnRunning \in BOOLEAN
  /\ sandboxStarting \in BOOLEAN
  /\ bgWork \in BOOLEAN
  /\ journalSeq \in 0..MaxSeq
  /\ lastTurnEndSeq \in 0..MaxSeq
  /\ lastSandboxChangeSeq \in 0..MaxSeq
  /\ journalEvent \in [1..MaxSeq -> EventKinds]
  /\ clientAttached \in BOOLEAN
  /\ clientSeq \in 0..MaxSeq
  /\ clientSeq <= journalSeq
  /\ clientReceiving \in BOOLEAN
  /\ clientHasTurnID \in BOOLEAN
  /\ clientSandboxInit \in BOOLEAN
  /\ clientPublicState \in PublicStates

(* Safety Invariants *)

(* Once the client has caught up with the journal and no main LLM turn is
   running, the TUI must never remain stuck in Receiving ("Waiting for model"),
   even if sandboxStarting or bgWork keeps PublicState = "running". *)
NoPhantomWaitingForModel ==
  (clientAttached /\ clientSeq = journalSeq /\ ~turnRunning) => ~clientReceiving

(* Whenever the attached TUI displays Receiving, either a main turn is
   currently running on the hub OR its terminal TurnEnd event is still ahead
   of clientSeq in the journal. *)
ReceivingHasLiveOrPendingEnd ==
  (clientAttached /\ clientReceiving) => (turnRunning \/ lastTurnEndSeq > clientSeq)

(* Once caught up with the journal, the TUI's sandboxInitiating flag matches
   the hub's sandboxStarting state exactly (no missed Running or Succeeded). *)
SandboxInitConverges ==
  (clientAttached /\ clientSeq = journalSeq) => (clientSandboxInit = sandboxStarting)

Invariant ==
  /\ TypeOK
  /\ NoPhantomWaitingForModel
  /\ ReceivingHasLiveOrPendingEnd
  /\ SandboxInitConverges

Init ==
  /\ turnRunning = FALSE
  /\ sandboxStarting = FALSE
  /\ bgWork = FALSE
  /\ journalSeq = 0
  /\ lastTurnEndSeq = 0
  /\ lastSandboxChangeSeq = 0
  /\ journalEvent = [s \in 1..MaxSeq |-> "none"]
  /\ clientAttached = FALSE
  /\ clientSeq = 0
  /\ clientReceiving = FALSE
  /\ clientHasTurnID = FALSE
  /\ clientSandboxInit = FALSE
  /\ clientPublicState = "none"

(* Hub Runtime Actions *)

StartTurn ==
  /\ ~turnRunning
  /\ journalSeq < MaxSeq
  /\ LET nextSeq == journalSeq + 1 IN
     /\ turnRunning' = TRUE
     /\ journalSeq' = nextSeq
     /\ journalEvent' = [journalEvent EXCEPT ![nextSeq] = "turn_start"]
     /\ UNCHANGED <<
          sandboxStarting, bgWork, lastTurnEndSeq, lastSandboxChangeSeq,
          clientAttached, clientSeq, clientReceiving, clientHasTurnID,
          clientSandboxInit, clientPublicState
        >>

EndTurn ==
  /\ turnRunning
  /\ journalSeq < MaxSeq
  /\ LET nextSeq == journalSeq + 1 IN
     /\ turnRunning' = FALSE
     /\ journalSeq' = nextSeq
     /\ lastTurnEndSeq' = nextSeq
     /\ journalEvent' = [journalEvent EXCEPT ![nextSeq] = "turn_end"]
     /\ UNCHANGED <<
          sandboxStarting, bgWork, lastSandboxChangeSeq,
          clientAttached, clientSeq, clientReceiving, clientHasTurnID,
          clientSandboxInit, clientPublicState
        >>

StartSandbox ==
  /\ ~sandboxStarting
  /\ journalSeq < MaxSeq
  /\ LET nextSeq == journalSeq + 1 IN
     /\ sandboxStarting' = TRUE
     /\ journalSeq' = nextSeq
     /\ lastSandboxChangeSeq' = nextSeq
     /\ journalEvent' = [journalEvent EXCEPT ![nextSeq] = "sandbox_start"]
     /\ UNCHANGED <<
          turnRunning, bgWork, lastTurnEndSeq,
          clientAttached, clientSeq, clientReceiving, clientHasTurnID,
          clientSandboxInit, clientPublicState
        >>

FinishSandbox ==
  /\ sandboxStarting
  /\ journalSeq < MaxSeq
  /\ LET nextSeq == journalSeq + 1 IN
     /\ sandboxStarting' = FALSE
     /\ journalSeq' = nextSeq
     /\ lastSandboxChangeSeq' = nextSeq
     /\ journalEvent' = [journalEvent EXCEPT ![nextSeq] = "sandbox_end"]
     /\ UNCHANGED <<
          turnRunning, bgWork, lastTurnEndSeq,
          clientAttached, clientSeq, clientReceiving, clientHasTurnID,
          clientSandboxInit, clientPublicState
        >>

StartBgWork ==
  /\ ~bgWork
  /\ bgWork' = TRUE
  /\ UNCHANGED <<
       turnRunning, sandboxStarting, journalSeq, lastTurnEndSeq,
       lastSandboxChangeSeq, journalEvent, clientAttached, clientSeq,
       clientReceiving, clientHasTurnID, clientSandboxInit, clientPublicState
     >>

FinishBgWork ==
  /\ bgWork
  /\ bgWork' = FALSE
  /\ UNCHANGED <<
       turnRunning, sandboxStarting, journalSeq, lastTurnEndSeq,
       lastSandboxChangeSeq, journalEvent, clientAttached, clientSeq,
       clientReceiving, clientHasTurnID, clientSandboxInit, clientPublicState
     >>

(* TUI Client Actions *)

(* Atomic attach: snapshots journalSeq, turnRunning, and sandboxStarting
   under journal.mu (journal.attachSnapshot), plus current PublicState.
   events_subscribe / WatchSession runs strictly after applyAttachedSession
   hydrates the TUI model. *)
ClientAttach ==
  /\ ~clientAttached
  /\ clientAttached' = TRUE
  /\ clientSeq' = journalSeq
  /\ clientReceiving' = turnRunning
  /\ clientHasTurnID' = turnRunning
  /\ clientSandboxInit' = sandboxStarting
  /\ clientPublicState' = PublicState
  /\ UNCHANGED <<
       turnRunning, sandboxStarting, bgWork, journalSeq,
       lastTurnEndSeq, lastSandboxChangeSeq, journalEvent
     >>

(* Replays the next sequenced journal frame (seq = clientSeq + 1) to the
   attached TUI client when it is still present in the bounded ring buffer. *)
ClientReplayEvent ==
  /\ clientAttached
  /\ clientSeq < journalSeq
  /\ clientSeq + 1 >= OldestBufferedSeq
  /\ LET nextSeq == clientSeq + 1
         ev == journalEvent[nextSeq]
     IN
     /\ clientSeq' = nextSeq
     /\ clientReceiving' =
          IF ev = "turn_start" THEN TRUE
          ELSE IF ev = "turn_end" THEN FALSE
          ELSE clientReceiving
     /\ clientHasTurnID' =
          IF ev = "turn_start" THEN TRUE
          ELSE IF ev = "turn_end" THEN FALSE
          ELSE clientHasTurnID
     /\ clientSandboxInit' =
          IF ev = "sandbox_start" THEN TRUE
          ELSE IF ev = "sandbox_end" THEN FALSE
          ELSE clientSandboxInit
     /\ UNCHANGED <<
          turnRunning, sandboxStarting, bgWork, journalSeq,
          lastTurnEndSeq, lastSandboxChangeSeq, journalEvent,
          clientAttached, clientPublicState
        >>

(* Reconciles TUI state from EventsSubscribeResult when bounded journal
   ring-buffer eviction occurred between attach and events_subscribe
   (OldestBufferedSeq > clientSeq). Mirrors handleSubscribe +
   handleWatchSessionResult. *)
ClientSubscribeGapReconcile ==
  /\ clientAttached
  /\ HasEvictionGap
  /\ clientSeq' = journalSeq
  /\ clientReceiving' = turnRunning
  /\ clientHasTurnID' = turnRunning
  /\ clientSandboxInit' = sandboxStarting
  /\ UNCHANGED <<
       turnRunning, sandboxStarting, bgWork, journalSeq,
       lastTurnEndSeq, lastSandboxChangeSeq, journalEvent,
       clientAttached, clientPublicState
     >>

(* Delivers a hub session_state notification. Mirrors session_update.go:
   updates clientPublicState and defensively clears clientReceiving only when
   the session is no longer running and the TUI has no known active turn ID. *)
ClientReceiveSessionState ==
  /\ clientAttached
  /\ clientPublicState' = PublicState
  /\ clientReceiving' =
       IF PublicState = "attached" /\ ~clientHasTurnID
         THEN FALSE
         ELSE clientReceiving
  /\ UNCHANGED <<
       turnRunning, sandboxStarting, bgWork, journalSeq,
       lastTurnEndSeq, lastSandboxChangeSeq, journalEvent,
       clientAttached, clientSeq, clientHasTurnID, clientSandboxInit
     >>

ClientDetach ==
  /\ clientAttached
  /\ clientAttached' = FALSE
  /\ clientSeq' = 0
  /\ clientReceiving' = FALSE
  /\ clientHasTurnID' = FALSE
  /\ clientSandboxInit' = FALSE
  /\ clientPublicState' = "none"
  /\ UNCHANGED <<
       turnRunning, sandboxStarting, bgWork, journalSeq,
       lastTurnEndSeq, lastSandboxChangeSeq, journalEvent
     >>

Next ==
  \/ StartTurn
  \/ EndTurn
  \/ StartSandbox
  \/ FinishSandbox
  \/ StartBgWork
  \/ FinishBgWork
  \/ ClientAttach
  \/ ClientReplayEvent
  \/ ClientSubscribeGapReconcile
  \/ ClientReceiveSessionState
  \/ ClientDetach

Spec == Init /\ [][Next]_vars

THEOREM Spec => []Invariant

=============================================================================
