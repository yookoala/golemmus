export type SavedHubMode = "ws" | "webrtc";

export interface SavedHubProfile {
  id: string;
  name: string;
  mode: SavedHubMode;
  wsUrl?: string;
  signalUrl?: string;
  hubId?: string;
  pinnedFingerprint?: string;
  deviceId?: string;
  lastSessionId?: string;
  rememberToken?: boolean;
  lastConnectedAt?: string;
}

const PROFILES_KEY = "golemmus_saved_hubs_v1";
const SESSION_TOKENS_KEY = "golemmus_hub_tokens_session_v1";
const PERSIST_TOKENS_KEY = "golemmus_hub_tokens_persist_v1";
const LAST_ACTIVE_HUB_KEY = "golemmus_last_active_hub_v1";

function safeGetStorage(kind: "local" | "session"): Storage | null {
  try {
    const s = kind === "local" ? window.localStorage : window.sessionStorage;
    if (!s || typeof s.getItem !== "function") return null;
    return s;
  } catch {
    return null;
  }
}

function readMap(storage: Storage | null, key: string): Record<string, string> {
  if (!storage) return {};
  try {
    const raw = storage.getItem(key);
    return raw ? (JSON.parse(raw) as Record<string, string>) : {};
  } catch {
    return {};
  }
}

function writeMap(storage: Storage | null, key: string, map: Record<string, string>): void {
  if (!storage) return;
  try {
    storage.setItem(key, JSON.stringify(map));
  } catch {
    // ignore quota errors
  }
}

export function loadSavedHubs(): SavedHubProfile[] {
  const ls = safeGetStorage("local");
  if (!ls) return [];
  try {
    const raw = ls.getItem(PROFILES_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? (parsed as SavedHubProfile[]) : [];
  } catch {
    return [];
  }
}

export function saveHubProfile(profile: SavedHubProfile): SavedHubProfile[] {
  const list = loadSavedHubs();
  const normalized: SavedHubProfile = {
    ...profile,
    pinnedFingerprint: profile.pinnedFingerprint
      ? profile.pinnedFingerprint.trim().toUpperCase()
      : undefined,
  };
  const idx = list.findIndex((h) => h.id === normalized.id);
  if (idx >= 0) {
    list[idx] = { ...list[idx], ...normalized };
  } else {
    list.unshift(normalized);
  }
  const ls = safeGetStorage("local");
  if (ls) {
    try {
      ls.setItem(PROFILES_KEY, JSON.stringify(list));
    } catch {
      // ignore
    }
  }
  return list;
}

export function deleteHubProfile(id: string): SavedHubProfile[] {
  const next = loadSavedHubs().filter((h) => h.id !== id);
  const ls = safeGetStorage("local");
  if (ls) {
    try {
      ls.setItem(PROFILES_KEY, JSON.stringify(next));
    } catch {
      // ignore
    }
  }
  clearHubToken(id);
  if (loadLastActiveHubId() === id) {
    saveLastActiveHubId(null);
  }
  return next;
}

export function loadLastActiveHubId(): string | null {
  const ls = safeGetStorage("local");
  if (!ls) return null;
  try {
    const raw = ls.getItem(LAST_ACTIVE_HUB_KEY)?.trim();
    return raw || null;
  } catch {
    return null;
  }
}

export function saveLastActiveHubId(id: string | null): void {
  const ls = safeGetStorage("local");
  if (!ls) return;
  try {
    if (id && id.trim()) {
      ls.setItem(LAST_ACTIVE_HUB_KEY, id.trim());
    } else {
      ls.removeItem(LAST_ACTIVE_HUB_KEY);
    }
  } catch {
    // ignore
  }
}

export function updateHubLastSession(hubId: string, sessionId: string | null): SavedHubProfile[] {
  const list = loadSavedHubs();
  const idx = list.findIndex((h) => h.id === hubId);
  if (idx < 0) return list;
  list[idx] = {
    ...list[idx],
    lastSessionId: sessionId || undefined,
  };
  const ls = safeGetStorage("local");
  if (ls) {
    try {
      ls.setItem(PROFILES_KEY, JSON.stringify(list));
    } catch {
      // ignore
    }
  }
  return list;
}

export function findSavedHubByEndpoint(
  mode: SavedHubMode,
  wsUrl?: string,
  hubId?: string
): SavedHubProfile | undefined {
  const list = loadSavedHubs();
  if (mode === "webrtc") {
    const targetHub = hubId?.trim();
    if (!targetHub) return undefined;
    return list.find((h) => h.mode === "webrtc" && h.hubId === targetHub);
  }
  const targetWs = wsUrl?.trim();
  if (!targetWs) return undefined;
  return list.find((h) => h.mode === "ws" && h.wsUrl === targetWs);
}

/**
 * Stores a hub token in sessionStorage by default. Persists to localStorage
 * when rememberToken=true (default for paired per-device tokens so browser
 * tab reloads/discards reconnect automatically without human intervention).
 */
export function saveHubToken(id: string, token: string, rememberToken: boolean): void {
  const ss = safeGetStorage("session");
  const ls = safeGetStorage("local");

  const sessionMap = readMap(ss, SESSION_TOKENS_KEY);
  sessionMap[id] = token;
  writeMap(ss, SESSION_TOKENS_KEY, sessionMap);

  const persistMap = readMap(ls, PERSIST_TOKENS_KEY);
  if (rememberToken) {
    persistMap[id] = token;
  } else {
    delete persistMap[id];
  }
  writeMap(ls, PERSIST_TOKENS_KEY, persistMap);
}

export function loadHubToken(id: string): string {
  const ss = safeGetStorage("session");
  const sessionMap = readMap(ss, SESSION_TOKENS_KEY);
  if (sessionMap[id]) return sessionMap[id];

  const ls = safeGetStorage("local");
  const persistMap = readMap(ls, PERSIST_TOKENS_KEY);
  return persistMap[id] || "";
}

export function clearHubToken(id: string): void {
  const ss = safeGetStorage("session");
  const sessionMap = readMap(ss, SESSION_TOKENS_KEY);
  if (id in sessionMap) {
    delete sessionMap[id];
    writeMap(ss, SESSION_TOKENS_KEY, sessionMap);
  }

  const ls = safeGetStorage("local");
  const persistMap = readMap(ls, PERSIST_TOKENS_KEY);
  if (id in persistMap) {
    delete persistMap[id];
    writeMap(ls, PERSIST_TOKENS_KEY, persistMap);
  }
}
