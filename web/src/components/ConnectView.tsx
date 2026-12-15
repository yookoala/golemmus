import { useState } from "preact/hooks";
import type { SavedHubProfile } from "../storage/hubs";
import { loadHubToken } from "../storage/hubs";

export type TransportMode = "ws" | "webrtc";

export interface ConnectSubmitPayload {
  mode: TransportMode;
  token: string;
  wsUrl?: string;
  signalUrl?: string;
  hubId?: string;
  fingerprint?: string;
  profileId?: string;
  profileName?: string;
  rememberToken?: boolean;
}

export interface ConnectViewProps {
  initialToken: string;
  initialMode?: TransportMode;
  initialSignalUrl?: string;
  initialHubId?: string;
  initialFingerprint?: string;
  savedHubs?: SavedHubProfile[];
  targetUrl: string;
  connecting: boolean;
  status: string | null;
  error: string | null;
  protocolMismatch: string | null;
  onDeleteSavedHub?: (id: string) => void;
  onConnect: (payload: ConnectSubmitPayload) => void;
}

export function ConnectView({
  initialToken,
  initialMode = "ws",
  initialSignalUrl = "",
  initialHubId = "",
  initialFingerprint = "",
  savedHubs = [],
  targetUrl,
  connecting,
  status,
  error,
  protocolMismatch,
  onDeleteSavedHub,
  onConnect,
}: ConnectViewProps) {
  const [mode, setMode] = useState<TransportMode>(initialMode);
  const [token, setToken] = useState(initialToken);
  const [showToken, setShowToken] = useState(false);
  const [wsUrl, setWsUrl] = useState(targetUrl);
  const [signalUrl, setSignalUrl] = useState(initialSignalUrl);
  const [hubId, setHubId] = useState(initialHubId);
  const [fingerprint, setFingerprint] = useState(initialFingerprint);
  const [profileId, setProfileId] = useState<string | undefined>(undefined);
  const [profileName, setProfileName] = useState("");
  const [rememberToken, setRememberToken] = useState(false);

  const canSubmit =
    !connecting &&
    token.trim().length > 0 &&
    (mode === "ws" || (signalUrl.trim().length > 0 && hubId.trim().length > 0));

  const handleSubmit = (e: Event) => {
    e.preventDefault();
    if (!canSubmit) return;
    onConnect({
      mode,
      token: token.trim(),
      wsUrl: mode === "ws" ? wsUrl.trim() || targetUrl : undefined,
      signalUrl: mode === "webrtc" ? signalUrl.trim() : undefined,
      hubId: mode === "webrtc" ? hubId.trim() : undefined,
      fingerprint: mode === "webrtc" ? fingerprint.trim() || undefined : undefined,
      profileId,
      profileName: profileName.trim() || undefined,
      rememberToken,
    });
  };

  const selectSavedHub = (hub: SavedHubProfile) => {
    setProfileId(hub.id);
    setProfileName(hub.name);
    setMode(hub.mode);
    if (hub.wsUrl) setWsUrl(hub.wsUrl);
    setSignalUrl(hub.signalUrl || "");
    setHubId(hub.hubId || "");
    // Always load & enforce pinned fingerprint on reconnect from Saved Hubs.
    setFingerprint(hub.pinnedFingerprint || "");
    setRememberToken(Boolean(hub.rememberToken));
    const savedTok = loadHubToken(hub.id);
    if (savedTok) {
      setToken(savedTok);
    }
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

        {savedHubs.length > 0 && (
          <div class="saved-hubs-section">
            <div class="field-label">Saved Hubs</div>
            <div class="saved-hubs-list">
              {savedHubs.map((hub) => (
                <div
                  key={hub.id}
                  class={`saved-hub-chip ${profileId === hub.id ? "saved-hub-chip-active" : ""}`}
                  onClick={() => selectSavedHub(hub)}
                >
                  <div class="saved-hub-info">
                    <strong>{hub.name}</strong>
                    <span class="muted">
                      {hub.mode === "webrtc" ? "WebRTC" : "WS"}
                      {hub.pinnedFingerprint ? " · pinned" : ""}
                    </span>
                  </div>
                  {onDeleteSavedHub && (
                    <button
                      type="button"
                      class="btn-ghost btn-xs btn-danger-text"
                      aria-label={`Remove ${hub.name}`}
                      onClick={(e) => {
                        e.stopPropagation();
                        onDeleteSavedHub(hub.id);
                        if (profileId === hub.id) setProfileId(undefined);
                      }}
                    >
                      ✕
                    </button>
                  )}
                </div>
              ))}
            </div>
          </div>
        )}

        <div class="mode-tabs" role="tablist" aria-label="Connection transport">
          <button
            type="button"
            role="tab"
            aria-selected={mode === "ws"}
            class={`mode-tab ${mode === "ws" ? "mode-tab-active" : ""}`}
            onClick={() => setMode("ws")}
            disabled={connecting}
          >
            WebSocket (Local)
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === "webrtc"}
            class={`mode-tab ${mode === "webrtc" ? "mode-tab-active" : ""}`}
            onClick={() => setMode("webrtc")}
            disabled={connecting}
          >
            WebRTC (Remote P2P)
          </button>
        </div>

        {mode === "ws" && (
          <div class="connect-target muted">
            <span>Endpoint:</span> <code>{wsUrl || targetUrl}</code>
          </div>
        )}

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
          {mode === "webrtc" && (
            <>
              <label class="field-label" for="webrtc-signal-input">
                Signaling Relay URL
              </label>
              <input
                id="webrtc-signal-input"
                class="input"
                type="url"
                placeholder="wss://signal.example.com/ws"
                value={signalUrl}
                onInput={(e) => setSignalUrl((e.target as HTMLInputElement).value)}
                onChange={(e) => setSignalUrl((e.target as HTMLInputElement).value)}
                disabled={connecting}
              />

              <label class="field-label" for="webrtc-hub-input">
                Hub ID
              </label>
              <input
                id="webrtc-hub-input"
                class="input"
                type="text"
                placeholder="UUID printed by golemmus-hub serve --webrtc"
                value={hubId}
                onInput={(e) => setHubId((e.target as HTMLInputElement).value)}
                onChange={(e) => setHubId((e.target as HTMLInputElement).value)}
                disabled={connecting}
              />

              <label class="field-label" for="webrtc-fp-input">
                DTLS SHA-256 Fingerprint (pinned)
              </label>
              <input
                id="webrtc-fp-input"
                class="input"
                type="text"
                placeholder="AA:BB:CC:… (verified before auth)"
                value={fingerprint}
                onInput={(e) => setFingerprint((e.target as HTMLInputElement).value)}
                onChange={(e) => setFingerprint((e.target as HTMLInputElement).value)}
                disabled={connecting}
              />
            </>
          )}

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
              autoFocus={mode === "ws"}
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

          <label class="field-label" for="hub-profile-name">
            Profile Name (optional, saves hub)
          </label>
          <input
            id="hub-profile-name"
            class="input input-sm"
            type="text"
            placeholder={mode === "webrtc" ? "e.g. Home Devbox (WebRTC)" : "e.g. Localhost"}
            value={profileName}
            onInput={(e) => setProfileName((e.target as HTMLInputElement).value)}
            disabled={connecting}
          />

          <label class="checkbox-row">
            <input
              type="checkbox"
              checked={rememberToken}
              onChange={(e) => setRememberToken((e.target as HTMLInputElement).checked)}
              disabled={connecting}
            />
            <span>Remember token on this browser (default: session only)</span>
          </label>

          <button
            type="submit"
            class="btn-primary"
            disabled={!canSubmit}
          >
            {connecting ? "Connecting…" : mode === "webrtc" ? "Connect via WebRTC" : "Connect"}
          </button>
        </form>

        <p class="connect-hint muted">
          {mode === "webrtc" ? (
            <>
              Zero-knowledge P2P: the hub token is sent only inside the DTLS-encrypted
              DataChannel after the hub&apos;s SHA-256 certificate fingerprint is verified.
            </>
          ) : (
            <>
              Tip: run <code>golemmus-hub --print-token</code> to retrieve your hub token.
              Tokens passed via <code>#token=…</code> are scrubbed from browser history immediately.
            </>
          )}
        </p>
      </div>
    </div>
  );
}
