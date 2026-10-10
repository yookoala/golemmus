package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/prompt"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

func TestSimTUIStartupSkipsDatabaseAndProviderSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	called := false
	runTUICommandWithRunner("", "", true, 13, 5*time.Millisecond, 10, 20, func(text string, client tui.AgentClient, stores ...prompt.HistoryStore) error {
		called = true
		if text != "simulation stream" {
			t.Errorf("simulation prompt = %q, want default harness prompt", text)
		}
		if _, ok := client.(*tui.SimAgentClient); !ok {
			t.Errorf("client type = %T, want simulation client", client)
		}
		if len(stores) != 0 {
			t.Errorf("simulation startup received %d prompt stores, want none", len(stores))
		}
		return nil
	})
	if !called {
		t.Fatal("simulation startup did not invoke TUI runner")
	}
	databasePath := filepath.Join(home, ".local", "share", "golemmus", "golemmus.db")
	if _, err := os.Stat(databasePath); !os.IsNotExist(err) {
		t.Fatalf("simulation startup created a database: err=%v", err)
	}
}

func TestSetupAgentAndCoordinatorShareCanonicalStartupDirectory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	startup := t.TempDir()
	alias := filepath.Join(t.TempDir(), "startup-alias")
	if err := os.Symlink(startup, alias); err != nil {
		t.Fatalf("create startup alias: %v", err)
	}
	directory, err := session.CanonicalDirectory(alias)
	if err != nil {
		t.Fatalf("resolve canonical startup directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	store := db.NewSessionStore(database)
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get SQL database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	other := t.TempDir()
	t.Chdir(other)
	client, prompt, err := setupAgent("startup prompt", directory, database, nil, slog.Default())
	if err != nil || prompt != "startup prompt" {
		t.Fatalf("setup agent = %q, %v; want preserved startup prompt", prompt, err)
	}
	client.InitializeHistory()
	model := tui.NewBasicStateModel()
	coordinator, err := tui.NewSessionCoordinator(store, directory, client, model.Conversation)
	if err != nil {
		t.Fatalf("create startup coordinator: %v", err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	history, err := client.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	transcriptData, err := json.Marshal(model.Conversation.Transcript.Snapshot())
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}
	snapshot := session.Checkpoint{History: history, Transcript: transcriptData, Preview: "archived session"}
	archived, err := store.Create(context.Background(), directory, snapshot)
	if err != nil {
		t.Fatalf("create startup archive: %v", err)
	}
	if _, err := store.Create(context.Background(), other, snapshot); err != nil {
		t.Fatalf("create other-directory archive: %v", err)
	}
	events, unsubscribe := client.Subscribe()
	t.Cleanup(unsubscribe)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		client.Run()
	}()
	t.Cleanup(func() {
		client.Terminate()
		_ = client.Exit()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("startup agent did not stop")
		}
	})
	if err := client.Send(&agent.Request{Kind: agent.RequestKindCommand, ID: "startup-sessions", Command: &agent.UserCommand{Name: agent.CommandSessions}}); err != nil {
		t.Fatalf("list startup sessions: %v", err)
	}
	deadline := time.After(time.Second)
	for {
		select {
		case event := <-events:
			if event.Kind != agent.EventKindSelection || event.Selection == nil {
				continue
			}
			if len(event.Selection.Options) != 2 {
				t.Fatalf("startup list = %+v, want coordinator and archived session", event.Selection.Options)
			}
			for _, option := range event.Selection.Options {
				if option.ID != coordinator.ID() && option.ID != archived.ID {
					t.Fatalf("startup list offered a session from another directory: %+v", option)
				}
				if _, err := store.Load(context.Background(), option.ID, directory); err != nil {
					t.Fatalf("agent and coordinator directory identities differ: %v", err)
				}
			}
			return
		case <-deadline:
			t.Fatal("startup agent did not offer its directory's sessions")
		}
	}
}

