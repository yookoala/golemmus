package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultSTUNURL is the default public STUN server used when no ICE servers
// are explicitly configured in hub.webrtc.ice_servers.
const DefaultSTUNURL = "stun:stun.l.google.com:19302"

// SignalMessage is the zero-knowledge JSON envelope exchanged over the
// WebSocket signaling relay (never carrying hub tokens or transcripts).
type SignalMessage struct {
	Type      string                   `json:"type"`
	Role      string                   `json:"role,omitempty"`
	HubID     string                   `json:"hub_id,omitempty"`
	ClientID  string                   `json:"client_id,omitempty"`
	SDP       string                   `json:"sdp,omitempty"`
	Candidate *webrtc.ICECandidateInit `json:"candidate,omitempty"`
	Error     string                   `json:"error,omitempty"`
}

// DefaultWebRTCCertPath is the persistent ECDSA DTLS identity PEM file (0600).
func DefaultWebRTCCertPath() string {
	return filepath.Join(hub.HubDir(), "webrtc-cert.pem")
}

// DefaultHubIDPath is the persisted hub UUID file (0600).
func DefaultHubIDPath() string {
	return filepath.Join(hub.HubDir(), "hub-id")
}

// EnsureHubID returns the persisted hub UUID at path, generating and saving a
// new UUID (0600) if it does not exist yet.
func EnsureHubID(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil {
		id := strings.TrimSpace(string(data))
		if id != "" {
			return id, nil
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read hub id file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", fmt.Errorf("create hub id dir: %w", err)
	}
	id := uuid.NewString()
	if err := os.WriteFile(path, append([]byte(id), '\n'), 0600); err != nil {
		return "", fmt.Errorf("write hub id file: %w", err)
	}
	_ = os.Chmod(path, 0600)
	return id, nil
}

// EnsureWebRTCCertificate loads a persistent ECDSA P-256 DTLS keypair +
// certificate from path, or generates and writes one with 0600 permissions so
// the hub's SHA-256 DTLS fingerprint remains stable across restarts.
func EnsureWebRTCCertificate(path string) (*webrtc.Certificate, string, error) {
	if data, err := os.ReadFile(path); err == nil {
		cert, fp, parseErr := parseWebRTCCertPEM(data)
		if parseErr == nil {
			return cert, fp, nil
		}
		return nil, "", fmt.Errorf("parse existing webrtc cert %s: %w", path, parseErr)
	} else if !os.IsNotExist(err) {
		return nil, "", fmt.Errorf("read webrtc cert %s: %w", path, err)
	}

	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("generate ECDSA key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, "", fmt.Errorf("generate cert serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &privKey.PublicKey, privKey)
	if err != nil {
		return nil, "", fmt.Errorf("create self-signed cert: %w", err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return nil, "", fmt.Errorf("marshal ECDSA key: %w", err)
	}

	var pemBuf []byte
	pemBuf = append(pemBuf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})...)
	pemBuf = append(pemBuf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})...)

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, "", fmt.Errorf("create webrtc cert dir: %w", err)
	}
	if err := os.WriteFile(path, pemBuf, 0600); err != nil {
		return nil, "", fmt.Errorf("write webrtc cert %s: %w", path, err)
	}
	_ = os.Chmod(path, 0600)

	x509Cert, err := x509.ParseCertificate(derBytes)
	if err != nil {
		return nil, "", fmt.Errorf("parse generated cert: %w", err)
	}
	cert := webrtc.CertificateFromX509(privKey, x509Cert)
	return &cert, formatSHA256Fingerprint(derBytes), nil
}

func parseWebRTCCertPEM(data []byte) (*webrtc.Certificate, string, error) {
	var (
		privKey  *ecdsa.PrivateKey
		x509Cert *x509.Certificate
	)
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		switch block.Type {
		case "EC PRIVATE KEY":
			k, err := x509.ParseECPrivateKey(block.Bytes)
			if err != nil {
				return nil, "", err
			}
			privKey = k
		case "CERTIFICATE":
			c, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, "", err
			}
			x509Cert = c
		}
	}
	if privKey == nil || x509Cert == nil {
		return nil, "", errors.New("missing EC PRIVATE KEY or CERTIFICATE PEM block")
	}
	cert := webrtc.CertificateFromX509(privKey, x509Cert)
	return &cert, formatSHA256Fingerprint(x509Cert.Raw), nil
}

