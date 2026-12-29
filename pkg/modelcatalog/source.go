package modelcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultCatalogURL  = "https://models.dev/models.json"
	defaultHTTPTimeout = 10 * time.Second
	defaultCacheTTL    = 24 * time.Hour
)

// SourceOptions configures a models.dev catalog Source.
type SourceOptions struct {
	URL       string
	CachePath string
	TTL       time.Duration
	Logger    *slog.Logger
}

// Source fetches, caches, and serves canonical models.dev catalog entries.
// All read methods (Lookup, MatchBySuffix) are safe for concurrent use while
// Load is running.
type Source struct {
	url       string
	cachePath string
	ttl       time.Duration
	logger    *slog.Logger
	client    *http.Client

	mu        sync.RWMutex
	byID      map[string]Entry
	bySuffix  map[string][]Entry
	rawModels map[string]rawModel
	etag      string
	fetchedAt time.Time
}

type cacheDocument struct {
	FetchedAt int64               `json:"fetched_at"`
	ETag      string              `json:"etag,omitempty"`
	Models    map[string]rawModel `json:"models"`
}

type rawModel struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Family      string    `json:"family,omitempty"`
	Description string    `json:"description,omitempty"`
	Limit       *rawLimit `json:"limit,omitempty"`
}

type rawLimit struct {
	Context int `json:"context,omitempty"`
	Output  int `json:"output,omitempty"`
}

// DefaultCachePath returns the default XDG cache file path for models.dev.
func DefaultCachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		home, herr := os.UserHomeDir()
		if herr == nil && strings.TrimSpace(home) != "" {
			dir = filepath.Join(home, ".cache")
		} else {
			dir = os.TempDir()
		}
	}
	return filepath.Join(dir, "golemmus", "models-dev", "models.json")
}

// NewSource constructs a Source with defaults applied for omitted options.
func NewSource(opts SourceOptions) *Source {
	url := strings.TrimSpace(opts.URL)
	if url == "" {
		url = defaultCatalogURL
	}
	cachePath := strings.TrimSpace(opts.CachePath)
	if cachePath == "" {
		cachePath = DefaultCachePath()
	}
	ttl := opts.TTL
	if ttl < 0 {
		ttl = defaultCacheTTL
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Source{
		url:       url,
		cachePath: cachePath,
		ttl:       ttl,
		logger:    logger,
		client:    &http.Client{Timeout: defaultHTTPTimeout},
	}
}

// Load populates the in-memory catalog from the on-disk cache and/or the remote
// endpoint. It is safe to call concurrently with Lookup and MatchBySuffix, and
// preserves any previously loaded entries if a remote refresh fails.
func (s *Source) Load(ctx context.Context) error {
	var cachedETag string

	if doc, ok := s.readCache(); ok {
		byID, bySuffix := buildIndex(doc.Models)
		fetchedAt := time.Unix(doc.FetchedAt, 0)
		s.mu.Lock()
		s.byID = byID
		s.bySuffix = bySuffix
		s.rawModels = doc.Models
		s.etag = doc.ETag
		s.fetchedAt = fetchedAt
		s.mu.Unlock()

		cachedETag = doc.ETag
		if doc.FetchedAt > 0 && s.ttl > 0 && time.Since(fetchedAt) < s.ttl {
			return nil
		}
	} else {
		s.mu.RLock()
		cachedETag = s.etag
		s.mu.RUnlock()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		s.logger.Warn("model catalog request build failed", "url", s.url, "error", err)
		return err
	}
	if cachedETag != "" {
		req.Header.Set("If-None-Match", cachedETag)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		s.logger.Warn("model catalog fetch failed", "url", s.url, "error", err)
		return err
	}
	defer resp.Body.Close()

	now := time.Now()
	switch resp.StatusCode {
	case http.StatusNotModified:
		s.mu.Lock()
		s.fetchedAt = now
		models := s.rawModels
		etag := s.etag
		if newETag := strings.TrimSpace(resp.Header.Get("ETag")); newETag != "" {
			etag = newETag
			s.etag = etag
		}
		s.mu.Unlock()
		if len(models) > 0 {
			if err := s.writeCache(cacheDocument{
				FetchedAt: now.Unix(),
				ETag:      etag,
				Models:    models,
			}); err != nil {
				s.logger.Warn("model catalog cache timestamp refresh failed", "path", s.cachePath, "error", err)
			}
		}
		return nil

	case http.StatusOK:
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			s.logger.Warn("model catalog read failed", "url", s.url, "error", err)
			return err
		}
		models, err := parseModelsPayload(body)
		if err != nil {
			s.logger.Warn("model catalog parse failed", "url", s.url, "error", err)
			return err
		}
		byID, bySuffix := buildIndex(models)
		etag := strings.TrimSpace(resp.Header.Get("ETag"))

		s.mu.Lock()
		s.byID = byID
		s.bySuffix = bySuffix
		s.rawModels = models
		s.etag = etag
		s.fetchedAt = now
		s.mu.Unlock()

		if err := s.writeCache(cacheDocument{
			FetchedAt: now.Unix(),
			ETag:      etag,
			Models:    models,
		}); err != nil {
			s.logger.Warn("model catalog cache write failed", "path", s.cachePath, "error", err)
		}
		return nil

	default:
		err := fmt.Errorf("unexpected catalog status %d from %s", resp.StatusCode, s.url)
		s.logger.Warn("model catalog fetch returned non-200 status", "url", s.url, "status", resp.StatusCode)
		return err
	}
}

