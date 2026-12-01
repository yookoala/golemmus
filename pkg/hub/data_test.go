package hub

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// TestHubDataRPCRoundTrip pins the hub-owned data plane: prompt history
// record/list and TUI settings get/set cross the wire with the same shapes
// the TUI used to read straight from the database, and the writes land in
// the hub's database where a direct reader sees them.
func TestHubDataRPCRoundTrip(t *testing.T) {
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	server := streamingMockServer(t, "data answer")
	defer server.Close()
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub: %v", err)
	}
	defer h.Close()
	defer func() {
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()
	client := connectHub(t, h)
	defer client.Close()

	recorded, err := client.RecordPromptEntry("hub-recorded prompt")
	if err != nil {
		t.Fatalf("prompt_history_record: %v", err)
	}
	if recorded.Content != "hub-recorded prompt" || recorded.ID == 0 {
		t.Fatalf("recorded prompt = %+v, want the content with a database id", recorded)
	}
	prompts, err := client.ListPrompts()
	if err != nil {
		t.Fatalf("prompt_history_list: %v", err)
	}
	var sawRecorded bool
	for _, prompt := range prompts {
		if prompt.ID == recorded.ID && prompt.Content == "hub-recorded prompt" && !prompt.CreatedAt.IsZero() {
			sawRecorded = true
		}
	}
	if !sawRecorded {
		t.Fatalf("prompt_history_list = %+v, want the recorded prompt", prompts)
	}
	// The hub wrote the row into its database (sole-owner visibility).
	direct, err := database.ListPrompts()
	if err != nil {
		t.Fatalf("direct list: %v", err)
	}
	if len(direct) != len(prompts) {
		t.Fatalf("direct rows = %d, wire rows = %d, want the same table", len(direct), len(prompts))
	}

	if err := client.SetTUISetting("enter_key_mode", "newline"); err != nil {
		t.Fatalf("settings_set: %v", err)
	}
	settings, err := client.GetTUISettings()
	if err != nil {
		t.Fatalf("settings_get: %v", err)
	}
	if settings["enter_key_mode"] != "newline" {
		t.Fatalf("settings = %+v, want enter_key_mode=newline", settings)
	}
	directSettings, err := database.GetTUISettings()
	if err != nil {
		t.Fatalf("direct settings: %v", err)
	}
	if directSettings["enter_key_mode"] != "newline" {
		t.Fatalf("direct settings = %+v, want the hub-written value", directSettings)
	}
	if err := client.SetTUISetting("enter_key_mode", "submit"); err != nil {
		t.Fatalf("settings_set overwrite: %v", err)
	}
	settings, err = client.GetTUISettings()
	if err != nil {
		t.Fatalf("settings_get after overwrite: %v", err)
	}
	if settings["enter_key_mode"] != "submit" {
		t.Fatalf("settings after overwrite = %+v, want enter_key_mode=submit", settings)
	}
}

// TestHubSessionsNewestAvailable pins the hub-side resume pick: the newest
// row the hub can take is returned, a row leased live by an outsider is
// skipped for the next-newest available one, and an empty directory reports
// "none available" instead of an error.
func TestHubSessionsNewestAvailable(t *testing.T) {
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	older := seedValidRow(t, database, directory, "older session")
	newest := seedValidRow(t, database, directory, "newest session")
	if _, err := database.LeaseConversationSession(newest.ID, directory, "outsider-token", 30*time.Second); err != nil {
		t.Fatalf("lease newest row to outsider: %v", err)
	}

	server := streamingMockServer(t, "resume answer")
	defer server.Close()
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub: %v", err)
	}
	defer h.Close()
	defer func() {
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()
	client := connectHub(t, h)
	defer client.Close()

	summary, available, err := client.NewestAvailableSession(directory)
	if err != nil {
		t.Fatalf("sessions_newest_available: %v", err)
	}
	if !available {
		t.Fatal("sessions_newest_available reported none, want the older row available")
	}
	if summary.ID != older.ID {
		t.Fatalf("newest available = %q, want the older row %q (the newest is outsider-leased)", summary.ID, older.ID)
	}
	if summary.Directory != directory || summary.Preview != "older session" {
		t.Fatalf("summary = %+v, want the older row's directory and preview", summary)
	}

	// An empty directory is "none available", not an error.
	emptySummary, available, err := client.NewestAvailableSession(testSessionDirectory(t))
	if err != nil {
		t.Fatalf("empty-directory sessions_newest_available: %v", err)
	}
	if available || emptySummary.ID != "" {
		t.Fatalf("empty-directory result = %+v available=%v, want none", emptySummary, available)
	}
}

// TestHubSessionsNewestAvailableSkipsIneligibleRows pins the hub-side pick's
// eligibility filter (moved from the old client-side resume helper): rows
// with corrupt history, corrupt transcripts, wrong snapshot versions, or an
// incompatible aggregate version are skipped for the next-newest valid row.
func TestHubSessionsNewestAvailableSkipsIneligibleRows(t *testing.T) {
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	eligible := seedValidRow(t, database, directory, "eligible row")
	corrupt := seedValidRow(t, database, directory, "corrupt newest")

	server := streamingMockServer(t, "ineligible answer")
	defer server.Close()
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub: %v", err)
	}
	defer h.Close()
	defer func() {
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()
	client := connectHub(t, h)
	defer client.Close()

	for _, corruption := range []struct {
		column string
		value  any
	}{
		{column: "history", value: []byte(`{"invalid":true}`)},
		{column: "history", value: []byte(`{"version":99,"messages":[{"role":"Human","parts":[{"type":"text","text":"x"}]}],"last_user_index":0}`)},
		{column: "transcript", value: []byte(`{"invalid":true}`)},
		{column: "transcript", value: []byte(`{"version":99,"turns":[],"items":[]}`)},
		{column: "version", value: 99},
	} {
		if err := database.Model(&db.ConversationSession{}).
			Where("id = ?", corrupt.ID).
			UpdateColumn(corruption.column, corruption.value).Error; err != nil {
			t.Fatalf("corrupt %s: %v", corruption.column, err)
		}
		summary, available, err := client.NewestAvailableSession(directory)
		if err != nil {
			t.Fatalf("sessions_newest_available after corrupting %s: %v", corruption.column, err)
		}
		if !available || summary.ID != eligible.ID {
			t.Fatalf("pick after corrupting %s = %+v available=%v, want eligible row %q", corruption.column, summary, available, eligible.ID)
		}
	}
}

func seedValidRow(t *testing.T, database *db.DB, directory, text string) db.ConversationSession {
	t.Helper()
	history, err := session.EncodeHistory([]llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: text}}},
	}, 0)
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	snapshot := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns:   []transcript.Turn{{ID: transcript.TurnID("turn-" + text), State: transcript.StateSucceeded}},
		Items: []transcript.Item{{
			ID:     transcript.ItemID("item-" + text),
			TurnID: transcript.TurnID("turn-" + text),
			Kind:   transcript.KindNotice,
			State:  transcript.StateSucceeded,
			Text:   text,
		}},
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}
	row, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History: history, Transcript: data, Preview: text,
	})
	if err != nil {
		t.Fatalf("seed row %q: %v", text, err)
	}
	return row
}
