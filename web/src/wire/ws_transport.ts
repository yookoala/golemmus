import type { WireTransport } from "./transport";

export function defaultWebSocketURL(loc: Location = window.location): string {
  const proto = loc.protocol === "https:" ? "wss:" : "ws:";
  return `${proto}//${loc.host}/ws`;
}

export class WebSocketTransport implements WireTransport {
  private ws: WebSocket;
  private frameHandlers: Array<(frame: string) => void> = [];
  private closeHandlers: Array<(reason?: string) => void> = [];
  private closed = false;

  private constructor(ws: WebSocket) {
    this.ws = ws;
    ws.addEventListener("message", (event) => {
      const raw = typeof event.data === "string" ? event.data : "";
      if (!raw) return;
      for (const line of raw.split("\n")) {
        const trimmed = line.trim();
        if (!trimmed) continue;
        for (const handler of this.frameHandlers) {
          handler(trimmed);
        }
      }
    });
    ws.addEventListener("close", (event) => {
      if (this.closed) return;
      this.closed = true;
      const reason = event.reason || `WebSocket closed (code ${event.code})`;
      for (const handler of this.closeHandlers) {
        handler(reason);
      }
    });
    ws.addEventListener("error", () => {
      // Browser fires close immediately after error; no-op here.
    });
  }

  static connect(url: string = defaultWebSocketURL(), timeoutMs = 10000): Promise<WebSocketTransport> {
    return new Promise((resolve, reject) => {
      const ws = new WebSocket(url);
      let settled = false;
      const timer = setTimeout(() => {
        if (settled) return;
        settled = true;
        try {
          ws.close();
        } catch {
          // ignore
        }
        reject(new Error(`Timed out connecting to ${url}`));
      }, timeoutMs);

      ws.addEventListener("open", () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve(new WebSocketTransport(ws));
      });

      ws.addEventListener("error", () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        reject(new Error(`Failed to connect to ${url}`));
      });

      ws.addEventListener("close", (ev) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        reject(new Error(ev.reason || `Connection rejected (code ${ev.code})`));
      });
    });
  }

  send(frame: string): void {
    if (this.closed || this.ws.readyState !== WebSocket.OPEN) {
      throw new Error("WebSocket transport is closed");
    }
    this.ws.send(frame);
  }

  onFrame(handler: (frame: string) => void): void {
    this.frameHandlers.push(handler);
  }

  onClose(handler: (reason?: string) => void): void {
    this.closeHandlers.push(handler);
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    try {
      this.ws.close(1000, "client close");
    } catch {
      // ignore
    }
    for (const handler of this.closeHandlers) {
      handler("client close");
    }
  }

  async getDiagnostics() {
    return { kind: "ws" as const, label: "WebSocket" };
  }
}
