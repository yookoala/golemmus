package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yookoala/golemmus/pkg/config"
)

type fakeSession struct {
	listFn  func(ctx context.Context) ([]*sdkmcp.Tool, error)
	callFn  func(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error)
	closeFn func() error
	closed  atomic.Bool
}

func (f *fakeSession) ListTools(ctx context.Context) ([]*sdkmcp.Tool, error) {
	if f.listFn != nil {
		return f.listFn(ctx)
	}
	return nil, nil
}

func (f *fakeSession) CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	if f.callFn != nil {
		return f.callFn(ctx, name, args)
	}
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok"}},
	}, nil
}

func (f *fakeSession) Close() error {
	f.closed.Store(true)
	if f.closeFn != nil {
		return f.closeFn()
	}
	return nil
}

type fakeConnector struct {
	connectFn func(ctx context.Context, name string, cfg config.MCPServerConfig, onToolsChanged func()) (Session, error)
}

func (f *fakeConnector) Connect(ctx context.Context, name string, cfg config.MCPServerConfig, onToolsChanged func()) (Session, error) {
	return f.connectFn(ctx, name, cfg, onToolsChanged)
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestManagerFaultIsolationAndNonBlockingStart(t *testing.T) {
	disabled := false
	cfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"good": {Command: "good-cmd"},
			"bad":  {Command: "bad-cmd"},
			"off":  {Command: "off-cmd", Enabled: &disabled},
		},
	}

	conn := &fakeConnector{
		connectFn: func(ctx context.Context, name string, _ config.MCPServerConfig, _ func()) (Session, error) {
			if name == "bad" {
				return nil, errors.New("connection refused")
			}
			return &fakeSession{
				listFn: func(context.Context) ([]*sdkmcp.Tool, error) {
					return []*sdkmcp.Tool{{Name: "ping", Description: "Ping service"}}, nil
				},
			}, nil
		},
	}

	mgr := NewManager(cfg, WithConnector(conn))
	defer mgr.Close()

	start := time.Now()
	mgr.Start(context.Background())
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Start blocked for %v", elapsed)
	}

	waitForCondition(t, 2*time.Second, func() bool {
		snap := mgr.Snapshot()
		if len(snap) != 3 {
			return false
		}
		byName := make(map[string]ServerStatus, len(snap))
		for _, s := range snap {
			byName[s.Name] = s
		}
		return byName["good"].State == StateConnected &&
			byName["good"].ToolCount == 1 &&
			byName["bad"].State == StateFailed &&
			byName["off"].State == StateDisabled
	}, "good connected, bad failed, off disabled")

	tools := mgr.Tools()
	if len(tools) != 1 || tools[0].Tool.Info().Function.Name != "mcp__good__ping" {
		t.Fatalf("Tools() = %#v, want single mcp__good__ping", tools)
	}
}

func TestManagerNoStaleGenerationOverwrite(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"gh": {Command: "gh-mcp"},
		},
	}

	gen1Started := make(chan struct{})
	releaseGen1 := make(chan struct{})
	var attempt atomic.Int32

	conn := &fakeConnector{
		connectFn: func(ctx context.Context, name string, _ config.MCPServerConfig, _ func()) (Session, error) {
			n := attempt.Add(1)
			if n == 1 {
				return &fakeSession{
					listFn: func(context.Context) ([]*sdkmcp.Tool, error) {
						close(gen1Started)
						<-releaseGen1
						return []*sdkmcp.Tool{{Name: "stale_tool"}}, nil
					},
				}, nil
			}
			return &fakeSession{
				listFn: func(context.Context) ([]*sdkmcp.Tool, error) {
					return []*sdkmcp.Tool{{Name: "fresh_tool"}}, nil
				},
			}, nil
		},
	}

	mgr := NewManager(cfg, WithConnector(conn))
	defer mgr.Close()
	mgr.Start(context.Background())

	<-gen1Started

	// Reconnect advances generation to 2 and populates fresh_tool.
	if err := mgr.Reconnect(context.Background(), "gh"); err != nil {
		t.Fatalf("Reconnect failed: %v", err)
	}

	// Now release stale gen 1 ListTools response; it must be discarded.
	close(releaseGen1)
	time.Sleep(50 * time.Millisecond)

	tools := mgr.Tools()
	if len(tools) != 1 || tools[0].Tool.Info().Function.Name != "mcp__gh__fresh_tool" {
		t.Fatalf("stale generation overwrote tools: got %#v", tools)
	}
}

