----------------------- MODULE MultiClientSessionControl -----------------------

(*
  TLA+ specification of golemmus multi-client shared session control
  (Co-Driver architecture).

  Companion to:
    - docs/plans/2026-12-23.005-multi-client-shared-session-control-plan.md
      (in the parent repository)
    - pkg/hub/supervisor.go (Runtime.controllers, isRestoring, attachSession,
      takeoverSession, viewSession, detachConnection, connClosed,
      reconcileRuntime, expireCooldown, finishRestore)
    - pkg/hub/hub.go (Runtime.sendMu, handleSend, Runtime.record,
      commandOwners, takeCommandOwner, owner.attachesTo(rt), handleSubscribe)
    - pkg/ui/tui/session_update.go (submitPrompt, EventKindUserPrompt,
      agentSendResultMsg{queued: true})

  Key safety and liveness properties modeled for 2 clients (c1, c2):
  1. SingleColdRestore: At most one client holds the cold-restore handoff at
     any time; no second controller is admitted while restoring = TRUE.
  2. CooldownSafety: Cooldown timer is never armed while any controller or
     viewer is attached or active work is running, and an evicted runtime has
     no attached clients or active work.
  3. NoDualActiveTurn: Concurrent Send from c1 and c2 while idle is serialized
     by sendMu so at most one main turn is active; the concurrent loser's
     prompt is diverted to queuedPrompts and never lost or duplicated.
  4. PromptAndReceivingConvergence: Once an attached client catches up to
     journalSeq and has no pending optimistic Send response, its rendered
     user-prompt sequence equals the hub's canonical committedPrompts and
     clientReceiving[c] = turnRunning.
  5. SelectionCallerIsolation: An interactive EventKindSelection triggered by
     caller c is delivered only to c (and only while c is still attached to
     the runtime), never to another client, while resulting modelState changes
     broadcast through the journal converge on all caught-up clients.
  6. Liveness: Every in-flight Send eventually resolves, and every attached
     client eventually catches up to journalSeq (under weak fairness of hub
     send handling, response delivery, and journal replay/gap reconcile).
*)

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS Clients, MaxSeq, JournalWindow, MaxPrompts, Models

VARIABLES
  \* Hub runtime lifecycle & residency
  runtimeLive,
  restoring,
  restoreOwner,
  controllers,
  viewers,
  cooldownArmed,
  bgWork,
  \* Hub turn, canonical prompts, instruction queue, journal, and model state
  turnRunning,
  activeTurn,
  committedPrompts,
  queuedPrompts,
  processedPrompts,
  nextPromptId,
  journalSeq,
  journalEvent,
  hubModel,
  \* Hub caller-scoped selection ownership & delivery tracking
  cmdOwner,
  selDeliveredTo,
  \* Per-client TUI state
  clientSeq,
  clientReceiving,
  clientActiveTurn,
  clientPrompts,
  clientModel,
  sendPhase,
  sendPromptId

vars == <<
  runtimeLive,
  restoring,
  restoreOwner,
  controllers,
  viewers,
  cooldownArmed,
  bgWork,
  turnRunning,
  activeTurn,
  committedPrompts,
  queuedPrompts,
  processedPrompts,
  nextPromptId,
  journalSeq,
  journalEvent,
  hubModel,
  cmdOwner,
  selDeliveredTo,
  clientSeq,
  clientReceiving,
  clientActiveTurn,
  clientPrompts,
  clientModel,
  sendPhase,
  sendPromptId
>>

PromptIds == 1..MaxPrompts
SendPhases == {"idle", "in_flight", "resp_accepted", "resp_queued"}
EventKinds == {"none", "user_prompt", "turn_end", "model_state"}
EmptyEvent == [kind |-> "none", val |-> 0]
JournalEvents ==
  {EmptyEvent}
  \cup [kind : {"user_prompt"}, val : PromptIds]
  \cup [kind : {"turn_end"}, val : {0}]
  \cup [kind : {"model_state"}, val : Models]

AttachedClients == controllers \cup viewers

OldestBufferedSeq ==
  IF journalSeq = 0 THEN 0
  ELSE IF journalSeq <= JournalWindow THEN 1
  ELSE journalSeq - JournalWindow + 1

HasEvictionGap(c) ==
  /\ journalSeq > 0
  /\ \/ (clientSeq[c] > 0 /\ clientSeq[c] < OldestBufferedSeq)
     \/ (clientSeq[c] = 0 /\ OldestBufferedSeq > 1)

