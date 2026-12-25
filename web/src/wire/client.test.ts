import { describe, expect, it, vi } from "vitest";
import type { WireTransport } from "./transport";
import { ProtocolMismatchError, WireClient } from "./client";
import {
  ActorType,
  EventType,
  type EventFrame,
  type QueueNoticeParams,
  type QueuePromptParams,
  type QueueUpdateParams,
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

  it("dispatches queue_update notifications and ignores unknown methods", () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const updates: QueueUpdateParams[] = [];
    client.onQueueUpdate((u) => updates.push(u));

    transport.emitFrame({
      method: "some_future_notification",
      params: { anything: true },
    });
    expect(updates).toHaveLength(0); // unknown events ignored gracefully

    transport.emitFrame({
      method: "queue_update",
      params: {
        paused: true,
        items: [
          {
            id: "q-1",
            text: "first instruction",
            state: "todo",
            auto_count: 0,
            created_at: "2026-12-16T00:00:00Z",
            updated_at: "2026-12-16T00:00:00Z",
            doing_since: "0001-01-01T00:00:00Z",
          },
        ],
      },
    });
    transport.emitFrame({ method: "queue_update", params: { paused: false, items: [] } });
    // Malformed payload (no items array) must be ignored, not crash.
    transport.emitFrame({ method: "queue_update", params: { paused: false } });

    expect(updates).toHaveLength(2);
    expect(updates[0]).toMatchObject({ paused: true });
    expect(updates[0].items[0]).toMatchObject({ id: "q-1", state: "todo" });
    expect(updates[1]).toMatchObject({ paused: false, items: [] });
  });

  it("dispatches queue_notice and queue_prompt notifications and ignores malformed payloads", () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const notices: QueueNoticeParams[] = [];
    const prompts: QueuePromptParams[] = [];
    client.onQueueNotice((n) => notices.push(n));
    client.onQueuePrompt((p) => prompts.push(p));

    transport.emitFrame({
      method: "queue_notice",
      params: { session_id: "s1", text: "queue: item q-0 ready" },
    });
    transport.emitFrame({
      method: "queue_notice",
      params: { session_id: "s1" }, // malformed: missing text
    });
    transport.emitFrame({
      method: "queue_prompt",
      params: {
        session_id: "s1",
        turn_id: "t-1",
        item_id: "user:t-1",
        text: "auto-sent instruction",
      },
    });
    transport.emitFrame({
      method: "queue_prompt",
      params: { session_id: "s1", text: "missing turn_id" }, // malformed
    });

    expect(notices).toEqual([{ session_id: "s1", text: "queue: item q-0 ready" }]);
    expect(prompts).toEqual([
      {
        session_id: "s1",
        turn_id: "t-1",
        item_id: "user:t-1",
        text: "auto-sent instruction",
      },
    ]);
  });

  it("queues RPC methods carry exact wire method names and params", async () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const list = client.queueList();
    const add = client.queueAdd("do the thing");
    const reorder = client.queueReorder("q-2", 0);
    const setPaused = client.queueSetPaused(true);
    const send = client.queueSend("q-3");

    const reqs = transport.sent.map((raw) => JSON.parse(raw));
    expect(reqs.map((r) => r.method)).toEqual([
      "queue_list",
      "queue_add",
      "queue_reorder",
      "queue_set_paused",
      "queue_send",
    ]);
    expect(reqs[1].params).toEqual({ text: "do the thing" });
    expect(reqs[2].params).toEqual({ id: "q-2", to: 0 });
    expect(reqs[3].params).toEqual({ paused: true });
    expect(reqs[4].params).toEqual({ id: "q-3" });

    for (const r of reqs) {
      transport.emitFrame({ id: r.id, result: { paused: false, items: [] } });
    }
    await Promise.all([list, add, reorder, setPaused, send]);
  });

  it("dispatches session_presence notifications and ignores malformed payloads", () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const seen: unknown[] = [];
    client.onSessionPresence((p) => seen.push(p));

    transport.emitFrame({
      method: "session_presence",
      params: { session_id: "s1" }, // malformed: missing participants array
    });
    transport.emitFrame({
      method: "session_presence",
      params: {
        session_id: "s1",
        participants: [
          {
            user_id: "alice",
            display_name: "Alice",
            client_id: "c-1",
            client_kind: "tui",
            role: "controller",
          },
          {
            user_id: "bob",
            display_name: "Bob",
            client_id: "c-2",
            client_kind: "web",
            role: "controller",
          },
        ],
      },
    });

    expect(seen).toHaveLength(1);
    expect(seen[0]).toMatchObject({
      session_id: "s1",
      participants: [
        { user_id: "alice", display_name: "Alice", role: "controller" },
        { user_id: "bob", display_name: "Bob", role: "controller" },
      ],
    });
  });

  it("returns SendResult including queued flag from sendUserMessage", async () => {
    const transport = new MockTransport();
    const client = new WireClient(transport);

    const pending = client.sendUserMessage("hello", "t-1");
    const req = JSON.parse(transport.sent[0]);
    expect(req.method).toBe("send");
    transport.emitFrame({
      id: req.id,
      result: { accepted: true, queued: true },
    });
    const res = await pending;
    expect(res).toEqual({ accepted: true, queued: true });
  });
});
