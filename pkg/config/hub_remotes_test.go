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
`
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	err := UpsertHubRemoteFile(path, "devbox", HubRemoteConfig{
		Host:    "devbox.internal",
		Dir:     "~/Workspace/myproj",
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
	if got.Host != "devbox.internal" || got.Dir != "~/Workspace/myproj" || got.User != "alice" || got.Port != 2222 || got.KeyFile != "~/.ssh/id_ed25519" {
		t.Fatalf("loaded preset = %+v", got)
	}

	// Updating preset clears omitted optional fields.
	err = UpsertHubRemoteFile(path, "devbox", HubRemoteConfig{
		Host: "devbox2.internal",
		Dir:  "/srv/app",
	})
	if err != nil {
		t.Fatalf("UpsertHubRemoteFile update: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load updated config 2: %v", err)
	}
	got = cfg.Hub.Remotes["devbox"]
	if got.Host != "devbox2.internal" || got.Dir != "/srv/app" || got.User != "" || got.Port != 0 || got.KeyFile != "" {
		t.Fatalf("updated preset = %+v", got)
	}
}
