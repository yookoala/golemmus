package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

type capturedChatRequest struct {
	SystemPrompt string
	ToolNames    []string
}

func extractChatRequest(r *http.Request) (capturedChatRequest, error) {
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return capturedChatRequest{}, err
	}
	var out capturedChatRequest
	for _, msg := range body.Messages {
		if msg.Role == "system" {
			if s, ok := msg.Content.(string); ok {
				out.SystemPrompt = s
			}
			break
		}
	}
	for _, t := range body.Tools {
		out.ToolNames = append(out.ToolNames, t.Function.Name)
	}
	return out, nil
}

func runSingleTurn(t *testing.T, ctx context.Context, a *Agent, prompt string) {
	t.Helper()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() { defer close(done); a.Run() }()
	defer func() {
		_ = a.Exit()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("agent failed to stop")
		}
	}()
	if err := a.Send(&Request{Content: prompt}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn && event.End {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for turn completion")
		}
	}
}

func TestLazyLoadingEndToEndBM25AndRegex(t *testing.T) {
	var mu sync.Mutex
	var captured []capturedChatRequest
	turn := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := extractChatRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = append(captured, req)
		turn++
		step := turn
		mu.Unlock()

		switch step {
		case 1:
			writeTestCompletion(w, map[string]any{
				"tool_calls": []map[string]any{
					{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "tool_search",
							"arguments": `{"query":"git status diff","limit":1}`,
						},
					},
				},
			}, "tool_calls")
		case 2:
			writeTestCompletion(w, map[string]any{
				"tool_calls": []map[string]any{
					{
						"id":   "call_2",
						"type": "function",
						"function": map[string]any{
							"name":      "tool_search",
							"arguments": `{"query":"^subagent_spawn$","mode":"regex"}`,
						},
					},
				},
			}, "tool_calls")
		default:
			writeTestCompletion(w, map[string]any{"content": "All discovered."}, "stop")
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := NewAgent(
		WithContext(ctx),
		WithAppConfig(&config.Config{
			DefaultProvider: "test",
			Providers: map[string]provider.ProviderConfig{
				"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
			},
			Tools: config.ToolsConfig{
				LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways},
			},
		}),
	)

	runSingleTurn(t, ctx, a, "Discover git and subagent_spawn")

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("captured %d generations, want 3", len(captured))
	}

	wantGen1 := []string{"bash", "edit_file", "glob_search", "grep", "read", "tool_search", "write_file"}
	if !reflect.DeepEqual(captured[0].ToolNames, wantGen1) {
		t.Fatalf("gen1 tools = %v, want %v", captured[0].ToolNames, wantGen1)
	}
	wantGen2 := append(append([]string(nil), wantGen1...), "git")
	if !reflect.DeepEqual(captured[1].ToolNames, wantGen2) {
		t.Fatalf("gen2 tools = %v, want %v", captured[1].ToolNames, wantGen2)
	}
	wantGen3 := append(append([]string(nil), wantGen2...), "subagent_spawn")
	if !reflect.DeepEqual(captured[2].ToolNames, wantGen3) {
		t.Fatalf("gen3 tools = %v, want %v", captured[2].ToolNames, wantGen3)
	}

	// Verify static <available_deferred_tools> index is present and never mutates across generations.
	if !strings.Contains(captured[0].SystemPrompt, "<available_deferred_tools>") ||
		!strings.Contains(captured[0].SystemPrompt, "git") ||
		!strings.Contains(captured[0].SystemPrompt, "subagent_spawn") {
		t.Fatalf("gen1 system prompt missing <available_deferred_tools>: %s", captured[0].SystemPrompt)
	}
	if captured[0].SystemPrompt != captured[1].SystemPrompt || captured[1].SystemPrompt != captured[2].SystemPrompt {
		t.Fatal("system prompt mutated across generations, breaking KV-cache prefix stability")
	}
}

