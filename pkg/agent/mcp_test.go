package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/mcp"
	"github.com/yookoala/golemmus/pkg/tool"
)

type testMCPConnector struct {
	mu      sync.Mutex
	tools   map[string][]*sdkmcp.Tool
	onChg   map[string]func()
	callRes string
}

func (c *testMCPConnector) Connect(_ context.Context, name string, _ config.MCPServerConfig, onToolsChanged func()) (mcp.Session, error) {
	c.mu.Lock()
	if c.onChg == nil {
		c.onChg = make(map[string]func())
	}
	c.onChg[name] = onToolsChanged
	c.mu.Unlock()
	return &testMCPSession{conn: c, server: name}, nil
}

type testMCPSession struct {
	conn   *testMCPConnector
	server string
}

func (s *testMCPSession) ListTools(context.Context) ([]*sdkmcp.Tool, error) {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	src := s.conn.tools[s.server]
	out := make([]*sdkmcp.Tool, len(src))
	copy(out, src)
	return out, nil
}

func (s *testMCPSession) CallTool(_ context.Context, name string, _ map[string]any) (*sdkmcp.CallToolResult, error) {
	msg := s.conn.callRes
	if msg == "" {
		msg = s.server + ":" + name
	}
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: msg}},
	}, nil
}

func (s *testMCPSession) Close() error { return nil }

func TestAgentMCPDefaultDeferralAlwaysLoadSearchAndSecurity(t *testing.T) {
	conn := &testMCPConnector{
		tools: map[string][]*sdkmcp.Tool{
			"github": {
				{Name: "list_issues", Description: "List repository issues from GitHub"},
				{Name: "create_pr", Description: "Create a GitHub pull request"},
			},
			"docs": {
				{Name: "search_docs", Description: "Search internal documentation"},
			},
		},
	}

	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"github": {Command: "fake-gh"},
			"docs":   {Command: "fake-docs", AlwaysLoad: true},
		},
	}
	mgr := mcp.NewManager(mcpCfg, mcp.WithConnector(conn))
	defer mgr.Close()
	if err := mgr.Reconnect(context.Background(), "all"); err != nil {
		t.Fatalf("Reconnect all: %v", err)
	}

	appCfg := &config.Config{
		Tools: config.ToolsConfig{
			LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways},
		},
		MCP: mcpCfg,
	}
	a := NewAgent(WithAppConfig(appCfg), WithMCPManager(mgr))
	ctx := context.Background()

	// 1. Default deferral vs per-server always_load: true.
	metaGH, ok := a.tools.Meta("mcp__github__list_issues")
	if !ok || !metaGH.Deferred || metaGH.Source != "mcp:github" {
		t.Fatalf("github tool meta = %#v (ok=%v), want deferred=true source=mcp:github", metaGH, ok)
	}
	metaDocs, ok := a.tools.Meta("mcp__docs__search_docs")
	if !ok || metaDocs.Deferred || metaDocs.Source != "mcp:docs" {
		t.Fatalf("docs tool meta = %#v (ok=%v), want deferred=false source=mcp:docs", metaDocs, ok)
	}

	// Eager tools include mcp__docs__search_docs, NOT mcp__github__list_issues.
	activeNames := make(map[string]bool)
	for _, info := range a.tools.InfoForContext(ctx) {
		activeNames[info.Function.Name] = true
	}
	if !activeNames["mcp__docs__search_docs"] {
		t.Fatal("expected always_load mcp__docs__search_docs in eager InfoForContext")
	}
	if activeNames["mcp__github__list_issues"] {
		t.Fatal("expected deferred mcp__github__list_issues NOT in initial InfoForContext")
	}

	// 2. tool_search discovery: BM25, regex, and select:
	out, err := a.tools.Use(ctx, tool.ToolSearchName, `{"query":"github issues"}`)
	if err != nil {
		t.Fatalf("BM25 tool_search failed: %v", err)
	}
	if !strings.Contains(out, "mcp__github__list_issues") {
		t.Fatalf("BM25 output = %q, expected mcp__github__list_issues", out)
	}
	if !a.tools.IsLoaded("mcp__github__list_issues") {
		t.Fatal("BM25 search should activate mcp__github__list_issues")
	}

	out, err = a.tools.Use(ctx, tool.ToolSearchName, `{"query":"create_pr","algorithm":"regex"}`)
	if err != nil {
		t.Fatalf("regex tool_search failed: %v", err)
	}
	if !strings.Contains(out, "mcp__github__create_pr") {
		t.Fatalf("regex output = %q, expected mcp__github__create_pr", out)
	}

	// 3. Direct select: on a fresh agent.
	a2 := NewAgent(WithAppConfig(appCfg), WithMCPManager(mgr))
	out, err = a2.tools.Use(ctx, tool.ToolSearchName, `{"query":"select:mcp__github__list_issues"}`)
	if err != nil {
		t.Fatalf("select tool_search failed: %v", err)
	}
	if !strings.Contains(out, "mcp__github__list_issues") || !a2.tools.IsLoaded("mcp__github__list_issues") {
		t.Fatalf("select: failed to activate mcp__github__list_issues: %q", out)
	}

	// 4. CanUseTool denial: denied MCP tools never appear in tool_search or InfoForContext.
	deniedCtx := tool.WithSecurityContext(ctx, &tool.SecurityContext{
		AgentName: "no-mcp",
		Rules: []tool.PermissionRule{
			{Action: "mcp", Resource: "*", Effect: tool.EffectDeny},
		},
	})
	for _, info := range a2.tools.InfoForContext(deniedCtx) {
		if strings.HasPrefix(info.Function.Name, "mcp__") {
			t.Fatalf("denied MCP tool %q leaked into InfoForContext", info.Function.Name)
		}
	}
	for _, name := range a2.tools.DeferredNamesForContext(deniedCtx) {
		if strings.HasPrefix(name, "mcp__") {
			t.Fatalf("denied MCP tool %q leaked into DeferredNamesForContext", name)
		}
	}
	if _, err := a2.tools.Use(deniedCtx, "mcp__github__list_issues", `{}`); err == nil {
		t.Fatal("expected direct invocation of denied MCP tool to fail")
	}

	// 5. Subagent inheritance via cloneSubagentTools.
	childTools := cloneSubagentTools(a.tools)
	childMeta, ok := childTools.Meta("mcp__github__list_issues")
	if !ok || !childMeta.Deferred || childMeta.Source != "mcp:github" {
		t.Fatalf("subagent inherited meta = %#v (ok=%v), want deferred=true source=mcp:github", childMeta, ok)
	}
	if _, err := childTools.Use(deniedCtx, "mcp__github__list_issues", `{}`); err == nil {
		t.Fatal("expected subagent denied MCP tool call to fail")
	}
}

