----------------------------- MODULE TUIHubDispatch -----------------------------

(*
  TLA+ specification of the golemmus TUI <-> Hub wire dispatch architecture,
  modeling prioritized RPC-response vs notification framing, non-blocking
  FIFO notification bridging, and asynchronous RPC execution off the
  Bubble Tea eventLoop.

  Companion to:
    - docs/plans/2026-12-22.009-fix-tui-hub-dispatch-deadlock-and-tla-spec-plan.md
      (in the parent repository)
    - pkg/hub/connection.go (conn.serveWriter prioritizing respQueue ahead of queue)
    - pkg/hub/hub.go (Hub.handleSessionsCreate emitting session_state + queue_update)
    - pkg/ui/tui/remote_client.go (RemoteAgentClient.readFrames, Commands)
    - pkg/ui/tui/hub_dispatch.go (teaMsgDispatcher non-blocking FIFO bridge)
    - pkg/ui/tui/basic_state_model.go (RunWithHub, BasicStateModel.Update, syncAgentCommandsCmd, Ctrl+B)
    - pkg/ui/tui/dir_browser_flow.go (completeDirBrowserSwitch)

  Key design invariants modeled:
  1. AB-BA deadlock freedom: Bubble Tea's eventLoop (BasicStateModel.Update)
     NEVER performs a synchronous hub RPC (such as commands_list or
     background_subagents/background_bash), and RemoteAgentClient.readFrames()
     NEVER blocks on Bubble Tea's eventLoop (p.Send). Instead, readFrames()
     appends notifications to a non-blocking FIFO queue (teaMsgDispatcher)
     and Bubble Tea spawns async tea.Cmd workers for all hub RPCs.
  2. Strict FIFO notification ordering: a single background pump goroutine
     drains notifBridgeQ in strict arrival order into Bubble Tea's eventLoop,
     preventing notifications (e.g., session_state, queue_update,
     transcript_reset) from overtaking one another.
  3. Clean teardown on early or normal TUI shutdown: when tuiClosed becomes
     TRUE (p.Run() exits or errors early), teaMsgDispatcher drains/drops
     pending queued notifications without blocking or deadlocking.
*)

EXTENDS Naturals, Sequences

CONSTANTS MaxNotifs

VARIABLES
  \* Hub connection writer queues (conn.serveWriter)
  hubRespQ,
  hubNotifQ,
  nextNotifSeq,
  \* Ordered wire stream from hub to TUI
  wireFrames,
  \* RemoteAgentClient.readFrames state and pending RPC tracking
  readerState,
  rpcStarted,
  rpcInFlight,
  rpcHubQueued,
  rpcRespReady,
  \* teaMsgDispatcher non-blocking FIFO bridge queue
  notifBridgeQ,
  \* Bubble Tea eventLoop state
  eventLoopState,
  dirSwitchDone,
  deliveredNotifs,
  tuiClosed

vars == <<
  hubRespQ,
  hubNotifQ,
  nextNotifSeq,
  wireFrames,
  readerState,
  rpcStarted,
  rpcInFlight,
  rpcHubQueued,
  rpcRespReady,
  notifBridgeQ,
  eventLoopState,
  dirSwitchDone,
  deliveredNotifs,
  tuiClosed
>>

RPCKinds == {"sessions_create", "commands_list", "background_op"}
NotifSeqs == 1..MaxNotifs
RespFrames == [kind : {"resp"}, rpc : RPCKinds]
NotifFrames == [kind : {"notif"}, seq : NotifSeqs]
WireFrameSet == RespFrames \cup NotifFrames

(* Helper: strictly increasing sequence of notification IDs *)
IsStrictlyIncreasing(seq) ==
  \A i \in 1..Len(seq) :
    (i < Len(seq)) => (seq[i] < seq[i + 1])

TypeOK ==
  /\ hubRespQ \in Seq(RPCKinds)
  /\ hubNotifQ \in Seq(NotifSeqs)
  /\ nextNotifSeq \in 1..(MaxNotifs + 1)
  /\ wireFrames \in Seq(WireFrameSet)
  /\ readerState \in {"idle", "blocked_on_ui"}
  /\ rpcStarted \subseteq RPCKinds
  /\ rpcInFlight \subseteq rpcStarted
  /\ rpcHubQueued \subseteq rpcStarted
  /\ rpcRespReady \subseteq rpcStarted
  /\ notifBridgeQ \in Seq(NotifSeqs)
  /\ eventLoopState \in {"idle", "blocked_on_rpc"}
  /\ dirSwitchDone \in BOOLEAN
  /\ deliveredNotifs \in Seq(NotifSeqs)
  /\ tuiClosed \in BOOLEAN

