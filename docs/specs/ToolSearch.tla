----------------------------- MODULE ToolSearch -----------------------------

(*
  TLA+ specification of golemmus lazy tool loading, deterministic KV-cache-
  friendly tool schema ordering, BM25 / regex / direct-select tool search,
  direct-call auto-activation, security isolation, and session restore
  rehydration.

  Companion to:
    - docs/plans/2026-12-29.002-lazy-tool-loading-and-tool-search-plan.md (in the parent repository)
    - pkg/config/config.go (ToolsConfig, LazyLoadConfig, LazyLoadPolicy,
      Config.LazyLoadPolicy)
    - pkg/tool/tool.go (Registry, ToolMeta, RegisterOption, WithDeferred,
      WithSource, RegisterWithOptions, SetDeferred, SetLazyLoading,
      Activate, IsLoaded, LoadedTools, DeferredNamesForContext,
      InfoForContext, UseWithOutcome)
    - pkg/tool/search.go (SearchBM25, SearchRegex, ParseDirectSelect)
    - pkg/tool/tool_search.go (ToolSearchTool, ToolSearchTool.Use)
    - pkg/agent/agent.go (NewAgent, Agent.RestoreHistory,
      rehydrateLoadedTools)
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
  4. NoDuplicateActiveTools: No tool name ever appears more than once in
     loadedOrder or ActiveTools.
  5. SearchToolPresenceInvariant: tool_search appears in ActiveTools if and
     only if lazyActive is TRUE, tool_search is permitted, and at least one
     permitted deferred tool exists.
  6. LoadedSubsetOfDeferredAndPermitted: Every tool in loadedOrder is
     registered, deferred, and permitted under CanUseTool.
*)

EXTENDS Naturals, Sequences

CONSTANTS
  EagerTools,    \* Bounded set of core eager tools, e.g. {"bash", "read"}
  DeferredTools, \* Bounded set of deferred tools, e.g. {"find", "git", "subagent_spawn"}
  SearchTool     \* Meta-tool name, e.g. "tool_search"

VARIABLES
  \* pkg/tool/tool.go (Registry.tools, Registry.meta, CanUseTool)
  registered,      \* SUBSET (EagerTools \cup DeferredTools \cup {SearchTool})
  deferred,        \* SUBSET registered
  permitted,       \* SUBSET (EagerTools \cup DeferredTools \cup {SearchTool})
  \* pkg/config/config.go (LazyLoadPolicy) & pkg/agent/turn_runner.go (resolveLazyMode)
  lazyMode,        \* "off" | "auto" | "always"
  aboveThreshold,  \* BOOLEAN: whether permitted tool schemas meet auto threshold
  autoEvaluated,   \* BOOLEAN: TRUE once auto mode has latched for the session
  lazyActive,      \* BOOLEAN: Registry.lazyLoading
  \* pkg/tool/tool.go (Registry.loaded, Registry.loadedOrder)
  loadedOrder,     \* Seq(DeferredTools): append-only activation sequence
  \* Ghost variable for verifying KV-cache prefix stability across transitions
  prefixPreserved  \* BOOLEAN: TRUE iff every lazy-active transition preserved prefix

vars == <<
  registered, deferred, permitted, lazyMode, aboveThreshold,
  autoEvaluated, lazyActive, loadedOrder, prefixPreserved
>>

AllTools == EagerTools \cup DeferredTools \cup {SearchTool}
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
(* Fixed canonical order: "bash" < "find" < "git" < "read" < "subagent_spawn" < "tool_search" *)
CanonicalOrder == <<"bash", "find", "git", "read", "subagent_spawn", "tool_search">>

RECURSIVE FilterSeq(_, _)
FilterSeq(seq, keepSet) ==
  IF Len(seq) = 0 THEN <<>>
  ELSE
    LET head == Head(seq)
        tail == FilterSeq(Tail(seq), keepSet)
    IN IF head \in keepSet THEN <<head>> \o tail ELSE tail

PermittedDeferred == {t \in deferred : t \in permitted}

SearchToolIncluded(activeFlag) ==
  /\ activeFlag
  /\ SearchTool \in registered
  /\ SearchTool \in permitted
  /\ PermittedDeferred /= {}

(*
  pkg/tool/tool.go: Registry.InfoForContext(ctx)
  - When lazyActive is FALSE: all permitted registered tools except tool_search,
    sorted lexicographically.
  - When lazyActive is TRUE: sorted permitted eager tools (including tool_search
    iff SearchToolIncluded), followed by loadedOrder (append-only suffix).
*)
ActiveToolsFor(activeFlag, order) ==
  IF ~activeFlag THEN
    LET nonSearch == (registered \ {SearchTool}) \cap permitted
    IN FilterSeq(CanonicalOrder, nonSearch)
  ELSE
    LET eagerSet == ((registered \ deferred) \ {SearchTool}) \cap permitted
        eagerWithSearch ==
          IF SearchToolIncluded(activeFlag)
            THEN eagerSet \cup {SearchTool}
            ELSE eagerSet
    IN FilterSeq(CanonicalOrder, eagerWithSearch) \o order

ActiveTools == ActiveToolsFor(lazyActive, loadedOrder)

(* ------------------------------------------------------------------------- *)
(* Type invariant and initial state                                          *)
(* ------------------------------------------------------------------------- *)

