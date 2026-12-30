# TLA+ Specifications

Formal specifications of important golemmus invariants. One module per
subject; keep them model-checkable with TLC.

Each spec is a pair of files with the same basename: `<Name>.tla` +
`<Name>.cfg`. Run `make test-specs` from the repository root (or
`bash scripts/test-specs.sh`) to model-check every complete pair;
incomplete pairs fail so nothing is silently skipped.

## Index

| Spec | Subject | Related docs |
| --- | --- | --- |
| `QueueStateMachine.tla` | Instruction queue state machine (states, transitions, scheduler rules) | `docs/decisions/012-queue-state-machine.md`, `docs/plans/2026-12-16.001-queue-design-and-plan.md` (in the parent repository) |
| `TurnRunner.tla` | `turnRunner` loop, opportunistic session pause (`active` -> `pausing` -> `paused`) with Checkpoints CP1/CP2/CP3, subagent subtree pause, hub `turnHook`, and sleep-safe DB lease renewal | `docs/plans/2026-12-17.001-opportunistic-session-pause-and-tla-spec-plan.md` (in the parent repository) |
| `SessionAttachLifecycle.tla` | Hub session attach lifecycle, atomic journal attach snapshot, event replay, and TUI `Receiving` / `sandboxInitiating` convergence | `docs/plans/2026-12-22.001-fix-attach-receiving-stuck-and-tla-spec-plan.md` (in the parent repository) |
| `TUIHubDispatch.tla` | TUI–Hub prioritized wire framing, non-blocking FIFO notification bridge (`teaMsgDispatcher`), async `tea.Cmd` RPC dispatch, and AB-BA deadlock freedom | `docs/plans/2026-12-22.009-fix-tui-hub-dispatch-deadlock-and-tla-spec-plan.md` (in the parent repository) |
| `TUIMainBufferStream.tla` | Single-reader coalescing event consumer (`waitForAgentEventStream` + `agentEventBatchMsg`) and incremental main-buffer scrollback flushing & alt-screen rewrite | `docs/plans/2026-12-23.001-tui-streaming-performance-plan.md` (in the parent repository) |
| `WebDevicePairing.tla` | Web client Option 1 single-use pairing codes, Option 2 bounded pending approval requests & stream upgrade, and per-device token revocation disconnecting live connections | `docs/plans/2026-12-28.001-web-pairing-device-tokens-and-auto-reconnect-plan.md` (in the parent repository) |
| `WebClientReconnect.tla` | Browser auto-reconnect backoff controller, hidden-tab retry pause, tab-wake liveness ping recovery for half-open sockets, and reload auto-reattach | `docs/plans/2026-12-28.001-web-pairing-device-tokens-and-auto-reconnect-plan.md` (in the parent repository) |
| `MultiClientSessionControl.tla` | Multi-client Co-Driver shared session control: cold-restore serialization, cooldown safety, serialized concurrent `send` with busy-race queue diversion, sequenced `EventKindUserPrompt` convergence & optimistic rollback, and caller-scoped `EventKindSelection` isolation | `docs/plans/2026-12-23.005-multi-client-shared-session-control-plan.md` (in the parent repository) |
| `ModelCatalog.tla` | Model catalog cache & ETag revalidation (`Source.Load`), ordered cumulative rule resolution & auto-tagging (`Resolver.Resolve`), provider-wins context-size fallback (`modelRegistry`), and non-blocking async startup wiring | `docs/plans/2026-12-06.002-model-catalog-plan.md`, `docs/decisions/009-model-catalog.md` (in the parent repository) |
| `ToolSearch.tla` | Lazy tool loading (`off`/`auto`/`always`), deterministic KV-cache-friendly `InfoForContext` ordering, BM25/regex/direct-select `tool_search`, `CanUseTool` security isolation, direct-call auto-activation, `RestoreHistory` rehydration, and dynamic MCP tool sync with default deferral & per-server `always_load` promotion | `docs/plans/2026-12-29.002-lazy-tool-loading-and-tool-search-plan.md`, `docs/plans/2026-12-30.003-mcp-support-and-tla-spec-plan.md` (in the parent repository) |
| `MCPManager.tla` | MCP client manager per-server fault-isolated lifecycle, monotonic connection generation epochs, stale `tools/list` rejection, `CanUseTool` security gating, and clean shutdown termination | `docs/plans/2026-12-30.003-mcp-support-and-tla-spec-plan.md` (in the parent repository) |

