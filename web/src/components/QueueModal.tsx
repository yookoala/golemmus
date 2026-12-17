import { useState } from "preact/hooks";
import type { QueueItemView } from "../wire/types";
import { queueLiveItems } from "../lib/queue_view";

export interface QueueModalProps {
  items: QueueItemView[];
  paused: boolean;
  isController: boolean;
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

/**
 * The WebUI /queue overlay (plan §10). It mirrors the TUI queue overlay
 * (pkg/ui/tui/component/queue_overlay_model.go): discarded items are hidden
 * (the terminal sink is history, not a queue position), done items are shown
 * but not editable/reorderable/sent, reorder arrows target full-list indices
 * exactly like queue_reorder's To, and every mutation comes back through the
 * authoritative queue_update broadcast. Manual send only offers todo items,
 * matching the TUI's send key.
 */
export function QueueModal({
  items,
  paused,
  isController,
  onEdit,
  onRemove,
  onReorder,
  onSetPaused,
  onSend,
  onClose,
}: QueueModalProps) {
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editText, setEditText] = useState("");
  const [busy, setBusy] = useState(false);

  const liveItems = queueLiveItems(items);
  const canAct = isController && !busy;

  // The queue_reorder RPC indexes the full item list (discarded items occupy
  // slots but never render or auto-advance), exactly like the TUI's
  // queueReorderTarget — so a visible row's target is its full-list position
  // shifted by the delta, not its rendered row index.
  const fullIndex = (item: QueueItemView): number =>
    items.findIndex((it) => it.id === item.id);
  const reorderTarget = (item: QueueItemView, delta: number): number => {
    const pos = fullIndex(item);
    if (pos < 0) return 0;
    return Math.max(0, Math.min(items.length - 1, pos + delta));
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
          {liveItems.length === 0 ? (
            <div class="muted empty-hint">
              Queue is empty — type while the conversation is busy to queue
              instructions.
            </div>
          ) : (
            <div class="queue-modal-list">
              {liveItems.map((item, idx) => {
                const editable = item.state !== "done" && item.state !== "discarded";
                const isEditing = editingId === item.id;
                return (
                  <div key={item.id} class="parity-row">
                    <div class="parity-row-top">
                      <span>
                        <strong>{idx + 1}.</strong> {summarizeInstruction(item.text)}
                      </span>
                      <span
                        class={`tool-badge ${STATE_CHIP_CLASS[item.state] || "badge-ok"}`}
                      >
                        {item.state}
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
                            if (e.key === "Escape") cancelEdit();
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
                          disabled={!canAct || !editable || fullIndex(item) === 0}
                          onClick={() =>
                            void run(() => onReorder(item.id, reorderTarget(item, -1)))
                          }
                          title="Move up (queue_reorder)"
                        >
                          ↑
                        </button>
                        <button
                          type="button"
                          class="btn-ghost btn-xs"
                          disabled={!canAct || !editable || fullIndex(item) === items.length - 1}
                          onClick={() =>
                            void run(() => onReorder(item.id, reorderTarget(item, 1)))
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