SeqRange(s) ==
  {s[i] : i \in 1..Len(s)}

RemoveFromSeq(s, x) ==
  SelectSeq(s, LAMBDA y : y /= x)

InFlightSendCount ==
  Cardinality({c \in Clients : sendPhase[c] = "in_flight"})

CanArmCooldown(ctrl, vw, tr, bg) ==
  ctrl = {} /\ vw = {} /\ ~tr /\ ~bg

TypeOK ==
  /\ runtimeLive \in BOOLEAN
  /\ restoring \in BOOLEAN
  /\ restoreOwner \in Clients \cup {"none"}
  /\ controllers \subseteq Clients
  /\ viewers \subseteq Clients
  /\ controllers \cap viewers = {}
  /\ cooldownArmed \in BOOLEAN
  /\ bgWork \in BOOLEAN
  /\ turnRunning \in BOOLEAN
  /\ activeTurn \in 0..MaxPrompts
  /\ committedPrompts \in Seq(PromptIds)
  /\ Len(committedPrompts) <= MaxPrompts
  /\ queuedPrompts \in Seq(PromptIds)
  /\ Len(queuedPrompts) <= MaxPrompts
  /\ processedPrompts \subseteq PromptIds
  /\ nextPromptId \in 1..(MaxPrompts + 1)
  /\ journalSeq \in 0..MaxSeq
  /\ journalEvent \in [1..MaxSeq -> JournalEvents]
  /\ hubModel \in Models
  /\ cmdOwner \in [Clients -> BOOLEAN]
  /\ selDeliveredTo \in [Clients -> SUBSET Clients]
  /\ clientSeq \in [Clients -> 0..MaxSeq]
  /\ \A c \in AttachedClients : clientSeq[c] <= journalSeq
  /\ clientReceiving \in [Clients -> BOOLEAN]
  /\ clientActiveTurn \in [Clients -> 0..MaxPrompts]
  /\ clientPrompts \in [Clients -> Seq(PromptIds)]
  /\ \A c \in Clients : Len(clientPrompts[c]) <= MaxPrompts
  /\ clientModel \in [Clients -> Models]
  /\ sendPhase \in [Clients -> SendPhases]
  /\ sendPromptId \in [Clients -> 0..MaxPrompts]

(* Safety Invariants *)

(* 1. Cold-restore serialization: at most one controller is admitted while
   restoring = TRUE, and restoreOwner is either "none" or that unique
   controller. *)
SingleColdRestore ==
  /\ restoring => runtimeLive
  /\ restoring => Cardinality(controllers) <= 1
  /\ restoring =>
       (restoreOwner = "none" /\ controllers = {})
       \/ (restoreOwner \in controllers /\ controllers = {restoreOwner})
  /\ ~restoring => restoreOwner = "none"

(* 2. Cooldown safety: cooldown is never armed while any controller or viewer
   is attached or active work is running, and an evicted runtime has no
   attached clients, active work, or armed cooldown. *)
CooldownSafety ==
  /\ cooldownArmed => (runtimeLive /\ controllers = {} /\ viewers = {} /\ ~turnRunning /\ ~bgWork)
  /\ ~runtimeLive => (controllers = {} /\ viewers = {} /\ ~turnRunning /\ ~bgWork /\ ~cooldownArmed)

(* 3. Serialized concurrent send & busy-race queue diversion: at most one main
   turn is active, and every prompt processed by HubHandleSend lands in either
   committedPrompts or queuedPrompts (disjoint, never lost). *)
NoDualActiveTurn ==
  /\ (turnRunning <=> activeTurn /= 0)
  /\ turnRunning => (Len(committedPrompts) > 0 /\ committedPrompts[Len(committedPrompts)] = activeTurn)
  /\ SeqRange(committedPrompts) \cap SeqRange(queuedPrompts) = {}
  /\ processedPrompts = SeqRange(committedPrompts) \cup SeqRange(queuedPrompts)
  /\ Len(committedPrompts) + Len(queuedPrompts) = Cardinality(processedPrompts)

(* 4. Prompt & Receiving convergence: once an attached client has caught up to
   journalSeq and has no pending optimistic Send RPC response, its rendered
   user-prompt sequence equals committedPrompts and its Receiving flag equals
   turnRunning. *)
