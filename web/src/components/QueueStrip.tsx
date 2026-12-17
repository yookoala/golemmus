import type { QueueItemView } from "../wire/types";
import { queueStripText } from "../lib/queue_view";

export interface QueueStripProps {
  paused: boolean;
  items: QueueItemView[];
  hasActiveSession: boolean;
  isViewer: boolean;
  disabled?: boolean;
  onOpenQueue: () => void;
  onTogglePause: () => void;
}

/**
 * The one-line queue strip the TUI renders under its input box (plan §9 /
 * §10): the live-item summary ("3 queued: 2 doing · 1 todo", with
 * "(paused)" appended in amber while the auto-advance flag is set) plus the
 * open / queue modal and pause toggle actions. It renders nothing when the
 * queue has no live items — the TUI strip does too.
 */
export function QueueStrip({
  paused,
  items,
  hasActiveSession,
  isViewer,
  disabled = false,
  onOpenQueue,
  onTogglePause,
}: QueueStripProps) {
  const text = queueStripText(items);
  if (!text) return null;

  return (
    <div class="queue-strip" role="status">
      <span class={paused ? "queue-strip-summary queue-strip-paused" : "queue-strip-summary"}>
        {paused ? `${text} (paused)` : text}
      </span>
      <div class="queue-strip-actions">
        <button
          type="button"
          class="btn-ghost btn-xs"
          onClick={onOpenQueue}
          title="Open the instruction queue (/queue)"
        >
          Queue
        </button>
        {hasActiveSession && !isViewer && (
          <button
            type="button"
            class="btn-ghost btn-xs"
            disabled={disabled}
            onClick={onTogglePause}
            title={
              paused
                ? "Resume auto-advance — the earliest todo is claimed next (/queue_unpause)"
                : "Pause auto-advance — queued items stay put (/queue_pause)"
            }
          >
            {paused ? "▶ Resume" : "⏸ Pause"}
          </button>
        )}
      </div>
    </div>
  );
}