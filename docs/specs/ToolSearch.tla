----------------------------- MODULE ToolSearch -----------------------------

(*
  TLA+ specification of golemmus lazy tool loading, deterministic KV-cache-
  friendly tool schema ordering, BM25 / regex / direct-select tool search,
  direct-call auto-activation, security isolation, session restore
  rehydration, and dynamic MCP tool sync with default deferral and per-server
  always_load promotion.

  Companion to:
    - docs/plans/2026-12-29.002-lazy-tool-loading-and-tool-search-plan.md (in the parent repository)
    - docs/plans/2026-12-30.003-mcp-support-and-tla-spec-plan.md (in the parent repository)
    - pkg/config/config.go (ToolsConfig, LazyLoadConfig, LazyLoadPolicy,
      Config.LazyLoadPolicy, MCPConfig, MCPServerConfig.AlwaysLoad)
    - pkg/tool/tool.go (Registry, ToolMeta, RegisterOption, WithDeferred,
      WithSource, RegisterWithOptions, UnregisterBySource, SetDeferred,
      ApplyDeferralPolicy, SetLazyLoading, Activate, IsLoaded, LoadedTools,
      DeferredNamesForContext, InfoForContext, UseWithOutcome)
    - pkg/tool/search.go (SearchBM25, SearchRegex, ParseDirectSelect)
    - pkg/tool/tool_search.go (ToolSearchTool, ToolSearchTool.Use)
    - pkg/agent/agent.go (NewAgent, configureLazyLoading, SyncMCPTools,
      Agent.RestoreHistory, rehydrateLoadedTools)
    - pkg/agent/turn_runner.go (turnRunner.resolveLazyMode)
    - pkg/agent/options.go (agentSpec.ComposedSystemPrompt)
    - pkg/agent/subagent.go (cloneSubagentTools)

  Model with:
      tlc -workers auto -cleanup -config docs/specs/ToolSearch.cfg docs/specs/ToolSearch.tla

  Key safety properties verified:
  1. TypeOK: All state variables remain within their well-typed domains.
  2. SecurityIsolation: No unpermitted tool is ever activated in loadedOrder
     or exposed in ActiveTools (InfoForContext).
  3. PrefixStability: While lazy loading is active, activating deferred tools
     only appends to loadedOrder so the previously emitted ActiveTools list is
     always an exact prefix of the new ActiveTools list (KV-cache prefix
     stability).
  4. PrefixStabilityAcrossMCPSync: Registering new default-deferred MCP tools
     mid-session (when tool_search is already active or the tool is unpermitted)
     never mutates or reorders the existing ActiveTools prefix.
  5. DefaultMCPDeferred: Every registered MCP tool is deferred by default
     unless explicitly promoted by per-server always_load.
  6. NoDuplicateActiveTools: No tool name ever appears more than once in
     loadedOrder or ActiveTools.
  7. SearchToolPresenceInvariant: tool_search appears in ActiveTools if and
     only if lazyActive is TRUE, tool_search is permitted, and at least one
     permitted deferred tool exists.
  8. LoadedSubsetOfDeferredAndPermitted: Every tool in loadedOrder is
     registered, deferred, and permitted under CanUseTool.
*)

EXTENDS Naturals, Sequences

CONSTANTS
  EagerTools,    \* Bounded set of core eager tools, e.g. {"bash", "read"}
  DeferredTools, \* Bounded set of built-in deferred tools, e.g. {"find", "git"}
  MCPTools,      \* Bounded set of dynamic MCP tools, e.g. {"mcp__docs__search", "mcp__gh__issues"}
  SearchTool     \* Meta-tool name, e.g. "tool_search"

VARIABLES
  \* pkg/tool/tool.go (Registry.tools, Registry.meta, CanUseTool)
  registered,          \* SUBSET AllTools
  deferred,            \* SUBSET registered
  permitted,           \* SUBSET AllTools
  \* pkg/config/config.go (MCPServerConfig.AlwaysLoad) & pkg/agent/agent.go (configureLazyLoading)
  mcpAlwaysLoad,       \* SUBSET MCPTools: per-server always_load promotion
  \* pkg/config/config.go (LazyLoadPolicy) & pkg/agent/turn_runner.go (resolveLazyMode)
  lazyMode,            \* "off" | "auto" | "always"
  aboveThreshold,      \* BOOLEAN: whether permitted tool schemas meet auto threshold
  autoEvaluated,       \* BOOLEAN: TRUE once auto mode has latched for the session
  lazyActive,          \* BOOLEAN: Registry.lazyLoading
  \* pkg/tool/tool.go (Registry.loaded, Registry.loadedOrder)
  loadedOrder,         \* Seq(DeferredTools \cup MCPTools): append-only activation sequence
  \* Ghost variables for verifying KV-cache prefix stability across transitions
  prefixPreserved,     \* BOOLEAN: TRUE iff every lazy-active activation preserved prefix
  syncPrefixPreserved  \* BOOLEAN: TRUE iff every mid-session deferred MCP add preserved prefix

