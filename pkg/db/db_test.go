package db

import (
	"os"
	"path/filepath"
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
