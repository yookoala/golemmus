import type { TransportDiagnostics, WireTransport } from "./transport";
import {
  MIN_PROTOCOL_VERSION,
  type AgentRequest,
  type AuthParams,
  type AuthResult,
  type BashJobInspectResult,
  type BashJobsStateResult,
  type CommandInfo,
  type ContextUsageResult,
  type EventFrame,
  type EventGapParams,
  type EventsSubscribeResult,
  type ExecutorsListResult,
  type ExecutorSwitchResult,
  type ModelInfoResult,
  type PairChallengeParams,
  type PairRequestParams,
  type PingResult,
  type QueueAddParams,
  type QueueEditParams,
  type QueueNoticeParams,
  type QueuePromptParams,
  type QueueReorderParams,
  type QueueRemoveParams,
  type QueueSendParams,
  type QueueSendResult,
  type QueueSetPausedParams,
  type QueueUpdateParams,
  type QueueUpdateResult,
  type RewindExecuteResult,
  type RewindPreviewResult,
  type RewindTimelineResult,
  type SandboxStartParams,
  type SandboxStartResult,
  type SendResult,
  type SessionPresenceParams,
  type SessionRuntimeInfo,
  type SessionSkillsResult,
  type SessionsExportParams,
  type SessionsExportResult,
  type SessionsImportParams,
  type SessionsImportResult,
  type SessionStateParams,
  type SessionStatus,
  type PauseStatus,
  type SessionsAttachResult,
  type SubagentInspectResult,
  type SubagentsStateResult,
  type TranscriptResetParams,
  type TranscriptTailParams,
  type TranscriptTailResult,
  type UserCommand,
  type WireNotification,
  type WireRequest,
  type WireResponse,
} from "./types";

export class ProtocolMismatchError extends Error {
  readonly hubVersion: number;
  readonly minRequired: number;

  constructor(hubVersion: number, minRequired: number) {
    super(
      `Incompatible hub protocol version: hub reported v${hubVersion}, client requires >= v${minRequired}`
    );
    this.name = "ProtocolMismatchError";
    this.hubVersion = hubVersion;
    this.minRequired = minRequired;
  }
}

interface PendingCall {
  resolve: (value: unknown) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

export interface WireClientOptions {
  rpcTimeoutMs?: number;
}

export class WireClient {
  private transport: WireTransport;
  private rpcTimeoutMs: number;
  private nextId = 1;
  private pending = new Map<string, PendingCall>();
  private closed = false;
  private lastSeq = 0;

  private eventListeners = new Set<(ev: EventFrame) => void>();
  private eventGapListeners = new Set<(gap: EventGapParams, needTailRefresh: boolean) => void>();
  private sessionStatusListeners = new Set<(status: SessionStatus) => void>();
  private sessionStateListeners = new Set<(state: SessionStateParams) => void>();
  private sessionPresenceListeners = new Set<(presence: SessionPresenceParams) => void>();
  private transcriptResetListeners = new Set<(reset: TranscriptResetParams) => void>();
  private queueUpdateListeners = new Set<(update: QueueUpdateParams) => void>();
  private queueNoticeListeners = new Set<(notice: QueueNoticeParams) => void>();
  private queuePromptListeners = new Set<(prompt: QueuePromptParams) => void>();
  private pairChallengeListeners = new Set<(challenge: PairChallengeParams) => void>();
  private closeListeners = new Set<(reason?: string) => void>();

  constructor(transport: WireTransport, opts: WireClientOptions = {}) {
    this.transport = transport;
    this.rpcTimeoutMs = opts.rpcTimeoutMs ?? 30000;
    this.transport.onFrame((raw) => this.handleFrame(raw));
    this.transport.onClose((reason) => this.handleClose(reason));
  }

  getLastSeq(): number {
    return this.lastSeq;
  }

  resetSeq(seq = 0): void {
    this.lastSeq = seq;
  }

  isClosed(): boolean {
    return this.closed;
  }

  onEvent(fn: (ev: EventFrame) => void): () => void {
    this.eventListeners.add(fn);
    return () => this.eventListeners.delete(fn);
  }

  onEventGap(fn: (gap: EventGapParams, needTailRefresh: boolean) => void): () => void {
    this.eventGapListeners.add(fn);
    return () => this.eventGapListeners.delete(fn);
  }

  onSessionStatus(fn: (status: SessionStatus) => void): () => void {
    this.sessionStatusListeners.add(fn);
    return () => this.sessionStatusListeners.delete(fn);
  }

