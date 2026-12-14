package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubModelInfoRPC(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"role":"model","default_generation_settings":{"n_ctx":262144},"model_path":"/models/test.gguf","total_slots":2}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	cfg := &config.Config{
		DefaultProvider: "llama",
		Providers: map[string]provider.ProviderConfig{
			"llama": {
				Name:    "Local Llama",
				Type:    "llama-server",
				BaseURL: upstream.URL,
				Model:   "llama-test",
			},
		},
	}

	ag := agent.NewAgent(agent.WithAppConfig(cfg))
	go ag.Run()
	rt, err := NewRuntimeWithPersistence(ag, database, directory)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	ctrl := dialRawHub(t, h)
	defer ctrl.conn.Close()

	// Unattached connection returns an error.
	if unattached := rawCall(t, ctrl, wire.MethodModelInfo, wire.ModelInfoParams{ProviderKey: "llama", ModelID: "llama-test"}); unattached.Error == "" {
		t.Fatal("expected unattached model_info to return error")
	}

	if attachResp := rawCall(t, ctrl, wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()}); attachResp.Error != "" {
		t.Fatalf("controller attach: %s", attachResp.Error)
	}

	resp := rawCall(t, ctrl, wire.MethodModelInfo, wire.ModelInfoParams{ProviderKey: "llama", ModelID: "llama-test"})
	if resp.Error != "" {
		t.Fatalf("model_info error: %s", resp.Error)
	}
	var res wire.ModelInfoResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal model_info result: %v", err)
	}
	if res.Details.Error != "" || res.Details.ContextSize != 262144 || res.Details.ProviderType != "llama-server" {
		t.Fatalf("unexpected model_info details: %+v", res.Details)
	}
}
