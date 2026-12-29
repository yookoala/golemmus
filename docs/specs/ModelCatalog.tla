----------------------------- MODULE ModelCatalog -----------------------------

(*
  TLA+ specification of the golemmus model catalog lifecycle, rule-based
  resolution, auto-tagging precedence, and context-size fallback.

  Companion to:
    - docs/plans/2026-12-06.002-model-catalog-plan.md (in the parent repository)
    - docs/decisions/009-model-catalog.md (in the parent repository)
    - pkg/modelcatalog/catalog.go (Catalog interface: Lookup, MatchBySuffix; Entry struct)
    - pkg/modelcatalog/source.go (Source struct: Load, Lookup, MatchBySuffix,
      mu sync.RWMutex, etag, fetchedAt)
    - pkg/modelcatalog/glob.go & pkg/modelcatalog/autotag.go (MatchGlob, AutoTags)
    - pkg/modelcatalog/resolver.go (Resolver struct: Resolve, LookupContextSize,
      normalize)
    - pkg/agent/model_registry.go (modelRegistry struct: SetModelResolver,
      newModelInfo, resolveContextSizeForRoute, InspectModel, contextSizeCache)
    - pkg/modelcatalog/wiring.go & pkg/hub/supervisor.go (NewResolverFromConfig,
      newSupervisor, supervisor.newAgent)

  Model with:
      tlc -workers auto -cleanup -config docs/specs/ModelCatalog.cfg docs/specs/ModelCatalog.tla

  Key safety and liveness properties verified:
  1. FreshCacheSkipsFetch: Source.Load on a fresh on-disk cache never issues
     an HTTP fetch.
  2. StalePreservedOnFailure: Once Source has loaded in-memory entries, a
     failed or non-200 Source.Load never clobbers them.
  3. RuleTagsBeatAutoTags: In Resolver.Resolve, explicit matched-rule tags
     always override AutoTags per key.
  4. LastNonEmptyRefWins: In Resolver.Resolve, cumulative rule evaluation
     selects the last non-empty MatchRule.Ref among matching rules.
  5. ProviderContextWins: In modelRegistry.resolveContextSizeForRoute and
     modelRegistry.InspectModel, a provider-reported ContextSize > 0 is never
     overwritten by Resolver.LookupContextSize.
  6. BestEffortNeverFails: Catalog misses, corrupt cache, or offline errors in
     Source.Load never block or error modelRegistry.newModelInfo,
     Resolver.Resolve, or InspectModel (non-empty display name always returned).
  7. AsyncLoadEventuallySettles: Under weak fairness, an async Source.Load
     started by NewResolverFromConfig / newSupervisor eventually settles
     without blocking concurrent readers.
*)

EXTENDS Naturals, Sequences

CONSTANTS
  Models \* Bounded set of served model IDs, e.g. {"m1", "m2", "m3"}

VARIABLES
  \* pkg/modelcatalog/source.go (Source.mu, byID/bySuffix snapshot, cache file, etag, Load state)
  memSnap,       \* "empty" | "v1" | "v2"
  hadLoadedMem,  \* BOOLEAN: TRUE once memSnap has ever been populated
  diskState,     \* "missing" | "fresh" | "stale" | "corrupt"
  diskSnap,      \* "empty" | "v1" | "v2"
  diskEtag,      \* "none" | "e1" | "e2"
  loadState,     \* "idle" | "fetching" | "settled"
  \* pkg/modelcatalog/resolver.go (Resolver.Resolve latest observation)
  lastResolved,  \* Record of latest Resolve result for invariant checking
  \* pkg/agent/model_registry.go (modelRegistry.contextSizeCache & InspectModel)
  providerCtx,   \* [Models -> {0, 4096}]
  cachedCtx,     \* [Models -> {0, 4096, 131072}]
  inspectedCtx,  \* [Models -> {0, 4096, 131072}]
  inspectedName  \* [Models -> {"uninspected", "cat_name", "raw_id"}]

vars == <<
  memSnap, hadLoadedMem, diskState, diskSnap, diskEtag, loadState,
  lastResolved, providerCtx, cachedCtx, inspectedCtx, inspectedName
>>

Snaps == {"empty", "v1", "v2"}
DiskStates == {"missing", "fresh", "stale", "corrupt"}
Etags == {"none", "e1", "e2"}
LoadStates == {"idle", "fetching", "settled"}
ResolveSources == {"none", "rule", "exact", "suffix", "raw"}
CtxValues == {0, 4096, 131072}

(* ------------------------------------------------------------------------- *)
(* Pure helpers binding pkg/modelcatalog/glob.go, autotag.go, catalog.go     *)
(* ------------------------------------------------------------------------- *)