vars == <<
  registered, deferred, permitted, mcpAlwaysLoad, lazyMode, aboveThreshold,
  autoEvaluated, lazyActive, loadedOrder, prefixPreserved, syncPrefixPreserved
>>

AllTools == EagerTools \cup DeferredTools \cup MCPTools \cup {SearchTool}
LazyModes == {"off", "auto", "always"}

(* ------------------------------------------------------------------------- *)
(* Sequence & deterministic ordering helpers                                 *)
(* ------------------------------------------------------------------------- *)

SeqToSet(s) == {s[i] : i \in 1..Len(s)}

HasNoDuplicates(s) ==
  \A i, j \in 1..Len(s) : i /= j => s[i] /= s[j]

IsPrefix(p, s) ==
  /\ Len(p) <= Len(s)
  /\ \A i \in 1..Len(p) : p[i] = s[i]

(* Append elements of candSeq that are permitted, deferred, and not yet in order. *)
RECURSIVE AppendUnique(_, _, _, _)
AppendUnique(order, candSeq, defSet, permSet) ==
  IF Len(candSeq) = 0 THEN order
  ELSE
    LET head == Head(candSeq)
        tail == Tail(candSeq)
        nextOrder ==
          IF head \in defSet /\ head \in permSet /\ head \notin SeqToSet(order)
            THEN Append(order, head)
            ELSE order
    IN AppendUnique(nextOrder, tail, defSet, permSet)

(* Deterministic lexicographical order for the bounded tool universe. *)
CanonicalOrder ==
  <<"bash", "find", "git", "mcp__docs__search", "mcp__gh__issues", "read", "tool_search">>

RECURSIVE FilterSeq(_, _)
FilterSeq(seq, keepSet) ==
  IF Len(seq) = 0 THEN <<>>
  ELSE
    LET head == Head(seq)
        tail == FilterSeq(Tail(seq), keepSet)
    IN IF head \in keepSet THEN <<head>> \o tail ELSE tail

PermittedDeferredFor(defSet, permSet) == {t \in defSet : t \in permSet}

SearchToolIncludedFor(activeFlag, regSet, defSet, permSet) ==
  /\ activeFlag
  /\ SearchTool \in regSet
  /\ SearchTool \in permSet
  /\ PermittedDeferredFor(defSet, permSet) /= {}

SearchToolIncluded(activeFlag) ==
  SearchToolIncludedFor(activeFlag, registered, deferred, permitted)

(*
  pkg/tool/tool.go: Registry.InfoForContext(ctx)
  - When lazyActive is FALSE: all permitted registered tools except tool_search,
    sorted lexicographically.
  - When lazyActive is TRUE: sorted permitted eager tools (including tool_search
    iff SearchToolIncluded), followed by loadedOrder (append-only suffix).
*)
ActiveToolsForState(activeFlag, regSet, defSet, permSet, order) ==
  IF ~activeFlag THEN
    LET nonSearch == (regSet \ {SearchTool}) \cap permSet
    IN FilterSeq(CanonicalOrder, nonSearch)
  ELSE
    LET eagerSet == ((regSet \ defSet) \ {SearchTool}) \cap permSet
        eagerWithSearch ==
          IF SearchToolIncludedFor(activeFlag, regSet, defSet, permSet)
            THEN eagerSet \cup {SearchTool}
            ELSE eagerSet
    IN FilterSeq(CanonicalOrder, eagerWithSearch) \o order

ActiveToolsFor(activeFlag, order) ==
  ActiveToolsForState(activeFlag, registered, deferred, permitted, order)

ActiveTools == ActiveToolsFor(lazyActive, loadedOrder)

(* ------------------------------------------------------------------------- *)
(* Type invariant and initial state                                          *)
(* ------------------------------------------------------------------------- *)

TypeOK ==
  /\ registered \subseteq AllTools
  /\ deferred \subseteq registered
  /\ permitted \subseteq AllTools
  /\ mcpAlwaysLoad \subseteq MCPTools
  /\ lazyMode \in LazyModes
  /\ aboveThreshold \in BOOLEAN
  /\ autoEvaluated \in BOOLEAN
  /\ lazyActive \in BOOLEAN
  /\ SeqToSet(loadedOrder) \subseteq AllTools
  /\ Len(loadedOrder) <= 4
  /\ prefixPreserved \in BOOLEAN
  /\ syncPrefixPreserved \in BOOLEAN

