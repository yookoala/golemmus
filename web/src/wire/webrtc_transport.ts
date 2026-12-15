import type { TransportDiagnostics, WireTransport } from "./transport";
import { ChunkReassembler, DATA_CHANNEL_LABEL, encodeChunks } from "./chunk";

const DEFAULT_ICE_SERVERS: RTCIceServer[] = [
  { urls: "stun:stun.l.google.com:19302" },
];

const KNOWN_HUBS_STORAGE_KEY = "golemmus_known_hubs_v1";

export class FingerprintMismatchError extends Error {
  readonly expected: string;
  readonly actual: string;

  constructor(expected: string, actual: string) {
    super(
      `DTLS certificate fingerprint mismatch! Expected ${expected || "(none)"}, remote hub presented ${actual || "(missing)"}. Connection aborted before authentication.`
    );
    this.name = "FingerprintMismatchError";
    this.expected = expected;
    this.actual = actual;
  }
}

export function normalizeFingerprint(fp: string): string {
  return fp.trim().toUpperCase();
}

export function extractSDPSha256Fingerprint(sdp: string): string | null {
  const match = /^a=fingerprint:sha-256\s+([0-9a-fA-F:]+)\s*$/im.exec(sdp);
  if (!match) return null;
  return normalizeFingerprint(match[1]);
}

export function getPinnedFingerprint(hubId: string): string | null {
  try {
    const raw = window.localStorage.getItem(KNOWN_HUBS_STORAGE_KEY);
    if (!raw) return null;
    const map = JSON.parse(raw) as Record<string, string>;
    return map[hubId] ? normalizeFingerprint(map[hubId]) : null;
  } catch {
    return null;
  }
}

export function pinFingerprint(hubId: string, fp: string): void {
  try {
    const raw = window.localStorage.getItem(KNOWN_HUBS_STORAGE_KEY);
    const map: Record<string, string> = raw ? (JSON.parse(raw) as Record<string, string>) : {};
    map[hubId] = normalizeFingerprint(fp);
    window.localStorage.setItem(KNOWN_HUBS_STORAGE_KEY, JSON.stringify(map));
  } catch {
    // Ignore storage quota or private browsing errors.
  }
}

export interface SignalSocketLike {
  send(data: string): void;
  close(code?: number, reason?: string): void;
  addEventListener(type: "open", listener: () => void): void;
  addEventListener(type: "message", listener: (ev: { data: unknown }) => void): void;
  addEventListener(type: "error", listener: () => void): void;
  addEventListener(type: "close", listener: (ev: { code?: number; reason?: string }) => void): void;
}

export interface WebRTCConnectOptions {
  signalUrl: string;
  hubId: string;
  expectedFingerprint?: string;
  iceServers?: RTCIceServer[];
  timeoutMs?: number;
  onStatus?: (status: string) => void;
  createPeerConnection?: (cfg: RTCConfiguration) => RTCPeerConnection;
  createSignalSocket?: (url: string) => SignalSocketLike;
  fetchFn?: (input: string, init?: RequestInit) => Promise<Response>;
}

const NTFY_HUB_TOPIC_PREFIX = "golemmus-hub-";
const NTFY_CLIENT_TOPIC_PREFIX = "golemmus-cli-";

export function isNtfySignalURL(raw: string): boolean {
  return /^https?:\/\//i.test(raw.trim());
}

function toNtfyWSBase(httpBase: string): string {
  const trimmed = httpBase.trim().replace(/\/+$/, "");
  if (/^https:\/\//i.test(trimmed)) {
    return "wss://" + trimmed.slice("https://".length);
  }
  if (/^http:\/\//i.test(trimmed)) {
    return "ws://" + trimmed.slice("http://".length);
  }
  return trimmed;
}

