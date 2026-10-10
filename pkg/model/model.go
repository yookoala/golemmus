// Package model defines the domain contract for the user's persisted model
// preferences, independent of any storage implementation.
package model

import (
	"context"
	"time"
)

// Ref identifies one model by the provider configuration key that offers it
// and the model ID within that provider. It is comparable so callers can use
// it directly as a map key.
type Ref struct {
	ProviderKey string
	ID          string
}

// Selection is one recorded model choice together with the time it was used.
type Selection struct {
	Ref    Ref
	UsedAt time.Time
}

// PreferenceStore persists the model choices shared by the user's agents.
// Implementations report the most recently used selection first, return usage
// counts keyed by model identity, and append one selection record. A store
// with no recorded history reports (Selection{}, false, nil).
type PreferenceStore interface {
	LastSelection(ctx context.Context) (Selection, bool, error)
	UsageCounts(ctx context.Context) (map[Ref]int, error)
	Record(ctx context.Context, ref Ref) error
}
