package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrSessionNotFound      = errors.New("conversation session not found")
	ErrSessionLeased        = errors.New("conversation session is currently leased")
	ErrSessionOwnershipLost = errors.New("conversation session lease ownership lost")
)

const ConversationSessionVersion = 1

type ImportConflictPolicy string

const (
	ImportConflictNewID     ImportConflictPolicy = "new-id"
	ImportConflictSkip      ImportConflictPolicy = "skip"
	ImportConflictOverwrite ImportConflictPolicy = "overwrite"
)

type ImportSessionOutcome string

const (
	ImportOutcomeCreated     ImportSessionOutcome = "created"
	ImportOutcomeCreatedNew  ImportSessionOutcome = "created_new_id"
	ImportOutcomeSkipped     ImportSessionOutcome = "skipped"
	ImportOutcomeOverwritten ImportSessionOutcome = "overwritten"
)

const (
	sessionWriteAttempts   = 6
	sessionWriteRetryDelay = 10 * time.Millisecond
	sqliteBusy             = 5
	sqliteLocked           = 6
)

type ConversationSession struct {
	ID             string    `gorm:"primaryKey"`
	Directory      string    `gorm:"index;not null"`
	CreatedAt      time.Time `gorm:"autoCreateTime"`
	UpdatedAt      time.Time `gorm:"autoUpdateTime;index"`
	Version        int       `gorm:"not null"`
	History        []byte    `gorm:"not null"`
	Transcript     []byte    `gorm:"not null"`
	Checkpoints    []byte
	Preview        string `gorm:"not null"`
	Title          string
	Unread         bool       `gorm:"not null;default:false"`
	Queue          []byte
	LeaseToken     string     `gorm:"index"`
	LeaseExpiresAt *time.Time `gorm:"index"`
}

type SessionSnapshot struct {
	History     []byte
	Transcript  []byte
	Checkpoints []byte
	Preview     string
	Title       string
	Queue       []byte
}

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

