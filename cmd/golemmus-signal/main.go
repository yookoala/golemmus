// Command golemmus-signal runs a tiny, stateless, zero-knowledge WebSocket
// signaling relay for WebRTC SDP/ICE handshakes between browsers and
// golemmus-hub instances. It never sees hub tokens, prompts, or transcripts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

const (
	maxSignalMessageBytes = 64 * 1024 // 64 KiB cap
	maxClientsPerHub      = 64
	defaultListenAddr     = "127.0.0.1:8090"
)

type signalEnvelope struct {
	Type      string          `json:"type"`
	Role      string          `json:"role,omitempty"`
	HubID     string          `json:"hub_id,omitempty"`
	ClientID  string          `json:"client_id,omitempty"`
	SDP       string          `json:"sdp,omitempty"`
	Candidate json.RawMessage `json:"candidate,omitempty"`
	Error     string          `json:"error,omitempty"`
}

type peerConn struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
}

func (p *peerConn) sendJSON(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return p.conn.Write(wctx, websocket.MessageText, raw)
}

func (p *peerConn) close() {
	_ = p.conn.Close(websocket.StatusNormalClosure, "")
}

func (p *peerConn) closeNow() {
	_ = p.conn.CloseNow()
}

type hubRoom struct {
	hub     *peerConn
	clients map[string]*peerConn
}

type relayServer struct {
	logger         *slog.Logger
	originPatterns []string

	mu    sync.Mutex
	rooms map[string]*hubRoom
}

func newRelayServer(logger *slog.Logger, allowOrigins []string) *relayServer {
	if logger == nil {
		logger = slog.Default()
	}
	patterns := allowOrigins
	if len(patterns) == 0 {
		// Signaling is zero-knowledge (only SDP/ICE); browsers on any static
		// host (e.g. GitHub Pages) connect to the relay.
		patterns = []string{"*"}
	}
	return &relayServer{
		logger:         logger,
		originPatterns: patterns,
		rooms:          make(map[string]*hubRoom),
	}
}

func (s *relayServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	mux.HandleFunc("/ws", s.handleWS)
	return mux
}

func (s *relayServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: s.originPatterns,
	})
	if err != nil {
		s.logger.Debug("signal websocket accept failed", "remote", r.RemoteAddr, "error", err)
		return
	}
	conn.SetReadLimit(maxSignalMessageBytes)
	peer := &peerConn{conn: conn}
	defer peer.close()

	ctx := r.Context()
	initCtx, initCancel := context.WithTimeout(ctx, 10*time.Second)
	_, raw, err := conn.Read(initCtx)
	initCancel()
	if err != nil {
		return
	}

	var first signalEnvelope
	if err := json.Unmarshal(raw, &first); err != nil {
		_ = peer.sendJSON(ctx, signalEnvelope{Type: "error", Error: "invalid signaling JSON"})
		return
	}

	hubID := strings.TrimSpace(first.HubID)
	if hubID == "" || len(hubID) > 128 {
		_ = peer.sendJSON(ctx, signalEnvelope{Type: "error", Error: "invalid hub_id"})
		return
	}

	switch first.Type {
	case "register":
		s.serveHub(ctx, hubID, peer)
	case "join":
		s.serveClient(ctx, hubID, peer)
	default:
		_ = peer.sendJSON(ctx, signalEnvelope{Type: "error", Error: "first message must be register or join"})
	}
}

