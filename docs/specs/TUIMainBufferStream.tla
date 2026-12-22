--------------------------- MODULE TUIMainBufferStream ---------------------------

(*
  TLA+ specification of the golemmus TUI streaming performance architecture:
  1. Single-reader coalescing event consumer (`waitForAgentEventStream` +
     `GlobalState.Update` handling `agentEventBatchMsg`), draining up to
     `MaxBatch` immediately buffered streaming deltas while stopping
     immediately on any non-delta event or channel close.
  2. Incremental main-buffer scrollback flusher & alt-screen rewrite
     (`flushFinalizedScrollbackCmd`, `FlushFinalizedMainBufferBlocks`,
     `rewriteMainBufferCmd`), skipping already-flushed blocks while still
     emitting "turn-end" once when a turn finishes after its last content
     block was already flushed.

  Companion to:
    - docs/plans/2026-12-23.001-tui-streaming-performance-plan.md
      (in the parent repository)
    - pkg/ui/tui/basic_state_model.go (waitForAgentEventStream, isCoalescableStreamDelta, agentEventBatchMsg)
    - pkg/ui/tui/session_update.go (GlobalState.Update, handleAgentEvent, waitForNextEvent)
    - pkg/ui/tui/main_buffer_scrollback.go (flushFinalizedScrollbackCmd, rewriteMainBufferCmd, activeTailView)
    - pkg/ui/tui/component/transcript_renderer.go (FlushFinalizedMainBufferBlocks, RenderActiveMainBufferTail)
*)

EXTENDS Naturals, Sequences

CONSTANTS
  MaxBlocks,   \* Maximum number of content blocks in a turn (e.g., 2)
  MaxBatch,    \* Maximum coalesced batch size (e.g., 2; Go uses 64)
  MaxEvents    \* Maximum events emitted by producer (e.g., 4)

VARIABLES
  \* Producer & bounded event channel
  emittedEvents,
  evChan,
  nextBlock,
  turnEmittedEnd,
  chanClosed,
  \* Single-reader coalescing consumer (waitForAgentEventStream + GlobalState.Update)
  readerCount,
  pendingBatch,
  pendingBatchClosed,
  appliedEvents,
  \* Transcript & main-buffer scrollback state
  finalizedCount,
  turnFinished,
  flushedKeys,
  printedScrollback,
  inAltScreen,
  pendingClear,
  rewriteCount,
  flushedInAltScreen

vars == <<
  emittedEvents,
  evChan,
  nextBlock,
  turnEmittedEnd,
  chanClosed,
  readerCount,
  pendingBatch,
  pendingBatchClosed,
  appliedEvents,
  finalizedCount,
  turnFinished,
  flushedKeys,
  printedScrollback,
  inAltScreen,
  pendingClear,
  rewriteCount,
  flushedInAltScreen
>>

EventKinds == {"delta", "block_done", "turn_end"}
BlockKeys == 1..MaxBlocks
TurnEndKey == MaxBlocks + 1
AllScrollbackKeys == 1..TurnEndKey

EventRecords ==
  [seq : 1..MaxEvents, kind : EventKinds, block : 0..MaxBlocks]

Min(a, b) == IF a <= b THEN a ELSE b

(* Build the ordered sequence of unflushed scrollback keys ready to print.
   Already-flushed content block keys are skipped, while "turn-end" is still
   emitted once when turnFinished becomes TRUE even if finalizedCount was
   already in flushedKeys. *)
RECURSIVE UnflushedBlockKeys(_, _)
UnflushedBlockKeys(b, limit) ==
  IF b > limit THEN <<>>
  ELSE IF b \in flushedKeys THEN UnflushedBlockKeys(b + 1, limit)
  ELSE <<b >> \o UnflushedBlockKeys(b + 1, limit)

ReadyToFlush ==
  LET blockKeys == UnflushedBlockKeys(1, finalizedCount)
      turnEndKeys ==
        IF turnFinished /\ finalizedCount > 0 /\ TurnEndKey \notin flushedKeys
          THEN <<TurnEndKey>>
          ELSE <<>>
  IN blockKeys \o turnEndKeys

(* Maximum block number finalized by a sequence of events. *)
RECURSIVE MaxFinalizedInSeq(_, _)
MaxFinalizedInSeq(s, cur) ==
  IF Len(s) = 0 THEN cur
  ELSE LET h == Head(s)
           nextCur == IF h.kind = "block_done" /\ h.block > cur THEN h.block ELSE cur
       IN MaxFinalizedInSeq(Tail(s), nextCur)

(* Whether a sequence of events contains a turn_end event. *)
HasTurnEnd(s) ==
  \E i \in 1..Len(s) : s[i].kind = "turn_end"