func (db *DB) CreateConversationSession(directory string, snapshot SessionSnapshot) (ConversationSession, error) {
	if err := validateSessionSnapshot(snapshot); err != nil {
		return ConversationSession{}, err
	}
	canonical, err := CanonicalDirectory(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	session := ConversationSession{
		ID:          uuid.NewString(),
		Directory:   canonical,
		Version:     ConversationSessionVersion,
		History:     append([]byte(nil), snapshot.History...),
		Transcript:  append([]byte(nil), snapshot.Transcript...),
		Checkpoints: append([]byte(nil), snapshot.Checkpoints...),
		Preview:     snapshot.Preview,
		Title:       snapshot.Title,
		Queue:       append([]byte(nil), snapshot.Queue...),
	}
	if err := db.Create(&session).Error; err != nil {
		return ConversationSession{}, err
	}
	return session, nil
}

func (db *DB) ImportConversationSession(row ConversationSession, policy ImportConflictPolicy) (ConversationSession, ImportSessionOutcome, error) {
	if policy == "" {
		policy = ImportConflictNewID
	}
	switch policy {
	case ImportConflictNewID, ImportConflictSkip, ImportConflictOverwrite:
	default:
		return ConversationSession{}, "", fmt.Errorf("unsupported import conflict policy %q", policy)
	}
	if row.Version != ConversationSessionVersion {
		return ConversationSession{}, "", fmt.Errorf("unsupported conversation session version %d", row.Version)
	}
	if err := validateSessionSnapshot(SessionSnapshot{
		History:     row.History,
		Transcript:  row.Transcript,
		Checkpoints: row.Checkpoints,
		Preview:     row.Preview,
		Title:       row.Title,
		Queue:       row.Queue,
	}); err != nil {
		return ConversationSession{}, "", err
	}
	canonical, err := CanonicalDirectory(row.Directory)
	if err != nil {
		return ConversationSession{}, "", err
	}

	var resultRow ConversationSession
	var outcome ImportSessionOutcome
	err = db.sessionWriteTransaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		candidate := ConversationSession{
			ID:             row.ID,
			Directory:      canonical,
			CreatedAt:      row.CreatedAt,
			UpdatedAt:      row.UpdatedAt,
			Version:        row.Version,
			History:        append([]byte(nil), row.History...),
			Transcript:     append([]byte(nil), row.Transcript...),
			Checkpoints:    append([]byte(nil), row.Checkpoints...),
			Preview:        row.Preview,
			Title:          row.Title,
			Queue:          append([]byte(nil), row.Queue...),
			LeaseToken:     "",
			LeaseExpiresAt: nil,
		}
		if candidate.ID == "" {
			candidate.ID = uuid.NewString()
		}
		if candidate.CreatedAt.IsZero() {
			candidate.CreatedAt = now
		}
		if candidate.UpdatedAt.IsZero() {
			candidate.UpdatedAt = candidate.CreatedAt
		}

		var existing ConversationSession
		findErr := tx.Where("id = ?", candidate.ID).First(&existing).Error
		if errors.Is(findErr, gorm.ErrRecordNotFound) {
			if err := tx.Create(&candidate).Error; err != nil {
				return err
			}
			resultRow = candidate
			outcome = ImportOutcomeCreated
			return nil
		}
		if findErr != nil {
			return findErr
		}

		switch policy {
		case ImportConflictSkip:
			resultRow = existing
			outcome = ImportOutcomeSkipped
			return nil
		case ImportConflictNewID:
			candidate.ID = uuid.NewString()
			if err := tx.Create(&candidate).Error; err != nil {
				return err
			}
			resultRow = candidate
			outcome = ImportOutcomeCreatedNew
			return nil
		case ImportConflictOverwrite:
			if existing.LeaseToken != "" && existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now) {
				return ErrSessionLeased
			}
			if err := tx.Model(&ConversationSession{}).
				Where("id = ?", existing.ID).
				UpdateColumns(map[string]any{
					"directory":        candidate.Directory,
					"created_at":       candidate.CreatedAt,
					"updated_at":       candidate.UpdatedAt,
					"version":          candidate.Version,
					"history":          candidate.History,
					"transcript":       candidate.Transcript,
					"checkpoints":      candidate.Checkpoints,
					"preview":          candidate.Preview,
					"title":            candidate.Title,
					"queue":            candidate.Queue,
					"lease_token":      "",
					"lease_expires_at": nil,
				}).Error; err != nil {
				return err
			}
			resultRow = candidate
			outcome = ImportOutcomeOverwritten
			return nil
		default:
			return fmt.Errorf("unsupported import conflict policy %q", policy)
		}
	})
	if err != nil {
		return ConversationSession{}, "", err
	}
	return resultRow, outcome, nil
}

func (db *DB) SaveConversationSession(id, leaseToken string, snapshot SessionSnapshot) error {
	if err := validateSessionSnapshot(snapshot); err != nil {
		return err
	}
	if leaseToken == "" {
		return ErrSessionOwnershipLost
	}
	now := time.Now()
	result := db.Model(&ConversationSession{}).
		Where("id = ? AND lease_token = ? AND lease_expires_at > ?", id, leaseToken, now).
		Updates(map[string]any{
			"history":     append([]byte(nil), snapshot.History...),
			"transcript":  append([]byte(nil), snapshot.Transcript...),
			"checkpoints": append([]byte(nil), snapshot.Checkpoints...),
			"queue":       append([]byte(nil), snapshot.Queue...),
			"preview":     snapshot.Preview,
			"title":       snapshot.Title,
			"version":     ConversationSessionVersion,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return sessionOwnershipError(db, id)
	}
	return nil
}

// ListConversationSessions lists sessions ordered by most recently updated. A
// directory of "" means no directory scope: listings cover every directory and
// single-row operations address the row by ID.
func (db *DB) ListConversationSessions(directory string) ([]ConversationSession, error) {
	query := db.Model(&ConversationSession{})
	if directory != "" {
		canonical, err := CanonicalDirectory(directory)
		if err != nil {
			return nil, err
		}
		query = query.Where("directory = ?", canonical)
	}
	var sessions []ConversationSession
	err := query.Order("updated_at desc, id desc").Find(&sessions).Error
	return sessions, err
}

// GetConversationSession addresses the row by ID. A directory of "" means no
// directory scope: listings cover every directory and single-row operations
// address the row by ID.
func (db *DB) GetConversationSession(id, directory string) (ConversationSession, error) {
	query := db.Where("id = ?", id)
	if directory != "" {
		canonical, err := CanonicalDirectory(directory)
		if err != nil {
			return ConversationSession{}, err
		}
		query = query.Where("directory = ?", canonical)
	}
	var session ConversationSession
	err := query.First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ConversationSession{}, ErrSessionNotFound
	}
	return session, err
}

