---------------------------- MODULE MCPManager ----------------------------

(*
  TLA+ specification of the golemmus MCP (Model Context Protocol) client
  manager: per-server fault-isolated lifecycle, monotonic connection
  generation epochs, stale tools/list refresh rejection, security-gated
  tool calls, and clean shutdown termination.

  Companion to:
    - docs/plans/2026-12-30.003-mcp-support-and-tla-spec-plan.md (in the parent repository)
    - pkg/mcp/manager.go (Manager struct: Start, Close, Reconnect, Snapshot,
      Tools, CallTool, OnToolsChanged, mu sync.RWMutex, serverState, generation)
    - pkg/mcp/transport.go (Connector interface: Connect(ctx, cfg) (Session, error);
      Session interface: ListTools, CallTool, Close; SDKConnector)
    - pkg/mcp/adapter.go (ToolAdapter struct implementing tool.Tool: Info,
      Use, Describe, per-call timeout & output cap)
    - pkg/tool/security.go (CanUseTool, "mcp" action group, mcp__<server>__* glob rules)
    - pkg/hub/hub.go (Hub.Close, RPC dispatch), pkg/hub/mcp_rpc.go
      (Hub.handleMCPList, Hub.handleMCPReconnect), pkg/hub/supervisor.go
      (supervisor.mcpManager, syncAllRuntimesMCPTools, closeMCPManager)

  Model with:
      tlc -workers auto -cleanup -config docs/specs/MCPManager.cfg docs/specs/MCPManager.tla

  Key safety and liveness properties verified:
  1. TypeOK: All state variables remain within their well-typed domains.
  2. FaultIsolation: A server failing or disconnecting never corrupts or
     blocks another server; failed/disconnected/closed servers expose no tools,
     and connected servers always have a valid generation while the manager is open.
  3. NoStaleGenerationOverwrite: A tools/list response from an older connection
     generation never overwrites the tool table of a newer connection epoch.
  4. NoCallDispatchedWhenClosedOrDenied: CallTool is never dispatched when
     managerClosed is TRUE or when CanUseTool denies access to the tool.
  5. ShutdownTerminatesAll: Once Close() sets managerClosed = TRUE, no new
     connects or calls start, and all servers eventually reach "Closed" with
     no in-flight calls remaining.
  6. InFlightCallsEventuallyFinish: Under weak fairness, every in-flight
     CallTool eventually completes (via result, timeout, disconnect, or shutdown).
*)

EXTENDS Naturals, Sequences

CONSTANTS
  Servers,   \* Bounded set of configured MCP servers, e.g. {"s1", "s2"}
  Tools,     \* Bounded set of tools per server, e.g. {"t1", "t2"}
  MaxGen,    \* Maximum connection generation epoch per server, e.g. 2
  MaxCalls   \* Bounded number of tool call slots, e.g. 2

VARIABLES
  \* pkg/mcp/manager.go (Manager.closed, Manager.mu, per-server state & epoch)
  managerClosed,   \* BOOLEAN: TRUE once Manager.Close() has been called
  serverState,     \* [Servers -> ServerStates]
  serverGen,       \* [Servers -> 0..MaxGen]: monotonic connection epoch
  serverTools,     \* [Servers -> SUBSET Tools]: published tools for server s
  serverToolGen,   \* [Servers -> 0..MaxGen]: generation that published serverTools[s]
  pendingRefresh,  \* [Servers -> SUBSET (1..MaxGen)]: in-flight ListTools epochs
  \* pkg/tool/security.go (CanUseTool for mcp__<server>__<tool> / "mcp" group)
  permitted,       \* [Servers -> SUBSET Tools]
  \* pkg/mcp/adapter.go (ToolAdapter.Use) & pkg/mcp/manager.go (Manager.CallTool)
  callState,       \* [1..MaxCalls -> {"idle", "running", "done"}]
  callServer,      \* [1..MaxCalls -> Servers]
  callTool,        \* [1..MaxCalls -> Tools]
  callGen,         \* [1..MaxCalls -> 0..MaxGen]
  \* Ghost variables for safety assertions
  staleOverwrite,            \* BOOLEAN: TRUE if a stale generation ever overwrote tools
  dispatchedClosedOrDenied   \* BOOLEAN: TRUE if a call ever dispatched when closed or denied

