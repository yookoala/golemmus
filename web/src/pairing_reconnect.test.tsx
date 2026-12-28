import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { render } from "preact";
import { App } from "./App";
import type { WireTransport } from "./wire/transport";
import {
  loadHubToken,
  loadLastActiveHubId,
  loadSavedHubs,
  saveHubProfile,
  saveHubToken,
  saveLastActiveHubId,
} from "./storage/hubs";

function makeMemoryStorage(): Storage {
  const store = new Map<string, string>();
  return {
    get length() {
      return store.size;
    },
    clear: () => store.clear(),
    getItem: (k: string) => store.get(k) ?? null,
    key: (i: number) => Array.from(store.keys())[i] ?? null,
    removeItem: (k: string) => store.delete(k),
    setItem: (k: string, v: string) => store.set(k, v),
  };
}

class MockHubTransport implements WireTransport {
  private frameHandlers = new Set<(raw: string) => void>();
  private closeHandlers = new Set<(reason?: string) => void>();
  public sent: Array<{ id: string; method: string; params?: Record<string, unknown> }> = [];
  public closed = false;
  public onSend?: (req: { id: string; method: string; params?: Record<string, unknown> }) => void;

  send(raw: string): void {
    const req = JSON.parse(raw);
    this.sent.push(req);
    this.onSend?.(req);
  }

  emit(obj: unknown): void {
    const raw = JSON.stringify(obj);
    for (const fn of this.frameHandlers) fn(raw);
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    for (const fn of this.closeHandlers) fn("client close");
  }

  drop(reason = "network drop"): void {
    if (this.closed) return;
    this.closed = true;
    for (const fn of this.closeHandlers) fn(reason);
  }

  onFrame(fn: (raw: string) => void): () => void {
    this.frameHandlers.add(fn);
    return () => this.frameHandlers.delete(fn);
  }

  onClose(fn: (reason?: string) => void): () => void {
    this.closeHandlers.add(fn);
    return () => this.closeHandlers.delete(fn);
  }
}

async function waitUntil(pred: () => boolean, timeoutMs = 1500): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (pred()) return;
    await new Promise((r) => setTimeout(r, 15));
  }
  throw new Error("waitUntil timed out");
}

