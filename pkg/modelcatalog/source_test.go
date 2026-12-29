package modelcatalog

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

const sampleModelsJSON = `{
  "unsloth/qwen4-35b-a3b": {
    "id": "unsloth/qwen4-35b-a3b",
    "name": "Qwen4 35B A3B",
    "family": "qwen4",
    "description": "Qwen4 MoE",
    "limit": {"context": 262144, "output": 32768}
  },
  "google/gemma-4-12b": {
    "id": "google/gemma-4-12b",
    "name": "Gemma 4 12B",
    "family": "gemma",
    "limit": {"context": 131072, "output": 8192}
  }
}`

func TestSourceLoadPersistsAndLooksUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(sampleModelsJSON))
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "cache", "models.json")
	src := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: cachePath,
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})

	if err := src.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected persisted cache at %s: %v", cachePath, err)
	}

	entry, ok := src.Lookup("UNSLOTH/QWEN4-35B-A3B")
	if !ok {
		t.Fatal("expected case-insensitive Lookup hit")
	}
	if entry.Name != "Qwen4 35B A3B" || entry.Family != "qwen4" || entry.ContextSize != 262144 || entry.OutputSize != 32768 {
		t.Fatalf("unexpected entry: %+v", entry)
	}

	suffixEntry, ok := src.MatchBySuffix("gemma-4-12b")
	if !ok || suffixEntry.Name != "Gemma 4 12B" {
		t.Fatalf("MatchBySuffix = %+v, %v; want Gemma 4 12B", suffixEntry, ok)
	}
}

func TestSourceFreshCacheSkipsFetch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(sampleModelsJSON))
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "models.json")
	src1 := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: cachePath,
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})
	if err := src1.Load(context.Background()); err != nil {
		t.Fatalf("first Load: %v", err)
	}

	src2 := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: cachePath,
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})
	if err := src2.Load(context.Background()); err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("HTTP hits = %d, want 1 (fresh cache should skip fetch)", hits.Load())
	}
	if entry, ok := src2.Lookup("google/gemma-4-12b"); !ok || entry.Name != "Gemma 4 12B" {
		t.Fatalf("Lookup from cache = %+v, %v", entry, ok)
	}
}

func TestSourceStaleCacheRevalidates(t *testing.T) {
	var phase atomic.Int32
	var sawIfNoneMatch atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch phase.Load() {
		case 0:
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(sampleModelsJSON))
		case 1:
			sawIfNoneMatch.Store(r.Header.Get("If-None-Match"))
			w.WriteHeader(http.StatusNotModified)
		default:
			w.Header().Set("ETag", `"v2"`)
			_, _ = w.Write([]byte(`{"google/gemma-4-12b":{"id":"google/gemma-4-12b","name":"Gemma 4 12B Updated","limit":{"context":262144}}}`))
		}
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "models.json")
	src := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: cachePath,
		TTL:       0,
		Logger:    discardLogger(),
	})

	if err := src.Load(context.Background()); err != nil {
		t.Fatalf("phase 0 Load: %v", err)
	}

	phase.Store(1)
	if err := src.Load(context.Background()); err != nil {
		t.Fatalf("phase 1 (304) Load: %v", err)
	}
	if got, _ := sawIfNoneMatch.Load().(string); got != `"v1"` {
		t.Fatalf("If-None-Match = %q, want %q", got, `"v1"`)
	}
	if entry, ok := src.Lookup("google/gemma-4-12b"); !ok || entry.Name != "Gemma 4 12B" {
		t.Fatalf("after 304 Lookup = %+v, %v", entry, ok)
	}

	phase.Store(2)
	if err := src.Load(context.Background()); err != nil {
		t.Fatalf("phase 2 (200) Load: %v", err)
	}
	if entry, ok := src.Lookup("google/gemma-4-12b"); !ok || entry.Name != "Gemma 4 12B Updated" || entry.ContextSize != 262144 {
		t.Fatalf("after 200 update Lookup = %+v, %v", entry, ok)
	}
}

func TestSourceCorruptCacheFallsBackToFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sampleModelsJSON))
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(cachePath, []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: cachePath,
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})
	if err := src.Load(context.Background()); err != nil {
		t.Fatalf("Load over corrupt cache: %v", err)
	}
	if entry, ok := src.Lookup("google/gemma-4-12b"); !ok || entry.Name != "Gemma 4 12B" {
		t.Fatalf("Lookup = %+v, %v", entry, ok)
	}

	// Subsequent load from rewritten cache succeeds without network.
	srv.Close()
	src2 := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: cachePath,
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})
	if err := src2.Load(context.Background()); err != nil {
		t.Fatalf("Load from rewritten cache: %v", err)
	}
}

func TestSourceOfflineWithoutCacheStaysEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	src := NewSource(SourceOptions{
		URL:       url,
		CachePath: filepath.Join(t.TempDir(), "missing.json"),
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})
	if err := src.Load(context.Background()); err == nil {
		t.Fatal("expected error when offline without cache")
	}
	if _, ok := src.Lookup("google/gemma-4-12b"); ok {
		t.Fatal("expected Lookup miss when empty")
	}
	if _, ok := src.MatchBySuffix("gemma-4-12b"); ok {
		t.Fatal("expected MatchBySuffix miss when empty")
	}
	// Second Load does not panic.
	if err := src.Load(context.Background()); err == nil {
		t.Fatal("expected error on second offline Load")
	}
}

func TestSourceMatchBySuffixTieBreaksSmallest(t *testing.T) {
	payload := `{
	  "zeta/shared-model": {"id": "zeta/shared-model", "name": "Zeta Model"},
	  "alpha/shared-model": {"id": "alpha/shared-model", "name": "Alpha Model"},
	  "beta/shared-model": {"id": "beta/shared-model", "name": "Beta Model"}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	src := NewSource(SourceOptions{
		URL:       srv.URL,
		CachePath: filepath.Join(t.TempDir(), "models.json"),
		TTL:       time.Hour,
		Logger:    discardLogger(),
	})
	if err := src.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	entry, ok := src.MatchBySuffix("shared-model")
	if !ok {
		t.Fatal("expected MatchBySuffix hit")
	}
	if entry.ID != "alpha/shared-model" {
		t.Fatalf("MatchBySuffix = %q, want alpha/shared-model", entry.ID)
	}
}
