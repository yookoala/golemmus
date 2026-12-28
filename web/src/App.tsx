import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import type { TransportDiagnostics, WireTransport } from "./wire/transport";
import { defaultWebSocketURL, WebSocketTransport } from "./wire/ws_transport";
import { WebRTCTransport } from "./wire/webrtc_transport";
import { ProtocolMismatchError, WireClient } from "./wire/client";
import type {
  BashJobState,
  ContextUsageSnapshot,
  EventFrame,
  ExecutorsListResult,
  ImportedSessionRecord,
  ModelDetails,
  ModelState,
  PairChallengeParams,
  RewindTimelineResult,
  SandboxStartParams,
  SelectionOption,
  SelectionRequest,
  SessionParticipant,
  SessionRole,
  SessionRuntimeInfo,
  SessionsAttachResult,
  SessionsExportParams,
  SkillInspectionEntry,
  SubagentSummary,
  TranscriptItem,
} from "./wire/types";
import {
  clearHubToken,
  deleteHubProfile,
  findSavedHubByEndpoint,
  loadHubToken,
  loadLastActiveHubId,
  loadSavedHubs,
  saveHubProfile,
  saveHubToken,
  saveLastActiveHubId,
  updateHubLastSession,
  type SavedHubProfile,
} from "./storage/hubs";
import { extractAndScrubPairingFragment } from "./lib/auth_fragment";
import {
  isAuthRejectionError,
  isPermanentDisconnectError,
  ReconnectController,
} from "./lib/reconnect";
import {
  applyEventToTranscript,
  applyQueueNoticeToTranscript,
  applyQueuePromptToTranscript,
} from "./lib/transcript_reducer";
import { ConnectView, type ConnectSubmitPayload } from "./components/ConnectView";
import { SessionSidebar } from "./components/SessionSidebar";
import { TranscriptView } from "./components/TranscriptView";
import { Composer } from "./components/Composer";
import { ModelSelectorModal } from "./components/ModelSelectorModal";
import { ContextPanelModal } from "./components/ContextPanelModal";
import { SubagentsModal } from "./components/SubagentsModal";
import { BashJobsModal } from "./components/BashJobsModal";
import { RewindModal } from "./components/RewindModal";
import { ExecutorsModal } from "./components/ExecutorsModal";
import { SessionIOModal } from "./components/SessionIOModal";
import { QueueStrip } from "./components/QueueStrip";
import { QueueModal } from "./components/QueueModal";
import type { QueueItemView } from "./wire/types";

export interface AppProps {
  connectTransport?: (url?: string) => Promise<WireTransport>;
}

const defaultConnectTransport = (url?: string): Promise<WireTransport> =>
  WebSocketTransport.connect(url);

type ConnectionState = "disconnected" | "connecting" | "connected" | "reconnecting";

function detectDeviceName(): string {
  if (typeof navigator === "undefined" || !navigator.userAgent) {
    return "Web Browser";
  }
  const ua = navigator.userAgent;
  let browser = "Browser";
  if (ua.includes("Firefox/")) browser = "Firefox";
  else if (ua.includes("Edg/")) browser = "Edge";
  else if (ua.includes("Chrome/")) browser = "Chrome";
  else if (ua.includes("Safari/")) browser = "Safari";

  let os = "";
  if (ua.includes("Android")) os = "Android";
  else if (ua.includes("iPhone") || ua.includes("iPad")) os = "iOS";
  else if (ua.includes("Mac OS X")) os = "macOS";
  else if (ua.includes("Windows")) os = "Windows";
  else if (ua.includes("Linux")) os = "Linux";

  return os ? `${browser} on ${os}` : browser;
}

