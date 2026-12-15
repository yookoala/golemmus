import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import type { WireTransport } from "./wire/transport";
import { defaultWebSocketURL, WebSocketTransport } from "./wire/ws_transport";
import { WebRTCTransport } from "./wire/webrtc_transport";
import { ProtocolMismatchError, WireClient } from "./wire/client";
import type {
  ContextUsageSnapshot,
  EventFrame,
  ModelDetails,
  ModelState,
  SelectionOption,
  SelectionRequest,
  SessionRole,
  SessionRuntimeInfo,
  SessionsAttachResult,
  TranscriptItem,
} from "./wire/types";
import { extractAndScrubPairingFragment } from "./lib/auth_fragment";
import { applyEventToTranscript } from "./lib/transcript_reducer";
import { ConnectView, type ConnectSubmitPayload } from "./components/ConnectView";
import { SessionSidebar } from "./components/SessionSidebar";
import { TranscriptView } from "./components/TranscriptView";
import { Composer } from "./components/Composer";
import { ModelSelectorModal } from "./components/ModelSelectorModal";
import { ContextPanelModal } from "./components/ContextPanelModal";

export interface AppProps {
  connectTransport?: () => Promise<WireTransport>;
}

const defaultConnectTransport = (): Promise<WireTransport> => WebSocketTransport.connect();

export function App({ connectTransport = defaultConnectTransport }: AppProps) {
  const clientRef = useRef<WireClient | null>(null);
  const activeSessionRef = useRef<string | null>(null);
  const streamStartRef = useRef<number | null>(null);
  const streamCharsRef = useRef<number>(0);

  const [pairing] = useState(() => extractAndScrubPairingFragment());
  const [targetUrl] = useState<string>(() => defaultWebSocketURL());
  const [connected, setConnected] = useState(false);
  const [connecting, setConnecting] = useState(false);
  const [connectStatus, setConnectStatus] = useState<string | null>(null);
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
    if (!isRunning) {
      streamStartRef.current = null;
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
        setTokensPerSec(streamCharsRef.current / 4 / secs);
      }
    }, 250);
    return () => clearInterval(timer);
  }, [isRunning]);

  const refreshSessions = useCallback(async (client: WireClient) => {
    try {
      const [list, dirs] = await Promise.all([
        client.sessionsList(),
        client.sessionsDirectories(),
      ]);
      setSessions(list || []);
      setDirectories(dirs || []);
    } catch (err) {
      setStatusBanner(err instanceof Error ? err.message : String(err));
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
      setActiveRole(res.role);
      setIsRunning(false);
      setPhase("");
      setStatusBanner(null);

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

  const handleConnect = useCallback(
    async (payload: ConnectSubmitPayload) => {
      setConnecting(true);
      setConnectStatus(
        payload.mode === "webrtc"
          ? `Connecting via WebRTC signaling (${payload.signalUrl})…`
          : `Opening WebSocket to ${targetUrl}…`
      );
      setAuthError(null);
      setProtocolMismatch(null);
      try {
        const transport =
          payload.mode === "webrtc"
            ? await WebRTCTransport.connect({
                signalUrl: payload.signalUrl || "",
                hubId: payload.hubId || "",
                expectedFingerprint: payload.fingerprint,
                onStatus: (s) => setConnectStatus(s),
              })
            : await connectTransport();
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
          if (!ev.subagent_id && ev.kind === "turn") {
            if (ev.end) {
              setIsRunning(false);
              setPhase("");
            } else {
              setIsRunning(true);
              if (ev.phase) setPhase(ev.phase);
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

        client.onSessionStatus((status) => {
          if (status.error) {
            setStatusBanner(status.error);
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

        client.onClose((reason) => {
          setConnected(false);
          setIsRunning(false);
          setConnectStatus(null);
          if (reason && reason !== "client close") {
            setAuthError((prev) => prev || `Disconnected: ${reason}`);
          }
        });

        setConnectStatus("Authenticating with hub…");
        await client.authenticate(payload.token);
        setConnectStatus("Loading sessions…");
        setConnected(true);
        setConnecting(false);
        setConnectStatus(null);
        await refreshSessions(client);
      } catch (err) {
        clientRef.current?.close();
        clientRef.current = null;
        setConnecting(false);
        setConnectStatus(null);
        if (err instanceof ProtocolMismatchError) {
          setProtocolMismatch(err.message);
        } else {
          setAuthError(err instanceof Error ? err.message : String(err));
        }
      }
    },
    [connectTransport, loadTranscriptTail, refreshSessions, targetUrl]
  );

  // Auto-connect once if a #token=... fragment was provided on page load (WS mode).
  const autoConnectStartedRef = useRef(false);
  useEffect(() => {
    if (pairing.token && !pairing.signalUrl && !autoConnectStartedRef.current) {
      autoConnectStartedRef.current = true;
      void handleConnect({ mode: "ws", token: pairing.token });
    }
  }, [pairing.token, pairing.signalUrl, handleConnect]);

  // Close the active hub connection only when App actually unmounts.
  useEffect(() => {
    return () => {
      clientRef.current?.close();
    };
  }, []);

  const handleDisconnect = () => {
    clientRef.current?.close();
    clientRef.current = null;
    setConnected(false);
    setActiveSessionId(null);
    setItems([]);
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
        setItems([]);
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
    const turnId = `web-${Date.now()}`;
    setItems((prev) => [
      ...prev,
      {
        id: `local-user-${turnId}`,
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
      await client.sendUserMessage(text, turnId);
    } catch (err) {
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

  if (!connected) {
    return (
      <ConnectView
        initialToken={pairing.token || ""}
        initialMode={pairing.signalUrl || pairing.hubId ? "webrtc" : "ws"}
        initialSignalUrl={pairing.signalUrl || ""}
        initialHubId={pairing.hubId || ""}
        initialFingerprint={pairing.fingerprint || ""}
        targetUrl={targetUrl}
        connecting={connecting}
        status={connectStatus}
        error={authError}
        protocolMismatch={protocolMismatch}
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

        <TranscriptView
          items={items}
          hasMore={hasMore}
          loadingMore={loadingMore}
          onLoadMore={() => void handleLoadMore()}
          sessionTitle={activeSession?.title}
          sessionDir={activeSession?.directory}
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
    </div>
  );
}
