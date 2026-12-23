package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestInitDBConfiguresWALAndPerConnectionPragmas(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir with spaces")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	database, err := InitDB(filepath.Join(dir, "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	defer sqlDB.Close()

	// Open two distinct pooled connections simultaneously to verify per-connection
	// PRAGMAs apply to every connection in the pool, not just the first.
	conn1, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("open conn1: %v", err)
	}
	defer conn1.Close()
	conn2, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("open conn2: %v", err)
	}
	defer conn2.Close()

	for i, conn := range []*sql.Conn{conn1, conn2} {
		var journalMode string
		if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("conn%d journal_mode: %v", i+1, err)
		}
		if journalMode != "wal" {
			t.Fatalf("conn%d journal_mode = %q, want wal", i+1, journalMode)
		}
		var syncMode int
		if err := conn.QueryRowContext(context.Background(), "PRAGMA synchronous").Scan(&syncMode); err != nil {
			t.Fatalf("conn%d synchronous: %v", i+1, err)
		}
		if syncMode != 1 { // NORMAL = 1
			t.Fatalf("conn%d synchronous = %d, want 1 (NORMAL)", i+1, syncMode)
		}
		var busyTimeout int
		if err := conn.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("conn%d busy_timeout: %v", i+1, err)
		}
		if busyTimeout != 5000 {
			t.Fatalf("conn%d busy_timeout = %d, want 5000", i+1, busyTimeout)
		}
	}
}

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

func TestTUISettingsPersistenceAcrossInstances(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "golemmus.db")
	firstDB, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB first instance: %v", err)
	}
	if err := firstDB.SetTUISetting("enter_key_mode", "newline"); err != nil {
		t.Fatalf("SetTUISetting enter_key_mode: %v", err)
	}
	if err := firstDB.SetTUISetting("reasoning_output", "collapsed"); err != nil {
		t.Fatalf("SetTUISetting reasoning_output: %v", err)
	}
	if err := firstDB.SetTUISetting("enter_key_mode", "submit"); err != nil {
		t.Fatalf("SetTUISetting update enter_key_mode: %v", err)
	}

	secondDB, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB second instance: %v", err)
	}
	settings, err := secondDB.GetTUISettings()
	if err != nil {
		t.Fatalf("GetTUISettings: %v", err)
	}
	if settings["enter_key_mode"] != "submit" || settings["reasoning_output"] != "collapsed" {
		t.Fatalf("unexpected settings across instances: %+v", settings)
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
	prompts, err := restored.ListPrompts()
	if err != nil {
		t.Fatalf("list restored prompts: %v", err)
	}
	if len(prompts) != 1 || prompts[0].Content != "backup me" {
		t.Fatalf("restored prompts = %#v, want backup prompt", prompts)
	}
	if sqlDB, sqlErr := restored.DB.DB(); sqlErr == nil {
		_ = sqlDB.Close()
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
	if err := database.SaveConversationSession(first.ID, "owner", SessionSnapshot{History: []byte("changed history"), Transcript: []byte("changed transcript"), Preview: "changed", Title: "Saved title"}); err != nil {
		t.Fatalf("save session: %v", err)
	}
	got, err := database.GetConversationSession(first.ID, directory)
	if err != nil || string(got.History) != "changed history" || got.Preview != "changed" || got.Title != "Saved title" {
		t.Fatalf("get saved session = %#v, err = %v", got, err)
	}
}

func TestConversationSessionsMigrateTitleColumnAsNullable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	legacy, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	if err := legacy.Exec(`CREATE TABLE conversation_sessions (
		id text PRIMARY KEY, directory text NOT NULL, created_at datetime, updated_at datetime,
		version integer NOT NULL, history blob NOT NULL, transcript blob NOT NULL,
		preview text NOT NULL, lease_token text, lease_expires_at datetime
	)`).Error; err != nil {
		t.Fatalf("create legacy session schema: %v", err)
	}
	if err := legacy.Exec(`INSERT INTO conversation_sessions
		(id, directory, version, history, transcript, preview) VALUES (?, ?, ?, ?, ?, ?)`,
		"legacy", t.TempDir(), ConversationSessionVersion, []byte("history"), []byte("transcript"), "preview").Error; err != nil {
		t.Fatalf("insert legacy session: %v", err)
	}

	database, err := InitDB(path)
	if err != nil {
		t.Fatalf("migrate legacy database: %v", err)
	}
	var migrated ConversationSession
	if err := database.First(&migrated, "id = ?", "legacy").Error; err != nil {
		t.Fatalf("read migrated legacy session: %v", err)
	}
	if migrated.Title != "" {
		t.Fatalf("legacy title = %q, want empty", migrated.Title)
	}
	columns, err := database.Migrator().ColumnTypes(&ConversationSession{})
	if err != nil {
		t.Fatalf("read migrated column metadata: %v", err)
	}
	for _, column := range columns {
		if column.Name() == "title" {
			nullable, ok := column.Nullable()
			if !ok || !nullable {
				t.Fatalf("title column nullable = %t (known=%t), want true", nullable, ok)
			}
			return
		}
	}
	t.Fatal("migrated schema has no title column")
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

func TestConversationSessionRenewExpiredLeaseSameHolder(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	directory := t.TempDir()
	session, err := database.CreateConversationSession(directory, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "original"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := database.LeaseConversationSession(session.ID, directory, "sleep-owner", 30*time.Second); err != nil {
		t.Fatalf("lease session: %v", err)
	}
	// Simulate laptop sleep longer than TTL with no outsider takeover.
	if err := database.Model(&ConversationSession{}).Where("id = ?", session.ID).Update("lease_expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if err := database.RenewConversationSessionLease(session.ID, "sleep-owner", 30*time.Second); err != nil {
		t.Fatalf("same-holder renewal after expiry failed: %v", err)
	}
	if err := database.SaveConversationSession(session.ID, "sleep-owner", SessionSnapshot{History: []byte("awake"), Transcript: []byte("awake"), Preview: "awake"}); err != nil {
		t.Fatalf("save after same-holder renewal failed: %v", err)
	}
	// Released lease cannot be renewed even with previous token.
	if err := database.ReleaseConversationSessionLease(session.ID, "sleep-owner"); err != nil {
		t.Fatalf("release lease: %v", err)
	}
	if err := database.RenewConversationSessionLease(session.ID, "sleep-owner", 30*time.Second); !errors.Is(err, ErrSessionOwnershipLost) {
		t.Fatalf("renewal after release = %v, want ErrSessionOwnershipLost", err)
	}
}

func TestConversationSessionMigrationLocksBeforeLeaseCheck(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	from := t.TempDir()
	to := t.TempDir()
	if _, err := database.CreateConversationSession(from, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript")}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get SQL database: %v", err)
	}
	probe, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("open probe connection: %v", err)
	}
	defer probe.Close()
	if _, err := probe.ExecContext(context.Background(), "PRAGMA busy_timeout = 0"); err != nil {
		t.Fatalf("disable probe lock wait: %v", err)
	}
	checked := false
	if err := database.Callback().Query().Before("gorm:query").Register("test:migration_write_lock", func(tx *gorm.DB) {
		if tx.Statement.Table != "conversation_sessions" {
			return
		}
		checked = true
		if _, err := probe.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err == nil {
			_, _ = probe.ExecContext(context.Background(), "ROLLBACK")
			t.Error("migration did not acquire the write lock before checking leases")
		} else if !isSessionLockContention(err) {
			t.Errorf("write-lock probe failed unexpectedly: %v", err)
		}
	}); err != nil {
		t.Fatalf("register lease-check probe: %v", err)
	}
	if moved, err := database.MigrateConversationSessions(from, to); err != nil || moved != 1 {
		t.Fatalf("migrate session = %d, %v; want 1, nil", moved, err)
	}
	if !checked {
		t.Fatal("migration did not check source leases")
	}
}

