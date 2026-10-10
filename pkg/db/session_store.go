package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
)

// SessionStore adapts the conversation-session table to the session.Store
// and session.Maintenance ports. It delegates to the existing storage
// algorithms, maps storage failures to domain errors, and converts between
// the GORM row and the ORM-free domain values with defensive copies.
type SessionStore struct {
	database *DB
}

var (
	_ session.Store       = (*SessionStore)(nil)
	_ session.Maintenance = (*SessionStore)(nil)
)

// NewSessionStore returns the conversation-session adapter for an
// initialized database.
func NewSessionStore(database *DB) *SessionStore {
	return &SessionStore{database: database}
}

// Create stores a new session aggregate in the canonical directory and
// returns it with its identity and timestamps.
func (store *SessionStore) Create(ctx context.Context, directory string, checkpoint session.Checkpoint) (session.Session, error) {
	record, err := store.database.createConversationSession(ctx, directory, snapshotFromCheckpoint(checkpoint))
	if err != nil {
		return session.Session{}, mapSessionError(err)
	}
	return sessionFromRecord(record), nil
}

// List returns every session in the canonical directory, newest first, with
// descending ID as the tie-breaker for equal update times.
func (store *SessionStore) List(ctx context.Context, directory string) ([]session.Session, error) {
	records, err := store.database.listConversationSessions(ctx, directory)
	if err != nil {
		return nil, mapSessionError(err)
	}
	values := make([]session.Session, len(records))
	for index, record := range records {
		values[index] = sessionFromRecord(record)
	}
	return values, nil
}

// Load returns one session from the canonical directory, reporting
// session.ErrNotFound when it does not exist.
func (store *SessionStore) Load(ctx context.Context, id, directory string) (session.Session, error) {
	record, err := store.database.getConversationSession(ctx, id, directory)
	if err != nil {
		return session.Session{}, mapSessionError(err)
	}
	return sessionFromRecord(record), nil
}

// Save writes the paired history and transcript checkpoint for a session,
// fenced by a live lease. A stale or empty lease reports
// session.ErrOwnershipLost and a missing session reports session.ErrNotFound.
func (store *SessionStore) Save(ctx context.Context, id string, lease session.Lease, checkpoint session.Checkpoint) error {
	return mapSessionError(store.database.saveConversationSession(ctx, id, string(lease), snapshotFromCheckpoint(checkpoint)))
}

// Delete removes one session from the canonical directory, refusing to
// delete a session with a live lease.
func (store *SessionStore) Delete(ctx context.Context, id, directory string) error {
	return mapSessionError(store.database.deleteConversationSession(ctx, id, directory))
}

// AcquireLease atomically takes a lease on an unleased session and returns
// the leased aggregate together with the internal lease capability. A live
// lease on the session reports session.ErrLeased.
func (store *SessionStore) AcquireLease(ctx context.Context, id, directory string, ttl time.Duration) (session.Session, session.Lease, error) {
	leaseToken := uuid.NewString()
	record, err := store.database.leaseConversationSession(ctx, id, directory, leaseToken, ttl)
	if err != nil {
		return session.Session{}, "", mapSessionError(err)
	}
	return sessionFromRecord(record), session.Lease(leaseToken), nil
}

// RenewLease extends a lease while its capability is still valid, reporting
// session.ErrOwnershipLost when ownership was lost or the session vanished.
func (store *SessionStore) RenewLease(ctx context.Context, id string, lease session.Lease, ttl time.Duration) error {
	return mapSessionError(store.database.renewConversationSessionLease(ctx, id, string(lease), ttl))
}

// ReleaseLease clears a lease while its capability is still valid. Releasing
// with an empty capability reports session.ErrOwnershipLost; releasing a
// lease that no longer exists reports session.ErrNotFound.
func (store *SessionStore) ReleaseLease(ctx context.Context, id string, lease session.Lease) error {
	return mapSessionError(store.database.releaseConversationSessionLease(ctx, id, string(lease)))
}

// Prune deletes unleased sessions whose last update is older than the
// retention window, restricted to the canonical directory when one is given.
func (store *SessionStore) Prune(ctx context.Context, olderThan time.Duration, directory string) (int64, error) {
	return mapSessionCountError(store.database.pruneConversationSessions(ctx, olderThan, directory))
}

// Migrate moves all sessions between canonical directories, refusing with
// session.ErrLeased when the source directory holds a live lease.
func (store *SessionStore) Migrate(ctx context.Context, fromDirectory, toDirectory string) (int64, error) {
	return mapSessionCountError(store.database.migrateConversationSessions(ctx, fromDirectory, toDirectory))
}

// sessionFromRecord converts a storage row into a domain value with
// defensive copies of the mutable history, transcript, and lease expiry.
func sessionFromRecord(record ConversationSession) session.Session {
	value := session.Session{
		ID:         record.ID,
		Directory:  record.Directory,
		CreatedAt:  record.CreatedAt,
		UpdatedAt:  record.UpdatedAt,
		Version:    record.Version,
		History:    append([]byte(nil), record.History...),
		Transcript: append([]byte(nil), record.Transcript...),
		Preview:    record.Preview,
		Lease:      session.Lease(record.LeaseToken),
	}
	if record.LeaseExpiresAt != nil {
		expiresAt := *record.LeaseExpiresAt
		value.LeaseExpiresAt = &expiresAt
	}
	return value
}

// snapshotFromCheckpoint borrows the checkpoint byte slices; every storage
// method copies them before writing, so callers keep ownership of their buffers.
func snapshotFromCheckpoint(checkpoint session.Checkpoint) sessionSnapshot {
	return sessionSnapshot{History: checkpoint.History, Transcript: checkpoint.Transcript, Preview: checkpoint.Preview}
}

// mapSessionError maps the storage sentinels to their domain counterparts.
// A bare storage sentinel maps to the bare domain error so diagnostics keep
// the same message text; a wrapped storage sentinel maps to a domain error
// that still unwraps to both, preserving the diagnostic cause. Other errors
// pass through unchanged.
func mapSessionError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrSessionNotFound):
		return domainSessionError(session.ErrNotFound, err)
	case errors.Is(err, ErrSessionLeased):
		return domainSessionError(session.ErrLeased, err)
	case errors.Is(err, ErrSessionOwnershipLost):
		return domainSessionError(session.ErrOwnershipLost, err)
	default:
		return err
	}
}

func domainSessionError(domain, cause error) error {
	switch cause {
	case ErrSessionNotFound, ErrSessionLeased, ErrSessionOwnershipLost:
		return domain
	}
	return fmt.Errorf("%w: %w", domain, cause)
}

// mapSessionCountError maps the error half of a storage result that also
// counts affected rows.
func mapSessionCountError(count int64, err error) (int64, error) {
	return count, mapSessionError(err)
}