// Lookup returns the canonical entry matching canonicalID (case-insensitive).
func (s *Source) Lookup(canonicalID string) (Entry, bool) {
	key := strings.ToLower(strings.TrimSpace(canonicalID))
	if key == "" {
		return Entry{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byID[key]
	return entry, ok
}

// MatchBySuffix returns the canonical entry whose last path segment matches
// suffix (case-insensitive), breaking ties by lexicographically smallest ID.
func (s *Source) MatchBySuffix(suffix string) (Entry, bool) {
	key := strings.ToLower(strings.TrimSpace(suffix))
	if key == "" {
		return Entry{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries := s.bySuffix[key]
	if len(entries) == 0 {
		return Entry{}, false
	}
	return entries[0], true
}

func (s *Source) readCache() (cacheDocument, bool) {
	data, err := os.ReadFile(s.cachePath)
	if err != nil {
		return cacheDocument{}, false
	}
	var doc cacheDocument
	if err := json.Unmarshal(data, &doc); err == nil && doc.Models != nil {
		return doc, true
	}
	// Forward-compatible fallback: bare {"owner/model": {...}} map.
	models, err := parseBareModels(data)
	if err != nil {
		s.logger.Warn("model catalog cache corrupt; ignoring", "path", s.cachePath, "error", err)
		return cacheDocument{}, false
	}
	return cacheDocument{Models: models}, true
}

func (s *Source) writeCache(doc cacheDocument) error {
	dir := filepath.Dir(s.cachePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "models-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, s.cachePath)
}

func parseModelsPayload(data []byte) (map[string]rawModel, error) {
	var wrapped cacheDocument
	if err := json.Unmarshal(data, &wrapped); err == nil && wrapped.Models != nil {
		return wrapped.Models, nil
	}
	return parseBareModels(data)
}

func parseBareModels(data []byte) (map[string]rawModel, error) {
	var raw map[string]rawModel
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("empty models payload")
	}
	return raw, nil
}

func buildIndex(models map[string]rawModel) (map[string]Entry, map[string][]Entry) {
	byID := make(map[string]Entry, len(models))
	bySuffix := make(map[string][]Entry, len(models))

	for mapKey, rm := range models {
		id := strings.TrimSpace(rm.ID)
		if id == "" {
			id = strings.TrimSpace(mapKey)
		}
		if id == "" {
			continue
		}
		entry := Entry{
			ID:          id,
			Name:        strings.TrimSpace(rm.Name),
			Family:      strings.TrimSpace(rm.Family),
			Description: strings.TrimSpace(rm.Description),
		}
		if rm.Limit != nil {
			entry.ContextSize = rm.Limit.Context
			entry.OutputSize = rm.Limit.Output
		}
		lowerKey := strings.ToLower(strings.TrimSpace(mapKey))
		if lowerKey == "" {
			lowerKey = strings.ToLower(id)
		}
		byID[lowerKey] = entry
		if lowerID := strings.ToLower(id); lowerID != lowerKey {
			byID[lowerID] = entry
		}

		suffix := lastPathSegment(lowerKey)
		if suffix != "" {
			bySuffix[suffix] = append(bySuffix[suffix], entry)
		}
	}

	for suffix, entries := range bySuffix {
		sort.Slice(entries, func(i, j int) bool {
			return strings.ToLower(entries[i].ID) < strings.ToLower(entries[j].ID)
		})
		bySuffix[suffix] = entries
	}

	return byID, bySuffix
}

func lastPathSegment(id string) string {
	idx := strings.LastIndex(id, "/")
	if idx < 0 {
		return id
	}
	return id[idx+1:]
}
