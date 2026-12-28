package db

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

type TUISetting struct {
	Key       string    `gorm:"primaryKey"`
	Value     string    `gorm:"not null"`
	UpdatedAt time.Time `gorm:"autoUpdateTime"`
}

// Result struct for grouping usage counts
type UsageCount struct {
	ChoiceID string
	Provider string
	Count    int
}

// sqliteDSN attaches per-connection SQLite PRAGMAs via DSN query parameters so
// every connection opened by the database/sql pool inherits synchronous=NORMAL
// and busy_timeout=5000.
func sqliteDSN(dbPath string) string {
	const pragmas = "_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	if dbPath == ":memory:" {
		return "file::memory:?" + pragmas
	}
	if strings.HasPrefix(dbPath, "file:") {
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + pragmas
		}
		return dbPath + "?" + pragmas
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     dbPath,
		RawQuery: pragmas,
	}
	return u.String()
}

// InitDB initializes a GORM sqlite database backing onto the provided local path
func InitDB(dbPath string) (*DB, error) {
	database, err := gorm.Open(sqlite.Open(sqliteDSN(dbPath)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database at %s: %w", dbPath, err)
	}

	if dbPath != ":memory:" {
		if err := database.Exec("PRAGMA journal_mode = WAL").Error; err != nil {
			return nil, fmt.Errorf("failed to enable sqlite WAL mode: %w", err)
		}
	}

	// Migrate the schema
	if err := database.AutoMigrate(
		&UserChoice{},
		&PromptHistory{},
		&ConversationSession{},
		&SubagentSession{},
		&TUISetting{},
		&RemoteExecutorProfile{},
		&ExecutorSessionCredential{},
		&LightSandboxProfile{},
		&LightSandboxSessionState{},
		&PairedDevice{},
	); err != nil {
		return nil, fmt.Errorf("failed to migrate tables: %w", err)
	}

	return &DB{DB: database}, nil
}

func (db *DB) SetTUISetting(key, value string) error {
	setting := TUISetting{Key: key, Value: value}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
	}).Create(&setting).Error
}

func (db *DB) GetTUISettings() (map[string]string, error) {
	var stored []TUISetting
	if err := db.Find(&stored).Error; err != nil {
		return nil, err
	}
	settings := make(map[string]string, len(stored))
	for _, setting := range stored {
		settings[setting.Key] = setting.Value
	}
	return settings, nil
}

func (db *DB) RecordPrompt(content string) error {
	_, err := db.RecordPromptEntry(content)
	return err
}

func (db *DB) RecordPromptEntry(content string) (PromptHistory, error) {
	prompt := PromptHistory{Content: content}
	err := db.Create(&prompt).Error
	return prompt, err
}

func (db *DB) ListPrompts() ([]PromptHistory, error) {
	var prompts []PromptHistory
	err := db.Order("created_at desc, id desc").Find(&prompts).Error
	return prompts, err
}

// RecordChoice saves a selection choice to history
func (db *DB) RecordChoice(choiceKey, choiceID, provider string) error {
	choice := UserChoice{
		ChoiceKey: choiceKey,
		ChoiceID:  choiceID,
		Provider:  provider,
	}
	return db.Create(&choice).Error
}

// GetLastChoice gets the most recently used choice for a given key
func (db *DB) GetLastChoice(choiceKey string) (*UserChoice, error) {
	var choice UserChoice
	err := db.Where("choice_key = ?", choiceKey).
		Order("used_at desc").
		First(&choice).Error

	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil // Not found, but no error
		}
		return nil, err
	}
	return &choice, nil
}

// GetChoiceCounts gets all choices for a key, ordered by number of times used
func (db *DB) GetChoiceCounts(choiceKey string) (map[string]int, error) {
	var results []UsageCount

	err := db.Model(&UserChoice{}).
		Select("choice_id, provider, count(*) as count").
		Where("choice_key = ?", choiceKey).
		Group("choice_id, provider").
		Order("count desc").
		Scan(&results).Error

	if err != nil {
		return nil, err
	}

	counts := make(map[string]int)
	for _, res := range results {
		key := fmt.Sprintf("%s::%s", res.Provider, res.ChoiceID)
		counts[key] = res.Count
	}

	return counts, nil
}