func TestResumeFallsBackFromNewestIneligibleSession(t *testing.T) {
	for _, corruption := range []string{"history", "transcript", "aggregate_version", "history_version", "transcript_version", "live_lease"} {
		t.Run(corruption, func(t *testing.T) {
			directory := t.TempDir()
			database, err := db.InitDB(filepath.Join(t.TempDir(), "sessions.db"))
			if err != nil {
				t.Fatal(err)
			}
			store := db.NewSessionStore(database)
			sqlDB, err := database.DB.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			client := agent.NewAgent()
			client.InitializeHistory()
			history, err := client.EncodeHistory()
			if err != nil {
				t.Fatal(err)
			}
			transcriptData, err := json.Marshal(tui.NewBasicStateModel().Conversation.Transcript.Snapshot())
			if err != nil {
				t.Fatal(err)
			}
			snapshot := session.Checkpoint{History: history, Transcript: transcriptData, Preview: "eligible"}
			eligible, err := store.Create(context.Background(), directory, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			newest, err := store.Create(context.Background(), directory, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			changes := map[string]any{"updated_at": time.Now().Add(time.Minute)}
			switch corruption {
			case "history":
				changes["history"] = []byte(`{"invalid":true}`)
			case "transcript":
				changes["transcript"] = []byte(`{"invalid":true}`)
			case "aggregate_version":
				changes["version"] = session.Version + 1
			case "history_version":
				var document map[string]any
				if err := json.Unmarshal(history, &document); err != nil {
					t.Fatal(err)
				}
				document["version"] = agent.HistorySnapshotVersion + 1
				changes["history"], err = json.Marshal(document)
				if err != nil {
					t.Fatal(err)
				}
			case "transcript_version":
				var document map[string]any
				if err := json.Unmarshal(transcriptData, &document); err != nil {
					t.Fatal(err)
				}
				document["version"] = 2
				changes["transcript"], err = json.Marshal(document)
				if err != nil {
					t.Fatal(err)
				}
			case "live_lease":
				changes["lease_token"], changes["lease_expires_at"] = "live-owner", time.Now().Add(time.Hour)
			}
			if err := database.Model(&db.ConversationSession{}).Where("id = ?", newest.ID).UpdateColumns(changes).Error; err != nil {
				t.Fatal(err)
			}
			other, err := store.Create(context.Background(), t.TempDir(), snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if err := database.Model(&db.ConversationSession{}).Where("id = ?", other.ID).UpdateColumn("updated_at", time.Now().Add(2*time.Minute)).Error; err != nil {
				t.Fatal(err)
			}
			selected, err := newestResumableSession(store, directory)
			if err != nil || selected == nil || selected.ID != eligible.ID {
				t.Fatalf("resume selected %+v, %v; want eligible session %s", selected, err, eligible.ID)
			}
			if err := database.Model(&db.ConversationSession{}).Where("id = ?", eligible.ID).UpdateColumn("version", session.Version+1).Error; err != nil {
				t.Fatal(err)
			}
			selected, err = newestResumableSession(store, directory)
			if err != nil || selected != nil {
				t.Fatalf("resume did not fall back to a fresh session: %+v, %v", selected, err)
			}
		})
	}
}

func TestSessionMaintenanceUsesRetentionAndPreservesLiveLeases(t *testing.T) {
	for _, test := range []struct {
		name          string
		configuration string
		olderThan     string
		retention     time.Duration
	}{
		{name: "default_30_days", retention: 30 * 24 * time.Hour},
		{name: "configured", configuration: "session:\n  retention: 12h\n", retention: 12 * time.Hour},
		{name: "explicit_override", configuration: "session:\n  retention: 12h\n", olderThan: "2d", retention: 48 * time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if test.configuration != "" {
				configurationDirectory := filepath.Join(home, ".config", "golemmus")
				if err := os.MkdirAll(configurationDirectory, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(configurationDirectory, "config.yaml"), []byte(test.configuration), 0600); err != nil {
					t.Fatal(err)
				}
			}
			duration, err := sessionRetention(test.olderThan)
			if err != nil || duration != test.retention {
				t.Fatalf("retention = %s, %v; want %s", duration, err, test.retention)
			}
			database, err := setupDb(slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := database.DB.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			store := db.NewSessionStore(database)
			directory, other := t.TempDir(), t.TempDir()
			create := func(directory, preview string, age time.Duration, leaseToken string, expiry time.Time) session.Session {
				t.Helper()
				created, err := store.Create(context.Background(), directory, session.Checkpoint{History: []byte("history"), Transcript: []byte("transcript"), Preview: preview})
				if err != nil {
					t.Fatal(err)
				}
				changes := map[string]any{"updated_at": time.Now().Add(-age)}
				if leaseToken != "" {
					changes["lease_token"], changes["lease_expires_at"] = leaseToken, expiry
				}
				if err := database.Model(&db.ConversationSession{}).Where("id = ?", created.ID).UpdateColumns(changes).Error; err != nil {
					t.Fatal(err)
				}
				return created
			}
			old := create(directory, "old", test.retention*2, "", time.Time{})
			expired := create(directory, "expired", test.retention*2, "expired-owner", time.Now().Add(-time.Hour))
			recent := create(directory, "recent", test.retention/2, "", time.Time{})
			live := create(directory, "live", test.retention*2, "live-owner", time.Now().Add(time.Hour))
			outside := create(other, "outside", test.retention*2, "", time.Time{})
			command := newSessionCommand()
			arguments := []string{"prune", "--directory", directory}
			if test.olderThan != "" {
				arguments = append(arguments, "--older-than", test.olderThan)
			}
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetArgs(arguments)
			if err := command.Execute(); err != nil || !strings.Contains(output.String(), "Pruned 2 conversation sessions.") {
				t.Fatalf("prune = %q, %v", output.String(), err)
			}
			for _, value := range []session.Session{old, expired} {
				if _, err := store.Load(context.Background(), value.ID, value.Directory); !errors.Is(err, session.ErrNotFound) {
					t.Fatalf("expired session %s survived pruning: %v", value.ID, err)
				}
			}
			for _, value := range []session.Session{recent, live, outside} {
				if _, err := store.Load(context.Background(), value.ID, value.Directory); err != nil {
					t.Fatalf("retained session %s was pruned: %v", value.ID, err)
				}
			}
			command = newSessionCommand()
			command.SetArgs([]string{"migrate", "--from", directory, "--to", other})
			if err := command.Execute(); !errors.Is(err, session.ErrLeased) {
				t.Fatalf("migration did not refuse the live lease: %v", err)
			}
			for _, value := range []session.Session{recent, live, outside} {
				if _, err := store.Load(context.Background(), value.ID, value.Directory); err != nil {
					t.Fatalf("refused migration changed session %s: %v", value.ID, err)
				}
			}
		})
	}
}

func TestValidateSimParagraphLimits(t *testing.T) {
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
			err := validateSimParagraphLimits(test.minimum, test.maximum)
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

// startupSystemMessage returns the system message an agent initializes.
func startupSystemMessage(t *testing.T, client *agent.Agent) string {
	t.Helper()
	history, err := client.GetHistory()
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if len(history) == 0 || history[0].Role != llms.ChatMessageTypeSystem {
		t.Fatalf("startup history does not start with a system message: %#v", history)
	}
	text, ok := history[0].Parts[0].(llms.TextContent)
	if !ok {
		t.Fatalf("startup system message is not text: %#v", history[0].Parts[0])
	}
	return text.Text
}

func TestSetupAgentComposesDefinitionAndDependenciesFromStartupInputs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skillDirectory := filepath.Join(home, ".config", "golemmus", "skills", "greeting")
	if err := os.MkdirAll(skillDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDirectory, "SKILL.md"), []byte("---\nname: greeting\ndescription: Greet the user\n---\nGreet warmly.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	database, err := db.InitDB(filepath.Join(t.TempDir(), "startup.db"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	client, firstMessage, err := setupAgent("startup prompt", t.TempDir(), database, &config.Config{
		DefaultProvider: "startup",
		Providers: map[string]provider.ProviderConfig{
			"startup": {Name: "Startup", Model: "model-a", APIKey: "startup-api-key"},
		},
	}, slog.Default())
	if err != nil || firstMessage != "startup prompt" {
		t.Fatalf("setup agent = %q, %v; want the startup prompt preserved as adapter input", firstMessage, err)
	}

	definition := client.Definition()
	if definition.ActorRole != agent.ActorTypeAgent {
		t.Errorf("actor role = %s, want the agent role", definition.ActorRole)
	}
	if definition.DefaultModel != (model.Ref{ProviderKey: "startup", ID: "model-a"}) {
		t.Errorf("default model = %+v, want the configured provider and model", definition.DefaultModel)
	}
	if definition.Skills["greeting"].Description != "Greet the user" {
		t.Errorf("skills = %+v, want the discovered startup skill", definition.Skills)
	}
	if !definition.ToolPolicy.SkillTools || definition.ToolPolicy.CustomRegistry {
		t.Errorf("tool policy = %+v, want the built-in set extended by the skill tools", definition.ToolPolicy)
	}
	if encoded := fmt.Sprintf("%+v", definition); strings.Contains(encoded, "startup-api-key") {
		t.Fatalf("the agent definition carries a provider secret: %s", encoded)
	}

	// The startup prompt is adapter input: it never dispatches a turn, and
	// initializing history twice keeps one system message that carries both the
	// default policy prompt and the discovered skills.
	client.InitializeHistory()
	client.InitializeHistory()
	system := startupSystemMessage(t, client)
	if !strings.Contains(system, "You are a helpful assistant.") || !strings.Contains(system, "Greet the user") {
		t.Fatalf("startup system message = %q, want the default prompt and the skills", system)
	}
	history, err := client.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 {
		t.Fatalf("startup history has %d messages, want one system message", len(history))
	}
}

func TestStartupSystemPromptGuidesFreshHistoryOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	database, err := db.InitDB(filepath.Join(t.TempDir(), "startup-prompt.db"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	client, _, err := setupAgent("", t.TempDir(), database, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	applyStartupPrompt(client, "startup policy")
	if got := client.Definition().SystemPrompt; got != "startup policy" {
		t.Fatalf("definition prompt = %q, want the startup flag value", got)
	}
	client.InitializeHistory()
	applyStartupPrompt(client, "policy after initialization")
	history, err := client.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 {
		t.Fatalf("startup history has %d messages, want one system message", len(history))
	}
	if system := startupSystemMessage(t, client); !strings.Contains(system, "startup policy") || strings.Contains(system, "policy after initialization") {
		t.Fatalf("startup system message = %q, want the flag value captured at initialization", system)
	}

	// An unset --system-prompt clears the default prompt. That is the behavior
	// the CLI has today; changing it is a separate product decision.
	cleared, _, err := setupAgent("", t.TempDir(), database, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	applyStartupPrompt(cleared, "")
	cleared.InitializeHistory()
	if system := startupSystemMessage(t, cleared); strings.Contains(system, "You are a helpful assistant.") {
		t.Fatalf("startup system message = %q, want the cleared default prompt the CLI uses today", system)
	}
}
