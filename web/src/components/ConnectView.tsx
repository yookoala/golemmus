import { useState } from "preact/hooks";
import type { SavedHubProfile } from "../storage/hubs";
import { loadHubToken } from "../storage/hubs";
import { parsePairingURL } from "../lib/auth_fragment";
import type { PairChallengeParams } from "../wire/types";

export type TransportMode = "ws" | "webrtc";

export interface ConnectSubmitPayload {
  mode: TransportMode;
  token?: string;
  pairCode?: string;
  requestApproval?: boolean;
  deviceName?: string;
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
  pendingChallenge?: PairChallengeParams | null;
  onCancelPairing?: () => void;
  onDeleteSavedHub?: (id: string) => void;
  onConnect: (payload: ConnectSubmitPayload) => void;
}

function shortHubId(id: string): string {
  const trimmed = id.trim();
  return trimmed.length > 12 ? `${trimmed.slice(0, 8)}…` : trimmed;
}

function formatSignalHost(rawUrl: string): string {
  try {
    return new URL(rawUrl).host || rawUrl;
  } catch {
    return rawUrl;
  }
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
  pendingChallenge = null,
  onCancelPairing,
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
  const [detailsExpanded, setDetailsExpanded] = useState(false);
  const [pairingPaste, setPairingPaste] = useState("");
  const [pairingError, setPairingError] = useState<string | null>(null);
  const [profileId, setProfileId] = useState<string | undefined>(undefined);
  const [profileName, setProfileName] = useState("");
  const [rememberToken, setRememberToken] = useState(false);

  const hasWebRTCDetails = signalUrl.trim().length > 0 && hubId.trim().length > 0;
  const endpointReady = mode === "ws" || hasWebRTCDetails;

  const canSubmit = !connecting && token.trim().length > 0 && endpointReady;
  const canRequestApproval = !connecting && endpointReady;

  const buildBasePayload = (): ConnectSubmitPayload => ({
    mode,
    wsUrl: mode === "ws" ? wsUrl.trim() || targetUrl : undefined,
    signalUrl: mode === "webrtc" ? signalUrl.trim() : undefined,
    hubId: mode === "webrtc" ? hubId.trim() : undefined,
    fingerprint: mode === "webrtc" ? fingerprint.trim() || undefined : undefined,
    profileId,
    profileName: profileName.trim() || undefined,
    rememberToken,
  });

  const handleSubmit = (e: Event) => {
    e.preventDefault();
    if (!canSubmit) return;
    onConnect({
      ...buildBasePayload(),
      token: token.trim(),
    });
  };

  const handleRequestApproval = () => {
    if (!canRequestApproval) return;
    onConnect({
      ...buildBasePayload(),
      requestApproval: true,
      rememberToken: true,
    });
  };

  const handlePairingInput = (val: string) => {
    setPairingPaste(val);
    const trimmed = val.trim();
    if (!trimmed) {
      setPairingError(null);
      return;
    }
    const parsed = parsePairingURL(trimmed);
    if (!parsed || (!parsed.signalUrl && !parsed.hubId && !parsed.pairCode)) {
      setPairingError("Paste a valid pairing URL containing #signal=…&hub=… or #pair=…");
      return;
    }
    if (parsed.signalUrl) setSignalUrl(parsed.signalUrl);
    if (parsed.hubId) setHubId(parsed.hubId);
    if (parsed.fingerprint) {
      setFingerprint(parsed.fingerprint);
    }
    if (parsed.token) {
      setToken(parsed.token);
    }
    if (parsed.wsUrl) {
      setWsUrl(parsed.wsUrl);
    }
    setPairingPaste("");
    setPairingError(null);
    setDetailsExpanded(false);

    if (parsed.pairCode) {
      const nextMode: TransportMode =
        parsed.signalUrl && parsed.hubId ? "webrtc" : "ws";
      setMode(nextMode);
      onConnect({
        mode: nextMode,
        pairCode: parsed.pairCode,
        wsUrl: nextMode === "ws" ? parsed.wsUrl || wsUrl.trim() || targetUrl : undefined,
        signalUrl: nextMode === "webrtc" ? parsed.signalUrl || undefined : undefined,
        hubId: nextMode === "webrtc" ? parsed.hubId || undefined : undefined,
        fingerprint: nextMode === "webrtc" ? parsed.fingerprint || undefined : undefined,
        profileName: profileName.trim() || undefined,
        rememberToken: true,
      });
    }
  };

  const clearWebRTCDetails = () => {
    setSignalUrl("");
    setHubId("");
    setFingerprint("");
    setPairingPaste("");
    setPairingError(null);
    setDetailsExpanded(false);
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
    setDetailsExpanded(false);
    setPairingError(null);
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

        {pendingChallenge ? (
          <div class="pairing-challenge-card" role="status" aria-live="polite">
            <div class="pairing-challenge-header">
              <span class="status-spinner" />
              <strong>Waiting for hub approval</strong>
            </div>
            <div class="pairing-verify-code" data-testid="pair-verify-code">
              {pendingChallenge.verify_code}
            </div>
            <p class="muted">
              Confirm this 6-digit code matches on your hub, then approve in TUI with{" "}
              <code>/pair approve {pendingChallenge.verify_code}</code> or run{" "}
              <code>golemmus-hub approve {pendingChallenge.verify_code}</code>.
            </p>
            <button
              type="button"
              class="btn-ghost"
              onClick={() => onCancelPairing?.()}
            >
              Cancel Request
            </button>
          </div>
        ) : (
          <>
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
                          {hub.deviceId ? " · paired" : ""}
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
                  {hasWebRTCDetails ? (
                    <div class="pairing-summary-card">
                      <div class="pairing-summary-main">
                        <strong title={hubId}>Hub {shortHubId(hubId)}</strong>
                        <span class="muted">
                          {formatSignalHost(signalUrl)} ·{" "}
                          {fingerprint.trim() ? "Fingerprint pinned" : "Unpinned"}
                        </span>
                      </div>
                      <button
                        type="button"
                        class="btn-ghost btn-xs"
                        disabled={connecting}
                        onClick={clearWebRTCDetails}
                      >
                        Clear
                      </button>
                    </div>
                  ) : (
                    <>
                      <label class="field-label" for="webrtc-pairing-input">
                        Pairing URL
                      </label>
                      <input
                        id="webrtc-pairing-input"
                        class="input"
                        type="text"
                        placeholder="Paste pairing URL from golemmus-hub serve --webrtc or golemmus-hub pair"
                        value={pairingPaste}
                        onInput={(e) => handlePairingInput((e.target as HTMLInputElement).value)}
                        onChange={(e) => handlePairingInput((e.target as HTMLInputElement).value)}
                        disabled={connecting}
                      />
                      {pairingError && (
                        <div class="pairing-hint-error" role="status">
                          {pairingError}
                        </div>
                      )}
                    </>
                  )}

                  <button
                    type="button"
                    class="details-toggle"
                    aria-expanded={detailsExpanded}
                    onClick={() => setDetailsExpanded((v) => !v)}
                  >
                    {hasWebRTCDetails
                      ? detailsExpanded
                        ? "Connection details ▾"
                        : "Connection details ▸"
                      : detailsExpanded
                        ? "Manual setup ▾"
                        : "Manual setup ▸"}
                  </button>

                  {detailsExpanded && (
                    <div class="manual-webrtc-fields">
                      <label class="field-label" for="webrtc-signal-input">
                        Signaling Server URL
                      </label>
                      <input
                        id="webrtc-signal-input"
                        class="input input-sm"
                        type="url"
                        placeholder="https://ntfy.sh (or https://your-ntfy.example.com)"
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
                        class="input input-sm"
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
                        class="input input-sm"
                        type="text"
                        placeholder="AA:BB:CC:… (verified before auth)"
                        value={fingerprint}
                        onInput={(e) => setFingerprint((e.target as HTMLInputElement).value)}
                        onChange={(e) => setFingerprint((e.target as HTMLInputElement).value)}
                        disabled={connecting}
                      />
                    </div>
                  )}
                </>
              )}

              {endpointReady && !token.trim() && (
                <button
                  type="button"
                  class="btn-primary"
                  disabled={!canRequestApproval}
                  onClick={handleRequestApproval}
                >
                  {connecting ? "Connecting…" : "Request Access (Approve on Hub)"}
                </button>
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
                  placeholder="Paste token from golemmus-hub --print-token (or use Request Access)"
                  value={token}
                  onInput={updateToken}
                  onChange={updateToken}
                  disabled={connecting}
                  autoFocus={mode === "ws" || hasWebRTCDetails}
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
                class={endpointReady && !token.trim() ? "btn-ghost" : "btn-primary"}
                disabled={!canSubmit}
              >
                {connecting ? "Connecting…" : mode === "webrtc" ? "Connect via WebRTC" : "Connect"}
              </button>
            </form>

            <p class="connect-hint muted">
              {mode === "webrtc" ? (
                <>
                  Zero-knowledge P2P: scan the QR code from{" "}
                  <code>golemmus-hub serve --webrtc</code> or{" "}
                  <code>golemmus-hub pair</code>, or request approval on the hub.
                </>
              ) : (
                <>
                  Tip: click <strong>Request Access</strong> to pair with a 6-digit code, or run{" "}
                  <code>golemmus-hub pair</code> for a one-time QR link.
                </>
              )}
            </p>
          </>
        )}
      </div>
    </div>
  );
}