PromptAndReceivingConvergence ==
  \A c \in AttachedClients :
    (clientSeq[c] = journalSeq /\ sendPhase[c] = "idle") =>
      /\ clientPrompts[c] = committedPrompts
      /\ clientReceiving[c] = turnRunning

(* 5. Caller-scoped selection isolation + shared modelState convergence:
   EventKindSelection triggered by caller is delivered only to caller (and
   only while attached), never to another client, while hubModel changes
   broadcast via the journal converge on all caught-up clients. *)
SelectionCallerIsolation ==
  /\ \A caller \in Clients :
       \A recipient \in selDeliveredTo[caller] :
         recipient = caller /\ recipient \in AttachedClients
  /\ \A c \in AttachedClients :
       (clientSeq[c] = journalSeq) => (clientModel[c] = hubModel)

Invariant ==
  /\ TypeOK
  /\ SingleColdRestore
  /\ CooldownSafety
  /\ NoDualActiveTurn
  /\ PromptAndReceivingConvergence
  /\ SelectionCallerIsolation

Init ==
  /\ runtimeLive = FALSE
  /\ restoring = FALSE
  /\ restoreOwner = "none"
  /\ controllers = {}
  /\ viewers = {}
  /\ cooldownArmed = FALSE
  /\ bgWork = FALSE
  /\ turnRunning = FALSE
  /\ activeTurn = 0
  /\ committedPrompts = <<>>
  /\ queuedPrompts = <<>>
  /\ processedPrompts = {}
  /\ nextPromptId = 1
  /\ journalSeq = 0
  /\ journalEvent = [s \in 1..MaxSeq |-> EmptyEvent]
  /\ hubModel = "m1"
  /\ cmdOwner = [c \in Clients |-> FALSE]
  /\ selDeliveredTo = [c \in Clients |-> {}]
  /\ clientSeq = [c \in Clients |-> 0]
  /\ clientReceiving = [c \in Clients |-> FALSE]
  /\ clientActiveTurn = [c \in Clients |-> 0]
  /\ clientPrompts = [c \in Clients |-> <<>>]
  /\ clientModel = [c \in Clients |-> "m1"]
  /\ sendPhase = [c \in Clients |-> "idle"]
  /\ sendPromptId = [c \in Clients |-> 0]

(* Hub Lifecycle & Multi-Client Attach Actions *)

(* Cold attach to an evicted session: creates the runtime in restoring
   substate with c as the sole controller (supervisor.attachSession). *)
ColdAttach(c) ==
  /\ ~runtimeLive
  /\ c \notin AttachedClients
  /\ runtimeLive' = TRUE
  /\ restoring' = TRUE
  /\ restoreOwner' = c
  /\ controllers' = {c}
  /\ viewers' = {}
  /\ cooldownArmed' = FALSE
  /\ clientSeq' = [clientSeq EXCEPT ![c] = journalSeq]
  /\ clientReceiving' = [clientReceiving EXCEPT ![c] = turnRunning]
  /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = activeTurn]
  /\ clientPrompts' = [clientPrompts EXCEPT ![c] = committedPrompts]
  /\ clientModel' = [clientModel EXCEPT ![c] = hubModel]
  /\ UNCHANGED <<
       bgWork, turnRunning, activeTurn, committedPrompts, queuedPrompts,
       processedPrompts, nextPromptId, journalSeq, journalEvent, hubModel,
       cmdOwner, selDeliveredTo, sendPhase, sendPromptId
     >>

(* Cold-attach restore commit completes and clears restoring
   (handleRestoreCommit -> supervisor.finishRestore). *)
CommitRestore(c) ==
  /\ runtimeLive
  /\ restoring
  /\ c \in controllers
  /\ restoreOwner = c
  /\ restoring' = FALSE
  /\ restoreOwner' = "none"
  /\ UNCHANGED <<
       runtimeLive, controllers, viewers, cooldownArmed, bgWork,
       turnRunning, activeTurn, committedPrompts, queuedPrompts,
       processedPrompts, nextPromptId, journalSeq, journalEvent, hubModel,
       cmdOwner, selDeliveredTo, clientSeq, clientReceiving, clientActiveTurn,
       clientPrompts, clientModel, sendPhase, sendPromptId
     >>

(* Attach as Co-Driver controller on a live runtime (supervisor.attachSession).
   Blocked with retryable session_busy while another controller holds an active
   cold-restore handoff. *)