vars == <<
  managerClosed, serverState, serverGen, serverTools, serverToolGen,
  pendingRefresh, permitted, callState, callServer, callTool, callGen,
  staleOverwrite, dispatchedClosedOrDenied
>>

ServerStates == {"Disconnected", "Connecting", "Connected", "Failed", "Closed"}
CallStates == {"idle", "running", "done"}
CallIDs == 1..MaxCalls
Gens == 0..MaxGen
PosGens == 1..MaxGen

(* ------------------------------------------------------------------------- *)
(* Type invariant and initial state                                          *)
(* ------------------------------------------------------------------------- *)

TypeOK ==
  /\ managerClosed \in BOOLEAN
  /\ serverState \in [Servers -> ServerStates]
  /\ serverGen \in [Servers -> Gens]
  /\ serverTools \in [Servers -> SUBSET Tools]
  /\ serverToolGen \in [Servers -> Gens]
  /\ pendingRefresh \in [Servers -> SUBSET PosGens]
  /\ permitted \in [Servers -> SUBSET Tools]
  /\ callState \in [CallIDs -> CallStates]
  /\ callServer \in [CallIDs -> Servers]
  /\ callTool \in [CallIDs -> Tools]
  /\ callGen \in [CallIDs -> Gens]
  /\ staleOverwrite \in BOOLEAN
  /\ dispatchedClosedOrDenied \in BOOLEAN

Init ==
  /\ managerClosed = FALSE
  /\ serverState = [s \in Servers |-> "Disconnected"]
  /\ serverGen = [s \in Servers |-> 0]
  /\ serverTools = [s \in Servers |-> {}]
  /\ serverToolGen = [s \in Servers |-> 0]
  /\ pendingRefresh = [s \in Servers |-> {}]
  /\ permitted \in {
       [s \in Servers |-> IF s = "s1" THEN Tools ELSE {"t1"}],
       [s \in Servers |-> IF s = "s1" THEN {"t1"} ELSE {}]
     }
  /\ callState = [c \in CallIDs |-> "idle"]
  /\ callServer = [c \in CallIDs |-> CHOOSE s \in Servers : TRUE]
  /\ callTool = [c \in CallIDs |-> CHOOSE t \in Tools : TRUE]
  /\ callGen = [c \in CallIDs |-> 0]
  /\ staleOverwrite = FALSE
  /\ dispatchedClosedOrDenied = FALSE

(* ------------------------------------------------------------------------- *)
(* Actions                                                                   *)
(* ------------------------------------------------------------------------- *)

(*
  pkg/mcp/manager.go: Manager.Start / Manager.connectServer
  Non-blocking per-server connect attempt. Fault-isolated: only touches server s.
*)
StartConnect(s) ==
  /\ ~managerClosed
  /\ serverState[s] \in {"Disconnected", "Failed"}
  /\ serverGen[s] < MaxGen
  /\ LET nextGen == serverGen[s] + 1 IN
     /\ serverState' = [serverState EXCEPT ![s] = "Connecting"]
     /\ serverGen' = [serverGen EXCEPT ![s] = nextGen]
     /\ serverTools' = [serverTools EXCEPT ![s] = {}]
     /\ serverToolGen' = [serverToolGen EXCEPT ![s] = 0]
     /\ UNCHANGED <<managerClosed, pendingRefresh, permitted, callState,
                    callServer, callTool, callGen, staleOverwrite,
                    dispatchedClosedOrDenied>>

