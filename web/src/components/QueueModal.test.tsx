import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import type { QueueItemView } from "../wire/types";
import { QueueModal } from "./QueueModal";

const item = (id: string, state: QueueItemView["state"]): QueueItemView => ({
  id,
  text: `instruction ${id}`,
  state,
  auto_count: 0,
  created_at: "2026-12-16T00:00:00Z",
  updated_at: "2026-12-16T00:00:00Z",
  doing_since: "0001-01-01T00:00:00Z",
});

function findButton(root: Element, text: string): HTMLButtonElement | undefined {
  return Array.from(root.querySelectorAll("button")).find(
    (b) => b.textContent === text
  ) as HTMLButtonElement | undefined;
}

describe("QueueModal", () => {

  it("renders state chips and hides discarded items (terminal sink)", () => {
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[item("q-1", "todo"), item("q-2", "doing"), item("q-3", "discarded")]}
        paused={false}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    expect(root.textContent).toContain("todo");
    expect(root.textContent).toContain("doing");
    expect(root.textContent).not.toContain("instruction q-3");
    // The empty-state hint only shows with zero live items.
    expect(root.textContent).not.toContain("Queue is empty");
  });

  it("shows the empty-queue hint and a [PAUSED] marker when appropriate", () => {
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[]}
        paused={true}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    expect(root.textContent).toContain("Queue is empty");
    expect(root.textContent).toContain("[PAUSED]");
  });

  it("reorder arrows target adjacent visible neighbor full-list indices and disable on live bounds", async () => {
    // q-0 and q-9 are discarded: they occupy full-list slots (0 and 2) but never render.
    // Live items are q-1 (fullIdx 1) and q-2 (fullIdx 3).
    const items = [
      item("q-0", "discarded"),
      item("q-1", "todo"),
      item("q-9", "discarded"),
      item("q-2", "todo"),
    ];
    const onReorder = vi.fn(async () => {});
    const root = document.createElement("div");
    render(
      <QueueModal
        items={items}
        paused={false}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={onReorder}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const ups = Array.from(root.querySelectorAll("button")).filter((b) => b.textContent === "↑");
    const downs = Array.from(root.querySelectorAll("button")).filter((b) => b.textContent === "↓");

    // First live item q-1 (liveIdx 0, fullIdx 1): ↑ disabled despite fullIdx=1, ↓ enabled -> targets q-2 (fullIdx 3).
    expect(ups[0].disabled).toBe(true);
    expect(downs[0].disabled).toBe(false);
    // Last live item q-2 (liveIdx 1, fullIdx 3): ↓ disabled, ↑ enabled -> targets q-1 (fullIdx 1).
    expect(downs[1].disabled).toBe(true);
    expect(ups[1].disabled).toBe(false);

    downs[0].click();
    await new Promise((r) => setTimeout(r, 10));
    expect(onReorder).toHaveBeenCalledWith("q-1", 3);

    ups[1].click();
    await new Promise((r) => setTimeout(r, 10));
    expect(onReorder).toHaveBeenCalledWith("q-2", 1);
  });

  it("gates mutations by controller role", () => {
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[item("q-1", "todo"), item("q-2", "done")]}
        paused={false}
        isController={false}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    expect(findButton(root, "Discard")?.disabled).toBe(true);
    expect(findButton(root, "Send")?.disabled).toBe(true);
    expect(findButton(root, "⏸ Pause")).toBeUndefined(); // viewers get no pause toggle
    expect(root.textContent).toContain("Viewing only");
  });

  it("hides Send for non-todo items and Edit/Discard for done items", () => {
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[item("q-1", "todo"), item("q-2", "done"), item("q-3", "pending_user")]}
        paused={false}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const sends = Array.from(root.querySelectorAll("button")).filter(
      (b) => b.textContent === "Send"
    );
    const discards = Array.from(root.querySelectorAll("button")).filter(
      (b) => b.textContent === "Discard"
    );
    expect(sends).toHaveLength(1); // only the todo item
    expect(discards).toHaveLength(2); // todo + pending_user, not done
  });

  it("dispatches the pause toggle through onSetPaused", () => {
    const onSetPaused = vi.fn(async () => {});
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[item("q-1", "todo")]}
        paused={true}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={onSetPaused}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    findButton(root, "▶ Resume")!.click();
    expect(onSetPaused).toHaveBeenCalledWith(false);
  });

  it("edits an item inline and submits trimmed text through onEdit", async () => {
    const onEdit = vi.fn(async () => {});
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[item("q-1", "todo")]}
        paused={false}
        isController={true}
        onEdit={onEdit}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    findButton(root, "Edit")!.click();
    await new Promise((r) => setTimeout(r, 50));
    const input = root.querySelector("input.input") as HTMLInputElement;
    expect(input).toBeTruthy();
    input.value = "   rewritten instruction   ";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await new Promise((r) => setTimeout(r, 50));
    findButton(root, "Save")!.click();
    await new Promise((r) => setTimeout(r, 50));
    expect(onEdit).toHaveBeenCalledWith("q-1", "rewritten instruction");
  });

  it("closes on backdrop click", () => {
    const onClose = vi.fn();
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[]}
        paused={false}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={onClose}
      />,
      root
    );
    const backdrop = root.querySelector(".modal-backdrop") as HTMLElement;
    backdrop.click();
    expect(onClose).toHaveBeenCalled();
  });

  it("displays live ticking elapsed doing duration for active doing items", async () => {
    vi.useFakeTimers();
    try {
      const baseNow = Date.parse("2026-12-20T12:01:23Z");
      vi.setSystemTime(baseNow);
      const doingItem: QueueItemView = {
        ...item("q-doing", "doing"),
        doing_since: "2026-12-20T12:00:00Z",
      };
      const root = document.createElement("div");
      render(
        <QueueModal
          items={[doingItem]}
          paused={false}
          isController={true}
          onEdit={async () => {}}
          onRemove={async () => {}}
          onReorder={async () => {}}
          onSetPaused={async () => {}}
          onSend={async () => {}}
          onClose={() => {}}
        />,
        root
      );
      expect(root.textContent).toContain("doing · 1m 23s");

      vi.advanceTimersByTime(1000);
      await Promise.resolve();
      // Trigger Preact flush by waiting a microtask tick
      render(
        <QueueModal
          items={[doingItem]}
          paused={false}
          isController={true}
          onEdit={async () => {}}
          onRemove={async () => {}}
          onReorder={async () => {}}
          onSetPaused={async () => {}}
          onSend={async () => {}}
          onClose={() => {}}
        />,
        root
      );
      expect(root.textContent).toContain("doing · 1m 24s");
    } finally {
      vi.useRealTimers();
    }
  });

  it("supports inline Add item input wired to onAdd", async () => {
    const onAdd = vi.fn(async () => {});
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[]}
        paused={true}
        isController={true}
        onAdd={onAdd}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const input = root.querySelector('input[aria-label="Add instruction to queue"]') as HTMLInputElement;
    expect(input).toBeTruthy();
    input.value = "  add unit tests  ";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await new Promise((r) => setTimeout(r, 20));
    findButton(root, "Add")!.click();
    await new Promise((r) => setTimeout(r, 20));
    expect(onAdd).toHaveBeenCalledWith("add unit tests");
  });

  it("closes on Escape when not editing, and only cancels edit when editing", async () => {
    const onClose = vi.fn();
    const root = document.createElement("div");
    render(
      <QueueModal
        items={[item("q-1", "todo")]}
        paused={false}
        isController={true}
        onEdit={async () => {}}
        onRemove={async () => {}}
        onReorder={async () => {}}
        onSetPaused={async () => {}}
        onSend={async () => {}}
        onClose={onClose}
      />,
      root
    );
    // Enter edit mode first: Escape must NOT close the modal.
    findButton(root, "Edit")!.click();
    await new Promise((r) => setTimeout(r, 20));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(onClose).not.toHaveBeenCalled();

    // Cancel editing via Cancel button, then press Escape: modal closes.
    findButton(root, "Cancel")!.click();
    await new Promise((r) => setTimeout(r, 20));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(onClose).toHaveBeenCalledTimes(1);
    render(null, root);
  });
});