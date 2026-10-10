package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
	"gorm.io/gorm"
)

var (
	ErrSessionNotFound      = errors.New("conversation session not found")
	ErrSessionLeased        = errors.New("conversation session is currently leased")
	ErrSessionOwnershipLost = errors.New("conversation session lease ownership lost")
)

// ConversationSessionVersion is the storage-side snapshot version written
// with every session row. It mirrors the domain session.Version so saved
// sessions restore without schema or version changes.
const ConversationSessionVersion = session.Version

const (
	sessionWriteAttempts   = 6
	sessionWriteRetryDelay = 10 * time.Millisecond
	sqliteBusy             = 5
	sqliteLocked           = 6
)

type ConversationSession struct {
	ID             string     `gorm:"primaryKey"`
	Directory      string     `gorm:"index;not null"`
	CreatedAt      time.Time  `gorm:"autoCreateTime"`
	UpdatedAt      time.Time  `gorm:"autoUpdateTime;index"`
	Version        int        `gorm:"not null"`
	History        []byte     `gorm:"not null"`
	Transcript     []byte     `gorm:"not null"`
	Preview        string     `gorm:"not null"`
	LeaseToken     string     `gorm:"index"`
	LeaseExpiresAt *time.Time `gorm:"index"`
}

type SessionSnapshot struct {
	History    []byte
	Transcript []byte
	Preview    string
}

// CanonicalDirectory resolves a directory to its canonical identity. It now
// lives in the session domain package; this wrapper is retained only for
// callers that have not yet migrated to the session store port.
func CanonicalDirectory(directory string) (string, error) {
	return session.CanonicalDirectory(directory)
}

func (db *DB) createConversationSession(ctx context.Context, directory string, snapshot SessionSnapshot) (ConversationSession, error) {
	if err := validateSessionSnapshot(snapshot); err != nil {
		return ConversationSession{}, err
	}
	canonical, err := session.CanonicalDirectory(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	record := ConversationSession{
		ID:         uuid.NewString(),
		Directory:  canonical,
		Version:    ConversationSessionVersion,
		History:    append([]byte(nil), snapshot.History...),
		Transcript: append([]byte(nil), snapshot.Transcript...),
		Preview:    snapshot.Preview,
	}
	if err := db.WithContext(ctx).Create(&record).Error; err != nil {
		return ConversationSession{}, err
	}
	return record, nil
}

func (db *DB) saveConversationSession(ctx context.Context, id, leaseToken string, snapshot SessionSnapshot) error {
	if err := validateSessionSnapshot(snapshot); err != nil {
		return err
	}
	if leaseToken == "" {
		return ErrSessionOwnershipLost
	}
	now := time.Now()
	result := db.WithContext(ctx).Model(&ConversationSession{}).
		Where("id = ? AND lease_token = ? AND lease_expires_at > ?", id, leaseToken, now).
		Updates(map[string]any{
			"history":    append([]byte(nil), snapshot.History...),
			"transcript": append([]byte(nil), snapshot.Transcript...),
			"preview":    snapshot.Preview,
			"version":    ConversationSessionVersion,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return sessionOwnershipError(ctx, db, id)
	}
	return nil
}

func (db *DB) listConversationSessions(ctx context.Context, directory string) ([]ConversationSession, error) {
	canonical, err := session.CanonicalDirectory(directory)
	if err != nil {
		return nil, err
	}
	var records []ConversationSession
	err = db.WithContext(ctx).Where("directory = ?", canonical).Order("updated_at desc, id desc").Find(&records).Error
	return records, err
}

func (db *DB) getConversationSession(ctx context.Context, id, directory string) (ConversationSession, error) {
	canonical, err := session.CanonicalDirectory(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	var record ConversationSession
	err = db.WithContext(ctx).Where("id = ? AND directory = ?", id, canonical).First(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ConversationSession{}, ErrSessionNotFound
	}
	return record, err
}

func (db *DB) deleteConversationSession(ctx context.Context, id, directory string) error {
	canonical, err := session.CanonicalDirectory(directory)
	if err != nil {
		return err
	}
	now := time.Now()
	result := db.WithContext(ctx).Where("id = ? AND directory = ?", id, canonical).
		Where("lease_token = '' OR lease_expires_at IS NULL OR lease_expires_at <= ?", now).
		Delete(&ConversationSession{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSessionNotFound
	}
	return nil
}

func (db *DB) leaseConversationSession(ctx context.Context, id, directory, leaseToken string, ttl time.Duration) (ConversationSession, error) {
	if leaseToken == "" || ttl <= 0 {
		return ConversationSession{}, errors.New("lease token and positive TTL are required")
	}
	canonical, err := session.CanonicalDirectory(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	var record ConversationSession
	err = db.sessionWriteTransaction(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		expiresAt := now.Add(ttl)
		record = ConversationSession{}
		if err := tx.Where("id = ? AND directory = ?", id, canonical).First(&record).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrSessionNotFound
			}
			return err
		}
		if record.LeaseToken != "" && record.LeaseExpiresAt != nil && record.LeaseExpiresAt.After(now) {
			return ErrSessionLeased
		}
		return tx.Model(&record).Updates(map[string]any{"lease_token": leaseToken, "lease_expires_at": expiresAt}).Error
	})
	if err != nil {
		return ConversationSession{}, err
	}
	return record, nil
}

func (db *DB) renewConversationSessionLease(ctx context.Context, id, leaseToken string, ttl time.Duration) error {
	if leaseToken == "" || ttl <= 0 {
		return errors.New("lease token and positive TTL are required")
	}
	now := time.Now()
	expiresAt := now.Add(ttl)
	result := db.WithContext(ctx).Model(&ConversationSession{}).
		Where("id = ? AND lease_token = ? AND lease_expires_at > ?", id, leaseToken, now).
		Updates(map[string]any{"lease_expires_at": expiresAt})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return sessionOwnershipError(ctx, db, id)
	}
	return nil
}

func (db *DB) releaseConversationSessionLease(ctx context.Context, id, leaseToken string) error {
	result := db.WithContext(ctx).Model(&ConversationSession{}).Where("id = ? AND lease_token = ?", id, leaseToken).Updates(map[string]any{"lease_token": "", "lease_expires_at": nil})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSessionNotFound
	}
	return nil
}

