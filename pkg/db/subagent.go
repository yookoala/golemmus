package db

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrSubagentSessionNotFound = errors.New("subagent session not found")

// SubagentSession stores persisted metadata and transcript snapshot for a
// subagent spawned within a parent ConversationSession.
type SubagentSession struct {
	SessionID      string    `gorm:"primaryKey;index"`
	SubagentID     string    `gorm:"primaryKey"`
	ParentID       string    `gorm:"index"`
	Name           string
	ProviderName   string
	ModelID        string
	Status         string
	ExecutorID     string
	Background     bool
	ElapsedSeconds float64
	Setup          []byte
	Transcript     []byte
	CreatedAt      time.Time `gorm:"autoCreateTime"`
	UpdatedAt      time.Time `gorm:"autoUpdateTime"`
}

func (db *DB) UpsertSubagentSession(row SubagentSession) error {
	row.SessionID = strings.TrimSpace(row.SessionID)
	row.SubagentID = strings.TrimSpace(row.SubagentID)
	if row.SessionID == "" || row.SubagentID == "" {
		return errors.New("session_id and subagent_id are required")
	}
	now := time.Now().UTC()
	if row.CreatedAt.IsZero() {
		row.CreatedAt = now
	}
	if row.UpdatedAt.IsZero() {
		row.UpdatedAt = now
	}
	row.Setup = append([]byte(nil), row.Setup...)
	row.Transcript = append([]byte(nil), row.Transcript...)

	return db.sessionWriteTransaction(func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "session_id"}, {Name: "subagent_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"parent_id",
				"name",
				"provider_name",
				"model_id",
				"status",
				"executor_id",
				"background",
				"elapsed_seconds",
				"setup",
				"transcript",
				"updated_at",
			}),
		}).Create(&row).Error
	})
}

func (db *DB) ListSubagentSessions(sessionID string) ([]SubagentSession, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	var rows []SubagentSession
	if err := db.Where("session_id = ?", sessionID).
		Order("created_at asc, subagent_id asc").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

func (db *DB) GetSubagentSession(sessionID, subagentID string) (SubagentSession, error) {
	sessionID = strings.TrimSpace(sessionID)
	subagentID = strings.TrimSpace(subagentID)
	if sessionID == "" || subagentID == "" {
		return SubagentSession{}, ErrSubagentSessionNotFound
	}
	var row SubagentSession
	err := db.Where("session_id = ? AND subagent_id = ?", sessionID, subagentID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return SubagentSession{}, ErrSubagentSessionNotFound
	}
	if err != nil {
		return SubagentSession{}, err
	}
	return row, nil
}

func (db *DB) ReplaceSubagentSessions(sessionID string, rows []SubagentSession) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return errors.New("session_id is required")
	}
	return db.sessionWriteTransaction(func(tx *gorm.DB) error {
		if err := tx.Where("session_id = ?", sessionID).Delete(&SubagentSession{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		now := time.Now().UTC()
		toInsert := make([]SubagentSession, 0, len(rows))
		for _, r := range rows {
			r.SessionID = sessionID
			r.SubagentID = strings.TrimSpace(r.SubagentID)
			if r.SubagentID == "" {
				return errors.New("subagent_id is required")
			}
			if r.CreatedAt.IsZero() {
				r.CreatedAt = now
			}
			if r.UpdatedAt.IsZero() {
				r.UpdatedAt = r.CreatedAt
			}
			r.Setup = append([]byte(nil), r.Setup...)
			r.Transcript = append([]byte(nil), r.Transcript...)
			toInsert = append(toInsert, r)
		}
		return tx.Create(&toInsert).Error
	})
}

func (db *DB) DeleteSubagentSessionsForSession(sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	return db.sessionWriteTransaction(func(tx *gorm.DB) error {
		return tx.Where("session_id = ?", sessionID).Delete(&SubagentSession{}).Error
	})
}
