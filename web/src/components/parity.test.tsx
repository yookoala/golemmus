import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import { App } from "../App";
import { WireClient } from "../wire/client";
import type { EventFrame } from "../wire/types";
import type { WireTransport } from "../wire/transport";
import { saveHubProfile, saveHubToken } from "../storage/hubs";
import { SubagentsModal } from "./SubagentsModal";
import { BashJobsModal } from "./BashJobsModal";
import { RewindModal } from "./RewindModal";
import { ExecutorsModal } from "./ExecutorsModal";
import { SessionIOModal } from "./SessionIOModal";

class MockTransport implements WireTransport {
  sent: string[] = [];
  closed = false;
  private frameHandlers: Array<(frame: string) => void> = [];
  private closeHandlers: Array<(reason?: string) => void> = [];

  send(frame: string): void {
    if (this.closed) throw new Error("transport closed");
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
    for (const h of this.frameHandlers) h(raw);
  }

  close(reason = "closed"): void {
    if (this.closed) return;
    this.closed = true;
    for (const h of this.closeHandlers) h(reason);
  }
}

describe("Phase 4 Parity Modals & Viewer Role Gating", () => {
  it("SubagentsModal disables controller actions for viewers and enables for controllers", () => {
    const subs = [
      {
        id: "sa-1",
        description: "Research task",
        state: "running",
        elapsed_seconds: 12.5,
        background: false,
      },
    ];

    const viewerRoot = document.createElement("div");
    render(
      <SubagentsModal
        subagents={subs}
        loading={false}
        isController={false}
        onRefresh={() => {}}
        onInspect={async () => null}
        onBackground={async () => {}}
        onTerminate={async () => {}}
        onClose={() => {}}
      />,
      viewerRoot
    );
    const bgViewer = Array.from(viewerRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Background"
    );
    const killViewer = Array.from(viewerRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Terminate"
    );
    expect(bgViewer?.disabled).toBe(true);
    expect(killViewer?.disabled).toBe(true);

    const ctrlRoot = document.createElement("div");
    const onBg = vi.fn(async () => {});
    render(
      <SubagentsModal
        subagents={subs}
        loading={false}
        isController={true}
        onRefresh={() => {}}
        onInspect={async () => null}
        onBackground={onBg}
        onTerminate={async () => {}}
        onClose={() => {}}
      />,
      ctrlRoot
    );
    const bgCtrl = Array.from(ctrlRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Background"
    );
    expect(bgCtrl?.disabled).toBe(false);
    bgCtrl!.click();
    expect(onBg).toHaveBeenCalledWith("sa-1");
  });

  it("BashJobsModal gates Terminate and Background Active by controller role", () => {
    const jobs = [
      {
        job_id: "job-1",
        command: "npm run watch",
        background: true,
        state: "running",
        started_at: new Date().toISOString(),
      },
    ];
    const root = document.createElement("div");
    render(
      <BashJobsModal
        jobs={jobs}
        loading={false}
        isController={false}
        onRefresh={() => {}}
        onInspect={async () => null}
        onBackgroundActive={async () => {}}
        onTerminate={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const termBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Terminate"
    );
    expect(termBtn?.disabled).toBe(true);
  });

  it("RewindModal gates rewind_execute by controller role and invokes callback", () => {
    const onExec = vi.fn(async () => {});
    const tl = {
      entries: [{ id: "cp-1", kind: "prompt", prompt: "initial prompt" }],
      position: 1,
      has_forward: false,
    };

    const viewerRoot = document.createElement("div");
    render(
      <RewindModal
        timeline={tl}
        loading={false}
        isController={false}
        onPreview={async () => null}
        onExecute={onExec}
        onClose={() => {}}
      />,
      viewerRoot
    );
    const rwViewer = Array.from(viewerRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Rewind here"
    );
    expect(rwViewer?.disabled).toBe(true);

    const ctrlRoot = document.createElement("div");
    render(
      <RewindModal
        timeline={tl}
        loading={false}
        isController={true}
        onPreview={async () => null}
        onExecute={onExec}
        onClose={() => {}}
      />,
      ctrlRoot
    );
    const rwCtrl = Array.from(ctrlRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Rewind here"
    );
    expect(rwCtrl?.disabled).toBe(false);
    rwCtrl!.click();
    expect(onExec).toHaveBeenCalledWith("cp-1", "rewind");
  });

  it("RewindModal renders non-selectable queued instructions section", () => {
    const tl = {
      entries: [{ id: "cp-1", kind: "prompt", prompt: "initial prompt" }],
      queued: [{ id: "q-1", kind: "queued", prompt: "follow up task" }],
      position: 1,
      has_forward: false,
    };
    const root = document.createElement("div");
    render(
      <RewindModal
        timeline={tl}
        loading={false}
        isController={true}
        onPreview={async () => null}
        onExecute={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    expect(root.textContent).toContain("Queued instructions (not rewind targets)");
    expect(root.textContent).toContain("follow up task");
    const rewindBtns = Array.from(root.querySelectorAll("button")).filter(
      (b) => b.textContent === "Rewind here"
    );
    expect(rewindBtns).toHaveLength(1); // only cp-1, never the queued item
  });

  it("ExecutorsModal gates executor_switch and sandbox_start by controller role", () => {
    const data = {
      executors: [{ id: "ssh-1", label: "Devbox", is_remote: true, host: "dev.local", ready: true }],
      profiles: [],
      sandbox_profiles: [{ id: "sb-1", name: "Go", label: "Go 1.24", source_type: "image" }],
    };
    const root = document.createElement("div");
    render(
      <ExecutorsModal
        data={data}
        loading={false}
        isController={false}
        defaultWorkDir="/work"
        onRefresh={() => {}}
        onSwitchExecutor={async () => {}}
        onStartSandbox={async () => {}}
        onCancelSandbox={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const switchBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Switch to Executor"
    );
    const startBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Start Sandbox"
    );
    expect(switchBtn?.disabled).toBe(true);
    expect(startBtn?.disabled).toBe(true);
    // allow_local defaults to false/omitted -> Local Hub Host row is hidden
    expect(root.textContent).not.toContain("Local Hub Host");
  });

  it("ExecutorsModal shows Local Hub Host only when allow_local is true", () => {
    const root = document.createElement("div");
    render(
      <ExecutorsModal
        data={{
          allow_local: true,
          executors: [],
          profiles: [],
          sandbox_profiles: [{ id: "default-devcontainer", name: "Default Devcontainer", label: "Default Devcontainer", source_type: "image" }],
        }}
        loading={false}
        isController={true}
        defaultWorkDir="/work"
        onRefresh={() => {}}
        onSwitchExecutor={async () => {}}
        onStartSandbox={async () => {}}
        onCancelSandbox={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    expect(root.textContent).toContain("Local Hub Host");
    const useLocalBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Use Local"
    );
    expect(useLocalBtn).toBeTruthy();
    expect(useLocalBtn?.disabled).toBe(false);
  });

  it("SessionIOModal triggers sessions_export for active session", () => {
    const onExport = vi.fn(async () => ({ filename: "test.tar.gz", count: 1 }));
    const root = document.createElement("div");
    render(
      <SessionIOModal
        activeSessionId="sess-1"
        onExport={onExport}
        onImport={async () => []}
        onClose={() => {}}
      />,
      root
    );
    const btn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Export Current Session"
    );
    btn!.click();
    expect(onExport).toHaveBeenCalledWith({
      session_ids: ["sess-1"],
      include_checkpoints: true,
    });
  });

  it("App ignores unknown hub notifications gracefully (queue_update tolerance)", async () => {
    // Full attach-path coverage lives in App-level tests; here we pin the
    // convention at the client layer: an unknown notification method must be
    // ignored without breaking the connection or throwing, and a malformed
    // queue_update must be skipped (see wire/client.test.ts).
    const transport = new MockTransport();
    const client = new WireClient(transport);
    const updates: unknown[] = [];
    client.onQueueUpdate((u) => updates.push(u));
    const events: EventFrame[] = [];
    client.onEvent((ev) => events.push(ev));

    expect(() => {
      transport.emitFrame({ method: "future_feature_notification", params: {} });
      transport.emitFrame({ method: "queue_update", params: { paused: "yes" } });
    }).not.toThrow();
    expect(updates).toHaveLength(0);
    expect(events).toHaveLength(0);
    expect(client.isClosed()).toBe(false);
  });

  it("App forwards Saved Hub custom wsUrl to connectTransport", async () => {
    const store = new Map<string, string>();
    const memStorage = {
      get length() {
        return store.size;
      },
      clear: () => store.clear(),
      getItem: (k: string) => store.get(k) ?? null,
      key: (i: number) => Array.from(store.keys())[i] ?? null,
      removeItem: (k: string) => store.delete(k),
      setItem: (k: string, v: string) => store.set(k, v),
    };
    Object.defineProperty(window, "localStorage", { configurable: true, value: memStorage });
    Object.defineProperty(window, "sessionStorage", { configurable: true, value: memStorage });

    saveHubProfile({
      id: "ws-custom-1",
      name: "Custom WS Hub",
      mode: "ws",
      wsUrl: "wss://custom.hub.local:9443/ws",
    });
    saveHubToken("ws-custom-1", "my-custom-token", false);

    const connectTransport = vi.fn(async () => {
      throw new Error("stop-after-url-check");
    });

    const root = document.createElement("div");
    render(<App connectTransport={connectTransport} />, root);

    // Click the Saved Hub chip to populate custom wsUrl + token.
    const chip = root.querySelector(".saved-hub-chip") as HTMLElement;
    expect(chip).toBeTruthy();
    chip.click();
    await new Promise((r) => setTimeout(r, 10));

    // Submit the form.
    const form = root.querySelector("form.connect-form") as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 10));

    expect(connectTransport).toHaveBeenCalledWith("wss://custom.hub.local:9443/ws");
  });

  it("App renders live queue_notice/queue_prompt, closes QueueModal on send, and resets queue on session switch/close", async () => {
    const transport = new MockTransport();
    const originalSend = transport.send.bind(transport);
    transport.send = (raw: string) => {
      originalSend(raw);
      const req = JSON.parse(raw) as { id: string; method: string; params?: Record<string, unknown> };
      queueMicrotask(() => {
        switch (req.method) {
          case "auth":
            transport.emitFrame({ id: req.id, result: { ok: true, protocol_version: 1 } });
            break;
          case "ping":
            transport.emitFrame({ id: req.id, result: { status: "pong", protocol_version: 1 } });
            break;
          case "sessions_list":
            transport.emitFrame({
              id: req.id,
              result: [
                {
                  id: "s1",
                  directory: "/work",
                  title: "Session One",
                  preview: "",
                  version: 1,
                  updated_at: "2026-12-20T00:00:00Z",
                  live: true,
                  state: "attached",
                },
                {
                  id: "s2",
                  directory: "/work",
                  title: "Session Two",
                  preview: "",
                  version: 1,
                  updated_at: "2026-12-20T00:00:01Z",
                  live: true,
                  state: "idle",
                },
              ],
            });
            break;
          case "sessions_directories":
            transport.emitFrame({ id: req.id, result: ["/work"] });
            break;
          case "sessions_attach": {
            const sid = String(req.params?.session_id || "s1");
            transport.emitFrame({
              id: req.id,
              result: { session_id: sid, role: "controller", attach_seq: 0 },
            });
            break;
          }
          case "transcript_tail":
            transport.emitFrame({ id: req.id, result: { window: { items: [] }, total_items: 0 } });
            break;
          case "events_subscribe":
            transport.emitFrame({ id: req.id, result: { attach_seq: 0, oldest_seq: 0 } });
            break;
          case "queue_list":
            transport.emitFrame({
              id: req.id,
              result: {
                paused: false,
                items: [
                  {
                    id: "q-1",
                    text: "ship it",
                    state: "todo",
                    auto_count: 0,
                    created_at: "2026-12-20T00:00:00Z",
                    updated_at: "2026-12-20T00:00:00Z",
                    doing_since: "0001-01-01T00:00:00Z",
                  },
                ],
              },
            });
            break;
          case "queue_send":
            transport.emitFrame({
              id: req.id,
              result: { accepted: true, item_id: "q-1", turn_id: "turn-manual" },
            });
            break;
        }
      });
    };

    const root = document.createElement("div");
    render(<App connectTransport={async () => transport} />, root);

    // Connect with a token.
    const tokenInput = root.querySelector("#hub-token-input") as HTMLInputElement;
    tokenInput.value = "tok-123";
    tokenInput.dispatchEvent(new Event("input", { bubbles: true }));
    await new Promise((r) => setTimeout(r, 10));
    const form = root.querySelector("form.connect-form") as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 40));

    // Attach to Session One.
    const s1Row = Array.from(root.querySelectorAll(".session-item")).find((el) =>
      el.textContent?.includes("Session One")
    ) as HTMLElement | undefined;
    expect(s1Row).toBeTruthy();
    s1Row!.click();
    await new Promise((r) => setTimeout(r, 60));

    // Live queue_notice and queue_prompt render immediately & idempotently.
    transport.emitFrame({
      method: "queue_notice",
      params: { session_id: "s1", text: "queue: item q-1 ready" },
    });
    transport.emitFrame({
      method: "queue_prompt",
      params: {
        session_id: "s1",
        turn_id: "turn-live",
        item_id: "user:turn-live",
        text: "auto dispatched prompt",
      },
    });
    transport.emitFrame({
      method: "queue_prompt",
      params: {
        session_id: "s1",
        turn_id: "turn-live",
        item_id: "user:turn-live",
        text: "auto dispatched prompt",
      },
    });
    await new Promise((r) => setTimeout(r, 30));
    expect(root.textContent).toContain("queue: item q-1 ready");
    expect(root.textContent).toContain("auto dispatched prompt");
    const promptMatches = (root.textContent || "").match(/auto dispatched prompt/g) || [];
    expect(promptMatches).toHaveLength(1);

    // Open QueueModal via Composer's persistent Queue button and send q-1 -> modal closes on success.
    const queueBtn = Array.from(root.querySelectorAll(".composer-actions button")).find(
      (b) => b.textContent === "Queue"
    ) as HTMLButtonElement | undefined;
    expect(queueBtn).toBeTruthy();
    queueBtn!.click();
    await new Promise((r) => setTimeout(r, 30));
    expect(root.querySelector('[aria-label="Instruction Queue"]')).not.toBeNull();

    const sendBtn = Array.from(
      root.querySelector('[aria-label="Instruction Queue"]')!.querySelectorAll("button")
    ).find((b) => b.textContent === "Send");
    expect(sendBtn).toBeTruthy();
    sendBtn!.click();
    await new Promise((r) => setTimeout(r, 40));
    expect(root.querySelector('[aria-label="Instruction Queue"]')).toBeNull();

    // Disconnect resets queue state cleanly.
    transport.close("client close");
    await new Promise((r) => setTimeout(r, 20));
    expect(root.querySelector(".connect-shell")).not.toBeNull();
    render(null, root);
  });
});
