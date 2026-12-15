import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  FingerprintMismatchError,
  WebRTCTransport,
  extractSDPSha256Fingerprint,
  type SignalSocketLike,
} from "./webrtc_transport";
import { encodeChunks } from "./chunk";

class FakeSignalSocket implements SignalSocketLike {
  sent: string[] = [];
  closed = false;
  private listeners: Record<string, Array<(ev: unknown) => void>> = {};

  send(data: string): void {
    this.sent.push(data);
  }

  close(): void {
    this.closed = true;
  }

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  addEventListener(type: string, listener: (ev: any) => void): void {
    (this.listeners[type] ||= []).push(listener);
  }

  emit(type: string, ev: unknown = {}): void {
    for (const fn of this.listeners[type] || []) {
      fn(ev);
    }
  }
}

class FakeDataChannel {
  binaryType = "arraybuffer";
  readyState: RTCDataChannelState = "connecting";
  sent: Array<ArrayBuffer | Uint8Array> = [];
  onopen: (() => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onclose: (() => void) | null = null;

  send(data: ArrayBuffer | Uint8Array): void {
    this.sent.push(data);
  }

  close(): void {
    this.readyState = "closed";
  }

  triggerOpen(): void {
    this.readyState = "open";
    this.onopen?.();
  }

  triggerMessage(data: Uint8Array): void {
    this.onmessage?.({ data: data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength) } as MessageEvent);
  }
}

class FakePeerConnection {
  iceConnectionState: RTCIceConnectionState = "new";
  iceGatheringState: RTCIceGatheringState = "complete";
  localDescription: RTCSessionDescriptionInit | null = {
    type: "offer",
    sdp: "v=0\r\na=fingerprint:sha-256 11:22\r\n",
  };
  onicecandidate: ((ev: { candidate: RTCIceCandidate | null }) => void) | null = null;
  oniceconnectionstatechange: (() => void) | null = null;
  onicegatheringstatechange: (() => void) | null = null;
  remoteDescCalled = false;
  closed = false;
  dc = new FakeDataChannel();

  createDataChannel(): RTCDataChannel {
    return this.dc as unknown as RTCDataChannel;
  }

  async createOffer(): Promise<RTCSessionDescriptionInit> {
    return { type: "offer", sdp: "v=0\r\na=fingerprint:sha-256 11:22\r\n" };
  }

  async setLocalDescription(): Promise<void> {}

  async setRemoteDescription(): Promise<void> {
    this.remoteDescCalled = true;
  }

  async addIceCandidate(): Promise<void> {}

  close(): void {
    this.closed = true;
  }
}

