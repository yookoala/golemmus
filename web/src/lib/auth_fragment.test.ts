import { describe, expect, it } from "vitest";
import { extractAndScrubFragmentToken } from "./auth_fragment";

describe("extractAndScrubFragmentToken", () => {
  it("extracts #token=... and immediately scrubs it from window.location.hash", () => {
    window.history.replaceState(null, "", "/?foo=bar#token=my-secret-123&other=keep");
    const token = extractAndScrubFragmentToken(window);
    expect(token).toBe("my-secret-123");
    expect(window.location.hash).toBe("#other=keep");
    expect(window.location.search).toBe("?foo=bar");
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
