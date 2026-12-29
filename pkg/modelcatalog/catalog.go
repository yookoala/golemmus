package modelcatalog

// Entry holds canonical metadata for a single model from the models.dev catalog.
type Entry struct {
	ID          string
	Name        string
	Family      string
	Description string
	ContextSize int
	OutputSize  int
}

// Catalog provides read-only lookups over canonical model metadata.
type Catalog interface {
	// Lookup returns the canonical entry matching canonicalID (case-insensitive).
	Lookup(canonicalID string) (Entry, bool)
	// MatchBySuffix returns the canonical entry whose last path segment matches
	// suffix (case-insensitive), breaking ties by lexicographically smallest ID.
	MatchBySuffix(suffix string) (Entry, bool)
}
