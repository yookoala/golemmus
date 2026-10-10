// Package session defines the domain contract for persisted conversation
// sessions and their lease transactions, independent of any storage
// implementation.
package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Version is the snapshot format version stored with every session. Saved
// sessions keep this value across saves and migrations.
const Version = 1

// Lease is an internal capability proving that its holder currently owns a
// session lease. It is not wire data: runtime and UI public events must not
// carry it outside the storage boundary.
type Lease string

// Session is one persisted conversation aggregate: its identity, canonical
// directory, timestamps, snapshot version, paired history and transcript
// bytes, preview, and current lease state. A zero Lease means the session is
// not leased.
type Session struct {
	ID             string
	Directory      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Version        int
	History        []byte
	Transcript     []byte
	Preview        string
	Lease          Lease
	LeaseExpiresAt *time.Time
}

// Clone returns a defensive copy of the session so callers never share the
// mutable history and transcript bytes or the lease expiry pointer with the
// store or with each other.
func (s Session) Clone() Session {
	s.History = append([]byte(nil), s.History...)
	s.Transcript = append([]byte(nil), s.Transcript...)
	if s.LeaseExpiresAt != nil {
		expiresAt := *s.LeaseExpiresAt
		s.LeaseExpiresAt = &expiresAt
	}
	return s
}

// Checkpoint is the paired snapshot persisted on every save. History and
// transcript always persist together in one write.
type Checkpoint struct {
	History    []byte
	Transcript []byte
	Preview    string
}

// Clone returns a defensive copy of the checkpoint so callers may reuse or
// mutate their buffers after a store call returns.
func (c Checkpoint) Clone() Checkpoint {
	c.History = append([]byte(nil), c.History...)
	c.Transcript = append([]byte(nil), c.Transcript...)
	return c
}

// Storage failures reported by every session.Store implementation.
var (
	ErrNotFound      = errors.New("conversation session not found")
	ErrLeased        = errors.New("conversation session is currently leased")
	ErrOwnershipLost = errors.New("conversation session lease ownership lost")
)

// Store persists conversation sessions for one canonical directory scope.
//
// Implementations scope every operation to the canonical form of the given
// directory, report List newest-first by updated time with descending ID as
// the tie-breaker, and copy mutable checkpoint bytes on both input and
// output. Create and Save reject an empty history or transcript. Save,
// RenewLease, and ReleaseLease remain fenced by a valid lease: writes with a
// stale or empty lease report ErrOwnershipLost, acquiring a lease on a
// session with a live lease reports ErrLeased, and operations on missing
// sessions report ErrNotFound. AcquireLease issues the lease capability
// internally and returns it with the leased session.
type Store interface {
	Create(ctx context.Context, directory string, checkpoint Checkpoint) (Session, error)
	List(ctx context.Context, directory string) ([]Session, error)
	Load(ctx context.Context, id, directory string) (Session, error)
	Save(ctx context.Context, id string, lease Lease, checkpoint Checkpoint) error
	Delete(ctx context.Context, id, directory string) error
	AcquireLease(ctx context.Context, id, directory string, ttl time.Duration) (Session, Lease, error)
	RenewLease(ctx context.Context, id string, lease Lease, ttl time.Duration) error
	ReleaseLease(ctx context.Context, id string, lease Lease) error
}

// Maintenance is the narrow session-storage capability used only by
// bootstrap and maintenance callers. Prune deletes unleased sessions older
// than the retention window, restricted to the canonical directory when one
// is given. Migrate moves all sessions between canonical directories and
// reports ErrLeased when the source directory holds a live lease.
type Maintenance interface {
	Prune(ctx context.Context, olderThan time.Duration, directory string) (int64, error)
	Migrate(ctx context.Context, fromDirectory, toDirectory string) (int64, error)
}

// CanonicalDirectory resolves a directory to the absolute, symlink-free
// identity used to scope sessions. Command scope must use the canonical
// startup directory, never a changed working directory.
func CanonicalDirectory(directory string) (string, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "", fmt.Errorf("resolve absolute directory: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve directory symlinks: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("stat directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", directory)
	}
	return canonical, nil
}