## `QueueStateMachine.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `state`, `attempts`, `paused`, `doingItem` | `pkg/hub/queue.go` (`Queue`, `QueueItem`) |
| `ActionRemove`, `ActionPause`, `ActionUnpause` | `pkg/hub/queue.go` (`Queue.Remove`, `Queue.SetPaused`) |
| `ActionManualSend`, `ActionAutoAdvance`, `ActionPark` | `pkg/hub/queue.go` (`Queue.MarkSending`, `Queue.MarkSendingAuto`, `Queue.ExhaustedTodo`, `Queue.ParkTodo`), `pkg/hub/hook.go` (`turnHook.autoAdvanceOrNotice`) |
| `ActionCancelDemote`, `ActionBranchOutPendingUser`, `ActionBranchOutDone`, `ActionReplyReset` | `pkg/hub/queue.go` (`Queue.DemoteDoingToTodo`, `Queue.DemoteDoingToTodoOnError`, `Queue.DemoteDoingItem`, `Queue.MarkPendingUser`, `Queue.MarkDone`, `Queue.ResetPendingUserOnReply`), `pkg/hub/hook.go` (`turnHook.onTurnIdle`, `turnHook.fireBranchOut`) |
| `ActionRewindDemote`, `ActionRewindRevertDone` | `pkg/hub/queue.go` (`Queue.RewindUndo`, `Queue.RewindUndoTurns`), `pkg/hub/rewind.go` (`Hub.handleRewindExecute`) |
| `TypeOK`, `OneDoing`, `CapHolds` | `pkg/hub/queue_test.go`, `pkg/hub/hook_test.go` |

## `TurnRunner.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `turnPhase`, `sessMessages`, `CP1*`, `CP2*`, `Stream*`, `ExecuteOneTool` | `pkg/agent/turn_runner.go` (`turnRunner.RunTurnWithOutcome`) |
| `opActive`, `cancelRequested`, `RequestCancel` | `pkg/agent/operation_gate.go` (`operationGate`) |
| `pauseState`, `unpauseIssued`, `RequestPause`, `IssueUnpause`, `CompleteUnpause`, `SettlePaused` | `pkg/agent/pause.go` (`PauseState`, `pauseController`), `pkg/tool/pause.go` (`PauseScope`) |
| `stallCheckActive`, `StartStallCheck`, `FinishStallCheck` | `pkg/agent/stall.go` (`toolStallChecker`) |
| `participantState`, `ParticipantJoin`, `ParticipantDrain`, `ParticipantPause`, `ParticipantLeave`, `bufferedWakeup`, `DrainBufferedWakeup` | `pkg/tool/pause.go` (`PauseScope`, `PauseParticipant`, `WithPauseScope`, `PauseScopeFrom`), `pkg/agent/agent.go`, `pkg/agent/subagent.go` |
| `hookPending`, `hookActive`, `hookDeferred`, `HookStart`, `HookDeferWhilePaused`, `HookFinish` | `pkg/hub/hook.go` (`turnHook`) |
| `sleeping`, `leaseOwner`, `leaseExpired`, `outsiderStole`, `lostLease`, `LaptopSleep`, `LaptopWake`, `OutsiderStealLease` | `pkg/db/session.go` (`RenewConversationSessionLease`), `pkg/hub/persistence.go` (`coordinator`) |