(* Safety Invariants *)

(* Bubble Tea's eventLoop (Update) never blocks waiting for a hub RPC. *)
NoEventLoopBlockedOnRPC ==
  eventLoopState /= "blocked_on_rpc"

(* RemoteAgentClient.readFrames() never blocks waiting on Bubble Tea's UI loop. *)
NoReaderBlockedOnUI ==
  readerState /= "blocked_on_ui"

(* Notifications delivered to Bubble Tea's eventLoop arrive in strict FIFO order. *)
NotifFIFOOrder ==
  /\ IsStrictlyIncreasing(deliveredNotifs)
  /\ IsStrictlyIncreasing(notifBridgeQ)
  /\ (Len(deliveredNotifs) > 0 /\ Len(notifBridgeQ) > 0) =>
       (deliveredNotifs[Len(deliveredNotifs)] < notifBridgeQ[1])

Invariant ==
  /\ TypeOK
  /\ NoEventLoopBlockedOnRPC
  /\ NoReaderBlockedOnUI
  /\ NotifFIFOOrder

Init ==
  /\ hubRespQ = <<>>
  /\ hubNotifQ = <<>>
  /\ nextNotifSeq = 1
  /\ wireFrames = <<>>
  /\ readerState = "idle"
  /\ rpcStarted = {}
  /\ rpcInFlight = {}
  /\ rpcHubQueued = {}
  /\ rpcRespReady = {}
  /\ notifBridgeQ = <<>>
  /\ eventLoopState = "idle"
  /\ dirSwitchDone = FALSE
  /\ deliveredNotifs = <<>>
  /\ tuiClosed = FALSE

(* -------------------------------------------------------------------------- *)
(* Bubble Tea eventLoop & async tea.Cmd actions                               *)
(* -------------------------------------------------------------------------- *)

(* User selects a directory in DirBrowser: Update() spawns an async tea.Cmd
   for sessions_create without blocking the eventLoop. *)
StartDirSwitch ==
  /\ ~tuiClosed
  /\ eventLoopState = "idle"
  /\ "sessions_create" \notin rpcStarted
  /\ rpcStarted' = rpcStarted \cup {"sessions_create"}
  /\ rpcInFlight' = rpcInFlight \cup {"sessions_create"}
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcHubQueued, rpcRespReady, notifBridgeQ, eventLoopState,
                 dirSwitchDone, deliveredNotifs, tuiClosed>>

(* sessions_create response arrived: completeDirBrowserSwitch runs in Update(),
   transitions out of DirBrowser, and spawns async syncAgentCommandsCmd()
   (commands_list) without blocking the eventLoop. *)
CompleteDirSwitch ==
  /\ ~tuiClosed
  /\ eventLoopState = "idle"
  /\ "sessions_create" \in rpcRespReady
  /\ ~dirSwitchDone
  /\ "commands_list" \notin rpcStarted
  /\ dirSwitchDone' = TRUE
  /\ rpcRespReady' = rpcRespReady \ {"sessions_create"}
  /\ rpcStarted' = rpcStarted \cup {"commands_list"}
  /\ rpcInFlight' = rpcInFlight \cup {"commands_list"}
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcHubQueued, notifBridgeQ, eventLoopState, deliveredNotifs,
                 tuiClosed>>

(* User presses Ctrl+B while receiving: Update() spawns an async tea.Cmd for
   BackgroundSubagents/BackgroundBash without blocking the eventLoop. *)
TriggerCtrlB ==
  /\ ~tuiClosed
  /\ eventLoopState = "idle"
  /\ "background_op" \notin rpcStarted
  /\ rpcStarted' = rpcStarted \cup {"background_op"}
  /\ rpcInFlight' = rpcInFlight \cup {"background_op"}
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcHubQueued, rpcRespReady, notifBridgeQ, eventLoopState,
                 dirSwitchDone, deliveredNotifs, tuiClosed>>

(* Async commands_list or background_op tea.Cmd finishes and delivers its
   result message to Update(). *)
FinishAsyncRPC(r) ==
  /\ ~tuiClosed
  /\ eventLoopState = "idle"
  /\ r \in {"commands_list", "background_op"}
  /\ r \in rpcRespReady
  /\ rpcRespReady' = rpcRespReady \ {r}
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcStarted, rpcInFlight, rpcHubQueued, notifBridgeQ,
                 eventLoopState, dirSwitchDone, deliveredNotifs, tuiClosed>>

(* -------------------------------------------------------------------------- *)
(* Hub request handlers & prioritized conn.serveWriter                        *)
(* -------------------------------------------------------------------------- *)

(* Hub.handleSessionsCreate enqueues session_state + queue_update notifications
   on conn.queue (hubNotifQ) and returns the RPC response on conn.respQueue
   (hubRespQ), mirroring pkg/hub/hub.go:831-848. *)
HubHandleSessionsCreate ==
  /\ ~tuiClosed
  /\ "sessions_create" \in rpcInFlight
  /\ "sessions_create" \notin rpcHubQueued
  /\ rpcHubQueued' = rpcHubQueued \cup {"sessions_create"}
  /\ hubRespQ' = Append(hubRespQ, "sessions_create")
  /\ IF nextNotifSeq + 1 <= MaxNotifs
       THEN /\ hubNotifQ' = hubNotifQ \o <<nextNotifSeq, nextNotifSeq + 1>>
            /\ nextNotifSeq' = nextNotifSeq + 2
     ELSE IF nextNotifSeq <= MaxNotifs
       THEN /\ hubNotifQ' = Append(hubNotifQ, nextNotifSeq)
            /\ nextNotifSeq' = nextNotifSeq + 1
     ELSE /\ UNCHANGED <<hubNotifQ, nextNotifSeq>>
  /\ UNCHANGED <<wireFrames, readerState, rpcStarted, rpcInFlight, rpcRespReady,
                 notifBridgeQ, eventLoopState, dirSwitchDone, deliveredNotifs,
                 tuiClosed>>

(* Hub handles commands_list or background_op and enqueues its response on
   conn.respQueue (hubRespQ). *)
HubHandleOtherRPC(r) ==
  /\ ~tuiClosed
  /\ r \in {"commands_list", "background_op"}
  /\ r \in rpcInFlight
  /\ r \notin rpcHubQueued
  /\ rpcHubQueued' = rpcHubQueued \cup {r}
  /\ hubRespQ' = Append(hubRespQ, r)
  /\ UNCHANGED <<hubNotifQ, nextNotifSeq, wireFrames, readerState, rpcStarted,
                 rpcInFlight, rpcRespReady, notifBridgeQ, eventLoopState,
                 dirSwitchDone, deliveredNotifs, tuiClosed>>

(* Hub emits an asynchronous notification (e.g. session_state, queue_update,
   transcript_reset) onto conn.queue (hubNotifQ). *)
HubEmitNotif ==
  /\ ~tuiClosed
  /\ nextNotifSeq <= MaxNotifs
  /\ hubNotifQ' = Append(hubNotifQ, nextNotifSeq)
  /\ nextNotifSeq' = nextNotifSeq + 1
  /\ UNCHANGED <<hubRespQ, wireFrames, readerState, rpcStarted, rpcInFlight,
                 rpcHubQueued, rpcRespReady, notifBridgeQ, eventLoopState,
                 dirSwitchDone, deliveredNotifs, tuiClosed>>

(* conn.serveWriter prioritizes hubRespQ strictly ahead of hubNotifQ when
   writing frames onto the ordered wire stream. *)
ServeWriterResp ==
  /\ ~tuiClosed
  /\ Len(hubRespQ) > 0
  /\ wireFrames' = Append(wireFrames, [kind |-> "resp", rpc |-> Head(hubRespQ)])
  /\ hubRespQ' = Tail(hubRespQ)
  /\ UNCHANGED <<hubNotifQ, nextNotifSeq, readerState, rpcStarted, rpcInFlight,
                 rpcHubQueued, rpcRespReady, notifBridgeQ, eventLoopState,
                 dirSwitchDone, deliveredNotifs, tuiClosed>>

ServeWriterNotif ==
  /\ ~tuiClosed
  /\ Len(hubRespQ) = 0
  /\ Len(hubNotifQ) > 0
  /\ wireFrames' = Append(wireFrames, [kind |-> "notif", seq |-> Head(hubNotifQ)])
  /\ hubNotifQ' = Tail(hubNotifQ)
  /\ UNCHANGED <<hubRespQ, nextNotifSeq, readerState, rpcStarted, rpcInFlight,
                 rpcHubQueued, rpcRespReady, notifBridgeQ, eventLoopState,
                 dirSwitchDone, deliveredNotifs, tuiClosed>>

(* -------------------------------------------------------------------------- *)
(* RemoteAgentClient.readFrames() & teaMsgDispatcher                          *)
(* -------------------------------------------------------------------------- *)

(* readFrames() decodes the next wire frame:
   - RPC responses wake the pending async tea.Cmd waiter immediately.
   - Notifications are appended to notifBridgeQ (teaMsgDispatcher.Enqueue)
     without ever blocking on Bubble Tea's eventLoop. *)
ReadWireFrame ==
  /\ ~tuiClosed
  /\ readerState = "idle"
  /\ Len(wireFrames) > 0
  /\ LET f == Head(wireFrames) IN
     /\ wireFrames' = Tail(wireFrames)
     /\ IF f.kind = "resp"
          THEN /\ rpcInFlight' = rpcInFlight \ {f.rpc}
               /\ rpcRespReady' = rpcRespReady \cup {f.rpc}
               /\ UNCHANGED notifBridgeQ
          ELSE /\ notifBridgeQ' = Append(notifBridgeQ, f.seq)
               /\ UNCHANGED <<rpcInFlight, rpcRespReady>>
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, readerState, rpcStarted,
                 rpcHubQueued, eventLoopState, dirSwitchDone, deliveredNotifs,
                 tuiClosed>>

(* Single background pump goroutine in teaMsgDispatcher pops the head of
   notifBridgeQ and delivers it to Bubble Tea's eventLoop in strict FIFO order. *)
DispatcherDeliver ==
  /\ ~tuiClosed
  /\ eventLoopState = "idle"
  /\ Len(notifBridgeQ) > 0
  /\ deliveredNotifs' = Append(deliveredNotifs, Head(notifBridgeQ))
  /\ notifBridgeQ' = Tail(notifBridgeQ)
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcStarted, rpcInFlight, rpcHubQueued, rpcRespReady,
                 eventLoopState, dirSwitchDone, tuiClosed>>

(* -------------------------------------------------------------------------- *)
(* TUI Shutdown (normal or early error exit before p.Run() drains messages)   *)
(* -------------------------------------------------------------------------- *)

CloseTUI ==
  /\ ~tuiClosed
  /\ tuiClosed' = TRUE
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcStarted, rpcInFlight, rpcHubQueued, rpcRespReady,
                 notifBridgeQ, eventLoopState, dirSwitchDone, deliveredNotifs>>

(* teaMsgDispatcher.Close() drops any undelivered buffered notifications so the
   pump goroutine exits cleanly without blocking on a stopped Bubble Tea loop. *)
DispatcherDropOnClose ==
  /\ tuiClosed
  /\ Len(notifBridgeQ) > 0
  /\ notifBridgeQ' = <<>>
  /\ UNCHANGED <<hubRespQ, hubNotifQ, nextNotifSeq, wireFrames, readerState,
                 rpcStarted, rpcInFlight, rpcHubQueued, rpcRespReady,
                 eventLoopState, dirSwitchDone, deliveredNotifs, tuiClosed>>

(* Clean terminal state after TUI closes and dispatcher queue is drained. *)
Terminated ==
  /\ tuiClosed
  /\ Len(notifBridgeQ) = 0
  /\ UNCHANGED vars

Next ==
  \/ StartDirSwitch
  \/ CompleteDirSwitch
  \/ TriggerCtrlB
  \/ \E r \in {"commands_list", "background_op"} : FinishAsyncRPC(r)
  \/ HubHandleSessionsCreate
  \/ \E r \in {"commands_list", "background_op"} : HubHandleOtherRPC(r)
  \/ HubEmitNotif
  \/ ServeWriterResp
  \/ ServeWriterNotif
  \/ ReadWireFrame
  \/ DispatcherDeliver
  \/ CloseTUI
  \/ DispatcherDropOnClose
  \/ Terminated

Spec == Init /\ [][Next]_vars

=============================================================================