func (s *relayServer) serveHub(ctx context.Context, hubID string, peer *peerConn) {
	s.mu.Lock()
	var replaced *peerConn
	room, exists := s.rooms[hubID]
	if !exists {
		room = &hubRoom{hub: peer, clients: make(map[string]*peerConn)}
		s.rooms[hubID] = room
	} else {
		replaced = room.hub
		room.hub = peer
	}
	s.mu.Unlock()

	if replaced != nil {
		replaced.closeNow()
	}

	defer func() {
		s.mu.Lock()
		if cur, ok := s.rooms[hubID]; ok && cur.hub == peer {
			for _, c := range cur.clients {
				go c.closeNow()
			}
			delete(s.rooms, hubID)
		}
		s.mu.Unlock()
	}()

	if err := peer.sendJSON(ctx, signalEnvelope{Type: "registered", HubID: hubID}); err != nil {
		return
	}

	limiter := rate.NewLimiter(rate.Limit(50), 100)
	for {
		_, raw, err := peer.conn.Read(ctx)
		if err != nil {
			return
		}
		if !limiter.Allow() {
			continue
		}
		var msg signalEnvelope
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Type != "answer" && msg.Type != "ice" && msg.Type != "error" {
			continue
		}
		clientID := strings.TrimSpace(msg.ClientID)
		if clientID == "" {
			continue
		}
		s.mu.Lock()
		var target *peerConn
		if cur, ok := s.rooms[hubID]; ok && cur.hub == peer {
			target = cur.clients[clientID]
		}
		s.mu.Unlock()
		if target == nil {
			continue
		}
		forwarded := signalEnvelope{
			Type:      msg.Type,
			HubID:     hubID,
			ClientID:  clientID,
			SDP:       msg.SDP,
			Candidate: msg.Candidate,
			Error:     msg.Error,
		}
		_ = target.sendJSON(ctx, forwarded)
	}
}

func (s *relayServer) serveClient(ctx context.Context, hubID string, peer *peerConn) {
	clientID := uuid.NewString()

	s.mu.Lock()
	room, ok := s.rooms[hubID]
	if !ok || room.hub == nil {
		s.mu.Unlock()
		_ = peer.sendJSON(ctx, signalEnvelope{Type: "error", Error: "hub not connected"})
		return
	}
	if len(room.clients) >= maxClientsPerHub {
		s.mu.Unlock()
		_ = peer.sendJSON(ctx, signalEnvelope{Type: "error", Error: "hub signaling capacity reached"})
		return
	}
	room.clients[clientID] = peer
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		var hubPeer *peerConn
		if cur, exists := s.rooms[hubID]; exists {
			delete(cur.clients, clientID)
			hubPeer = cur.hub
		}
		s.mu.Unlock()
		if hubPeer != nil {
			_ = hubPeer.sendJSON(context.Background(), signalEnvelope{
				Type:     "peer_left",
				HubID:    hubID,
				ClientID: clientID,
			})
		}
	}()

	if err := peer.sendJSON(ctx, signalEnvelope{
		Type:     "joined",
		HubID:    hubID,
		ClientID: clientID,
	}); err != nil {
		return
	}

	limiter := rate.NewLimiter(rate.Limit(30), 60)
	for {
		_, raw, err := peer.conn.Read(ctx)
		if err != nil {
			return
		}
		if !limiter.Allow() {
			continue
		}
		var msg signalEnvelope
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Type != "offer" && msg.Type != "ice" {
			continue
		}
		s.mu.Lock()
		var hubPeer *peerConn
		if cur, exists := s.rooms[hubID]; exists {
			hubPeer = cur.hub
		}
		s.mu.Unlock()
		if hubPeer == nil {
			_ = peer.sendJSON(ctx, signalEnvelope{Type: "error", Error: "hub disconnected"})
			return
		}
		forwarded := signalEnvelope{
			Type:      msg.Type,
			HubID:     hubID,
			ClientID:  clientID,
			SDP:       msg.SDP,
			Candidate: msg.Candidate,
		}
		_ = hubPeer.sendJSON(ctx, forwarded)
	}
}

func main() {
	var (
		listenAddr   string
		allowOrigins string
	)
	flag.StringVar(&listenAddr, "listen", defaultListenAddr, "HTTP listen address for signaling relay")
	flag.StringVar(&allowOrigins, "allow-origin", "", "Comma-separated allowed WebSocket origin patterns (empty allows *)")
	flag.Parse()

	var origins []string
	for _, p := range strings.Split(allowOrigins, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}

	logger := slog.Default()
	relay := newRelayServer(logger, origins)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen %s: %v\n", listenAddr, err)
		os.Exit(1)
	}
	srv := &http.Server{
		Handler:           relay.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	logger.Info("golemmus-signal listening", "addr", ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "serve error: %v\n", err)
		os.Exit(1)
	}
}