func TestAgentSyncMCPToolsPreservesKVPrefixStability(t *testing.T) {
	conn := &testMCPConnector{
		tools: map[string][]*sdkmcp.Tool{
			"github": {
				{Name: "list_issues", Description: "List issues"},
			},
		},
	}
	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"github": {Command: "fake-gh"},
		},
	}
	mgr := mcp.NewManager(mcpCfg, mcp.WithConnector(conn))
	defer mgr.Close()
	if err := mgr.Reconnect(context.Background(), "github"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	a := NewAgent(
		WithAppConfig(&config.Config{
			Tools: config.ToolsConfig{LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways}},
			MCP:   mcpCfg,
		}),
		WithMCPManager(mgr),
	)
	ctx := context.Background()

	// Activate git and mcp__github__list_issues.
	a.tools.Activate(ctx, "git", "mcp__github__list_issues")
	before := a.tools.InfoForContext(ctx)
	beforeNames := make([]string, len(before))
	for i, info := range before {
		beforeNames[i] = info.Function.Name
	}

	// Mid-session sync adds a new deferred tool on github.
	conn.mu.Lock()
	conn.tools["github"] = append(conn.tools["github"], &sdkmcp.Tool{
		Name:        "get_pr",
		Description: "Get PR details",
	})
	conn.mu.Unlock()
	if err := mgr.Reconnect(ctx, "github"); err != nil {
		t.Fatalf("Reconnect after adding tool: %v", err)
	}
	a.SyncMCPTools()

	after := a.tools.InfoForContext(ctx)
	afterNames := make([]string, len(after))
	for i, info := range after {
		afterNames[i] = info.Function.Name
	}

	if len(beforeNames) != len(afterNames) {
		t.Fatalf("KV-cache prefix changed on adding deferred MCP tool:\nbefore=%v\nafter=%v", beforeNames, afterNames)
	}
	for i := range beforeNames {
		if beforeNames[i] != afterNames[i] {
			t.Fatalf("InfoForContext[%d] changed from %q to %q", i, beforeNames[i], afterNames[i])
		}
	}
	if _, ok := a.tools.Get("mcp__github__get_pr"); !ok {
		t.Fatal("expected newly synced mcp__github__get_pr to be registered")
	}
	// Verify calling the newly synced tool works.
	raw, err := a.tools.Use(ctx, "mcp__github__get_pr", `{}`)
	if err != nil {
		t.Fatalf("calling synced MCP tool failed: %v", err)
	}
	var resp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil || resp.Status != "success" || resp.Message != "github:get_pr" {
		t.Fatalf("unexpected tool output: %q (err=%v)", raw, err)
	}
}

