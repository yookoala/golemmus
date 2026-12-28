import { ProtocolMismatchError } from "../wire/client";
import { FingerprintMismatchError } from "../wire/webrtc_transport";

export const RECONNECT_BACKOFF_MS = [1000, 2000, 4000, 8000, 15000] as const;

/**
 * Classifies whether a disconnect / reconnect failure is permanent (should stop
 * auto-retrying and return to ConnectView) vs transient (network drop, tab
 * sleep, ICE timeout, hub restart).
 */
export function isPermanentDisconnectError(err: unknown): boolean {
  if (!err) return false;
  if (err instanceof ProtocolMismatchError) return true;
  if (err instanceof FingerprintMismatchError) return true;
  if (typeof err === "object" && "name" in err) {
    const name = String((err as { name?: unknown }).name || "");
    if (name === "ProtocolMismatchError" || name === "FingerprintMismatchError") {
      return true;
    }
  }
  const msg = (err instanceof Error ? err.message : String(err)).toLowerCase();
  return (
    msg.includes("authentication failed") ||
    msg.includes("pairing denied") ||
    msg.includes("pairing request expired") ||
    msg.includes("invalid token") ||
    msg.includes("fingerprint mismatch")
  );
}

/**
 * Returns true specifically when the error indicates the stored token/credential
 * was rejected (revoked or invalid) and should be cleared from storage.
 */
export function isAuthRejectionError(err: unknown): boolean {
  if (!err) return false;
  const msg = (err instanceof Error ? err.message : String(err)).toLowerCase();
  return msg.includes("authentication failed") || msg.includes("invalid token");
}

export interface ReconnectControllerOptions {
  onAttempt: () => Promise<void> | void;
  onPermanentError?: (err: Error) => void;
  isHidden?: () => boolean;
  backoffMs?: readonly number[];
  jitterFraction?: number;
  setTimer?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>;
  clearTimer?: (handle: ReturnType<typeof setTimeout>) => void;
}

/**
 * Visibility-aware exponential backoff reconnect controller.
 * - Pauses scheduled retries while the browser tab is hidden (document.hidden).
 * - Fires immediately on wake via triggerNow() (visibilitychange / pageshow / online).
 * - Stops immediately on permanent errors (revoked token, protocol/fingerprint mismatch)
 *   or manual stop().
 */
export class ReconnectController {
  private readonly onAttempt: () => Promise<void> | void;
  private readonly onPermanentError?: (err: Error) => void;
  private readonly isHidden: () => boolean;
  private readonly backoffMs: readonly number[];
  private readonly jitterFraction: number;
  private readonly setTimer: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>;
  private readonly clearTimer: (handle: ReturnType<typeof setTimeout>) => void;

  private active = false;
  private inFlight = false;
  private attemptCount = 0;
  private waitingForVisibility = false;
  private timer: ReturnType<typeof setTimeout> | null = null;

  constructor(opts: ReconnectControllerOptions) {
    this.onAttempt = opts.onAttempt;
    this.onPermanentError = opts.onPermanentError;
    this.isHidden =
      opts.isHidden ??
      (() => (typeof document !== "undefined" ? Boolean(document.hidden) : false));
    this.backoffMs = opts.backoffMs ?? RECONNECT_BACKOFF_MS;
    this.jitterFraction = opts.jitterFraction ?? 0.15;
    this.setTimer = opts.setTimer ?? ((fn, ms) => setTimeout(fn, ms));
    this.clearTimer = opts.clearTimer ?? ((h) => clearTimeout(h));
  }

  isActive(): boolean {
    return this.active;
  }

  getAttemptCount(): number {
    return this.attemptCount;
  }

  isWaitingForVisibility(): boolean {
    return this.waitingForVisibility;
  }

  start(): void {
    if (this.active) return;
    this.active = true;
    this.attemptCount = 0;
    this.waitingForVisibility = false;
    this.scheduleNext();
  }

  stop(): void {
    this.active = false;
    this.inFlight = false;
    this.waitingForVisibility = false;
    this.clearPendingTimer();
  }

  recordSuccess(): void {
    this.active = false;
    this.inFlight = false;
    this.attemptCount = 0;
    this.waitingForVisibility = false;
    this.clearPendingTimer();
  }

  recordFailure(err: unknown): void {
    this.inFlight = false;
    if (!this.active) return;
    const error = err instanceof Error ? err : new Error(String(err));
    if (isPermanentDisconnectError(error)) {
      this.stop();
      this.onPermanentError?.(error);
      return;
    }
    this.scheduleNext();
  }

  /**
   * Immediately executes a reconnect attempt if active and not already in flight.
   * Called on tab wake (visibilitychange -> visible, pageshow, online) or user
   * clicking "Retry now".
   */
  triggerNow(): void {
    if (!this.active || this.inFlight) return;
    this.clearPendingTimer();
    this.waitingForVisibility = false;
    this.runAttempt();
  }

  private scheduleNext(): void {
    if (!this.active) return;
    this.clearPendingTimer();

    if (this.isHidden()) {
      this.waitingForVisibility = true;
      return;
    }

    const idx = Math.min(this.attemptCount, this.backoffMs.length - 1);
    const baseDelay = this.backoffMs[idx];
    const jitter =
      this.jitterFraction > 0 ? Math.floor(baseDelay * this.jitterFraction * Math.random()) : 0;
    const delay = baseDelay + jitter;

    this.timer = this.setTimer(() => {
      this.timer = null;
      if (!this.active) return;
      if (this.isHidden()) {
        this.waitingForVisibility = true;
        return;
      }
      this.runAttempt();
    }, delay);
  }

  private runAttempt(): void {
    if (!this.active || this.inFlight) return;
    this.inFlight = true;
    this.attemptCount += 1;
    Promise.resolve()
      .then(() => this.onAttempt())
      .catch((err) => {
        this.recordFailure(err);
      });
  }

  private clearPendingTimer(): void {
    if (this.timer !== null) {
      this.clearTimer(this.timer);
      this.timer = null;
    }
  }
}
