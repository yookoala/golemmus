package tui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// fakeStore is an in-memory session.Store used to inject storage failures
// into coordinator flows without a database.
type fakeStore struct {
	mu     sync.Mutex
	values map[string]session.Session
	leases map[string]session.Lease
	expiry map[string]time.Time
	issued int
	fail   map[string]error
	calls  map[string]int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		values: make(map[string]session.Session),
		leases: make(map[string]session.Lease),
		expiry: make(map[string]time.Time),
		fail:   make(map[string]error),
		calls:  make(map[string]int),
	}
}

func (f *fakeStore) inject(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[op] = err
}

func (f *fakeStore) clear(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.fail, op)
}

func (f *fakeStore) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

func (f *fakeStore) steal(id string, lease session.Lease) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases[id] = lease
	f.expiry[id] = time.Now().Add(time.Hour)
}

func (f *fakeStore) Create(_ context.Context, directory string, checkpoint session.Checkpoint) (session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Create"]++
	if err := f.fail["Create"]; err != nil {
		return session.Session{}, err
	}
	if len(checkpoint.History) == 0 || len(checkpoint.Transcript) == 0 {
		return session.Session{}, errors.New("session history and transcript are required")
	}
	value := session.Session{
		ID: fmt.Sprintf("fake-session-%d", len(f.values)+1), Directory: directory,
		CreatedAt: time.Now(), UpdatedAt: time.Now(), Version: session.Version,
		History: append([]byte(nil), checkpoint.History...), Transcript: append([]byte(nil), checkpoint.Transcript...), Preview: checkpoint.Preview,
	}
	f.values[value.ID] = value.Clone()
	return value, nil
}

func (f *fakeStore) List(_ context.Context, directory string) ([]session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["List"]++
	if err := f.fail["List"]; err != nil {
		return nil, err
	}
	var values []session.Session
	for _, value := range f.values {
		if value.Directory == directory {
			values = append(values, value.Clone())
		}
	}
	sort.Slice(values, func(i, j int) bool {
		if !values[i].UpdatedAt.Equal(values[j].UpdatedAt) {
			return values[i].UpdatedAt.After(values[j].UpdatedAt)
		}
		return values[i].ID > values[j].ID
	})
	return values, nil
}

func (f *fakeStore) Load(_ context.Context, id, directory string) (session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Load"]++
	if err := f.fail["Load"]; err != nil {
		return session.Session{}, err
	}
	value, ok := f.values[id]
	if !ok || value.Directory != directory {
		return session.Session{}, session.ErrNotFound
	}
	if lease := f.leases[id]; lease != "" {
		expiresAt := f.expiry[id]
		value.Lease, value.LeaseExpiresAt = lease, &expiresAt
	}
	return value.Clone(), nil
}

func (f *fakeStore) Save(_ context.Context, id string, lease session.Lease, checkpoint session.Checkpoint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Save"]++
	if err := f.fail["Save"]; err != nil {
		return err
	}
	if len(checkpoint.History) == 0 || len(checkpoint.Transcript) == 0 {
		return errors.New("session history and transcript are required")
	}
	value, ok := f.values[id]
	if !ok {
		return session.ErrNotFound
	}
	if f.leases[id] != lease || lease == "" {
		return session.ErrOwnershipLost
	}
	value.History = append([]byte(nil), checkpoint.History...)
	value.Transcript = append([]byte(nil), checkpoint.Transcript...)
	value.Preview = checkpoint.Preview
	value.UpdatedAt = time.Now()
	f.values[id] = value
	return nil
}

func (f *fakeStore) Delete(_ context.Context, id, directory string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Delete"]++
	if err := f.fail["Delete"]; err != nil {
		return err
	}
	value, ok := f.values[id]
	if !ok || value.Directory != directory {
		return session.ErrNotFound
	}
	if expiresAt, live := f.expiry[id]; live && expiresAt.After(time.Now()) && f.leases[id] != "" {
		return session.ErrNotFound
	}
	delete(f.values, id)
	delete(f.leases, id)
	delete(f.expiry, id)
	return nil
}