## `SessionAttachLifecycle.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `turnRunning`, `sandboxStarting`, `journalSeq`, `journalEvent`, `StartTurn`, `EndTurn`, `StartSandbox`, `FinishSandbox` | `pkg/hub/journal.go` (`journal.append`, `activeTurnID`, `sandboxInitiating`, `sandboxInitID`) |
| `bgWork`, `PublicState`, `StartBgWork`, `FinishBgWork` | `pkg/hub/supervisor.go` (`Runtime.hasActiveWork`, `computePublicState`) |
| `ClientAttach` | `pkg/hub/journal.go` (`journal.attachSnapshot`), `pkg/hub/hub.go` (`handleSessionsCreate`, `handleSessionsAttach`, `handleSessionsTakeover`, `prepareColdAttach`, `handleSessionsView`), `pkg/ui/tui/session_browser_flow.go` (`BasicStateModel.applyAttachedSession`), `cmd/golemmus/main.go` (`SetInitialAttach`) |
| `ClientReplayEvent`, `clientSeq`, `clientReceiving`, `clientHasTurnID`, `clientSandboxInit` | `pkg/hub/journal.go` (`journal.subscribe`), `pkg/ui/tui/remote_client.go` (`WatchSession` synchronous `lastSeq` reset + terminal overflow protection), `pkg/ui/tui/session_update.go` (`GlobalState.Update` `agentEventMsg`) |
| `ClientSubscribeGapReconcile`, `JournalWindow`, `OldestBufferedSeq`, `HasEvictionGap` | `pkg/hub/hub.go` (`handleSubscribe`), `pkg/ui/tui/session_browser_flow.go` (`watchSessionCmd`, `handleWatchSessionResult`), `pkg/ui/tui/session_update.go` (`InitCommands` initial subscribe gap) |
| `ClientReceiveSessionState`, `clientPublicState` | `pkg/hub/supervisor.go` (`notifyRuntimeState`), `pkg/ui/tui/session_update.go` (`GlobalState.Update` `hubSessionStateMsg` with `ActiveTurnID == ""` guard) |
| `NoPhantomWaitingForModel`, `ReceivingHasLiveOrPendingEnd`, `SandboxInitConverges` | `pkg/ui/tui/basic_state_model.go` (`updateTurnStatus`), `pkg/ui/tui/session_browser_flow.go` (`applyAttachedSession`) |

## `TUIHubDispatch.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `hubRespQ`, `hubNotifQ`, `ServeWriterResp`, `ServeWriterNotif` | `pkg/hub/connection.go` (`conn.serveWriter`, `respQueue`, `queue`) |
| `HubHandleSessionsCreate` | `pkg/hub/hub.go` (`Hub.handleSessionsCreate`) |
| `wireFrames`, `ReadWireFrame`, `readerState`, `rpcInFlight`, `rpcRespReady` | `pkg/ui/tui/remote_client.go` (`RemoteAgentClient.readFrames`, `dispatchNotification`, `Commands`) |
| `notifBridgeQ`, `DispatcherDeliver`, `DispatcherDropOnClose` | `pkg/ui/tui/hub_dispatch.go` (`teaMsgDispatcher`, `Enqueue`, `run`, `Close`), `pkg/ui/tui/basic_state_model.go` (`RunWithHub`) |
| `StartDirSwitch`, `CompleteDirSwitch`, `dirSwitchDone` | `pkg/ui/tui/dir_browser_flow.go` (`selectDirBrowserDirectory`, `completeDirBrowserSwitch`), `pkg/ui/tui/basic_state_model.go` (`syncAgentCommandsCmd`, `agentCommandsLoadedMsg`) |
| `TriggerCtrlB`, `FinishAsyncRPC` | `pkg/ui/tui/basic_state_model.go` (`BasicStateModel.Update` async `Ctrl+B` `BackgroundSubagents`/`BackgroundBash` and `agentCommandsLoadedMsg`) |
| `NoEventLoopBlockedOnRPC`, `NoReaderBlockedOnUI`, `NotifFIFOOrder` | `pkg/ui/tui/hub_dispatch_test.go`, `pkg/ui/tui/basic_state_model.go`, `pkg/ui/tui/dir_browser_flow.go` |

