// Package prompt defines the domain contract for persisted editor prompt history.
package prompt

import (
	"context"
	"time"
)

// Entry is one recorded prompt with its stable identity and creation time.
type Entry struct {
	ID        uint
	Content   string
	CreatedAt time.Time
}

// HistoryStore persists prompt entries for editor recall. Implementations
// return entries newest-first, ordering equal creation times by descending ID.
type HistoryStore interface {
	Record(ctx context.Context, content string) (Entry, error)
	List(ctx context.Context) ([]Entry, error)
}