(* Set of elements appearing in a sequence. *)
SeqToSet(s) == {s[i] : i \in 1..Len(s)}

TypeOK ==
  /\ emittedEvents \in Seq(EventRecords)
  /\ Len(emittedEvents) <= MaxEvents
  /\ evChan \in Seq(EventRecords)
  /\ nextBlock \in 1..(MaxBlocks + 1)
  /\ turnEmittedEnd \in BOOLEAN
  /\ chanClosed \in BOOLEAN
  /\ readerCount \in 0..2
  /\ pendingBatch \in Seq(EventRecords)
  /\ Len(pendingBatch) <= MaxBatch
  /\ pendingBatchClosed \in BOOLEAN
  /\ appliedEvents \in Seq(EventRecords)
  /\ finalizedCount \in 0..MaxBlocks
  /\ turnFinished \in BOOLEAN
  /\ flushedKeys \subseteq AllScrollbackKeys
  /\ printedScrollback \in Seq(AllScrollbackKeys)
  /\ inAltScreen \in BOOLEAN
  /\ pendingClear \in BOOLEAN
  /\ rewriteCount \in 0..1
  /\ flushedInAltScreen \in BOOLEAN

(* -------------------------------------------------------------------------- *)
(* Safety Invariants                                                          *)
(* -------------------------------------------------------------------------- *)

(* At most one waitForAgentEventStream reader goroutine is active at a time. *)
SingleReaderInvariant ==
  readerCount \in {0, 1}

(* Applied events always match an exact FIFO prefix of emitted events:
   no drops, no reordering, no duplication. *)
FIFOOrderInvariant ==
  /\ Len(appliedEvents) <= Len(emittedEvents)
  /\ \A i \in 1..Len(appliedEvents) : appliedEvents[i] = emittedEvents[i]

(* Every finalized block key and "turn-end" appears at most once in
   printedScrollback. *)
NoDuplicateScrollbackBlock ==
  \A i, j \in 1..Len(printedScrollback) :
    i /= j => printedScrollback[i] /= printedScrollback[j]

(* Only finalized blocks are printed, in strict transcript order, with
   "turn-end" only after the turn finishes and after all content blocks. *)
ScrollbackOnlyFinalizedAndOrdered ==
  /\ \A i \in 1..Len(printedScrollback) :
       IF printedScrollback[i] = TurnEndKey
         THEN turnFinished /\ finalizedCount > 0 /\ i = Len(printedScrollback)
         ELSE printedScrollback[i] \in 1..finalizedCount
  /\ \A i, j \in 1..Len(printedScrollback) :
       (i < j /\ printedScrollback[i] \in BlockKeys /\ printedScrollback[j] \in BlockKeys) =>
         printedScrollback[i] < printedScrollback[j]

(* No main-buffer scrollback writes occur while in alt-screen overlay / Focus Mode. *)
NoFlushWhileInAltScreen ==
  ~flushedInAltScreen

Invariant ==
  /\ TypeOK
  /\ SingleReaderInvariant
  /\ FIFOOrderInvariant
  /\ NoDuplicateScrollbackBlock
  /\ ScrollbackOnlyFinalizedAndOrdered
  /\ NoFlushWhileInAltScreen

Init ==
  /\ emittedEvents = <<>>
  /\ evChan = <<>>
  /\ nextBlock = 1
  /\ turnEmittedEnd = FALSE
  /\ chanClosed = FALSE
  /\ readerCount = 1
  /\ pendingBatch = <<>>
  /\ pendingBatchClosed = FALSE
  /\ appliedEvents = <<>>
  /\ finalizedCount = 0
  /\ turnFinished = FALSE
  /\ flushedKeys = {}
  /\ printedScrollback = <<>>
  /\ inAltScreen = FALSE
  /\ pendingClear = FALSE
  /\ rewriteCount = 0
  /\ flushedInAltScreen = FALSE

(* -------------------------------------------------------------------------- *)
(* Producer actions (agent / hub event stream)                                *)
(* -------------------------------------------------------------------------- *)

EmitDelta ==
  /\ ~chanClosed
  /\ ~turnEmittedEnd
  /\ nextBlock <= MaxBlocks
  /\ Len(emittedEvents) < MaxEvents
  /\ LET ev == [seq |-> Len(emittedEvents) + 1, kind |-> "delta", block |-> nextBlock]
     IN /\ emittedEvents' = Append(emittedEvents, ev)
        /\ evChan' = Append(evChan, ev)
  /\ UNCHANGED <<nextBlock, turnEmittedEnd, chanClosed, readerCount,
                 pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, flushedKeys, printedScrollback,
                 inAltScreen, pendingClear, rewriteCount, flushedInAltScreen>>

