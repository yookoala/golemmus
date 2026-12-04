package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/wire"
)

// titleTestServer answers the two provider calls a supervised hub turn makes:
// the agent's own streaming generation (SSE, like every other hub test mock)
// and the hub-side title summarizer, which is a plain (non-streaming) chat
// completion and therefore needs a JSON body.
func titleTestServer(t *testing.T, title string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		if payload.Stream {
			writeExecutorCompletion(writer, map[string]any{"content": "hub turn answer"}, "stop")
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"role": "assistant", "content": title},
				"finish_reason": "stop",
			}},
		})
		_, _ = writer.Write(encoded)
	}))
}

func listConversationTitles(t *testing.T, client *rawWireClient) []wire.SessionRuntimeInfo {
	t.Helper()
	frame := mustRPC(t, client, "titles-list", wire.MethodSessionsList, wire.SessionsListParams{})
	var sessions []wire.SessionRuntimeInfo
	if err := json.Unmarshal(frame.Result, &sessions); err != nil {
		t.Fatalf("decode sessions_list: %v", err)
	}
	return sessions
}

// TestHubSideTitleSummarizer pins the hub-side title generation: once the
// runtime's first turn finalizes, the hub summarizes with the daemon config's
// default provider and the generated title lands on the conversation row, so
// sessions_list summaries carry it.
func TestHubSideTitleSummarizer(t *testing.T) {
	server := titleTestServer(t, "quarterly report summary")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := dialRawHub(t, h)
	mustRPC(t, client, "sum-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})
	mustRPC(t, client, "sum-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "draft the quarterly report", TurnID: "sum-turn"},
	})

	var title string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, session := range listConversationTitles(t, client) {
			if session.Directory == directory {
				title = session.Title
			}
		}
		if title != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if title != "quarterly report summary" {
		t.Fatalf("conversation row title = %q, want the hub-generated title from the default provider", title)
	}

	// The summarizer runs once: the row keeps the title it was given and a
	// later turn does not rename the session.
	mustRPC(t, client, "sum-send-again", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "second turn on the same session", TurnID: "sum-turn-2"},
	})
	time.Sleep(200 * time.Millisecond)
	for _, session := range listConversationTitles(t, client) {
		if session.Directory == directory && session.Title != "quarterly report summary" {
			t.Fatalf("row title changed to %q after a later turn, want the first title kept", session.Title)
		}
	}
}

// TestHubSideTitleSummarizerFailureKeepsRowTitle pins the failure rule: a
// provider that answers something unusable leaves the row title exactly where
// it was (empty here), with the turn itself unaffected.
func TestHubSideTitleSummarizerFailureKeepsRowTitle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		if payload.Stream {
			writeExecutorCompletion(writer, map[string]any{"content": "hub turn answer"}, "stop")
			return
		}
		http.Error(writer, "provider unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := dialRawHub(t, h)
	mustRPC(t, client, "fail-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})
	mustRPC(t, client, "fail-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "an untitled conversation", TurnID: "fail-turn"},
	})

	// The turn finalized (the row exists with its transcript), yet the title
	// stays unset because the summarizer failed.
	deadline := time.Now().Add(10 * time.Second)
	var rows []wire.SessionRuntimeInfo
	for time.Now().Before(deadline) {
		rows = listConversationTitles(t, client)
		if len(rows) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(rows) == 0 {
		t.Fatal("the failed summarizer also lost the conversation row")
	}
	time.Sleep(200 * time.Millisecond)
	for _, session := range listConversationTitles(t, client) {
		if session.Directory == directory && session.Title != "" {
			t.Fatalf("failed summarizer wrote title %q, want the row title left as-is", session.Title)
		}
	}
}

// titleRequestRecord is one non-streaming (summarizer) completion request the
// mock provider saw.
type titleRequestRecord struct {
	Model  string
	System string
}

// TestHubSideTitleSummarizerUsesConversationModelWithoutDefaultProvider pins
// the reported bug: with no default_provider in the daemon config the hub-side
// summarizer was nil, so the first turn finalized yet the row title — and
// therefore the TUI's tab, which shows the raw first-prompt fallback until a
// hub title lands — stayed the unprocessed prompt forever. The conversation's
// own model (restored here from the last model choice) must summarize instead,
// and the summarizer request must carry the no-more-than-10-words spec.
func TestHubSideTitleSummarizerUsesConversationModelWithoutDefaultProvider(t *testing.T) {
	var mu sync.Mutex
	var records []titleRequestRecord
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Stream   bool   `json:"stream"`
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		if payload.Stream {
			writeExecutorCompletion(writer, map[string]any{"content": "hub turn answer"}, "stop")
			return
		}
		system := ""
		for _, message := range payload.Messages {
			if message.Role == "system" {
				system = message.Content
			}
		}
		mu.Lock()
		records = append(records, titleRequestRecord{Model: payload.Model, System: system})
		mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"role": "assistant", "content": "conversation model title"},
				"finish_reason": "stop",
			}},
		})
		_, _ = writer.Write(encoded)
	}))
	defer server.Close()

	database := openTestDatabase(t)
	if err := database.RecordChoice("model", "chat-model", "test"); err != nil {
		t.Fatalf("record model choice: %v", err)
	}
	directory := testSessionDirectory(t)
	appConfig := &config.Config{Providers: map[string]provider.ProviderConfig{
		"test": {BaseURL: server.URL, APIKey: "dummy", Model: "default-model", Models: []string{"default-model", "chat-model"}},
	}}
	h, err := newSupervisedHub(supervisorConfig{AppConfig: appConfig, DB: database, WorkDir: directory})
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := dialRawHub(t, h)
	mustRPC(t, client, "conv-model-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})
	mustRPC(t, client, "conv-model-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "first prompt of the conversation", TurnID: "conv-model-turn"},
	})

	// The row appears at session creation; the title must follow from the
	// conversation's own model even though the config carries no
	// default_provider.
	var title string
	deadline := time.Now().Add(10 * time.Second)
	for title == "" && time.Now().Before(deadline) {
		for _, session := range listConversationTitles(t, client) {
			if session.Directory == directory {
				title = session.Title
			}
		}
		if title == "" {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if title != "conversation model title" {
		t.Fatalf("conversation row title = %q, want the title summarized by the conversation's own model with no default_provider configured", title)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 1 || records[0].Model != "chat-model" {
		t.Fatalf("summarizer requests = %+v, want exactly one from the conversation model chat-model", records)
	}
	if !strings.Contains(records[0].System, "10 words") {
		t.Fatalf("summarizer system prompt = %q, want the no-more-than-10-words spec", records[0].System)
	}
}