function generateClientId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `cli-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

function waitForIceGathering(pc: RTCPeerConnection, timeoutMs = 3000): Promise<void> {
  if (pc.iceGatheringState === "complete") {
    return Promise.resolve();
  }
  return new Promise<void>((resolve) => {
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(finish, timeoutMs);
    const prevState = pc.onicegatheringstatechange;
    pc.onicegatheringstatechange = (ev) => {
      if (typeof prevState === "function") {
        prevState.call(pc, ev);
      }
      if (pc.iceGatheringState === "complete") {
        finish();
      }
    };
    const prevCand = pc.onicecandidate;
    pc.onicecandidate = (ev) => {
      if (typeof prevCand === "function") {
        prevCand.call(pc, ev);
      }
      if (!ev.candidate) {
        finish();
      }
    };
  });
}

function verifyAndPinAnswerFingerprint(
  hubId: string,
  expectedFingerprint: string | undefined,
  sdp: string
): string {
  const actualFp = extractSDPSha256Fingerprint(sdp);
  if (!actualFp) {
    throw new FingerprintMismatchError(expectedFingerprint || "(valid sha-256)", "(missing)");
  }
  const pinnedFp = getPinnedFingerprint(hubId);
  const expectedNorm = expectedFingerprint ? normalizeFingerprint(expectedFingerprint) : "";
  if (expectedNorm && actualFp !== expectedNorm) {
    throw new FingerprintMismatchError(expectedNorm, actualFp);
  }
  if (pinnedFp && actualFp !== pinnedFp) {
    throw new FingerprintMismatchError(pinnedFp, actualFp);
  }
  pinFingerprint(hubId, actualFp);
  return actualFp;
}

interface NtfyEventEnvelope {
  event?: string;
  topic?: string;
  message?: string;
}

interface SignalEnvelope {
  type: string;
  role?: string;
  hub_id?: string;
  client_id?: string;
  sdp?: string;
  candidate?: RTCIceCandidateInit;
  error?: string;
}

export class WebRTCTransport implements WireTransport {
  private pc: RTCPeerConnection;
  private dc: RTCDataChannel;
  private reassembler = new ChunkReassembler();
  private textEncoder = new TextEncoder();
  private textDecoder = new TextDecoder();
  private nextMsgId = 1;
  private frameHandlers: Array<(frame: string) => void> = [];
  private closeHandlers: Array<(reason?: string) => void> = [];
  private closed = false;

  readonly remoteFingerprint: string;

  private constructor(pc: RTCPeerConnection, dc: RTCDataChannel, remoteFingerprint: string) {
    this.pc = pc;
    this.dc = dc;
    this.remoteFingerprint = remoteFingerprint;

    dc.binaryType = "arraybuffer";
    dc.onmessage = (event: MessageEvent) => {
      try {
        const bytes =
          event.data instanceof ArrayBuffer
            ? new Uint8Array(event.data)
            : event.data instanceof Uint8Array
              ? event.data
              : this.textEncoder.encode(String(event.data));
        const frameBytes = this.reassembler.feed(bytes);
        if (!frameBytes) return;
        const text = this.textDecoder.decode(frameBytes);
        for (const line of text.split("\n")) {
          const trimmed = line.trim();
          if (!trimmed) continue;
          for (const h of this.frameHandlers) {
            h(trimmed);
          }
        }
      } catch (err) {
        this.teardown(err instanceof Error ? err.message : "DataChannel frame error");
      }
    };

    dc.onclose = () => {
      this.teardown("WebRTC DataChannel closed");
    };

    pc.oniceconnectionstatechange = () => {
      const state = pc.iceConnectionState;
      if (state === "failed" || state === "disconnected" || state === "closed") {
        this.teardown(`WebRTC ICE ${state}`);
      }
    };
  }

  static connect(opts: WebRTCConnectOptions): Promise<WebRTCTransport> {
    if (isNtfySignalURL(opts.signalUrl)) {
      return WebRTCTransport.connectViaNtfy(opts);
    }
    const {
      signalUrl,
      hubId,
      expectedFingerprint,
      iceServers = DEFAULT_ICE_SERVERS,
      timeoutMs = 20000,
      onStatus,
      createPeerConnection = (cfg) => new RTCPeerConnection(cfg),
      createSignalSocket = (url) => new WebSocket(url) as unknown as SignalSocketLike,
    } = opts;

    return new Promise<WebRTCTransport>((resolve, reject) => {
      let settled = false;
      let remoteDescSet = false;
      const pendingRemoteCandidates: RTCIceCandidateInit[] = [];

      const pc = createPeerConnection({ iceServers });
      const dc = pc.createDataChannel(DATA_CHANNEL_LABEL, { ordered: true });
      dc.binaryType = "arraybuffer";

      onStatus?.(`Connecting to signaling relay ${signalUrl}…`);
      const sig = createSignalSocket(signalUrl);

      const fail = (err: Error) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        try {
          sig.close();
        } catch {
          // ignore
        }
        try {
          dc.close();
        } catch {
          // ignore
        }
        try {
          pc.close();
        } catch {
          // ignore
        }
        reject(err);
      };

      const timer = setTimeout(() => {
        fail(new Error(`WebRTC connection timed out after ${timeoutMs}ms`));
      }, timeoutMs);

      let verifiedFingerprint = "";

      dc.onopen = () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        // Signaling relay is no longer needed once DataChannel is open.
        try {
          sig.close(1000, "handshake complete");
        } catch {
          // ignore
        }
        resolve(new WebRTCTransport(pc, dc, verifiedFingerprint));
      };

      pc.onicecandidate = (ev) => {
        if (!ev.candidate || settled) return;
        try {
          sig.send(
            JSON.stringify({
              type: "ice",
              hub_id: hubId,
              candidate: ev.candidate.toJSON ? ev.candidate.toJSON() : ev.candidate,
            })
          );
        } catch {
          // ignore if signaling already closed
        }
      };

      pc.oniceconnectionstatechange = () => {
        if (!settled && (pc.iceConnectionState === "failed" || pc.iceConnectionState === "closed")) {
          fail(new Error(`WebRTC ICE connection ${pc.iceConnectionState}`));
        }
      };

      sig.addEventListener("open", () => {
        onStatus?.(`Joining hub ${hubId} via signaling…`);
        sig.send(JSON.stringify({ type: "join", role: "client", hub_id: hubId }));
      });

      sig.addEventListener("error", () => {
        fail(new Error(`Failed to connect to signaling relay ${signalUrl}`));
      });

      sig.addEventListener("close", (ev) => {
        if (!settled) {
          fail(new Error(ev.reason || `Signaling relay closed (code ${ev.code ?? 0})`));
        }
      });

      sig.addEventListener("message", (ev) => {
        if (settled) return;
        let msg: SignalEnvelope;
        try {
          msg = JSON.parse(String(ev.data)) as SignalEnvelope;
        } catch {
          return;
        }

        if (msg.type === "error") {
          fail(new Error(msg.error || "Signaling relay error"));
          return;
        }

        if (msg.type === "joined") {
          onStatus?.("Creating WebRTC offer…");
          void pc
            .createOffer()
            .then((offer) => pc.setLocalDescription(offer).then(() => offer))
            .then((offer) => {
              sig.send(
                JSON.stringify({
                  type: "offer",
                  hub_id: hubId,
                  sdp: offer.sdp,
                })
              );
              onStatus?.("Waiting for hub WebRTC answer…");
            })
            .catch((err) => fail(err instanceof Error ? err : new Error(String(err))));
          return;
        }

        if (msg.type === "answer" && msg.sdp) {
          // Strict DTLS SHA-256 fingerprint verification BEFORE setRemoteDescription
          // and BEFORE DataChannel can open or send MethodAuth!
          try {
            verifiedFingerprint = verifyAndPinAnswerFingerprint(
              hubId,
              expectedFingerprint,
              msg.sdp
            );
          } catch (err) {
            fail(err instanceof Error ? err : new Error(String(err)));
            return;
          }
          onStatus?.("DTLS fingerprint verified; opening DataChannel…");

          void pc
            .setRemoteDescription({ type: "answer", sdp: msg.sdp })
            .then(async () => {
              remoteDescSet = true;
              for (const cand of pendingRemoteCandidates.splice(0)) {
                await pc.addIceCandidate(cand);
              }
            })
            .catch((err) => fail(err instanceof Error ? err : new Error(String(err))));
          return;
        }

        if (msg.type === "ice" && msg.candidate) {
          if (remoteDescSet) {
            void pc.addIceCandidate(msg.candidate).catch(() => {});
          } else {
            pendingRemoteCandidates.push(msg.candidate);
          }
        }
      });
    });
  }

  private static connectViaNtfy(opts: WebRTCConnectOptions): Promise<WebRTCTransport> {
    const {
      signalUrl,
      hubId,
      expectedFingerprint,
      iceServers = DEFAULT_ICE_SERVERS,
      timeoutMs = 25000,
      onStatus,
      createPeerConnection = (cfg) => new RTCPeerConnection(cfg),
      createSignalSocket = (url) => new WebSocket(url) as unknown as SignalSocketLike,
      fetchFn = (input, init) => fetch(input, init),
    } = opts;

    const httpBase = signalUrl.trim().replace(/\/+$/, "");
    const wsBase = toNtfyWSBase(httpBase);
    const clientId = generateClientId();
    const clientWSUrl = `${wsBase}/${NTFY_CLIENT_TOPIC_PREFIX}${clientId}/ws`;
    const hubPostUrl = `${httpBase}/${NTFY_HUB_TOPIC_PREFIX}${encodeURIComponent(hubId)}?cache=no`;

    return new Promise<WebRTCTransport>((resolve, reject) => {
      let settled = false;
      let offerSent = false;
      let verifiedFingerprint = "";

      const pc = createPeerConnection({ iceServers });
      const dc = pc.createDataChannel(DATA_CHANNEL_LABEL, { ordered: true });
      dc.binaryType = "arraybuffer";

      onStatus?.(`Subscribing to ntfy signaling (${httpBase})…`);
      const sig = createSignalSocket(clientWSUrl);

      const fail = (err: Error) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        try {
          sig.close();
        } catch {
          // ignore
        }
        try {
          dc.close();
        } catch {
          // ignore
        }
        try {
          pc.close();
        } catch {
          // ignore
        }
        reject(err);
      };

      const timer = setTimeout(() => {
        fail(new Error(`WebRTC ntfy connection timed out after ${timeoutMs}ms`));
      }, timeoutMs);

      dc.onopen = () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        try {
          sig.close(1000, "handshake complete");
        } catch {
          // ignore
        }
        resolve(new WebRTCTransport(pc, dc, verifiedFingerprint));
      };

      pc.oniceconnectionstatechange = () => {
        if (!settled && (pc.iceConnectionState === "failed" || pc.iceConnectionState === "closed")) {
          fail(new Error(`WebRTC ICE connection ${pc.iceConnectionState}`));
        }
      };

      sig.addEventListener("error", () => {
        fail(new Error(`Failed to connect to ntfy server ${httpBase}`));
      });

      sig.addEventListener("close", (ev) => {
        if (!settled) {
          fail(new Error(ev.reason || `ntfy signaling closed (code ${ev.code ?? 0})`));
        }
      });

      sig.addEventListener("message", (ev) => {
        if (settled) return;
        let ntfyEv: NtfyEventEnvelope;
        try {
          ntfyEv = JSON.parse(String(ev.data)) as NtfyEventEnvelope;
        } catch {
          return;
        }

        // Wait for ntfy's "open" event before posting our offer so the answer
        // cannot arrive before our subscription is active.
        if (ntfyEv.event === "open" && !offerSent) {
          offerSent = true;
          onStatus?.("Gathering ICE candidates for WebRTC offer…");
          void pc
            .createOffer()
            .then((offer) => pc.setLocalDescription(offer).then(() => offer))
            .then((offer) => waitForIceGathering(pc, 3000).then(() => pc.localDescription?.sdp || offer.sdp || ""))
            .then(async (sdp) => {
              if (settled) return;
              onStatus?.("Publishing offer via ntfy (cache=no)…");
              const resp = await fetchFn(hubPostUrl, {
                method: "POST",
                headers: { Cache: "no" },
                body: JSON.stringify({ type: "offer", client_id: clientId, sdp }),
              });
              if (!resp.ok) {
                throw new Error(`ntfy offer publish failed (HTTP ${resp.status})`);
              }
              onStatus?.("Waiting for hub WebRTC answer…");
            })
            .catch((err) => fail(err instanceof Error ? err : new Error(String(err))));
          return;
        }

        if (ntfyEv.event !== "message" || !ntfyEv.message) {
          return;
        }

        let msg: SignalEnvelope;
        try {
          msg = JSON.parse(ntfyEv.message) as SignalEnvelope;
        } catch {
          return;
        }
        if (msg.type !== "answer" || !msg.sdp) {
          return;
        }

        // Strict DTLS SHA-256 fingerprint verification BEFORE setRemoteDescription!
        try {
          verifiedFingerprint = verifyAndPinAnswerFingerprint(
            hubId,
            expectedFingerprint,
            msg.sdp
          );
        } catch (err) {
          fail(err instanceof Error ? err : new Error(String(err)));
          return;
        }
        onStatus?.("DTLS fingerprint verified; opening DataChannel…");

        void pc
          .setRemoteDescription({ type: "answer", sdp: msg.sdp })
          .catch((err) => fail(err instanceof Error ? err : new Error(String(err))));
      });
    });
  }

  send(frame: string): void {
    if (this.closed || this.dc.readyState !== "open") {
      throw new Error("WebRTC DataChannel is closed");
    }
    const payload = this.textEncoder.encode(frame);
    const chunks = encodeChunks(this.nextMsgId++, payload);
    for (const chunk of chunks) {
      this.dc.send(chunk as unknown as ArrayBuffer);
    }
  }

  onFrame(handler: (frame: string) => void): void {
    this.frameHandlers.push(handler);
  }

  onClose(handler: (reason?: string) => void): void {
    this.closeHandlers.push(handler);
  }

  close(): void {
    this.teardown("client close");
  }

  async getDiagnostics(): Promise<TransportDiagnostics> {
    try {
      if (typeof this.pc.getStats !== "function") {
        return { kind: "webrtc", label: "WebRTC P2P" };
      }
      const stats = await this.pc.getStats();
      const candidates = new Map<string, { candidateType?: string }>();
      let selectedPair: { localCandidateId?: string; remoteCandidateId?: string } | null = null;

      stats.forEach((report: Record<string, unknown>) => {
        const type = report.type as string | undefined;
        if (type === "local-candidate" || type === "remote-candidate") {
          candidates.set(String(report.id), {
            candidateType: report.candidateType as string | undefined,
          });
        } else if (
          type === "candidate-pair" &&
          (report.state === "succeeded" || report.nominated === true)
        ) {
          selectedPair = {
            localCandidateId: report.localCandidateId as string | undefined,
            remoteCandidateId: report.remoteCandidateId as string | undefined,
          };
        }
      });

      if (selectedPair) {
        const pair = selectedPair as { localCandidateId?: string; remoteCandidateId?: string };
        const local = pair.localCandidateId ? candidates.get(pair.localCandidateId) : undefined;
        const remote = pair.remoteCandidateId ? candidates.get(pair.remoteCandidateId) : undefined;
        if (local?.candidateType === "relay" || remote?.candidateType === "relay") {
          return { kind: "webrtc-relay", label: "WebRTC TURN Relay" };
        }
        return { kind: "webrtc-direct", label: "WebRTC Direct P2P" };
      }
      return { kind: "webrtc", label: "WebRTC P2P" };
    } catch {
      return { kind: "webrtc", label: "WebRTC P2P" };
    }
  }

  private teardown(reason?: string): void {
    if (this.closed) return;
    this.closed = true;
    this.reassembler.reset();
    try {
      this.dc.close();
    } catch {
      // ignore
    }
    try {
      this.pc.close();
    } catch {
      // ignore
    }
    for (const h of this.closeHandlers) {
      h(reason);
    }
  }
}
