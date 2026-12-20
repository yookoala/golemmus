import { useEffect, useState } from "preact/hooks";
import type { QueueItemView } from "../wire/types";

export interface QueueModalProps {
  items: QueueItemView[];
  paused: boolean;
  isController: boolean;
  onAdd?: (text: string) => Promise<void>;
  onEdit: (id: string, text: string) => Promise<void>;
  onRemove: (id: string) => Promise<void>;
  onReorder: (id: string, to: number) => Promise<void>;
  onSetPaused: (paused: boolean) => Promise<void>;
  onSend: (id: string) => Promise<void>;
  onClose: () => void;
}

const STATE_CHIP_CLASS: Record<string, string> = {
  todo: "badge-todo",
  doing: "badge-running",
  pending_user: "badge-wait",
  done: "badge-ok",
};

function summarizeInstruction(raw: string): string {
  const collapsed = raw.trim().split(/\s+/).join(" ");
  return collapsed || "(empty instruction)";
}

function parseDoingSinceMs(doingSince: string): number | null {
  if (!doingSince || doingSince.startsWith("0001-01-01")) {
    return null;
  }
  const parsed = Date.parse(doingSince);
  return Number.isFinite(parsed) ? parsed : null;
}

function formatDoingElapsed(sinceMs: number, nowMs: number): string {
  const totalSec = Math.max(0, Math.floor((nowMs - sinceMs) / 1000));
  const hours = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  if (hours > 0) {
    return `${hours}h ${mins}m ${secs}s`;
  }
  if (mins > 0) {
    return `${mins}m ${secs}s`;
  }
  return `${secs}s`;
}

/**
 * The WebUI /queue overlay (plan §10). It mirrors the TUI queue overlay
 * (pkg/ui/tui/component/queue_overlay_model.go): discarded items are hidden
 * (the terminal sink is history, not a queue position), done items are shown
 * but not editable/reorderable/sent, reorder arrows target the adjacent visible
 * neighbor's full-list index so discarded items never swallow a click, doing
 * items show live elapsed duration, inline add enqueues new instructions, and
 * Escape closes the modal when not editing.
 */