LiveAttachController(c) ==
  /\ runtimeLive
  /\ c \notin controllers
  /\ ~(restoring /\ controllers /= {})
  /\ controllers' = controllers \cup {c}
  /\ viewers' = viewers \ {c}
  /\ restoreOwner' = IF restoring THEN c ELSE restoreOwner
  /\ cooldownArmed' = FALSE
  /\ clientSeq' = [clientSeq EXCEPT ![c] = journalSeq]
  /\ clientReceiving' = [clientReceiving EXCEPT ![c] = turnRunning]
  /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = activeTurn]
  /\ clientPrompts' = [clientPrompts EXCEPT ![c] = committedPrompts]
  /\ clientModel' = [clientModel EXCEPT ![c] = hubModel]
  /\ sendPhase' = [sendPhase EXCEPT ![c] = "idle"]
  /\ sendPromptId' = [sendPromptId EXCEPT ![c] = 0]
  /\ UNCHANGED <<
       runtimeLive, restoring, bgWork, turnRunning, activeTurn,
       committedPrompts, queuedPrompts, processedPrompts, nextPromptId,
       journalSeq, journalEvent, hubModel, cmdOwner, selDeliveredTo
     >>

(* Exclusive takeover: claims sole controller role for c and demotes any other
   controllers to viewer without interrupting an in-flight turn
   (supervisor.takeoverSession). *)
TakeoverController(c) ==
  /\ runtimeLive
  /\ c \notin controllers
  /\ controllers' = {c}
  /\ viewers' = (viewers \cup controllers) \ {c}
  /\ restoreOwner' = IF restoring THEN c ELSE restoreOwner
  /\ cooldownArmed' = FALSE
  /\ clientSeq' = [clientSeq EXCEPT ![c] = journalSeq]
  /\ clientReceiving' = [clientReceiving EXCEPT ![c] = turnRunning]
  /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = activeTurn]
  /\ clientPrompts' = [clientPrompts EXCEPT ![c] = committedPrompts]
  /\ clientModel' = [clientModel EXCEPT ![c] = hubModel]
  /\ sendPhase' = [sendPhase EXCEPT ![c] = "idle"]
  /\ sendPromptId' = [sendPromptId EXCEPT ![c] = 0]
  /\ UNCHANGED <<
       runtimeLive, restoring, bgWork, turnRunning, activeTurn,
       committedPrompts, queuedPrompts, processedPrompts, nextPromptId,
       journalSeq, journalEvent, hubModel, cmdOwner, selDeliveredTo
     >>

(* Read-only spectator attach (supervisor.viewSession): allowed even while
   restoring, cancels pending cooldown. *)
AttachViewer(c) ==
  /\ runtimeLive
  /\ c \notin AttachedClients
  /\ viewers' = viewers \cup {c}
  /\ cooldownArmed' = FALSE
  /\ clientSeq' = [clientSeq EXCEPT ![c] = journalSeq]
  /\ clientReceiving' = [clientReceiving EXCEPT ![c] = turnRunning]
  /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = activeTurn]
  /\ clientPrompts' = [clientPrompts EXCEPT ![c] = committedPrompts]
  /\ clientModel' = [clientModel EXCEPT ![c] = hubModel]
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, bgWork,
       turnRunning, activeTurn, committedPrompts, queuedPrompts,
       processedPrompts, nextPromptId, journalSeq, journalEvent, hubModel,
       cmdOwner, selDeliveredTo, sendPhase, sendPromptId
     >>

(* Client detaches or disconnects (handleSessionsDetach / connClosed):
   clears commandOwners for c, reconciles cooldown only if zero clients remain
   and no active work is running. *)