describe("WebRTCTransport", () => {
  beforeEach(() => {
    const store = new Map<string, string>();
    Object.defineProperty(window, "localStorage", {
      configurable: true,
      value: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => store.set(k, v),
        removeItem: (k: string) => store.delete(k),
        clear: () => store.clear(),
      },
    });
  });

  it("extracts sha-256 fingerprint from SDP", () => {
    const sdp = "v=0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=fingerprint:sha-256 aa:bb:cc:dd\r\n";
    expect(extractSDPSha256Fingerprint(sdp)).toBe("AA:BB:CC:DD");
  });

  it("aborts immediately on DTLS fingerprint mismatch BEFORE setRemoteDescription or auth", async () => {
    const fakeSig = new FakeSignalSocket();
    const fakePC = new FakePeerConnection();

    const connectPromise = WebRTCTransport.connect({
      signalUrl: "wss://signal.example.com/ws",
      hubId: "hub-pin-test",
      expectedFingerprint: "AA:BB:CC:DD",
      createPeerConnection: () => fakePC as unknown as RTCPeerConnection,
      createSignalSocket: () => fakeSig,
    });

    fakeSig.emit("open");
    fakeSig.emit("message", { data: JSON.stringify({ type: "joined", hub_id: "hub-pin-test", client_id: "c1" }) });
    await Promise.resolve();
    await Promise.resolve();

    // Attacker MITM relay returns SDP with wrong fingerprint.
    fakeSig.emit("message", {
      data: JSON.stringify({
        type: "answer",
        hub_id: "hub-pin-test",
        sdp: "v=0\r\na=fingerprint:sha-256 FF:EE:DD:CC\r\n",
      }),
    });

    await expect(connectPromise).rejects.toBeInstanceOf(FingerprintMismatchError);
    expect(fakePC.remoteDescCalled).toBe(false);
    expect(fakePC.closed).toBe(true);
    expect(fakePC.dc.sent).toHaveLength(0);
  });

  it("verifies fingerprint, opens DataChannel, reassembles multi-chunk frames, and handles ICE failure", async () => {
    const fakeSig = new FakeSignalSocket();
    const fakePC = new FakePeerConnection();

    const connectPromise = WebRTCTransport.connect({
      signalUrl: "wss://signal.example.com/ws",
      hubId: "hub-ok",
      expectedFingerprint: "AA:BB:CC:DD",
      createPeerConnection: () => fakePC as unknown as RTCPeerConnection,
      createSignalSocket: () => fakeSig,
    });

    fakeSig.emit("open");
    fakeSig.emit("message", { data: JSON.stringify({ type: "joined", hub_id: "hub-ok", client_id: "c1" }) });
    await Promise.resolve();
    await Promise.resolve();

    fakeSig.emit("message", {
      data: JSON.stringify({
        type: "answer",
        hub_id: "hub-ok",
        sdp: "v=0\r\na=fingerprint:sha-256 aa:bb:cc:dd\r\n",
      }),
    });
    await Promise.resolve();
    await Promise.resolve();

    fakePC.dc.triggerOpen();
    const transport = await connectPromise;
    expect(transport.remoteFingerprint).toBe("AA:BB:CC:DD");

    // Multi-chunk (>16KB) receive reassembly test.
    const frames: string[] = [];
    transport.onFrame((f) => frames.push(f));
    const largeJSON = JSON.stringify({ id: "rpc-1", result: { blob: "x".repeat(40000) } });
    const chunks = encodeChunks(7, new TextEncoder().encode(largeJSON));
    expect(chunks.length).toBeGreaterThan(2);
    for (const c of chunks) {
      fakePC.dc.triggerMessage(c);
    }
    expect(frames).toEqual([largeJSON]);

    // Send splits frame into chunks.
    transport.send(largeJSON);
    expect(fakePC.dc.sent.length).toBe(chunks.length);

    // ICE failure triggers onClose cleanly.
    const onClose = vi.fn();
    transport.onClose(onClose);
    fakePC.iceConnectionState = "failed";
    fakePC.oniceconnectionstatechange?.();
    expect(onClose).toHaveBeenCalledWith("WebRTC ICE failed");
  });

  it("ntfy mode waits for event=open, POSTs with ?cache=no & Cache: no, and verifies DTLS fingerprint", async () => {
    const fakeSig = new FakeSignalSocket();
    const fakePC = new FakePeerConnection();
    let wsUrlConnected = "";
    const fetchCalls: Array<{ url: string; init?: RequestInit }> = [];
    const fetchFn = vi.fn(async (url: string, init?: RequestInit) => {
      fetchCalls.push({ url, init });
      return new Response("ok", { status: 200 });
    });

    const connectPromise = WebRTCTransport.connect({
      signalUrl: "https://ntfy.sh",
      hubId: "hub-ntfy-1",
      expectedFingerprint: "AA:BB:CC:DD",
      createPeerConnection: () => fakePC as unknown as RTCPeerConnection,
      createSignalSocket: (url) => {
        wsUrlConnected = url;
        return fakeSig;
      },
      fetchFn,
    });

    expect(wsUrlConnected).toMatch(/^wss:\/\/ntfy\.sh\/golemmus-cli-.+\/ws$/);
    // Offer MUST NOT be posted before ntfy emits event="open".
    expect(fetchCalls).toHaveLength(0);

    fakeSig.emit("message", { data: JSON.stringify({ event: "open", topic: "golemmus-cli-x" }) });
    await new Promise((r) => setTimeout(r, 10));

    expect(fetchCalls).toHaveLength(1);
    expect(fetchCalls[0].url).toBe("https://ntfy.sh/golemmus-hub-hub-ntfy-1?cache=no");
    expect((fetchCalls[0].init?.headers as Record<string, string>)?.Cache).toBe("no");
    const offerBody = JSON.parse(String(fetchCalls[0].init?.body));
    expect(offerBody.type).toBe("offer");
    expect(offerBody.client_id).toBeTruthy();

    // Deliver answer via ntfy message event.
    fakeSig.emit("message", {
      data: JSON.stringify({
        event: "message",
        message: JSON.stringify({
          type: "answer",
          sdp: "v=0\r\na=fingerprint:sha-256 aa:bb:cc:dd\r\n",
        }),
      }),
    });
    await new Promise((r) => setTimeout(r, 10));

    expect(fakePC.remoteDescCalled).toBe(true);
    fakePC.dc.triggerOpen();
    const transport = await connectPromise;
    expect(transport.remoteFingerprint).toBe("AA:BB:CC:DD");
    expect(fakeSig.closed).toBe(true);
  });

  it("ntfy mode aborts before setRemoteDescription on DTLS fingerprint mismatch", async () => {
    const fakeSig = new FakeSignalSocket();
    const fakePC = new FakePeerConnection();
    const fetchFn = vi.fn(async () => new Response("ok", { status: 200 }));

    const connectPromise = WebRTCTransport.connect({
      signalUrl: "https://ntfy.sh",
      hubId: "hub-ntfy-mitm",
      expectedFingerprint: "AA:BB:CC:DD",
      createPeerConnection: () => fakePC as unknown as RTCPeerConnection,
      createSignalSocket: () => fakeSig,
      fetchFn,
    });

    fakeSig.emit("message", { data: JSON.stringify({ event: "open" }) });
    await new Promise((r) => setTimeout(r, 10));

    fakeSig.emit("message", {
      data: JSON.stringify({
        event: "message",
        message: JSON.stringify({
          type: "answer",
          sdp: "v=0\r\na=fingerprint:sha-256 DE:AD:BE:EF\r\n",
        }),
      }),
    });

    await expect(connectPromise).rejects.toBeInstanceOf(FingerprintMismatchError);
    expect(fakePC.remoteDescCalled).toBe(false);
    expect(fakePC.closed).toBe(true);
  });
});
