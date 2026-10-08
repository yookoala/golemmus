package db

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestPromptHistoryRoundTripAndOrdering(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	prompts := []string{"first prompt", "second\nmultiline prompt", "second\nmultiline prompt"}
	for _, prompt := range prompts {
		if err := database.RecordPrompt(prompt); err != nil {
			t.Fatalf("record prompt: %v", err)
		}
	}

	got, err := database.ListPrompts()
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	if len(got) != len(prompts) {
		t.Fatalf("expected %d prompts, got %d", len(prompts), len(got))
	}
	for index, expected := range []string{prompts[2], prompts[1], prompts[0]} {
		if got[index].Content != expected {
			t.Errorf("prompt %d = %q, want %q", index, got[index].Content, expected)
		}
	}
}

func TestPromptHistoryOrdersEqualTimestampsByID(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	if err := database.Create(&PromptHistory{Content: "older id"}).Error; err != nil {
		t.Fatalf("create first prompt: %v", err)
	}
	if err := database.Create(&PromptHistory{Content: "newer id"}).Error; err != nil {
		t.Fatalf("create second prompt: %v", err)
	}
	if err := database.Model(&PromptHistory{}).Where("id > 0").Update("created_at", "2026-10-04 12:00:00").Error; err != nil {
		t.Fatalf("set equal timestamps: %v", err)
	}

	got, err := database.ListPrompts()
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	if len(got) != 2 || got[0].Content != "newer id" || got[1].Content != "older id" {
		t.Fatalf("equal timestamps should order by descending ID, got %#v", got)
	}
}

func TestBackupRoundTripsDatabaseAndPrunesOlderSnapshots(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	if err := database.RecordPrompt("backup me"); err != nil {
		t.Fatalf("record prompt: %v", err)
	}

	backupDir := filepath.Join(t.TempDir(), "backups")
	firstBackup, err := database.Backup(BackupOptions{Directory: backupDir, Keep: 2})
	if err != nil {
		t.Fatalf("create first backup: %v", err)
	}
	restored, err := InitDB(firstBackup)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer func() {
		sqlDB, sqlErr := restored.DB.DB()
		if sqlErr == nil {
			_ = sqlDB.Close()
		}
	}()
	prompts, err := restored.ListPrompts()
	if err != nil {
		t.Fatalf("list restored prompts: %v", err)
	}
	if len(prompts) != 1 || prompts[0].Content != "backup me" {
		t.Fatalf("restored prompts = %#v, want backup prompt", prompts)
	}

	for range 2 {
		if _, err := database.Backup(BackupOptions{Directory: backupDir, Keep: 2}); err != nil {
			t.Fatalf("create retained backup: %v", err)
		}
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("list backup directory: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("backup count = %d, want 2", len(entries))
	}
}

func TestBackupSchedulerCreatesRepeatedSnapshotsAndStops(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "backups")
	errors := make(chan error, 1)
	scheduler := StartBackupScheduler(database, BackupOptions{Directory: backupDir, Keep: 3}, 5*time.Millisecond, func(err error) {
		errors <- err
	})

	deadline := time.After(time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		entries, readErr := os.ReadDir(backupDir)
		if readErr == nil && len(entries) >= 2 {
			break
		}
		select {
		case backupErr := <-errors:
			t.Fatalf("scheduled backup failed: %v", backupErr)
		case <-deadline:
			t.Fatal("scheduler did not create repeated backups")
		case <-ticker.C:
		}
	}

	scheduler.Stop()
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("list backups after stop: %v", err)
	}
	countAfterStop := len(entries)
	select {
	case <-time.After(20 * time.Millisecond):
	case backupErr := <-errors:
		t.Fatalf("scheduled backup failed: %v", backupErr)
	}
	entries, err = os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("list backups after wait: %v", err)
	}
	if len(entries) != countAfterStop {
		t.Fatalf("backup count changed after stop: got %d, want %d", len(entries), countAfterStop)
	}
}

