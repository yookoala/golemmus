package hub

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/mcp"
	"github.com/yookoala/golemmus/pkg/wire"
)

type hubFakeConnector struct {
	mu    sync.Mutex
	tools []*sdkmcp.Tool
}

func (c *hubFakeConnector) Connect(_ context.Context, _ string, _ config.MCPServerConfig, _ func()) (mcp.Session, error) {
	return &hubFakeSession{conn: c}, nil
}

type hubFakeSession struct {
	conn *hubFakeConnector
}

func (s *hubFakeSession) ListTools(context.Context) ([]*sdkmcp.Tool, error) {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	out := make([]*sdkmcp.Tool, len(s.conn.tools))
	copy(out, s.conn.tools)
	return out, nil
}

func (s *hubFakeSession) CallTool(_ context.Context, name string, _ map[string]any) (*sdkmcp.CallToolResult, error) {
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok:" + name}},
	}, nil
}

func (s *hubFakeSession) Close() error { return nil }

func TestHubMCPLifecycleAndRPC(t *testing.T) {
	conn := &hubFakeConnector{
		tools: []*sdkmcp.Tool{{Name: "t1", Description: "First tool"}},
	}
	mcpCfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"demo": {Command: "fake-demo"},
		},
	}
	mgr := mcp.NewManager(mcpCfg, mcp.WithConnector(conn))
	if err := mgr.Reconnect(context.Background(), "demo"); err != nil {
		t.Fatalf("initial reconnect: %v", err)
	}

	h, err := newSupervisedHub(supervisorConfig{
		WorkDir:    t.TempDir(),
		MCPManager: mgr,
	})
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}

	// 1. mcp.list returns connected server with 1 tool.
	res, errStr := h.handleMCPList()
	if errStr != "" {
		t.Fatalf("handleMCPList error: %s", errStr)
	}
	listRes, ok := res.(wire.MCPListResult)
	if !ok || len(listRes.Servers) != 1 || listRes.Servers[0].Name != "demo" || listRes.Servers[0].ToolCount != 1 {
		t.Fatalf("handleMCPList = %#v, want 1 demo server with 1 tool", res)
	}

	// 2. Add a second tool and invoke mcp.reconnect via handleMCPReconnect.
	conn.mu.Lock()
	conn.tools = append(conn.tools, &sdkmcp.Tool{Name: "t2", Description: "Second tool"})
	conn.mu.Unlock()

	params, _ := json.Marshal(wire.MCPReconnectParams{Server: "demo"})
	reRes, errStr := h.handleMCPReconnect(wire.Request{
		ID:     "1",
		Method: wire.MethodMCPReconnect,
		Params: params,
	})
	if errStr != "" {
		t.Fatalf("handleMCPReconnect error: %s", errStr)
	}
	recRes, ok := reRes.(wire.MCPReconnectResult)
	if !ok || len(recRes.Servers) != 1 || recRes.Servers[0].ToolCount != 2 {
		t.Fatalf("handleMCPReconnect = %#v, want ToolCount=2", reRes)
	}

	// 3. Hub.Close() cleanly shuts down the MCP manager.
	h.Close()
	snap := mgr.Snapshot()
	if len(snap) != 1 || snap[0].State != mcp.StateClosed {
		t.Fatalf("after Hub.Close(), manager snapshot = %#v, want state=closed", snap)
	}
}
