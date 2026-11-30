package session

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func validHistory(t *testing.T) []byte {
	t.Helper()
	history, err := EncodeHistory([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
	}, 1)
	if err != nil {
		t.Fatalf("encode valid history: %v", err)
	}
	return history
}

func validTranscript(t *testing.T) []byte {
	t.Helper()
	data, err := json.Marshal(transcript.New().Snapshot())
	if err != nil {
		t.Fatalf("encode valid transcript: %v", err)
	}
	return data
}

func validSession(t *testing.T) db.ConversationSession {
	t.Helper()
	return db.ConversationSession{
		ID:         uuid.NewString(),
		Version:    db.ConversationSessionVersion,
		History:    validHistory(t),
		Transcript: validTranscript(t),
		Preview:    "valid",
	}
}

func TestValidateAcceptsEligibleSessions(t *testing.T) {
	now := time.Now()
	eligible := []db.ConversationSession{validSession(t)}
	expired := validSession(t)
	expiresAt := now.Add(-time.Second)
	expired.LeaseToken, expired.LeaseExpiresAt = "previous-owner", &expiresAt
	eligible = append(eligible, expired)
	unleased := validSession(t)
	unleased.LeaseToken = "previous-owner"
	eligible = append(eligible, unleased)
	for _, candidate := range eligible {
		if err := Validate(candidate, now); err != nil {
			t.Fatalf("eligible session rejected: %+v, %v", candidate, err)
		}
	}
}