// DeleteConversationSession addresses the row by ID. A directory of "" means no
// directory scope: listings cover every directory and single-row operations
// address the row by ID.
func (db *DB) DeleteConversationSession(id, directory string) error {
	if directory != "" {
		canonical, err := CanonicalDirectory(directory)
		if err != nil {
			return err
		}
		directory = canonical
	}
	now := time.Now()
	return db.Transaction(func(tx *gorm.DB) error {
		var sessions []ConversationSession
		query := tx.Where("id = ?", id)
		if directory != "" {
			query = query.Where("directory = ?", directory)
		}
		query = query.Where("lease_token = '' OR lease_expires_at IS NULL OR lease_expires_at <= ?", now)
		result := query.Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).Delete(&sessions)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrSessionNotFound
		}
		if err := tx.Where("session_id = ?", sessions[0].ID).Delete(&SubagentSession{}).Error; err != nil {
			return err
		}
		if err := tx.Where("local_session_key = ?", sessions[0].ID).Delete(&ExecutorSessionCredential{}).Error; err != nil {
			return err
		}
		return tx.Where("local_session_key = ?", sessions[0].ID).Delete(&LightSandboxSessionState{}).Error
	})
}

// LeaseConversationSession addresses the row by ID; a directory argument that
// does not match the stored row does not bypass the lease. A directory of ""
// means no directory scope: listings cover every directory and single-row
// operations address the row by ID.
func (db *DB) LeaseConversationSession(id, directory, leaseToken string, ttl time.Duration) (ConversationSession, error) {
	if leaseToken == "" || ttl <= 0 {
		return ConversationSession{}, errors.New("lease token and positive TTL are required")
	}
	if directory != "" {
		canonical, err := CanonicalDirectory(directory)
		if err != nil {
			return ConversationSession{}, err
		}
		directory = canonical
	}
	var session ConversationSession
	err := db.sessionWriteTransaction(func(tx *gorm.DB) error {
		now := time.Now()
		expiresAt := now.Add(ttl)
		session = ConversationSession{}
		if err := tx.Where("id = ?", id).First(&session).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrSessionNotFound
			}
			return err
		}
		if session.LeaseToken != "" && session.LeaseExpiresAt != nil && session.LeaseExpiresAt.After(now) {
			return ErrSessionLeased
		}
		if directory != "" && session.Directory != directory {
			return ErrSessionNotFound
		}
		return tx.Model(&session).Updates(map[string]any{"lease_token": leaseToken, "lease_expires_at": expiresAt}).Error
	})
	if err != nil {
		return ConversationSession{}, err
	}
	return session, nil
}

// RenewConversationSessionLease extends the session lease when the caller still
// holds leaseToken. An expired lease can be reclaimed by the same holder (e.g.
// after host sleep), while a stolen or released lease still fails with
// ErrSessionOwnershipLost because lease_token no longer matches.
func (db *DB) RenewConversationSessionLease(id, leaseToken string, ttl time.Duration) error {
	if leaseToken == "" || ttl <= 0 {
		return errors.New("lease token and positive TTL are required")
	}
	expiresAt := time.Now().Add(ttl)
	result := db.Model(&ConversationSession{}).
		Where("id = ? AND lease_token = ?", id, leaseToken).
		Updates(map[string]any{"lease_expires_at": expiresAt})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return sessionOwnershipError(db, id)
	}
	return nil
}

