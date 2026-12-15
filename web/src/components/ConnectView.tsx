import { useState } from "preact/hooks";

export interface ConnectViewProps {
  initialToken: string;
  targetUrl: string;
  connecting: boolean;
  status: string | null;
  error: string | null;
  protocolMismatch: string | null;
  onConnect: (token: string) => void;
}

export function ConnectView({
  initialToken,
  targetUrl,
  connecting,
  status,
  error,
  protocolMismatch,
  onConnect,
}: ConnectViewProps) {
  const [token, setToken] = useState(initialToken);
  const [showToken, setShowToken] = useState(false);

  const handleSubmit = (e: Event) => {
    e.preventDefault();
    if (!token.trim() || connecting) return;
    onConnect(token.trim());
  };

  const updateToken = (e: Event) => {
    setToken((e.target as HTMLInputElement).value);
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

        <div class="connect-target muted">
          <span>Endpoint:</span> <code>{targetUrl}</code>
        </div>

        {status && (
          <div class="banner banner-info" role="status">
            <span class="status-spinner" />
            <span>{status}</span>
          </div>
        )}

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
          <div class="token-input-row">
            <input
              id="hub-token-input"
              class="input"
              type={showToken ? "text" : "password"}
              autocomplete="off"
              placeholder="Paste token from golemmus-hub --print-token"
              value={token}
              onInput={updateToken}
              onChange={updateToken}
              disabled={connecting}
              autoFocus
            />
            <button
              type="button"
              class="btn-ghost btn-sm"
              onClick={() => setShowToken((v) => !v)}
              aria-label={showToken ? "Hide token" : "Show token"}
            >
              {showToken ? "Hide" : "Show"}
            </button>
          </div>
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
