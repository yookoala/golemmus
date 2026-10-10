package db

import (
	"fmt"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type DB struct {
	*gorm.DB
}

// UserChoice represents a previously selected option (e.g. model selection)
type UserChoice struct {
	ID        uint      `gorm:"primaryKey"`
	ChoiceKey string    `gorm:"index;not null"` // e.g. "model"
	ChoiceID  string    `gorm:"not null"`       // e.g. "gpt-4o"
	Provider  string    `gorm:"not null"`       // e.g. "openai-cloud"
	UsedAt    time.Time `gorm:"autoCreateTime"` // timestamp
}

type PromptHistory struct {
	ID        uint      `gorm:"primaryKey"`
	Content   string    `gorm:"not null"`
	CreatedAt time.Time `gorm:"autoCreateTime"`
}

// InitDB initializes a GORM sqlite database backing onto the provided local path
func InitDB(dbPath string) (*DB, error) {
	database, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database at %s: %w", dbPath, err)
	}

	// Migrate the schema
	if err := database.AutoMigrate(&UserChoice{}, &PromptHistory{}, &ConversationSession{}); err != nil {
		return nil, fmt.Errorf("failed to migrate tables: %w", err)
	}

	return &DB{DB: database}, nil
}
