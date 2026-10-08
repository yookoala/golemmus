package db

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrSessionNotFound      = errors.New("conversation session not found")
	ErrSessionLeased        = errors.New("conversation session is currently leased")
	ErrSessionOwnershipLost = errors.New("conversation session lease ownership lost")
)

const ConversationSessionVersion = 1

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
		ID:         uuid.NewString(),
		Directory:  canonical,
		Version:    ConversationSessionVersion,
		History:    append([]byte(nil), snapshot.History...),
		Transcript: append([]byte(nil), snapshot.Transcript...),
		Preview:    snapshot.Preview,
	}
	if err := db.Create(&session).Error; err != nil {
		return ConversationSession{}, err
	}
	return session, nil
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
			"history":    append([]byte(nil), snapshot.History...),
			"transcript": append([]byte(nil), snapshot.Transcript...),
			"preview":    snapshot.Preview,
			"version":    ConversationSessionVersion,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return sessionOwnershipError(db, id)
	}
	return nil
}

func (db *DB) ListConversationSessions(directory string) ([]ConversationSession, error) {
	canonical, err := CanonicalDirectory(directory)
	if err != nil {
		return nil, err
	}
	var sessions []ConversationSession
	err = db.Where("directory = ?", canonical).Order("updated_at desc, id desc").Find(&sessions).Error
	return sessions, err
}

func (db *DB) GetConversationSession(id, directory string) (ConversationSession, error) {
	canonical, err := CanonicalDirectory(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	var session ConversationSession
	err = db.Where("id = ? AND directory = ?", id, canonical).First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ConversationSession{}, ErrSessionNotFound
	}
	return session, err
}

func (db *DB) DeleteConversationSession(id, directory string) error {
	canonical, err := CanonicalDirectory(directory)
	if err != nil {
		return err
	}
	now := time.Now()
	result := db.Where("id = ? AND directory = ?", id, canonical).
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

func (db *DB) LeaseConversationSession(id, directory, leaseToken string, ttl time.Duration) (ConversationSession, error) {
	if leaseToken == "" || ttl <= 0 {
		return ConversationSession{}, errors.New("lease token and positive TTL are required")
	}
	canonical, err := CanonicalDirectory(directory)
	if err != nil {
		return ConversationSession{}, err
	}
	now := time.Now()
	expiresAt := now.Add(ttl)
	var session ConversationSession
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND directory = ?", id, canonical).First(&session).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrSessionNotFound
			}
			return err
		}
		if session.LeaseToken != "" && session.LeaseExpiresAt != nil && session.LeaseExpiresAt.After(now) {
			return ErrSessionLeased
		}
		return tx.Model(&session).Updates(map[string]any{"lease_token": leaseToken, "lease_expires_at": expiresAt}).Error
	})
	if err != nil {
		return ConversationSession{}, err
	}
	session.LeaseToken = leaseToken
	session.LeaseExpiresAt = &expiresAt
	return session, nil
}

func (db *DB) RenewConversationSessionLease(id, leaseToken string, ttl time.Duration) error {
	if leaseToken == "" || ttl <= 0 {
		return errors.New("lease token and positive TTL are required")
	}
	now := time.Now()
	expiresAt := now.Add(ttl)
	result := db.Model(&ConversationSession{}).
		Where("id = ? AND lease_token = ? AND lease_expires_at > ?", id, leaseToken, now).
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

func (db *DB) PruneConversationSessions(olderThan time.Duration, directory string) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("retention duration must be positive")
	}
	query := db.Where("updated_at < ?", time.Now().Add(-olderThan)).Where("lease_token = '' OR lease_expires_at IS NULL OR lease_expires_at <= ?", time.Now())
	if directory != "" {
		canonical, err := CanonicalDirectory(directory)
		if err != nil {
			return 0, err
		}
		query = query.Where("directory = ?", canonical)
	}
	result := query.Delete(&ConversationSession{})
	return result.RowsAffected, result.Error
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
	err = db.Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		var liveCount int64
		if err := tx.Model(&ConversationSession{}).Where("directory = ? AND lease_token <> '' AND lease_expires_at > ?", from, now).Count(&liveCount).Error; err != nil {
			return err
		}
		if liveCount > 0 {
			return ErrSessionLeased
		}
		result := tx.Model(&ConversationSession{}).Where("directory = ?", from).Update("directory", to)
		moved = result.RowsAffected
		return result.Error
	})
	return moved, err
}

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
