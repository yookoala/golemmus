package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// fakeSessionStore is an in-memory session.Store used to inject storage
// failures into agent session flows without a database.
type fakeSessionStore struct {
	mu       sync.Mutex
	values   map[string]session.Session
	leases   map[string]session.Lease
	expiry   map[string]time.Time
	issued   int
	fail     map[string]error
	calls    []string
	released []session.Lease
}

func newFakeSessionStore() *fakeSessionStore {
	return &fakeSessionStore{
		values: make(map[string]session.Session),
		leases: make(map[string]session.Lease),
		expiry: make(map[string]time.Time),
		fail:   make(map[string]error),
	}
}

func (f *fakeSessionStore) record(op string) {
	f.calls = append(f.calls, op)
}

func (f *fakeSessionStore) failure(op string) error {
	if err := f.fail[op]; err != nil {
		return err
	}
	return nil
}

func (f *fakeSessionStore) inject(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[op] = err
}

func (f *fakeSessionStore) put(value session.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[value.ID] = value.Clone()
}

func (f *fakeSessionStore) steal(id string, lease session.Lease) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases[id] = lease
	f.expiry[id] = time.Now().Add(time.Hour)
}

func (f *fakeSessionStore) issuedLeases() []session.Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]session.Lease(nil), f.released...)
}