Init ==
  /\ registered = EagerTools \cup DeferredTools \cup {SearchTool}
  /\ deferred = DeferredTools
  /\ permitted \in SUBSET AllTools
  /\ mcpAlwaysLoad \in SUBSET MCPTools
  /\ lazyMode \in LazyModes
  /\ aboveThreshold \in BOOLEAN
  /\ autoEvaluated = (lazyMode /= "auto")
  /\ lazyActive = (lazyMode = "always")
  /\ loadedOrder = <<>>
  /\ prefixPreserved = TRUE
  /\ syncPrefixPreserved = TRUE

(* ------------------------------------------------------------------------- *)
(* Actions                                                                   *)
(* ------------------------------------------------------------------------- *)

(*
  pkg/agent/turn_runner.go: turnRunner.resolveLazyMode
  Latches auto mode once based on permitted tool schemas vs context threshold
  (or auto_min_tools fallback).
*)
EvalAutoThreshold ==
  /\ lazyMode = "auto"
  /\ ~autoEvaluated
  /\ autoEvaluated' = TRUE
  /\ lazyActive' = aboveThreshold
  /\ UNCHANGED <<registered, deferred, permitted, mcpAlwaysLoad, lazyMode,
                 aboveThreshold, loadedOrder, prefixPreserved,
                 syncPrefixPreserved>>

(*
  pkg/agent/agent.go: Agent.SyncMCPTools -> Registry.RegisterWithOptions
  + Registry.ApplyDeferralPolicy
  Registers an MCP tool dynamically (e.g., on server connect or
  notifications/tools/list_changed). Deferred by default unless in mcpAlwaysLoad.
*)
DynamicMCPToolSyncAdd(t) ==
  /\ t \in MCPTools
  /\ t \notin registered
  /\ LET nextReg == registered \cup {t}
         nextDef == IF t \in mcpAlwaysLoad THEN deferred ELSE deferred \cup {t}
         oldActive == ActiveTools
         newActive == ActiveToolsForState(lazyActive, nextReg, nextDef, permitted, loadedOrder)
         wasSearchActive == SearchToolIncluded(lazyActive)
     IN
     /\ registered' = nextReg
     /\ deferred' = nextDef
     /\ syncPrefixPreserved' =
          IF lazyActive /\ (t \notin mcpAlwaysLoad) /\ (wasSearchActive \/ (t \notin permitted))
            THEN (syncPrefixPreserved /\ IsPrefix(oldActive, newActive))
            ELSE syncPrefixPreserved
  /\ UNCHANGED <<permitted, mcpAlwaysLoad, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive, loadedOrder, prefixPreserved>>

(*
  pkg/tool/tool.go: Registry.UnregisterBySource
  Removes a disconnected or updated MCP server's tool from registered,
  deferred, and prunes it from loadedOrder while preserving the relative
  order of remaining loaded tools.
*)
DynamicMCPToolSyncRemove(t) ==
  /\ t \in MCPTools
  /\ t \in registered
  /\ LET nextReg == registered \ {t}
         nextDef == deferred \ {t}
         nextOrder == FilterSeq(loadedOrder, nextReg)
     IN
     /\ registered' = nextReg
     /\ deferred' = nextDef
     /\ loadedOrder' = nextOrder
  /\ UNCHANGED <<permitted, mcpAlwaysLoad, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive, prefixPreserved,
                 syncPrefixPreserved>>

