package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/session"
	"gorm.io/gorm"
)

func openSessionStoreTest(t *testing.T) (*SessionStore, *DB, string) {
	t.Helper()
	database := openSessionTestDB(t, filepath.Join(t.TempDir(), "sessions.db"))
	return NewSessionStore(database), database, t.TempDir()
}

func TestSessionStoreAdapterPersistsAndScopesDirectory(t *testing.T) {
	store, _, directory := openSessionStoreTest(t)
	ctx := context.Background()
	first, err := store.Create(ctx, directory, session.Checkpoint{History: []byte("first history"), Transcript: []byte("first transcript"), Preview: "first"})
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	second, err := store.Create(ctx, directory, session.Checkpoint{History: []byte("second history"), Transcript: []byte("second transcript"), Preview: "second"})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if _, err := store.Create(ctx, t.TempDir(), session.Checkpoint{History: []byte("other"), Transcript: []byte("other"), Preview: "other"}); err != nil {
		t.Fatalf("create other: %v", err)
	}
	if first.Version != session.Version || second.Version != session.Version {
		t.Fatalf("created versions = %d, %d; want %d", first.Version, second.Version, session.Version)
	}
	if first.Directory != second.Directory {
		t.Fatalf("created directories differ: %q, %q", first.Directory, second.Directory)
	}
	values, err := store.List(ctx, directory)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(values) != 2 || values[0].ID != second.ID || values[1].ID != first.ID {
		t.Fatalf("list = %+v; want newest first", values)
	}
	loaded, err := store.Load(ctx, first.ID, directory)
	if err != nil || string(loaded.History) != "first history" || string(loaded.Transcript) != "first transcript" || loaded.Preview != "first" {
		t.Fatalf("load = %+v, %v", loaded, err)
	}
	_, lease, err := store.AcquireLease(ctx, first.ID, directory, time.Hour)
	if err != nil || lease == "" {
		t.Fatalf("acquire = %q, %v; want a lease capability", lease, err)
	}
	if err := store.Save(ctx, first.ID, lease, session.Checkpoint{History: []byte("changed history"), Transcript: []byte("changed transcript"), Preview: "changed"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err = store.Load(ctx, first.ID, directory)
	if err != nil || string(loaded.History) != "changed history" || string(loaded.Transcript) != "changed transcript" || loaded.Preview != "changed" || loaded.Version != session.Version {
		t.Fatalf("saved session = %+v, %v", loaded, err)
	}
	if err := store.ReleaseLease(ctx, first.ID, lease); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := store.Delete(ctx, first.ID, directory); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.Load(ctx, first.ID, directory); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("deleted session = %v; want session.ErrNotFound", err)
	}
}

func TestSessionStoreAdapterFencesWritesAndLeases(t *testing.T) {
	store, _, directory := openSessionStoreTest(t)
	ctx := context.Background()
	value, err := store.Create(ctx, directory, session.Checkpoint{History: []byte("history"), Transcript: []byte("transcript"), Preview: "preview"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	checkpoint := session.Checkpoint{History: []byte("new"), Transcript: []byte("new"), Preview: "new"}
	if err := store.Save(ctx, value.ID, "", checkpoint); !errors.Is(err, session.ErrOwnershipLost) {
		t.Fatalf("unleased save = %v; want session.ErrOwnershipLost", err)
	}
	if err := store.RenewLease(ctx, value.ID, "stale-capability", time.Hour); !errors.Is(err, session.ErrOwnershipLost) {
		t.Fatalf("unleased renewal = %v; want session.ErrOwnershipLost", err)
	}
	_, lease, err := store.AcquireLease(ctx, value.ID, directory, time.Hour)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, _, err := store.AcquireLease(ctx, value.ID, directory, time.Hour); !errors.Is(err, session.ErrLeased) {
		t.Fatalf("competing acquire = %v; want session.ErrLeased", err)
	}
	if err := store.Save(ctx, value.ID, "stale-capability", checkpoint); !errors.Is(err, session.ErrOwnershipLost) {
		t.Fatalf("stale save = %v; want session.ErrOwnershipLost", err)
	}
	if err := store.RenewLease(ctx, value.ID, "stale-capability", time.Hour); !errors.Is(err, session.ErrOwnershipLost) {
		t.Fatalf("stale renewal = %v; want session.ErrOwnershipLost", err)
	}
	if err := store.ReleaseLease(ctx, value.ID, "stale-capability"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("stale release = %v; want session.ErrNotFound", err)
	}
	beforeEmpty, err := store.Load(ctx, value.ID, directory)
	if err != nil {
		t.Fatalf("load before empty release: %v", err)
	}
	if err := store.ReleaseLease(ctx, value.ID, ""); !errors.Is(err, session.ErrOwnershipLost) {
		t.Fatalf("empty-capability release = %v; want session.ErrOwnershipLost", err)
	}
	afterEmpty, err := store.Load(ctx, value.ID, directory)
	if err != nil || !afterEmpty.UpdatedAt.Equal(beforeEmpty.UpdatedAt) || afterEmpty.Lease != beforeEmpty.Lease || afterEmpty.LeaseExpiresAt == nil || !afterEmpty.LeaseExpiresAt.Equal(*beforeEmpty.LeaseExpiresAt) {
		t.Fatalf("empty-capability release touched the row: %+v, %v", afterEmpty, err)
	}
	if err := store.Delete(ctx, value.ID, directory); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("delete of a live session = %v; want session.ErrNotFound", err)
	}
	loaded, err := store.Load(ctx, value.ID, directory)
	if err != nil || loaded.Lease != lease || loaded.LeaseExpiresAt == nil || !loaded.LeaseExpiresAt.After(time.Now()) {
		t.Fatalf("fenced operations changed the lease: %+v, %v", loaded, err)
	}
	if err := store.Save(ctx, value.ID, lease, checkpoint); err != nil {
		t.Fatalf("owner save: %v", err)
	}
	if err := store.RenewLease(ctx, value.ID, lease, 2*time.Hour); err != nil {
		t.Fatalf("owner renewal: %v", err)
	}
	if err := store.ReleaseLease(ctx, value.ID, lease); err != nil {
		t.Fatalf("owner release: %v", err)
	}
	if _, leaseAgain, err := store.AcquireLease(ctx, value.ID, directory, time.Hour); err != nil || leaseAgain == lease {
		t.Fatalf("reacquire after release = %q, %v; want a fresh capability", leaseAgain, err)
	}
}

func TestSessionStoreAdapterReportsMissingSessions(t *testing.T) {
	store, _, directory := openSessionStoreTest(t)
	ctx := context.Background()
	if _, err := store.Load(ctx, "missing", directory); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("load = %v; want session.ErrNotFound", err)
	}
	if err := store.Delete(ctx, "missing", directory); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("delete = %v; want session.ErrNotFound", err)
	}
	if _, _, err := store.AcquireLease(ctx, "missing", directory, time.Hour); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("acquire = %v; want session.ErrNotFound", err)
	}
	if err := store.Save(ctx, "missing", "capability", session.Checkpoint{History: []byte("h"), Transcript: []byte("t"), Preview: "p"}); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("save = %v; want session.ErrNotFound", err)
	}
	if err := store.RenewLease(ctx, "missing", "capability", time.Hour); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("renew = %v; want session.ErrNotFound", err)
	}
	if err := store.ReleaseLease(ctx, "missing", "capability"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("release = %v; want session.ErrNotFound", err)
	}
}

