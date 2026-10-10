package db

import (
	"context"

	"github.com/yookoala/golemmus/pkg/prompt"
)

// PromptStore adapts the prompt-history table to the prompt.HistoryStore port.
type PromptStore struct {
	database *DB
}

var _ prompt.HistoryStore = (*PromptStore)(nil)

// NewPromptStore returns the prompt-history adapter for an initialized database.
func NewPromptStore(database *DB) *PromptStore {
	return &PromptStore{database: database}
}

// Record appends one prompt and returns the stored entry with its identity.
func (store *PromptStore) Record(ctx context.Context, content string) (prompt.Entry, error) {
	row := PromptHistory{Content: content}
	if err := store.database.WithContext(ctx).Create(&row).Error; err != nil {
		return prompt.Entry{}, err
	}
	return promptEntryFromRow(row), nil
}

// List returns every stored prompt, newest first, with descending ID as the
// tie-breaker for equal creation times.
func (store *PromptStore) List(ctx context.Context) ([]prompt.Entry, error) {
	var rows []PromptHistory
	if err := store.database.WithContext(ctx).Order("created_at desc, id desc").Find(&rows).Error; err != nil {
		return nil, err
	}
	entries := make([]prompt.Entry, len(rows))
	for index, row := range rows {
		entries[index] = promptEntryFromRow(row)
	}
	return entries, nil
}

func promptEntryFromRow(row PromptHistory) prompt.Entry {
	return prompt.Entry{ID: row.ID, Content: row.Content, CreatedAt: row.CreatedAt}
}