ClientDetach(c) ==
  /\ runtimeLive
  /\ c \in AttachedClients
  /\ LET newCtrl == controllers \ {c}
         newVw == viewers \ {c}
     IN
     /\ controllers' = newCtrl
     /\ viewers' = newVw
     /\ restoreOwner' = IF restoreOwner = c THEN "none" ELSE restoreOwner
     /\ cooldownArmed' =
          IF CanArmCooldown(newCtrl, newVw, turnRunning, bgWork)
            THEN TRUE
            ELSE cooldownArmed
     /\ cmdOwner' = [cmdOwner EXCEPT ![c] = FALSE]
     /\ selDeliveredTo' = [caller \in Clients |-> selDeliveredTo[caller] \ {c}]
     /\ clientSeq' = [clientSeq EXCEPT ![c] = 0]
     /\ clientReceiving' = [clientReceiving EXCEPT ![c] = FALSE]
     /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = 0]
     /\ clientPrompts' = [clientPrompts EXCEPT ![c] = <<>>]
     /\ clientModel' = [clientModel EXCEPT ![c] = "m1"]
     /\ sendPhase' = [sendPhase EXCEPT ![c] = "idle"]
     /\ sendPromptId' = [sendPromptId EXCEPT ![c] = 0]
     /\ UNCHANGED <<
          runtimeLive, restoring, bgWork, turnRunning, activeTurn,
          committedPrompts, queuedPrompts, processedPrompts, nextPromptId,
          journalSeq, journalEvent, hubModel
        >>

(* Warm cooldown expiry evicts an idle, unattached runtime
   (supervisor.expireCooldown). *)
ExpireCooldown ==
  /\ runtimeLive
  /\ cooldownArmed
  /\ controllers = {}
  /\ viewers = {}
  /\ ~turnRunning
  /\ ~bgWork
  /\ runtimeLive' = FALSE
  /\ restoring' = FALSE
  /\ restoreOwner' = "none"
  /\ cooldownArmed' = FALSE
  /\ cmdOwner' = [c \in Clients |-> FALSE]
  /\ selDeliveredTo' = [c \in Clients |-> {}]
  /\ UNCHANGED <<
       controllers, viewers, bgWork, turnRunning, activeTurn,
       committedPrompts, queuedPrompts, processedPrompts, nextPromptId,
       journalSeq, journalEvent, hubModel, clientSeq, clientReceiving,
       clientActiveTurn, clientPrompts, clientModel, sendPhase, sendPromptId
     >>

StartBgWork ==
  /\ runtimeLive
  /\ ~bgWork
  /\ bgWork' = TRUE
  /\ cooldownArmed' = FALSE
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, viewers,
       turnRunning, activeTurn, committedPrompts, queuedPrompts,
       processedPrompts, nextPromptId, journalSeq, journalEvent, hubModel,
       cmdOwner, selDeliveredTo, clientSeq, clientReceiving, clientActiveTurn,
       clientPrompts, clientModel, sendPhase, sendPromptId
     >>

FinishBgWork ==
  /\ runtimeLive
  /\ bgWork
  /\ bgWork' = FALSE
  /\ cooldownArmed' =
       IF CanArmCooldown(controllers, viewers, turnRunning, FALSE)
         THEN TRUE
         ELSE cooldownArmed
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, viewers,
       turnRunning, activeTurn, committedPrompts, queuedPrompts,
       processedPrompts, nextPromptId, journalSeq, journalEvent, hubModel,
       cmdOwner, selDeliveredTo, clientSeq, clientReceiving, clientActiveTurn,
       clientPrompts, clientModel, sendPhase, sendPromptId
     >>

(* Concurrent Send, Serialized Hub HandleSend & Turn Completion *)

(* Controller c optimistically appends a user prompt locally and sends the
   Send RPC while it believes the session is idle (session_update.go
   submitPrompt). Both c1 and c2 may invoke this concurrently. *)
ClientStartSend(c) ==
  /\ runtimeLive
  /\ ~restoring
  /\ c \in controllers
  /\ ~clientReceiving[c]
  /\ sendPhase[c] = "idle"
  /\ nextPromptId <= MaxPrompts
  /\ journalSeq + InFlightSendCount < MaxSeq
  /\ LET pid == nextPromptId IN
     /\ nextPromptId' = nextPromptId + 1
     /\ sendPhase' = [sendPhase EXCEPT ![c] = "in_flight"]
     /\ sendPromptId' = [sendPromptId EXCEPT ![c] = pid]
     /\ clientPrompts' = [clientPrompts EXCEPT ![c] = Append(@, pid)]
     /\ clientReceiving' = [clientReceiving EXCEPT ![c] = TRUE]
     /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = pid]
     /\ UNCHANGED <<
          runtimeLive, restoring, restoreOwner, controllers, viewers,
          cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
          queuedPrompts, processedPrompts, journalSeq, journalEvent, hubModel,
          cmdOwner, selDeliveredTo, clientSeq, clientModel
        >>