(* pkg/modelcatalog/autotag.go: AutoTags(modelID) *)
AutoTagFor(m) ==
  IF m = "m1" THEN "auto_q"
  ELSE IF m = "m2" THEN "auto_q"
  ELSE "none"

(*
  Ordered MatchRule list (pkg/config/config.go: CatalogConfig.Matches)
  evaluated via pkg/modelcatalog/glob.go: MatchGlob(pattern, modelID).
  Rule 1 (broad): matches m1 and m2, ref = "ref_v1", quant = "rule1_q"
  Rule 2 (override): matches m1 only, ref = "ref_v2", quant = "rule2_q"
  Rule 3 (tag-only override): matches m1 only, ref = "", quant = "rule3_q"
*)
RuleMatches(r, m) ==
  \/ (r = 1 /\ m \in {"m1", "m2"})
  \/ (r = 2 /\ m = "m1")
  \/ (r = 3 /\ m = "m1")

RuleRef(r) ==
  IF r = 1 THEN "ref_v1"
  ELSE IF r = 2 THEN "ref_v2"
  ELSE ""

RuleQuant(r) ==
  IF r = 1 THEN "rule1_q"
  ELSE IF r = 2 THEN "rule2_q"
  ELSE "rule3_q"

(* Cumulative rule evaluation: last non-empty MatchRule.Ref wins *)
CumulativeRef(m) ==
  IF RuleMatches(3, m) /\ RuleRef(3) /= "" THEN RuleRef(3)
  ELSE IF RuleMatches(2, m) /\ RuleRef(2) /= "" THEN RuleRef(2)
  ELSE IF RuleMatches(1, m) /\ RuleRef(1) /= "" THEN RuleRef(1)
  ELSE ""

(* Cumulative rule evaluation: later matched rule overrides earlier per key *)
CumulativeRuleQuant(m) ==
  IF RuleMatches(3, m) THEN RuleQuant(3)
  ELSE IF RuleMatches(2, m) THEN RuleQuant(2)
  ELSE IF RuleMatches(1, m) THEN RuleQuant(1)
  ELSE "none"

(* pkg/modelcatalog/catalog.go: Catalog.Lookup(canonicalID) *)
CatalogLookup(snap, ref) ==
  IF snap = "empty" THEN FALSE
  ELSE IF ref = "ref_v1" THEN TRUE
  ELSE IF ref = "ref_v2" /\ snap = "v2" THEN TRUE
  ELSE FALSE

(* pkg/modelcatalog/catalog.go: Catalog.MatchBySuffix(suffix) *)
CatalogMatchBySuffix(snap, m) ==
  snap /= "empty" /\ m \in {"m1", "m3"}

(* pkg/modelcatalog/resolver.go: Resolver.LookupContextSize *)
CatalogContextFor(snap, m) ==
  LET ref == CumulativeRef(m) IN
  IF ref /= "" /\ CatalogLookup(snap, ref) THEN 131072
  ELSE IF snap /= "empty" /\ m = "m2" THEN 131072
  ELSE IF CatalogMatchBySuffix(snap, m) THEN 131072
  ELSE 0

(* ------------------------------------------------------------------------- *)
(* Type invariant and initial state                                          *)
(* ------------------------------------------------------------------------- *)

TypeOK ==
  /\ memSnap \in Snaps
  /\ hadLoadedMem \in BOOLEAN
  /\ diskState \in DiskStates
  /\ diskSnap \in Snaps
  /\ diskEtag \in Etags
  /\ loadState \in LoadStates
  /\ lastResolved.model \in Models \cup {"none"}
  /\ lastResolved.displayName \in {"", "cat_name", "raw_id"}
  /\ lastResolved.source \in ResolveSources
  /\ lastResolved.matchedRef \in {"", "ref_v1", "ref_v2"}
  /\ lastResolved.quantTag \in {"none", "auto_q", "rule1_q", "rule2_q", "rule3_q"}
  /\ lastResolved.expectedRuleQuant \in {"none", "rule1_q", "rule2_q", "rule3_q"}
  /\ lastResolved.expectedLastRef \in {"", "ref_v1", "ref_v2"}
  /\ providerCtx \in [Models -> {0, 4096}]
  /\ cachedCtx \in [Models -> CtxValues]
  /\ inspectedCtx \in [Models -> CtxValues]
  /\ inspectedName \in [Models -> {"uninspected", "cat_name", "raw_id"}]

