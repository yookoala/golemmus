export interface PairingFragment {
  token: string | null;
  signalUrl: string | null;
  hubId: string | null;
  fingerprint: string | null;
}

/**
 * Parses a pasted pairing URL (e.g. https://golemmus.github.io/app/#signal=...&hub=...&fp=...)
 * or a bare #signal=... fragment into its WebRTC pairing fields.
 *
 * Security rule: NEVER reads tokens or pairing params from ?query strings.
 */
export function parsePairingURL(raw: string): PairingFragment | null {
  const trimmed = raw.trim();
  if (!trimmed) {
    return null;
  }

  let fragStr = "";
  const hashIdx = trimmed.indexOf("#");
  if (hashIdx >= 0) {
    fragStr = trimmed.slice(hashIdx + 1);
  } else if (trimmed.startsWith("signal=") || trimmed.startsWith("hub=")) {
    fragStr = trimmed;
  } else {
    return null;
  }

  if (!fragStr) {
    return null;
  }

  const params = new URLSearchParams(fragStr);
  const signalUrl = params.get("signal")?.trim() || null;
  const hubId = params.get("hub")?.trim() || null;
  const fingerprint = params.get("fp")?.trim() || null;
  const token = params.get("token")?.trim() || null;

  if (!signalUrl && !hubId) {
    return null;
  }
  if (signalUrl && !/^(wss?|https?):\/\//i.test(signalUrl)) {
    return null;
  }

  return { token, signalUrl, hubId, fingerprint };
}

/**
 * Extracts pairing parameters (#token, #signal, #hub, #fp) strictly from
 * window.location.hash (NEVER from window.location.search) and immediately
 * scrubs any #token from browser history via history.replaceState.
 */
export function extractAndScrubPairingFragment(win: Window = window): PairingFragment {
  const empty: PairingFragment = {
    token: null,
    signalUrl: null,
    hubId: null,
    fingerprint: null,
  };
  const rawHash = win.location.hash;
  if (!rawHash || rawHash.length <= 1) {
    return empty;
  }
  const params = new URLSearchParams(rawHash.slice(1));
  const token = params.get("token")?.trim() || null;
  const signalUrl = params.get("signal")?.trim() || null;
  const hubId = params.get("hub")?.trim() || null;
  const fingerprint = params.get("fp")?.trim() || null;

  if (token) {
    params.delete("token");
    const remaining = params.toString();
    const cleanURL =
      win.location.pathname + win.location.search + (remaining ? `#${remaining}` : "");
    try {
      win.history.replaceState(null, "", cleanURL);
    } catch {
      // Ignore history API restrictions in opaque origins.
    }
  }

  return { token, signalUrl, hubId, fingerprint };
}

export function extractAndScrubFragmentToken(win: Window = window): string | null {
  return extractAndScrubPairingFragment(win).token;
}
