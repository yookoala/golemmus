import {
  EventType,
  type EventFrame,
  type QueueNoticeParams,
  type QueuePromptParams,
  type ToolCallState,
  type TranscriptItem,
  type TranscriptState,
} from "../wire/types";

/**
 * Applies a live hub EventFrame to the local transcript item list so streaming
 * assistant text, reasoning, tool calls, and notices update smoothly in real
 * time alongside windowed transcript_tail pages.
 */
export function applyEventToTranscript(
  items: TranscriptItem[],
  ev: EventFrame
): TranscriptItem[] {
  // Skip child subagent events from main transcript (matches pkg/hub projector).
  if (ev.subagent_id) {
    return items;
  }

  if (ev.kind === "user_prompt") {
    const text = (ev.content || "").trim();
    if (!text) {
      return items;
    }
    const itemId = ev.turn_id ? `user:${ev.turn_id}` : "";
    if (itemId && items.some((it) => it.id === itemId)) {
      return items;
    }
    return [
      ...items,
      {
        id: itemId || `live-user-${ev.seq}`,
        turn_id: ev.turn_id || `turn-${ev.seq}`,
        kind: "user_message",
        state: "succeeded",
        text: ev.content || "",
        model: ev.model_state?.model_id,
        provider: ev.model_state?.provider_name,
        author_id: ev.author_id,
        author_name: ev.author_name,
        started_at: ev.occurred_at,
        finished_at: ev.occurred_at,
      },
    ];
  }

  if (ev.kind === "command" && ev.command) {
    if (
      (ev.command.name === "models" || ev.command.name === "agents") &&
      (ev.command.status === "canceled" || ev.command.status === "superseded")
    ) {
      return items;
    }
    const msg = ev.command.message || `${ev.command.name}: ${ev.command.status}`;
    return [
      ...items,
      {
        id: `live-cmd-${ev.seq}`,
        turn_id: ev.turn_id || `cmd-${ev.seq}`,
        kind: "notice",
        state: ev.command.status === "failed" ? "failed" : "succeeded",
        text: msg,
        started_at: ev.occurred_at,
        finished_at: ev.occurred_at,
      },
    ];
  }

  if (ev.kind && ev.kind !== "turn") {
    return items;
  }

  // Tool call event
  if (ev.tool_call) {
    const tc = ev.tool_call;
    const state = mapToolState(tc.state);
    const idx = items.findIndex(
      (it) => it.kind === "tool_invocation" && it.tool?.call_id === tc.call_id
    );
    const updatedTool = {
      call_id: tc.call_id,
      name: tc.name,
      arguments: tc.arguments,
      intent: tc.intent,
      result: tc.result,
      error: tc.error,
      bash_job_id: tc.bash_job_id,
      bash_state: tc.bash_state,
      bash_exit_code: tc.bash_exit_code,
      output_chunks: tc.output_chunks,
      display: tc.display,
    };
    if (idx >= 0) {
      const next = items.slice();
      next[idx] = {
        ...next[idx],
        state,
        tool: updatedTool,
        finished_at: state === "running" ? undefined : ev.occurred_at,
      };
      return next;
    }
    return [
      ...items,
      {
        id: `live-tool-${tc.call_id}`,
        turn_id: ev.turn_id || `turn-${ev.seq}`,
        generation_id: ev.generation_id,
        kind: "tool_invocation",
        state,
        tool: updatedTool,
        started_at: ev.occurred_at,
        finished_at: state === "running" ? undefined : ev.occurred_at,
      },
    ];
  }

  // Reasoning chunk (EventType.Reasoning = 4)
  if (ev.type === EventType.Reasoning && ev.content) {
    const turnId = ev.turn_id || "live";
    const genId = ev.generation_id || "";
    const last = items[items.length - 1];
    if (
      last &&
      last.kind === "reasoning" &&
      last.turn_id === turnId &&
      (last.generation_id || "") === genId &&
      last.state === "streaming"
    ) {
      const next = items.slice();
      next[next.length - 1] = {
        ...last,
        text: (last.text || "") + ev.content,
      };
      return next;
    }
    return [
      ...items,
      {
        id: `live-reason-${turnId}-${genId}-${ev.seq}`,
        turn_id: turnId,
        generation_id: genId || undefined,
        kind: "reasoning",
        state: "streaming",
        text: ev.content,
        started_at: ev.occurred_at,
      },
    ];
  }

  // Assistant text chunk (EventType.Text = 1)
  if (ev.type === EventType.Text && ev.content) {
    const turnId = ev.turn_id || "live";
    const genId = ev.generation_id || "";
    const next = finishStreamingReasoning(items, turnId, ev.occurred_at);
    const last = next[next.length - 1];
    if (
      last &&
      last.kind === "assistant_text" &&
      last.turn_id === turnId &&
      (last.generation_id || "") === genId &&
      last.state === "streaming"
    ) {
      const updated = next.slice();
      updated[updated.length - 1] = {
        ...last,
        text: (last.text || "") + ev.content,
      };
      return updated;
    }
    return [
      ...next,
      {
        id: `live-asst-${turnId}-${genId}-${ev.seq}`,
        turn_id: turnId,
        generation_id: genId || undefined,
        kind: "assistant_text",
        state: "streaming",
        text: ev.content,
        started_at: ev.occurred_at,
      },
    ];
  }

  // Error notice (EventType.Error = 6)
  if (ev.type === EventType.Error && (ev.content || ev.detail)) {
    return [
      ...items,
      {
        id: `live-err-${ev.seq}`,
        turn_id: ev.turn_id || `turn-${ev.seq}`,
        kind: "notice",
        state: "failed",
        text: ev.content || ev.detail,
        started_at: ev.occurred_at,
        finished_at: ev.occurred_at,
      },
    ];
  }

  // Turn end: finalize any streaming items for this turn.
  if (ev.end) {
    const turnId = ev.turn_id;
    let changed = false;
    const next = items.map((it) => {
      if (
        (it.state === "streaming" || it.state === "running") &&
        (!turnId || it.turn_id === turnId)
      ) {
        changed = true;
        return {
          ...it,
          state: (ev.phase === "canceled" ? "canceled" : "succeeded") as TranscriptState,
          finished_at: ev.occurred_at,
        };
      }
      return it;
    });
    return changed ? next : items;
  }

  return items;
}

