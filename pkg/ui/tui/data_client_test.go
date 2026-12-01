package tui

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
)

// stubDataClient is a scripted DataClient for seam assertions.
type stubDataClient struct {
	prompts  []db.PromptHistory
	settings map[string]string
	recorded []string
	set      []string
	nextID   uint
}

func (s *stubDataClient) ListPrompts() ([]db.PromptHistory, error) {
	return s.prompts, nil
}

func (s *stubDataClient) RecordPromptEntry(content string) (db.PromptHistory, error) {
	s.recorded = append(s.recorded, content)
	s.nextID++
	entry := db.PromptHistory{ID: s.nextID, Content: content, CreatedAt: time.Now()}
	s.prompts = append(s.prompts, entry)
	return entry, nil
}

func (s *stubDataClient) GetTUISettings() (map[string]string, error) {
	settings := make(map[string]string, len(s.settings))
	for key, value := range s.settings {
		settings[key] = value
	}
	return settings, nil
}

func (s *stubDataClient) SetTUISetting(key, value string) error {
	s.set = append(s.set, key+"="+value)
	if s.settings == nil {
		s.settings = map[string]string{}
	}
	s.settings[key] = value
	return nil
}

// TestGlobalStateDataSeamResolution pins the seam precedence: the hub
// DataClient wins when wired, the legacy direct database is the fallback,
// and a model with neither resolves to nil (no data commands fire).
func TestGlobalStateDataSeamResolution(t *testing.T) {
	database := openTestDBForModel(t)
	stub := &stubDataClient{prompts: []db.PromptHistory{{ID: 1, Content: "stub", CreatedAt: time.Now()}}}

	global := GlobalState{Database: database, Data: stub}
	if got := global.dataClient(); got == nil || got != DataClient(stub) {
		t.Fatalf("dataClient with both wired = %+v, want the Data seam", got)
	}
	global = GlobalState{Database: database}
	if got := global.dataClient(); got == nil {
		t.Fatal("dataClient with only Database resolved to nil, want the legacy database seam")
	}
	global = GlobalState{}
	if got := global.dataClient(); got != nil {
		t.Fatalf("dataClient with neither = %+v, want nil", got)
	}

	// InitCommands must use the seam: a hub-mode model (Data only, Database
	// nil) starts the prompt-history and settings loads.
	model := NewBasicStateModelWithData(stub)
	model.GlobalState.Data = stub
	commands := model.InitCommands()
	var loadedHistory, loadedSettings bool
	for _, command := range commands {
		if command == nil {
			continue
		}
		switch msg := command().(type) {
		case promptHistoryLoadMsg:
			loadedHistory = true
			if len(msg.prompts) != 1 || msg.prompts[0].Content != "stub" || msg.err != nil {
				t.Fatalf("seam prompt history = %+v, want the stub row", msg)
			}
		case tuiSettingsLoadMsg:
			loadedSettings = true
		}
	}
	if !loadedHistory || !loadedSettings {
		t.Fatalf("InitCommands hub seam: history=%v settings=%v, want both loaded via the DataClient", loadedHistory, loadedSettings)
	}
}

// TestDataClientCallSitesUseSeam routes the four data call sites through a
// seam client and asserts each command lands on it with the legacy message
// shapes intact.
func TestDataClientCallSitesUseSeam(t *testing.T) {
	stub := &stubDataClient{
		prompts:  []db.PromptHistory{{ID: 7, Content: "prior", CreatedAt: time.Now()}},
		settings: map[string]string{"mouse_mode": "on"},
	}

	recordMsg := recordPrompt(stub, "submitted")().(promptHistoryRecordMsg)
	if recordMsg.err != nil || recordMsg.prompt.Content != "submitted" {
		t.Fatalf("recordPrompt seam msg = %+v, want the recorded entry", recordMsg)
	}
	loadMsg := loadPromptHistory(stub, 3)().(promptHistoryLoadMsg)
	if loadMsg.err != nil || loadMsg.version != 3 || len(loadMsg.prompts) != 2 {
		t.Fatalf("loadPromptHistory seam msg = %+v, want the stub list at version 3", loadMsg)
	}
	settingsMsg := loadTUISettings(stub)().(tuiSettingsLoadMsg)
	if settingsMsg.err != nil || settingsMsg.settings["mouse_mode"] != "on" {
		t.Fatalf("loadTUISettings seam msg = %+v, want the stub settings", settingsMsg)
	}
	saveMsg := saveTUISetting(stub, "token_peek", "true")().(tuiSettingSaveMsg)
	if saveMsg.err != nil || saveMsg.key != "token_peek" || saveMsg.value != "true" {
		t.Fatalf("saveTUISetting seam msg = %+v, want the saved pair", saveMsg)
	}
	if len(stub.recorded) != 1 || stub.recorded[0] != "submitted" {
		t.Fatalf("stub recorded = %v, want [submitted]", stub.recorded)
	}
	if len(stub.set) != 1 || stub.set[0] != "token_peek=true" {
		t.Fatalf("stub settings writes = %v, want [token_peek=true]", stub.set)
	}

	// A nil seam produces no command at all (hub-mode models with no data
	// plane keep the "no database" behavior).
	if command := loadPromptHistory(nil, 0); command != nil {
		t.Fatal("loadPromptHistory(nil) produced a command, want none")
	}
	if command := recordPrompt(nil, "x"); command != nil {
		t.Fatal("recordPrompt(nil) produced a command, want none")
	}
	if command := loadTUISettings(nil); command != nil {
		t.Fatal("loadTUISettings(nil) produced a command, want none")
	}
	if command := saveTUISetting(nil, "k", "v"); command != nil {
		t.Fatal("saveTUISetting(nil) produced a command, want none")
	}
}

// TestLegacyDatabaseDataClientUnchanged asserts *db.DB itself still satisfies
// the seam and the legacy direct-database call sites behave exactly as before
// (the sim/test corpus keeps calling these functions with a *db.DB).
func TestLegacyDatabaseDataClientUnchanged(t *testing.T) {
	database := openTestDBForModel(t)
	var seam DataClient = database
	if seam == nil {
		t.Fatal("*db.DB does not satisfy DataClient")
	}
	recordMsg := recordPrompt(database, "legacy prompt")().(promptHistoryRecordMsg)
	if recordMsg.err != nil || recordMsg.prompt.ID == 0 {
		t.Fatalf("legacy recordPrompt msg = %+v, want a persisted row", recordMsg)
	}
	loadMsg := loadPromptHistory(database, 0)().(promptHistoryLoadMsg)
	if loadMsg.err != nil {
		t.Fatalf("legacy loadPromptHistory: %v", loadMsg.err)
	}
	var found bool
	for _, prompt := range loadMsg.prompts {
		if prompt.Content == "legacy prompt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("legacy prompt history = %+v, want the recorded prompt", loadMsg.prompts)
	}
	settingsMsg := loadTUISettings(database)().(tuiSettingsLoadMsg)
	if settingsMsg.err != nil {
		t.Fatalf("legacy loadTUISettings: %v", settingsMsg.err)
	}
}

func openTestDBForModel(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.InitDB(filepath.Join(t.TempDir(), "data-seam.db"))
	if err != nil {
		t.Fatalf("test db: %v", err)
	}
	return database
}
