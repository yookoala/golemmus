import type { QueueItemView } from "../wire/types";

/**
 * Queue-view helpers shared by the strip and the /queue modal. The rules
 * mirror pkg/ui/tui/queue_flow.go + component/queue_overlay_model.go so both
 * UIs render identically off the same queue_update broadcasts.
 */

// queueCounts summarizes the live items for the one-line strip: done and
// discarded items never count — they are history (TUI queueStripText).
export interface QueueCounts {
  todo: number;
  doing: number;
  pendingUser: number;
  total: number;
}

export function queueCounts(items: QueueItemView[]): QueueCounts {
  let todo = 0;
  let doing = 0;
  let pendingUser = 0;
  for (const item of items) {
    switch (item.state) {
      case "todo":
        todo++;
        break;
      case "doing":
        doing++;
        break;
      case "pending_user":
        pendingUser++;
        break;
      default:
        // done / discarded: history, never a live count
        break;
    }
  }
  return { todo, doing, pendingUser, total: todo + doing + pendingUser };
}

// queueStripText renders "N queued: X doing · Y todo · Z pending_user" or an
// empty string when nothing is live (the strip hides itself; the TUI renders
// nothing at all then).
export function queueStripText(items: QueueItemView[]): string {
  const counts = queueCounts(items);
  if (counts.total === 0) return "";
  const parts: string[] = [];
  if (counts.doing > 0) parts.push(`${counts.doing} doing`);
  if (counts.todo > 0) parts.push(`${counts.todo} todo`);
  if (counts.pendingUser > 0) parts.push(`${counts.pendingUser} pending_user`);
  return `${counts.total} queued: ${parts.join(" · ")}`;
}

// queueLiveItems keeps only the live items (the modal's list and cursor
// domain): discarded items are the terminal sink — history, not a queue
// position (TUI liveCount).
export function queueLiveItems(items: QueueItemView[]): QueueItemView[] {
  return items.filter((item) => item.state !== "discarded");
}

// queueItemEditable mirrors queueItemEditable in the TUI overlay: done and
// discarded items are terminal from the user's perspective (rewind undoes
// done items; re-adding a discarded one is manual), so they cannot be
// reordered, edited, or sent.
export function queueItemEditable(state: string): boolean {
  return state !== "done" && state !== "discarded";
}