func TestAgentMCPCommandListAndReconnect(t *testing.T) {
	conn := &testMCPConnector{
		tools: map[string][]*sdkmcp.Tool{
			"github": {{Name: "list_issues", Description: "List issues"}},
		},
	}
	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"github": {Command: "fake-gh"},
		},
	}
	mgr := mcp.NewManager(mcpCfg, mcp.WithConnector(conn))
	defer mgr.Close()
	if err := mgr.Reconnect(context.Background(), "github"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	a := NewAgent(
		WithAppConfig(&config.Config{MCP: mcpCfg}),
		WithMCPManager(mgr),
	)
	events, unsub := a.Subscribe()
	defer unsub()
	nextCmdEvent := func() *Event {
		for ev := range events {
			if ev != nil && ev.Kind == EventKindCommand {
				return ev
			}
		}
		return nil
	}

	// /mcp list
	a.commands.Dispatch(&Request{
		ID:      "req-list",
		Command: &UserCommand{Name: CommandMCP, Arguments: []string{"list"}},
	})
	ev1 := nextCmdEvent()
	if ev1 == nil || ev1.Command == nil || ev1.Command.Status != CommandStatusSucceeded {
		t.Fatalf("expected succeeded /mcp list event, got %#v", ev1)
	}
	if !strings.Contains(ev1.Command.Message, "github") || !strings.Contains(ev1.Command.Message, "deferred") {
		t.Fatalf("unexpected /mcp list output: %q", ev1.Command.Message)
	}

	// Add a tool and run /mcp reconnect github
	conn.mu.Lock()
	conn.tools["github"] = append(conn.tools["github"], &sdkmcp.Tool{Name: "get_issue"})
	conn.mu.Unlock()

	a.commands.Dispatch(&Request{
		ID:      "req-reconnect",
		Command: &UserCommand{Name: CommandMCP, Arguments: []string{"reconnect", "github"}},
	})
	ev2 := nextCmdEvent()
	if ev2 == nil || ev2.Command == nil || ev2.Command.Status != CommandStatusSucceeded {
		t.Fatalf("expected succeeded /mcp reconnect event, got %#v", ev2)
	}
	if !strings.Contains(ev2.Command.Message, "Reconnected MCP (github)") {
		t.Fatalf("unexpected /mcp reconnect output: %q", ev2.Command.Message)
	}
	if _, ok := a.tools.Get("mcp__github__get_issue"); !ok {
		t.Fatal("expected /mcp reconnect to sync newly added tool into agent registry")
	}
}

func TestAgentSyncMCPToolsRemovalPreservesActivatedSiblings(t *testing.T) {
	conn := &testMCPConnector{
		tools: map[string][]*sdkmcp.Tool{
			"github": {
				{Name: "list_issues", Description: "List issues"},
				{Name: "delete_repo", Description: "Delete repo"},
			},
		},
	}
	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"github": {Command: "fake-gh"},
		},
	}
	mgr := mcp.NewManager(mcpCfg, mcp.WithConnector(conn))
	defer mgr.Close()
	if err := mgr.Reconnect(context.Background(), "github"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	a := NewAgent(
		WithAppConfig(&config.Config{
			Tools: config.ToolsConfig{LazyLoad: config.LazyLoadConfig{Mode: config.LazyLoadModeAlways}},
			MCP:   mcpCfg,
		}),
		WithMCPManager(mgr),
	)
	ctx := context.Background()

	// Activate sibling mcp__github__list_issues, git, and mcp__github__delete_repo.
	a.tools.Activate(ctx, "mcp__github__list_issues", "git", "mcp__github__delete_repo")

	// Server removes delete_repo while keeping list_issues.
	conn.mu.Lock()
	conn.tools["github"] = []*sdkmcp.Tool{
		{Name: "list_issues", Description: "List issues"},
	}
	conn.mu.Unlock()
	if err := mgr.Reconnect(ctx, "github"); err != nil {
		t.Fatalf("Reconnect after removing tool: %v", err)
	}
	a.SyncMCPTools()

	// delete_repo must be gone, while list_issues and git remain activated in exact order.
	if _, ok := a.tools.Get("mcp__github__delete_repo"); ok {
		t.Fatal("removed tool mcp__github__delete_repo should be unregistered")
	}
	loaded := a.tools.LoadedTools()
	if len(loaded) != 2 || loaded[0] != "mcp__github__list_issues" || loaded[1] != "git" {
		t.Fatalf("LoadedTools() = %v, want [mcp__github__list_issues git]", loaded)
	}
	foundSibling := false
	for _, info := range a.tools.InfoForContext(ctx) {
		if info.Function.Name == "mcp__github__list_issues" {
			foundSibling = true
			break
		}
	}
	if !foundSibling {
		t.Fatal("expected activated sibling mcp__github__list_issues to remain in InfoForContext")
	}
}
