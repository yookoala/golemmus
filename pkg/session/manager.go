// Package session owns conversation sessions: in-memory conversation history
// with snapshot and compaction helpers (session.go, compaction.go,
// history_snapshot.go), plus the persisted-session lifecycle — listing,
// validation, pending /sessions selection state, and restore handoffs
// (manager.go, restore.go).
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// Manager owns the persisted conversation session state for one canonical
// startup directory: the database handle, the execution-context binding, a
// logger, and the pending /sessions selection state. The Manager binds
// execution context to Directory() — restore, resume, and snapshot writes stay
// directory-matched — while listings are view scopes: List() covers the
// manager directory and ListAll() covers every directory.
type Manager struct {
	db                *db.DB
	directory         string
	logger            *slog.Logger
	selectionMu       sync.Mutex
	pendingSelections map[string]SelectionState
}

// New creates a Manager bound to a canonical startup directory. It fails when
// the database is nil or the directory is unset or cannot be resolved.
func New(database *db.DB, directory string, logger *slog.Logger) (*Manager, error) {
	if database == nil {
		return nil, errors.New("conversation database is required")
	}
	if directory == "" {
		return nil, errors.New("session directory is required")
	}
	canonical, err := db.CanonicalDirectory(directory)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		db:                database,
		directory:         canonical,
		logger:            logger,
		pendingSelections: make(map[string]SelectionState),
	}, nil
}

// Directory returns the canonical startup directory the manager is bound to.
func (m *Manager) Directory() string {
	return m.directory
}

// List returns the persisted conversation sessions scoped to the manager's
// startup directory. This is the default directory-scoped view.
func (m *Manager) List() ([]db.ConversationSession, error) {
	return m.db.ListConversationSessions(m.directory)
}

// ListAll returns the persisted conversation sessions across every directory
// as the all-directories view scope. Rows remain addressed by ID.
func (m *Manager) ListAll() ([]db.ConversationSession, error) {
	return m.db.ListConversationSessions("")
}

// Get returns one persisted conversation session addressed by ID.
func (m *Manager) Get(id string) (db.ConversationSession, error) {
	return m.db.GetConversationSession(id, "")
}

// Delete removes one persisted conversation session addressed by ID.
func (m *Manager) Delete(id string) error {
	return m.db.DeleteConversationSession(id, "")
}

// Validate reports whether a persisted conversation session is eligible for
// selection and restoration at time now.
func Validate(dbSession db.ConversationSession, now time.Time) error {
	if dbSession.Version != db.ConversationSessionVersion {
		return fmt.Errorf("incompatible session version")
	}
	if dbSession.LeaseToken != "" && dbSession.LeaseExpiresAt != nil && dbSession.LeaseExpiresAt.After(now) {
		return fmt.Errorf("active session")
	}
	if _, _, err := DecodeHistory(dbSession.History); err != nil {
		return fmt.Errorf("corrupt session history")
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(dbSession.Transcript, &snapshot); err != nil {
		return fmt.Errorf("corrupt session transcript")
	}
	if _, err := transcript.NormalizeInterrupted(snapshot); err != nil {
		return fmt.Errorf("corrupt session transcript")
	}
	return nil
}

// SelectionState is the pending /sessions selection state: the sessions
// offered, the action the next reply may take, and the single-use token that
// authorizes it. Directory carries the view scope the selection was emitted
// for: the manager directory in a directory-scoped view and "" in an
// all-directories view.
type SelectionState struct {
	Directory       string
	SessionIDs      map[string]struct{}
	PermittedAction string
	Token           string
}

// StoreSelection records a pending selection under a fresh correlation.
func (m *Manager) StoreSelection(correlation string, state SelectionState) {
	m.selectionMu.Lock()
	m.pendingSelections[correlation] = state
	m.selectionMu.Unlock()
}

// PeekSelection returns the pending selection recorded under correlation
// without consuming it.
func (m *Manager) PeekSelection(correlation string) (SelectionState, bool) {
	m.selectionMu.Lock()
	defer m.selectionMu.Unlock()
	state, ok := m.pendingSelections[correlation]
	return state, ok
}

// ReplaceSelections clears every pending selection and records one new
// selection, so an older selection can never authorize a newer flow.
func (m *Manager) ReplaceSelections(correlation string, state SelectionState) {
	m.selectionMu.Lock()
	clear(m.pendingSelections)
	m.pendingSelections[correlation] = state
	m.selectionMu.Unlock()
}

// TakeSelection consumes the pending selection for correlation only when
// token matches, so a selection token is single-use.
func (m *Manager) TakeSelection(correlation, token string) (SelectionState, bool) {
	m.selectionMu.Lock()
	defer m.selectionMu.Unlock()
	state, ok := m.pendingSelections[correlation]
	if !ok || state.Token != token {
		return SelectionState{}, false
	}
	delete(m.pendingSelections, correlation)
	return state, ok
}