func (db *DB) ReleaseConversationSessionLease(id, leaseToken string) error {
	result := db.Model(&ConversationSession{}).Where("id = ? AND lease_token = ?", id, leaseToken).Updates(map[string]any{"lease_token": "", "lease_expires_at": nil})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// MarkConversationSessionUnread updates only the unread flag without bumping
// updated_at, so marking or clearing unread never reorders the session list.
func (db *DB) MarkConversationSessionUnread(id string, unread bool) error {
	if id == "" {
		return ErrSessionNotFound
	}
	return db.sessionWriteTransaction(func(tx *gorm.DB) error {
		result := tx.Model(&ConversationSession{}).
			Where("id = ?", id).
			UpdateColumn("unread", unread)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrSessionNotFound
		}
		return nil
	})
}

func (db *DB) PruneConversationSessions(olderThan time.Duration, directory string) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("retention duration must be positive")
	}
	cutoff := time.Now().Add(-olderThan)
	now := time.Now()
	canonicalDirectory := ""
	if directory != "" {
		canonical, err := CanonicalDirectory(directory)
		if err != nil {
			return 0, err
		}
		canonicalDirectory = canonical
	}
	var deleted int64
	err := db.Transaction(func(tx *gorm.DB) error {
		query := tx.Where("updated_at < ?", cutoff).
			Where("lease_token = '' OR lease_expires_at IS NULL OR lease_expires_at <= ?", now)
		if canonicalDirectory != "" {
			query = query.Where("directory = ?", canonicalDirectory)
		}
		var sessions []ConversationSession
		result := query.Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).Delete(&sessions)
		if result.Error != nil {
			return result.Error
		}
		deleted = result.RowsAffected
		if len(sessions) == 0 {
			return nil
		}
		ids := make([]string, len(sessions))
		for i, session := range sessions {
			ids[i] = session.ID
		}
		if err := tx.Where("local_session_key IN ?", ids).Delete(&ExecutorSessionCredential{}).Error; err != nil {
			return err
		}
		return tx.Where("local_session_key IN ?", ids).Delete(&LightSandboxSessionState{}).Error
	})
	return deleted, err
}