TypeOK ==
  /\ registered \subseteq AllTools
  /\ deferred \subseteq registered
  /\ permitted \subseteq AllTools
  /\ lazyMode \in LazyModes
  /\ aboveThreshold \in BOOLEAN
  /\ autoEvaluated \in BOOLEAN
  /\ lazyActive \in BOOLEAN
  /\ SeqToSet(loadedOrder) \subseteq AllTools
  /\ Len(loadedOrder) <= 3
  /\ prefixPreserved \in BOOLEAN

Init ==
  /\ registered = AllTools
  /\ deferred = DeferredTools
  /\ permitted \in SUBSET AllTools
  /\ lazyMode \in LazyModes
  /\ aboveThreshold \in BOOLEAN
  /\ autoEvaluated = (lazyMode /= "auto")
  /\ lazyActive = (lazyMode = "always")
  /\ loadedOrder = <<>>
  /\ prefixPreserved = TRUE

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
  /\ UNCHANGED <<registered, deferred, permitted, lazyMode, aboveThreshold,
                 loadedOrder, prefixPreserved>>

(*
  pkg/tool/search.go: SearchBM25 + pkg/tool/tool_search.go: ToolSearchTool.Use
  Models a BM25 keyword query returning a ranked subset of matching deferred
  tools (filtered through CanUseTool and activated via Registry.Activate).
*)
SearchBM25(matches) ==
  /\ SearchToolIncluded(lazyActive)
  /\ matches \in {<<"find">>, <<"git">>, <<"find", "git">>, <<"subagent_spawn">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, matches, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' = (prefixPreserved /\ IsPrefix(oldActive, newActive))
  /\ UNCHANGED <<registered, deferred, permitted, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive>>

(*
  pkg/tool/search.go: SearchRegex + pkg/tool/tool_search.go: ToolSearchTool.Use
  Models a regex query returning matching deferred tools (filtered through
  CanUseTool and activated via Registry.Activate).
*)
SearchRegex(matches) ==
  /\ SearchToolIncluded(lazyActive)
  /\ matches \in {<<"git">>, <<"subagent_spawn">>, <<"git", "subagent_spawn">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, matches, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' = (prefixPreserved /\ IsPrefix(oldActive, newActive))
  /\ UNCHANGED <<registered, deferred, permitted, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive>>

(*
  pkg/tool/search.go: ParseDirectSelect + pkg/tool/tool_search.go: ToolSearchTool.Use
  Models "select:tool_a,tool_b" direct selection filtered through CanUseTool.
*)
DirectSelect(targets) ==
  /\ SearchToolIncluded(lazyActive)
  /\ targets \in {<<"find">>, <<"git", "subagent_spawn">>, <<"read", "git">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, targets, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' = (prefixPreserved /\ IsPrefix(oldActive, newActive))
  /\ UNCHANGED <<registered, deferred, permitted, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive>>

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
  /\ UNCHANGED <<registered, deferred, permitted, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive>>

(*
  pkg/agent/agent.go: Agent.RestoreHistory -> rehydrateLoadedTools
  Rehydrates previously used or discovered deferred tools from restored
  session messages via Registry.Activate (filtering through CanUseTool).
*)
RestoreFromHistory(historyTools) ==
  /\ historyTools \in {<<"git">>, <<"find", "subagent_spawn">>}
  /\ LET nextOrder == AppendUnique(loadedOrder, historyTools, deferred, permitted)
         oldActive == ActiveToolsFor(lazyActive, loadedOrder)
         newActive == ActiveToolsFor(lazyActive, nextOrder)
     IN
     /\ loadedOrder' = nextOrder
     /\ prefixPreserved' =
          IF lazyActive
            THEN (prefixPreserved /\ IsPrefix(oldActive, newActive))
            ELSE prefixPreserved
  /\ UNCHANGED <<registered, deferred, permitted, lazyMode, aboveThreshold,
                 autoEvaluated, lazyActive>>

(* ------------------------------------------------------------------------- *)
(* Next-state relation and specification                                     *)
(* ------------------------------------------------------------------------- *)

Next ==
  \/ EvalAutoThreshold
  \/ \E m \in {<<"find">>, <<"git">>, <<"find", "git">>, <<"subagent_spawn">>} : SearchBM25(m)
  \/ \E m \in {<<"git">>, <<"subagent_spawn">>, <<"git", "subagent_spawn">>} : SearchRegex(m)
  \/ \E s \in {<<"find">>, <<"git", "subagent_spawn">>, <<"read", "git">>} : DirectSelect(s)
  \/ \E t \in DeferredTools : DirectCallAutoActivate(t)
  \/ \E h \in {<<"git">>, <<"find", "subagent_spawn">>} : RestoreFromHistory(h)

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

NoDuplicateActiveTools ==
  /\ HasNoDuplicates(loadedOrder)
  /\ HasNoDuplicates(ActiveTools)

SearchToolPresenceInvariant ==
  (SearchTool \in SeqToSet(ActiveTools)) <=> SearchToolIncluded(lazyActive)

LoadedSubsetOfDeferredAndPermitted ==
  SeqToSet(loadedOrder) \subseteq (registered \cap deferred \cap permitted)

=============================================================================