export function App({ connectTransport = defaultConnectTransport }: AppProps) {
  const clientRef = useRef<WireClient | null>(null);
  const activeSessionRef = useRef<string | null>(null);
  const activeProfileRef = useRef<SavedHubProfile | null>(null);
  const lastConnectPayloadRef = useRef<ConnectSubmitPayload | null>(null);
  const manualDisconnectRef = useRef<boolean>(false);
  const forceReconnectCloseRef = useRef<boolean>(false);
  const pairAbortRef = useRef<AbortController | null>(null);
  const reconnectCtrlRef = useRef<ReconnectController | null>(null);
  const connectionStateRef = useRef<ConnectionState>("disconnected");
  const wakeProbeInFlightRef = useRef<boolean>(false);
  const consecutivePingFailuresRef = useRef<number>(0);
  const streamStartRef = useRef<number | null>(null);
  const streamCharsRef = useRef<number>(0);
  const hubSpeedStatsActiveRef = useRef<boolean>(false);

  const [pairing] = useState(() => extractAndScrubPairingFragment());
  const [targetUrl] = useState<string>(() => defaultWebSocketURL());
  const [savedHubs, setSavedHubs] = useState<SavedHubProfile[]>(() => loadSavedHubs());
  const [diag, setDiag] = useState<TransportDiagnostics | null>(null);
  const [pingRttMs, setPingRttMs] = useState<number | null>(null);

  const [subagentsOpen, setSubagentsOpen] = useState(false);
  const [subagentsLoading, setSubagentsLoading] = useState(false);
  const [subagents, setSubagents] = useState<SubagentSummary[]>([]);

  const [bashOpen, setBashOpen] = useState(false);
  const [bashLoading, setBashLoading] = useState(false);
  const [bashJobs, setBashJobs] = useState<BashJobState[]>([]);

  const [rewindOpen, setRewindOpen] = useState(false);
  const [rewindLoading, setRewindLoading] = useState(false);
  const [rewindTimeline, setRewindTimeline] = useState<RewindTimelineResult | null>(null);

  const [executorsOpen, setExecutorsOpen] = useState(false);
  const [executorsLoading, setExecutorsLoading] = useState(false);
  const [executorsData, setExecutorsData] = useState<ExecutorsListResult | null>(null);

  const [queuePaused, setQueuePaused] = useState(true);
  const [queueItems, setQueueItems] = useState<QueueItemView[]>([]);
  const [queueOpen, setQueueOpen] = useState(false);
  const [sessionSkills, setSessionSkills] = useState<SkillInspectionEntry[]>([]);
  const [participants, setParticipants] = useState<SessionParticipant[]>([]);

  const [sessionIOOpen, setSessionIOOpen] = useState(false);
  const [connectionState, setConnectionState] = useState<ConnectionState>("disconnected");
  const setConnState = useCallback((next: ConnectionState) => {
    connectionStateRef.current = next;
    setConnectionState(next);
  }, []);
  const connected = connectionState === "connected";
  const connecting = connectionState === "connecting";
  const reconnecting = connectionState === "reconnecting";
  const [connectStatus, setConnectStatus] = useState<string | null>(null);
  const [pendingChallenge, setPendingChallenge] = useState<PairChallengeParams | null>(null);
  const [authError, setAuthError] = useState<string | null>(null);
  const [protocolMismatch, setProtocolMismatch] = useState<string | null>(null);
  const [statusBanner, setStatusBanner] = useState<string | null>(null);

  const [sessions, setSessions] = useState<SessionRuntimeInfo[]>([]);
  const [directories, setDirectories] = useState<string[]>([]);
  const [selectedDirectory, setSelectedDirectory] = useState("");
  const [allDirectories, setAllDirectories] = useState(true);
  const [sidebarOpen, setSidebarOpen] = useState(false);

  const [activeSessionId, setActiveSessionId] = useState<string | null>(null);
  const [activeRole, setActiveRole] = useState<SessionRole>("");
  const [takingOver, setTakingOver] = useState(false);
  const [items, setItems] = useState<TranscriptItem[]>([]);
  const [oldestItemId, setOldestItemId] = useState<string | undefined>(undefined);
  const [hasMore, setHasMore] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);

  const [isRunning, setIsRunning] = useState(false);
  const [pauseState, setPauseState] = useState<"active" | "pausing" | "paused">("active");
  const [pauseBlockers, setPauseBlockers] = useState<string[]>([]);
  const [phase, setPhase] = useState("");
  const [elapsedSec, setElapsedSec] = useState(0);
  const [tokensPerSec, setTokensPerSec] = useState(0);
  const [activeModel, setActiveModel] = useState<ModelState | null>(null);

  const [modelsOpen, setModelsOpen] = useState(false);
  const [modelsLoading, setModelsLoading] = useState(false);
  const [modelSelection, setModelSelection] = useState<SelectionRequest | null>(null);

  const [contextOpen, setContextOpen] = useState(false);
  const [contextLoading, setContextLoading] = useState(false);
  const [contextUsage, setContextUsage] = useState<ContextUsageSnapshot | null>(null);

  useEffect(() => {
    activeSessionRef.current = activeSessionId;
  }, [activeSessionId]);

  useEffect(() => {
    connectionStateRef.current = connectionState;
  }, [connectionState]);

  useEffect(() => {
    if (!isRunning) {
      streamStartRef.current = null;
      hubSpeedStatsActiveRef.current = false;
      setTokensPerSec(0);
      return;
    }
    if (streamStartRef.current === null) {
      streamStartRef.current = Date.now();
      streamCharsRef.current = 0;
    }
    const timer = setInterval(() => {
      if (streamStartRef.current !== null) {
        const secs = Math.max(0.1, (Date.now() - streamStartRef.current) / 1000);
        setElapsedSec(secs);
        if (!hubSpeedStatsActiveRef.current) {
          setTokensPerSec(streamCharsRef.current / 4 / secs);
        }
      }
    }, 250);
    return () => clearInterval(timer);
  }, [isRunning]);

  const refreshSessions = useCallback(async (client: WireClient): Promise<SessionRuntimeInfo[]> => {
    try {
      const [list, dirs] = await Promise.all([
        client.sessionsList(),
        client.sessionsDirectories(),
      ]);
      const normalized = list || [];
      setSessions(normalized);
      setDirectories(dirs || []);
      return normalized;
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
      return [];
    }
  }, []);

  const loadTranscriptTail = useCallback(
    async (client: WireClient, sessionId: string, beforeItemId?: string) => {
      const res = await client.transcriptTail({
        session_id: sessionId,
        limit: 50,
        before_item_id: beforeItemId,
      });
      const fetched = res.window?.items || [];
      setOldestItemId(res.oldest_item_id || undefined);
      setHasMore(Boolean(res.has_more));
      if (beforeItemId) {
        setItems((prev) => [...fetched, ...prev]);
      } else {
        setItems(fetched);
      }
    },
    []
  );

  const finishAttach = useCallback(
    async (client: WireClient, res: SessionsAttachResult) => {
      setActiveSessionId(res.session_id);
      activeSessionRef.current = res.session_id;
      if (activeProfileRef.current) {
        const updated = updateHubLastSession(activeProfileRef.current.id, res.session_id);
        activeProfileRef.current = {
          ...activeProfileRef.current,
          lastSessionId: res.session_id,
        };
        setSavedHubs(updated);
      }
      setActiveRole(res.role);
      setParticipants(res.participants ?? []);
      setPauseState(res.pause_state ?? "active");
      setPauseBlockers(res.pause_blockers ?? []);
      setIsRunning(false);
      setPhase("");
      hubSpeedStatsActiveRef.current = res.speed_stats !== undefined;
      setTokensPerSec(res.speed_stats?.live_tps ?? 0);
      setStatusBanner(null);
      setQueueItems([]);
      setQueuePaused(true);
      setQueueOpen(false);
      setSessionSkills([]);

      if (res.attach_id) {
        const initialItems = res.window?.items || [];
        setItems(initialItems);
        setOldestItemId(initialItems[0]?.id);
        setHasMore((res.total_items || 0) > initialItems.length);
        await client.restoreCommit(res.attach_id);
      } else {
        await loadTranscriptTail(client, res.session_id);
      }

      client.resetSeq(res.attach_seq || 0);
      await client.eventsSubscribe(res.attach_seq || 0, res.session_id);
      await refreshSessions(client);
      // Queue truth for this (possibly fresh) attachment: the queue_update
      // notifications are already on record, but a client that joined before
      // the first mutation still needs one authoritative read.
      try {
        const update = await client.queueList();
        setQueuePaused(update.paused);
        setQueueItems(update.items || []);
      } catch {
        // Non-fatal: notifications keep the strip live.
      }
      try {
        const skillsRes = await client.sessionSkills(res.session_id);
        setSessionSkills(skillsRes.snapshot?.skills || []);
      } catch {
        setSessionSkills([]);
      }
    },
    [loadTranscriptTail, refreshSessions]
  );

  const attachOrViewSession = useCallback(
    async (client: WireClient, sessionId: string) => {
      try {
        const res = await client.sessionsAttach(sessionId);
        await finishAttach(client, res);
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        if (msg.includes("session_busy")) {
          const viewRes = await client.sessionsView(sessionId);
          await finishAttach(client, viewRes);
          return;
        }
        setStatusBanner(msg);
      }
    },
    [finishAttach]
  );

  const handleCancelPairing = useCallback(() => {
    pairAbortRef.current?.abort();
    pairAbortRef.current = null;
    setPendingChallenge(null);
    setConnState("disconnected");
    setConnectStatus(null);
  }, [setConnState]);

  const handleConnect = useCallback(
    async (payload: ConnectSubmitPayload, opts?: { isReconnect?: boolean }) => {
      const isReconnect = Boolean(opts?.isReconnect);
      const wsTarget = payload.wsUrl || targetUrl;
      if (!isReconnect) {
        reconnectCtrlRef.current?.stop();
        manualDisconnectRef.current = false;
        setConnState("connecting");
        setConnectStatus(
          payload.mode === "webrtc"
            ? `Connecting via WebRTC signaling (${payload.signalUrl})…`
            : `Opening WebSocket to ${wsTarget}…`
        );
        setAuthError(null);
        setProtocolMismatch(null);
        setPendingChallenge(null);
      }

      try {
        const transport =
          payload.mode === "webrtc"
            ? await WebRTCTransport.connect({
                signalUrl: payload.signalUrl || "",
                hubId: payload.hubId || "",
                expectedFingerprint: payload.fingerprint,
                onStatus: (s) => {
                  if (!isReconnect) setConnectStatus(s);
                },
              })
            : await connectTransport(payload.wsUrl);
        const client = new WireClient(transport);
        clientRef.current = client;

        client.onEvent((ev: EventFrame) => {
          if (ev.kind === "model_state" && ev.model_state) {
            setActiveModel(ev.model_state);
            return;
          }
          if (ev.kind === "selection" && ev.selection && ev.selection.name === "models") {
            setModelSelection(ev.selection);
            setModelsLoading(false);
            setModelsOpen(true);
            return;
          }
          if (!ev.subagent_id && ev.kind === "pause" && ev.speed_stats !== undefined) {
            hubSpeedStatsActiveRef.current = true;
            setTokensPerSec(ev.speed_stats.live_tps ?? 0);
          }
          if (!ev.subagent_id && ev.kind === "turn") {
            if (ev.end) {
              setIsRunning(false);
              setPhase("");
              hubSpeedStatsActiveRef.current = false;
              setTokensPerSec(0);
            } else {
              setIsRunning(true);
              if (ev.phase) setPhase(ev.phase);
              if (ev.speed_stats !== undefined) {
                hubSpeedStatsActiveRef.current = true;
                setTokensPerSec(ev.speed_stats.live_tps ?? 0);
              }
              if (ev.content) {
                streamCharsRef.current += ev.content.length;
              }
            }
          }
          setItems((prev) => applyEventToTranscript(prev, ev));
        });

        client.onEventGap((_gap, needTailRefresh) => {
          if (needTailRefresh && activeSessionRef.current) {
            void loadTranscriptTail(client, activeSessionRef.current);
          }
        });

        client.onSessionState((st) => {
          setSessions((prev) => {
            const idx = prev.findIndex((s) => s.id === st.session_id);
            if (idx < 0) return prev;
            const next = prev.slice();
            next[idx] = {
              ...next[idx],
              state: st.state,
              live: st.state !== "idle",
              unread: Boolean(st.unread),
            };
            return next;
          });
          if (st.session_id === activeSessionRef.current) {
            if (st.role) {
              setActiveRole(st.role);
            }
            setIsRunning(st.state === "running");
          }
        });

        client.onSessionPresence((presence) => {
          if (presence.session_id === activeSessionRef.current) {
            setParticipants(presence.participants ?? []);
          }
        });

        client.onSessionStatus((status) => {
          if (status.error) {
            setStatusBanner(status.error);
          }
          if (status.pause_state) {
            setPauseState(status.pause_state);
            setPauseBlockers(status.pause_blockers ?? []);
          }
          if (status.title && activeSessionRef.current) {
            const sid = activeSessionRef.current;
            setSessions((prev) =>
              prev.map((s) => (s.id === sid ? { ...s, title: status.title! } : s))
            );
          }
        });

        client.onTranscriptReset((reset) => {
          if (reset.session_id === activeSessionRef.current) {
            void loadTranscriptTail(client, reset.session_id);
          }
        });

        client.onQueueUpdate((update) => {
          setQueuePaused(update.paused);
          setQueueItems(update.items || []);
        });

        client.onQueueNotice((notice) => {
          if (notice.session_id && activeSessionRef.current && notice.session_id !== activeSessionRef.current) {
            return;
          }
          setItems((prev) => applyQueueNoticeToTranscript(prev, notice));
        });

        client.onQueuePrompt((prompt) => {
          if (prompt.session_id && activeSessionRef.current && prompt.session_id !== activeSessionRef.current) {
            return;
          }
          setItems((prev) => applyQueuePromptToTranscript(prev, prompt));
          setIsRunning(true);
        });

        client.onClose((reason) => {
          if (clientRef.current !== client) return;
          const forcedReconnect = forceReconnectCloseRef.current;
          forceReconnectCloseRef.current = false;
          setIsRunning(false);
          setConnectStatus(null);
          if (connectionStateRef.current === "reconnecting" && !manualDisconnectRef.current) {
            // While an in-place reconnect attempt is underway, let handleConnect's
            // catch block and ReconnectController own transitions out of "reconnecting".
            return;
          }
          if (manualDisconnectRef.current || (reason === "client close" && !forcedReconnect)) {
            setConnState("disconnected");
            setQueueItems([]);
            setQueuePaused(true);
            setQueueOpen(false);
            setSessionSkills([]);
            return;
          }
          const savedPayload = lastConnectPayloadRef.current;
          if (savedPayload?.token && connectionStateRef.current === "connected") {
            // Keep transcript & activeSessionId visible while auto-reconnecting.
            setConnState("reconnecting");
            reconnectCtrlRef.current?.start();
            return;
          }
          setConnState("disconnected");
          setQueueItems([]);
          setQueuePaused(true);
          setQueueOpen(false);
          setSessionSkills([]);
          if (reason && reason !== "client close") {
            setAuthError((prev) => prev || `Disconnected: ${reason}`);
          }
        });

        const deviceName = payload.deviceName || detectDeviceName();
        let authRes;
        if (payload.pairCode) {
          if (!isReconnect) setConnectStatus("Pairing with hub…");
          authRes = await client.authenticateWithPairCode(payload.pairCode, deviceName);
        } else if (payload.requestApproval) {
          if (!isReconnect) setConnectStatus("Requesting approval on hub…");
          const abortCtrl = new AbortController();
          pairAbortRef.current = abortCtrl;
          try {
            authRes = await client.pairRequest(
              deviceName,
              (challenge) => {
                setPendingChallenge(challenge);
                setConnectStatus(null);
              },
              abortCtrl.signal
            );
          } finally {
            if (pairAbortRef.current === abortCtrl) {
              pairAbortRef.current = null;
            }
            setPendingChallenge(null);
          }
        } else {
          if (!isReconnect) setConnectStatus("Authenticating with hub…");
          authRes = await client.authenticate(payload.token || "");
        }

        if (!isReconnect) setConnectStatus("Loading sessions…");

        const remoteFp =
          transport instanceof WebRTCTransport
            ? transport.remoteFingerprint
            : payload.fingerprint;
        const effectiveToken = authRes.device_token || payload.token || "";
        const isPairedDevice = Boolean(authRes.device_token || authRes.device_id);
        const shouldRemember = isPairedDevice ? true : Boolean(payload.rememberToken);

        const existingMatch =
          (payload.profileId
            ? loadSavedHubs().find((h) => h.id === payload.profileId)
            : undefined) ||
          findSavedHubByEndpoint(payload.mode, wsTarget, payload.hubId);

        let currentProfile: SavedHubProfile | null = existingMatch || null;
        if (isPairedDevice || payload.profileName || payload.profileId || existingMatch) {
          const id = payload.profileId || existingMatch?.id || `hub-${Date.now()}`;
          const nextProfile: SavedHubProfile = {
            id,
            name:
              payload.profileName ||
              existingMatch?.name ||
              (payload.mode === "webrtc"
                ? `WebRTC (${(payload.hubId || "").slice(0, 8)})`
                : "Localhost"),
            mode: payload.mode,
            wsUrl: payload.mode === "ws" ? wsTarget : undefined,
            signalUrl: payload.signalUrl,
            hubId: payload.hubId,
            pinnedFingerprint: remoteFp || existingMatch?.pinnedFingerprint,
            deviceId: authRes.device_id || existingMatch?.deviceId,
            lastSessionId: activeSessionRef.current || existingMatch?.lastSessionId,
            rememberToken: shouldRemember,
            lastConnectedAt: new Date().toISOString(),
          };
          const updated = saveHubProfile(nextProfile);
          setSavedHubs(updated);
          if (effectiveToken) {
            saveHubToken(id, effectiveToken, shouldRemember);
          }
          saveLastActiveHubId(id);
          currentProfile = nextProfile;
        }
        activeProfileRef.current = currentProfile;
        lastConnectPayloadRef.current = {
          mode: payload.mode,
          token: effectiveToken,
          wsUrl: payload.mode === "ws" ? wsTarget : undefined,
          signalUrl: payload.signalUrl,
          hubId: payload.hubId,
          fingerprint: remoteFp || payload.fingerprint,
          profileId: currentProfile?.id,
          profileName: currentProfile?.name,
          rememberToken: shouldRemember,
        };

        consecutivePingFailuresRef.current = 0;
        reconnectCtrlRef.current?.recordSuccess();
        setConnState("connected");
        setConnectStatus(null);
        setAuthError(null);
        setProtocolMismatch(null);
        void client.getTransportDiagnostics().then(setDiag).catch(() => {});
        void client.measurePingRTT(5000).then(setPingRttMs).catch(() => {});
        const sessionList = await refreshSessions(client);

        // Automatically re-attach to the active or last persisted session.
        const resumeSessionId = activeSessionRef.current || currentProfile?.lastSessionId;
        if (resumeSessionId && sessionList.some((s) => s.id === resumeSessionId)) {
          await attachOrViewSession(client, resumeSessionId);
        }
      } catch (err) {
        const failedClient = clientRef.current;
        clientRef.current = null;
        failedClient?.close();
        setPendingChallenge(null);
        setConnectStatus(null);

        if (isReconnect) {
          if (isPermanentDisconnectError(err)) {
            reconnectCtrlRef.current?.stop();
            if (isAuthRejectionError(err) && activeProfileRef.current) {
              clearHubToken(activeProfileRef.current.id);
              saveLastActiveHubId(null);
            }
            setConnState("disconnected");
            if (err instanceof ProtocolMismatchError) {
              setProtocolMismatch(err.message);
            } else {
              setAuthError(err instanceof Error ? err.message : String(err));
            }
            return;
          }
          // Let ReconnectController schedule the next exponential backoff retry.
          throw err;
        }

        if (isAuthRejectionError(err) && payload.profileId) {
          clearHubToken(payload.profileId);
          if (loadLastActiveHubId() === payload.profileId) {
            saveLastActiveHubId(null);
          }
        }
        setConnState("disconnected");
        if (err instanceof ProtocolMismatchError) {
          setProtocolMismatch(err.message);
        } else {
          setAuthError(err instanceof Error ? err.message : String(err));
        }
      }
    },
    [attachOrViewSession, connectTransport, loadTranscriptTail, refreshSessions, setConnState, targetUrl]
  );

  // Maintain a single ReconnectController tied to the latest handleConnect.
  const handleConnectRef = useRef(handleConnect);
  handleConnectRef.current = handleConnect;
  useEffect(() => {
    const ctrl = new ReconnectController({
      onAttempt: async () => {
        const payload = lastConnectPayloadRef.current;
        if (!payload?.token || manualDisconnectRef.current) {
          ctrl.stop();
          setConnState("disconnected");
          return;
        }
        await handleConnectRef.current(payload, { isReconnect: true });
      },
      onPermanentError: (err) => {
        if (isAuthRejectionError(err) && activeProfileRef.current) {
          clearHubToken(activeProfileRef.current.id);
          saveLastActiveHubId(null);
        }
        setConnState("disconnected");
        if (err instanceof ProtocolMismatchError) {
          setProtocolMismatch(err.message);
        } else {
          setAuthError(err.message);
        }
      },
    });
    reconnectCtrlRef.current = ctrl;
    return () => {
      ctrl.stop();
      if (reconnectCtrlRef.current === ctrl) {
        reconnectCtrlRef.current = null;
      }
    };
  }, [setConnState]);

  // Mount auto-connect priority:
  //  1. #pair= one-time pairing code (Option 1)
  //  2. Public QR (#signal=&hub=) matching an existing Saved Hub with stored token
  //  3. #token= direct WS fragment token
  //  4. Last active Saved Hub with stored device token (tab reload / discard recovery)
  const autoConnectStartedRef = useRef(false);
  useEffect(() => {
    if (autoConnectStartedRef.current) return;
    autoConnectStartedRef.current = true;

    if (pairing.pairCode) {
      const mode = pairing.signalUrl || pairing.hubId ? "webrtc" : "ws";
      void handleConnect({
        mode,
        pairCode: pairing.pairCode,
        wsUrl: pairing.wsUrl || undefined,
        signalUrl: pairing.signalUrl || undefined,
        hubId: pairing.hubId || undefined,
        fingerprint: pairing.fingerprint || undefined,
        rememberToken: true,
      });
      return;
    }

    if (pairing.signalUrl && pairing.hubId && !pairing.token) {
      const existing = findSavedHubByEndpoint("webrtc", undefined, pairing.hubId);
      if (existing) {
        const savedTok = loadHubToken(existing.id);
        if (savedTok) {
          void handleConnect({
            mode: "webrtc",
            token: savedTok,
            signalUrl: pairing.signalUrl,
            hubId: pairing.hubId,
            fingerprint: existing.pinnedFingerprint || pairing.fingerprint || undefined,
            profileId: existing.id,
            profileName: existing.name,
            rememberToken: Boolean(existing.rememberToken),
          });
          return;
        }
      }
    }

    if (pairing.token && !pairing.signalUrl) {
      void handleConnect({ mode: "ws", token: pairing.token, wsUrl: pairing.wsUrl || undefined });
      return;
    }

    // Only auto-reconnect from lastActiveHubId if no fresh pairing URL was opened.
    if (!pairing.signalUrl && !pairing.hubId) {
      const lastId = loadLastActiveHubId();
      if (lastId) {
        const profile = loadSavedHubs().find((h) => h.id === lastId);
        const savedTok = profile ? loadHubToken(profile.id) : "";
        if (profile && savedTok) {
          void handleConnect({
            mode: profile.mode,
            token: savedTok,
            wsUrl: profile.wsUrl,
            signalUrl: profile.signalUrl,
            hubId: profile.hubId,
            fingerprint: profile.pinnedFingerprint,
            profileId: profile.id,
            profileName: profile.name,
            rememberToken: Boolean(profile.rememberToken),
          });
        }
      }
    }
  }, [pairing, handleConnect]);

  // Close the active hub connection only when App actually unmounts.
  useEffect(() => {
    return () => {
      pairAbortRef.current?.abort();
      reconnectCtrlRef.current?.stop();
      clientRef.current?.close();
    };
  }, []);

  // Tab-wake & network-change liveness probe (visibilitychange, pageshow, online).
  useEffect(() => {
    const runWakeCheck = () => {
      if (typeof document !== "undefined" && document.hidden) {
        return;
      }
      if (connectionStateRef.current === "reconnecting") {
        reconnectCtrlRef.current?.triggerNow();
        return;
      }
      if (connectionStateRef.current !== "connected") {
        return;
      }
      const c = clientRef.current;
      if (!c || c.isClosed() || wakeProbeInFlightRef.current) {
        return;
      }
      wakeProbeInFlightRef.current = true;
      void c
        .measurePingRTT(3000)
        .then((rtt) => {
          consecutivePingFailuresRef.current = 0;
          setPingRttMs(rtt);
        })
        .catch(() => {
          // Half-open socket detected on wake: force-close to trigger immediate reconnect.
          if (clientRef.current === c && !c.isClosed()) {
            forceReconnectCloseRef.current = true;
            c.close();
          }
        })
        .finally(() => {
          wakeProbeInFlightRef.current = false;
        });
    };

    const onVisibility = () => {
      if (typeof document !== "undefined" && !document.hidden) {
        runWakeCheck();
      }
    };
    document.addEventListener("visibilitychange", onVisibility);
    window.addEventListener("pageshow", runWakeCheck);
    window.addEventListener("online", runWakeCheck);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      window.removeEventListener("pageshow", runWakeCheck);
      window.removeEventListener("online", runWakeCheck);
    };
  }, []);

  // Periodically refresh ping RTT & WebRTC transport diagnostics while connected,
  // and detect dead sockets after 2 consecutive ping failures.
  useEffect(() => {
    if (!connected) {
      setDiag(null);
      setPingRttMs(null);
      return;
    }
    const timer = setInterval(() => {
      const c = clientRef.current;
      if (!c || c.isClosed()) return;
      if (typeof document !== "undefined" && document.hidden) return;
      void c
        .measurePingRTT(5000)
        .then((rtt) => {
          consecutivePingFailuresRef.current = 0;
          setPingRttMs(rtt);
        })
        .catch(() => {
          consecutivePingFailuresRef.current += 1;
          if (consecutivePingFailuresRef.current >= 2 && clientRef.current === c && !c.isClosed()) {
            forceReconnectCloseRef.current = true;
            c.close();
          }
        });
      void c.getTransportDiagnostics().then(setDiag).catch(() => {});
    }, 15000);
    return () => clearInterval(timer);
  }, [connected]);

  const handleDisconnect = () => {
    manualDisconnectRef.current = true;
    reconnectCtrlRef.current?.stop();
    pairAbortRef.current?.abort();
    saveLastActiveHubId(null);
    lastConnectPayloadRef.current = null;
    activeProfileRef.current = null;
    clientRef.current?.close();
    clientRef.current = null;
    setConnState("disconnected");
    setPendingChallenge(null);
    setActiveSessionId(null);
    setItems([]);
    setQueuePaused(true);
    setQueueItems([]);
    setQueueOpen(false);
    setSessionSkills([]);
  };

  const handleSelectSession = (s: SessionRuntimeInfo) => {
    const client = clientRef.current;
    if (!client) return;
    setSidebarOpen(false);
    void attachOrViewSession(client, s.id);
  };

  const handleCreateSession = async (directory?: string) => {
    const client = clientRef.current;
    if (!client) return;
    setSidebarOpen(false);
    try {
      const res = await client.sessionsCreate(directory);
      await finishAttach(client, res);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleRenameSession = async (_s: SessionRuntimeInfo, newTitle: string) => {
    const client = clientRef.current;
    if (!client) return;
    try {
      await client.sessionsRename(newTitle);
      await refreshSessions(client);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleDeleteSession = async (s: SessionRuntimeInfo) => {
    const client = clientRef.current;
    if (!client) return;
    try {
      await client.sessionsDelete(s.id);
      if (activeSessionId === s.id) {
        setActiveSessionId(null);
        setActiveRole("");
        setParticipants([]);
        setPauseState("active");
        setPauseBlockers([]);
        setItems([]);
        setQueuePaused(true);
        setQueueItems([]);
        setQueueOpen(false);
        setSessionSkills([]);
      }
      await refreshSessions(client);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleTakeControl = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionId) return;
    setTakingOver(true);
    try {
      const res = await client.sessionsTakeover(activeSessionId);
      setActiveRole(res.role);
      if (res.participants) {
        setParticipants(res.participants);
      }
      setPauseState(res.pause_state ?? "active");
      setPauseBlockers(res.pause_blockers ?? []);
      if (res.attach_id) {
        await client.restoreCommit(res.attach_id);
      }
      setStatusBanner(null);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    } finally {
      setTakingOver(false);
    }
  };

  const handleSend = async (text: string) => {
    const client = clientRef.current;
    if (!client) return;
    const trimmed = text.trim();
    if (trimmed === "/pause" || trimmed === "/unpause") {
      try {
        const ps =
          trimmed === "/pause" ? await client.pause() : await client.unpause();
        setPauseState(ps.state);
        setPauseBlockers(ps.blockers ?? []);
        setStatusBanner(null);
      } catch (err) {
        setStatusBanner(err instanceof Error ? err.message : String(err));
      }
      return;
    }
    if (!activeSessionId) {
      try {
        const res = await client.sessionsCreate(
          !allDirectories && selectedDirectory ? selectedDirectory : undefined
        );
        await finishAttach(client, res);
      } catch (err) {
        setStatusBanner(err instanceof Error ? err.message : String(err));
        return;
      }
    }
    // Plan §6 parity: a prompt typed while the conversation is busy is
    // offered to the instruction queue instead of being silently dropped
    // (the TUI's busy-state offer — the hub's own offer path only triggers
    // for turn-id-less prompts, and this client tracks turns itself). The
    // queue_add RPC requires the controller (hub role gate), so viewers
    // keep the direct-send behaviour. The queue_update notification
    // confirms the offer via the strip; this local notice is the immediate
    // user-visible confirmation in the transcript, exactly like the TUI.
    if (isRunning && activeRole === "controller") {
      try {
        await client.queueAdd(text);
        setItems((prev) => [
          ...prev,
          {
            id: `queue-notice-${Date.now()}`,
            turn_id: `queue-${Date.now()}`,
            kind: "notice",
            state: "succeeded",
            text: "busy: instruction queued; it will be sent when the current turn ends",
            started_at: new Date().toISOString(),
            finished_at: new Date().toISOString(),
          },
        ]);
        return;
      } catch (err) {
        setStatusBanner(err instanceof Error ? err.message : String(err));
        return;
      }
    }
    const turnId = `web-${Date.now()}`;
    const optimisticId = `user:${turnId}`;
    setItems((prev) => [
      ...prev,
      {
        id: optimisticId,
        turn_id: turnId,
        kind: "user_message",
        state: "succeeded",
        text,
        started_at: new Date().toISOString(),
        finished_at: new Date().toISOString(),
      },
    ]);
    setIsRunning(true);
    setPhase("sending");
    try {
      const res = await client.sendUserMessage(text, turnId);
      if (res?.queued) {
        setItems((prev) => prev.filter((it) => it.id !== optimisticId));
      }
    } catch (err) {
      setItems((prev) => prev.filter((it) => it.id !== optimisticId));
      setIsRunning(false);
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleTerminate = () => {
    void clientRef.current?.terminate().catch(() => {});
  };

  const handleLoadMore = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionId || !oldestItemId || loadingMore) return;
    setLoadingMore(true);
    try {
      await loadTranscriptTail(client, activeSessionId, oldestItemId);
    } finally {
      setLoadingMore(false);
    }
  };

  const handleOpenModels = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionId) return;
    setModelsOpen(true);
    setModelsLoading(true);
    try {
      await client.sendCommand({ name: "models" });
    } catch (err) {
      setModelsLoading(false);
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleSelectModel = async (opt: SelectionOption) => {
    const client = clientRef.current;
    if (!client || !modelSelection) return;
    setModelsOpen(false);
    try {
      await client.sendCommand({
        name: modelSelection.name,
        continuation: modelSelection.continuation,
        result: { option_id: opt.id },
      });
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleInspectModel = useCallback(
    async (providerKey: string, modelId: string): Promise<ModelDetails | null> => {
      const client = clientRef.current;
      if (!client) return null;
      try {
        const res = await client.modelInfo(providerKey, modelId, activeSessionRef.current || undefined);
        return res.details;
      } catch {
        return null;
      }
    },
    []
  );

  const handleCloseModels = () => {
    if (modelSelection && clientRef.current) {
      void clientRef.current
        .sendCommand({
          name: modelSelection.name,
          continuation: modelSelection.continuation,
          result: { cancelled: true },
        })
        .catch(() => {});
    }
    setModelsOpen(false);
    setModelSelection(null);
  };

  const fetchContextUsage = useCallback(async () => {
    const client = clientRef.current;
    if (!client || !activeSessionRef.current) return;
    setContextLoading(true);
    try {
      const res = await client.contextUsage(activeSessionRef.current);
      setContextUsage(res.usage);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    } finally {
      setContextLoading(false);
    }
  }, []);

  const handleOpenContext = () => {
    setContextOpen(true);
    void fetchContextUsage();
  };

  const handleCompact = async () => {
    const client = clientRef.current;
    if (!client) return;
    setContextOpen(false);
    try {
      await client.sendCommand({ name: "compact" });
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  // Phase 4 parity handlers
  const refreshSubagents = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionRef.current) return;
    setSubagentsLoading(true);
    try {
      const res = await client.subagentsState(activeSessionRef.current);
      setSubagents(res.subagents || []);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    } finally {
      setSubagentsLoading(false);
    }
  };

  const refreshBashJobs = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionRef.current) return;
    setBashLoading(true);
    try {
      const res = await client.bashJobsState(activeSessionRef.current);
      setBashJobs(res.jobs || []);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    } finally {
      setBashLoading(false);
    }
  };

  const refreshRewind = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionRef.current) return;
    setRewindLoading(true);
    try {
      const res = await client.rewindTimeline();
      setRewindTimeline(res);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    } finally {
      setRewindLoading(false);
    }
  };

  const refreshExecutors = async () => {
    const client = clientRef.current;
    if (!client) return;
    setExecutorsLoading(true);
    try {
      const res = await client.executorsList();
      setExecutorsData(res);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    } finally {
      setExecutorsLoading(false);
    }
  };

  // Phase 5 parity: queue pause is the single mechanism the strip toggle,
  // the /queue modal toggle, and the (future) /queue_pause /queue_unpause
  // commands share — every mutation comes back as an authoritative
  // queue_update notification, so only errors surface here.
  const handleToggleQueuePause = async () => {
    const client = clientRef.current;
    if (!client || !activeSessionId) return;
    try {
      await client.queueSetPaused(!queuePaused);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
    }
  };

  const handleExportSessions = async (params: SessionsExportParams) => {
    const client = clientRef.current;
    if (!client) return null;
    const res = await client.sessionsExport(params);
    const bin = atob(res.archive);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) {
      bytes[i] = bin.charCodeAt(i);
    }
    const blob = new Blob([bytes], { type: "application/gzip" });
    const url = URL.createObjectURL(blob);
    const filename = `golemmus-sessions-${new Date().toISOString().slice(0, 10)}.tar.gz`;
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    a.click();
    URL.revokeObjectURL(url);
    return { filename, count: res.count };
  };

  const handleImportSessions = async (
    base64Archive: string,
    conflictPolicy: string,
    dryRun: boolean
  ): Promise<ImportedSessionRecord[]> => {
    const client = clientRef.current;
    if (!client) return [];
    const res = await client.sessionsImport({
      archive: base64Archive,
      conflict_policy: conflictPolicy,
      dry_run: dryRun,
    });
    if (!dryRun) {
      await refreshSessions(client);
    }
    return res.sessions || [];
  };

  if (!connected && !reconnecting) {
    return (
      <ConnectView
        initialToken={pairing.token || ""}
        initialMode={pairing.signalUrl || pairing.hubId ? "webrtc" : "ws"}
        initialSignalUrl={pairing.signalUrl || ""}
        initialHubId={pairing.hubId || ""}
        initialFingerprint={pairing.fingerprint || ""}
        savedHubs={savedHubs}
        targetUrl={targetUrl}
        connecting={connecting}
        status={connectStatus}
        error={authError}
        protocolMismatch={protocolMismatch}
        pendingChallenge={pendingChallenge}
        onCancelPairing={handleCancelPairing}
        onDeleteSavedHub={(id) => setSavedHubs(deleteHubProfile(id))}
        onConnect={(p) => void handleConnect(p)}
      />
    );
  }

  const activeSession = sessions.find((s) => s.id === activeSessionId) || null;

  return (
    <div class="app-shell">
      <SessionSidebar
        sessions={sessions}
        directories={directories}
        selectedDirectory={selectedDirectory}
        allDirectories={allDirectories}
        activeSessionId={activeSessionId}
        open={sidebarOpen}
        onToggleOpen={() => setSidebarOpen((v) => !v)}
        onSelectDirectory={setSelectedDirectory}
        onToggleAllDirectories={setAllDirectories}
        onSelectSession={handleSelectSession}
        onCreateSession={(d) => void handleCreateSession(d)}
        onRenameSession={(s, title) => void handleRenameSession(s, title)}
        onDeleteSession={(s) => void handleDeleteSession(s)}
        onDisconnect={handleDisconnect}
      />

      <main class="main-pane">
        {reconnecting && (
          <div class="banner banner-info reconnect-banner" role="status">
            <span class="status-spinner" />
            <span>Reconnecting to hub…</span>
            <div class="reconnect-banner-actions">
              <button
                type="button"
                class="btn-ghost btn-xs"
                onClick={() => reconnectCtrlRef.current?.triggerNow()}
              >
                Retry now
              </button>
              <button
                type="button"
                class="btn-ghost btn-xs"
                onClick={handleDisconnect}
              >
                Switch hub
              </button>
            </div>
          </div>
        )}
        <header class="topbar">
          <div class="topbar-left">
            <button
              type="button"
              class="btn-ghost btn-sm mobile-only"
              onClick={() => setSidebarOpen((v) => !v)}
              aria-label="Toggle sessions"
            >
              ☰
            </button>
            <div class="topbar-title">
              <strong>{activeSession?.title || activeSession?.preview || "Golemmus"}</strong>
              {activeSession?.directory && (
                <span class="muted topbar-dir">{activeSession.directory}</span>
              )}
            </div>
          </div>
          <div class="topbar-right">
            {diag && (
              <span
                class="diag-pill"
                title={`Transport: ${diag.label}${pingRttMs !== null ? ` (${pingRttMs}ms RTT)` : ""}`}
              >
                {diag.label}
                {pingRttMs !== null ? ` · ${pingRttMs}ms` : ""}
              </span>
            )}
            <button
              type="button"
              class="btn-ghost btn-xs"
              disabled={!activeSessionId}
              onClick={() => {
                setSubagentsOpen(true);
                void refreshSubagents();
              }}
            >
              Subagents
            </button>
            <button
              type="button"
              class="btn-ghost btn-xs"
              disabled={!activeSessionId}
              onClick={() => {
                setBashOpen(true);
                void refreshBashJobs();
              }}
            >
              Bash
            </button>
            <button
              type="button"
              class="btn-ghost btn-xs"
              disabled={!activeSessionId}
              onClick={() => {
                setRewindOpen(true);
                void refreshRewind();
              }}
            >
              Rewind
            </button>
            <button
              type="button"
              class="btn-ghost btn-xs"
              onClick={() => {
                setExecutorsOpen(true);
                void refreshExecutors();
              }}
            >
              Executors
            </button>
            <button
              type="button"
              class="btn-ghost btn-xs"
              onClick={() => setSessionIOOpen(true)}
            >
              Export/Import
            </button>
            {participants.length > 1 && (
              <span
                class="role-pill"
                title={participants.map((p) => `${p.display_name} (${p.role})`).join(", ")}
              >
                {participants.length} users: {participants.map((p) => p.display_name).join(", ")}
              </span>
            )}
            {activeRole && (
              <span
                class={`role-pill ${
                  activeRole === "controller" ? "role-controller" : "role-viewer"
                }`}
              >
                {activeRole}
              </span>
            )}
          </div>
        </header>

        {statusBanner && (
          <div class="banner banner-warn">
            <span>{statusBanner}</span>
            <button
              type="button"
              class="btn-ghost btn-xs"
              onClick={() => setStatusBanner(null)}
            >
              Dismiss
            </button>
          </div>
        )}

        {(pauseState === "pausing" || pauseState === "paused") && (
          <div class="status-banner" role="status">
            <span>
              {pauseState === "pausing"
                ? `Pausing…${pauseBlockers.length > 0 ? ` (waiting for ${pauseBlockers.join(", ")})` : ""}`
                : `Paused — safe to sleep (/unpause to resume)${pauseBlockers.length > 0 ? ` · Note: ${pauseBlockers.join(", ")} still running` : ""}`}
            </span>
            {activeRole === "controller" && (
              <button
                type="button"
                class="btn-ghost btn-xs"
                onClick={() => void handleSend("/unpause")}
              >
                Resume
              </button>
            )}
          </div>
        )}

        <TranscriptView
          items={items}
          hasMore={hasMore}
          loadingMore={loadingMore}
          onLoadMore={() => void handleLoadMore()}
          sessionTitle={activeSession?.title}
          sessionDir={activeSession?.directory}
        />

        <QueueStrip
          paused={queuePaused}
          items={queueItems}
          hasActiveSession={Boolean(activeSessionId)}
          isViewer={activeRole === "viewer"}
          onOpenQueue={() => setQueueOpen(true)}
          onTogglePause={() => void handleToggleQueuePause()}
        />

        <Composer
          role={activeRole}
          isRunning={isRunning}
          phase={phase}
          elapsedSec={elapsedSec}
          tokensPerSec={tokensPerSec}
          activeModel={activeModel}
          disabled={!connected}
          takingOver={takingOver}
          onSend={(t) => void handleSend(t)}
          onTerminate={handleTerminate}
          onTakeControl={() => void handleTakeControl()}
          onOpenModels={() => void handleOpenModels()}
          onOpenContext={handleOpenContext}
          hasActiveSession={Boolean(activeSessionId)}
          onOpenQueue={() => setQueueOpen(true)}
          skills={sessionSkills}
        />
      </main>

      {modelsOpen && (
        <ModelSelectorModal
          selection={modelSelection}
          loading={modelsLoading}
          onSelect={(opt) => void handleSelectModel(opt)}
          onInspect={handleInspectModel}
          onClose={handleCloseModels}
        />
      )}

      {contextOpen && (
        <ContextPanelModal
          usage={contextUsage}
          loading={contextLoading}
          canCompact={activeRole === "controller" && !isRunning}
          onCompact={() => void handleCompact()}
          onRefresh={() => void fetchContextUsage()}
          onClose={() => setContextOpen(false)}
        />
      )}

      {subagentsOpen && (
        <SubagentsModal
          subagents={subagents}
          loading={subagentsLoading}
          isController={activeRole === "controller"}
          onRefresh={() => void refreshSubagents()}
          onInspect={async (id) => {
            const c = clientRef.current;
            if (!c) return null;
            return c.subagentInspect(id, 50, undefined, activeSessionRef.current || undefined);
          }}
          onBackground={async (id) => {
            await clientRef.current?.backgroundSubagent(id);
            await refreshSubagents();
          }}
          onTerminate={async (id) => {
            await clientRef.current?.terminateSubagent(id);
            await refreshSubagents();
          }}
          onClose={() => setSubagentsOpen(false)}
        />
      )}

      {bashOpen && (
        <BashJobsModal
          jobs={bashJobs}
          loading={bashLoading}
          isController={activeRole === "controller"}
          onRefresh={() => void refreshBashJobs()}
          onInspect={async (jobId) => {
            const c = clientRef.current;
            if (!c) return null;
            return c.bashJobInspect(jobId, activeSessionRef.current || undefined);
          }}
          onBackgroundActive={async () => {
            await clientRef.current?.backgroundBash();
            await refreshBashJobs();
          }}
          onTerminate={async (jobId) => {
            await clientRef.current?.bashJobTerminate(jobId, activeSessionRef.current || undefined);
            await refreshBashJobs();
          }}
          onClose={() => setBashOpen(false)}
        />
      )}

      {rewindOpen && (
        <RewindModal
          timeline={rewindTimeline}
          loading={rewindLoading}
          isController={activeRole === "controller"}
          onPreview={async () => {
            const c = clientRef.current;
            if (!c) return null;
            const res = await c.rewindPreview();
            return JSON.stringify(res.transcript, null, 2);
          }}
          onExecute={async (targetId, mode) => {
            const c = clientRef.current;
            if (!c) return;
            const res = await c.rewindExecute(targetId, mode);
            const restored = res.window?.items || [];
            setItems(restored);
            setOldestItemId(restored[0]?.id);
            setHasMore((res.total_items || 0) > restored.length);
            setRewindOpen(false);
          }}
          onClose={() => setRewindOpen(false)}
        />
      )}

      {executorsOpen && (
        <ExecutorsModal
          data={executorsData}
          loading={executorsLoading}
          isController={activeRole === "controller"}
          defaultWorkDir={activeSession?.directory || ""}
          onRefresh={() => void refreshExecutors()}
          onSwitchExecutor={async (executorId) => {
            await clientRef.current?.executorSwitch(executorId, activeSessionRef.current || undefined);
            await refreshExecutors();
          }}
          onStartSandbox={async (params: SandboxStartParams) => {
            await clientRef.current?.sandboxStart({
              ...params,
              session_id: activeSessionRef.current || undefined,
            });
            setExecutorsOpen(false);
          }}
          onCancelSandbox={async () => {
            await clientRef.current?.sandboxCancel(activeSessionRef.current || undefined);
          }}
          onClose={() => setExecutorsOpen(false)}
        />
      )}

      {sessionIOOpen && (
        <SessionIOModal
          activeSessionId={activeSessionId}
          onExport={handleExportSessions}
          onImport={handleImportSessions}
          onClose={() => setSessionIOOpen(false)}
        />
      )}

      {queueOpen && (
        <QueueModal
          items={queueItems}
          paused={queuePaused}
          isController={activeRole === "controller"}
          onAdd={async (text) => {
            const c = clientRef.current;
            if (!c) return;
            try {
              await c.queueAdd(text);
            } catch (err) {
              setStatusBanner(err instanceof Error ? err.message : String(err));
            }
          }}
          onEdit={async (id, text) => {
            const c = clientRef.current;
            if (!c) return;
            try {
              await c.queueEdit(id, text);
            } catch (err) {
              setStatusBanner(err instanceof Error ? err.message : String(err));
            }
          }}
          onRemove={async (id) => {
            const c = clientRef.current;
            if (!c) return;
            try {
              await c.queueRemove(id);
            } catch (err) {
              setStatusBanner(err instanceof Error ? err.message : String(err));
            }
          }}
          onReorder={async (id, to) => {
            const c = clientRef.current;
            if (!c) return;
            try {
              await c.queueReorder(id, to);
            } catch (err) {
              setStatusBanner(err instanceof Error ? err.message : String(err));
            }
          }}
          onSetPaused={async (next) => {
            const c = clientRef.current;
            if (!c) return;
            try {
              await c.queueSetPaused(next);
            } catch (err) {
              setStatusBanner(err instanceof Error ? err.message : String(err));
            }
          }}
          onSend={async (id) => {
            const c = clientRef.current;
            if (!c) return;
            try {
              await c.queueSend(id);
              setQueueOpen(false);
            } catch (err) {
              setStatusBanner(err instanceof Error ? err.message : String(err));
            }
          }}
          onClose={() => setQueueOpen(false)}
        />
      )}
    </div>
  );
}
