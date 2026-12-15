import { describe, expect, it } from "vitest";
import { applyEventToTranscript } from "./transcript_reducer";
import type { EventFrame, TranscriptItem } from "../wire/types";

const baseEvent = (overrides: Partial<EventFrame>): EventFrame => ({
  seq: 1,
  kind: "turn",
  actor_id: "a1",
  actor_type: "agent",
  type: "assistant",
  end: false,
  occurred_at: "2026-12-15T10:00:00Z",
  ...overrides,
});

describe("applyEventToTranscript", () => {
  it("appends streaming reasoning then assistant text and finalizes on turn end", () => {
    let items: TranscriptItem[] = [];
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 1, turn_id: "t1", type: "reasoning", content: "thinking..." })
    );
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 2, turn_id: "t1", type: "assistant", content: "Hello " })
    );
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 3, turn_id: "t1", type: "assistant", content: "world!" })
    );
    items = applyEventToTranscript(
      items,
      baseEvent({ seq: 4, turn_id: "t1", type: "", end: true })
    );

    expect(items).toHaveLength(2);
    expect(items[0].kind).toBe("reasoning");
    expect(items[0].state).toBe("succeeded");
    expect(items[0].text).toBe("thinking...");
    expect(items[1].kind).toBe("assistant_text");
    expect(items[1].state).toBe("succeeded");
    expect(items[1].text).toBe("Hello world!");
  });

  it("ignores stamped subagent events on the main transcript", () => {
    const items = applyEventToTranscript(
      [],
      baseEvent({ seq: 1, subagent_id: "sub-1", content: "child text" })
    );
    expect(items).toHaveLength(0);
  });
});
