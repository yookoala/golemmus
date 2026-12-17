import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import type { QueueItemView } from "../wire/types";
import { queueCounts, queueStripText, queueLiveItems } from "../lib/queue_view";
import { QueueStrip } from "./QueueStrip";

const item = (id: string, state: QueueItemView["state"]): QueueItemView => ({
  id,
  text: `instruction ${id}`,
  state,
  auto_count: 0,
  created_at: "2026-12-16T00:00:00Z",
  updated_at: "2026-12-16T00:00:00Z",
  doing_since: "0001-01-01T00:00:00Z",
});

describe("queue_view helpers", () => {
  it("counts only live items — done and discarded are history", () => {
    const items = [
      item("q-1", "todo"),
      item("q-2", "doing"),
      item("q-3", "pending_user"),
      item("q-4", "done"),
      item("q-5", "discarded"),
    ];
    expect(queueCounts(items)).toEqual({ todo: 1, doing: 1, pendingUser: 1, total: 3 });
    expect(queueStripText(items)).toBe("3 queued: 1 doing · 1 todo · 1 pending_user");
    // Only discarded items are dropped — done items still render in the
    // modal (as history rows), mirroring the TUI's liveCount.
    expect(queueLiveItems(items).map((i) => i.id)).toEqual(["q-1", "q-2", "q-3", "q-4"]);
  });

  it("renders nothing when no live items exist", () => {
    expect(queueStripText([item("q-1", "done"), item("q-2", "discarded")])).toBe("");
    expect(queueStripText([])).toBe("");
  });

  it("orders the summary parts doing → todo → pending_user like the TUI", () => {
    const items = [item("a", "todo"), item("b", "doing"), item("c", "todo")];
    expect(queueStripText(items)).toBe("3 queued: 1 doing · 2 todo");
  });
});

describe("QueueStrip", () => {
  it("hides itself when the queue is empty", () => {
    const root = document.createElement("div");
    render(
      <QueueStrip
        paused={false}
        items={[]}
        hasActiveSession={true}
        isViewer={false}
        onOpenQueue={() => {}}
        onTogglePause={() => {}}
      />,
      root
    );
    expect(root.querySelector(".queue-strip")).toBeNull();
  });

  it("renders the count, state breakdown, and paused indicator", () => {
    const root = document.createElement("div");
    render(
      <QueueStrip
        paused={true}
        items={[item("q-1", "todo"), item("q-2", "doing")]}
        hasActiveSession={true}
        isViewer={false}
        onOpenQueue={() => {}}
        onTogglePause={() => {}}
      />,
      root
    );
    expect(root.textContent).toContain("2 queued");
    expect(root.textContent).toContain("(paused)");
    expect(root.querySelector(".queue-strip-paused")).toBeTruthy();
  });

  it("renders the summary without a paused marker when unpaused", () => {
    const root = document.createElement("div");
    render(
      <QueueStrip
        paused={false}
        items={[item("q-1", "todo")]}
        hasActiveSession={true}
        isViewer={false}
        onOpenQueue={() => {}}
        onTogglePause={() => {}}
      />,
      root
    );
    expect(root.textContent).toContain("1 queued: 1 todo");
    expect(root.textContent).not.toContain("(paused)");
  });

  it("dispatches open-queue and pause-toggle callbacks", () => {
    const onOpen = vi.fn();
    const onPause = vi.fn();
    const root = document.createElement("div");
    render(
      <QueueStrip
        paused={false}
        items={[item("q-1", "todo")]}
        hasActiveSession={true}
        isViewer={false}
        onOpenQueue={onOpen}
        onTogglePause={onPause}
      />,
      root
    );
    const queueBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Queue"
    );
    const pauseBtn = Array.from(root.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Pause")
    );
    queueBtn!.click();
    pauseBtn!.click();
    expect(onOpen).toHaveBeenCalled();
    expect(onPause).toHaveBeenCalled();
  });

  it("hides the pause toggle for viewers without an active session gating", () => {
    const root = document.createElement("div");
    render(
      <QueueStrip
        paused={false}
        items={[item("q-1", "todo")]}
        hasActiveSession={true}
        isViewer={true}
        onOpenQueue={() => {}}
        onTogglePause={() => {}}
      />,
      root
    );
    const pauseBtn = Array.from(root.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Pause")
    );
    expect(pauseBtn).toBeUndefined();
  });
});