func formatSHA256Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// BuildPairingURL builds a static-host pairing URL using ONLY the URL
// #fragment (never ?query) and never embedding the hub token.
func BuildPairingURL(webBaseURL, signalURL, hubID, fingerprint string) string {
	base := strings.TrimSpace(webBaseURL)
	if base == "" {
		base = "https://golemmus.local/"
	}
	// Strip any existing fragment.
	if idx := strings.IndexByte(base, '#'); idx >= 0 {
		base = base[:idx]
	}
	frag := url.Values{}
	if signalURL != "" {
		frag.Set("signal", signalURL)
	}
	if hubID != "" {
		frag.Set("hub", hubID)
	}
	if fingerprint != "" {
		frag.Set("fp", fingerprint)
	}
	return base + "#" + frag.Encode()
}

// WebRTCHostConfig configures the hub-side WebRTC peer manager.
type WebRTCHostConfig struct {
	HubID         string
	CertPath      string
	ICEServers    []config.ICEServerConfig
	DisableSTUN   bool
	StreamHandler StreamHandler
	Logger        *slog.Logger
}

// WebRTCHost manages inbound WebRTC PeerConnections (via outbound signaling
// or manual SDP copy-paste) and feeds accepted DataChannels into StreamHandler.
type WebRTCHost struct {
	hubID         string
	cert          *webrtc.Certificate
	fingerprint   string
	iceServers    []webrtc.ICEServer
	streamHandler StreamHandler
	logger        *slog.Logger

	mu    sync.Mutex
	peers map[string]*webrtc.PeerConnection
}

// NewWebRTCHost creates a WebRTCHost with a persistent DTLS certificate and hub ID.
func NewWebRTCHost(cfg WebRTCHostConfig) (*WebRTCHost, error) {
	if cfg.StreamHandler == nil {
		return nil, errors.New("WebRTCHost requires a StreamHandler")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	certPath := cfg.CertPath
	if certPath == "" {
		certPath = DefaultWebRTCCertPath()
	}
	cert, fp, err := EnsureWebRTCCertificate(certPath)
	if err != nil {
		return nil, err
	}
	hubID := strings.TrimSpace(cfg.HubID)
	if hubID == "" {
		hubID, err = EnsureHubID(DefaultHubIDPath())
		if err != nil {
			return nil, err
		}
	}

	var iceServers []webrtc.ICEServer
	for _, s := range cfg.ICEServers {
		if len(s.URLs) == 0 {
			continue
		}
		server := webrtc.ICEServer{URLs: append([]string(nil), s.URLs...)}
		if s.Username != "" {
			server.Username = s.Username
		}
		if s.Credential != "" {
			server.Credential = s.Credential
			server.CredentialType = webrtc.ICECredentialTypePassword
		}
		iceServers = append(iceServers, server)
	}
	if len(iceServers) == 0 && !cfg.DisableSTUN {
		iceServers = []webrtc.ICEServer{{URLs: []string{DefaultSTUNURL}}}
	}

	return &WebRTCHost{
		hubID:         hubID,
		cert:          cert,
		fingerprint:   fp,
		iceServers:    iceServers,
		streamHandler: cfg.StreamHandler,
		logger:        logger,
		peers:         make(map[string]*webrtc.PeerConnection),
	}, nil
}

// HubID returns the hub's signaling identifier.
func (h *WebRTCHost) HubID() string { return h.hubID }

// Fingerprint returns the hub's stable uppercase colon-hex SHA-256 DTLS fingerprint.
func (h *WebRTCHost) Fingerprint() string { return h.fingerprint }

// Close terminates all active WebRTC PeerConnections.
func (h *WebRTCHost) Close() {
	h.mu.Lock()
	peers := make([]*webrtc.PeerConnection, 0, len(h.peers))
	for id, pc := range h.peers {
		peers = append(peers, pc)
		delete(h.peers, id)
	}
	h.mu.Unlock()
	for _, pc := range peers {
		_ = pc.Close()
	}
}

// HandleOffer accepts a browser SDP offer for clientID, creates a PeerConnection
// using the hub's persistent DTLS certificate, wires the "golemmus-wire-v1"
// DataChannel to StreamHandler, and returns the local SDP answer.
func (h *WebRTCHost) HandleOffer(
	clientID string,
	offerSDP string,
	onCandidate func(webrtc.ICECandidateInit),
) (string, *webrtc.PeerConnection, error) {
	if clientID == "" {
		clientID = uuid.NewString()
	}
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))

	pc, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers:   h.iceServers,
		Certificates: []webrtc.Certificate{*h.cert},
	})
	if err != nil {
		return "", nil, fmt.Errorf("create peer connection: %w", err)
	}

	h.mu.Lock()
	if prev, ok := h.peers[clientID]; ok {
		delete(h.peers, clientID)
		go func() { _ = prev.Close() }()
	}
	h.peers[clientID] = pc
	h.mu.Unlock()

	cleanupPeer := func() {
		h.mu.Lock()
		if cur, ok := h.peers[clientID]; ok && cur == pc {
			delete(h.peers, clientID)
		}
		h.mu.Unlock()
		_ = pc.Close()
	}

	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		h.logger.Debug("webrtc ice state changed", "client_id", clientID, "state", state.String())
		if state == webrtc.ICEConnectionStateFailed || state == webrtc.ICEConnectionStateClosed {
			cleanupPeer()
		}
	})

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || onCandidate == nil {
			return
		}
		onCandidate(c.ToJSON())
	})

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != wire.DataChannelLabel {
			h.logger.Warn("rejecting unexpected webrtc data channel label", "label", dc.Label())
			_ = dc.Close()
			return
		}
		stream := NewDCStream(dc, cleanupPeer)
		dc.OnOpen(func() {
			go h.streamHandler(stream)
		})
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  offerSDP,
	}); err != nil {
		cleanupPeer()
		return "", nil, fmt.Errorf("set remote offer: %w", err)
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		cleanupPeer()
		return "", nil, fmt.Errorf("create answer: %w", err)
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		cleanupPeer()
		return "", nil, fmt.Errorf("set local answer: %w", err)
	}
	return pc.LocalDescription().SDP, pc, nil
}

