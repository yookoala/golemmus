package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultPathHonorsXDGDataHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	want := filepath.Join(xdg, "golemmus", "auth.yaml")
	if got := DefaultPath(); got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
}

func TestDefaultPathFallsBackToHomeDir(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".local", "share", "golemmus", "auth.yaml")
	if got := DefaultPath(); got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.yaml")
	expires := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	store := Store{
		"copilot": {
			Kind:         KindGitHubOAuth,
			AccessToken:  "gho_access",
			RefreshToken: "gho_refresh",
			ExpiresAt:    expires,
			Account:      "octocat",
		},
	}
	if err := Save(path, store); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	entry := got["copilot"]
	if entry.Kind != KindGitHubOAuth {
		t.Errorf("kind = %q, want %q", entry.Kind, KindGitHubOAuth)
	}
	if entry.AccessToken != "gho_access" {
		t.Errorf("access_token = %q, want %q", entry.AccessToken, "gho_access")
	}
	if entry.RefreshToken != "gho_refresh" {
		t.Errorf("refresh_token = %q, want %q", entry.RefreshToken, "gho_refresh")
	}
	if entry.Account != "octocat" {
		t.Errorf("account = %q, want %q", entry.Account, "octocat")
	}
	if !entry.ExpiresAt.Equal(expires) {
		t.Errorf("expires_at = %v, want %v", entry.ExpiresAt, expires)
	}
}

func TestSavePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "golemmus", "auth.yaml")
	if err := Save(path, Store{"copilot": {Kind: KindGitHubOAuth, AccessToken: "token"}}); err != nil {
		t.Fatalf("save: %v", err)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("auth directory mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("auth file mode = %o, want 0600", fileInfo.Mode().Perm())
	}

	// Overwriting a loosened file must restore 0600.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, Store{"copilot": {Kind: KindGitHubOAuth, AccessToken: "token"}}); err != nil {
		t.Fatalf("second save: %v", err)
	}
	fileInfo, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("rewritten auth file mode = %o, want 0600", fileInfo.Mode().Perm())
	}
}

func TestLoadMissingFileIsEmpty(t *testing.T) {
	store, err := Load(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("load missing file: %v", err)
	}
	if len(store) != 0 {
		t.Errorf("store = %+v, want empty", store)
	}
}

func TestLoadCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.yaml")
	if err := os.WriteFile(path, []byte("copilot: [unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for corrupt auth file")
	}
}

func TestSaveTightensPreexistingDirectoryMode(t *testing.T) {
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "golemmus"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "golemmus", "auth.yaml")
	if err := Save(path, Store{"copilot": {Kind: KindGitHubOAuth, AccessToken: "gho_x"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("auth directory mode = %o, want 700", perm)
	}
}
