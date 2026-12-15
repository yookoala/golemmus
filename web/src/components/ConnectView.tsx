import { useState } from "preact/hooks";

export interface ConnectViewProps {
  initialToken: string;
  connecting: boolean;
  error: string | null;
  protocolMismatch: string | null;
  onConnect: (token: string) => void;
}

export function ConnectView({
  initialToken,
  connecting,
  error,
  protocolMismatch,
  onConnect,
}: ConnectViewProps) {
  const [token, setToken] = useState(initialToken);

  const handleSubmit = (e: Event) => {
    e.preventDefault();
    if (!token.trim() || connecting) return;
    onConnect(token.trim());
  };

  return (
    <div class="connect-shell">
      <div class="connect-card">
        <div class="connect-brand">
          <span class="brand-glyph">🐹</span>
          <div>
            <h1>Golemmus</h1>
            <p class="muted">Connect to your running golemmus-hub</p>
          </div>
        </div>

        {protocolMismatch && (
          <div class="banner banner-danger" role="alert">
            <strong>Protocol Version Mismatch:</strong> {protocolMismatch}
          </div>
        )}

        {error && !protocolMismatch && (
          <div class="banner banner-danger" role="alert">
            {error}
          </div>
        )}

        <form class="connect-form" onSubmit={handleSubmit}>
          <label class="field-label" for="hub-token-input">
            Hub Token
          </label>
          <input
            id="hub-token-input"
            class="input"
            type="password"
            autocomplete="off"
            placeholder="Paste token from golemmus-hub --print-token"
            value={token}
            onInput={(e) => setToken((e.target as HTMLInputElement).value)}
            disabled={connecting}
            autoFocus
          />
          <button
            type="submit"
            class="btn-primary"
            disabled={connecting || !token.trim()}
          >
            {connecting ? "Connecting…" : "Connect"}
          </button>
        </form>

        <p class="connect-hint muted">
          Tip: run <code>golemmus-hub --print-token</code> to retrieve your hub token.
          Tokens passed via <code>#token=…</code> are scrubbed from browser history immediately.
        </p>
      </div>
    </div>
  );
}