func TestConversationSessionMigrationAndAcquisitionOrderings(t *testing.T) {
	for _, migrationFirst := range []bool{true, false} {
		name := "acquisition_first"
		if migrationFirst {
			name = "migration_first"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "golemmus.db")
			first := openSessionTestDB(t, path)
			second := openSessionTestDB(t, path)
			from := t.TempDir()
			to := t.TempDir()
			target, err := first.CreateConversationSession(from, SessionSnapshot{History: []byte("target history"), Transcript: []byte("target transcript"), Preview: "target"})
			if err != nil {
				t.Fatalf("create target: %v", err)
			}
			idle, err := first.CreateConversationSession(from, SessionSnapshot{History: []byte("idle history"), Transcript: []byte("idle transcript"), Preview: "idle"})
			if err != nil {
				t.Fatalf("create idle source: %v", err)
			}
			paused := make(chan struct{})
			contended := make(chan struct{}, 1)
			release := make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			pause := sync.OnceFunc(func() {
				close(paused)
				<-release
			})
			if err := first.Callback().Query().Before("gorm:query").Register("test:pause_lease_check", func(tx *gorm.DB) {
				if tx.Statement.Table == "conversation_sessions" {
					pause()
				}
			}); err != nil {
				t.Fatalf("register lease-check barrier: %v", err)
			}
			if err := second.Callback().Raw().After("gorm:raw").Register("test:observe_contention", func(tx *gorm.DB) {
				if tx.Statement.SQL.String() == "BEGIN IMMEDIATE" && isSessionLockContention(tx.Error) {
					select {
					case contended <- struct{}{}:
					default:
					}
				}
			}); err != nil {
				t.Fatalf("register contention observer: %v", err)
			}
			type outcome struct {
				moved   int64
				session ConversationSession
				err     error
			}
			operate := func(database *DB, migrate bool, result chan<- outcome) {
				if migrate {
					moved, err := database.MigrateConversationSessions(from, to)
					result <- outcome{moved: moved, err: err}
					return
				}
				session, err := database.LeaseConversationSession(target.ID, from, "owner", time.Hour)
				result <- outcome{session: session, err: err}
			}
			firstResult := make(chan outcome, 1)
			secondResult := make(chan outcome, 1)
			go operate(first, migrationFirst, firstResult)
			waitSessionTestSignal(t, paused, "first operation lease check")
			go operate(second, !migrationFirst, secondResult)
			waitSessionTestSignal(t, contended, "second operation write-lock contention")
			resume()
			var firstOutcome, secondOutcome outcome
			select {
			case firstOutcome = <-firstResult:
			case <-time.After(5 * time.Second):
				t.Fatal("first operation did not finish")
			}
			select {
			case secondOutcome = <-secondResult:
			case <-time.After(5 * time.Second):
				t.Fatal("second operation did not finish")
			}
			if firstOutcome.err != nil {
				t.Fatalf("first operation failed: %v", firstOutcome.err)
			}
			if migrationFirst {
				if firstOutcome.moved != 2 || !errors.Is(secondOutcome.err, ErrSessionNotFound) {
					t.Fatalf("migration/acquisition outcomes = %#v, %#v; want 2 moves and ErrSessionNotFound", firstOutcome, secondOutcome)
				}
				target.Directory = to
				idle.Directory = to
			} else {
				if secondOutcome.moved != 0 || !errors.Is(secondOutcome.err, ErrSessionLeased) {
					t.Fatalf("migration outcome = %#v; want 0 moves and ErrSessionLeased", secondOutcome)
				}
				target = firstOutcome.session
				if target.LeaseToken != "owner" || target.LeaseExpiresAt == nil || !target.LeaseExpiresAt.After(time.Now()) {
					t.Fatalf("acquired aggregate lacks the live lease: %#v", target)
				}
			}
			for _, expected := range []ConversationSession{target, idle} {
				got, err := second.GetConversationSession(expected.ID, expected.Directory)
				if err != nil || !sessionTestRecordsEqual(got, expected) {
					t.Fatalf("session after competing operations = %#v, %v; want %#v", got, err, expected)
				}
			}
			if err := second.Exec("BEGIN IMMEDIATE").Error; err != nil {
				t.Fatalf("operation retained a write transaction: %v", err)
			}
			if err := second.Exec("ROLLBACK").Error; err != nil {
				t.Fatalf("release verification lock: %v", err)
			}
		})
	}
}