export function QueueModal({
  items,
  paused,
  isController,
  onAdd,
  onEdit,
  onRemove,
  onReorder,
  onSetPaused,
  onSend,
  onClose,
}: QueueModalProps) {
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editText, setEditText] = useState("");
  const [newText, setNewText] = useState("");
  const [busy, setBusy] = useState(false);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const liveEntries = items
    .map((item, fullIdx) => ({ item, fullIdx }))
    .filter(({ item }) => item.state !== "discarded");
  const canAct = isController && !busy;

  const hasTimedDoing = liveEntries.some(
    ({ item }) => item.state === "doing" && parseDoingSinceMs(item.doing_since) !== null
  );

  useEffect(() => {
    if (!hasTimedDoing) return;
    setNowMs(Date.now());
    const id = setInterval(() => setNowMs(Date.now()), 1000);
    return () => clearInterval(id);
  }, [hasTimedDoing]);

  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && editingId === null) {
        onClose();
      }
    };
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [editingId, onClose]);

  // Target the adjacent visible (non-discarded) neighbor's full-list index so
  // interleaved discarded items never absorb a ↑/↓ reorder click.
  const reorderTarget = (liveIdx: number, delta: number): number => {
    const targetLive = Math.max(0, Math.min(liveEntries.length - 1, liveIdx + delta));
    return liveEntries[targetLive]?.fullIdx ?? 0;
  };

  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    try {
      await fn();
    } finally {
      setBusy(false);
    }
  };

  const openEdit = (item: QueueItemView) => {
    setEditingId(item.id);
    setEditText(item.text);
  };

  const submitEdit = async () => {
    if (!editingId || !editText.trim()) return;
    const id = editingId;
    setEditingId(null);
    await run(() => onEdit(id, editText.trim()));
  };

  const cancelEdit = () => setEditingId(null);

  const submitAdd = async () => {
    if (!onAdd || !newText.trim()) return;
    const trimmed = newText.trim();
    await run(async () => {
      await onAdd(trimmed);
      setNewText("");
    });
  };

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="Instruction Queue"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>
            Instruction Queue
            {paused && <span class="queue-strip-paused"> [PAUSED]</span>}
          </h3>
          <div class="modal-header-actions">
            {isController && (
              <button
                type="button"
                class="btn-ghost btn-xs"
                disabled={busy}
                onClick={() => void run(() => onSetPaused(!paused))}
                title={
                  paused
                    ? "Resume auto-advance — the earliest todo is claimed next"
                    : "Pause auto-advance — queued items stay put"
                }
              >
                {paused ? "▶ Resume" : "⏸ Pause"}
              </button>
            )}
            <button type="button" class="btn-ghost btn-sm" onClick={onClose}>
              ✕
            </button>
          </div>
        </div>

        <div class="modal-body">
          {isController && onAdd && (
            <div class="parity-row-actions queue-modal-add">
              <input
                class="input input-sm"
                type="text"
                placeholder="Add instruction to queue…"
                aria-label="Add instruction to queue"
                value={newText}
                disabled={busy}
                onInput={(e) => setNewText((e.target as HTMLInputElement).value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    void submitAdd();
                  }
                }}
              />
              <button
                type="button"
                class="btn-primary btn-xs"
                disabled={!canAct || !newText.trim()}
                onClick={() => void submitAdd()}
              >
                Add
              </button>
            </div>
          )}

          {liveEntries.length === 0 ? (
            <div class="muted empty-hint">
              Queue is empty — add an instruction above or type while the
              conversation is busy.
            </div>
          ) : (
            <div class="queue-modal-list">
              {liveEntries.map(({ item }, idx) => {
                const editable = item.state !== "done" && item.state !== "discarded";
                const isEditing = editingId === item.id;
                const doingSinceMs =
                  item.state === "doing" ? parseDoingSinceMs(item.doing_since) : null;
                const badgeText =
                  doingSinceMs !== null
                    ? `doing · ${formatDoingElapsed(doingSinceMs, nowMs)}`
                    : item.state;
                return (
                  <div key={item.id} class="parity-row">
                    <div class="parity-row-top">
                      <span>
                        <strong>{idx + 1}.</strong> {summarizeInstruction(item.text)}
                      </span>
                      <span
                        class={`tool-badge ${STATE_CHIP_CLASS[item.state] || "badge-ok"}`}
                      >
                        {badgeText}
                      </span>
                    </div>
                    {isEditing ? (
                      <div class="parity-row-actions">
                        <input
                          class="input input-sm"
                          type="text"
                          value={editText}
                          disabled={busy}
                          onInput={(e) =>
                            setEditText((e.target as HTMLInputElement).value)
                          }
                          onKeyDown={(e) => {
                            if (e.key === "Enter") void submitEdit();
                            if (e.key === "Escape") {
                              e.stopPropagation();
                              cancelEdit();
                            }
                          }}
                        />
                        <button
                          type="button"
                          class="btn-primary btn-xs"
                          disabled={busy || !editText.trim()}
                          onClick={() => void submitEdit()}
                        >
                          Save
                        </button>
                        <button
                          type="button"
                          class="btn-ghost btn-xs"
                          disabled={busy}
                          onClick={cancelEdit}
                        >
                          Cancel
                        </button>
                      </div>
                    ) : (
                      <div class="parity-row-actions">
                        <button
                          type="button"
                          class="btn-ghost btn-xs"
                          disabled={!canAct || !editable || idx === 0}
                          onClick={() =>
                            void run(() => onReorder(item.id, reorderTarget(idx, -1)))
                          }
                          title="Move up (queue_reorder)"
                        >
                          ↑
                        </button>
                        <button
                          type="button"
                          class="btn-ghost btn-xs"
                          disabled={!canAct || !editable || idx === liveEntries.length - 1}
                          onClick={() =>
                            void run(() => onReorder(item.id, reorderTarget(idx, 1)))
                          }
                          title="Move down (queue_reorder)"
                        >
                          ↓
                        </button>
                        {editable && (
                          <button
                            type="button"
                            class="btn-ghost btn-xs"
                            disabled={!canAct}
                            onClick={() => openEdit(item)}
                          >
                            Edit
                          </button>
                        )}
                        {item.state !== "done" && (
                          <button
                            type="button"
                            class="btn-danger btn-xs"
                            disabled={!canAct}
                            onClick={() => void run(() => onRemove(item.id))}
                            title="Discard this instruction (queue_remove)"
                          >
                            Discard
                          </button>
                        )}
                        {item.state === "todo" && (
                          <button
                            type="button"
                            class="btn-primary btn-xs"
                            disabled={!canAct}
                            onClick={() => void run(() => onSend(item.id))}
                            title="Send this instruction now (queue_send)"
                          >
                            Send
                          </button>
                        )}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
          {paused && (
            <div class="muted">
              Queue paused — auto-advance will not claim items.
            </div>
          )}
          {!isController && (
            <div class="muted">
              Viewing only — the queue's controller must change queue state.
            </div>
          )}
        </div>
      </div>
    </div>
  );
}