// AddICECandidate adds a trickle ICE candidate for an active client peer.
func (h *WebRTCHost) AddICECandidate(clientID string, candidate webrtc.ICECandidateInit) error {
	h.mu.Lock()
	pc := h.peers[clientID]
	h.mu.Unlock()
	if pc == nil {
		return nil
	}
	return pc.AddICECandidate(candidate)
}

// ClosePeer closes and removes one client's PeerConnection.
func (h *WebRTCHost) ClosePeer(clientID string) {
	h.mu.Lock()
	pc := h.peers[clientID]
	delete(h.peers, clientID)
	h.mu.Unlock()
	if pc != nil {
		_ = pc.Close()
	}
}

// ClosePendingPeer closes a client's PeerConnection only if it has not yet
// begun ICE connectivity (or has already failed/closed). An active or
// connecting peer is left alive because browsers intentionally close their
// signaling WebSocket once the DataChannel opens.
func (h *WebRTCHost) ClosePendingPeer(clientID string) {
	h.mu.Lock()
	pc := h.peers[clientID]
	if pc == nil {
		h.mu.Unlock()
		return
	}
	state := pc.ICEConnectionState()
	if state != webrtc.ICEConnectionStateNew &&
		state != webrtc.ICEConnectionStateFailed &&
		state != webrtc.ICEConnectionStateClosed {
		h.mu.Unlock()
		return
	}
	delete(h.peers, clientID)
	h.mu.Unlock()
	_ = pc.Close()
}

func (h *WebRTCHost) peerCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.peers)
}

// ManualSDPBundle is the copy-paste JSON/base64 envelope used for air-gapped
// --webrtc-manual signaling without any relay server.
type ManualSDPBundle struct {
	SDP         string `json:"sdp"`
	Fingerprint string `json:"fp,omitempty"`
}