## `TUIMainBufferStream.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `evChan`, `ReaderTakeBatch`, `MaxBatch`, `pendingBatch`, `pendingBatchClosed` | `pkg/ui/tui/basic_state_model.go` (`waitForAgentEventStream`, `isCoalescableStreamDelta`, `maxAgentEventBatchSize`, `agentEventBatchMsg`) |
| `UpdateApplyBatch`, `readerCount`, `appliedEvents` | `pkg/ui/tui/session_update.go` (`GlobalState.Update`, `handleAgentEvent`, `waitForNextEvent`) |
| `FlushScrollback`, `ReadyToFlush`, `flushedKeys`, `printedScrollback` | `pkg/ui/tui/main_buffer_scrollback.go` (`flushFinalizedScrollbackCmd`), `pkg/ui/tui/component/transcript_renderer.go` (`FlushFinalizedMainBufferBlocks`) |
| `EnterAltScreen`, `ExitAltScreen`, `RequestRewrite`, `ExecutePendingClear`, `inAltScreen`, `pendingClear` | `pkg/ui/tui/main_buffer_scrollback.go` (`rewriteMainBufferCmd`, `flushFinalizedScrollbackCmd`), `pkg/ui/tui/full_screen_output_state_model.go` (`exitFocusModeToBasic`) |
| `SingleReaderInvariant`, `FIFOOrderInvariant`, `NoDuplicateScrollbackBlock`, `ScrollbackOnlyFinalizedAndOrdered`, `NoFlushWhileInAltScreen`, `EventuallyFlushed` | `pkg/ui/tui/streaming_perf_test.go`, `pkg/ui/tui/component/transcript_renderer_test.go` |

## `WebDevicePairing.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `codeState`, `codeRedeemCount`, `CreateCode`, `ExpireCode`, `RedeemCode`, `RedeemCodeFail` | `pkg/hub/pairing.go` (`PairingManager.CreatePairingCode`, `PairingManager.RedeemPairingCode`) |
| `reqStatus`, `PendingStreams`, `MaxPending`, `SubmitPairRequest`, `ApprovePairRequest`, `DenyPairRequest`, `ExpirePairRequest`, `CancelPairRequest` | `pkg/hub/pairing.go` (`PairingManager.SubmitApprovalRequest`, `ApprovePairingRequest`, `DenyPairingRequest`, `MaxPendingApprovalRequests`) |
| `UpgradeApprovedStream`, `streamState`, `streamDevice` | `pkg/hub/server.go` (`Daemon.authenticatePairRequest`, `handoffReader`, `ServeStream`) |
| `deviceState`, `AuthWithDeviceToken`, `AuthWithRevokedDeviceFail`, `RevokeDevice` | `pkg/db/device_token.go` (`PairedDevice`, `LookupActivePairedDeviceByHash`, `RevokePairedDevice`), `pkg/hub/server.go` (`HubAuthenticator`), `pkg/hub/pairing_rpc.go` (`handleDevicesRevoke`), `pkg/hub/hub.go` (`disconnectDevice`) |
| `SingleUsePairingCode`, `NoAuthWithExpiredOrUsedCode`, `PendingCapRespected`, `NoUnapprovedUpgrade`, `RevokedDeviceDisconnected`, `NoAuthWithRevokedDevice`, `PendingEventuallyResolves` | `pkg/hub/pairing_test.go` |

## `WebClientReconnect.tla` <-> TypeScript Correspondence