EmitBlockDone ==
  /\ ~chanClosed
  /\ ~turnEmittedEnd
  /\ nextBlock <= MaxBlocks
  /\ Len(emittedEvents) < MaxEvents
  /\ LET ev == [seq |-> Len(emittedEvents) + 1, kind |-> "block_done", block |-> nextBlock]
     IN /\ emittedEvents' = Append(emittedEvents, ev)
        /\ evChan' = Append(evChan, ev)
        /\ nextBlock' = nextBlock + 1
  /\ UNCHANGED <<turnEmittedEnd, chanClosed, readerCount,
                 pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, flushedKeys, printedScrollback,
                 inAltScreen, pendingClear, rewriteCount, flushedInAltScreen>>

EmitTurnEnd ==
  /\ ~chanClosed
  /\ ~turnEmittedEnd
  /\ nextBlock > 1
  /\ Len(emittedEvents) < MaxEvents
  /\ LET ev == [seq |-> Len(emittedEvents) + 1, kind |-> "turn_end", block |-> 0]
     IN /\ emittedEvents' = Append(emittedEvents, ev)
        /\ evChan' = Append(evChan, ev)
        /\ turnEmittedEnd' = TRUE
  /\ UNCHANGED <<nextBlock, chanClosed, readerCount,
                 pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, flushedKeys, printedScrollback,
                 inAltScreen, pendingClear, rewriteCount, flushedInAltScreen>>

CloseStream ==
  /\ ~chanClosed
  /\ chanClosed' = TRUE
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, readerCount,
                 pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, flushedKeys, printedScrollback,
                 inAltScreen, pendingClear, rewriteCount, flushedInAltScreen>>

(* -------------------------------------------------------------------------- *)
(* Consumer actions (waitForAgentEventStream & GlobalState.Update)            *)
(* -------------------------------------------------------------------------- *)

(* waitForAgentEventStream blocks for the first event. If it is a coalescable
   delta, it non-blockingly drains up to MaxBatch queued events, stopping
   immediately upon encountering any non-delta event or channel close. *)
ReaderTakeBatch ==
  /\ readerCount = 1
  /\ Len(pendingBatch) = 0
  /\ ~pendingBatchClosed
  /\ (Len(evChan) > 0 \/ chanClosed)
  /\ readerCount' = 0
  /\ IF Len(evChan) = 0
       THEN \* Channel closed with no buffered events -> error message
         /\ pendingBatch' = <<>>
         /\ pendingBatchClosed' = TRUE
         /\ UNCHANGED evChan
       ELSE LET first == Head(evChan)
            IN IF first.kind /= "delta"
                 THEN \* Non-delta delivered immediately as a single event
                   /\ pendingBatch' = <<first>>
                   /\ pendingBatchClosed' = FALSE
                   /\ evChan' = Tail(evChan)
                 ELSE \* Coalescable delta: drain k in 1..Min(MaxBatch, Len(evChan))
                      \* stopping at the first non-delta or channel close.
                   \E k \in 1..Min(MaxBatch, Len(evChan)) :
                     /\ \A i \in 1..(k - 1) : evChan[i].kind = "delta"
                     /\ \E obsClose \in
                          (IF k < MaxBatch /\ k = Len(evChan) /\ chanClosed /\ evChan[k].kind = "delta"
                             THEN {FALSE, TRUE}
                             ELSE {FALSE}) :
                        /\ pendingBatch' = SubSeq(evChan, 1, k)
                        /\ pendingBatchClosed' = obsClose
                        /\ evChan' = SubSeq(evChan, k + 1, Len(evChan))
  /\ UNCHANGED <<emittedEvents, nextBlock, turnEmittedEnd, chanClosed,
                 appliedEvents, finalizedCount, turnFinished, flushedKeys,
                 printedScrollback, inAltScreen, pendingClear, rewriteCount,
                 flushedInAltScreen>>

(* GlobalState.Update processes agentEventMsg / agentEventBatchMsg in strict
   FIFO order and arms waitForNextEvent at most once per batch (never after
   observing stream close). *)
UpdateApplyBatch ==
  /\ (Len(pendingBatch) > 0 \/ pendingBatchClosed)
  /\ appliedEvents' = appliedEvents \o pendingBatch
  /\ finalizedCount' = MaxFinalizedInSeq(pendingBatch, finalizedCount)
  /\ turnFinished' = (turnFinished \/ HasTurnEnd(pendingBatch))
  /\ pendingBatch' = <<>>
  /\ pendingBatchClosed' = FALSE
  /\ readerCount' = IF pendingBatchClosed THEN readerCount ELSE readerCount + 1
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, chanClosed,
                 flushedKeys, printedScrollback, inAltScreen, pendingClear,
                 rewriteCount, flushedInAltScreen>>

