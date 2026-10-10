package db

import (
	"context"
	"errors"

	"github.com/yookoala/golemmus/pkg/model"
	"gorm.io/gorm"
)

// modelChoiceKey is the user-choice table key for model selections. It stays
// inside this adapter so feature code never handles encoded choice keys.
const modelChoiceKey = "model"

// ModelStore adapts the user-choice table to the model.PreferenceStore port.
type ModelStore struct {
	database *DB
}

var _ model.PreferenceStore = (*ModelStore)(nil)

// NewModelStore returns the model-preference adapter for an initialized
// database.
func NewModelStore(database *DB) *ModelStore {
	return &ModelStore{database: database}
}

// LastSelection returns the most recently used model selection. A database
// without any recorded model choice reports (model.Selection{}, false, nil).
func (store *ModelStore) LastSelection(ctx context.Context) (model.Selection, bool, error) {
	var row UserChoice
	err := store.database.WithContext(ctx).
		Where("choice_key = ?", modelChoiceKey).
		Order("used_at desc").
		First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.Selection{}, false, nil
		}
		return model.Selection{}, false, err
	}
	return model.Selection{
		Ref:    model.Ref{ProviderKey: row.Provider, ID: row.ChoiceID},
		UsedAt: row.UsedAt,
	}, true, nil
}

// UsageCounts returns how often each model was selected, keyed by model
// identity rather than an encoded choice key.
func (store *ModelStore) UsageCounts(ctx context.Context) (map[model.Ref]int, error) {
	var rows []modelUsageRow
	err := store.database.WithContext(ctx).
		Model(&UserChoice{}).
		Select("choice_id, provider, count(*) as count").
		Where("choice_key = ?", modelChoiceKey).
		Group("choice_id, provider").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	counts := make(map[model.Ref]int, len(rows))
	for _, row := range rows {
		counts[model.Ref{ProviderKey: row.Provider, ID: row.ChoiceID}] = row.Count
	}
	return counts, nil
}

// Record appends one model selection to the shared choice history.
func (store *ModelStore) Record(ctx context.Context, ref model.Ref) error {
	row := UserChoice{
		ChoiceKey: modelChoiceKey,
		ChoiceID:  ref.ID,
		Provider:  ref.ProviderKey,
	}
	return store.database.WithContext(ctx).Create(&row).Error
}

// modelUsageRow is one grouped choice-count row of the user-choice table.
type modelUsageRow struct {
	ChoiceID string
	Provider string
	Count    int
}