(*
  pkg/mcp/transport.go: Connector.Connect succeeds & triggers initial ListTools
  for generation serverGen[s].
*)
ConnectSucceed(s) ==
  /\ ~managerClosed
  /\ serverState[s] = "Connecting"
  /\ serverState' = [serverState EXCEPT ![s] = "Connected"]
  /\ pendingRefresh' = [pendingRefresh EXCEPT ![s] = @ \cup {serverGen[s]}]
  /\ UNCHANGED <<managerClosed, serverGen, serverTools, serverToolGen,
                 permitted, callState, callServer, callTool, callGen,
                 staleOverwrite, dispatchedClosedOrDenied>>

(*
  pkg/mcp/transport.go: Connector.Connect fails.
  Only server s transitions to "Failed"; all other servers are untouched.
*)
ConnectFail(s) ==
  /\ ~managerClosed
  /\ serverState[s] = "Connecting"
  /\ serverState' = [serverState EXCEPT ![s] = "Failed"]
  /\ serverTools' = [serverTools EXCEPT ![s] = {}]
  /\ serverToolGen' = [serverToolGen EXCEPT ![s] = 0]
  /\ UNCHANGED <<managerClosed, serverGen, pendingRefresh, permitted,
                 callState, callServer, callTool, callGen, staleOverwrite,
                 dispatchedClosedOrDenied>>

(*
  pkg/mcp/transport.go: ToolListChangedHandler -> Manager.RefreshTools
  Server s emits notifications/tools/list_changed while connected at serverGen[s].
*)
TriggerRefresh(s) ==
  /\ ~managerClosed
  /\ serverState[s] = "Connected"
  /\ serverGen[s] \notin pendingRefresh[s]
  /\ pendingRefresh' = [pendingRefresh EXCEPT ![s] = @ \cup {serverGen[s]}]
  /\ UNCHANGED <<managerClosed, serverState, serverGen, serverTools,
                 serverToolGen, permitted, callState, callServer, callTool,
                 callGen, staleOverwrite, dispatchedClosedOrDenied>>

(*
  pkg/mcp/manager.go: Manager.applyRefresh(s, g, tools)
  Guarded by g = serverGen[s] /\ serverState[s] = "Connected" /\ ~managerClosed.
*)
ApplyRefresh(s, g, newTools) ==
  /\ ~managerClosed
  /\ g \in pendingRefresh[s]
  /\ g = serverGen[s]
  /\ serverState[s] = "Connected"
  /\ newTools \in SUBSET Tools
  /\ serverTools' = [serverTools EXCEPT ![s] = newTools]
  /\ serverToolGen' = [serverToolGen EXCEPT ![s] = g]
  /\ pendingRefresh' = [pendingRefresh EXCEPT ![s] = @ \ {g}]
  /\ staleOverwrite' = (staleOverwrite \/ (g < serverGen[s]))
  /\ UNCHANGED <<managerClosed, serverState, serverGen, permitted,
                 callState, callServer, callTool, callGen,
                 dispatchedClosedOrDenied>>

(*
  pkg/mcp/manager.go: Manager.applyRefresh discards stale or post-disconnect
  ListTools responses when g /= serverGen[s], serverState[s] /= "Connected",
  or managerClosed.
*)
DiscardStaleRefresh(s, g) ==
  /\ g \in pendingRefresh[s]
  /\ (g /= serverGen[s] \/ serverState[s] /= "Connected" \/ managerClosed)
  /\ pendingRefresh' = [pendingRefresh EXCEPT ![s] = @ \ {g}]
  /\ UNCHANGED <<managerClosed, serverState, serverGen, serverTools,
                 serverToolGen, permitted, callState, callServer, callTool,
                 callGen, staleOverwrite, dispatchedClosedOrDenied>>