func TestConversationSessionWriteRetriesAreBounded(t *testing.T) {
	for _, operation := range []string{"migration", "acquisition"} {
		t.Run(operation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "golemmus.db")
			blocker := openSessionTestDB(t, path)
			contender := openSessionTestDB(t, path)
			from := t.TempDir()
			to := t.TempDir()
			session, err := blocker.CreateConversationSession(from, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "unchanged"})
			if err != nil {
				t.Fatalf("create session: %v", err)
			}
			if err := contender.Exec("PRAGMA busy_timeout = 2000").Error; err != nil {
				t.Fatalf("set original lock timeout: %v", err)
			}
			if err := blocker.Exec("BEGIN IMMEDIATE").Error; err != nil {
				t.Fatalf("hold write lock: %v", err)
			}
			defer blocker.Exec("ROLLBACK")
			attempts := 0
			if err := contender.Callback().Raw().After("gorm:raw").Register("test:count_lock_attempts", func(tx *gorm.DB) {
				if tx.Statement.SQL.String() == "BEGIN IMMEDIATE" {
					attempts++
				}
			}); err != nil {
				t.Fatalf("register attempt counter: %v", err)
			}
			if operation == "migration" {
				moved, migrateErr := contender.MigrateConversationSessions(from, to)
				if moved != 0 || !isSessionLockContention(migrateErr) {
					t.Fatalf("contended migration = %d, %v; want 0 and lock contention", moved, migrateErr)
				}
			} else {
				leased, leaseErr := contender.LeaseConversationSession(session.ID, from, "owner", time.Hour)
				if !reflect.DeepEqual(leased, ConversationSession{}) || !isSessionLockContention(leaseErr) {
					t.Fatalf("contended acquisition = %#v, %v; want empty aggregate and lock contention", leased, leaseErr)
				}
			}
			if attempts != sessionWriteAttempts {
				t.Fatalf("write-lock attempts = %d, want %d", attempts, sessionWriteAttempts)
			}
			var busyTimeout int
			if err := contender.Raw("PRAGMA busy_timeout").Scan(&busyTimeout).Error; err != nil || busyTimeout != 2000 {
				t.Fatalf("restored lock timeout = %d, %v; want 2000, nil", busyTimeout, err)
			}
			got, err := blocker.GetConversationSession(session.ID, from)
			if err != nil || !sessionTestRecordsEqual(got, session) {
				t.Fatalf("contended operation changed session: %#v, %v; want %#v", got, err, session)
			}
		})
	}
}

func TestConversationSessionWriteRetriesCommitContention(t *testing.T) {
	for _, operation := range []string{"migration", "acquisition"} {
		t.Run(operation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "golemmus.db")
			writer := openSessionTestDB(t, path)
			// Commit-time contention against a competing reader only occurs in
			// rollback journal mode (WAL allows concurrent readers during COMMIT).
			if err := writer.Exec("PRAGMA journal_mode = DELETE").Error; err != nil {
				t.Fatalf("set rollback journal mode: %v", err)
			}
			readerGorm, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				t.Fatalf("open reader database: %v", err)
			}
			readerSQL, err := readerGorm.DB()
			if err != nil {
				t.Fatalf("get reader SQL database: %v", err)
			}
			readerSQL.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = readerSQL.Close() })
			reader := &DB{DB: readerGorm}
			from := t.TempDir()
			to := t.TempDir()
			session, err := writer.CreateConversationSession(from, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "preview"})
			if err != nil {
				t.Fatalf("create session: %v", err)
			}
			blockCommit := sync.OnceFunc(func() {
				if err := reader.Exec("BEGIN").Error; err != nil {
					t.Fatalf("begin competing read: %v", err)
				}
				if _, err := reader.GetConversationSession(session.ID, from); err != nil {
					t.Fatalf("hold competing read lock: %v", err)
				}
			})
			defer reader.Exec("ROLLBACK")
			if err := writer.Callback().Raw().Before("gorm:raw").Register("test:block_first_commit", func(tx *gorm.DB) {
				if tx.Statement.SQL.String() == "COMMIT" {
					blockCommit()
				}
			}); err != nil {
				t.Fatalf("register commit barrier: %v", err)
			}
			attempts := 0
			contended := false
			if err := writer.Callback().Raw().After("gorm:raw").Register("test:release_commit_barrier", func(tx *gorm.DB) {
				if tx.Statement.SQL.String() == "BEGIN IMMEDIATE" {
					attempts++
				}
				if tx.Statement.SQL.String() == "COMMIT" && isSessionLockContention(tx.Error) {
					contended = true
					if err := reader.Exec("ROLLBACK").Error; err != nil {
						t.Fatalf("release competing read lock: %v", err)
					}
				}
			}); err != nil {
				t.Fatalf("register commit observer: %v", err)
			}
			if operation == "migration" {
				if moved, err := writer.MigrateConversationSessions(from, to); moved != 1 || err != nil {
					t.Fatalf("retry migration = %d, %v; want 1, nil", moved, err)
				}
				session.Directory = to
			} else {
				session, err = writer.LeaseConversationSession(session.ID, from, "owner", time.Hour)
				if err != nil || session.LeaseToken != "owner" {
					t.Fatalf("retry acquisition = %#v, %v; want live owner lease", session, err)
				}
			}
			if !contended || attempts != 2 {
				t.Fatalf("commit contention = %v, attempts = %d; want true, 2", contended, attempts)
			}
			got, err := reader.GetConversationSession(session.ID, session.Directory)
			if err != nil || !sessionTestRecordsEqual(got, session) {
				t.Fatalf("aggregate after retry = %#v, %v; want %#v", got, err, session)
			}
		})
	}
}

