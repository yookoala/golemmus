import { describe, expect, it } from "vitest";
import { extractAndScrubFragmentToken, extractAndScrubPairingFragment } from "./auth_fragment";

describe("extractAndScrubFragmentToken", () => {
  it("extracts #token=... and immediately scrubs it from window.location.hash", () => {
    window.history.replaceState(null, "", "/?foo=bar#token=my-secret-123&other=keep");
    const token = extractAndScrubFragmentToken(window);
    expect(token).toBe("my-secret-123");
    expect(window.location.hash).toBe("#other=keep");
    expect(window.location.search).toBe("?foo=bar");
  });

  it("extracts #signal, #hub, #fp pairing parameters and scrubs #token if present", () => {
    window.history.replaceState(
      null,
      "",
      "/#signal=wss%3A%2F%2Fsig.example.com%2Fws&hub=hub-1&fp=AA%3ABB&token=sec"
    );
    const parsed = extractAndScrubPairingFragment(window);
    expect(parsed).toEqual({
      token: "sec",
      signalUrl: "wss://sig.example.com/ws",
      hubId: "hub-1",
      fingerprint: "AA:BB",
    });
    expect(window.location.hash).not.toContain("token=");
    expect(window.location.hash).toContain("hub=hub-1");
  });

  it("clears the entire hash when token is the only fragment parameter", () => {
    window.history.replaceState(null, "", "/#token=only-secret");
    const token = extractAndScrubFragmentToken(window);
    expect(token).toBe("only-secret");
    expect(window.location.hash).toBe("");
  });

  it("NEVER reads tokens from ?query parameters", () => {
    window.history.replaceState(null, "", "/?token=query-secret");
    const token = extractAndScrubFragmentToken(window);
    expect(token).toBeNull();
  });
});
