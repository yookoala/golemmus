package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpsertHubRemoteFilePreservesCommentsAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := `# top comment
default_provider: openai
providers:
  openai:
    type: openai
    base_url: https://api.openai.com/v1
    api_key: dummy
    model: gpt-4o
hub:
  mode: semi-persistent
  remotes:
    legacy:
      host: old.internal
      dir: ~/Workspace/legacy
`
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	// Legacy YAML with dir: must still load without error.
	legacyCfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load legacy config with dir: %v", err)
	}
	if legacyCfg.Hub.Remotes["legacy"].Host != "old.internal" {
		t.Fatalf("legacy preset = %+v", legacyCfg.Hub.Remotes["legacy"])
	}

	// Upserting legacy removes the obsolete dir key.
	if err := UpsertHubRemoteFile(path, "legacy", HubRemoteConfig{Host: "old.internal", User: "bob"}); err != nil {
		t.Fatalf("UpsertHubRemoteFile legacy cleanup: %v", err)
	}
	rawAfterCleanup, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after cleanup: %v", err)
	}
	if strings.Contains(string(rawAfterCleanup), "dir:") {
		t.Fatalf("expected legacy dir key to be removed on upsert:\n%s", string(rawAfterCleanup))
	}

	err = UpsertHubRemoteFile(path, "devbox", HubRemoteConfig{
		Host:    "devbox.internal",
		User:    "alice",
		Port:    2222,
		KeyFile: "~/.ssh/id_ed25519",
	})
	if err != nil {
		t.Fatalf("UpsertHubRemoteFile: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read updated config: %v", err)
	}
	if !strings.Contains(string(raw), "# top comment") {
		t.Fatalf("top comment was lost:\n%s", string(raw))
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load updated config: %v", err)
	}
	got, ok := cfg.Hub.Remotes["devbox"]
	if !ok {
		t.Fatalf("hub.remotes.devbox missing after load: %+v", cfg.Hub.Remotes)
	}
	if got.Host != "devbox.internal" || got.User != "alice" || got.Port != 2222 || got.KeyFile != "~/.ssh/id_ed25519" {
		t.Fatalf("loaded preset = %+v", got)
	}

	// Updating preset clears omitted optional fields.
	err = UpsertHubRemoteFile(path, "devbox", HubRemoteConfig{
		Host: "devbox2.internal",
	})
	if err != nil {
		t.Fatalf("UpsertHubRemoteFile update: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load updated config 2: %v", err)
	}
	got = cfg.Hub.Remotes["devbox"]
	if got.Host != "devbox2.internal" || got.User != "" || got.Port != 0 || got.KeyFile != "" {
		t.Fatalf("updated preset = %+v", got)
	}
}

func TestValidateRemotePresetName(t *testing.T) {
	valid := []string{"devbox", "dev-1", "prod_01", "a.b-c_9", "A", strings.Repeat("a", 64)}
	for _, name := range valid {
		if err := ValidateRemotePresetName(name); err != nil {
			t.Errorf("ValidateRemotePresetName(%q) unexpected error: %v", name, err)
		}
	}
	invalid := []string{"", "   ", " devbox", "devbox ", " devbox ", "-flag", ".hidden", "..", "_under", "a/b", "host:22", "ssh://h", "has space", strings.Repeat("a", 65)}
	for _, name := range invalid {
		if err := ValidateRemotePresetName(name); err == nil {
			t.Errorf("ValidateRemotePresetName(%q) = nil, want error", name)
		}
	}

	// LoadBytes rejects invalid preset names in hub.remotes, including whitespace-padded keys.
	badYAML := []byte("hub:\n  remotes:\n    -bad:\n      host: devbox\n")
	if _, err := LoadBytes(badYAML); err == nil {
		t.Fatal("LoadBytes accepted invalid preset name '-bad'")
	}
	paddedYAML := []byte("hub:\n  remotes:\n    \" devbox \":\n      host: devbox\n")
	if _, err := LoadBytes(paddedYAML); err == nil {
		t.Fatal("LoadBytes accepted whitespace-padded preset name ' devbox '")
	}
	if _, err := UpsertHubRemoteBytes([]byte("providers: {}\n"), "bad/name", HubRemoteConfig{Host: "devbox"}); err == nil {
		t.Fatal("UpsertHubRemoteBytes accepted invalid preset name 'bad/name'")
	}
}

func TestUpsertHubRemoteBytesConvertsFlowStyleAndNullToBlockYAML(t *testing.T) {
	remote := HubRemoteConfig{
		Host: "devbox.internal",
		User: "alice",
		Port: 2222,
	}

	t.Run("flow-style hub and remotes maps", func(t *testing.T) {
		updated, err := UpsertHubRemoteBytes([]byte("hub: {remotes: {}}\n"), "devbox", remote)
		if err != nil {
			t.Fatalf("UpsertHubRemoteBytes: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "hub:\n  remotes:\n    devbox:\n      host: devbox.internal\n") {
			t.Fatalf("expected block-style hub.remotes mapping, got:\n%s", got)
		}
		if strings.ContainsAny(got, "{}") {
			t.Fatalf("expected no flow-style braces in output, got:\n%s", got)
		}
		parsed, err := ParseBytes(updated)
		if err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
		if parsed.Hub.Remotes["devbox"].Host != "devbox.internal" || parsed.Hub.Remotes["devbox"].Port != 2222 {
			t.Fatalf("round-trip mismatch: %+v", parsed.Hub.Remotes["devbox"])
		}
	})

	t.Run("repairs existing flow-style remote entry", func(t *testing.T) {
		raw := []byte("hub: {remotes: {devbox: {host: old.internal, user: bob}}}\n")
		updated, err := UpsertHubRemoteBytes(raw, "devbox", remote)
		if err != nil {
			t.Fatalf("UpsertHubRemoteBytes on flow-style entry: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "hub:\n  remotes:\n    devbox:\n      host: devbox.internal\n") {
			t.Fatalf("expected block-style repaired entry, got:\n%s", got)
		}
		if strings.ContainsAny(got, "{}") {
			t.Fatalf("expected no flow-style braces in repaired output, got:\n%s", got)
		}
	})

	t.Run("null hub and remotes mappings", func(t *testing.T) {
		updated, err := UpsertHubRemoteBytes([]byte("hub:\n  remotes:\n"), "devbox", remote)
		if err != nil {
			t.Fatalf("UpsertHubRemoteBytes on null remotes: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "hub:\n  remotes:\n    devbox:\n      host: devbox.internal\n") {
			t.Fatalf("expected block-style YAML from null remotes, got:\n%s", got)
		}
	})
}
