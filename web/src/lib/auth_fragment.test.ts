import { describe, expect, it } from "vitest";
import {
  extractAndScrubFragmentToken,
  extractAndScrubPairingFragment,
  parsePairingURL,
} from "./auth_fragment";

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
      "/#signal=https%3A%2F%2Fsig.example.com%2Fws&hub=hub-1&fp=AA%3ABB&token=sec"
    );
    const parsed = extractAndScrubPairingFragment(window);
    expect(parsed).toEqual({
      token: "sec",
      pairCode: null,
      wsUrl: null,
      signalUrl: "https://sig.example.com/ws",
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
    window.history.replaceState(null, "", "/?token=query-secret&pair=gpc_query");
    const parsed = extractAndScrubPairingFragment(window);
    expect(parsed.token).toBeNull();
    expect(parsed.pairCode).toBeNull();
  });

  it("extracts and immediately scrubs #pair=... from window.location.hash", () => {
    window.history.replaceState(null, "", "/#pair=gpc_one_time_123&hub=hub-9");
    const parsed = extractAndScrubPairingFragment(window);
    expect(parsed.pairCode).toBe("gpc_one_time_123");
    expect(parsed.hubId).toBe("hub-9");
    expect(window.location.hash).not.toContain("pair=");
    expect(window.location.hash).toContain("hub=hub-9");
  });
});

describe("parsePairingURL", () => {
  it("parses a full HTTPS pairing URL with #fragment", () => {
    const parsed = parsePairingURL(
      "https://golemmus.github.io/app/#signal=https%3A%2F%2Fsig.example.com%2Fws&hub=hub-123&fp=AA%3ABB"
    );
    expect(parsed).toEqual({
      signalUrl: "https://sig.example.com/ws",
      hubId: "hub-123",
      fingerprint: "AA:BB",
      token: null,
      pairCode: null,
      wsUrl: null,
    });
  });

  it("parses a bare #fragment", () => {
    const parsed = parsePairingURL("#signal=http://127.0.0.1:8090&hub=local-1");
    expect(parsed).toEqual({
      signalUrl: "http://127.0.0.1:8090",
      hubId: "local-1",
      fingerprint: null,
      token: null,
      pairCode: null,
      wsUrl: null,
    });
  });

  it("parses https://ntfy.sh pairing URLs", () => {
    const parsed = parsePairingURL(
      "https://golemmus.github.io/app/#signal=https%3A%2F%2Fntfy.sh&hub=hub-ntfy&fp=11%3A22"
    );
    expect(parsed).toEqual({
      signalUrl: "https://ntfy.sh",
      hubId: "hub-ntfy",
      fingerprint: "11:22",
      token: null,
      pairCode: null,
      wsUrl: null,
    });
  });

  it("parses #pair=... one-time pairing URLs", () => {
    const parsed = parsePairingURL("http://127.0.0.1:4242/#pair=gpc_abc123");
    expect(parsed).toEqual({
      signalUrl: null,
      hubId: null,
      fingerprint: null,
      token: null,
      pairCode: "gpc_abc123",
      wsUrl: null,
    });
  });

  it("rejects query-only URLs and invalid text", () => {
    expect(parsePairingURL("https://golemmus.github.io/app/?signal=wss://x/ws&hub=h&token=t")).toBeNull();
    expect(parsePairingURL("not-a-pairing-url")).toBeNull();
    expect(parsePairingURL("#signal=ftp://invalid-scheme&hub=h1")).toBeNull();
  });
});
