export interface TransportDiagnostics {
  kind: "ws" | "webrtc-direct" | "webrtc-relay" | "webrtc";
  label: string;
}

/**
 * Pluggable transport interface for Golemmus pkg/wire JSON-RPC frames.
 * Phase 2 implements WebSocketTransport; Phase 3 adds WebRTCTransport
 * without modifying WireClient or any UI component.
 */
export interface WireTransport {
  send(frame: string): void;
  onFrame(handler: (frame: string) => void): void;
  onClose(handler: (reason?: string) => void): void;
  close(): void;
  getDiagnostics?(): Promise<TransportDiagnostics>;
}