(* Hub processes one in-flight Send under rt.sendMu (hub.go handleSend):
   if idle, reserves activeTurn, appends to Projector, and emits a sequenced
   EventKindUserPrompt into Journal; if busy, diverts to queuedPrompts and
   returns {queued: true}. *)
HubHandleSend(c) ==
  /\ runtimeLive
  /\ c \in AttachedClients
  /\ sendPhase[c] = "in_flight"
  /\ LET pid == sendPromptId[c] IN
     IF ~turnRunning THEN
       /\ journalSeq < MaxSeq
       /\ LET nextSeq == journalSeq + 1 IN
          /\ turnRunning' = TRUE
          /\ activeTurn' = pid
          /\ committedPrompts' = Append(committedPrompts, pid)
          /\ processedPrompts' = processedPrompts \cup {pid}
          /\ journalSeq' = nextSeq
          /\ journalEvent' =
               [journalEvent EXCEPT ![nextSeq] = [kind |-> "user_prompt", val |-> pid]]
          /\ sendPhase' = [sendPhase EXCEPT ![c] = "resp_accepted"]
          /\ cooldownArmed' = FALSE
          /\ UNCHANGED <<
               runtimeLive, restoring, restoreOwner, controllers, viewers,
               bgWork, queuedPrompts, nextPromptId, hubModel, cmdOwner,
               selDeliveredTo, clientSeq, clientReceiving, clientActiveTurn,
               clientPrompts, clientModel, sendPromptId
             >>
     ELSE
       /\ queuedPrompts' = Append(queuedPrompts, pid)
       /\ processedPrompts' = processedPrompts \cup {pid}
       /\ sendPhase' = [sendPhase EXCEPT ![c] = "resp_queued"]
       /\ UNCHANGED <<
            runtimeLive, restoring, restoreOwner, controllers, viewers,
            cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
            nextPromptId, journalSeq, journalEvent, hubModel, cmdOwner,
            selDeliveredTo, clientSeq, clientReceiving, clientActiveTurn,
            clientPrompts, clientModel, sendPromptId
          >>

(* Winning client receives SendResult{accepted: true, queued: false}. *)
ClientReceiveSendAccepted(c) ==
  /\ c \in AttachedClients
  /\ sendPhase[c] = "resp_accepted"
  /\ sendPhase' = [sendPhase EXCEPT ![c] = "idle"]
  /\ sendPromptId' = [sendPromptId EXCEPT ![c] = 0]
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, viewers,
       cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
       queuedPrompts, processedPrompts, nextPromptId, journalSeq,
       journalEvent, hubModel, cmdOwner, selDeliveredTo, clientSeq,
       clientReceiving, clientActiveTurn, clientPrompts, clientModel
     >>

(* Losing client receives SendResult{accepted: true, queued: true} and rolls
   back its optimistic user prompt without clobbering a remote turn adopted
   from EventKindUserPrompt (session_update.go agentSendResultMsg). *)
ClientReceiveSendQueued(c) ==
  /\ c \in AttachedClients
  /\ sendPhase[c] = "resp_queued"
  /\ LET pid == sendPromptId[c] IN
     /\ clientPrompts' = [clientPrompts EXCEPT ![c] = RemoveFromSeq(@, pid)]
     /\ clientActiveTurn' =
          [clientActiveTurn EXCEPT ![c] = IF @ = pid THEN 0 ELSE @]
     /\ clientReceiving' =
          [clientReceiving EXCEPT ![c] = IF clientActiveTurn[c] = pid THEN FALSE ELSE @]
     /\ sendPhase' = [sendPhase EXCEPT ![c] = "idle"]
     /\ sendPromptId' = [sendPromptId EXCEPT ![c] = 0]
     /\ UNCHANGED <<
          runtimeLive, restoring, restoreOwner, controllers, viewers,
          cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
          queuedPrompts, processedPrompts, nextPromptId, journalSeq,
          journalEvent, hubModel, cmdOwner, selDeliveredTo, clientSeq,
          clientModel
        >>

(* Active main turn completes on the hub, appending turn_end to the journal
   and reconciling cooldown (hub.go Runtime.record + reconcileRuntime). *)
