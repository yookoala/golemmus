import { describe, expect, it } from "vitest";
import {
  applyEventToTranscript,
  applyQueueNoticeToTranscript,
  applyQueuePromptToTranscript,
} from "./transcript_reducer";
import { ActorType, EventType, type EventFrame, type TranscriptItem } from "../wire/types";

const baseEvent = (overrides: Partial<EventFrame>): EventFrame => ({
  seq: 1,
  kind: "turn",
  actor_id: "a1",
  actor_type: ActorType.Agent,
  type: EventType.Text,
  end: false,
  occurred_at: "2026-12-15T10:00:00Z",
  ...overrides,
});

describe("applyEventToTranscript", () => {
  it("appends streaming reasoning (4) then assistant text (1) and finalizes on turn end", () => {
    let items: TranscriptItem[] = [];
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 1, turn_id: "t1", type: EventType.Reasoning, content: "thinking..." })
    );
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 2, turn_id: "t1", type: EventType.Text, content: "Hello " })
    );
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 3, turn_id: "t1", type: EventType.Text, content: "world!" })
    );
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 4, turn_id: "t1", type: EventType.Neutral, end: true })
    );

    expect(items).toHaveLength(2);
    expect(items[0].kind).toBe("reasoning");
    expect(items[0].state).toBe("succeeded");
    expect(items[0].text).toBe("thinking...");
    expect(items[1].kind).toBe("assistant_text");
    expect(items[1].state).toBe("succeeded");
    expect(items[1].text).toBe("Hello world!");
  });

  it("renders EventType.Error (6) as a failed notice", () => {
    const items = applyEventToTranscript(
      [],
      baseEvent({ seq: 5, turn_id: "t1", type: EventType.Error, content: "provider timeout" })
    );
    expect(items).toHaveLength(1);
    expect(items[0].kind).toBe("notice");
    expect(items[0].state).toBe("failed");
    expect(items[0].text).toBe("provider timeout");
  });

  it("maps ToolCallState started -> running -> succeeded and preserves incomplete", () => {
    let items: TranscriptItem[] = [];
    items = applyEventToTranscript(
      items,
      baseEvent({
        seq: 10,
        turn_id: "t2",
        type: EventType.ToolCallRequest,
        tool_call: {
          call_id: "call-1",
          name: "read_file",
          arguments: '{"path":"a.go"}',
          state: "started",
        },
      })
    );
    expect(items).toHaveLength(1);
    expect(items[0].state).toBe("running");
    expect(items[0].finished_at).toBeUndefined();

    items = applyEventToTranscript(
      items,
      baseEvent({
        seq: 11,
        turn_id: "t2",
        type: EventType.ToolCallResponse,
        tool_call: {
          call_id: "call-1",
          name: "read_file",
          arguments: '{"path":"a.go"}',
          result: "package main",
          state: "succeeded",
        },
      })
    );
    expect(items).toHaveLength(1);
    expect(items[0].state).toBe("succeeded");
    expect(items[0].finished_at).toBeDefined();

    items = applyEventToTranscript(
      items,
      baseEvent({
        seq: 12,
        turn_id: "t2",
        type: EventType.ToolCallResponse,
        tool_call: {
          call_id: "call-2",
          name: "bash",
          arguments: '{"command":"sleep 10"}',
          state: "incomplete",
        },
      })
    );
    expect(items).toHaveLength(2);
    expect(items[1].state).toBe("incomplete");
  });

  it("ignores stamped subagent events on the main transcript", () => {
    const items = applyEventToTranscript(
      [],
      baseEvent({ seq: 1, subagent_id: "sub-1", content: "child text" })
    );
    expect(items).toHaveLength(0);
  });

  it("appends live queue notices via applyQueueNoticeToTranscript", () => {
    const items = applyQueueNoticeToTranscript([], {
      session_id: "s1",
      text: "queue: item q-0 ready — /queue_unpause to start, or open /queue",
      created_at: "2026-12-20T12:00:00Z",
    });
    expect(items).toHaveLength(1);
    expect(items[0].kind).toBe("notice");
    expect(items[0].state).toBe("succeeded");
    expect(items[0].text).toContain("item q-0 ready");
  });

  it("appends hub-originated queue prompts idempotently keyed by user:turn_id", () => {
    const prompt = {
      session_id: "s1",
      turn_id: "turn-auto-1",
      item_id: "user:turn-auto-1",
      text: "run full verification",
      model_id: "gpt-4o",
      provider_name: "OpenAI",
      created_at: "2026-12-20T12:00:01Z",
    };
    let items = applyQueuePromptToTranscript([], prompt);
    items = applyQueuePromptToTranscript(items, prompt);
    expect(items).toHaveLength(1);
    expect(items[0].id).toBe("user:turn-auto-1");
    expect(items[0].kind).toBe("user_message");
    expect(items[0].text).toBe("run full verification");
  });

  it("applies user_prompt events idempotently with author attribution", () => {
    const ev = {
      seq: 10,
      kind: "user_prompt",
      actor_id: "agent-1",
      actor_type: 2 as const,
      author_id: "alice",
      author_name: "Alice",
      turn_id: "turn-remote-1",
      content: "hello from alice",
      model_state: { provider_key: "p", provider_name: "Prov", model_id: "m1" },
      type: 0 as never,
      end: false,
      occurred_at: "2026-12-25T00:00:00Z",
    };

    const once = applyEventToTranscript([], ev);
    expect(once).toHaveLength(1);
    expect(once[0]).toMatchObject({
      id: "user:turn-remote-1",
      turn_id: "turn-remote-1",
      kind: "user_message",
      text: "hello from alice",
      author_id: "alice",
      author_name: "Alice",
      model: "m1",
      provider: "Prov",
    });

    const twice = applyEventToTranscript(once, ev);
    expect(twice).toHaveLength(1);
  });
});