func (f *fakeStore) AcquireLease(_ context.Context, id, directory string, ttl time.Duration) (session.Session, session.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["AcquireLease"]++
	if err := f.fail["AcquireLease"]; err != nil {
		return session.Session{}, "", err
	}
	value, ok := f.values[id]
	if !ok || value.Directory != directory {
		return session.Session{}, "", session.ErrNotFound
	}
	if expiresAt, live := f.expiry[id]; live && expiresAt.After(time.Now()) {
		return session.Session{}, "", session.ErrLeased
	}
	f.issued++
	lease := session.Lease(fmt.Sprintf("fake-lease-%d", f.issued))
	f.leases[id] = lease
	f.expiry[id] = time.Now().Add(ttl)
	expiresAt := f.expiry[id]
	value.Lease, value.LeaseExpiresAt = lease, &expiresAt
	return value.Clone(), lease, nil
}

func (f *fakeStore) RenewLease(_ context.Context, id string, lease session.Lease, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["RenewLease"]++
	if err := f.fail["RenewLease"]; err != nil {
		return err
	}
	if f.leases[id] != lease || lease == "" {
		return session.ErrOwnershipLost
	}
	f.expiry[id] = time.Now().Add(ttl)
	return nil
}

func (f *fakeStore) ReleaseLease(_ context.Context, id string, lease session.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["ReleaseLease"]++
	if err := f.fail["ReleaseLease"]; err != nil {
		return err
	}
	if lease == "" {
		return session.ErrOwnershipLost
	}
	if f.leases[id] != lease {
		return session.ErrNotFound
	}
	delete(f.leases, id)
	delete(f.expiry, id)
	return nil
}

func fakeCoordinatorFixture(t *testing.T) (*fakeStore, *SessionCoordinator, *component.ConversationModel) {
	t.Helper()
	directory, err := session.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve startup directory: %v", err)
	}
	history := agent.NewAgent()
	history.InitializeHistory()
	t.Cleanup(func() { _ = history.Exit() })
	conversation := component.NewConversationModel()
	store := newFakeStore()
	coordinator, err := NewSessionCoordinator(store, directory, history, conversation)
	if err != nil {
		t.Fatalf("create fake coordinator: %v", err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	return store, coordinator, conversation
}

func TestSessionCoordinatorReportsStoreFailuresWithoutDatabase(t *testing.T) {
	directory, err := session.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve startup directory: %v", err)
	}
	history := agent.NewAgent()
	history.InitializeHistory()
	t.Cleanup(func() { _ = history.Exit() })
	conversation := component.NewConversationModel()
	for _, test := range []struct {
		name   string
		op     string
		inject error
	}{
		{name: "create_failure", op: "Create", inject: errors.New("injected create failure")},
		{name: "acquire_failure", op: "AcquireLease", inject: errors.New("injected acquisition failure")},
		{name: "acquire_leased", op: "AcquireLease", inject: session.ErrLeased},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newFakeStore()
			store.inject(test.op, test.inject)
			coordinator, err := NewSessionCoordinator(store, directory, history, conversation)
			if coordinator != nil {
				_ = coordinator.Close()
				t.Fatal("coordinator created despite injected failure")
			}
			if err == nil {
				t.Fatal("NewSessionCoordinator accepted the injected failure")
			}
		})
	}
	t.Run("restore_leased", func(t *testing.T) {
		store := newFakeStore()
		value, err := store.Create(context.Background(), directory, session.Checkpoint{History: []byte(`{"version":1,"messages":[],"last_user_index":-1}`), Transcript: []byte(`{"version":1}`), Preview: "restore target"})
		if err != nil {
			t.Fatal(err)
		}
		store.steal(value.ID, "foreign-owner")
		coordinator, err := RestoreSessionCoordinator(store, directory, value, history)
		if coordinator != nil {
			_ = coordinator.Close()
			t.Fatal("restore succeeded despite a live lease")
		}
		if !errors.Is(err, session.ErrLeased) {
			t.Fatalf("restore error = %v, want leased", err)
		}
	})
	t.Run("adopt_ownership_lost", func(t *testing.T) {
		store := newFakeStore()
		value, err := store.Create(context.Background(), directory, session.Checkpoint{History: []byte(`{"version":1,"messages":[],"last_user_index":-1}`), Transcript: []byte(`{"version":1}`), Preview: "adopt target"})
		if err != nil {
			t.Fatal(err)
		}
		store.steal(value.ID, "foreign-owner")
		coordinator, err := AdoptRestoredSessionCoordinator(store, directory, value, "stale-lease", history)
		if coordinator != nil {
			_ = coordinator.Close()
			t.Fatal("adopt succeeded despite a foreign lease")
		}
		if !errors.Is(err, session.ErrOwnershipLost) {
			t.Fatalf("adopt error = %v, want ownership lost", err)
		}
		if _, err := AdoptRestoredSessionCoordinator(store, directory, value, "foreign-owner", history); err != nil {
			t.Fatalf("adopt with the current lease failed: %v", err)
		}
	})
}

