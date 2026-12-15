/**
 * Extracts a hub token from the URL #fragment (e.g. #token=...) and
 * immediately scrubs it from browser history via history.replaceState so
 * secrets never remain in the address bar or history stack.
 *
 * Security rule: NEVER read tokens from window.location.search (?query).
 */
export function extractAndScrubFragmentToken(win: Window = window): string | null {
  const rawHash = win.location.hash;
  if (!rawHash || rawHash.length <= 1) {
    return null;
  }
  const params = new URLSearchParams(rawHash.slice(1));
  const token = params.get("token");
  if (!token) {
    return null;
  }

  params.delete("token");
  const remaining = params.toString();
  const cleanURL =
    win.location.pathname + win.location.search + (remaining ? `#${remaining}` : "");
  try {
    win.history.replaceState(null, "", cleanURL);
  } catch {
    // Ignore history API restrictions in opaque origins.
  }
  return token.trim() || null;
}
