package hub

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
)

func TestSupervisorBuildsModelResolverFromAppConfig(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
		  "unsloth/qwen4-35b-a3b": {
		    "id": "unsloth/qwen4-35b-a3b",
		    "name": "Qwen4 35B A3B",
		    "family": "qwen4",
		    "limit": {"context": 262144}
		  }
		}`))
	}))
	defer srv.Close()

	appCfg, err := config.LoadBytes([]byte(`providers: {}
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

	sup := newSupervisor(supervisorConfig{
		AppConfig: appCfg,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if sup.modelResolver == nil {
		t.Fatal("expected supervisor to build modelResolver from AppConfig")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res := sup.modelResolver.Resolve("local", nil, "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS")
		if res.DisplayName == "Qwen4 35B A3B" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for supervisor modelResolver to resolve catalog entry")
}

func TestSupervisorInjectedModelResolverIsUsed(t *testing.T) {
	injected := modelcatalog.NewResolver(nil, nil, true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sup := newSupervisor(supervisorConfig{
		AppConfig:     &config.Config{},
		ModelResolver: injected,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if sup.modelResolver != injected {
		t.Fatalf("supervisor replaced injected ModelResolver: got %p, want %p", sup.modelResolver, injected)
	}
}