func TestConversationSessionWriteRollback(t *testing.T) {
	for _, operation := range []string{"migration", "acquisition"} {
		for _, boundary := range []string{"lease_check", "update", "commit", "cancelled_commit"} {
			t.Run(operation+"/"+boundary, func(t *testing.T) {
				database := openSessionTestDB(t, filepath.Join(t.TempDir(), "golemmus.db"))
				from := t.TempDir()
				to := t.TempDir()
				for _, directory := range []string{from, from, to} {
					if _, err := database.CreateConversationSession(directory, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: directory}); err != nil {
						t.Fatalf("create session: %v", err)
					}
				}
				var before []ConversationSession
				if err := database.Order("id").Find(&before).Error; err != nil {
					t.Fatalf("snapshot records: %v", err)
				}
				target, err := database.FindNewestAvailableConversationSession(from)
				if err != nil {
					t.Fatalf("find lease target: %v", err)
				}
				injected := errors.New("injected session write failure")
				attempts := 0
				if err := database.Callback().Raw().After("gorm:raw").Register("test:count_lock_attempts", func(tx *gorm.DB) {
					if tx.Statement.SQL.String() == "BEGIN IMMEDIATE" {
						attempts++
					}
				}); err != nil {
					t.Fatalf("register attempt counter: %v", err)
				}
				switch boundary {
				case "lease_check":
					if err := database.Callback().Query().Before("gorm:query").Register("test:fail_lease_check", func(tx *gorm.DB) {
						tx.AddError(injected)
					}); err != nil {
						t.Fatalf("register lease-check failure: %v", err)
					}
				case "update":
					if err := database.Callback().Update().After("gorm:update").Register("test:fail_after_update", func(tx *gorm.DB) {
						tx.AddError(injected)
					}); err != nil {
						t.Fatalf("register update failure: %v", err)
					}
				case "commit":
					if err := database.Callback().Raw().Before("gorm:raw").Register("test:fail_commit", func(tx *gorm.DB) {
						if tx.Statement.SQL.String() == "COMMIT" {
							tx.AddError(injected)
						}
					}); err != nil {
						t.Fatalf("register commit failure: %v", err)
					}
				case "cancelled_commit":
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					database = &DB{DB: database.WithContext(ctx)}
					injected = context.Canceled
					if err := database.Callback().Update().After("gorm:update").Register("test:cancel_after_update", func(tx *gorm.DB) {
						cancel()
					}); err != nil {
						t.Fatalf("register update cancellation: %v", err)
					}
				}
				if operation == "migration" {
					moved, err := database.MigrateConversationSessions(from, to)
					if moved != 0 || !errors.Is(err, injected) {
						t.Fatalf("failed migration = %d, %v; want 0 and injected failure", moved, err)
					}
				} else {
					leased, err := database.LeaseConversationSession(target.ID, from, "owner", time.Hour)
					if !reflect.DeepEqual(leased, ConversationSession{}) || !errors.Is(err, injected) {
						t.Fatalf("failed acquisition = %#v, %v; want empty aggregate and injected failure", leased, err)
					}
				}
				if attempts != 1 {
					t.Fatalf("non-contention failure retried %d times, want 1 attempt", attempts)
				}
				database = &DB{DB: database.WithContext(context.Background())}
				if boundary == "lease_check" {
					if err := database.Callback().Query().Remove("test:fail_lease_check"); err != nil {
						t.Fatalf("remove lease-check failure: %v", err)
					}
				}
				var after []ConversationSession
				if err := database.Order("id").Find(&after).Error; err != nil || !reflect.DeepEqual(after, before) {
					t.Fatalf("rollback records = %#v, %v; want %#v", after, err, before)
				}
				if err := database.Exec("BEGIN IMMEDIATE").Error; err != nil {
					t.Fatalf("failed operation retained a transaction: %v", err)
				}
				if err := database.Exec("ROLLBACK").Error; err != nil {
					t.Fatalf("release verification lock: %v", err)
				}
			})
		}
	}
}