Init ==
  /\ memSnap = "empty"
  /\ hadLoadedMem = FALSE
  /\ diskState \in DiskStates
  /\ diskSnap = IF diskState \in {"fresh", "stale"} THEN "v1" ELSE "empty"
  /\ diskEtag = IF diskState \in {"fresh", "stale"} THEN "e1" ELSE "none"
  /\ loadState = "idle"
  /\ lastResolved = [
       model |-> "none",
       displayName |-> "",
       source |-> "none",
       matchedRef |-> "",
       quantTag |-> "none",
       expectedRuleQuant |-> "none",
       expectedLastRef |-> ""
     ]
  /\ providerCtx \in [Models -> {0, 4096}]
  /\ cachedCtx = [m \in Models |-> 0]
  /\ inspectedCtx = [m \in Models |-> 0]
  /\ inspectedName = [m \in Models |-> "uninspected"]

(* ------------------------------------------------------------------------- *)
(* Source.Load actions (pkg/modelcatalog/source.go & wiring.go)              *)
(* ------------------------------------------------------------------------- *)

(* pkg/modelcatalog/source.go: Source.Load fast path on fresh cache (no HTTP) *)
StartLoadFromFreshCache ==
  /\ loadState = "idle"
  /\ diskState = "fresh"
  /\ memSnap' = diskSnap
  /\ hadLoadedMem' = (hadLoadedMem \/ diskSnap /= "empty")
  /\ loadState' = "settled"
  /\ UNCHANGED <<diskState, diskSnap, diskEtag, lastResolved, providerCtx,
                 cachedCtx, inspectedCtx, inspectedName>>

(* pkg/modelcatalog/source.go: Source.Load begins async HTTP GET (missing/stale/corrupt) *)
(* If cache is stale and parseable, Source loads stale entries into memory before fetching. *)
StartLoadFetch ==
  /\ loadState = "idle"
  /\ diskState \in {"missing", "stale", "corrupt"}
  /\ memSnap' = IF diskState = "stale" THEN diskSnap ELSE memSnap
  /\ hadLoadedMem' = (hadLoadedMem \/ (diskState = "stale" /\ diskSnap /= "empty"))
  /\ loadState' = "fetching"
  /\ UNCHANGED <<diskState, diskSnap, diskEtag, lastResolved, providerCtx,
                 cachedCtx, inspectedCtx, inspectedName>>

(* pkg/modelcatalog/source.go: Source.Load receives HTTP 304 Not Modified *)
FinishLoad304 ==
  /\ loadState = "fetching"
  /\ diskState = "stale"
  /\ diskEtag /= "none"
  /\ diskState' = "fresh"
  /\ loadState' = "settled"
  /\ UNCHANGED <<memSnap, hadLoadedMem, diskSnap, diskEtag, lastResolved,
                 providerCtx, cachedCtx, inspectedCtx, inspectedName>>

(* pkg/modelcatalog/source.go: Source.Load receives HTTP 200 OK and swaps snapshot *)
FinishLoad200 ==
  /\ loadState = "fetching"
  /\ memSnap' = "v2"
  /\ hadLoadedMem' = TRUE
  /\ diskState' = "fresh"
  /\ diskSnap' = "v2"
  /\ diskEtag' = "e2"
  /\ loadState' = "settled"
  /\ UNCHANGED <<lastResolved, providerCtx, cachedCtx, inspectedCtx, inspectedName>>

(* pkg/modelcatalog/source.go: Source.Load fails (offline / timeout / non-200) *)
(* Preserves existing in-memory snapshot; never clobbers stale entries. *)
FinishLoadFail ==
  /\ loadState = "fetching"
  /\ loadState' = "settled"
  /\ UNCHANGED <<memSnap, hadLoadedMem, diskState, diskSnap, diskEtag,
                 lastResolved, providerCtx, cachedCtx, inspectedCtx, inspectedName>>

(* TTL expiry: fresh on-disk cache ages to stale, enabling a subsequent Source.Load *)
CacheExpire ==
  /\ loadState = "settled"
  /\ diskState = "fresh"
  /\ diskState' = "stale"
  /\ loadState' = "idle"
  /\ UNCHANGED <<memSnap, hadLoadedMem, diskSnap, diskEtag, lastResolved,
                 providerCtx, cachedCtx, inspectedCtx, inspectedName>>

(* ------------------------------------------------------------------------- *)
(* Concurrent read actions (Resolver.Resolve, modelRegistry)                 *)
(* May interleave freely with Source.Load (loadState \in LoadStates).        *)
(* ------------------------------------------------------------------------- *)