func TestSessionStoreAdapterCopiesMutableData(t *testing.T) {
	store, _, directory := openSessionStoreTest(t)
	ctx := context.Background()
	history := []byte("original history")
	transcript := []byte("original transcript")
	value, err := store.Create(ctx, directory, session.Checkpoint{History: history, Transcript: transcript, Preview: "preview"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	history[0], transcript[0] = 'X', 'X'
	loaded, err := store.Load(ctx, value.ID, directory)
	if err != nil || string(loaded.History) != "original history" || string(loaded.Transcript) != "original transcript" {
		t.Fatalf("input mutation changed stored bytes: %+v, %v", loaded, err)
	}
	loaded.History[0] = 'Y'
	loaded.Transcript[0] = 'Y'
	if loaded.LeaseExpiresAt != nil {
		t.Fatalf("fresh session carries a lease expiry: %+v", loaded)
	}
	reloaded, err := store.Load(ctx, value.ID, directory)
	if err != nil || string(reloaded.History) != "original history" || string(reloaded.Transcript) != "original transcript" {
		t.Fatalf("output mutation changed stored bytes: %+v, %v", reloaded, err)
	}
	leased, lease, err := store.AcquireLease(ctx, value.ID, directory, time.Hour)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	leased.History[0] = 'Z'
	*leased.LeaseExpiresAt = time.Now().Add(48 * time.Hour)
	reloaded, err = store.Load(ctx, value.ID, directory)
	if err != nil || string(reloaded.History) != "original history" || reloaded.Lease != lease || reloaded.LeaseExpiresAt.Equal(*leased.LeaseExpiresAt) {
		t.Fatalf("leased output mutation changed stored data: %+v, %v", reloaded, err)
	}
	values, err := store.List(ctx, directory)
	if err != nil || len(values) != 1 {
		t.Fatalf("list = %+v, %v", values, err)
	}
	values[0].Transcript[0] = 'W'
	reloaded, err = store.Load(ctx, value.ID, directory)
	if err != nil || string(reloaded.Transcript) != "original transcript" {
		t.Fatalf("list output mutation changed stored bytes: %+v, %v", reloaded, err)
	}
}

func TestSessionStoreAdapterCancellationReachesTransactionCommit(t *testing.T) {
	database := openSessionTestDB(t, filepath.Join(t.TempDir(), "sessions.db"))
	store := NewSessionStore(database)
	directory := t.TempDir()
	value, err := store.Create(context.Background(), directory, session.Checkpoint{History: []byte("history"), Transcript: []byte("transcript"), Preview: "preview"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := database.Callback().Update().After("gorm:update").Register("test:cancel_lease_commit", func(tx *gorm.DB) {
		cancel()
	}); err != nil {
		t.Fatalf("register cancellation: %v", err)
	}
	_, _, err = store.AcquireLease(ctx, value.ID, directory, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquisition = %v; want context.Canceled", err)
	}
	if err := database.Callback().Update().Remove("test:cancel_lease_commit"); err != nil {
		t.Fatalf("remove cancellation: %v", err)
	}
	loaded, err := store.Load(context.Background(), value.ID, directory)
	if err != nil || loaded.Lease != "" || loaded.LeaseExpiresAt != nil {
		t.Fatalf("canceled acquisition committed a lease: %+v, %v", loaded, err)
	}
	if err := database.Exec("BEGIN IMMEDIATE").Error; err != nil {
		t.Fatalf("canceled acquisition retained a transaction: %v", err)
	}
	if err := database.Exec("ROLLBACK").Error; err != nil {
		t.Fatalf("release verification lock: %v", err)
	}
	if _, lease, err := store.AcquireLease(context.Background(), value.ID, directory, time.Hour); err != nil || lease == "" {
		t.Fatalf("recovery acquisition = %q, %v", lease, err)
	}
}

func TestSessionStoreAdapterMaintenance(t *testing.T) {
	store, database, directory := openSessionStoreTest(t)
	ctx := context.Background()
	aged, err := store.Create(ctx, directory, session.Checkpoint{History: []byte("history"), Transcript: []byte("transcript"), Preview: "aged"})
	if err != nil {
		t.Fatalf("create aged: %v", err)
	}
	live, err := store.Create(ctx, directory, session.Checkpoint{History: []byte("history"), Transcript: []byte("transcript"), Preview: "live"})
	if err != nil {
		t.Fatalf("create live: %v", err)
	}
	_, lease, err := store.AcquireLease(ctx, live.ID, directory, time.Hour)
	if err != nil || lease == "" {
		t.Fatalf("lease live session: %v", err)
	}
	agedAt := time.Now().Add(-48 * time.Hour)
	for _, id := range []string{aged.ID, live.ID} {
		if err := database.Model(&ConversationSession{}).Where("id = ?", id).UpdateColumn("updated_at", agedAt).Error; err != nil {
			t.Fatalf("age session %s: %v", id, err)
		}
	}
	if moved, err := store.Migrate(ctx, directory, t.TempDir()); !errors.Is(err, session.ErrLeased) || moved != 0 {
		t.Fatalf("migrate with a live lease = %d, %v; want 0 and session.ErrLeased", moved, err)
	}
	if pruned, err := store.Prune(ctx, 24*time.Hour, directory); err != nil || pruned != 1 {
		t.Fatalf("prune = %d, %v; want 1 and no error", pruned, err)
	}
	if _, err := store.Load(ctx, aged.ID, directory); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("pruned session = %v; want session.ErrNotFound", err)
	}
	if _, err := store.Load(ctx, live.ID, directory); err != nil {
		t.Fatalf("prune removed a live-leased session: %v", err)
	}
	if err := store.ReleaseLease(ctx, live.ID, lease); err != nil {
		t.Fatalf("release live lease: %v", err)
	}
	destination := t.TempDir()
	if moved, err := store.Migrate(ctx, directory, destination); err != nil || moved != 1 {
		t.Fatalf("migrate = %d, %v; want 1 and no error", moved, err)
	}
	if _, err := store.Load(ctx, live.ID, destination); err != nil {
		t.Fatalf("migrated session unavailable at destination: %v", err)
	}
}

func TestMapSessionErrorPreservesCauses(t *testing.T) {
	for _, pair := range []struct {
		storage error
		domain  error
	}{
		{ErrSessionNotFound, session.ErrNotFound},
		{ErrSessionLeased, session.ErrLeased},
		{ErrSessionOwnershipLost, session.ErrOwnershipLost},
	} {
		if got := mapSessionError(pair.storage); got != pair.domain {
			t.Errorf("map bare %v = %v; want bare %v", pair.storage, got, pair.domain)
		}
		wrapped := fmt.Errorf("write failed: %w", pair.storage)
		mapped := mapSessionError(wrapped)
		if !errors.Is(mapped, pair.domain) || !errors.Is(mapped, pair.storage) {
			t.Errorf("map wrapped %v = %v; want both %v and %v", pair.storage, mapped, pair.domain, pair.storage)
		}
	}
	other := errors.New("unrelated storage failure")
	if got := mapSessionError(other); !reflect.DeepEqual(got, other) {
		t.Errorf("map unrelated error = %v; want it unchanged", got)
	}
	if mapSessionError(nil) != nil {
		t.Error("map nil error should stay nil")
	}
}
