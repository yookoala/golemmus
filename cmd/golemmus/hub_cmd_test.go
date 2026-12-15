package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/ui/tui/hubsetup"
)

func TestHubListCommandEmptyAndPopulated(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Empty (no config.yaml).
	out := &bytes.Buffer{}
	cmd := newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub list empty: %v", err)
	}
	if !strings.Contains(out.String(), "No remote hubs configured") {
		t.Fatalf("empty hub list output = %q", out.String())
	}

	// Populated hub.remotes.
	cfgPath := filepath.Join(home, ".config", "golemmus", "config.yaml")
	if err := config.UpsertHubRemoteFile(cfgPath, "devbox", config.HubRemoteConfig{
		Host: "devbox.internal",
		User: "alice",
		Port: 2222,
	}); err != nil {
		t.Fatalf("upsert remote: %v", err)
	}
	out.Reset()
	cmd = newHubCommand()
	cmd.SetOut(out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub list populated: %v", err)
	}
	got := out.String()
	if got != "devbox\talice@devbox.internal:2222\n" {
		t.Fatalf("populated hub list output = %q, want %q", got, "devbox\talice@devbox.internal:2222\n")
	}
}

func TestHubSetupCommandRequiresTTYAndForwardsArgs(t *testing.T) {
	origTTY := hubSetupIsTTY
	origRun := runHubSetupTUI
	t.Cleanup(func() {
		hubSetupIsTTY = origTTY
		runHubSetupTUI = origRun
	})

	// Non-TTY fails fast.
	hubSetupIsTTY = func() bool { return false }
	cmd := newHubCommand()
	cmd.SetArgs([]string{"setup"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "requires a terminal") {
		t.Fatalf("non-TTY hub setup err = %v, want terminal error", err)
	}

	// TTY invokes runHubSetupTUI with pre-filled host/dir/name.
	hubSetupIsTTY = func() bool { return true }
	var captured hubsetup.Options
	runHubSetupTUI = func(opts hubsetup.Options) error {
		captured = opts
		return nil
	}
	cmd = newHubCommand()
	cmd.SetArgs([]string{"setup", "devbox", "--user", "alice", "--port", "2222", "--name", "mydev"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hub setup with args: %v", err)
	}
	if captured.InitialHost != "devbox" || captured.InitialUser != "alice" || captured.InitialPort != 2222 || captured.InitialPresetName != "mydev" {
		t.Fatalf("captured hubsetup options = %+v", captured)
	}
}