func TestConversationSessionMigrationPreservesAggregateMetadata(t *testing.T) {
	database := openSessionTestDB(t, filepath.Join(t.TempDir(), "golemmus.db"))
	from := t.TempDir()
	to := t.TempDir()
	created := time.Date(2025, time.January, 2, 3, 4, 5, 123456789, time.UTC)
	updated := created.Add(48 * time.Hour)
	expired := created.Add(time.Hour)
	live := time.Now().Add(time.Hour)
	records := []ConversationSession{
		{ID: "source-expired", Directory: from, CreatedAt: created, UpdatedAt: updated, Version: 7, History: []byte("expired history"), Transcript: []byte("expired transcript"), Preview: "expired preview", LeaseToken: "expired-owner", LeaseExpiresAt: &expired},
		{ID: "source-idle", Directory: from, CreatedAt: created.Add(time.Hour), UpdatedAt: updated.Add(time.Hour), Version: ConversationSessionVersion, History: []byte("idle history"), Transcript: []byte("idle transcript"), Preview: "idle preview"},
		{ID: "destination-live", Directory: to, CreatedAt: created.Add(2 * time.Hour), UpdatedAt: updated.Add(2 * time.Hour), Version: ConversationSessionVersion, History: []byte("live history"), Transcript: []byte("live transcript"), Preview: "live preview", LeaseToken: "destination-owner", LeaseExpiresAt: &live},
		{ID: "destination-idle", Directory: to, CreatedAt: created.Add(3 * time.Hour), UpdatedAt: updated.Add(3 * time.Hour), Version: 9, History: []byte("destination history"), Transcript: []byte("destination transcript"), Preview: "destination preview"},
	}
	if err := database.Create(&records).Error; err != nil {
		t.Fatalf("create aggregates: %v", err)
	}
	var expected []ConversationSession
	if err := database.Order("id").Find(&expected).Error; err != nil {
		t.Fatalf("snapshot complete aggregates: %v", err)
	}
	for index := range expected {
		if expected[index].Directory == from {
			expected[index].Directory = to
		}
	}
	if moved, err := database.MigrateConversationSessions(from, to); moved != 2 || err != nil {
		t.Fatalf("migrate aggregates = %d, %v; want 2, nil", moved, err)
	}
	var got []ConversationSession
	if err := database.Order("id").Find(&got).Error; err != nil || !reflect.DeepEqual(got, expected) {
		t.Fatalf("migrated aggregates = %#v, %v; want %#v", got, err, expected)
	}
}

func sessionTestRecordsEqual(got, expected ConversationSession) bool {
	if !got.CreatedAt.Equal(expected.CreatedAt) || !got.UpdatedAt.Equal(expected.UpdatedAt) {
		return false
	}
	if got.LeaseExpiresAt == nil || expected.LeaseExpiresAt == nil {
		if got.LeaseExpiresAt != expected.LeaseExpiresAt {
			return false
		}
	} else if !got.LeaseExpiresAt.Equal(*expected.LeaseExpiresAt) {
		return false
	}
	got.CreatedAt = expected.CreatedAt
	got.UpdatedAt = expected.UpdatedAt
	got.LeaseExpiresAt = expected.LeaseExpiresAt
	return reflect.DeepEqual(got, expected)
}

func openSessionTestDB(t *testing.T, path string) *DB {
	t.Helper()
	database, err := InitDB(path)
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get SQL database: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return database
}

func waitSessionTestSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestConversationSessionPruningAndAcquisitionOrderings(t *testing.T) {
	for _, acquireFirst := range []bool{true, false} {
		name := "prune_first"
		if acquireFirst {
			name = "acquisition_first"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			first, second := openSessionTestDB(t, path), openSessionTestDB(t, path)
			directory := t.TempDir()
			target, err := first.CreateConversationSession(directory, SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "old"})
			if err != nil {
				t.Fatal(err)
			}
			aged := time.Now().Add(-48 * time.Hour)
			if err := first.Model(&ConversationSession{}).Where("id = ?", target.ID).UpdateColumn("updated_at", aged).Error; err != nil {
				t.Fatal(err)
			}
			paused, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			pause := sync.OnceFunc(func() { close(paused); <-release })
			type outcome struct {
				pruned int64
				err    error
			}
			result := make(chan outcome, 1)
			if acquireFirst {
				if err := first.Callback().Delete().Before("gorm:delete").Register("test:pause_prune", func(tx *gorm.DB) { pause() }); err != nil {
					t.Fatal(err)
				}
				go func() {
					count, err := first.PruneConversationSessions(24*time.Hour, directory)
					result <- outcome{pruned: count, err: err}
				}()
				waitSessionTestSignal(t, paused, "prune before its delete")
				if _, err := second.LeaseConversationSession(target.ID, directory, "owner", time.Hour); err != nil {
					t.Fatal(err)
				}
				if err := second.Model(&ConversationSession{}).Where("id = ?", target.ID).UpdateColumn("updated_at", aged).Error; err != nil {
					t.Fatal(err)
				}
			} else {
				if err := first.Callback().Raw().Before("gorm:raw").Register("test:pause_acquisition", func(tx *gorm.DB) {
					if tx.Statement.SQL.String() == "BEGIN IMMEDIATE" {
						pause()
					}
				}); err != nil {
					t.Fatal(err)
				}
				go func() {
					_, err := first.LeaseConversationSession(target.ID, directory, "owner", time.Hour)
					result <- outcome{err: err}
				}()
				waitSessionTestSignal(t, paused, "acquisition before its write lock")
				if count, err := second.PruneConversationSessions(24*time.Hour, directory); err != nil || count != 1 {
					t.Fatalf("prune before acquisition = %d, %v", count, err)
				}
			}
			resume()
			select {
			case got := <-result:
				if acquireFirst && (got.err != nil || got.pruned != 0) {
					t.Fatalf("prune deleted a concurrently acquired lease: %+v", got)
				}
				if !acquireFirst && !errors.Is(got.err, ErrSessionNotFound) {
					t.Fatalf("acquisition resurrected a pruned session: %+v", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("competing maintenance operation did not finish")
			}
			current, err := second.GetConversationSession(target.ID, directory)
			if acquireFirst {
				if err != nil || current.LeaseToken != "owner" || current.LeaseExpiresAt == nil || !current.LeaseExpiresAt.After(time.Now()) || !current.UpdatedAt.Equal(aged) || string(current.History) != string(target.History) || string(current.Transcript) != string(target.Transcript) {
					t.Fatalf("prune changed the acquired aggregate: %+v, %v", current, err)
				}
			} else if !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("pruned session survived competing acquisition: %+v, %v", current, err)
			}
		})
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
	if err := database.Model(&ConversationSession{}).Where("id = ?", live.ID).Update("updated_at", time.Now().Add(-2*time.Hour)).Error; err != nil {
		t.Fatalf("set session timestamp: %v", err)
	}
	beforeMigration, err := database.GetConversationSession(live.ID, from)
	if err != nil {
		t.Fatalf("get source session before migration: %v", err)
	}
	destination := create(to, "destination")
	if moved, err := database.MigrateConversationSessions(from, to); err != nil || moved != 1 {
		t.Fatalf("migrate session = %d, %v; want 1, nil", moved, err)
	}
	migrated, err := database.GetConversationSession(live.ID, to)
	if err != nil {
		t.Fatalf("migrated session unavailable: %v", err)
	}
	if migrated.ID != beforeMigration.ID || !migrated.CreatedAt.Equal(beforeMigration.CreatedAt) || !migrated.UpdatedAt.Equal(beforeMigration.UpdatedAt) || string(migrated.History) != string(beforeMigration.History) || string(migrated.Transcript) != string(beforeMigration.Transcript) {
		t.Fatalf("migration did not preserve source record: got %#v, want %#v", migrated, beforeMigration)
	}
	if _, err := database.GetConversationSession(destination.ID, to); err != nil {
		t.Fatalf("destination record was not preserved: %v", err)
	}
	old := create(to, "old")
	if err := database.Model(&ConversationSession{}).Where("id = ?", old.ID).Update("updated_at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatalf("age session: %v", err)
	}
	if pruned, err := database.PruneConversationSessions(24*time.Hour, to); err != nil || pruned != 1 {
		t.Fatalf("prune sessions = %d, %v; want 1, nil", pruned, err)
	}
}

