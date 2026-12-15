import { describe, expect, it, vi } from "vitest";
import type { WireTransport } from "./transport";
import { ProtocolMismatchError, WireClient } from "./client";
import {
  ActorType,
  EventType,
  type EventFrame,
  type SessionStateParams,
} from "./types";

class MockTransport implements WireTransport {
  sent: string[] = [];
  closed = false;
  private frameHandlers: Array<(frame: string) => void> = [];
  private closeHandlers: Array<(reason?: string) => void> = [];

  send(frame: string): void {
    if (this.closed) {
      throw new Error("transport closed");
    }
    this.sent.push(frame);
  }

  onFrame(handler: (frame: string) => void): void {
    this.frameHandlers.push(handler);
  }

  onClose(handler: (reason?: string) => void): void {
    this.closeHandlers.push(handler);
  }

  emitFrame(obj: unknown): void {
    const raw = typeof obj === "string" ? obj : JSON.stringify(obj);
    for (const h of this.frameHandlers) {
      h(raw);
    }
  }

  close(reason = "closed"): void {
    if (this.closed) return;
    this.closed = true;
    for (const h of this.closeHandlers) {
      h(reason);
    }
  }
}

describe("WireClient", () => {
  it("demultiplexes out-of-order RPC responses by id", async () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const p1 = client.ping();
    const p2 = client.sessionsDirectories();

    const req1 = JSON.parse(transport.sent[0]);
    const req2 = JSON.parse(transport.sent[1]);
    expect(req1.method).toBe("ping");
    expect(req2.method).toBe("sessions_directories");

    // Respond out of order.
    transport.emitFrame({ id: req2.id, result: ["/repo/a", "/repo/b"] });
    transport.emitFrame({ id: req1.id, result: { status: "pong", protocol_version: 1 } });

    expect(await p2).toEqual(["/repo/a", "/repo/b"]);
    expect(await p1).toEqual({ status: "pong", protocol_version: 1 });
  });

  it("authenticates and verifies protocol_version compatibility", async () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const authPromise = client.authenticate("secret-token");
    const req = JSON.parse(transport.sent[0]);
    expect(req.method).toBe("auth");
    expect(req.params).toEqual({ token: "secret-token" });

    transport.emitFrame({ id: req.id, result: { ok: true, protocol_version: 1 } });
    expect(await authPromise).toEqual({ ok: true, protocol_version: 1 });
  });

  it("throws ProtocolMismatchError when hub protocol_version is too old", async () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const authPromise = client.authenticate("secret-token");
    const req = JSON.parse(transport.sent[0]);
    transport.emitFrame({ id: req.id, result: { ok: true, protocol_version: 0 } });

    await expect(authPromise).rejects.toBeInstanceOf(ProtocolMismatchError);
  });

  it("deduplicates event notifications by lastSeq", () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);
    const seen: number[] = [];
    client.onEvent((ev: EventFrame) => seen.push(ev.seq));

    const makeEvent = (seq: number) => ({
      method: "event",
      params: {
        seq,
        kind: "turn",
        actor_id: "a1",
        actor_type: ActorType.Agent,
        content: `chunk-${seq}`,
        type: EventType.Text,
        end: false,
        occurred_at: new Date().toISOString(),
      },
    });

    transport.emitFrame(makeEvent(5));
    transport.emitFrame(makeEvent(5)); // duplicate
    transport.emitFrame(makeEvent(3)); // older
    transport.emitFrame(makeEvent(6));

    expect(seen).toEqual([5, 6]);
    expect(client.getLastSeq()).toBe(6);
  });

  it("automatically re-subscribes on event_gap and flags tail refresh when needed", () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);
    client.resetSeq(10);

    const gapSpy = vi.fn();
    client.onEventGap(gapSpy);

    transport.emitFrame({
      method: "event_gap",
      params: { from_seq: 11, oldest_seq: 25 },
    });

    expect(gapSpy).toHaveBeenCalledWith({ from_seq: 11, oldest_seq: 25 }, true);
    expect(transport.sent).toHaveLength(1);
    const resub = JSON.parse(transport.sent[0]);
    expect(resub.method).toBe("events_subscribe");
    expect(resub.params).toEqual({ from_seq: 10 });
  });

  it("dispatches session_state and rejects pending RPCs on transport close", async () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const states: SessionStateParams[] = [];
    client.onSessionState((s) => states.push(s));
    const closeSpy = vi.fn();
    client.onClose(closeSpy);

    transport.emitFrame({
      method: "session_state",
      params: { session_id: "s1", role: "viewer", state: "running", unread: false },
    });
    expect(states).toEqual([
      { session_id: "s1", role: "viewer", state: "running", unread: false },
    ]);

    const inflight = client.sessionsTakeover("s1");
    transport.close("network dropped");

    await expect(inflight).rejects.toThrow("network dropped");
    expect(closeSpy).toHaveBeenCalledWith("network dropped");
    expect(client.isClosed()).toBe(true);
  });

  it("times out unanswered RPC calls", async () => {
    vi.useFakeTimers();
    try {
      const transport = new MockTransport();
      const client = new WireClient(transport, { rpcTimeoutMs: 50 });
      const p = client.ping();
      vi.advanceTimersByTime(60);
      await expect(p).rejects.toThrow(/timed out/i);
    } finally {
      vi.useRealTimers();
    }
  });
});