func (db *DB) pruneConversationSessions(ctx context.Context, olderThan time.Duration, directory string) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("retention duration must be positive")
	}
	query := db.WithContext(ctx).Where("updated_at < ?", time.Now().Add(-olderThan)).Where("lease_token = '' OR lease_expires_at IS NULL OR lease_expires_at <= ?", time.Now())
	if directory != "" {
		canonical, err := session.CanonicalDirectory(directory)
		if err != nil {
			return 0, err
		}
		query = query.Where("directory = ?", canonical)
	}
	result := query.Delete(&ConversationSession{})
	return result.RowsAffected, result.Error
}

func (db *DB) migrateConversationSessions(ctx context.Context, fromDirectory, toDirectory string) (int64, error) {
	from, err := session.CanonicalDirectory(fromDirectory)
	if err != nil {
		return 0, err
	}
	to, err := session.CanonicalDirectory(toDirectory)
	if err != nil {
		return 0, err
	}
	if from == to {
		return 0, errors.New("source and destination directories must differ")
	}
	var moved int64
	err = db.sessionWriteTransaction(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		var liveCount int64
		if err := tx.Model(&ConversationSession{}).Where("directory = ? AND lease_token <> '' AND lease_expires_at > ?", from, now).Count(&liveCount).Error; err != nil {
			return err
		}
		if liveCount > 0 {
			return ErrSessionLeased
		}
		result := tx.Model(&ConversationSession{}).Where("directory = ?", from).UpdateColumn("directory", to)
		moved = result.RowsAffected
		return result.Error
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}

// sessionWriteTransaction runs work inside one BEGIN IMMEDIATE transaction
// with bounded lock-contention retries. The caller's context is threaded
// into the connection so cancellation is checked before BEGIN and before
// COMMIT, and the deferred rollback plus busy-timeout cleanup still run.
func (db *DB) sessionWriteTransaction(ctx context.Context, work func(*gorm.DB) error) error {
	return db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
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

func (db *DB) findNewestAvailableConversationSession(ctx context.Context, directory string) (ConversationSession, error) {
	records, err := db.listConversationSessions(ctx, directory)
	if err != nil {
		return ConversationSession{}, err
	}
	now := time.Now()
	for _, record := range records {
		if record.LeaseToken == "" || record.LeaseExpiresAt == nil || !record.LeaseExpiresAt.After(now) {
			return record, nil
		}
	}
	return ConversationSession{}, ErrSessionNotFound
}

func validateSessionSnapshot(snapshot SessionSnapshot) error {
	if len(snapshot.History) == 0 || len(snapshot.Transcript) == 0 {
		return errors.New("session history and transcript are required")
	}
	return nil
}

func sessionOwnershipError(ctx context.Context, db *DB, id string) error {
	var count int64
	if err := db.WithContext(ctx).Model(&ConversationSession{}).Where("id = ?", id).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ErrSessionNotFound
	}
	return ErrSessionOwnershipLost
}

// The exported no-context session methods below are temporary wrappers
// retained only for callers that have not yet migrated to the session store
// port. New callers must use SessionStore, which threads context through
// every operation.

func (db *DB) CreateConversationSession(directory string, snapshot SessionSnapshot) (ConversationSession, error) {
	return db.createConversationSession(context.Background(), directory, snapshot)
}

func (db *DB) SaveConversationSession(id, leaseToken string, snapshot SessionSnapshot) error {
	return db.saveConversationSession(context.Background(), id, leaseToken, snapshot)
}

func (db *DB) ListConversationSessions(directory string) ([]ConversationSession, error) {
	return db.listConversationSessions(context.Background(), directory)
}

func (db *DB) GetConversationSession(id, directory string) (ConversationSession, error) {
	return db.getConversationSession(context.Background(), id, directory)
}

func (db *DB) DeleteConversationSession(id, directory string) error {
	return db.deleteConversationSession(context.Background(), id, directory)
}

func (db *DB) LeaseConversationSession(id, directory, leaseToken string, ttl time.Duration) (ConversationSession, error) {
	return db.leaseConversationSession(context.Background(), id, directory, leaseToken, ttl)
}

func (db *DB) RenewConversationSessionLease(id, leaseToken string, ttl time.Duration) error {
	return db.renewConversationSessionLease(context.Background(), id, leaseToken, ttl)
}

func (db *DB) ReleaseConversationSessionLease(id, leaseToken string) error {
	return db.releaseConversationSessionLease(context.Background(), id, leaseToken)
}

func (db *DB) PruneConversationSessions(olderThan time.Duration, directory string) (int64, error) {
	return db.pruneConversationSessions(context.Background(), olderThan, directory)
}

func (db *DB) MigrateConversationSessions(fromDirectory, toDirectory string) (int64, error) {
	return db.migrateConversationSessions(context.Background(), fromDirectory, toDirectory)
}