EndTurn ==
  /\ runtimeLive
  /\ turnRunning
  /\ journalSeq + InFlightSendCount < MaxSeq
  /\ LET nextSeq == journalSeq + 1 IN
     /\ turnRunning' = FALSE
     /\ activeTurn' = 0
     /\ journalSeq' = nextSeq
     /\ journalEvent' =
          [journalEvent EXCEPT ![nextSeq] = [kind |-> "turn_end", val |-> 0]]
     /\ cooldownArmed' =
          IF CanArmCooldown(controllers, viewers, FALSE, bgWork)
            THEN TRUE
            ELSE cooldownArmed
     /\ UNCHANGED <<
          runtimeLive, restoring, restoreOwner, controllers, viewers, bgWork,
          committedPrompts, queuedPrompts, processedPrompts, nextPromptId,
          hubModel, cmdOwner, selDeliveredTo, clientSeq, clientReceiving,
          clientActiveTurn, clientPrompts, clientModel, sendPhase, sendPromptId
        >>

(* Caller-Scoped EventKindSelection & Shared ModelState Broadcast *)

(* Controller c invokes /models, registering commandOwners[cmdID] = c
   (hub.go handleSend RequestKindCommand). *)
ClientRequestSelection(c) ==
  /\ runtimeLive
  /\ ~restoring
  /\ c \in controllers
  /\ hubModel = "m1"
  /\ ~cmdOwner[c]
  /\ cmdOwner' = [cmdOwner EXCEPT ![c] = TRUE]
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, viewers,
       cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
       queuedPrompts, processedPrompts, nextPromptId, journalSeq,
       journalEvent, hubModel, selDeliveredTo, clientSeq, clientReceiving,
       clientActiveTurn, clientPrompts, clientModel, sendPhase, sendPromptId
     >>

(* Hub delivers EventKindSelection solely to the recorded owner if still
   attached to this runtime, bypassing the shared journal
   (hub.go Runtime.record takeCommandOwner + owner.attachesTo(rt)). *)
HubDeliverSelection(caller) ==
  /\ runtimeLive
  /\ cmdOwner[caller]
  /\ cmdOwner' = [cmdOwner EXCEPT ![caller] = FALSE]
  /\ selDeliveredTo' =
       IF caller \in AttachedClients
         THEN [selDeliveredTo EXCEPT ![caller] = @ \cup {caller}]
         ELSE selDeliveredTo
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, viewers,
       cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
       queuedPrompts, processedPrompts, nextPromptId, journalSeq,
       journalEvent, hubModel, clientSeq, clientReceiving, clientActiveTurn,
       clientPrompts, clientModel, sendPhase, sendPromptId
     >>

(* Caller selects a model from its private picker; the resulting
   EventKindModelState is journal-broadcast to all attached clients. *)
ClientSelectModel(c) ==
  /\ runtimeLive
  /\ c \in controllers
  /\ c \in selDeliveredTo[c]
  /\ hubModel = "m1"
  /\ journalSeq + InFlightSendCount < MaxSeq
  /\ LET nextSeq == journalSeq + 1 IN
     /\ hubModel' = "m2"
     /\ journalSeq' = nextSeq
     /\ journalEvent' =
          [journalEvent EXCEPT ![nextSeq] = [kind |-> "model_state", val |-> "m2"]]
     /\ selDeliveredTo' = [selDeliveredTo EXCEPT ![c] = @ \ {c}]
     /\ UNCHANGED <<
          runtimeLive, restoring, restoreOwner, controllers, viewers,
          cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
          queuedPrompts, processedPrompts, nextPromptId, cmdOwner, clientSeq,
          clientReceiving, clientActiveTurn, clientPrompts, clientModel,
          sendPhase, sendPromptId
        >>

(* Journal Event Replay & Bounded Ring-Buffer Eviction Reconcile *)

(* Client replays the next sequenced journal frame (session_update.go
   handleAgentEvent). EventKindUserPrompt is idempotent by turnID and adopts
   the hub-authoritative active turn even if the client had a losing
   optimistic send in flight. *)