(*
  pkg/mcp/manager.go: Manager.Reconnect(ctx, s) & pkg/hub/mcp_rpc.go: Hub.handleMCPReconnect
  Closes any existing session for s, clears its published tools, and starts a
  new connection epoch (serverGen[s] + 1). Any older pendingRefresh remains
  tagged with the old generation and will be discarded by DiscardStaleRefresh.
*)
Reconnect(s) ==
  /\ ~managerClosed
  /\ serverState[s] \in {"Connected", "Failed", "Disconnected"}
  /\ serverGen[s] < MaxGen
  /\ LET nextGen == serverGen[s] + 1 IN
     /\ serverState' = [serverState EXCEPT ![s] = "Connecting"]
     /\ serverGen' = [serverGen EXCEPT ![s] = nextGen]
     /\ serverTools' = [serverTools EXCEPT ![s] = {}]
     /\ serverToolGen' = [serverToolGen EXCEPT ![s] = 0]
     /\ UNCHANGED <<managerClosed, pendingRefresh, permitted, callState,
                    callServer, callTool, callGen, staleOverwrite,
                    dispatchedClosedOrDenied>>

(*
  Transport drop / subprocess exit for server s while connected.
  Only affects server s (FaultIsolation).
*)
DisconnectServer(s) ==
  /\ ~managerClosed
  /\ serverState[s] = "Connected"
  /\ serverState' = [serverState EXCEPT ![s] = "Disconnected"]
  /\ serverTools' = [serverTools EXCEPT ![s] = {}]
  /\ serverToolGen' = [serverToolGen EXCEPT ![s] = 0]
  /\ UNCHANGED <<managerClosed, serverGen, pendingRefresh, permitted,
                 callState, callServer, callTool, callGen, staleOverwrite,
                 dispatchedClosedOrDenied>>

(*
  pkg/tool/security.go: CanUseTool + pkg/mcp/adapter.go: ToolAdapter.Use
  + pkg/mcp/manager.go: Manager.CallTool
  Dispatches a tool call only when manager is open, server s is Connected,
  tool t is published by s, and CanUseTool permits (s, t).
*)
StartCall(c, s, t) ==
  /\ ~managerClosed
  /\ callState[c] = "idle"
  /\ IF c = 1 THEN TRUE ELSE callState[c - 1] /= "idle"
  /\ serverState[s] = "Connected"
  /\ t \in serverTools[s]
  /\ t \in permitted[s]
  /\ callState' = [callState EXCEPT ![c] = "running"]
  /\ callServer' = [callServer EXCEPT ![c] = s]
  /\ callTool' = [callTool EXCEPT ![c] = t]
  /\ callGen' = [callGen EXCEPT ![c] = serverGen[s]]
  /\ dispatchedClosedOrDenied' =
       (dispatchedClosedOrDenied \/ managerClosed \/ (t \notin permitted[s]))
  /\ UNCHANGED <<managerClosed, serverState, serverGen, serverTools,
                 serverToolGen, pendingRefresh, permitted, staleOverwrite>>

(*
  pkg/mcp/adapter.go: ToolAdapter.Use completion (result, per-call timeout,
  transport disconnect, or manager shutdown context cancellation).
*)
FinishCall(c) ==
  /\ callState[c] = "running"
  /\ callState' = [callState EXCEPT ![c] = "done"]
  /\ callServer' = [callServer EXCEPT ![c] = CHOOSE s \in Servers : TRUE]
  /\ callTool' = [callTool EXCEPT ![c] = CHOOSE t \in Tools : TRUE]
  /\ callGen' = [callGen EXCEPT ![c] = 0]
  /\ UNCHANGED <<managerClosed, serverState, serverGen, serverTools,
                 serverToolGen, pendingRefresh, permitted,
                 staleOverwrite, dispatchedClosedOrDenied>>

(*
  pkg/mcp/manager.go: Manager.Close() & pkg/hub/hub.go: Hub.Close()
  Marks manager closed so no new connects or tool calls can begin.
*)
CloseManager ==
  /\ ~managerClosed
  /\ managerClosed' = TRUE
  /\ UNCHANGED <<serverState, serverGen, serverTools, serverToolGen,
                 pendingRefresh, permitted, callState, callServer, callTool,
                 callGen, staleOverwrite, dispatchedClosedOrDenied>>