// HandleManualOffer accepts a base64-encoded or raw JSON ManualSDPBundle (or
// raw SDP) offer, waits for full ICE gathering, and returns a base64-encoded
// JSON ManualSDPBundle answer.
func (h *WebRTCHost) HandleManualOffer(ctx context.Context, rawOffer string) (string, error) {
	offerSDP := strings.TrimSpace(rawOffer)
	if decoded, err := base64.StdEncoding.DecodeString(offerSDP); err == nil {
		offerSDP = strings.TrimSpace(string(decoded))
	}
	if strings.HasPrefix(offerSDP, "{") {
		var bundle ManualSDPBundle
		if err := json.Unmarshal([]byte(offerSDP), &bundle); err != nil {
			return "", fmt.Errorf("parse manual offer JSON: %w", err)
		}
		offerSDP = bundle.SDP
	}
	if offerSDP == "" {
		return "", errors.New("empty manual SDP offer")
	}

	_, pc, err := h.HandleOffer("manual-"+uuid.NewString(), offerSDP, nil)
	if err != nil {
		return "", err
	}

	gatherComplete := webrtc.GatheringCompletePromise(pc)
	select {
	case <-gatherComplete:
	case <-ctx.Done():
		_ = pc.Close()
		return "", ctx.Err()
	}

	ansJSON, err := json.Marshal(ManualSDPBundle{
		SDP:         pc.LocalDescription().SDP,
		Fingerprint: h.fingerprint,
	})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ansJSON), nil
}

// RunSignalingClient maintains an outbound signaling connection to signalURL,
// auto-detecting ntfy (http:// / https://) vs golemmus-signal (ws:// / wss://),
// reconnecting with exponential backoff until ctx is cancelled.
func (h *WebRTCHost) RunSignalingClient(ctx context.Context, signalURL string) error {
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return nil
		}
		var (
			registered bool
			err        error
		)
		if IsNtfySignalURL(signalURL) {
			registered, err = h.runNtfySignalingOnce(ctx, signalURL)
		} else {
			registered, err = h.runSignalingOnce(ctx, signalURL)
		}
		if ctx.Err() != nil {
			return nil
		}
		if registered {
			backoff = time.Second
		}
		h.logger.Warn("webrtc signaling connection ended; reconnecting", "signal_url", signalURL, "error", err, "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (h *WebRTCHost) runSignalingOnce(ctx context.Context, signalURL string) (bool, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, signalURL, nil)
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 * 1024)

	var writeMu sync.Mutex
	sendSignal := func(msg SignalMessage) error {
		encoded, marshalErr := json.Marshal(msg)
		if marshalErr != nil {
			return marshalErr
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, encoded)
	}

	if err := sendSignal(SignalMessage{
		Type:  "register",
		Role:  "hub",
		HubID: h.hubID,
	}); err != nil {
		return false, fmt.Errorf("register hub: %w", err)
	}
	h.logger.Info("webrtc hub registered with signaling relay", "signal_url", signalURL, "hub_id", h.hubID)
	registered := true

	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return registered, err
		}
		var msg SignalMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			h.logger.Warn("ignoring invalid signaling frame", "error", err)
			continue
		}
		switch msg.Type {
		case "offer":
			clientID := msg.ClientID
			answerSDP, _, offerErr := h.HandleOffer(clientID, msg.SDP, func(cand webrtc.ICECandidateInit) {
				_ = sendSignal(SignalMessage{
					Type:      "ice",
					HubID:     h.hubID,
					ClientID:  clientID,
					Candidate: &cand,
				})
			})
			if offerErr != nil {
				h.logger.Warn("webrtc handle offer failed", "client_id", clientID, "error", offerErr)
				_ = sendSignal(SignalMessage{
					Type:     "error",
					HubID:    h.hubID,
					ClientID: clientID,
					Error:    offerErr.Error(),
				})
				continue
			}
			if err := sendSignal(SignalMessage{
				Type:     "answer",
				HubID:    h.hubID,
				ClientID: clientID,
				SDP:      answerSDP,
			}); err != nil {
				return registered, err
			}
		case "ice":
			if msg.Candidate != nil {
				if err := h.AddICECandidate(msg.ClientID, *msg.Candidate); err != nil {
					h.logger.Debug("add remote ICE candidate failed", "client_id", msg.ClientID, "error", err)
				}
			}
		case "peer_left":
			h.ClosePendingPeer(msg.ClientID)
		}
	}
}