ClientReplayEvent(c) ==
  /\ runtimeLive
  /\ c \in AttachedClients
  /\ clientSeq[c] < journalSeq
  /\ clientSeq[c] + 1 >= OldestBufferedSeq
  /\ LET nextSeq == clientSeq[c] + 1
         ev == journalEvent[nextSeq]
     IN
     /\ clientSeq' = [clientSeq EXCEPT ![c] = nextSeq]
     /\ clientPrompts' =
          [clientPrompts EXCEPT ![c] =
            IF ev.kind = "user_prompt"
              THEN Append(RemoveFromSeq(@, ev.val), ev.val)
              ELSE @]
     /\ clientReceiving' =
          [clientReceiving EXCEPT ![c] =
            IF ev.kind = "user_prompt" THEN TRUE
            ELSE IF ev.kind = "turn_end" THEN FALSE
            ELSE @]
     /\ clientActiveTurn' =
          [clientActiveTurn EXCEPT ![c] =
            IF ev.kind = "user_prompt" THEN ev.val
            ELSE IF ev.kind = "turn_end" THEN 0
            ELSE @]
     /\ clientModel' =
          [clientModel EXCEPT ![c] =
            IF ev.kind = "model_state" THEN ev.val ELSE @]
     /\ UNCHANGED <<
          runtimeLive, restoring, restoreOwner, controllers, viewers,
          cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
          queuedPrompts, processedPrompts, nextPromptId, journalSeq,
          journalEvent, hubModel, cmdOwner, selDeliveredTo, sendPhase,
          sendPromptId
        >>

(* Client reconciles from atomic hub snapshot after journal ring-buffer
   eviction (handleSubscribe + TranscriptTail). *)
ClientSubscribeGapReconcile(c) ==
  /\ runtimeLive
  /\ c \in AttachedClients
  /\ HasEvictionGap(c)
  /\ clientSeq' = [clientSeq EXCEPT ![c] = journalSeq]
  /\ clientPrompts' = [clientPrompts EXCEPT ![c] = committedPrompts]
  /\ clientReceiving' = [clientReceiving EXCEPT ![c] = turnRunning]
  /\ clientActiveTurn' = [clientActiveTurn EXCEPT ![c] = activeTurn]
  /\ clientModel' = [clientModel EXCEPT ![c] = hubModel]
  /\ UNCHANGED <<
       runtimeLive, restoring, restoreOwner, controllers, viewers,
       cooldownArmed, bgWork, turnRunning, activeTurn, committedPrompts,
       queuedPrompts, processedPrompts, nextPromptId, journalSeq,
       journalEvent, hubModel, cmdOwner, selDeliveredTo, sendPhase,
       sendPromptId
     >>

Next ==
  \/ \E c \in Clients : ColdAttach(c)
  \/ \E c \in Clients : CommitRestore(c)
  \/ \E c \in Clients : LiveAttachController(c)
  \/ \E c \in Clients : TakeoverController(c)
  \/ \E c \in Clients : AttachViewer(c)
  \/ \E c \in Clients : ClientDetach(c)
  \/ ExpireCooldown
  \/ StartBgWork
  \/ FinishBgWork
  \/ \E c \in Clients : ClientStartSend(c)
  \/ \E c \in Clients : HubHandleSend(c)
  \/ \E c \in Clients : ClientReceiveSendAccepted(c)
  \/ \E c \in Clients : ClientReceiveSendQueued(c)
  \/ EndTurn
  \/ \E c \in Clients : ClientRequestSelection(c)
  \/ \E c \in Clients : HubDeliverSelection(c)
  \/ \E c \in Clients : ClientSelectModel(c)
  \/ \E c \in Clients : ClientReplayEvent(c)
  \/ \E c \in Clients : ClientSubscribeGapReconcile(c)

Fairness ==
  /\ \A c \in Clients : WF_vars(HubHandleSend(c))
  /\ \A c \in Clients : WF_vars(ClientReceiveSendAccepted(c))
  /\ \A c \in Clients : WF_vars(ClientReceiveSendQueued(c))
  /\ \A c \in Clients : WF_vars(ClientReplayEvent(c))
  /\ \A c \in Clients : WF_vars(ClientSubscribeGapReconcile(c))

Spec == Init /\ [][Next]_vars /\ Fairness

(* Liveness Properties *)

(* Every optimistic Send RPC eventually resolves (either accepted, diverted
   to queue and rolled back, or cancelled by client detach). *)
InFlightSendEventuallyResolves ==
  \A c \in Clients : (sendPhase[c] /= "idle") ~> (sendPhase[c] = "idle")

(* Every attached client eventually catches up to the current journalSeq
   (or detaches), guaranteeing eventual prompt, Receiving, and modelState
   convergence via the safety invariants. *)
AttachedClientsEventuallyCatchUp ==
  \A c \in Clients :
    (c \in AttachedClients /\ clientSeq[c] < journalSeq)
      ~> (c \notin AttachedClients \/ clientSeq[c] = journalSeq)

THEOREM Spec => []Invariant

=============================================================================