func TestSessionCoordinatorPersistenceFencingWithoutDatabase(t *testing.T) {
	t.Run("write_failure_is_nonfatal_and_recovers", func(t *testing.T) {
		store, coordinator, conversation := fakeCoordinatorFixture(t)
		store.inject("Save", errors.New("injected autosave failure"))
		if err := conversation.AppendUserMessageForTurn("user", "turn", "prompt"); err != nil {
			t.Fatal(err)
		}
		if err := coordinator.Save(conversation); err == nil {
			t.Fatal("injected autosave failure was accepted")
		}
		if coordinator.Error() == nil {
			t.Fatal("autosave failure was not visible")
		}
		store.clear("Save")
		if err := coordinator.Save(conversation); err != nil {
			t.Fatalf("recovery save failed: %v", err)
		}
		if coordinator.Error() != nil {
			t.Fatalf("recovery did not clear the persistence error: %v", coordinator.Error())
		}
	})
	t.Run("ownership_lost_stops_writes", func(t *testing.T) {
		store, coordinator, conversation := fakeCoordinatorFixture(t)
		store.steal(coordinator.ID(), "foreign-owner")
		if err := coordinator.Save(conversation); !errors.Is(err, session.ErrOwnershipLost) {
			t.Fatalf("save after stolen lease = %v, want ownership lost", err)
		}
		if !coordinator.OwnershipLost() {
			t.Fatal("ownership loss was not recorded")
		}
		saves := store.count("Save")
		renews := store.count("RenewLease")
		if err := coordinator.Save(conversation); !errors.Is(err, session.ErrOwnershipLost) {
			t.Fatal("stale coordinator kept saving")
		}
		if err := coordinator.Heartbeat(); !errors.Is(err, session.ErrOwnershipLost) {
			t.Fatal("stale heartbeat kept renewing")
		}
		if store.count("Save") != saves || store.count("RenewLease") != renews {
			t.Fatalf("stale coordinator kept writing: saves %d->%d, renewals %d->%d", saves, store.count("Save"), renews, store.count("RenewLease"))
		}
		if err := coordinator.Close(); err != nil {
			t.Fatalf("closing a lease-lost coordinator failed: %v", err)
		}
	})
	t.Run("renewal_failure_surfaces", func(t *testing.T) {
		store, coordinator, _ := fakeCoordinatorFixture(t)
		store.inject("RenewLease", errors.New("injected renewal failure"))
		if err := coordinator.Heartbeat(); err == nil {
			t.Fatal("injected renewal failure was accepted")
		}
		if coordinator.Error() == nil || coordinator.OwnershipLost() {
			t.Fatal("renewal failure was not visible or wrongly lost ownership")
		}
		store.clear("RenewLease")
		if err := coordinator.Heartbeat(); err != nil {
			t.Fatalf("recovered heartbeat failed: %v", err)
		}
	})
	t.Run("release_failure_surfaces_on_close", func(t *testing.T) {
		store, coordinator, _ := fakeCoordinatorFixture(t)
		store.inject("ReleaseLease", errors.New("injected release failure"))
		if err := coordinator.Close(); err == nil {
			t.Fatal("injected release failure was accepted")
		}
	})
}