func TestValidateRejectsIneligibleSessions(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name    string
		mutate  func(*testing.T, *db.ConversationSession)
		wantErr string
	}{
		{
			name: "version",
			mutate: func(t *testing.T, candidate *db.ConversationSession) {
				candidate.Version = db.ConversationSessionVersion + 1
			},
			wantErr: "incompatible session version",
		},
		{
			name: "active lease",
			mutate: func(t *testing.T, candidate *db.ConversationSession) {
				expiresAt := now.Add(time.Hour)
				candidate.LeaseToken, candidate.LeaseExpiresAt = "other-owner", &expiresAt
			},
			wantErr: "active session",
		},
		{
			name: "corrupt history",
			mutate: func(t *testing.T, candidate *db.ConversationSession) {
				candidate.History = []byte("corrupt")
			},
			wantErr: "corrupt session history",
		},
		{
			name: "corrupt transcript",
			mutate: func(t *testing.T, candidate *db.ConversationSession) {
				candidate.Transcript = []byte("corrupt")
			},
			wantErr: "corrupt session transcript",
		},
		{
			name: "unnormalizable transcript",
			mutate: func(t *testing.T, candidate *db.ConversationSession) {
				candidate.Transcript = []byte("{}")
			},
			wantErr: "corrupt session transcript",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := validSession(t)
			test.mutate(t, &candidate)
			err := Validate(candidate, now)
			if err == nil || err.Error() != test.wantErr {
				t.Fatalf("ineligible session = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	database, err := db.InitDB(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	manager, err := New(database, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}
	return manager
}

func TestNewRequiresDatabaseAndCanonicalDirectory(t *testing.T) {
	database, err := db.InitDB(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	directory := t.TempDir()
	if manager, err := New(nil, directory, nil); manager != nil || err == nil {
		t.Fatalf("nil database = %+v, %v; want error", manager, err)
	}
	if manager, err := New(database, "", nil); manager != nil || err == nil {
		t.Fatalf("empty directory = %+v, %v; want error", manager, err)
	}
	if manager, err := New(database, filepath.Join(directory, "missing"), nil); manager != nil || err == nil {
		t.Fatalf("missing directory = %+v, %v; want error", manager, err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(directory, alias); err != nil {
		t.Fatalf("create directory alias: %v", err)
	}
	canonical, err := db.CanonicalDirectory(directory)
	if err != nil {
		t.Fatalf("resolve canonical directory: %v", err)
	}
	manager, err := New(database, alias, nil)
	if err != nil {
		t.Fatalf("create manager for alias: %v", err)
	}
	if manager.Directory() != canonical {
		t.Fatalf("manager directory = %q, want canonical %q", manager.Directory(), canonical)
	}
}

func TestManagerSessionCRUDUsesStartupDirectory(t *testing.T) {
	manager := newTestManager(t)
	created, err := manager.db.CreateConversationSession(manager.Directory(), db.SessionSnapshot{History: validHistory(t), Transcript: validTranscript(t), Preview: "listed"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	other := t.TempDir()
	if _, err := manager.db.CreateConversationSession(other, db.SessionSnapshot{History: validHistory(t), Transcript: validTranscript(t), Preview: "outside"}); err != nil {
		t.Fatalf("create outside session: %v", err)
	}
	listed, err := manager.List()
	if err != nil || len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("list = %+v, %v; want only the startup-directory session", listed, err)
	}
	got, err := manager.Get(created.ID)
	if err != nil || got.ID != created.ID {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := manager.Get("missing-id"); !errors.Is(err, db.ErrSessionNotFound) {
		t.Fatalf("get missing session = %v, want ErrSessionNotFound", err)
	}
	if err := manager.Delete(created.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := manager.Get(created.ID); !errors.Is(err, db.ErrSessionNotFound) {
		t.Fatalf("deleted session still present: %v", err)
	}
	if _, err := manager.Get("outside-id"); !errors.Is(err, db.ErrSessionNotFound) {
		t.Fatalf("get outside-directory session = %v, want ErrSessionNotFound", err)
	}
}

func TestManagerListAllStaysSeparate(t *testing.T) {
	manager := newTestManager(t)
	dirA := manager.Directory()
	dirB := t.TempDir()
	sA, err := manager.db.CreateConversationSession(dirA, db.SessionSnapshot{History: validHistory(t), Transcript: validTranscript(t), Preview: "scoped"})
	if err != nil {
		t.Fatalf("create startup-directory session: %v", err)
	}
	sB, err := manager.db.CreateConversationSession(dirB, db.SessionSnapshot{History: validHistory(t), Transcript: validTranscript(t), Preview: "foreign"})
	if err != nil {
		t.Fatalf("create foreign session: %v", err)
	}

	listed, err := manager.List()
	if err != nil || len(listed) != 1 || listed[0].ID != sA.ID {
		t.Fatalf("scoped list = %+v, %v; want only startup-directory session %s", listed, err, sA.ID)
	}
	all, err := manager.ListAll()
	if err != nil || len(all) != 2 {
		t.Fatalf("all-directories list = %+v, %v; want both sessions", all, err)
	}
	ids := map[string]bool{all[0].ID: true, all[1].ID: true}
	if !ids[sA.ID] || !ids[sB.ID] {
		t.Fatalf("all-directories list = %+v, want sessions %s and %s", all, sA.ID, sB.ID)
	}
	got, err := manager.Get(sB.ID)
	if err != nil || got.ID != sB.ID {
		t.Fatalf("get foreign session by ID = %+v, %v, want session %s", got, err, sB.ID)
	}
	if handoff, err := manager.PrepareRestore(sB.ID, PrepareOptions{}); err == nil || handoff != nil {
		t.Fatalf("cross-directory PrepareRestore = %+v, %v; want rejection", handoff, err)
	}
	if err := manager.Delete(sB.ID); err != nil {
		t.Fatalf("delete foreign session by ID: %v", err)
	}
	afterDelete, err := manager.ListAll()
	if err != nil || len(afterDelete) != 1 || afterDelete[0].ID != sA.ID {
		t.Fatalf("list after delete = %+v, %v; want only session %s", afterDelete, err, sA.ID)
	}
}

func TestSelectionStateIsSingleUseAndTokenBound(t *testing.T) {
	manager := newTestManager(t)
	state := SelectionState{Directory: manager.Directory(), SessionIDs: map[string]struct{}{"session-a": {}}, PermittedAction: "list", Token: uuid.NewString()}
	manager.StoreSelection("correlation", state)
	if _, ok := manager.TakeSelection("correlation", "substituted-token"); ok {
		t.Fatal("substituted token consumed a selection")
	}
	taken, ok := manager.TakeSelection("correlation", state.Token)
	if !ok || taken.PermittedAction != "list" || taken.Token != state.Token {
		t.Fatalf("take selection = %+v, %v", taken, ok)
	}
	if _, ok := manager.TakeSelection("correlation", state.Token); ok {
		t.Fatal("replayed token consumed a selection")
	}
	if _, ok := manager.TakeSelection("unknown-correlation", state.Token); ok {
		t.Fatal("unknown correlation consumed a selection")
	}
}

func TestReplaceSelectionsClearsEveryPendingSelection(t *testing.T) {
	manager := newTestManager(t)
	first := SelectionState{Directory: manager.Directory(), SessionIDs: map[string]struct{}{"session-a": {}}, PermittedAction: "list", Token: uuid.NewString()}
	second := SelectionState{Directory: manager.Directory(), SessionIDs: map[string]struct{}{"session-a": {}}, PermittedAction: "confirm_delete", Token: uuid.NewString()}
	manager.StoreSelection("first", first)
	manager.ReplaceSelections("second", second)
	if _, ok := manager.TakeSelection("first", first.Token); ok {
		t.Fatal("replaced selection remained pending")
	}
	taken, ok := manager.TakeSelection("second", second.Token)
	if !ok || taken.PermittedAction != "confirm_delete" {
		t.Fatalf("replacement selection = %+v, %v", taken, ok)
	}
}