describe("App pairing & auto-reconnect flows", () => {
  let root: HTMLDivElement;

  beforeEach(() => {
    root = document.createElement("div");
    document.body.appendChild(root);
    Object.defineProperty(window, "localStorage", {
      configurable: true,
      value: makeMemoryStorage(),
    });
    Object.defineProperty(window, "sessionStorage", {
      configurable: true,
      value: makeMemoryStorage(),
    });
    window.history.replaceState(null, "", "/");
  });

  afterEach(() => {
    render(null, root);
    root.remove();
  });

  it("Option 1: auto-pairs from #pair= fragment, scrubs hash, and persists device token", async () => {
    window.history.replaceState(null, "", "/#pair=gpc_auto_123");
    const transport = new MockHubTransport();
    transport.onSend = (req) => {
      if (req.method === "auth") {
        expect(req.params?.pair_code).toBe("gpc_auto_123");
        transport.emit({
          id: req.id,
          result: {
            ok: true,
            protocol_version: 1,
            device_token: "gdt_minted_xyz",
            device_id: "dev-auto-1",
            user: { user_id: "alice", display_name: "Alice", device_id: "dev-auto-1" },
          },
        });
      } else if (req.method === "sessions_list") {
        transport.emit({ id: req.id, result: [] });
      } else if (req.method === "sessions_directories") {
        transport.emit({ id: req.id, result: [] });
      } else if (req.method === "ping") {
        transport.emit({ id: req.id, result: { status: "pong", protocol_version: 1 } });
      }
    };

    render(<App connectTransport={async () => transport} />, root);

    await waitUntil(() => loadLastActiveHubId() !== null);
    expect(window.location.hash).toBe("");
    const hubs = loadSavedHubs();
    expect(hubs).toHaveLength(1);
    expect(hubs[0].deviceId).toBe("dev-auto-1");
    expect(loadHubToken(hubs[0].id)).toBe("gdt_minted_xyz");
  });

  it("Option 2: Request Access displays 6-digit verify code and upgrades on approval", async () => {
    const transport = new MockHubTransport();
    let pairReqId = "";
    transport.onSend = (req) => {
      if (req.method === "pair_request") {
        pairReqId = req.id;
        transport.emit({
          method: "pair_challenge",
          params: {
            request_id: "req-1",
            verify_code: "482-917",
            expires_at: new Date(Date.now() + 120000).toISOString(),
          },
        });
      } else if (req.method === "sessions_list") {
        transport.emit({ id: req.id, result: [] });
      } else if (req.method === "sessions_directories") {
        transport.emit({ id: req.id, result: [] });
      } else if (req.method === "ping") {
        transport.emit({ id: req.id, result: { status: "pong", protocol_version: 1 } });
      }
    };

    render(<App connectTransport={async () => transport} />, root);
    const buttons = Array.from(root.querySelectorAll("button"));
    const reqBtn = buttons.find((b) => /Request Access/i.test(b.textContent || ""));
    expect(reqBtn).toBeTruthy();
    reqBtn!.click();

    await waitUntil(() => root.querySelector('[data-testid="pair-verify-code"]')?.textContent === "482-917");

    // Simulate operator approving on the hub:
    transport.emit({
      id: pairReqId,
      result: {
        ok: true,
        protocol_version: 1,
        device_token: "gdt_approved_999",
        device_id: "dev-opt2",
        user: { user_id: "local", display_name: "local", device_id: "dev-opt2" },
      },
    });

    await waitUntil(() => loadSavedHubs().some((h) => h.deviceId === "dev-opt2"));
    const hub = loadSavedHubs().find((h) => h.deviceId === "dev-opt2")!;
    expect(loadHubToken(hub.id)).toBe("gdt_approved_999");
  });

  it("Reload auto-reconnects using lastActiveHubId, re-attaches lastSessionId, and preserves transcript on drop", async () => {
    saveHubProfile({
      id: "hub-saved-1",
      name: "Localhost",
      mode: "ws",
      wsUrl: "ws://localhost/ws",
      deviceId: "dev-persist",
      lastSessionId: "sess-77",
      rememberToken: true,
    });
    saveHubToken("hub-saved-1", "gdt_persisted_tok", true);
    saveLastActiveHubId("hub-saved-1");

    const transport = new MockHubTransport();
    const attachedSessions: string[] = [];
    transport.onSend = (req) => {
      if (req.method === "auth") {
        expect(req.params?.token).toBe("gdt_persisted_tok");
        transport.emit({
          id: req.id,
          result: { ok: true, protocol_version: 1, device_id: "dev-persist" },
        });
      } else if (req.method === "sessions_list") {
        transport.emit({
          id: req.id,
          result: [
            {
              id: "sess-77",
              directory: "/tmp",
              title: "Saved Chat",
              preview: "hello",
              version: 1,
              updated_at: new Date().toISOString(),
              live: false,
              state: "idle",
            },
          ],
        });
      } else if (req.method === "sessions_directories") {
        transport.emit({ id: req.id, result: ["/tmp"] });
      } else if (req.method === "sessions_attach") {
        attachedSessions.push(String(req.params?.session_id));
        transport.emit({
          id: req.id,
          result: { session_id: "sess-77", role: "controller", attach_seq: 1 },
        });
      } else if (req.method === "transcript_tail") {
        transport.emit({
          id: req.id,
          result: {
            window: {
              items: [
                { id: "u1", kind: "user_message", text: "Restored message", state: "succeeded" },
              ],
              turns: [],
              generations: [],
            },
            has_more: false,
            total_items: 1,
          },
        });
      } else if (req.method === "events_subscribe") {
        transport.emit({ id: req.id, result: { attach_seq: 1, oldest_seq: 1 } });
      } else if (req.method === "queue_list") {
        transport.emit({ id: req.id, result: { paused: true, items: [] } });
      } else if (req.method === "ping") {
        transport.emit({ id: req.id, result: { status: "pong", protocol_version: 1 } });
      }
    };

    render(<App connectTransport={async () => transport} />, root);

    await waitUntil(() => attachedSessions.includes("sess-77"));
    expect(root.textContent).toContain("Restored message");

    // Unexpected transport drop enters in-place "reconnecting" while preserving transcript!
    transport.drop("sleep disconnect");
    await waitUntil(() => root.querySelector(".reconnect-banner") !== null);
    expect(root.textContent).toContain("Restored message");
  });

  it("Tab-wake liveness ping failure force-closes half-open socket and triggers reconnect", async () => {
    saveHubProfile({
      id: "hub-wake-1",
      name: "Localhost",
      mode: "ws",
      wsUrl: "ws://localhost/ws",
      deviceId: "dev-wake",
      rememberToken: true,
    });
    saveHubToken("hub-wake-1", "gdt_wake_tok", true);
    saveLastActiveHubId("hub-wake-1");

    const t1 = new MockHubTransport();
    const t2 = new MockHubTransport();
    let connectCalls = 0;
    let failPing = false;

    const wireMock = (t: MockHubTransport) => {
      t.onSend = (req) => {
        if (req.method === "auth") {
          t.emit({ id: req.id, result: { ok: true, protocol_version: 1, device_id: "dev-wake" } });
        } else if (req.method === "sessions_list" || req.method === "sessions_directories") {
          t.emit({ id: req.id, result: [] });
        } else if (req.method === "ping") {
          if (failPing) {
            t.emit({ id: req.id, error: "ping failed" });
          } else {
            t.emit({ id: req.id, result: { status: "pong", protocol_version: 1 } });
          }
        }
      };
    };
    wireMock(t1);
    wireMock(t2);

    render(
      <App
        connectTransport={async () => {
          connectCalls += 1;
          return connectCalls === 1 ? t1 : t2;
        }}
      />,
      root
    );

    await waitUntil(() => t1.sent.some((r) => r.method === "sessions_list"));

    // Simulate half-open socket on tab wake: ping fails on visibilitychange -> visible!
    failPing = true;
    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    document.dispatchEvent(new Event("visibilitychange"));

    await waitUntil(() => t1.closed && root.querySelector(".reconnect-banner") !== null);

    // Click "Retry now" (or wake again) to recover onto t2:
    failPing = false;
    window.dispatchEvent(new Event("online"));
    await waitUntil(() => connectCalls === 2 && root.querySelector(".reconnect-banner") === null);
  });

  it("Mid-auth transient failure during in-place reconnect preserves transcript and recovers on next retry", async () => {
    saveHubProfile({
      id: "hub-midauth-1",
      name: "Localhost",
      mode: "ws",
      wsUrl: "ws://localhost/ws",
      deviceId: "dev-midauth",
      lastSessionId: "sess-99",
      rememberToken: true,
    });
    saveHubToken("hub-midauth-1", "gdt_midauth_tok", true);
    saveLastActiveHubId("hub-midauth-1");

    const t1 = new MockHubTransport();
    const t2 = new MockHubTransport();
    const t3 = new MockHubTransport();
    let connectCalls = 0;

    const wireHealthy = (t: MockHubTransport) => {
      t.onSend = (req) => {
        if (req.method === "auth") {
          t.emit({ id: req.id, result: { ok: true, protocol_version: 1, device_id: "dev-midauth" } });
        } else if (req.method === "sessions_list") {
          t.emit({
            id: req.id,
            result: [
              {
                id: "sess-99",
                directory: "/tmp",
                title: "Mid-Auth Chat",
                preview: "hi",
                version: 1,
                updated_at: new Date().toISOString(),
                live: false,
                state: "idle",
              },
            ],
          });
        } else if (req.method === "sessions_directories") {
          t.emit({ id: req.id, result: ["/tmp"] });
        } else if (req.method === "sessions_attach") {
          t.emit({ id: req.id, result: { session_id: "sess-99", role: "controller", attach_seq: 1 } });
        } else if (req.method === "transcript_tail") {
          t.emit({
            id: req.id,
            result: {
              window: {
                items: [{ id: "u99", kind: "user_message", text: "Keep me visible", state: "succeeded" }],
                turns: [],
                generations: [],
              },
              has_more: false,
              total_items: 1,
            },
          });
        } else if (req.method === "events_subscribe") {
          t.emit({ id: req.id, result: { attach_seq: 1, oldest_seq: 1 } });
        } else if (req.method === "queue_list") {
          t.emit({ id: req.id, result: { paused: true, items: [] } });
        } else if (req.method === "ping") {
          t.emit({ id: req.id, result: { status: "pong", protocol_version: 1 } });
        }
      };
    };

    wireHealthy(t1);
    // t2 drops mid-auth with a transient network error!
    t2.onSend = (req) => {
      if (req.method === "auth") {
        t2.drop("transient mid-auth reset");
      }
    };
    wireHealthy(t3);

    render(
      <App
        connectTransport={async () => {
          connectCalls += 1;
          if (connectCalls === 1) return t1;
          if (connectCalls === 2) return t2;
          return t3;
        }}
      />,
      root
    );

    await waitUntil(() => root.textContent?.includes("Keep me visible") ?? false);

    // Drop t1 -> enters in-place "reconnecting"
    t1.drop("sleep");
    await waitUntil(() => root.querySelector(".reconnect-banner") !== null);

    // Trigger immediate reconnect attempt onto t2 (which fails mid-auth):
    window.dispatchEvent(new Event("online"));
    await waitUntil(() => connectCalls === 2 && t2.closed);
    await new Promise((r) => setTimeout(r, 30));

    // Must STILL be in "reconnecting" with transcript preserved (NOT dropped to ConnectView)!
    expect(root.querySelector(".connect-shell")).toBeNull();
    expect(root.querySelector(".reconnect-banner")).not.toBeNull();
    expect(root.textContent).toContain("Keep me visible");

    // Next retry connects onto t3 and recovers cleanly!
    window.dispatchEvent(new Event("online"));
    await waitUntil(() => connectCalls === 3 && root.querySelector(".reconnect-banner") === null);
    expect(root.textContent).toContain("Keep me visible");
  });

  it("Mount auto-connect with revoked device token clears stored token and lastActiveHubId", async () => {
    saveHubProfile({
      id: "hub-revoked-1",
      name: "Localhost",
      mode: "ws",
      wsUrl: "ws://localhost/ws",
      deviceId: "dev-revoked",
      lastSessionId: "sess-1",
      rememberToken: true,
    });
    saveHubToken("hub-revoked-1", "gdt_revoked_tok", true);
    saveLastActiveHubId("hub-revoked-1");

    const transport = new MockHubTransport();
    transport.onSend = (req) => {
      if (req.method === "auth") {
        transport.emit({ id: req.id, error: "authentication failed" });
      }
    };

    render(<App connectTransport={async () => transport} />, root);

    await waitUntil(() => (root.textContent?.includes("authentication failed") ?? false));
    expect(root.querySelector(".connect-shell")).not.toBeNull();
    expect(loadHubToken("hub-revoked-1")).toBe("");
    expect(loadLastActiveHubId()).toBeNull();
  });
});