func TestManagerToolsListChangedAndClose(t *testing.T) {
	cfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"dyn": {Command: "dyn-mcp"},
		},
	}

	var (
		mu          sync.Mutex
		toolList    = []*sdkmcp.Tool{{Name: "t1"}}
		triggerFn   func()
		inFlightHit = make(chan struct{})
	)
	sess := &fakeSession{
		listFn: func(context.Context) ([]*sdkmcp.Tool, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]*sdkmcp.Tool, len(toolList))
			copy(out, toolList)
			return out, nil
		},
		callFn: func(ctx context.Context, _ string, _ map[string]any) (*sdkmcp.CallToolResult, error) {
			close(inFlightHit)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	conn := &fakeConnector{
		connectFn: func(_ context.Context, _ string, _ config.MCPServerConfig, onChanged func()) (Session, error) {
			mu.Lock()
			triggerFn = onChanged
			mu.Unlock()
			return sess, nil
		},
	}

	mgr := NewManager(cfg, WithConnector(conn))
	var changedCount atomic.Int32
	mgr.OnToolsChanged(func() { changedCount.Add(1) })
	mgr.Start(context.Background())

	waitForCondition(t, 2*time.Second, func() bool {
		return len(mgr.Tools()) == 1
	}, "initial tool discovered")

	// Update server tool list and fire tools/list_changed notification.
	mu.Lock()
	toolList = []*sdkmcp.Tool{{Name: "t1"}, {Name: "t2"}}
	cb := triggerFn
	mu.Unlock()
	cb()

	waitForCondition(t, 2*time.Second, func() bool {
		return len(mgr.Tools()) == 2
	}, "updated tools after list_changed")

	// Launch an in-flight call and verify Close() cancels it cleanly.
	callErrCh := make(chan error, 1)
	go func() {
		_, err := mgr.CallTool(context.Background(), "dyn", "t1", nil)
		callErrCh <- err
	}()
	<-inFlightHit

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if !sess.closed.Load() {
		t.Fatal("expected underlying session to be closed")
	}

	select {
	case err := <-callErrCh:
		if err == nil {
			t.Fatal("expected in-flight call to fail on manager Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight call did not terminate after Close()")
	}

	// Post-close calls and reconnects must be rejected.
	if _, err := mgr.CallTool(context.Background(), "dyn", "t1", nil); err == nil {
		t.Fatal("expected CallTool after Close to fail")
	}
	if err := mgr.Reconnect(context.Background(), "dyn"); err == nil {
		t.Fatal("expected Reconnect after Close to fail")
	}
}

func TestManagerWithInProcessSDKServer(t *testing.T) {
	ctx := context.Background()

	server := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "test-mcp-server",
		Version: "0.1.0",
	}, nil)

	type echoArgs struct {
		Text string `json:"text"`
	}
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "echo",
		Description: "Echoes back the input text",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, args echoArgs) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{
				&sdkmcp.TextContent{Text: fmt.Sprintf("echo: %s", args.Text)},
			},
		}, nil, nil
	})

	var (
		serverSessionsMu sync.Mutex
		serverSessions   []*sdkmcp.ServerSession
	)
	conn := &fakeConnector{
		connectFn: func(connectCtx context.Context, _ string, _ config.MCPServerConfig, onChanged func()) (Session, error) {
			clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
			ss, err := server.Connect(ctx, serverTransport, nil)
			if err != nil {
				return nil, err
			}
			serverSessionsMu.Lock()
			serverSessions = append(serverSessions, ss)
			serverSessionsMu.Unlock()

			client := sdkmcp.NewClient(&sdkmcp.Implementation{
				Name:    "golemmus-test",
				Version: "1.0.0",
			}, &sdkmcp.ClientOptions{
				Capabilities: &sdkmcp.ClientCapabilities{},
				ToolListChangedHandler: func(_ context.Context, _ *sdkmcp.ToolListChangedRequest) {
					if onChanged != nil {
						onChanged()
					}
				},
			})
			cs, err := client.Connect(connectCtx, clientTransport, nil)
			if err != nil {
				_ = ss.Close()
				return nil, err
			}
			return NewSDKSession(cs), nil
		},
	}

	mgr := NewManager(config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"mem": {Command: "in-memory"},
		},
	}, WithConnector(conn))
	defer func() {
		_ = mgr.Close()
		serverSessionsMu.Lock()
		for _, ss := range serverSessions {
			_ = ss.Close()
		}
		serverSessionsMu.Unlock()
	}()

	mgr.Start(ctx)
	waitForCondition(t, 3*time.Second, func() bool {
		return len(mgr.Tools()) == 1
	}, "in-process SDK server tool discovery")

	tools := mgr.Tools()
	adapter := tools[0].Tool
	if adapter.Info().Function.Name != "mcp__mem__echo" {
		t.Fatalf("tool name = %q, want mcp__mem__echo", adapter.Info().Function.Name)
	}

	out, err := adapter.Use(ctx, `{"text":"hello mcp"}`)
	if err != nil {
		t.Fatalf("adapter.Use failed: %v", err)
	}
	if fmt.Sprint(out) != "echo: hello mcp" {
		t.Fatalf("adapter.Use output = %q, want %q", fmt.Sprint(out), "echo: hello mcp")
	}

	// Dynamically add a second tool to the SDK server and verify tools/list_changed syncs it!
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "ping",
		Description: "Responds pong",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "pong"}},
		}, nil, nil
	})

	waitForCondition(t, 3*time.Second, func() bool {
		return len(mgr.Tools()) == 2
	}, "second tool discovered via tools/list_changed")
}

func TestManagerCloseRacesWithOnChangedAndReconnect(t *testing.T) {
	for iter := 0; iter < 25; iter++ {
		cfg := config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"s1": {Command: "fake1"},
				"s2": {Command: "fake2"},
			},
		}

		var (
			mu        sync.Mutex
			callbacks []func()
		)
		conn := &fakeConnector{
			connectFn: func(ctx context.Context, name string, _ config.MCPServerConfig, onChanged func()) (Session, error) {
				mu.Lock()
				callbacks = append(callbacks, onChanged)
				mu.Unlock()
				return &fakeSession{
					listFn: func(context.Context) ([]*sdkmcp.Tool, error) {
						return []*sdkmcp.Tool{{Name: name + "_tool"}}, nil
					},
				}, nil
			},
		}

		mgr := NewManager(cfg, WithConnector(conn))
		mgr.Start(context.Background())

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				mu.Lock()
				cbs := append([]func(){}, callbacks...)
				mu.Unlock()
				for _, cb := range cbs {
					if cb != nil {
						cb()
					}
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				_ = mgr.Reconnect(context.Background(), "all")
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(iter%3) * time.Millisecond)
			_ = mgr.Close()
		}()
		wg.Wait()
	}
}