func TestConversationSessionsIDOnlyMaintenance(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	dirA := t.TempDir()
	dirB := t.TempDir()
	sA, err := database.CreateConversationSession(dirA, SessionSnapshot{History: []byte("a history"), Transcript: []byte("a transcript"), Preview: "a"})
	if err != nil {
		t.Fatalf("create session in directory A: %v", err)
	}
	sB, err := database.CreateConversationSession(dirB, SessionSnapshot{History: []byte("b history"), Transcript: []byte("b transcript"), Preview: "b"})
	if err != nil {
		t.Fatalf("create session in directory B: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", sA.ID).Update("updated_at", "2026-10-04 12:00:00").Error; err != nil {
		t.Fatalf("age session A: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", sB.ID).Update("updated_at", "2026-10-04 13:00:00").Error; err != nil {
		t.Fatalf("fresh session B: %v", err)
	}

	sessions, err := database.ListConversationSessions("")
	if err != nil {
		t.Fatalf("list all-directory sessions: %v", err)
	}
	if len(sessions) != 2 || sessions[0].ID != sB.ID || sessions[1].ID != sA.ID {
		t.Fatalf("all-directory listing = %#v, want [%s, %s] newest-first", sessions, sB.ID, sA.ID)
	}

	got, err := database.GetConversationSession(sB.ID, "")
	if err != nil || got.ID != sB.ID {
		t.Fatalf("get session by ID = %#v, err = %v, want session B", got, err)
	}

	if _, err := database.LeaseConversationSession(sB.ID, "", "owner", time.Hour); err != nil {
		t.Fatalf("lease session by ID: %v", err)
	}
	if _, err := database.LeaseConversationSession(sB.ID, "", "other", time.Hour); !errors.Is(err, ErrSessionLeased) {
		t.Fatalf("second lease error = %v, want ErrSessionLeased", err)
	}
	if _, err := database.LeaseConversationSession(sB.ID, dirA, "third", time.Hour); !errors.Is(err, ErrSessionLeased) {
		t.Fatalf("wrong-directory lease error = %v, want ErrSessionLeased", err)
	}

	newest, err := database.FindNewestAvailableConversationSession("")
	if err != nil || newest.ID != sA.ID {
		t.Fatalf("newest available session = %#v, err = %v, want session A while B is leased", newest, err)
	}

	if err := database.DeleteConversationSession(sA.ID, ""); err != nil {
		t.Fatalf("delete session A by ID: %v", err)
	}
	if _, err := database.GetConversationSession(sA.ID, ""); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("get deleted session error = %v, want ErrSessionNotFound", err)
	}

	scopedDatabase, err := InitDB(filepath.Join(t.TempDir(), "scoped.db"))
	if err != nil {
		t.Fatalf("initialize scoped database: %v", err)
	}
	scopedA, err := scopedDatabase.CreateConversationSession(dirA, SessionSnapshot{History: []byte("scoped a"), Transcript: []byte("scoped a"), Preview: "scoped a"})
	if err != nil {
		t.Fatalf("create scoped session A: %v", err)
	}
	if _, err := scopedDatabase.CreateConversationSession(dirB, SessionSnapshot{History: []byte("scoped b"), Transcript: []byte("scoped b"), Preview: "scoped b"}); err != nil {
		t.Fatalf("create scoped session B: %v", err)
	}
	scoped, err := scopedDatabase.ListConversationSessions(dirA)
	if err != nil {
		t.Fatalf("list scoped sessions: %v", err)
	}
	if len(scoped) != 1 || scoped[0].ID != scopedA.ID {
		t.Fatalf("scoped listing = %#v, want only session A", scoped)
	}
}

func TestListConversationSessionDirectories(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	dirA := t.TempDir()
	dirB := t.TempDir()
	sA, err := database.CreateConversationSession(dirA, SessionSnapshot{History: []byte("a history"), Transcript: []byte("a transcript"), Preview: "a"})
	if err != nil {
		t.Fatalf("create session in directory A: %v", err)
	}
	sB, err := database.CreateConversationSession(dirB, SessionSnapshot{History: []byte("b history"), Transcript: []byte("b transcript"), Preview: "b"})
	if err != nil {
		t.Fatalf("create session in directory B: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", sA.ID).Update("updated_at", "2026-10-04 12:00:00").Error; err != nil {
		t.Fatalf("age session A: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", sB.ID).Update("updated_at", "2026-10-04 13:00:00").Error; err != nil {
		t.Fatalf("fresh session B: %v", err)
	}

	canonicalA, err := CanonicalDirectory(dirA)
	if err != nil {
		t.Fatalf("canonicalize directory A: %v", err)
	}
	canonicalB, err := CanonicalDirectory(dirB)
	if err != nil {
		t.Fatalf("canonicalize directory B: %v", err)
	}
	directories, err := database.ListConversationSessionDirectories()
	if err != nil {
		t.Fatalf("list session directories: %v", err)
	}
	if !reflect.DeepEqual(directories, []string{canonicalB, canonicalA}) {
		t.Fatalf("session directories = %#v, want [%s, %s] newest-first", directories, canonicalB, canonicalA)
	}

	emptyDatabase, err := InitDB(filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatalf("initialize empty database: %v", err)
	}
	empty, err := emptyDatabase.ListConversationSessionDirectories()
	if err != nil {
		t.Fatalf("list directories of empty database: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty database directories = %#v, want empty", empty)
	}
}

func TestImportConversationSessionPoliciesAndValidation(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	dirA := t.TempDir()
	dirB := t.TempDir()
	canonicalA, err := CanonicalDirectory(dirA)
	if err != nil {
		t.Fatalf("canonicalize dirA: %v", err)
	}
	canonicalB, err := CanonicalDirectory(dirB)
	if err != nil {
		t.Fatalf("canonicalize dirB: %v", err)
	}

	createdAt := time.Date(2025, 11, 1, 10, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2025, 11, 2, 12, 30, 0, 0, time.UTC)
	futureLease := time.Now().Add(time.Hour)

	baseRow := ConversationSession{
		ID:             "550e8400-e29b-41d4-a716-446655440001",
		Directory:      dirA,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
		Version:        ConversationSessionVersion,
		History:        []byte(`{"version":1}`),
		Transcript:     []byte(`{"version":1}`),
		Checkpoints:    []byte(`{"version":1}`),
		Preview:        "first prompt",
		Title:          "initial title",
		LeaseToken:     "stale-lease",
		LeaseExpiresAt: &futureLease,
	}

	// 1. Fresh insert preserves timestamps and clears lease fields.
	got, outcome, err := database.ImportConversationSession(baseRow, ImportConflictNewID)
	if err != nil {
		t.Fatalf("import created: %v", err)
	}
	if outcome != ImportOutcomeCreated {
		t.Fatalf("outcome = %q, want %q", outcome, ImportOutcomeCreated)
	}
	if got.ID != baseRow.ID || got.Directory != canonicalA {
		t.Fatalf("imported row = %+v, want id=%q dir=%q", got, baseRow.ID, canonicalA)
	}
	if got.LeaseToken != "" || got.LeaseExpiresAt != nil {
		t.Fatalf("expected cleared lease fields, got token=%q expires=%v", got.LeaseToken, got.LeaseExpiresAt)
	}
	stored, err := database.GetConversationSession(baseRow.ID, "")
	if err != nil {
		t.Fatalf("get stored session: %v", err)
	}
	if !stored.CreatedAt.UTC().Equal(createdAt) || !stored.UpdatedAt.UTC().Equal(updatedAt) {
		t.Fatalf("timestamps = (%v, %v), want (%v, %v)", stored.CreatedAt.UTC(), stored.UpdatedAt.UTC(), createdAt, updatedAt)
	}

	// 2. Skip returns existing row without modifying it.
	modifiedRow := baseRow
	modifiedRow.Directory = dirB
	modifiedRow.Title = "modified title"
	modifiedRow.UpdatedAt = updatedAt.Add(2 * time.Hour)
	gotSkip, outcome, err := database.ImportConversationSession(modifiedRow, ImportConflictSkip)
	if err != nil {
		t.Fatalf("import skip: %v", err)
	}
	if outcome != ImportOutcomeSkipped {
		t.Fatalf("outcome = %q, want %q", outcome, ImportOutcomeSkipped)
	}
	if gotSkip.Title != "initial title" || gotSkip.Directory != canonicalA {
		t.Fatalf("skip returned %+v, want original row", gotSkip)
	}

	// 3. New-ID mints a fresh UUID and preserves timestamps.
	gotNew, outcome, err := database.ImportConversationSession(modifiedRow, ImportConflictNewID)
	if err != nil {
		t.Fatalf("import new-id: %v", err)
	}
	if outcome != ImportOutcomeCreatedNew {
		t.Fatalf("outcome = %q, want %q", outcome, ImportOutcomeCreatedNew)
	}
	if gotNew.ID == "" || gotNew.ID == baseRow.ID {
		t.Fatalf("new-id returned %q, want distinct non-empty ID", gotNew.ID)
	}
	storedNew, err := database.GetConversationSession(gotNew.ID, "")
	if err != nil {
		t.Fatalf("get new-id session: %v", err)
	}
	if storedNew.Directory != canonicalB || storedNew.Title != "modified title" || !storedNew.UpdatedAt.UTC().Equal(modifiedRow.UpdatedAt) {
		t.Fatalf("new-id stored row = %+v", storedNew)
	}

	// 4. Overwrite on unleased row updates all columns and preserves UpdatedAt.
	overwriteRow := baseRow
	overwriteRow.Directory = dirB
	overwriteRow.Title = "overwritten title"
	overwriteRow.Preview = "overwritten preview"
	overwriteRow.CreatedAt = createdAt.Add(-time.Hour)
	overwriteRow.UpdatedAt = updatedAt.Add(-30 * time.Minute)
	gotOver, outcome, err := database.ImportConversationSession(overwriteRow, ImportConflictOverwrite)
	if err != nil {
		t.Fatalf("import overwrite: %v", err)
	}
	if outcome != ImportOutcomeOverwritten {
		t.Fatalf("outcome = %q, want %q", outcome, ImportOutcomeOverwritten)
	}
	if gotOver.ID != baseRow.ID || gotOver.Directory != canonicalB {
		t.Fatalf("overwrite returned %+v", gotOver)
	}
	storedOver, err := database.GetConversationSession(baseRow.ID, "")
	if err != nil {
		t.Fatalf("get overwritten session: %v", err)
	}
	if storedOver.Title != "overwritten title" || storedOver.Preview != "overwritten preview" || storedOver.Directory != canonicalB {
		t.Fatalf("overwritten stored row = %+v", storedOver)
	}
	if !storedOver.CreatedAt.UTC().Equal(overwriteRow.CreatedAt) || !storedOver.UpdatedAt.UTC().Equal(overwriteRow.UpdatedAt) {
		t.Fatalf("overwritten timestamps = (%v, %v), want (%v, %v)", storedOver.CreatedAt.UTC(), storedOver.UpdatedAt.UTC(), overwriteRow.CreatedAt, overwriteRow.UpdatedAt)
	}

	// 5. Overwrite on actively leased row fails with ErrSessionLeased.
	if _, err := database.LeaseConversationSession(baseRow.ID, "", "active-lease", time.Minute); err != nil {
		t.Fatalf("lease session: %v", err)
	}
	overwriteRow.Title = "should not apply"
	if _, _, err := database.ImportConversationSession(overwriteRow, ImportConflictOverwrite); !errors.Is(err, ErrSessionLeased) {
		t.Fatalf("overwrite leased err = %v, want ErrSessionLeased", err)
	}
	stillStored, err := database.GetConversationSession(baseRow.ID, "")
	if err != nil {
		t.Fatalf("get leased session: %v", err)
	}
	if stillStored.Title != "overwritten title" {
		t.Fatalf("leased row was mutated: title = %q", stillStored.Title)
	}

	// 6. Validation errors.
	badVersion := baseRow
	badVersion.Version = 99
	if _, _, err := database.ImportConversationSession(badVersion, ImportConflictNewID); err == nil {
		t.Fatalf("expected error for unsupported version")
	}

	badSnapshot := baseRow
	badSnapshot.Transcript = nil
	if _, _, err := database.ImportConversationSession(badSnapshot, ImportConflictNewID); err == nil {
		t.Fatalf("expected error for empty transcript")
	}

	badDir := baseRow
	badDir.Directory = filepath.Join(t.TempDir(), "does-not-exist")
	if _, _, err := database.ImportConversationSession(badDir, ImportConflictNewID); err == nil {
		t.Fatalf("expected error for nonexistent directory")
	}

	if _, _, err := database.ImportConversationSession(baseRow, ImportConflictPolicy("invalid")); err == nil {
		t.Fatalf("expected error for invalid conflict policy")
	}
}

func TestMarkConversationSessionUnreadPreservesUpdatedAt(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "unread.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	dir := t.TempDir()
	row, err := database.CreateConversationSession(dir, SessionSnapshot{
		History:    []byte("history"),
		Transcript: []byte("transcript"),
		Preview:    "hello unread",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if row.Unread {
		t.Fatalf("expected new session Unread=false, got true")
	}

	pinned := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	if err := database.Model(&ConversationSession{}).Where("id = ?", row.ID).UpdateColumn("updated_at", pinned).Error; err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}
	before, err := database.GetConversationSession(row.ID, dir)
	if err != nil {
		t.Fatalf("get session before unread: %v", err)
	}

	if err := database.MarkConversationSessionUnread(row.ID, true); err != nil {
		t.Fatalf("mark unread true: %v", err)
	}
	afterTrue, err := database.GetConversationSession(row.ID, dir)
	if err != nil {
		t.Fatalf("get session after unread true: %v", err)
	}
	if !afterTrue.Unread {
		t.Fatalf("expected Unread=true after marking unread")
	}
	if !afterTrue.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("UpdatedAt changed on mark unread true: got %v, want %v", afterTrue.UpdatedAt, before.UpdatedAt)
	}

	if err := database.MarkConversationSessionUnread(row.ID, false); err != nil {
		t.Fatalf("mark unread false: %v", err)
	}
	afterFalse, err := database.GetConversationSession(row.ID, dir)
	if err != nil {
		t.Fatalf("get session after unread false: %v", err)
	}
	if afterFalse.Unread {
		t.Fatalf("expected Unread=false after clearing unread")
	}
	if !afterFalse.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("UpdatedAt changed on mark unread false: got %v, want %v", afterFalse.UpdatedAt, before.UpdatedAt)
	}

	if err := database.MarkConversationSessionUnread("nonexistent-id", true); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("missing session error = %v, want ErrSessionNotFound", err)
	}
}
