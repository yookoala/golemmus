package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

// DefaultNtfySignalURL is the default zero-ops public ntfy signaling server
// used when `golemmus-hub serve --webrtc` is run without an explicit --signal.
const DefaultNtfySignalURL = "https://ntfy.sh"

const (
	ntfyHubTopicPrefix    = "golemmus-hub-"
	ntfyClientTopicPrefix = "golemmus-cli-"
	ntfyGatherTimeout     = 5 * time.Second
	ntfyPostTimeout       = 10 * time.Second
)

// IsNtfySignalURL reports whether raw uses an http:// or https:// scheme,
// selecting the stateless ntfy pub/sub signaling backend (instead of the
// wss:// golemmus-signal WebSocket relay).
func IsNtfySignalURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

// isValidNtfyTopicToken enforces a strict safe topic-segment allowlist
// (^[A-Za-z0-9_-]{1,64}$) so untrusted client_id values cannot perform path
// traversal or query/fragment injection on the ntfy publish URL.
func isValidNtfyTopicToken(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func ntfyWSBaseURL(httpBase string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(httpBase), "/")
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "https://") {
		return "wss://" + trimmed[len("https://"):]
	}
	if strings.HasPrefix(lower, "http://") {
		return "ws://" + trimmed[len("http://"):]
	}
	return trimmed
}

type ntfyEvent struct {
	Event   string `json:"event"`
	Topic   string `json:"topic,omitempty"`
	Message string `json:"message,omitempty"`
}

func (h *WebRTCHost) runNtfySignalingOnce(ctx context.Context, baseURL string) (bool, error) {
	httpBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	wsURL := fmt.Sprintf("%s/%s%s/ws", ntfyWSBaseURL(httpBase), ntfyHubTopicPrefix, h.hubID)

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 * 1024)

	registered := true
	h.logger.Info("webrtc hub subscribed to ntfy signaling topic", "ntfy_url", httpBase, "hub_id", h.hubID)

	httpClient := &http.Client{Timeout: ntfyPostTimeout}

	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return registered, err
		}
		var ev ntfyEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			h.logger.Warn("ignoring invalid ntfy signaling event", "error", err)
			continue
		}
		if ev.Event == "open" || ev.Event == "keepalive" {
			continue
		}
		if ev.Event != "message" || strings.TrimSpace(ev.Message) == "" {
			continue
		}

		var msg SignalMessage
		if err := json.Unmarshal([]byte(ev.Message), &msg); err != nil {
			h.logger.Warn("ignoring invalid ntfy offer payload", "error", err)
			continue
		}
		if msg.Type != "offer" || strings.TrimSpace(msg.ClientID) == "" || strings.TrimSpace(msg.SDP) == "" {
			continue
		}

		clientID := strings.TrimSpace(msg.ClientID)
		if !isValidNtfyTopicToken(clientID) {
			h.logger.Warn("ignoring ntfy offer with invalid client_id")
			continue
		}
		offerSDP := msg.SDP
		go h.handleNtfyOffer(ctx, httpClient, httpBase, clientID, offerSDP)
	}
}

func (h *WebRTCHost) handleNtfyOffer(
	ctx context.Context,
	httpClient *http.Client,
	httpBase string,
	clientID string,
	offerSDP string,
) {
	if !isValidNtfyTopicToken(clientID) {
		return
	}
	_, pc, err := h.HandleOffer(clientID, offerSDP, nil)
	if err != nil {
		h.logger.Warn("ntfy webrtc handle offer failed", "client_id", clientID, "error", err)
		return
	}

	// Wait for ICE gathering to complete (bounded) so the single answer message
	// carries all host/srflx/relay candidates with zero trickle round-trips.
	gatherDone := webrtc.GatheringCompletePromise(pc)
	select {
	case <-gatherDone:
	case <-time.After(ntfyGatherTimeout):
	case <-ctx.Done():
		h.ClosePeer(clientID)
		return
	}

	localDesc := pc.LocalDescription()
	if localDesc == nil || localDesc.SDP == "" {
		h.logger.Warn("ntfy webrtc missing local answer SDP", "client_id", clientID)
		h.ClosePeer(clientID)
		return
	}

	payload, err := json.Marshal(SignalMessage{
		Type: "answer",
		SDP:  localDesc.SDP,
	})
	if err != nil {
		h.ClosePeer(clientID)
		return
	}

	postURL := fmt.Sprintf("%s/%s%s?cache=no", httpBase, ntfyClientTopicPrefix, clientID)
	reqCtx, cancel := context.WithTimeout(ctx, ntfyPostTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, postURL, bytes.NewReader(payload))
	if err != nil {
		h.logger.Warn("ntfy build answer request failed", "client_id", clientID, "error", err)
		h.ClosePeer(clientID)
		return
	}
	req.Header.Set("Cache", "no")
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		h.logger.Warn("ntfy publish answer failed", "client_id", clientID, "error", err)
		h.ClosePeer(clientID)
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		h.logger.Warn("ntfy publish answer returned non-2xx", "client_id", clientID, "status", resp.StatusCode)
		h.ClosePeer(clientID)
	}
}