| TLA+ Symbol | TypeScript File & Symbol |
| --- | --- |
| `tabVis`, `TabHide`, `TabWake`, `wakeProbeNeeded`, `WakePingSucceed`, `WakePingFailForceClose` | `web/src/App.tsx` (`visibilitychange` / `pageshow` / `online` wake liveness probe `measurePingRTT(3000)` + forced reconnect close) |
| `clientState`, `ReconnectSucceed`, `ReconnectTransientFail`, `ReconnectPermanentFail`, `NoRetryWhileHidden` | `web/src/lib/reconnect.ts` (`ReconnectController`, `isPermanentDisconnectError`, `isAuthRejectionError`) |
| `savedToken`, `lastActiveHub`, `savedSession`, `MountAutoConnectSucceed`, `MountAutoConnectPermanentFail` | `web/src/storage/hubs.ts` (`loadLastActiveHubId`, `saveLastActiveHubId`, `updateHubLastSession`, `loadHubToken`, `clearHubToken`), `web/src/App.tsx` (mount auto-connect & `finishAttach`) |
| `ManualDisconnect`, `ManualDisconnectStaysDisconnected`, `ReconnectingPreservesSession`, `HalfOpenEventuallyRecovered`, `ReloadEventuallyReattaches` | `web/src/App.tsx` (`handleDisconnect`, `onClose` -> `"reconnecting"`), `web/src/lib/reconnect.test.ts`, `web/src/pairing_reconnect.test.tsx` |

## `MultiClientSessionControl.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `runtimeLive`, `restoring`, `restoreOwner`, `controllers`, `viewers`, `ColdAttach`, `CommitRestore`, `LiveAttachController`, `TakeoverController`, `AttachViewer` | `pkg/hub/supervisor.go` (`Runtime.controllers`, `isRestoring`, `attachSession`, `takeoverSession`, `viewSession`, `finishRestore`), `pkg/hub/restore.go` (`handleRestoreCommit`) |
| `cooldownArmed`, `bgWork`, `ClientDetach`, `ExpireCooldown`, `StartBgWork`, `FinishBgWork` | `pkg/hub/supervisor.go` (`detachConnection`, `connClosed`, `reconcileRuntime`, `expireCooldown`, `cancelCooldownLocked`) |
| `ClientStartSend`, `HubHandleSend`, `ClientReceiveSendAccepted`, `ClientReceiveSendQueued`, `EndTurn`, `committedPrompts`, `queuedPrompts` | `pkg/hub/hub.go` (`Runtime.sendMu`, `handleSend`, `hasActiveMainTurn`, `OfferPromptToQueueWithAuthor`, `EmitUserPrompt`), `pkg/ui/tui/session_update.go` (`submitPrompt`, `agentSendResultMsg{queued: true}`) |
| `ClientReplayEvent`, `ClientSubscribeGapReconcile`, `clientPrompts`, `clientReceiving`, `clientActiveTurn` | `pkg/hub/hub.go` (`handleSubscribe`), `pkg/ui/tui/session_update.go` (`handleAgentEvent` `EventKindUserPrompt` idempotency, tail reordering, and hub-authoritative `ActiveTurnID` adoption) |
| `cmdOwner`, `selDeliveredTo`, `hubModel`, `clientModel`, `ClientRequestSelection`, `HubDeliverSelection`, `ClientSelectModel` | `pkg/hub/hub.go` (`commandOwners`, `registerCommandOwner`, `takeCommandOwner`, `clearCommandOwner`, `Runtime.record` `EventKindSelection` with `owner.attachesTo(rt)` guard, `EventKindModelState` journal broadcast) |
| `SingleColdRestore`, `CooldownSafety`, `NoDualActiveTurn`, `PromptAndReceivingConvergence`, `SelectionCallerIsolation`, `InFlightSendEventuallyResolves`, `AttachedClientsEventuallyCatchUp` | `pkg/hub/multi_client_test.go`, `pkg/ui/tui/multi_user_tui_test.go` |

