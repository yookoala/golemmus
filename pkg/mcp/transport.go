package mcp

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yookoala/golemmus/pkg/config"
)

const maxListToolsPages = 100

// Session abstracts an active MCP client session over any transport.
type Session interface {
	ListTools(ctx context.Context) ([]*sdkmcp.Tool, error)
	CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error)
	Close() error
}

// Connector establishes an MCP Session for a configured server.
type Connector interface {
	Connect(ctx context.Context, name string, cfg config.MCPServerConfig, onToolsChanged func()) (Session, error)
}

// SDKSession wraps a *sdkmcp.ClientSession to implement Session.
type SDKSession struct {
	cs *sdkmcp.ClientSession
}

// NewSDKSession wraps an official MCP SDK ClientSession.
func NewSDKSession(cs *sdkmcp.ClientSession) Session {
	return &SDKSession{cs: cs}
}

func (s *SDKSession) ListTools(ctx context.Context) ([]*sdkmcp.Tool, error) {
	if s == nil || s.cs == nil {
		return nil, fmt.Errorf("MCP session is nil")
	}
	var all []*sdkmcp.Tool
	var cursor string
	for page := 0; page < maxListToolsPages; page++ {
		params := &sdkmcp.ListToolsParams{Cursor: cursor}
		res, err := s.cs.ListTools(ctx, params)
		if err != nil {
			return nil, err
		}
		if res == nil {
			break
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

func (s *SDKSession) CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	if s == nil || s.cs == nil {
		return nil, fmt.Errorf("MCP session is nil")
	}
	if args == nil {
		args = map[string]any{}
	}
	return s.cs.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
}

func (s *SDKSession) Close() error {
	if s == nil || s.cs == nil {
		return nil
	}
	return s.cs.Close()
}

// SDKConnector implements Connector using github.com/modelcontextprotocol/go-sdk/mcp.
type SDKConnector struct {
	Logger *slog.Logger
}

func (c *SDKConnector) logger() *slog.Logger {
	if c != nil && c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

func (c *SDKConnector) Connect(ctx context.Context, name string, cfg config.MCPServerConfig, onToolsChanged func()) (Session, error) {
	opts := &sdkmcp.ClientOptions{
		Capabilities: &sdkmcp.ClientCapabilities{},
	}
	if onToolsChanged != nil {
		opts.ToolListChangedHandler = func(_ context.Context, _ *sdkmcp.ToolListChangedRequest) {
			onToolsChanged()
		}
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{
		Name:    "golemmus",
		Version: "1.0.0",
	}, opts)

	transportKind := cfg.EffectiveTransport()
	switch transportKind {
	case config.MCPTransportStdio:
		cmd := exec.Command(cfg.Command, cfg.Args...)
		if cwd := strings.TrimSpace(cfg.Cwd); cwd != "" {
			cmd.Dir = cwd
		}
		cmd.Env = buildSubprocessEnv(cfg.Env)
		cmd.Stderr = newStderrLogWriter(c.logger(), name)
		t := &sdkmcp.CommandTransport{Command: cmd}
		cs, err := client.Connect(ctx, t, nil)
		if err != nil {
			return nil, fmt.Errorf("stdio connect: %w", err)
		}
		return NewSDKSession(cs), nil

	case config.MCPTransportHTTP:
		httpClient := newHeaderHTTPClient(cfg.Headers)
		t := &sdkmcp.StreamableClientTransport{
			Endpoint:   strings.TrimSpace(cfg.URL),
			HTTPClient: httpClient,
		}
		cs, err := client.Connect(ctx, t, nil)
		if err == nil {
			return NewSDKSession(cs), nil
		}
		// If transport was auto-inferred (not explicitly pinned to "http"),
		// attempt SSE fallback for legacy MCP servers.
		if strings.TrimSpace(cfg.Transport) == "" {
			sseTransport := &sdkmcp.SSEClientTransport{
				Endpoint:   strings.TrimSpace(cfg.URL),
				HTTPClient: httpClient,
			}
			if sseCS, sseErr := client.Connect(ctx, sseTransport, nil); sseErr == nil {
				return NewSDKSession(sseCS), nil
			}
		}
		return nil, fmt.Errorf("http connect: %w", err)

	case config.MCPTransportSSE:
		httpClient := newHeaderHTTPClient(cfg.Headers)
		t := &sdkmcp.SSEClientTransport{
			Endpoint:   strings.TrimSpace(cfg.URL),
			HTTPClient: httpClient,
		}
		cs, err := client.Connect(ctx, t, nil)
		if err != nil {
			return nil, fmt.Errorf("sse connect: %w", err)
		}
		return NewSDKSession(cs), nil

	default:
		return nil, fmt.Errorf("unsupported MCP transport %q", transportKind)
	}
}

// buildSubprocessEnv overlays expanded cfg.Env onto os.Environ() without
// mutating the config map or logging secret values.
func buildSubprocessEnv(extra map[string]string) []string {
	base := os.Environ()
	if len(extra) == 0 {
		return base
	}
	merged := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]int, len(base))
	for _, kv := range base {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			seen[kv[:idx]] = len(merged)
		}
		merged = append(merged, kv)
	}
	for k, v := range extra {
		expanded := os.ExpandEnv(v)
		entry := k + "=" + expanded
		if pos, ok := seen[k]; ok {
			merged[pos] = entry
		} else {
			seen[k] = len(merged)
			merged = append(merged, entry)
		}
	}
	return merged
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range rt.headers {
		if clone.Header.Get(k) == "" {
			clone.Header.Set(k, v)
		}
	}
	return rt.base.RoundTrip(clone)
}

func newHeaderHTTPClient(rawHeaders map[string]string) *http.Client {
	if len(rawHeaders) == 0 {
		return &http.Client{}
	}
	expanded := make(map[string]string, len(rawHeaders))
	for k, v := range rawHeaders {
		expanded[k] = os.ExpandEnv(v)
	}
	return &http.Client{
		Transport: &headerRoundTripper{
			base:    http.DefaultTransport,
			headers: expanded,
		},
	}
}

// stderrLogWriter captures subprocess stderr line-by-line into slog without
// ever writing to stdout/TUI and caps buffered line length.
type stderrLogWriter struct {
	mu     sync.Mutex
	logger *slog.Logger
	server string
	buf    bytes.Buffer
}

const maxStderrLineBytes = 4096

func newStderrLogWriter(logger *slog.Logger, server string) *stderrLogWriter {
	return &stderrLogWriter{logger: logger, server: server}
}

func (w *stderrLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx < 0 {
			if w.buf.Len() < maxStderrLineBytes {
				remain := maxStderrLineBytes - w.buf.Len()
				if len(p) > remain {
					w.buf.Write(p[:remain])
				} else {
					w.buf.Write(p)
				}
			}
			break
		}
		chunk := p[:idx]
		if w.buf.Len() < maxStderrLineBytes {
			remain := maxStderrLineBytes - w.buf.Len()
			if len(chunk) > remain {
				w.buf.Write(chunk[:remain])
			} else {
				w.buf.Write(chunk)
			}
		}
		line := strings.TrimSpace(w.buf.String())
		w.buf.Reset()
		if line != "" && w.logger != nil {
			w.logger.Debug("mcp server stderr", "server", w.server, "line", line)
		}
		p = p[idx+1:]
	}
	return total, nil
}
