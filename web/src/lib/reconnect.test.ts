import { describe, expect, it, vi } from "vitest";
import { ProtocolMismatchError } from "../wire/client";
import { FingerprintMismatchError } from "../wire/webrtc_transport";
import {
  isAuthRejectionError,
  isPermanentDisconnectError,
  RECONNECT_BACKOFF_MS,
  ReconnectController,
} from "./reconnect";

describe("isPermanentDisconnectError", () => {
  it("classifies protocol, fingerprint, and auth failures as permanent", () => {
    expect(isPermanentDisconnectError(new ProtocolMismatchError(0, 1))).toBe(true);
    expect(isPermanentDisconnectError(new FingerprintMismatchError("AA", "BB"))).toBe(true);
    expect(isPermanentDisconnectError(new Error("authentication failed"))).toBe(true);
    expect(isPermanentDisconnectError(new Error("pairing denied"))).toBe(true);
    expect(isAuthRejectionError(new Error("authentication failed"))).toBe(true);
    expect(isAuthRejectionError(new ProtocolMismatchError(0, 1))).toBe(false);
  });

  it("classifies transient network and timeout errors as retryable", () => {
    expect(isPermanentDisconnectError(new Error("WebSocket error"))).toBe(false);
    expect(isPermanentDisconnectError(new Error("RPC ping timed out after 3000ms"))).toBe(false);
    expect(isPermanentDisconnectError(new Error("ICE connection failed"))).toBe(false);
  });
});

describe("ReconnectController", () => {
  it("follows exponential backoff and pauses while hidden, then retries immediately on triggerNow", async () => {
    vi.useFakeTimers();
    try {
      let hidden = false;
      const attempts: number[] = [];
      let shouldFail = true;

      const ctrl = new ReconnectController({
        isHidden: () => hidden,
        jitterFraction: 0,
        onAttempt: async () => {
          attempts.push(Date.now());
          if (shouldFail) {
            throw new Error("socket closed");
          }
          ctrl.recordSuccess();
        },
      });

      ctrl.start();
      // First attempt after 1000ms
      await vi.advanceTimersByTimeAsync(999);
      expect(attempts.length).toBe(0);
      await vi.advanceTimersByTimeAsync(1);
      expect(attempts.length).toBe(1);

      // Second attempt scheduled at 2000ms
      await vi.advanceTimersByTimeAsync(RECONNECT_BACKOFF_MS[1]);
      expect(attempts.length).toBe(2);

      // Tab becomes hidden before 3rd attempt (4000ms): retry must pause!
      hidden = true;
      await vi.advanceTimersByTimeAsync(30000);
      expect(attempts.length).toBe(2);
      expect(ctrl.isWaitingForVisibility()).toBe(true);

      // Tab wakes up and succeeds immediately on triggerNow()
      hidden = false;
      shouldFail = false;
      ctrl.triggerNow();
      await Promise.resolve();
      await Promise.resolve();
      expect(attempts.length).toBe(3);
      expect(ctrl.isActive()).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops immediately on permanent error and notifies callback", async () => {
    vi.useFakeTimers();
    try {
      const permanentSpy = vi.fn();
      let count = 0;
      const ctrl = new ReconnectController({
        isHidden: () => false,
        jitterFraction: 0,
        onPermanentError: permanentSpy,
        onAttempt: async () => {
          count += 1;
          throw new Error("authentication failed");
        },
      });

      ctrl.start();
      await vi.advanceTimersByTimeAsync(1000);
      expect(count).toBe(1);
      expect(ctrl.isActive()).toBe(false);
      expect(permanentSpy).toHaveBeenCalledTimes(1);

      // No further retries
      await vi.advanceTimersByTimeAsync(20000);
      expect(count).toBe(1);
    } finally {
      vi.useRealTimers();
    }
  });
});
