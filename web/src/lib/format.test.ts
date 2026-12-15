import { describe, expect, it } from "vitest";
import { formatRelativeTimestamp, formatTokens } from "./format";

describe("formatRelativeTimestamp", () => {
  const now = new Date(2026, 11, 15, 14, 30, 0); // 2026-12-15 14:30

  it("formats Today HH:MM", () => {
    const d = new Date(2026, 11, 15, 9, 5, 0);
    expect(formatRelativeTimestamp(d.toISOString(), now)).toBe("Today 09:05");
  });

  it("formats Yesterday HH:MM", () => {
    const d = new Date(2026, 11, 14, 18, 45, 0);
    expect(formatRelativeTimestamp(d.toISOString(), now)).toBe("Yesterday 18:45");
  });

  it("formats N days ago for 2..6 days", () => {
    const d = new Date(2026, 11, 12, 10, 0, 0);
    expect(formatRelativeTimestamp(d.toISOString(), now)).toBe("3 days ago");
  });

  it("formats YYYY-MM-DD for older dates", () => {
    const d = new Date(2026, 10, 20, 10, 0, 0);
    expect(formatRelativeTimestamp(d.toISOString(), now)).toBe("2026-11-20");
  });
});

describe("formatTokens", () => {
  it("formats small, k, and M token counts", () => {
    expect(formatTokens(420)).toBe("420");
    expect(formatTokens(12400)).toBe("12.4k");
    expect(formatTokens(1_500_000)).toBe("1.5M");
  });
});