## `ModelCatalog.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `memSnap`, `CatalogLookup`, `CatalogMatchBySuffix` | `pkg/modelcatalog/catalog.go` (`Catalog` interface: `Lookup`, `MatchBySuffix`; `Entry` struct) |
| `diskState`, `diskSnap`, `diskEtag`, `loadState`, `StartLoadFromFreshCache`, `StartLoadFetch`, `FinishLoad304`, `FinishLoad200`, `FinishLoadFail`, `CacheExpire` | `pkg/modelcatalog/source.go` (`Source` struct: `Load`, `Lookup`, `MatchBySuffix`, `mu sync.RWMutex`, `etag`, `fetchedAt`) |
| `RuleMatches`, `AutoTagFor` | `pkg/modelcatalog/glob.go` (`MatchGlob`), `pkg/modelcatalog/autotag.go` (`AutoTags`) |
| `CumulativeRef`, `CumulativeRuleQuant`, `CatalogContextFor`, `ResolveModel`, `lastResolved` | `pkg/modelcatalog/resolver.go` (`Resolver` struct: `Resolve`, `LookupContextSize`, `normalize`) |
| `providerCtx`, `cachedCtx`, `inspectedCtx`, `inspectedName`, `ResolveContextSize`, `InspectModelContext` | `pkg/agent/model_registry.go` (`modelRegistry` struct: `SetModelResolver`, `newModelInfo`, `resolveContextSizeForRoute`, `InspectModel`, `contextSizeCache`) |
| Non-blocking interleaved `StartLoadFetch` + `ResolveModel` / `ResolveContextSize` / `InspectModelContext` | `pkg/modelcatalog/wiring.go` (`NewResolverFromConfig`), `pkg/hub/supervisor.go` (`newSupervisor`, `supervisor.newAgent`) |
| `FreshCacheSkipsFetch`, `StalePreservedOnFailure`, `RuleTagsBeatAutoTags`, `LastNonEmptyRefWins`, `ProviderContextWins`, `BestEffortNeverFails`, `AsyncLoadEventuallySettles` | `pkg/modelcatalog/source_test.go`, `pkg/modelcatalog/resolver_test.go`, `pkg/agent/model_registry_test.go`, `pkg/modelcatalog/wiring_test.go` |

## `ToolSearch.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `registered`, `deferred`, `permitted` | `pkg/tool/tool.go` (`Registry`, `ToolMeta`, `RegisterWithOptions`, `SetDeferred`, `CanUseTool`) |
| `mcpAlwaysLoad`, `DynamicMCPToolSyncAdd`, `DynamicMCPToolSyncRemove` | `pkg/config/config.go` (`MCPServerConfig.AlwaysLoad`), `pkg/tool/tool.go` (`Registry.RegisterWithOptions`, `Registry.UnregisterBySource`, `Registry.ApplyDeferralPolicy`), `pkg/agent/agent.go` (`configureLazyLoading`, `SyncMCPTools`) |
| `lazyMode`, `aboveThreshold`, `autoEvaluated`, `lazyActive`, `EvalAutoThreshold` | `pkg/config/config.go` (`ToolsConfig`, `LazyLoadConfig`, `LazyLoadPolicy`, `Config.LazyLoadPolicy`), `pkg/agent/turn_runner.go` (`turnRunner.resolveLazyMode`) |
| `loadedOrder`, `ActiveTools`, `ActiveToolsFor`, `SearchToolIncluded` | `pkg/tool/tool.go` (`Registry.loaded`, `Registry.loadedOrder`, `Registry.InfoForContext`, `Registry.DeferredNamesForContext`) |
| `SearchBM25`, `SearchRegex`, `DirectSelect` | `pkg/tool/search.go` (`SearchBM25`, `SearchRegex`, `ParseDirectSelect`), `pkg/tool/tool_search.go` (`ToolSearchTool`, `ToolSearchTool.Use`) |
| `DirectCallAutoActivate` | `pkg/tool/tool.go` (`Registry.UseWithOutcome`, `Registry.Activate`) |
| `RestoreFromHistory` | `pkg/agent/agent.go` (`Agent.RestoreHistory`, `rehydrateLoadedTools`) |
| `SecurityIsolation`, `PrefixStability`, `PrefixStabilityAcrossMCPSync`, `DefaultMCPDeferred`, `NoDuplicateActiveTools`, `SearchToolPresenceInvariant`, `LoadedSubsetOfDeferredAndPermitted` | `pkg/tool/tool_test.go`, `pkg/tool/search_test.go`, `pkg/tool/tool_search_test.go`, `pkg/agent/tool_search_test.go`, `pkg/agent/mcp_test.go` |

