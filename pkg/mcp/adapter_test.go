package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/tool"
)

func TestToolAdapterNamingDisambiguationAndSchemaNormalization(t *testing.T) {
	raw := []*sdkmcp.Tool{
		{Name: "get.issue", Description: "Dot form"},
		{Name: "get/issue", Description: "Slash form"},
		{Name: "no_schema"},
	}
	adapters := buildAdapters(nil, "github", raw, 10*time.Second, 1024)
	if len(adapters) != 3 {
		t.Fatalf("got %d adapters, want 3", len(adapters))
	}
	names := make(map[string]bool)
	for _, a := range adapters {
		info := a.Info()
		names[info.Function.Name] = true
		params, ok := info.Function.Parameters.(map[string]any)
		if !ok {
			t.Fatalf("Parameters for %s is %T, want map[string]any", info.Function.Name, info.Function.Parameters)
		}
		if params["type"] != "object" {
			t.Fatalf("Parameters.type for %s = %v, want object", info.Function.Name, params["type"])
		}
		if _, ok := params["properties"]; !ok {
			t.Fatalf("Parameters.properties missing for %s", info.Function.Name)
		}
	}
	if !names["mcp__github__get_issue"] || !names["mcp__github__get_issue_2"] || !names["mcp__github__no_schema"] {
		t.Fatalf("unexpected canonical names: %#v", names)
	}
}

func TestToolAdapterTimeoutTruncationSecurityAndFormats(t *testing.T) {
	maxBytes := 20
	cfg := config.MCPConfig{
		Servers: map[string]config.MCPServerConfig{
			"srv": {
				Command:        "fake",
				Timeout:        "50ms",
				MaxOutputBytes: &maxBytes,
			},
		},
	}

	conn := &fakeConnector{
		connectFn: func(_ context.Context, _ string, _ config.MCPServerConfig, _ func()) (Session, error) {
			return &fakeSession{
				listFn: func(context.Context) ([]*sdkmcp.Tool, error) {
					return []*sdkmcp.Tool{
						{Name: "slow"},
						{Name: "big"},
						{Name: "err_tool"},
						{Name: "rich"},
					}, nil
				},
				callFn: func(ctx context.Context, name string, _ map[string]any) (*sdkmcp.CallToolResult, error) {
					switch name {
					case "slow":
						<-ctx.Done()
						return nil, ctx.Err()
					case "big":
						return &sdkmcp.CallToolResult{
							Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: strings.Repeat("a", 100)}},
						}, nil
					case "err_tool":
						return &sdkmcp.CallToolResult{
							IsError: true,
							Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "boom"}},
						}, nil
					case "rich":
						return &sdkmcp.CallToolResult{
							Content: []sdkmcp.Content{
								&sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte("1234")},
								&sdkmcp.ResourceLink{Name: "doc", URI: "https://example.com/doc"},
							},
						}, nil
					default:
						return nil, errors.New("unexpected")
					}
				},
			}, nil
		},
	}

	mgr := NewManager(cfg, WithConnector(conn))
	defer mgr.Close()
	if err := mgr.Reconnect(context.Background(), "srv"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	byName := make(map[string]tool.Tool)
	for _, entry := range mgr.Tools() {
		byName[entry.Tool.Info().Function.Name] = entry.Tool
	}

	// 1. Per-call timeout
	if _, err := byName["mcp__srv__slow"].Use(context.Background(), `{}`); err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("slow tool error = %v, want context deadline exceeded", err)
	}

	// 2. Output truncation
	res, err := byName["mcp__srv__big"].Use(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("big tool error: %v", err)
	}
	if !strings.Contains(res.(tool.SuccessResponse).Message, "[truncated: output exceeded 20 bytes]") {
		t.Fatalf("expected truncation notice, got %q", res.(tool.SuccessResponse).Message)
	}

	// 3. IsError -> ErrorResponse
	if _, err := byName["mcp__srv__err_tool"].Use(context.Background(), `{}`); err == nil {
		t.Fatal("expected err_tool to return ErrorResponse")
	} else {
		var errResp tool.ErrorResponse
		if !errors.As(err, &errResp) || errResp.Message != "boom" {
			t.Fatalf("err_tool error = %#v, want ErrorResponse{Message: boom}", err)
		}
	}

	// 4. SecurityContext denial inside adapter
	deniedCtx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		AgentName: "restricted",
		Rules: []tool.PermissionRule{
			{Action: "mcp__srv__*", Resource: "*", Effect: tool.EffectDeny},
		},
	})
	if _, err := byName["mcp__srv__big"].Use(deniedCtx, `{}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("expected permission denial, got %v", err)
	}

	// 5. Rich content formatting (use a higher cap via formatCallToolResult directly)
	formatted := formatCallToolResult(&sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte("1234")},
			&sdkmcp.ResourceLink{Name: "doc", URI: "https://example.com/doc"},
			&sdkmcp.EmbeddedResource{Resource: &sdkmcp.ResourceContents{URI: "file:///a.txt", Text: "embedded text"}},
		},
	}, 4096)
	for _, want := range []string{"[image: image/png, 4 bytes]", "[resource_link: doc (https://example.com/doc)]", "embedded text"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatted = %q, missing %q", formatted, want)
		}
	}

	// 6. Describe formatting
	desc := byName["mcp__srv__big"].Describe(context.Background(), `{"repo":"owner/name","state":"open"}`)
	if !strings.Contains(desc, "MCP srv: big") || !strings.Contains(desc, "repo=owner/name") {
		t.Fatalf("Describe() = %q", desc)
	}
}

func TestEnvAndHeaderExpansionInMemory(t *testing.T) {
	t.Setenv("TEST_MCP_SECRET", "s3cr3t")
	rawEnv := map[string]string{"TOKEN": "prefix-${TEST_MCP_SECRET}"}
	env := buildSubprocessEnv(rawEnv)
	found := false
	for _, kv := range env {
		if kv == "TOKEN=prefix-s3cr3t" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected expanded TOKEN in subprocess env")
	}
	if rawEnv["TOKEN"] != "prefix-${TEST_MCP_SECRET}" {
		t.Fatal("rawEnv map was mutated")
	}

	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rawHeaders := map[string]string{"Authorization": "Bearer ${TEST_MCP_SECRET}"}
	client := newHeaderHTTPClient(rawHeaders)
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("HTTP Get: %v", err)
	}
	_ = resp.Body.Close()
	if gotHeader != "Bearer s3cr3t" {
		t.Fatalf("Authorization header = %q, want %q", gotHeader, "Bearer s3cr3t")
	}
	if rawHeaders["Authorization"] != "Bearer ${TEST_MCP_SECRET}" {
		t.Fatal("rawHeaders map was mutated")
	}
}

func TestFormatCallToolResultUTF8SafeTruncation(t *testing.T) {
	// Each CJK rune is 3 bytes ("你好世界" = 12 bytes). Slicing at 5 bytes would
	// split the second rune unless cut backtracks to a valid rune boundary (3 bytes).
	res := &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "你好世界"}},
	}
	out := formatCallToolResult(res, 5)
	if !utf8.ValidString(out) {
		t.Fatalf("truncated output is not valid UTF-8: %q", out)
	}
	if !strings.HasPrefix(out, "你\n... [truncated: output exceeded 5 bytes]") {
		t.Fatalf("unexpected UTF-8 truncated output: %q", out)
	}
}
