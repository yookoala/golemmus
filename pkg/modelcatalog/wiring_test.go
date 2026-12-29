package modelcatalog

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewResolverFromConfigNilAndDisabled(t *testing.T) {
	r, err := NewResolverFromConfig(nil, discardLogger())
	if err != nil || r != nil {
		t.Fatalf("nil config = (%v, %v), want (nil, nil)", r, err)
	}

	disabled := false
	cfg := &config.Config{
		Catalog: config.CatalogConfig{Enabled: &disabled},
	}
	r, err = NewResolverFromConfig(cfg, discardLogger())
	if err != nil || r != nil {
		t.Fatalf("disabled config = (%v, %v), want (nil, nil)", r, err)
	}
}

func TestNewResolverFromConfigLoadsAsynchronously(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sampleModelsJSON))
	}))
	defer srv.Close()

	cfg, err := config.LoadBytes([]byte(`providers: {}
catalog:
  url: ` + srv.URL + `
  refresh: 1h
  matches:
    - model: "unsloth/Qwen4-35B-A3B-GGUF:*"
      ref: unsloth/qwen4-35b-a3b
`))
	if err != nil {
		t.Fatalf("LoadBytes: %v", err)
	}

	cachePath := filepath.Join(t.TempDir(), "models.json")
	resolver, err := NewResolverFromConfig(cfg, discardLogger(), SourceOptions{CachePath: cachePath})
	if err != nil || resolver == nil {
		t.Fatalf("NewResolverFromConfig = (%v, %v)", resolver, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res := resolver.Resolve("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
		if res.DisplayName == "Qwen4 35B A3B" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for async catalog load to populate resolver")
}

func TestNewResolverFromConfigDeadServerWarnsAndDegrades(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	cfg := &config.Config{
		Catalog: config.CatalogConfig{URL: deadURL},
	}
	cachePath := filepath.Join(t.TempDir(), "missing.json")
	resolver, err := NewResolverFromConfig(cfg, logger, SourceOptions{CachePath: cachePath})
	if err != nil || resolver == nil {
		t.Fatalf("NewResolverFromConfig(dead server) = (%v, %v), want non-nil resolver", resolver, err)
	}

	// Best-effort resolution still yields raw ID + auto-tags immediately.
	res := resolver.Resolve("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
	if res.DisplayName != "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS" || res.Tags["quant"] != "UD_IQ3_XXS" {
		t.Fatalf("degraded Resolve = %+v", res)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logBuf.String(), "background model catalog load failed") {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected warn log on dead server, got %q", logBuf.String())
}