func TestLazyLoadingAutoModeThresholds(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	t.Run("unknown context below auto_min_tools stays off", func(t *testing.T) {
		var gotTools []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, _ := extractChatRequest(r)
			gotTools = req.ToolNames
			writeTestCompletion(w, map[string]any{"content": "ok"}, "stop")
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a := NewAgent(
			WithContext(ctx),
			WithAppConfig(&config.Config{
				DefaultProvider: "test",
				Providers:       map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"}},
				Tools: config.ToolsConfig{
					LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAuto, AutoMinTools: intPtr(100)},
				},
			}),
		)
		runSingleTurn(t, ctx, a, "hi")
		for _, name := range gotTools {
			if name == tool.ToolSearchName {
				t.Fatalf("tool_search should be omitted when below auto_min_tools: %v", gotTools)
			}
		}
		foundGit := false
		for _, name := range gotTools {
			if name == "git" {
				foundGit = true
			}
		}
		if !foundGit {
			t.Fatalf("git should be eagerly loaded when auto mode stays off: %v", gotTools)
		}
	})

	t.Run("unknown context at or above auto_min_tools activates", func(t *testing.T) {
		var gotReq capturedChatRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotReq, _ = extractChatRequest(r)
			writeTestCompletion(w, map[string]any{"content": "ok"}, "stop")
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a := NewAgent(
			WithContext(ctx),
			WithAppConfig(&config.Config{
				DefaultProvider: "test",
				Providers:       map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"}},
				Tools: config.ToolsConfig{
					LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAuto, AutoMinTools: intPtr(5)},
				},
			}),
		)
		runSingleTurn(t, ctx, a, "hi")
		want := []string{"bash", "edit_file", "glob_search", "grep", "read", "tool_search", "write_file"}
		if !reflect.DeepEqual(gotReq.ToolNames, want) {
			t.Fatalf("auto active tools = %v, want %v", gotReq.ToolNames, want)
		}
		if !strings.Contains(gotReq.SystemPrompt, "<available_deferred_tools>") {
			t.Fatalf("expected <available_deferred_tools> in system prompt when auto mode activates")
		}
	})

	t.Run("known context size uses token threshold percentage", func(t *testing.T) {
		var gotTools []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, _ := extractChatRequest(r)
			gotTools = req.ToolNames
			writeTestCompletion(w, map[string]any{"content": "ok"}, "stop")
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a := NewAgent(
			WithContext(ctx),
			WithAppConfig(&config.Config{
				DefaultProvider: "test",
				Providers:       map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"}},
				Tools: config.ToolsConfig{
					LazyLoad: config.LazyLoadConfig{
						Mode:                 config.LazyLoadModeAuto,
						AutoThresholdPercent: intPtr(10),
						AutoMinTools:         intPtr(100),
					},
				},
			}),
			WithTokenEstimator(func(_ []session.Message, tools []llms.Tool) int {
				return len(tools) * 100 // 19 * 100 = 1900 tokens >= 10% of 10000
			}),
		)
		a.modelRegistry.contextSizeMu.Lock()
		a.modelRegistry.contextSizeCache["test\x00test"] = cachedContextSize{contextSize: 10000, turnsRemaining: 5}
		a.modelRegistry.contextSizeMu.Unlock()

		runSingleTurn(t, ctx, a, "hi")
		want := []string{"bash", "edit_file", "glob_search", "grep", "read", "tool_search", "write_file"}
		if !reflect.DeepEqual(gotTools, want) {
			t.Fatalf("context-threshold auto active tools = %v, want %v", gotTools, want)
		}
	})
}

func TestLazyLoadingOffMode(t *testing.T) {
	a := NewAgent(WithAppConfig(&config.Config{
		Tools: config.ToolsConfig{
			LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeOff},
		},
	}))
	if a.tools.LazyLoading() {
		t.Fatal("expected lazy loading to be off")
	}
	if strings.Contains(a.spec.ComposedSystemPrompt(), "<available_deferred_tools>") {
		t.Fatal("system prompt should not contain <available_deferred_tools> when mode=off")
	}
	for _, info := range a.tools.InfoForContext(context.Background()) {
		if info.Function != nil && info.Function.Name == tool.ToolSearchName {
			t.Fatal("tool_search should not be exposed when mode=off")
		}
	}
}