func TestConversationSessionsPersistOrderAndRespectDirectory(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	directory := t.TempDir()
	otherDirectory := t.TempDir()
	first, err := database.CreateConversationSession(directory, SessionSnapshot{History: []byte("first history"), Transcript: []byte("first transcript"), Preview: "first"})
	if err != nil {
		t.Fatalf("create first session: %v", err)
	}
	second, err := database.CreateConversationSession(directory, SessionSnapshot{History: []byte("second history"), Transcript: []byte("second transcript"), Preview: "second"})
	if err != nil {
		t.Fatalf("create second session: %v", err)
	}
	if _, err := database.CreateConversationSession(otherDirectory, SessionSnapshot{History: []byte("other history"), Transcript: []byte("other transcript"), Preview: "other"}); err != nil {
		t.Fatalf("create other session: %v", err)
	}
	if _, err := database.LeaseConversationSession(first.ID, directory, "owner", time.Hour); err != nil {
		t.Fatalf("lease first session: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id IN ?", []string{first.ID, second.ID}).Update("updated_at", "2026-10-04 12:00:00").Error; err != nil {
		t.Fatalf("set equal timestamps: %v", err)
	}

	sessions, err := database.ListConversationSessions(directory)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	expectedIDs := []string{first.ID, second.ID}
	sort.Sort(sort.Reverse(sort.StringSlice(expectedIDs)))
	if len(sessions) != 2 || sessions[0].ID != expectedIDs[0] || sessions[1].ID != expectedIDs[1] {
		t.Fatalf("sessions = %#v, want descending IDs for equal timestamps", sessions)
	}
	if err := database.SaveConversationSession(first.ID, "owner", SessionSnapshot{History: []byte("changed history"), Transcript: []byte("changed transcript"), Preview: "changed"}); err != nil {
		t.Fatalf("save session: %v", err)
	}
	got, err := database.GetConversationSession(first.ID, directory)
	if err != nil || string(got.History) != "changed history" || got.Preview != "changed" {
		t.Fatalf("get saved session = %#v, err = %v", got, err)
	}
}

func TestConversationSessionExpiredOwnerCannotSaveOrRenew(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	directory := t.TempDir()
	session, err := database.CreateConversationSession(directory, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "original"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := database.LeaseConversationSession(session.ID, directory, "stale-owner", time.Millisecond); err != nil {
		t.Fatalf("lease session: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", session.ID).Update("lease_expires_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := database.LeaseConversationSession(session.ID, directory, "new-owner", time.Hour); err != nil {
		t.Fatalf("acquire replacement lease: %v", err)
	}
	if err := database.SaveConversationSession(session.ID, "stale-owner", SessionSnapshot{History: []byte("stale"), Transcript: []byte("stale"), Preview: "stale"}); !errors.Is(err, ErrSessionOwnershipLost) {
		t.Fatalf("stale save error = %v, want ErrSessionOwnershipLost", err)
	}
	if err := database.RenewConversationSessionLease(session.ID, "stale-owner", time.Hour); !errors.Is(err, ErrSessionOwnershipLost) {
		t.Fatalf("stale renewal error = %v, want ErrSessionOwnershipLost", err)
	}
	if err := database.SaveConversationSession(session.ID, "new-owner", SessionSnapshot{History: []byte("fresh"), Transcript: []byte("fresh"), Preview: "fresh"}); err != nil {
		t.Fatalf("new owner save: %v", err)
	}
}

func TestConversationSessionLeasesPruningAndMigration(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	from := t.TempDir()
	to := t.TempDir()
	create := func(directory, preview string) ConversationSession {
		t.Helper()
		session, createErr := database.CreateConversationSession(directory, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: preview})
		if createErr != nil {
			t.Fatalf("create session: %v", createErr)
		}
		return session
	}
	live := create(from, "live")
	if _, err := database.LeaseConversationSession(live.ID, from, "owner", time.Hour); err != nil {
		t.Fatalf("lease session: %v", err)
	}
	if _, err := database.LeaseConversationSession(live.ID, from, "other", time.Hour); !errors.Is(err, ErrSessionLeased) {
		t.Fatalf("second lease error = %v, want ErrSessionLeased", err)
	}
	if _, err := database.MigrateConversationSessions(from, to); !errors.Is(err, ErrSessionLeased) {
		t.Fatalf("migrate live session error = %v, want ErrSessionLeased", err)
	}
	if err := database.ReleaseConversationSessionLease(live.ID, "owner"); err != nil {
		t.Fatalf("release lease: %v", err)
	}
	if moved, err := database.MigrateConversationSessions(from, to); err != nil || moved != 1 {
		t.Fatalf("migrate session = %d, %v; want 1, nil", moved, err)
	}
	if _, err := database.GetConversationSession(live.ID, to); err != nil {
		t.Fatalf("migrated session unavailable: %v", err)
	}
	old := create(to, "old")
	if err := database.Model(&ConversationSession{}).Where("id = ?", old.ID).Update("updated_at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatalf("age session: %v", err)
	}
	if pruned, err := database.PruneConversationSessions(24*time.Hour, to); err != nil || pruned != 1 {
		t.Fatalf("prune sessions = %d, %v; want 1, nil", pruned, err)
	}
}
