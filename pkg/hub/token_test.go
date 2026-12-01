package hub

import (
	"os"
	"path/filepath"
	"testing"
)

// TestHubTokenLifecycle pins the token-file contract: a fresh HOME generates
// one 0600 token in a 0700 hub directory under the data dir, a second daemon
// boot reuses the identical file content, and the precedence chain (flag >
// config > file) never rewrites the file.
func TestHubTokenLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	tokenPath := DefaultTokenPath()
	if want := filepath.Join(home, ".local", "share", "golemmus", "hub", "token"); tokenPath != want {
		t.Fatalf("default token path = %q, want %q", tokenPath, want)
	}

	first, err := ResolveToken("", "")
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if len(first) != 64 {
		t.Fatalf("generated token = %q (%d chars), want a 64-char hex token", first, len(first))
	}
	dirInfo, err := os.Stat(filepath.Dir(tokenPath))
	if err != nil {
		t.Fatalf("hub dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0700 {
		t.Fatalf("hub dir mode = %o, want 0700", perm)
	}
	fileInfo, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0600 {
		t.Fatalf("token file mode = %o, want 0600", perm)
	}

	// A second daemon boot in the same HOME reuses the file verbatim.
	second, err := ResolveToken("", "")
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if second != first {
		t.Fatalf("second boot token = %q, want the first boot token %q", second, first)
	}

	// Config and flag tokens take precedence over the file without touching
	// it; the file token still surfaces when neither is set.
	if got, err := ResolveToken("", "config-token"); err != nil || got != "config-token" {
		t.Fatalf("config-token precedence = %q err %v, want config-token", got, err)
	}
	if got, err := ResolveToken("flag-token", "config-token"); err != nil || got != "flag-token" {
		t.Fatalf("flag precedence = %q err %v, want flag-token", got, err)
	}
	if got, err := ResolveToken("", ""); err != nil || got != first {
		t.Fatalf("file fallback = %q err %v, want the generated token", got, err)
	}

	// An empty token file is an error, not a silent regeneration.
	emptyPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(emptyPath, []byte("\n"), 0600); err != nil {
		t.Fatalf("seed empty token: %v", err)
	}
	if _, err := EnsureTokenFile(emptyPath); err == nil {
		t.Fatal("empty token file accepted, want an error")
	}
}
