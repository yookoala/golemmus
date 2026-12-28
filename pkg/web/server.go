// Package web serves the Golemmus Web UI static assets, the /healthz probe,
// and the /ws WebSocket-to-hub stream bridge.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultListenAddr is the loopback-only HTTP address used when --http is omitted.
const DefaultListenAddr = "127.0.0.1:8080"

// StreamHandler processes an accepted WebSocket stream (e.g. hub.Daemon.ServeStream
// or a thin gateway proxy).
type StreamHandler func(rw io.ReadWriteCloser)

// Config configures a web Server.
type Config struct {
	ListenAddr    string
	AllowOrigins  []string
	StaticDir     string
	StreamHandler StreamHandler
	Logger        *slog.Logger
	// OnReady, when non-nil, is invoked once the TCP listener is bound and
	// before HTTP serving begins.
	OnReady func(addr net.Addr)
}

// Server hosts static UI assets, /healthz, and the /ws WebSocket bridge.
type Server struct {
	cfg            Config
	logger         *slog.Logger
	originPatterns []string
	staticFS       fs.FS
	mux            *http.ServeMux
}

// NewServer constructs a Server from cfg. StreamHandler must be non-nil.
func NewServer(cfg Config) (*Server, error) {
	if cfg.StreamHandler == nil {
		return nil, errors.New("web server requires a StreamHandler")
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = DefaultListenAddr
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	var staticFS fs.FS
	if strings.TrimSpace(cfg.StaticDir) != "" {
		info, err := os.Stat(cfg.StaticDir)
		if err != nil {
			return nil, fmt.Errorf("stat static dir %q: %w", cfg.StaticDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("static dir %q is not a directory", cfg.StaticDir)
		}
		staticFS = os.DirFS(cfg.StaticDir)
	} else {
		staticFS = embeddedStaticFS()
	}

	s := &Server{
		cfg:            cfg,
		logger:         logger,
		originPatterns: buildOriginPatterns(cfg.AllowOrigins),
		staticFS:       staticFS,
		mux:            http.NewServeMux(),
	}
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/ws", s.handleWS)
	s.mux.Handle("/", s.staticHandler())
	return s, nil
}

// Handler returns the HTTP handler serving /, /ws, and /healthz.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// ListenAndServe binds cfg.ListenAddr and serves HTTP/WebSocket traffic until
// ctx is cancelled. It logs a warning if bound to a non-loopback address
// without TLS.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if !IsLoopbackListenAddr(s.cfg.ListenAddr) {
		s.logger.Warn("web server listening on non-loopback address without TLS; use a TLS reverse proxy or SSH tunnel on untrusted networks",
			"addr", s.cfg.ListenAddr)
	}
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen web server on %s: %w", s.cfg.ListenAddr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves HTTP/WebSocket traffic on ln until ctx is cancelled, then
// gracefully shuts down the HTTP server.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	httpSrv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	if s.cfg.OnReady != nil {
		s.cfg.OnReady(ln.Addr())
	}

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("web server listening", "addr", ln.Addr().String())
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		return <-errCh
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	payload := struct {
		Status          string `json:"status"`
		ProtocolVersion int    `json:"protocol_version"`
	}{
		Status:          "ok",
		ProtocolVersion: wire.ProtocolVersion,
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: s.originPatterns,
	})
	if err != nil {
		s.logger.Warn("websocket accept rejected",
			"origin", r.Header.Get("Origin"),
			"host", r.Host,
			"remote", r.RemoteAddr,
			"error", err)
		return
	}
	stream := NewWSStream(r.Context(), conn)
	defer stream.Close()
	s.cfg.StreamHandler(stream)
}

func (s *Server) staticHandler() http.Handler {
	fileServer := http.FileServer(http.FS(s.staticFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := path.Clean("/" + r.URL.Path)
		rel := strings.TrimPrefix(clean, "/")
		if rel == "" {
			fileServer.ServeHTTP(w, r)
			return
		}
		if _, err := fs.Stat(s.staticFS, rel); err == nil {
			fileServer.ServeHTTP(w, r)
			return
		}
		// SPA fallback: serve index.html for extensionless routes.
		if !strings.Contains(path.Base(clean), ".") {
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			fileServer.ServeHTTP(w, r2)
			return
		}
		http.NotFound(w, r)
	})
}

// IsLoopbackListenAddr reports whether addr binds strictly to a loopback host
// (127.0.0.1, ::1, localhost, or any loopback IP).
func IsLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// buildOriginPatterns constructs coder/websocket OriginPatterns.
// Same-origin is always allowed by coder/websocket; we additionally allow
// loopback origins (localhost / 127.0.0.1 / [::1]) plus any caller-specified
// --allow-origin values.
func buildOriginPatterns(allowOrigins []string) []string {
	patterns := []string{
		"localhost",
		"localhost:*",
		"127.0.0.1",
		"127.0.0.1:*",
		"[::1]",
		"[::1]:*",
	}
	for _, raw := range allowOrigins {
		p := normalizeOriginPattern(raw)
		if p != "" {
			patterns = append(patterns, p)
		}
	}
	return patterns
}

func normalizeOriginPattern(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return strings.TrimSuffix(trimmed, "/")
}
