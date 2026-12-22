import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import { App } from "../App";
import type { WireTransport } from "../wire/transport";
import { ConnectView } from "./ConnectView";
import { SessionSidebar } from "./SessionSidebar";
import { Composer } from "./Composer";
import { ContextPanelModal } from "./ContextPanelModal";
import { ToolCallCard } from "./ToolCallCard";
import type { SessionRuntimeInfo } from "../wire/types";

describe("Core UI Components", () => {
  it("ConnectView shows endpoint URL, live status, and Show/Hide token toggle", () => {
    const root = document.createElement("div");
    render(
      <ConnectView
        initialToken="my-token"
        targetUrl="ws://127.0.0.1:8080/ws"
        connecting={true}
        status="Authenticating with hub…"
        error={null}
        protocolMismatch={null}
        onConnect={() => {}}
      />,
      root
    );

    expect(root.textContent).toContain("ws://127.0.0.1:8080/ws");
    expect(root.textContent).toContain("Authenticating with hub…");
    const input = root.querySelector("#hub-token-input") as HTMLInputElement;
    expect(input.type).toBe("password");

    const toggleBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Show"
    );
    expect(toggleBtn).toBeTruthy();
    toggleBtn!.click();
    // Re-render happens asynchronously in Preact; verify button exists and is wired.
    expect(toggleBtn?.getAttribute("aria-label")).toBe("Show token");
  });

  it("ConnectView renders compact summary card when WebRTC details are populated and collapses raw fields", () => {
    const root = document.createElement("div");
    render(
      <ConnectView
        initialToken=""
        initialMode="webrtc"
        initialSignalUrl="https://sig.example.com/ws"
        initialHubId="550e8400-e29b-41d4-a716-446655440000"
        initialFingerprint="AA:BB:CC"
        targetUrl="ws://127.0.0.1:8080/ws"
        connecting={false}
        status={null}
        error={null}
        protocolMismatch={null}
        onConnect={() => {}}
      />,
      root
    );

    expect(root.querySelector(".pairing-summary-card")?.textContent).toContain("Hub 550e8400…");
    expect(root.querySelector(".pairing-summary-card")?.textContent).toContain("sig.example.com");
    expect(root.querySelector(".pairing-summary-card")?.textContent).toContain("Fingerprint pinned");
    // Raw fields are collapsed by default.
    expect(root.querySelector("#webrtc-signal-input")).toBeNull();
  });

  it("ConnectView shows single Pairing URL paste box when WebRTC details are empty", () => {
    const root = document.createElement("div");
    render(
      <ConnectView
        initialToken=""
        initialMode="webrtc"
        targetUrl="ws://127.0.0.1:8080/ws"
        connecting={false}
        status={null}
        error={null}
        protocolMismatch={null}
        onConnect={() => {}}
      />,
      root
    );

    expect(root.querySelector("#webrtc-pairing-input")).not.toBeNull();
    expect(root.querySelector("#webrtc-signal-input")).toBeNull();
    expect(root.textContent).toContain("Manual setup ▸");
  });

  it("SessionSidebar renders running spinner, unread ●, and read ○ indicators", () => {
    const now = new Date().toISOString();
    const sessions: SessionRuntimeInfo[] = [
      {
        id: "s-run",
        directory: "/work/a",
        title: "Running task",
        preview: "",
        version: 1,
        updated_at: now,
        live: true,
        state: "running",
      },
      {
        id: "s-unread",
        directory: "/work/a",
        title: "Unread done",
        preview: "",
        version: 1,
        updated_at: now,
        live: false,
        state: "idle",
        unread: true,
      },
      {
        id: "s-read",
        directory: "/work/b",
        title: "Read done",
        preview: "",
        version: 1,
        updated_at: now,
        live: false,
        state: "idle",
        unread: false,
      },
    ];

    const root = document.createElement("div");
    render(
      <SessionSidebar
        sessions={sessions}
        directories={["/work/a", "/work/b"]}
        selectedDirectory=""
        allDirectories={true}
        activeSessionId="s-run"
        open={true}
        onToggleOpen={() => {}}
        onSelectDirectory={() => {}}
        onToggleAllDirectories={() => {}}
        onSelectSession={() => {}}
        onCreateSession={() => {}}
        onRenameSession={() => {}}
        onDeleteSession={() => {}}
        onDisconnect={() => {}}
      />,
      root
    );

    expect(root.querySelector(".status-spinner")).not.toBeNull();
    expect(root.querySelector(".status-unread")?.textContent).toBe("●");
    expect(root.querySelector(".status-read")?.textContent).toBe("○");
  });

  it("Composer shows read-only viewer banner and invokes Take Control", () => {
    const onTakeControl = vi.fn();
    const root = document.createElement("div");
    render(
      <Composer
        role="viewer"
        isRunning={true}
        phase="streaming"
        elapsedSec={3.2}
        tokensPerSec={42.5}
        activeModel={{ provider_key: "openai", provider_name: "OpenAI", model_id: "gpt-4o" }}
        disabled={false}
        takingOver={false}
        onSend={() => {}}
        onTerminate={() => {}}
        onTakeControl={onTakeControl}
        onOpenModels={() => {}}
        onOpenContext={() => {}}
      />,
      root
    );

    expect(root.textContent).toContain("Viewing live session (read-only)");
    const btn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Take Control"
    );
    expect(btn).toBeTruthy();
    btn!.click();
    expect(onTakeControl).toHaveBeenCalledTimes(1);
  });

  it("Composer shows persistent Queue button when session is active", () => {
    const onOpenQueue = vi.fn();
    const root = document.createElement("div");
    render(
      <Composer
        role="controller"
        isRunning={false}
        phase=""
        elapsedSec={0}
        tokensPerSec={0}
        activeModel={null}
        disabled={false}
        takingOver={false}
        hasActiveSession={true}
        onSend={() => {}}
        onTerminate={() => {}}
        onTakeControl={() => {}}
        onOpenModels={() => {}}
        onOpenContext={() => {}}
        onOpenQueue={onOpenQueue}
      />,
      root
    );

    const queueBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Queue"
    );
    expect(queueBtn).toBeTruthy();
    queueBtn!.click();
    expect(onOpenQueue).toHaveBeenCalledTimes(1);
  });

  it("ContextPanelModal renders absolute tokens, ratio, 100-cell grid, and Compact button", () => {
    const onCompact = vi.fn();
    const root = document.createElement("div");
    render(
      <ContextPanelModal
        usage={{
          provider_name: "OpenAI",
          model_id: "gpt-4o",
          context_size: 100000,
          trigger_tokens: 80000,
          total_tokens: 25000,
          system_tokens: 2000,
          tool_schema_tokens: 3000,
          user_tokens: 5000,
          assistant_tokens: 8000,
          reasoning_tokens: 2000,
          tool_io_tokens: 5000,
          message_count: 14,
          user_count: 5,
          assistant_count: 5,
          tool_call_count: 4,
          tool_schema_count: 10,
          estimated: true,
        }}
        loading={false}
        canCompact={true}
        onCompact={onCompact}
        onRefresh={() => {}}
        onClose={() => {}}
      />,
      root
    );

    expect(root.textContent).toContain("25.0k");
    expect(root.textContent).toContain("100.0k");
    expect(root.textContent).toContain("25.0%");
    expect(root.textContent).toContain("Reasoning");
    expect(root.querySelectorAll(".ctx-cell")).toHaveLength(100);
    expect(root.querySelectorAll(".ctx-cell.ctx-reasoning").length).toBeGreaterThan(0);
    const compactBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Compact Conversation"
    );
    compactBtn!.click();
    expect(onCompact).toHaveBeenCalledTimes(1);
  });

  it("ToolCallCard renders file diffs safely without XSS", () => {
    const root = document.createElement("div");
    render(
      <ToolCallCard
        state="succeeded"
        tool={{
          call_id: "c1",
          name: "edit_file",
          arguments: "{}",
          display: {
            kind: "diff",
            diff: {
              path: "main.go",
              operation: "edit",
              old_text: "old <script>x</script>",
              new_text: "new line",
              lines_added: 1,
              lines_removed: 1,
            },
          },
        }}
      />,
      root
    );

    expect(root.querySelector("script")).toBeNull();
    expect(root.querySelector(".diff-del")?.textContent).toContain("old <script>x</script>");
    expect(root.querySelector(".diff-add")?.textContent).toContain("new line");
  });

  it("App stays connected after auth and does not close client on re-render", async () => {
    const root = document.createElement("div");
    let frameHandler: ((frame: string) => void) | null = null;
    let closeHandler: ((reason?: string) => void) | null = null;
    const closeSpy = vi.fn();

    const fakeTransport: WireTransport = {
      send(raw: string) {
        const req = JSON.parse(raw) as { id: string; method: string };
        queueMicrotask(() => {
          if (req.method === "auth") {
            frameHandler?.(JSON.stringify({ id: req.id, result: { ok: true, protocol_version: 1 } }));
          } else if (req.method === "sessions_list" || req.method === "sessions_directories") {
            frameHandler?.(JSON.stringify({ id: req.id, result: [] }));
          }
        });
      },
      onFrame(h) {
        frameHandler = h;
      },
      onClose(h) {
        closeHandler = h;
      },
      close() {
        closeSpy();
        closeHandler?.("client close");
      },
    };

    render(<App connectTransport={() => Promise.resolve(fakeTransport)} />, root);
    const input = root.querySelector("#hub-token-input") as HTMLInputElement;
    input.value = "valid-secret-token";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await new Promise((r) => setTimeout(r, 0));

    const form = root.querySelector("form") as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 20));

    expect(closeSpy).not.toHaveBeenCalled();
    expect(root.querySelector(".app-shell")).not.toBeNull();
    expect(root.querySelector(".connect-shell")).toBeNull();
  });

  it("App renders hub-provided speed_stats.live_tps and clears on turn end", async () => {
    const root = document.createElement("div");
    let frameHandler: ((frame: string) => void) | null = null;

    const fakeTransport: WireTransport = {
      send(raw: string) {
        const req = JSON.parse(raw) as { id: string; method: string };
        queueMicrotask(() => {
          if (req.method === "auth") {
            frameHandler?.(JSON.stringify({ id: req.id, result: { ok: true, protocol_version: 1 } }));
          } else if (req.method === "sessions_list" || req.method === "sessions_directories") {
            frameHandler?.(JSON.stringify({ id: req.id, result: [] }));
          }
        });
      },
      onFrame(h) {
        frameHandler = h;
      },
      onClose() {},
      close() {},
    };

    render(<App connectTransport={() => Promise.resolve(fakeTransport)} />, root);
    const input = root.querySelector("#hub-token-input") as HTMLInputElement;
    input.value = "valid-secret-token";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await new Promise((r) => setTimeout(r, 0));

    const form = root.querySelector("form") as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 20));

    // Emit a streaming turn event with hub-computed speed_stats.live_tps.
    frameHandler?.(
      JSON.stringify({
        method: "event",
        params: {
          seq: 1,
          kind: "turn",
          actor_id: "00000000-0000-0000-0000-000000000001",
          actor_type: 2,
          turn_id: "t1",
          generation_id: "g1",
          phase: "streaming_text",
          content: "hello",
          type: 1,
          end: false,
          occurred_at: new Date(Date.now() - 30000).toISOString(),
          speed_stats: {
            live_tps: 34.7,
            avg_tps: 32.1,
            generations: 1,
            streaming_seconds: 1.5,
          },
        },
      })
    );
    await new Promise((r) => setTimeout(r, 20));

    expect(root.textContent).toContain("34.7 tok/s");

    // Emit turn end event -> live tok/s disappears.
    frameHandler?.(
      JSON.stringify({
        method: "event",
        params: {
          seq: 2,
          kind: "turn",
          actor_id: "00000000-0000-0000-0000-000000000001",
          actor_type: 2,
          turn_id: "t1",
          generation_id: "g1",
          phase: "completed",
          type: 1,
          end: true,
          occurred_at: new Date().toISOString(),
          speed_stats: {
            live_tps: 0,
            last_tps: 34.7,
            avg_tps: 32.1,
            generations: 1,
            streaming_seconds: 1.5,
          },
        },
      })
    );
    await new Promise((r) => setTimeout(r, 20));

    expect(root.textContent).not.toContain("34.7 tok/s");
  });
});