  onSessionState(fn: (state: SessionStateParams) => void): () => void {
    this.sessionStateListeners.add(fn);
    return () => this.sessionStateListeners.delete(fn);
  }

  onSessionPresence(fn: (presence: SessionPresenceParams) => void): () => void {
    this.sessionPresenceListeners.add(fn);
    return () => this.sessionPresenceListeners.delete(fn);
  }

  onTranscriptReset(fn: (reset: TranscriptResetParams) => void): () => void {
    this.transcriptResetListeners.add(fn);
    return () => this.transcriptResetListeners.delete(fn);
  }

  // onQueueUpdate registers the queue_update notification listener: the hub
  // broadcasts the full ordered queue plus the pause flag on every mutation,
  // so this is the authoritative view after (re)attach too.
  onQueueUpdate(fn: (update: QueueUpdateParams) => void): () => void {
    this.queueUpdateListeners.add(fn);
    return () => this.queueUpdateListeners.delete(fn);
  }

  onQueueNotice(fn: (notice: QueueNoticeParams) => void): () => void {
    this.queueNoticeListeners.add(fn);
    return () => this.queueNoticeListeners.delete(fn);
  }

  onQueuePrompt(fn: (prompt: QueuePromptParams) => void): () => void {
    this.queuePromptListeners.add(fn);
    return () => this.queuePromptListeners.delete(fn);
  }

  onPairChallenge(fn: (challenge: PairChallengeParams) => void): () => void {
    this.pairChallengeListeners.add(fn);
    return () => this.pairChallengeListeners.delete(fn);
  }

  onClose(fn: (reason?: string) => void): () => void {
    this.closeListeners.add(fn);
    return () => this.closeListeners.delete(fn);
  }

  close(): void {
    this.transport.close();
  }