func (db *DB) MigrateConversationSessions(fromDirectory, toDirectory string) (int64, error) {
	from, err := CanonicalDirectory(fromDirectory)
	if err != nil {
		return 0, err
	}
	to, err := CanonicalDirectory(toDirectory)
	if err != nil {
		return 0, err
	}
	if from == to {
		return 0, errors.New("source and destination directories must differ")
	}
	var moved int64
	err = db.sessionWriteTransaction(func(tx *gorm.DB) error {
		now := time.Now()
		var liveCount int64
		if err := tx.Model(&ConversationSession{}).Where("directory = ? AND lease_token <> '' AND lease_expires_at > ?", from, now).Count(&liveCount).Error; err != nil {
			return err
		}
		if liveCount > 0 {
			return ErrSessionLeased
		}
		var sessionIDs []string
		if err := tx.Model(&ConversationSession{}).Where("directory = ?", from).Pluck("id", &sessionIDs).Error; err != nil {
			return err
		}
		if len(sessionIDs) == 0 {
			moved = 0
			return nil
		}
		result := tx.Model(&ConversationSession{}).Where("directory = ?", from).UpdateColumn("directory", to)
		if result.Error != nil {
			return result.Error
		}
		moved = result.RowsAffected
		return migrateLightSandboxSessionStates(tx, sessionIDs, from, to)
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}

func migrateLightSandboxSessionStates(tx *gorm.DB, sessionIDs []string, from, to string) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	if tx.Statement != nil && tx.Statement.Context != nil {
		if err := tx.Statement.Context.Err(); err != nil {
			return err
		}
	}
	var states []LightSandboxSessionState
	if err := tx.Where("local_session_key IN ?", sessionIDs).Find(&states).Error; err != nil {
		if tx.Statement != nil && tx.Statement.Context != nil && tx.Statement.Context.Err() != nil {
			return tx.Statement.Context.Err()
		}
		return err
	}
	for _, state := range states {
		workDir := state.WorkDir
		workDirChanged := false
		if sameDirectoryPath(workDir, from) {
			workDir = to
			workDirChanged = true
		}
		rewrittenMounts, mountsChanged := RewriteSandboxMounts(state.Mounts(), from, to)
		if !workDirChanged && !mountsChanged {
			continue
		}
		if rewrittenMounts == nil {
			rewrittenMounts = []SandboxMount{}
		}
		encoded, err := json.Marshal(rewrittenMounts)
		if err != nil {
			return fmt.Errorf("encode migrated sandbox mounts: %w", err)
		}
		if err := tx.Model(&LightSandboxSessionState{}).
			Where("local_session_key = ?", state.LocalSessionKey).
			Updates(map[string]any{
				"work_dir":    workDir,
				"mounts_json": string(encoded),
				"updated_at":  time.Now().UTC(),
			}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) sessionWriteTransaction(work func(*gorm.DB) error) error {
	return db.Connection(func(conn *gorm.DB) error {
		conn = conn.Session(&gorm.Session{NewDB: true, SkipDefaultTransaction: true})
		var busyTimeout int
		if err := conn.Raw("PRAGMA busy_timeout").Scan(&busyTimeout).Error; err != nil {
			return err
		}
		if err := conn.Exec("PRAGMA busy_timeout = 0").Error; err != nil {
			return err
		}
		cleanup := conn.WithContext(context.WithoutCancel(conn.Statement.Context))
		defer cleanup.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout))
		for attempt := 0; attempt < sessionWriteAttempts; attempt++ {
			err := func() error {
				if err := conn.Statement.Context.Err(); err != nil {
					return err
				}
				if err := conn.Exec("BEGIN IMMEDIATE").Error; err != nil {
					return err
				}
				committed := false
				defer func() {
					if !committed {
						cleanup.Exec("ROLLBACK")
					}
				}()
				if err := work(conn); err != nil {
					return err
				}
				if err := conn.Statement.Context.Err(); err != nil {
					return err
				}
				if err := conn.Exec("COMMIT").Error; err != nil {
					return err
				}
				committed = true
				return nil
			}()
			if !isSessionLockContention(err) || attempt == sessionWriteAttempts-1 {
				return err
			}
			timer := time.NewTimer(sessionWriteRetryDelay << attempt)
			select {
			case <-conn.Statement.Context.Done():
				timer.Stop()
				return conn.Statement.Context.Err()
			case <-timer.C:
			}
		}
		return nil
	})
}

func isSessionLockContention(err error) bool {
	var sqliteError interface{ Code() int }
	if !errors.As(err, &sqliteError) {
		return false
	}
	code := sqliteError.Code() & 0xff
	return code == sqliteBusy || code == sqliteLocked
}

// FindNewestAvailableConversationSession returns the most recently updated
// unleased session. A directory of "" means no directory scope: listings cover
// every directory and single-row operations address the row by ID.
func (db *DB) FindNewestAvailableConversationSession(directory string) (ConversationSession, error) {
	sessions, err := db.ListConversationSessions(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	now := time.Now()
	for _, session := range sessions {
		if session.LeaseToken == "" || session.LeaseExpiresAt == nil || !session.LeaseExpiresAt.After(now) {
			return session, nil
		}
	}
	return ConversationSession{}, ErrSessionNotFound
}

// ListConversationSessionDirectories returns the distinct directories that
// hold conversation sessions, ordered by the most recently updated session in
// each directory. It backs CLI and TUI view pickers.
func (db *DB) ListConversationSessionDirectories() ([]string, error) {
	var rows []struct {
		Directory  string
		LastUpdate string
	}
	err := db.Model(&ConversationSession{}).
		Select("directory, MAX(updated_at) AS last_update").
		Group("directory").
		Order("MAX(updated_at) DESC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	directories := make([]string, 0, len(rows))
	for _, row := range rows {
		directories = append(directories, row.Directory)
	}
	return directories, nil
}

func validateSessionSnapshot(snapshot SessionSnapshot) error {
	if len(snapshot.History) == 0 || len(snapshot.Transcript) == 0 {
		return errors.New("session history and transcript are required")
	}
	return nil
}

func sessionOwnershipError(db *DB, id string) error {
	var count int64
	if err := db.Model(&ConversationSession{}).Where("id = ?", id).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ErrSessionNotFound
	}
	return ErrSessionOwnershipLost
}