## `MCPManager.tla` <-> Go Correspondence

| TLA+ Symbol | Go File & Symbol |
| --- | --- |
| `managerClosed`, `serverState`, `serverGen`, `serverTools`, `serverToolGen`, `pendingRefresh` | `pkg/mcp/manager.go` (`Manager`, `mu sync.RWMutex`, per-server `serverEntry`, `generation` epoch) |
| `StartConnect`, `ConnectSucceed`, `ConnectFail`, `DisconnectServer` | `pkg/mcp/manager.go` (`Manager.Start`, `connectServer`), `pkg/mcp/transport.go` (`Connector.Connect`, `SDKConnector`, `Session`) |
| `TriggerRefresh`, `ApplyRefresh`, `DiscardStaleRefresh` | `pkg/mcp/transport.go` (`ToolListChangedHandler`, `Session.ListTools`), `pkg/mcp/manager.go` (`Manager.refreshTools`, `applyRefresh`) |
| `Reconnect` | `pkg/mcp/manager.go` (`Manager.Reconnect`), `pkg/hub/mcp_rpc.go` (`Hub.handleMCPReconnect`) |
| `permitted`, `StartCall`, `FinishCall` | `pkg/tool/security.go` (`CanUseTool`, `"mcp"` action group, `mcp__<server>__*` glob rules), `pkg/mcp/adapter.go` (`ToolAdapter.Use`), `pkg/mcp/manager.go` (`Manager.CallTool`) |
| `CloseManager`, `CloseServer` | `pkg/mcp/manager.go` (`Manager.Close`), `pkg/hub/hub.go` (`Hub.Close`), `pkg/hub/supervisor.go` (`supervisor.mcpManager`, `closeMCPManager`) |
| `TypeOK`, `FaultIsolation`, `NoStaleGenerationOverwrite`, `NoCallDispatchedWhenClosedOrDenied`, `ShutdownTerminatesAll`, `InFlightCallsEventuallyFinish` | `pkg/mcp/manager_test.go`, `pkg/mcp/adapter_test.go`, `pkg/hub/mcp_test.go` |

## Running TLC locally

`make test-specs` downloads the toolchain (tla2tools.jar and
CommunityModules) into the gitignored `temp/tla2tools/` on first run.
To run TLC manually with an installed `tlc` binary:

```sh
tlc -workers auto -cleanup -config docs/specs/TurnRunner.cfg docs/specs/TurnRunner.tla
tlc -workers auto -cleanup -config docs/specs/QueueStateMachine.cfg docs/specs/QueueStateMachine.tla
```

Or using the cached jars:

```sh
java -cp "temp/tla2tools/tla2tools.jar:temp/tla2tools/CommunityModules.jar:temp/tla2tools/CommunityModules-deps.jar" \
    tlc2.TLC -config QueueStateMachine.cfg QueueStateMachine.tla
```

Expected result for the current spec: TLC exhaustively explores the state
space and reports **"No error has been found"** for `Invariant`
(`TypeOK /\ OneDoing /\ CapHolds`).

## Spec maintenance rules

- The module name in a `.tla` file must match its filename, and the
  `.cfg` must share the same basename as the spec pair.
- `EXTENDS Naturals` (not `Nat`) and ASCII comparison operators (`<=`,
  `>=`, `<`) are what the bundled SANY accepts; avoid `\ge`-style named
  operators.
- If the invariant theorem ever fails, fix the Go implementation to match
  the spec — do not relax the spec.
- Keep configs small: two items and `MaxAutoAttempts = 2` is enough to
  explore every transition and the auto-advance cap.

## Candidate future specs

- Turn-end hook scheduling: interaction of reply-reset, branch-out and
  auto-advance with concurrent user input (the user-input-supremacy rule).
- Rewind + queue interaction: demotion rules against the timeline.