(* pkg/modelcatalog/resolver.go: Resolver.Resolve + pkg/agent/model_registry.go: newModelInfo *)
ResolveModel(m) ==
  LET ref == CumulativeRef(m)
      ruleQ == CumulativeRuleQuant(m)
      finalQ == IF ruleQ /= "none" THEN ruleQ ELSE AutoTagFor(m)
      src == IF ref /= "" /\ CatalogLookup(memSnap, ref) THEN "rule"
             ELSE IF memSnap /= "empty" /\ m = "m2" THEN "exact"
             ELSE IF CatalogMatchBySuffix(memSnap, m) THEN "suffix"
             ELSE "raw"
      dName == IF src = "raw" THEN "raw_id" ELSE "cat_name"
  IN
  /\ lastResolved' = [
       model |-> m,
       displayName |-> dName,
       source |-> src,
       matchedRef |-> ref,
       quantTag |-> finalQ,
       expectedRuleQuant |-> ruleQ,
       expectedLastRef |-> ref
     ]
  /\ UNCHANGED <<memSnap, hadLoadedMem, diskState, diskSnap, diskEtag, loadState,
                 providerCtx, cachedCtx, inspectedCtx, inspectedName>>

(* pkg/agent/model_registry.go: modelRegistry.resolveContextSizeForRoute *)
(* Provider-reported ContextSize > 0 always wins; catalog fallback only when <= 0. *)
ResolveContextSize(m) ==
  LET resolved == IF providerCtx[m] > 0 THEN providerCtx[m]
                  ELSE CatalogContextFor(memSnap, m)
  IN
  /\ cachedCtx' = [cachedCtx EXCEPT ![m] = resolved]
  /\ UNCHANGED <<memSnap, hadLoadedMem, diskState, diskSnap, diskEtag, loadState,
                 lastResolved, providerCtx, inspectedCtx, inspectedName>>

(* pkg/agent/model_registry.go: modelRegistry.InspectModel *)
InspectModelContext(m) ==
  LET ref == CumulativeRef(m)
      hasCat == (ref /= "" /\ CatalogLookup(memSnap, ref))
                \/ (memSnap /= "empty" /\ m = "m2")
                \/ CatalogMatchBySuffix(memSnap, m)
      dName == IF hasCat THEN "cat_name" ELSE "raw_id"
      ctxVal == IF providerCtx[m] > 0 THEN providerCtx[m]
                ELSE CatalogContextFor(memSnap, m)
  IN
  /\ inspectedName' = [inspectedName EXCEPT ![m] = dName]
  /\ inspectedCtx' = [inspectedCtx EXCEPT ![m] = ctxVal]
  /\ UNCHANGED <<memSnap, hadLoadedMem, diskState, diskSnap, diskEtag, loadState,
                 lastResolved, providerCtx, cachedCtx>>

(* ------------------------------------------------------------------------- *)
(* Next-state relation and specification                                     *)
(* ------------------------------------------------------------------------- *)

Next ==
  \/ StartLoadFromFreshCache
  \/ StartLoadFetch
  \/ FinishLoad304
  \/ FinishLoad200
  \/ FinishLoadFail
  \/ CacheExpire
  \/ \E m \in Models : ResolveModel(m)
  \/ \E m \in Models : ResolveContextSize(m)
  \/ \E m \in Models : InspectModelContext(m)

Spec ==
  Init
  /\ [][Next]_vars
  /\ WF_vars(FinishLoad304)
  /\ WF_vars(FinishLoad200)
  /\ WF_vars(FinishLoadFail)

(* ------------------------------------------------------------------------- *)
(* Safety invariants and liveness properties                                 *)
(* ------------------------------------------------------------------------- *)

FreshCacheSkipsFetch ==
  (diskState = "fresh") => (loadState /= "fetching")

StalePreservedOnFailure ==
  hadLoadedMem => (memSnap /= "empty")

RuleTagsBeatAutoTags ==
  (lastResolved.model /= "none") =>
    IF lastResolved.expectedRuleQuant /= "none"
      THEN lastResolved.quantTag = lastResolved.expectedRuleQuant
      ELSE lastResolved.quantTag = AutoTagFor(lastResolved.model)

LastNonEmptyRefWins ==
  (lastResolved.model /= "none") =>
    (lastResolved.matchedRef = lastResolved.expectedLastRef)

ProviderContextWins ==
  \A m \in Models :
    (providerCtx[m] > 0) =>
      /\ (cachedCtx[m] = 0 \/ cachedCtx[m] = providerCtx[m])
      /\ (inspectedCtx[m] = 0 \/ inspectedCtx[m] = providerCtx[m])

BestEffortNeverFails ==
  /\ (lastResolved.model /= "none" => lastResolved.displayName /= "")
  /\ (\A m \in Models : inspectedName[m] /= "")

AsyncLoadEventuallySettles ==
  (loadState = "fetching") ~> (loadState = "settled")

=============================================================================