func TestLazyLoadingSecurityProfileIsolation(t *testing.T) {
	a := NewAgent(WithAppConfig(&config.Config{
		Tools: config.ToolsConfig{
			LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways},
		},
	}))
	if err := a.ApplyAgentProfile(&AgentProfile{
		Name: "readonly",
		Permissions: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "read", Resource: "**", Effect: tool.EffectAllow},
		},
	}); err != nil {
		t.Fatal(err)
	}

	prompt := a.spec.ComposedSystemPrompt()
	if !strings.Contains(prompt, "<available_deferred_tools>") || !strings.Contains(prompt, "find") {
		t.Fatalf("readonly prompt missing permitted deferred tools: %s", prompt)
	}
	for _, forbidden := range []string{"git", "bash_inspect", "subagent_spawn", "delete_file"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("readonly prompt leaked forbidden tool %q: %s", forbidden, prompt)
		}
	}

	ctx := tool.WithSecurityContext(context.Background(), a.spec.SecurityContext())
	raw, err := a.tools.Use(ctx, tool.ToolSearchName, `{"query":"select:git,find"}`)
	if err != nil {
		t.Fatalf("tool_search failed: %v", err)
	}
	var res tool.ToolSearchResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Loaded) != 1 || res.Loaded[0].Name != "find" {
		t.Fatalf("expected only find loaded, got %+v", res.Loaded)
	}
	if len(res.NotFound) != 1 || res.NotFound[0] != "git" {
		t.Fatalf("expected git in not_found, got %+v", res.NotFound)
	}
	if a.tools.IsLoaded("git") || !a.tools.IsLoaded("find") {
		t.Fatalf("unexpected registry loaded state: %v", a.tools.LoadedTools())
	}
}

func TestLazyLoadingSubagentIsolation(t *testing.T) {
	parent := NewAgent(WithAppConfig(&config.Config{
		Tools: config.ToolsConfig{
			LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways},
		},
	}))
	parent.tools.Activate(context.Background(), "git")
	if !parent.tools.IsLoaded("git") {
		t.Fatal("expected parent to have git activated")
	}

	childTools := cloneSubagentTools(parent.tools)
	if childTools.IsLoaded("git") {
		t.Fatal("subagent registry must start with a fresh activation set")
	}
	meta, ok := childTools.Meta("git")
	if !ok || !meta.Deferred {
		t.Fatalf("subagent registry did not preserve git deferred metadata: %+v, ok=%v", meta, ok)
	}
	if _, hasSearch := childTools.Get(tool.ToolSearchName); hasSearch {
		t.Fatal("cloneSubagentTools should not copy parent's bound tool_search instance")
	}
}

func TestLazyLoadingRestoreHistoryRehydratesDeferredTools(t *testing.T) {
	cfg := &config.Config{
		Tools: config.ToolsConfig{
			LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways},
		},
	}
	orig := NewAgent(WithAppConfig(cfg))
	orig.InitializeHistory()
	orig.sess.Append(session.Message{
		Role: session.RoleAssistant,
		Parts: []session.Part{
			session.ToolCallPart{ID: "c1", Type: "function", Name: "git", Arguments: `{"args":"status"}`},
			session.ToolCallPart{ID: "c2", Type: "function", Name: tool.ToolSearchName, Arguments: `{"query":"find"}`},
		},
	})
	orig.sess.Append(session.Message{
		Role: session.RoleTool,
		Parts: []session.Part{
			session.ToolResultPart{ToolCallID: "c1", Name: "git", Content: `{"status":"success"}`},
			session.ToolResultPart{ToolCallID: "c2", Name: tool.ToolSearchName, Content: `{"query":"find","mode":"bm25","loaded":[{"name":"find"}]}`},
		},
	})
	encoded, err := orig.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}

	restored := NewAgent(WithAppConfig(cfg))
	if err := restored.RestoreHistory(encoded); err != nil {
		t.Fatalf("RestoreHistory: %v", err)
	}
	if !restored.tools.IsLoaded("git") || !restored.tools.IsLoaded("find") {
		t.Fatalf("expected git and find to be rehydrated, got loaded=%v", restored.tools.LoadedTools())
	}

	// Restricted profile must NOT rehydrate denied tools.
	restricted := NewAgent(WithAppConfig(cfg))
	if err := restricted.ApplyAgentProfile(&AgentProfile{
		Name: "readonly",
		Permissions: []tool.PermissionRule{
			{Action: "*", Resource: "*", Effect: tool.EffectDeny},
			{Action: "read", Resource: "**", Effect: tool.EffectAllow},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := restricted.RestoreHistory(encoded); err != nil {
		t.Fatalf("RestoreHistory restricted: %v", err)
	}
	if restricted.tools.IsLoaded("git") {
		t.Fatal("denied tool git must not be rehydrated on RestoreHistory")
	}
	if !restricted.tools.IsLoaded("find") {
		t.Fatal("permitted tool find should be rehydrated on RestoreHistory")
	}
}