(*
  pkg/tool/search.go: SearchBM25 + pkg/tool/tool_search.go: ToolSearchTool.Use
  Models a BM25 keyword query returning a ranked subset of matching deferred
  tools (including MCP tools) filtered through CanUseTool.
*)
SearchBM25(matches) ==
  /\ SearchToolIncluded(lazyActive)
  /\ matches \in {<<"find">>, <<"git">>, <<"mcp__gh__issues">>, <<"find", "mcp__gh__issues">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, matches, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' = (prefixPreserved /\ IsPrefix(oldActive, newActive))
  /\ UNCHANGED <<registered, deferred, permitted, mcpAlwaysLoad, lazyMode,
                 aboveThreshold, autoEvaluated, lazyActive, syncPrefixPreserved>>

(*
  pkg/tool/search.go: SearchRegex + pkg/tool/tool_search.go: ToolSearchTool.Use
  Models a regex query returning matching deferred tools (including MCP tools).
*)
SearchRegex(matches) ==
  /\ SearchToolIncluded(lazyActive)
  /\ matches \in {<<"git">>, <<"mcp__docs__search">>, <<"mcp__docs__search", "mcp__gh__issues">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, matches, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' = (prefixPreserved /\ IsPrefix(oldActive, newActive))
  /\ UNCHANGED <<registered, deferred, permitted, mcpAlwaysLoad, lazyMode,
                 aboveThreshold, autoEvaluated, lazyActive, syncPrefixPreserved>>

(*
  pkg/tool/search.go: ParseDirectSelect + pkg/tool/tool_search.go: ToolSearchTool.Use
  Models "select:tool_a,tool_b" direct selection filtered through CanUseTool.
*)
DirectSelect(targets) ==
  /\ SearchToolIncluded(lazyActive)
  /\ targets \in {<<"find">>, <<"read", "git">>, <<"mcp__gh__issues", "mcp__docs__search">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, targets, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' = (prefixPreserved /\ IsPrefix(oldActive, newActive))
  /\ UNCHANGED <<registered, deferred, permitted, mcpAlwaysLoad, lazyMode,
                 aboveThreshold, autoEvaluated, lazyActive, syncPrefixPreserved>>

(*
  pkg/tool/tool.go: Registry.UseWithOutcome -> Registry.Activate
  Direct invocation of a permitted deferred tool auto-activates it so its
  schema is included on subsequent turns.
*)
DirectCallAutoActivate(t) ==
  /\ t \in registered
  /\ t \in deferred
  /\ t \in permitted
  /\ LET nextOrder == AppendUnique(loadedOrder, <<t>>, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' =
          IF lazyActive
            THEN (prefixPreserved /\ IsPrefix(oldActive, newActive))
            ELSE prefixPreserved
  /\ UNCHANGED <<registered, deferred, permitted, mcpAlwaysLoad, lazyMode,
                 aboveThreshold, autoEvaluated, lazyActive, syncPrefixPreserved>>

(*
  pkg/agent/agent.go: Agent.RestoreHistory -> rehydrateLoadedTools
  Rehydrates previously used or discovered deferred tools from restored
  session messages via Registry.Activate (filtering through CanUseTool).
*)
RestoreFromHistory(historyTools) ==
  /\ historyTools \in {<<"git">>, <<"find", "mcp__gh__issues">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, historyTools, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' =
          IF lazyActive
            THEN (prefixPreserved /\ IsPrefix(oldActive, newActive))
            ELSE prefixPreserved
  /\ UNCHANGED <<registered, deferred, permitted, mcpAlwaysLoad, lazyMode,
                 aboveThreshold, autoEvaluated, lazyActive, syncPrefixPreserved>>

(* ------------------------------------------------------------------------- *)
(* Next-state relation and specification                                     *)
(* ------------------------------------------------------------------------- *)

Next ==
  \/ EvalAutoThreshold
  \/ \E t \in MCPTools : DynamicMCPToolSyncAdd(t)
  \/ \E t \in MCPTools : DynamicMCPToolSyncRemove(t)
  \/ \E m \in {<<"find">>, <<"git">>, <<"mcp__gh__issues">>, <<"find", "mcp__gh__issues">>} : SearchBM25(m)
  \/ \E m \in {<<"git">>, <<"mcp__docs__search">>, <<"mcp__docs__search", "mcp__gh__issues">>} : SearchRegex(m)
  \/ \E s \in {<<"find">>, <<"read", "git">>, <<"mcp__gh__issues", "mcp__docs__search">>} : DirectSelect(s)
  \/ \E t \in (DeferredTools \cup MCPTools) : DirectCallAutoActivate(t)
  \/ \E h \in {<<"git">>, <<"find", "mcp__gh__issues">>} : RestoreFromHistory(h)

Spec ==
  Init /\ [][Next]_vars

(* ------------------------------------------------------------------------- *)
(* Safety invariants                                                         *)
(* ------------------------------------------------------------------------- *)

SecurityIsolation ==
  /\ SeqToSet(loadedOrder) \subseteq permitted
  /\ SeqToSet(ActiveTools) \subseteq permitted

PrefixStability ==
  prefixPreserved

PrefixStabilityAcrossMCPSync ==
  syncPrefixPreserved

DefaultMCPDeferred ==
  \A t \in (MCPTools \cap registered) :
    (t \notin mcpAlwaysLoad) => (t \in deferred)

NoDuplicateActiveTools ==
  /\ HasNoDuplicates(loadedOrder)
  /\ HasNoDuplicates(ActiveTools)

SearchToolPresenceInvariant ==
  (SearchTool \in SeqToSet(ActiveTools)) <=> SearchToolIncluded(lazyActive)

LoadedSubsetOfDeferredAndPermitted ==
  SeqToSet(loadedOrder) \subseteq (registered \cap deferred \cap permitted)

=============================================================================