  call<T = unknown>(method: string, params?: unknown, timeoutMs = this.rpcTimeoutMs): Promise<T> {
    if (this.closed) {
      return Promise.reject(new Error("WireClient is closed"));
    }
    const id = `rpc-${this.nextId++}`;
    const req: WireRequest = params === undefined ? { id, method } : { id, method, params };
    return new Promise<T>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`RPC ${method} timed out after ${timeoutMs}ms`));
      }, timeoutMs);

      this.pending.set(id, {
        resolve: resolve as (v: unknown) => void,
        reject,
        timer,
      });

      try {
        this.transport.send(JSON.stringify(req));
      } catch (err) {
        clearTimeout(timer);
        this.pending.delete(id);
        reject(err instanceof Error ? err : new Error(String(err)));
      }
    });
  }

  async authenticate(
    token: string,
    identity?: Omit<AuthParams, "token">
  ): Promise<AuthResult> {
    const params: AuthParams = { token, ...identity };
    const res = await this.call<AuthResult>("auth", params);
    return this.validateAuthResult(res);
  }

  async authenticateWithPairCode(
    pairCode: string,
    deviceName?: string,
    identity?: Omit<AuthParams, "pair_code" | "device_name">
  ): Promise<AuthResult> {
    const params: AuthParams = {
      pair_code: pairCode,
      device_name: deviceName,
      client_kind: "web",
      ...identity,
    };
    const res = await this.call<AuthResult>("auth", params);
    return this.validateAuthResult(res);
  }

  async pairRequest(
    deviceName: string,
    onChallenge: (challenge: PairChallengeParams) => void,
    signal?: AbortSignal
  ): Promise<AuthResult> {
    const off = this.onPairChallenge(onChallenge);
    const onAbort = () => {
      this.close();
    };
    if (signal) {
      if (signal.aborted) {
        off();
        throw new Error("Pairing request cancelled");
      }
      signal.addEventListener("abort", onAbort, { once: true });
    }
    try {
      const params: PairRequestParams = {
        device_name: deviceName,
        client_kind: "web",
      };
      // Wait up to 130s (exceeds hub's 120s approval TTL).
      const res = await this.call<AuthResult>("pair_request", params, 130_000);
      return this.validateAuthResult(res);
    } finally {
      off();
      signal?.removeEventListener("abort", onAbort);
    }
  }

  private validateAuthResult(res: AuthResult): AuthResult {
    if (!res?.ok) {
      throw new Error("authentication failed");
    }
    const hubVersion = res.protocol_version ?? 0;
    if (hubVersion < MIN_PROTOCOL_VERSION) {
      throw new ProtocolMismatchError(hubVersion, MIN_PROTOCOL_VERSION);
    }
    return res;
  }

  ping(timeoutMs?: number): Promise<PingResult> {
    return this.call<PingResult>("ping", undefined, timeoutMs);
  }

  sessionsList(directory?: string): Promise<SessionRuntimeInfo[]> {
    return this.call<SessionRuntimeInfo[]>("sessions_list", directory ? { directory } : {});
  }

  sessionsDirectories(): Promise<string[]> {
    return this.call<string[]>("sessions_directories");
  }

  sessionsCreate(directory?: string): Promise<SessionsAttachResult> {
    return this.call<SessionsAttachResult>("sessions_create", directory ? { directory } : {});
  }

  sessionsAttach(sessionId: string): Promise<SessionsAttachResult> {
    return this.call<SessionsAttachResult>("sessions_attach", { session_id: sessionId });
  }

  sessionsView(sessionId: string): Promise<SessionsAttachResult> {
    return this.call<SessionsAttachResult>("sessions_view", { session_id: sessionId });
  }

  sessionsTakeover(sessionId: string): Promise<SessionsAttachResult> {
    return this.call<SessionsAttachResult>("sessions_takeover", { session_id: sessionId });
  }

  sessionsDetach(sessionId: string): Promise<{ accepted: boolean }> {
    return this.call<{ accepted: boolean }>("sessions_detach", { session_id: sessionId });
  }

  sessionsDelete(sessionId: string): Promise<{ deleted: boolean }> {
    return this.call<{ deleted: boolean }>("sessions_delete", { session_id: sessionId });
  }

  sessionsRename(title: string): Promise<{ title: string }> {
    return this.call<{ title: string }>("sessions_rename", { title });
  }

  restoreCommit(attachId: string): Promise<{ committed: boolean }> {
    return this.call<{ committed: boolean }>("restore_commit", { attach_id: attachId });
  }

  restoreReject(attachId: string, reason?: string): Promise<{ rejected: boolean }> {
    return this.call<{ rejected: boolean }>("restore_reject", { attach_id: attachId, reason });
  }

  eventsSubscribe(fromSeq: number, sessionId?: string): Promise<EventsSubscribeResult> {
    const params: Record<string, unknown> = { from_seq: fromSeq };
    if (sessionId) {
      params.session_id = sessionId;
    }
    return this.call<EventsSubscribeResult>("events_subscribe", params);
  }

  transcriptTail(params: TranscriptTailParams = {}): Promise<TranscriptTailResult> {
    return this.call<TranscriptTailResult>("transcript_tail", params);
  }

  send(request: AgentRequest): Promise<SendResult> {
    return this.call<SendResult>("send", { request });
  }

  sendUserMessage(content: string, turnId?: string): Promise<SendResult> {
    return this.send({
      Kind: "user",
      Content: content,
      TurnID: turnId,
    });
  }

  sendCommand(command: UserCommand): Promise<SendResult> {
    return this.send({
      Kind: "user_command",
      Command: command,
    });
  }

  terminate(): Promise<unknown> {
    return this.call("terminate");
  }

  pause(): Promise<PauseStatus> {
    return this.call<PauseStatus>("pause");
  }

  unpause(): Promise<PauseStatus> {
    return this.call<PauseStatus>("unpause");
  }

  contextUsage(sessionId?: string): Promise<ContextUsageResult> {
    return this.call<ContextUsageResult>("context_usage", sessionId ? { session_id: sessionId } : {});
  }

  modelInfo(providerKey: string, modelId: string, sessionId?: string): Promise<ModelInfoResult> {
    const params: Record<string, unknown> = {
      provider_key: providerKey,
      model_id: modelId,
    };
    if (sessionId) {
      params.session_id = sessionId;
    }
    return this.call<ModelInfoResult>("model_info", params);
  }

  commandsList(): Promise<CommandInfo[]> {
    return this.call<CommandInfo[]>("commands_list");
  }

  sessionSkills(sessionId?: string): Promise<SessionSkillsResult> {
    return this.call<SessionSkillsResult>(
      "session_skills",
      sessionId ? { session_id: sessionId } : {}
    );
  }

  async measurePingRTT(timeoutMs?: number): Promise<number> {
    const start = performance.now();
    await this.ping(timeoutMs);
    return Math.max(0, Math.round(performance.now() - start));
  }

  async getTransportDiagnostics(): Promise<TransportDiagnostics> {
    if (this.transport.getDiagnostics) {
      return this.transport.getDiagnostics();
    }
    return { kind: "ws", label: "Connected" };
  }

  // Subagents RPCs
  subagentsState(sessionId?: string): Promise<SubagentsStateResult> {
    return this.call<SubagentsStateResult>(
      "subagents_state",
      sessionId ? { session_id: sessionId } : {}
    );
  }

  subagentInspect(
    subagentId: string,
    limit = 50,
    beforeItemId?: string,
    sessionId?: string
  ): Promise<SubagentInspectResult> {
    const params: Record<string, unknown> = { subagent_id: subagentId, limit };
    if (beforeItemId) params.before_item_id = beforeItemId;
    if (sessionId) params.session_id = sessionId;
    return this.call<SubagentInspectResult>("subagent_inspect", params);
  }

  backgroundSubagent(subagentId: string): Promise<{ backgrounded: boolean }> {
    return this.call<{ backgrounded: boolean }>("background_subagent", {
      subagent_id: subagentId,
    });
  }

  terminateSubagent(subagentId: string, reason?: string): Promise<unknown> {
    return this.call("terminate_subagent", {
      subagent_id: subagentId,
      ...(reason ? { reason } : {}),
    });
  }

  // Background Bash Jobs RPCs
  bashJobsState(sessionId?: string): Promise<BashJobsStateResult> {
    return this.call<BashJobsStateResult>(
      "bash_jobs_state",
      sessionId ? { session_id: sessionId } : {}
    );
  }

  bashJobInspect(jobId: string, sessionId?: string): Promise<BashJobInspectResult> {
    return this.call<BashJobInspectResult>("bash_job_inspect", {
      job_id: jobId,
      ...(sessionId ? { session_id: sessionId } : {}),
    });
  }

  backgroundBash(): Promise<{ backgrounded: boolean }> {
    return this.call<{ backgrounded: boolean }>("background_bash");
  }

  bashJobTerminate(jobId: string, sessionId?: string): Promise<unknown> {
    return this.call("bash_job_terminate", {
      job_id: jobId,
      ...(sessionId ? { session_id: sessionId } : {}),
    });
  }

  // Rewind RPCs
  rewindTimeline(): Promise<RewindTimelineResult> {
    return this.call<RewindTimelineResult>("rewind_timeline");
  }

  rewindPreview(): Promise<RewindPreviewResult> {
    return this.call<RewindPreviewResult>("rewind_preview");
  }

  rewindExecute(
    targetId: string,
    mode: "rewind" | "fast-forward"
  ): Promise<RewindExecuteResult> {
    return this.call<RewindExecuteResult>("rewind_execute", {
      target_id: targetId,
      mode,
    });
  }

  // Executors & Light Sandbox RPCs
  executorsList(): Promise<ExecutorsListResult> {
    return this.call<ExecutorsListResult>("executors_list");
  }

  executorSwitch(executorId: string, sessionId?: string): Promise<ExecutorSwitchResult> {
    return this.call<ExecutorSwitchResult>("executor_switch", {
      executor_id: executorId,
      ...(sessionId ? { session_id: sessionId } : {}),
    });
  }

  sandboxStart(params: SandboxStartParams): Promise<SandboxStartResult> {
    return this.call<SandboxStartResult>("sandbox_start", params);
  }

  sandboxCancel(sessionId?: string): Promise<unknown> {
    return this.call("sandbox_cancel", sessionId ? { session_id: sessionId } : {});
  }

  // Instruction queue RPCs (decision 012). queue_list is read-only; every
  // mutation returns the resulting full state (the notification is the
  // authoritative broadcast). queue_send manually sends one queued item.
  queueList(): Promise<QueueUpdateResult> {
    return this.call<QueueUpdateResult>("queue_list");
  }

  queueAdd(text: string): Promise<QueueUpdateResult> {
    const params: QueueAddParams = { text };
    return this.call<QueueUpdateResult>("queue_add", params);
  }

  queueEdit(id: string, text: string): Promise<QueueUpdateResult> {
    const params: QueueEditParams = { id, text };
    return this.call<QueueUpdateResult>("queue_edit", params);
  }

  queueRemove(id: string): Promise<QueueUpdateResult> {
    const params: QueueRemoveParams = { id };
    return this.call<QueueUpdateResult>("queue_remove", params);
  }

  queueReorder(id: string, to: number): Promise<QueueUpdateResult> {
    const params: QueueReorderParams = { id, to };
    return this.call<QueueUpdateResult>("queue_reorder", params);
  }

  queueSetPaused(paused: boolean): Promise<QueueUpdateResult> {
    const params: QueueSetPausedParams = { paused };
    return this.call<QueueUpdateResult>("queue_set_paused", params);
  }

  queueSend(id: string, turnId?: string): Promise<QueueSendResult> {
    const params: QueueSendParams = { id, ...(turnId ? { turn_id: turnId } : {}) };
    return this.call<QueueSendResult>("queue_send", params);
  }

  // Session Export / Import RPCs
  sessionsExport(params: SessionsExportParams): Promise<SessionsExportResult> {
    return this.call<SessionsExportResult>("sessions_export", params);
  }

  sessionsImport(params: SessionsImportParams): Promise<SessionsImportResult> {
    return this.call<SessionsImportResult>("sessions_import", params);
  }

  private handleFrame(raw: string): void {
    let parsed: Record<string, unknown>;
    try {
      parsed = JSON.parse(raw) as Record<string, unknown>;
    } catch {
      return;
    }

    if (typeof parsed.id === "string" && parsed.id !== "") {
      const resp = parsed as unknown as WireResponse;
      const pending = this.pending.get(resp.id);
      if (!pending) return;
      this.pending.delete(resp.id);
      clearTimeout(pending.timer);
      if (resp.error) {
        pending.reject(new Error(resp.error));
      } else {
        pending.resolve(resp.result);
      }
      return;
    }

    if (typeof parsed.method === "string") {
      const notif = parsed as unknown as WireNotification;
      this.handleNotification(notif);
    }
  }

  private handleNotification(notif: WireNotification): void {
    switch (notif.method) {
      case "event": {
        const ev = notif.params as EventFrame;
        if (ev.seq > 0) {
          if (ev.seq <= this.lastSeq) {
            return; // deduplicate replayed frame
          }
          this.lastSeq = ev.seq;
        }
        for (const fn of this.eventListeners) {
          fn(ev);
        }
        break;
      }
      case "event_gap": {
        const gap = notif.params as EventGapParams;
        const needTailRefresh = gap.oldest_seq > 0 && gap.oldest_seq > this.lastSeq + 1;
        // Automatically re-subscribe from our last delivered sequence.
        void this.eventsSubscribe(this.lastSeq).catch(() => {
          // Connection may be closing; handled by onClose.
        });
        for (const fn of this.eventGapListeners) {
          fn(gap, needTailRefresh);
        }
        break;
      }
      case "session_status": {
        const status = notif.params as SessionStatus;
        for (const fn of this.sessionStatusListeners) {
          fn(status);
        }
        break;
      }
      case "session_state": {
        const state = notif.params as SessionStateParams;
        for (const fn of this.sessionStateListeners) {
          fn(state);
        }
        break;
      }
      case "session_presence": {
        const presence = notif.params as SessionPresenceParams;
        if (!presence || !Array.isArray(presence.participants)) {
          return;
        }
        for (const fn of this.sessionPresenceListeners) {
          fn(presence);
        }
        break;
      }
      case "transcript_reset": {
        const reset = notif.params as TranscriptResetParams;
        for (const fn of this.transcriptResetListeners) {
          fn(reset);
        }
        break;
      }
      case "queue_update": {
        const update = notif.params as QueueUpdateParams;
        if (!update || !Array.isArray(update.items)) {
          return; // malformed payload: ignore rather than crash the dispatch
        }
        for (const fn of this.queueUpdateListeners) {
          fn(update);
        }
        break;
      }
      case "queue_notice": {
        const notice = notif.params as QueueNoticeParams;
        if (!notice || typeof notice.text !== "string") {
          return;
        }
        for (const fn of this.queueNoticeListeners) {
          fn(notice);
        }
        break;
      }
      case "queue_prompt": {
        const prompt = notif.params as QueuePromptParams;
        if (!prompt || typeof prompt.text !== "string" || typeof prompt.turn_id !== "string") {
          return;
        }
        for (const fn of this.queuePromptListeners) {
          fn(prompt);
        }
        break;
      }
      case "pair_challenge": {
        const challenge = notif.params as PairChallengeParams;
        if (!challenge || typeof challenge.verify_code !== "string") {
          return;
        }
        for (const fn of this.pairChallengeListeners) {
          fn(challenge);
        }
        break;
      }
      // Unknown notification methods are intentionally ignored: a newer hub
      // must never break an older client (parity.test.tsx convention).
    }
  }

  private handleClose(reason?: string): void {
    if (this.closed) return;
    this.closed = true;
    const err = new Error(reason || "Connection closed");
    for (const [, pending] of this.pending) {
      clearTimeout(pending.timer);
      pending.reject(err);
    }
    this.pending.clear();
    for (const fn of this.closeListeners) {
      fn(reason);
    }
  }
}
