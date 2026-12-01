package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHubPrintTokenUsesTokenFile pins the --print-token contract: a fresh
// HOME generates the token file under the hub directory and prints exactly
// what the file holds, at 0600 inside a 0700 directory.
func TestHubPrintTokenUsesTokenFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	out := &bytes.Buffer{}
	command := newRootCommand()
	command.SetOut(out)
	command.SetErr(out)
	command.SetArgs([]string{"--print-token"})
	if err := command.Execute(); err != nil {
		t.Fatalf("print-token run: %v\n%s", err, out.String())
	}
	printed := strings.TrimSpace(out.String())

	tokenPath := filepath.Join(home, ".local", "share", "golemmus", "hub", "token")
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	if printed != strings.TrimSpace(string(data)) {
		t.Fatalf("printed token = %q, want the token file content %q", printed, strings.TrimSpace(string(data)))
	}
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("token file stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("token file mode = %o, want 0600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(tokenPath))
	if err != nil {
		t.Fatalf("hub dir stat: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0700 {
		t.Fatalf("hub dir mode = %o, want 0700", perm)
	}
}

// TestHubDaemonLifecycleFlagParity pins the daemon flag surface: golemmus-hub
// accepts the same lifecycle flags the `golemmus hub` subcommand does.
func TestHubDaemonLifecycleFlagParity(t *testing.T) {
	command := newRootCommand()
	for _, name := range []string{"socket", "listen", "token", "print-token", "work-dir", "idle-timeout", "detach-grace"} {
		if command.Flags().Lookup(name) == nil {
			t.Fatalf("golemmus-hub is missing the --%s lifecycle flag", name)
		}
	}
}

// TestHubPrintTokenFlagOverridesFile pins the precedence surface: an explicit
// --token prints as-is without creating the token file, and a config
// hub.token wins over the file but loses to the flag.
func TestHubPrintTokenFlagOverridesFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	out := &bytes.Buffer{}
	command := newRootCommand()
	command.SetOut(out)
	command.SetArgs([]string{"--token", "flag-sekret", "--print-token"})
	if err := command.Execute(); err != nil {
		t.Fatalf("flag token run: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "flag-sekret" {
		t.Fatalf("printed token = %q, want flag-sekret", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "golemmus", "hub", "token")); !os.IsNotExist(err) {
		t.Fatalf("token file state with --token = %v, want it never created", err)
	}

	configDir := filepath.Join(home, ".config", "golemmus")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("hub:\n  token: config-sekret\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	out.Reset()
	command = newRootCommand()
	command.SetOut(out)
	command.SetArgs([]string{"--print-token"})
	if err := command.Execute(); err != nil {
		t.Fatalf("config token run: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "config-sekret" {
		t.Fatalf("printed token = %q, want config-sekret", got)
	}
}