func (f *fakeSessionStore) Create(_ context.Context, directory string, checkpoint session.Checkpoint) (session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Create")
	if err := f.failure("Create"); err != nil {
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

func (f *fakeSessionStore) List(_ context.Context, directory string) ([]session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("List")
	if err := f.failure("List"); err != nil {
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

func (f *fakeSessionStore) Load(_ context.Context, id, directory string) (session.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Load")
	if err := f.failure("Load"); err != nil {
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

func (f *fakeSessionStore) Save(_ context.Context, id string, lease session.Lease, checkpoint session.Checkpoint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Save")
	if err := f.failure("Save"); err != nil {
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

func (f *fakeSessionStore) Delete(_ context.Context, id, directory string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Delete")
	if err := f.failure("Delete"); err != nil {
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

func (f *fakeSessionStore) AcquireLease(_ context.Context, id, directory string, ttl time.Duration) (session.Session, session.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("AcquireLease")
	if err := f.failure("AcquireLease"); err != nil {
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

func (f *fakeSessionStore) RenewLease(_ context.Context, id string, lease session.Lease, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("RenewLease")
	if err := f.failure("RenewLease"); err != nil {
		return err
	}
	if f.leases[id] != lease || lease == "" {
		return session.ErrOwnershipLost
	}
	f.expiry[id] = time.Now().Add(ttl)
	return nil
}

func (f *fakeSessionStore) ReleaseLease(_ context.Context, id string, lease session.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ReleaseLease")
	if err := f.failure("ReleaseLease"); err != nil {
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
	f.released = append(f.released, lease)
	return nil
}

func fakeRestoreFixture(t *testing.T, options ...AgentOption) (*fakeSessionStore, *Agent, string, []byte) {
	t.Helper()
	directory, err := session.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve startup directory: %v", err)
	}
	history, err := EncodeHistory([]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "fake system prompt"), llms.TextParts(llms.ChatMessageTypeHuman, "fake saved prompt")}, 1)
	if err != nil {
		t.Fatalf("encode fake history: %v", err)
	}
	transcriptData, err := json.Marshal(transcript.New().Snapshot())
	if err != nil {
		t.Fatalf("encode fake transcript: %v", err)
	}
	store := newFakeSessionStore()
	store.put(session.Session{ID: "fake-target", Directory: directory, CreatedAt: time.Now(), UpdatedAt: time.Now(), Version: session.Version, History: history, Transcript: transcriptData, Preview: "fake target"})
	options = append([]AgentOption{WithSessionStore(store), WithSessionDirectory(directory)}, options...)
	client := newCommandTestAgent(options...)
	client.InitializeHistory()
	t.Cleanup(func() { _ = client.Exit() })
	return store, client, directory, history
}

func TestSessionRestoreReportsStoreFailuresWithoutDatabase(t *testing.T) {
	for _, test := range []struct {
		name    string
		op      string
		inject  error
		wanted  error
		message string
	}{
		{name: "not_found", op: "AcquireLease", inject: session.ErrNotFound, wanted: session.ErrNotFound},
		{name: "leased", op: "AcquireLease", inject: session.ErrLeased, wanted: session.ErrLeased},
		{name: "arbitrary", op: "AcquireLease", inject: errors.New("injected acquisition failure")},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, client, _, _ := fakeRestoreFixture(t)
			store.inject(test.op, test.inject)
			handoff, err := client.PrepareSessionRestore("fake-target")
			if handoff != nil {
				handoff.Reject(errors.New("test cleanup"))
				t.Fatal("prepare succeeded despite injected failure")
			}
			if test.wanted != nil {
				if !errors.Is(err, test.wanted) {
					t.Fatalf("prepare error = %v, want %v", err, test.wanted)
				}
			} else if err == nil || err.Error() != test.inject.Error() {
				t.Fatalf("prepare error = %v, want %v", err, test.inject)
			}
		})
	}
}

func TestSessionRestoreCommitFencingUsesStorePortWithoutDatabase(t *testing.T) {
	for _, boundary := range []string{"load", "ownership", "renew"} {
		t.Run(boundary, func(t *testing.T) {
			store, client, _, _ := fakeRestoreFixture(t)
			handoff, err := client.PrepareSessionRestore("fake-target")
			if err != nil {
				t.Fatalf("prepare fake target: %v", err)
			}
			original, err := client.EncodeHistory()
			if err != nil {
				t.Fatalf("encode original history: %v", err)
			}
			switch boundary {
			case "load":
				store.inject("Load", session.ErrNotFound)
			case "ownership":
				store.steal("fake-target", "foreign-owner")
			case "renew":
				store.inject("RenewLease", errors.New("injected renewal failure"))
			}
			commitErr := handoff.Commit(func() error { return nil })
			if commitErr == nil {
				t.Fatal("injected commit failure was accepted")
			}
			if boundary == "ownership" && !errors.Is(commitErr, session.ErrOwnershipLost) {
				t.Fatalf("commit error = %v, want ownership lost", commitErr)
			}
			if err := handoff.Wait(); err == nil {
				t.Fatal("failed handoff was acknowledged successfully")
			}
			current, err := client.EncodeHistory()
			if err != nil || string(current) != string(original) {
				t.Fatalf("failed commit changed agent history: %s, %v", current, err)
			}
		})
	}
}

func TestSessionRestoreReleasesLeasesOnStorePortFailuresWithoutDatabase(t *testing.T) {
	t.Run("prepare_failure_releases_issued_lease", func(t *testing.T) {
		store, client, directory, _ := fakeRestoreFixture(t)
		// The lease is issued first; the history then decodes into an
		// incompatible aggregate so preparation fails after acquisition.
		store.mu.Lock()
		value := store.values["fake-target"]
		value.History = []byte(`{"invalid":true}`)
		store.values["fake-target"] = value
		store.mu.Unlock()
		if _, err := client.PrepareSessionRestore("fake-target"); err == nil {
			t.Fatal("prepare succeeded with corrupt fake history")
		}
		released := store.issuedLeases()
		if len(released) != 1 || released[0] != session.Lease("fake-lease-1") {
			t.Fatalf("issued leases = %v, want the single acquired lease released", released)
		}
		if _, _, err := store.AcquireLease(context.Background(), "fake-target", directory, time.Minute); err != nil {
			t.Fatalf("failed prepare retained the lease: %v", err)
		}
	})
	t.Run("rejection_joins_release_failure", func(t *testing.T) {
		store, client, _, _ := fakeRestoreFixture(t)
		handoff, err := client.PrepareSessionRestore("fake-target")
		if err != nil {
			t.Fatalf("prepare fake target: %v", err)
		}
		store.inject("ReleaseLease", errors.New("injected release failure"))
		handoff.Reject(errors.New("handoff canceled"))
		err = handoff.Wait()
		if err == nil || !containsAll(err.Error(), "handoff canceled", "injected release failure") {
			t.Fatalf("wait error = %v, want rejection joined with release failure", err)
		}
	})
	t.Run("context_cancellation_rejects_handoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		store, client, _, _ := fakeRestoreFixture(t, WithContext(ctx))
		handoff, err := client.PrepareSessionRestore("fake-target")
		if err != nil {
			t.Fatalf("prepare fake target: %v", err)
		}
		cancel()
		if err := handoff.Wait(); !errors.Is(err, context.Canceled) {
			t.Fatalf("wait error = %v, want context cancellation", err)
		}
		if released := store.issuedLeases(); len(released) != 1 {
			t.Fatalf("released leases = %v, want the acquired lease released", released)
		}
	})
}

func containsAll(text string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(text, part) {
			return false
		}
	}
	return true
}

func TestSessionCommandsReportStoreFailuresWithoutDatabase(t *testing.T) {
	for _, test := range []struct {
		name   string
		op     string
		inject error
		code   string
	}{
		{name: "list_failure", op: "List", inject: errors.New("injected list failure"), code: "sessions_error"},
		{name: "load_failure", op: "Load", inject: session.ErrNotFound, code: "session_unavailable"},
		{name: "delete_failure", op: "Delete", inject: errors.New("injected delete failure"), code: "delete_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, client, _, _ := fakeRestoreFixture(t)
			events, unsubscribe := client.Subscribe()
			defer unsubscribe()
			if test.op == "List" {
				store.inject("List", test.inject)
				client.commands.handleUserCommand(&Request{ID: "fake-list", Command: &UserCommand{Name: CommandSessions}})
				failed := receiveEvent(t, events, func(event *Event) bool {
					return event.Kind == EventKindCommand && event.Command != nil
				}).Command
				if failed.Status != CommandStatusFailed || failed.Code != test.code {
					t.Fatalf("list failure = %+v, want %s", failed, test.code)
				}
				return
			}
			client.commands.handleUserCommand(&Request{ID: "fake-list", Command: &UserCommand{Name: CommandSessions}})
			selection := receiveEvent(t, events, func(event *Event) bool {
				return event.Kind == EventKindSelection && event.Selection != nil
			}).Selection
			store.inject(test.op, test.inject)
			if test.op == "Delete" {
				client.commands.handleUserCommand(&Request{ID: selection.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: selection.Continuation, Result: &CommandUIResult{OptionID: "fake-target", Action: "request_delete"}}})
				confirmation := receiveEvent(t, events, func(event *Event) bool {
					return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "confirm_delete"
				}).Selection
				client.commands.handleUserCommand(&Request{ID: confirmation.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: confirmation.Continuation, Result: &CommandUIResult{OptionID: "fake-target", Action: "confirm_delete"}}})
			} else {
				client.commands.handleUserCommand(&Request{ID: selection.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: selection.Continuation, Result: &CommandUIResult{OptionID: "fake-target", Action: "resume"}}})
			}
			result := receiveEvent(t, events, func(event *Event) bool {
				return event.Kind == EventKindCommand && event.Command != nil
			}).Command
			if result.Code != test.code || (result.Status != CommandStatusRejected && result.Status != CommandStatusFailed) {
				t.Fatalf("injected %s surfaced as %+v, want code %s", test.op, result, test.code)
			}
		})
	}
}
