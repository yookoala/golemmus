import { beforeEach, describe, expect, it } from "vitest";
import {
  deleteHubProfile,
  loadHubToken,
  loadSavedHubs,
  saveHubProfile,
  saveHubToken,
} from "./hubs";

function makeMemoryStorage(): Storage {
  const store = new Map<string, string>();
  return {
    get length() {
      return store.size;
    },
    clear: () => store.clear(),
    getItem: (k: string) => store.get(k) ?? null,
    key: (i: number) => Array.from(store.keys())[i] ?? null,
    removeItem: (k: string) => store.delete(k),
    setItem: (k: string, v: string) => store.set(k, v),
  };
}

describe("Saved Hubs storage & token scoping", () => {
  let local: Storage;
  let session: Storage;

  beforeEach(() => {
    local = makeMemoryStorage();
    session = makeMemoryStorage();
    Object.defineProperty(window, "localStorage", { configurable: true, value: local });
    Object.defineProperty(window, "sessionStorage", { configurable: true, value: session });
  });

  it("saves profiles with uppercase normalized pinned fingerprints", () => {
    saveHubProfile({
      id: "hub-1",
      name: "Home Devbox",
      mode: "webrtc",
      signalUrl: "https://sig.example.com/ws",
      hubId: "uuid-1",
      pinnedFingerprint: "aa:bb:cc",
    });

    const hubs = loadSavedHubs();
    expect(hubs).toHaveLength(1);
    expect(hubs[0].pinnedFingerprint).toBe("AA:BB:CC");
  });

  it("stores tokens in sessionStorage by default and only persists to localStorage when opted in", () => {
    saveHubToken("hub-1", "ephemeral-secret", false);
    expect(loadHubToken("hub-1")).toBe("ephemeral-secret");
    expect(local.getItem("golemmus_hub_tokens_persist_v1")).not.toContain("ephemeral-secret");
    expect(session.getItem("golemmus_hub_tokens_session_v1")).toContain("ephemeral-secret");

    // Opt-in persistence writes to localStorage.
    saveHubToken("hub-1", "persisted-secret", true);
    expect(local.getItem("golemmus_hub_tokens_persist_v1")).toContain("persisted-secret");

    // Deleting profile scrubs token from both storages.
    deleteHubProfile("hub-1");
    expect(loadHubToken("hub-1")).toBe("");
  });
});