/**
 * Appends a live hub-originated queue control notice to the transcript list.
 */
export function applyQueueNoticeToTranscript(
  items: TranscriptItem[],
  notice: QueueNoticeParams
): TranscriptItem[] {
  const text = notice.text.trim();
  if (!text) {
    return items;
  }
  const ts = notice.created_at || new Date().toISOString();
  return [
    ...items,
    {
      id: `live-qnotice-${ts}-${items.length}`,
      turn_id: `qnotice-${items.length}`,
      kind: "notice",
      state: "succeeded",
      text,
      started_at: ts,
      finished_at: ts,
    },
  ];
}

/**
 * Appends a hub-originated user prompt (auto-advance or manual queue_send)
 * idempotently, keyed by item_id ("user:" + turn_id) so duplicate deliveries
 * or local submissions never render twice.
 */
export function applyQueuePromptToTranscript(
  items: TranscriptItem[],
  prompt: QueuePromptParams
): TranscriptItem[] {
  const text = prompt.text.trim();
  if (!text) {
    return items;
  }
  const itemId = prompt.item_id || (prompt.turn_id ? `user:${prompt.turn_id}` : "");
  if (itemId && items.some((it) => it.id === itemId)) {
    return items;
  }
  const ts = prompt.created_at || new Date().toISOString();
  return [
    ...items,
    {
      id: itemId || `live-qprompt-${items.length}`,
      turn_id: prompt.turn_id,
      kind: "user_message",
      state: "succeeded",
      text,
      model: prompt.model_id,
      provider: prompt.provider_name,
      author_id: prompt.author_id,
      author_name: prompt.author_name,
      started_at: ts,
      finished_at: ts,
    },
  ];
}

function finishStreamingReasoning(
  items: TranscriptItem[],
  turnId: string,
  finishedAt: string
): TranscriptItem[] {
  const last = items[items.length - 1];
  if (last && last.kind === "reasoning" && last.turn_id === turnId && last.state === "streaming") {
    const next = items.slice();
    next[next.length - 1] = {
      ...last,
      state: "succeeded",
      finished_at: finishedAt,
    };
    return next;
  }
  return items;
}

function mapToolState(state: ToolCallState | string): TranscriptState {
  switch (state) {
    case "started":
    case "running":
    case "pending":
      return "running";
    case "failed":
    case "error":
      return "failed";
    case "canceled":
    case "cancelled":
      return "canceled";
    case "incomplete":
      return "incomplete";
    case "succeeded":
    default:
      return "succeeded";
  }
}