(* -------------------------------------------------------------------------- *)
(* Incremental main-buffer scrollback flusher & alt-screen rewrite            *)
(* -------------------------------------------------------------------------- *)

(* flushFinalizedScrollbackCmd + FlushFinalizedMainBufferBlocks:
   skips already-flushed blocks and emits any newly finalized blocks and
   "turn-end" once when not in alt-screen and no clear is pending. *)
FlushScrollback ==
  /\ ~inAltScreen
  /\ ~pendingClear
  /\ Len(ReadyToFlush) > 0
  /\ printedScrollback' = printedScrollback \o ReadyToFlush
  /\ flushedKeys' = flushedKeys \cup SeqToSet(ReadyToFlush)
  /\ flushedInAltScreen' = (flushedInAltScreen \/ inAltScreen)
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, chanClosed,
                 readerCount, pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, inAltScreen, pendingClear,
                 rewriteCount>>

(* Enter Focus Mode / alt-screen overlay (bounded by rewriteCount for finite
   liveness checking). *)
EnterAltScreen ==
  /\ ~inAltScreen
  /\ rewriteCount < 1
  /\ inAltScreen' = TRUE
  /\ rewriteCount' = rewriteCount + 1
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, chanClosed,
                 readerCount, pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, flushedKeys, printedScrollback,
                 pendingClear, flushedInAltScreen>>

(* Exit Focus Mode / alt-screen overlay back to Main UI. *)
ExitAltScreen ==
  /\ inAltScreen
  /\ inAltScreen' = FALSE
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, chanClosed,
                 readerCount, pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, flushedKeys, printedScrollback,
                 pendingClear, rewriteCount, flushedInAltScreen>>

(* rewriteMainBufferCmd (on resize / clear): resets flushedKeys; defers clear
   via pendingClear when in alt-screen, or clears immediately when in Main UI. *)
RequestRewrite ==
  /\ rewriteCount < 1
  /\ flushedKeys' = {}
  /\ rewriteCount' = rewriteCount + 1
  /\ IF inAltScreen
       THEN /\ pendingClear' = TRUE
            /\ UNCHANGED printedScrollback
       ELSE /\ pendingClear' = FALSE
            /\ printedScrollback' = <<>>
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, chanClosed,
                 readerCount, pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, inAltScreen, flushedInAltScreen>>

(* flushFinalizedScrollbackCmd executes a deferred PendingMainBufferClear once
   the TUI leaves alt-screen. *)
ExecutePendingClear ==
  /\ ~inAltScreen
  /\ pendingClear
  /\ pendingClear' = FALSE
  /\ flushedKeys' = {}
  /\ printedScrollback' = <<>>
  /\ UNCHANGED <<emittedEvents, evChan, nextBlock, turnEmittedEnd, chanClosed,
                 readerCount, pendingBatch, pendingBatchClosed, appliedEvents,
                 finalizedCount, turnFinished, inAltScreen, rewriteCount,
                 flushedInAltScreen>>

(* Clean terminal state once the stream is closed, all events are applied,
   the UI is back in Main UI, and all finalized blocks are flushed. *)
Terminated ==
  /\ chanClosed
  /\ Len(evChan) = 0
  /\ Len(pendingBatch) = 0
  /\ ~pendingBatchClosed
  /\ ~inAltScreen
  /\ ~pendingClear
  /\ Len(ReadyToFlush) = 0
  /\ UNCHANGED vars

Next ==
  \/ EmitDelta
  \/ EmitBlockDone
  \/ EmitTurnEnd
  \/ CloseStream
  \/ ReaderTakeBatch
  \/ UpdateApplyBatch
  \/ FlushScrollback
  \/ EnterAltScreen
  \/ ExitAltScreen
  \/ RequestRewrite
  \/ ExecutePendingClear
  \/ Terminated

Fairness ==
  /\ WF_vars(ReaderTakeBatch)
  /\ WF_vars(UpdateApplyBatch)
  /\ WF_vars(ExitAltScreen)
  /\ WF_vars(ExecutePendingClear)
  /\ WF_vars(FlushScrollback)

Spec == Init /\ [][Next]_vars /\ Fairness

(* -------------------------------------------------------------------------- *)
(* Liveness Property                                                          *)
(* -------------------------------------------------------------------------- *)

(* Once the turn finishes with at least one finalized block, all finalized
   blocks and "turn-end" are eventually flushed into printedScrollback. *)
EventuallyFlushed ==
  (turnFinished /\ finalizedCount > 0) ~>
    ( /\ ~inAltScreen
      /\ ~pendingClear
      /\ (\A b \in 1..finalizedCount : b \in flushedKeys)
      /\ TurnEndKey \in flushedKeys
      /\ Len(printedScrollback) = finalizedCount + 1 )

=============================================================================
