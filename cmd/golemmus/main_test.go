package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

func TestSyntheticTUIStartupSkipsDatabaseAndProviderSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	called := false
	runTUICommandWithRunner("", "", true, 13, 5*time.Millisecond, 10, 20, func(prompt string, client tui.AgentClient, databases ...*db.DB) error {
		called = true
		if prompt != "synthetic stream" {
			t.Errorf("synthetic prompt = %q, want default harness prompt", prompt)
		}
		if _, ok := client.(*tui.SyntheticAgentClient); !ok {
			t.Errorf("client type = %T, want synthetic client", client)
		}
		if len(databases) != 0 {
			t.Errorf("synthetic startup received %d databases, want none", len(databases))
		}
		return nil
	})
	if !called {
		t.Fatal("synthetic startup did not invoke TUI runner")
	}
	databasePath := filepath.Join(home, ".local", "share", "golemmus", "golemmus.db")
	if _, err := os.Stat(databasePath); !os.IsNotExist(err) {
		t.Fatalf("synthetic startup created a database: err=%v", err)
	}
}

func TestValidateSyntheticParagraphLimits(t *testing.T) {
	for _, test := range []struct {
		name      string
		minimum   int
		maximum   int
		wantError bool
	}{
		{name: "valid bounds", minimum: 10, maximum: 20},
		{name: "equal bounds", minimum: 4, maximum: 4},
		{name: "minimum below one", minimum: 0, maximum: 20, wantError: true},
		{name: "maximum below minimum", minimum: 10, maximum: 9, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateSyntheticParagraphLimits(test.minimum, test.maximum)
			if (err != nil) != test.wantError {
				t.Fatalf("validation error = %v, wantError %t", err, test.wantError)
			}
		})
	}
}

func TestFileLoggerAppendsToPrivateLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, message := range []string{"first failure", "second failure"} {
		file, err := configureFileLogger()
		if err != nil {
			t.Fatal(err)
		}
		slog.Error(message, "tool", "read_file")
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, ".local", "share", "golemmus", "golemmus.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected append-only logging, got %q", data)
	}
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry["level"] != "ERROR" || entry["tool"] != "read_file" {
			t.Fatalf("invalid log entry: %s", line)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("log permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestFileLoggerReportsDirectoryFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".local"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if file, err := configureFileLogger(); err == nil {
		file.Close()
		t.Fatal("expected a log directory error")
	}
}

func TestFormatTerminalPhase(t *testing.T) {
	tests := []struct {
		phase  agent.TurnPhase
		detail string
		want   string
	}{
		{agent.TurnPhaseNoRecentActivity, "10s", "[No activity for 10s]"},
		{agent.TurnPhaseCheckingProvider, "", "[Checking provider reachability]"},
		{agent.TurnPhaseProviderReachable, "", "[Provider reachable; active stream may still be stalled]"},
		{agent.TurnPhaseProviderUnavailable, "connection refused", "[Provider unavailable: connection refused]"},
		{agent.TurnPhaseCompacting, string(agent.CompactionStagePriorContext), "[Compacting prior context]"},
		{agent.TurnPhaseCompacting, string(agent.CompactionStageRecentWork), "[Compacting recent work]"},
		{agent.TurnPhaseCompacted, "", ""},
		{agent.TurnPhaseCanceled, "context canceled", "[Turn canceled: context canceled]"},
		{agent.TurnPhaseFailed, "bad response", "[Turn failed: bad response]"},
		{agent.TurnPhaseStreamingText, "", ""},
	}
	for _, test := range tests {
		if got := formatTerminalPhase(&agent.Event{Phase: test.phase, Detail: test.detail}); got != test.want {
			t.Errorf("phase %s: got %q, want %q", test.phase, got, test.want)
		}
	}
}

func TestTerminalReceivingEndsOnlyOnEndEvent(t *testing.T) {
	var receiving atomic.Bool
	receiving.Store(true)
	if finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseProviderUnavailable}) {
		t.Fatal("non-terminal ping diagnostic ended the turn")
	}
	if !receiving.Load() {
		t.Fatal("non-terminal ping diagnostic released the prompt")
	}
	if finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseCompacting}) {
		t.Fatal("non-terminal compaction phase ended the operation")
	}
	if !receiving.Load() {
		t.Fatal("compaction progress released the prompt")
	}
	if !finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseCompacted, End: true}) {
		t.Fatal("terminal compaction did not end the operation")
	}
	if receiving.Load() {
		t.Fatal("terminal compaction did not release the prompt")
	}
}