(*
  pkg/mcp/manager.go: Manager.Close() closing each server session and clearing
  published tools & pending refreshes.
*)
CloseServer(s) ==
  /\ managerClosed
  /\ serverState[s] /= "Closed"
  /\ serverState' = [serverState EXCEPT ![s] = "Closed"]
  /\ serverTools' = [serverTools EXCEPT ![s] = {}]
  /\ serverToolGen' = [serverToolGen EXCEPT ![s] = 0]
  /\ pendingRefresh' = [pendingRefresh EXCEPT ![s] = {}]
  /\ UNCHANGED <<managerClosed, serverGen, permitted, callState, callServer,
                 callTool, callGen, staleOverwrite, dispatchedClosedOrDenied>>

(* Terminal quiescent state after Manager.Close() has drained all servers and calls. *)
Terminated ==
  /\ managerClosed
  /\ \A s \in Servers : serverState[s] = "Closed"
  /\ \A c \in CallIDs : callState[c] /= "running"
  /\ UNCHANGED vars

(* ------------------------------------------------------------------------- *)
(* Next-state relation, fairness, and specification                          *)
(* ------------------------------------------------------------------------- *)

Next ==
  \/ \E s \in Servers : StartConnect(s)
  \/ \E s \in Servers : ConnectSucceed(s)
  \/ \E s \in Servers : ConnectFail(s)
  \/ \E s \in Servers : TriggerRefresh(s)
  \/ \E s \in Servers, g \in PosGens, ts \in SUBSET Tools : ApplyRefresh(s, g, ts)
  \/ \E s \in Servers, g \in PosGens : DiscardStaleRefresh(s, g)
  \/ \E s \in Servers : Reconnect(s)
  \/ \E s \in Servers : DisconnectServer(s)
  \/ \E c \in CallIDs, s \in Servers, t \in Tools : StartCall(c, s, t)
  \/ \E c \in CallIDs : FinishCall(c)
  \/ CloseManager
  \/ \E s \in Servers : CloseServer(s)
  \/ Terminated

Fairness ==
  /\ \A c \in CallIDs : WF_vars(FinishCall(c))
  /\ \A s \in Servers : WF_vars(CloseServer(s))

Spec ==
  Init /\ [][Next]_vars /\ Fairness

(* ------------------------------------------------------------------------- *)
(* Safety invariants                                                         *)
(* ------------------------------------------------------------------------- *)

FaultIsolation ==
  /\ \A s \in Servers :
       serverState[s] \in {"Disconnected", "Connecting", "Failed", "Closed"} =>
         (serverTools[s] = {} /\ serverToolGen[s] = 0)
  /\ \A s \in Servers :
       serverState[s] = "Connected" => serverGen[s] >= 1

NoStaleGenerationOverwrite ==
  /\ ~staleOverwrite
  /\ \A s \in Servers : serverToolGen[s] <= serverGen[s]
  /\ \A s \in Servers :
       serverTools[s] /= {} =>
         (serverState[s] = "Connected" /\ serverToolGen[s] = serverGen[s])

NoCallDispatchedWhenClosedOrDenied ==
  /\ ~dispatchedClosedOrDenied
  /\ \A c \in CallIDs :
       callState[c] = "running" => callTool[c] \in permitted[callServer[c]]

(* ------------------------------------------------------------------------- *)
(* Temporal / liveness properties                                            *)
(* ------------------------------------------------------------------------- *)

ShutdownTerminatesAll ==
  managerClosed ~>
    ( (\A s \in Servers : serverState[s] = "Closed")
      /\ (\A c \in CallIDs : callState[c] /= "running") )

InFlightCallsEventuallyFinish ==
  \A c \in CallIDs : (callState[c] = "running") ~> (callState[c] = "done")

=============================================================================
