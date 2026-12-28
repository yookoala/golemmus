package db

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PairedDevice represents a paired client device authenticated via a per-device
// token. Only the SHA-256 hex hash of the raw token is persisted; the raw token
// is never stored in SQLite.
type PairedDevice struct {
	ID          string     `gorm:"primaryKey"`
	Name        string     `gorm:"not null"`
	UserID      string     `gorm:"index;not null"`
	DisplayName string     `gorm:"not null"`
	TokenHash   string     `gorm:"uniqueIndex;not null"`
	CreatedAt   time.Time
	LastUsedAt  time.Time
	RevokedAt   *time.Time `gorm:"index"`
}

// HashDeviceToken returns the lowercase hex SHA-256 digest of a raw device token.
func HashDeviceToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// CreatePairedDevice inserts a new PairedDevice row, populating ID and timestamps
// if left empty.
func (db *DB) CreatePairedDevice(dev *PairedDevice) error {
	if db == nil || db.DB == nil {
		return errors.New("database is not initialized")
	}
	if dev == nil {
		return errors.New("paired device is nil")
	}
	if strings.TrimSpace(dev.ID) == "" {
		dev.ID = uuid.NewString()
	}
	if strings.TrimSpace(dev.UserID) == "" {
		dev.UserID = "local"
	}
	if strings.TrimSpace(dev.DisplayName) == "" {
		dev.DisplayName = dev.UserID
	}
	if strings.TrimSpace(dev.Name) == "" {
		dev.Name = "Web Client"
	}
	if strings.TrimSpace(dev.TokenHash) == "" {
		return errors.New("paired device token_hash is required")
	}
	now := time.Now().UTC()
	if dev.CreatedAt.IsZero() {
		dev.CreatedAt = now
	}
	if dev.LastUsedAt.IsZero() {
		dev.LastUsedAt = dev.CreatedAt
	}
	return db.Create(dev).Error
}

// LookupActivePairedDeviceByHash returns the active (non-revoked) PairedDevice
// matching tokenHash, or (nil, nil) if no active device matches.
func (db *DB) LookupActivePairedDeviceByHash(tokenHash string) (*PairedDevice, error) {
	if db == nil || db.DB == nil {
		return nil, errors.New("database is not initialized")
	}
	if strings.TrimSpace(tokenHash) == "" {
		return nil, nil
	}
	var dev PairedDevice
	err := db.Where("token_hash = ? AND revoked_at IS NULL", tokenHash).First(&dev).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &dev, nil
}

// TouchPairedDeviceLastUsed updates LastUsedAt for an active paired device.
func (db *DB) TouchPairedDeviceLastUsed(id string, at time.Time) error {
	if db == nil || db.DB == nil {
		return errors.New("database is not initialized")
	}
	if strings.TrimSpace(id) == "" {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return db.Model(&PairedDevice{}).
		Where("id = ? AND revoked_at IS NULL", id).
		Update("last_used_at", at).Error
}

// ListPairedDevices returns paired devices ordered by CreatedAt descending.
// When includeRevoked is false, only active devices (revoked_at IS NULL) are returned.
func (db *DB) ListPairedDevices(includeRevoked bool) ([]PairedDevice, error) {
	if db == nil || db.DB == nil {
		return nil, errors.New("database is not initialized")
	}
	q := db.Model(&PairedDevice{})
	if !includeRevoked {
		q = q.Where("revoked_at IS NULL")
	}
	var devices []PairedDevice
	if err := q.Order("created_at desc, id desc").Find(&devices).Error; err != nil {
		return nil, err
	}
	return devices, nil
}

// RevokePairedDevice marks an active paired device as revoked. Returns true if
// an active device was revoked, or false if not found / already revoked.
func (db *DB) RevokePairedDevice(id string) (bool, error) {
	if db == nil || db.DB == nil {
		return false, errors.New("database is not initialized")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	now := time.Now().UTC()
	res := db.Model(&PairedDevice{}).
		Where("id = ? AND revoked_at IS NULL", id).
		Update("revoked_at", now)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}
