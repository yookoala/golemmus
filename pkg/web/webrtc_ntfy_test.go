package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestIsNtfySignalURL(t *testing.T) {
	if !IsNtfySignalURL("https://ntfy.sh") || !IsNtfySignalURL("http://127.0.0.1:8090") {
		t.Fatal("expected http/https URLs to be detected as ntfy")
	}
	if IsNtfySignalURL("wss://signal.example.com/ws") || IsNtfySignalURL("ws://127.0.0.1:8090/ws") {
		t.Fatal("expected ws/wss URLs NOT to be detected as ntfy")
	}
}

func TestIsValidNtfyTopicTokenAndRejectsMaliciousClientID(t *testing.T) {
	valid := []string{"cli-1", "550e8400-e29b-41d4-a716-446655440000", "A_b-9", strings.Repeat("a", 64)}
	for _, id := range valid {
		if !isValidNtfyTopicToken(id) {
			t.Errorf("isValidNtfyTopicToken(%q) = false, want true", id)
		}
	}
	invalid := []string{"", "../evil", "a/b", "a?cache=yes", "a#frag", "has space", strings.Repeat("a", 65)}
	for _, id := range invalid {
		if isValidNtfyTopicToken(id) {
			t.Errorf("isValidNtfyTopicToken(%q) = true, want false", id)
		}
	}

	// Verify end-to-end that malicious client_id offers trigger ZERO HTTP POSTs.
	host, err := NewWebRTCHost(WebRTCHostConfig{
		HubID:         "hub-malicious-test",
		CertPath:      filepath.Join(t.TempDir(), "webrtc-cert.pem"),
		DisableSTUN:   true,
		StreamHandler: func(rw io.ReadWriteCloser) { _ = rw.Close() },
	})
	if err != nil {
		t.Fatalf("NewWebRTCHost: %v", err)
	}
	defer host.Close()

	var (
		mu       sync.Mutex
		postHits int
		doneCh   = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/ws") {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			for _, badID := range invalid {
				payload, _ := json.Marshal(SignalMessage{Type: "offer", ClientID: badID, SDP: "v=0\r\n"})
				ev, _ := json.Marshal(ntfyEvent{Event: "message", Message: string(payload)})
				_ = conn.Write(r.Context(), websocket.MessageText, ev)
			}
			close(doneCh)
			_, _, _ = conn.Read(r.Context())
			return
		}
		if r.Method == http.MethodPost {
			mu.Lock()
			postHits++
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = host.RunSignalingClient(ctx, srv.URL) }()

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for malicious offers to be delivered")
	}
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	hits := postHits
	mu.Unlock()
	if hits != 0 {
		t.Fatalf("expected 0 HTTP POSTs for malicious client_ids, got %d", hits)
	}
}

func TestWebRTCNtfySignalingEndToEnd(t *testing.T) {
	a := agent.NewAgent()
	go a.Run()
	rt := hub.NewRuntime(a)
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	d := hub.NewDaemon(h, "ntfy-secret", 0)
	t.Cleanup(func() {
		d.Close()
		_ = a.Exit()
	})

	host, err := NewWebRTCHost(WebRTCHostConfig{
		HubID:         "hub-ntfy-test",
		CertPath:      filepath.Join(t.TempDir(), "webrtc-cert.pem"),
		DisableSTUN:   true,
		StreamHandler: d.ServeStream,
	})
	if err != nil {
		t.Fatalf("NewWebRTCHost: %v", err)
	}
	defer host.Close()

	// In-process mock ntfy server supporting WS topic subscriptions
	// (/<topic>/ws) and HTTP POST publishes (/<topic>?cache=no with Cache: no).
	var (
		mu              sync.Mutex
		subs            = make(map[string]*websocket.Conn)
		hubSubReady     = make(chan struct{})
		answerCacheNo   bool
		answerQueryNo   bool
	)

	mockNtfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasSuffix(path, "/ws") {
			topic := strings.TrimSuffix(path, "/ws")
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer conn.CloseNow()

			mu.Lock()
			subs[topic] = conn
			mu.Unlock()

			openEv, _ := json.Marshal(ntfyEvent{Event: "open", Topic: topic})
			_ = conn.Write(r.Context(), websocket.MessageText, openEv)

			if topic == ntfyHubTopicPrefix+"hub-ntfy-test" {
				select {
				case <-hubSubReady:
				default:
					close(hubSubReady)
				}
			}

			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					mu.Lock()
					if subs[topic] == conn {
						delete(subs, topic)
					}
					mu.Unlock()
					return
				}
			}
		}

		if r.Method == http.MethodPost {
			topic := path
			body, _ := io.ReadAll(r.Body)
			if strings.HasPrefix(topic, ntfyClientTopicPrefix) {
				mu.Lock()
				answerCacheNo = strings.EqualFold(r.Header.Get("Cache"), "no")
				answerQueryNo = r.URL.Query().Get("cache") == "no"
				mu.Unlock()
			}
			mu.Lock()
			sub := subs[topic]
			mu.Unlock()
			if sub != nil {
				ev, _ := json.Marshal(ntfyEvent{Event: "message", Topic: topic, Message: string(body)})
				_ = sub.Write(context.Background(), websocket.MessageText, ev)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer mockNtfy.Close()

	sigCtx, sigCancel := context.WithCancel(context.Background())
	defer sigCancel()
	go func() { _ = host.RunSignalingClient(sigCtx, mockNtfy.URL) }()

	select {
	case <-hubSubReady:
	case <-time.After(5 * time.Second):
		t.Fatal("hub did not subscribe to mock ntfy topic")
	}

	// Browser-side ntfy 2-message flow:
	// 1. Subscribe to client topic WS and wait for event == "open".
	clientID := "cli-ntfy-1"
	clientWSURL := ntfyWSBaseURL(mockNtfy.URL) + "/" + ntfyClientTopicPrefix + clientID + "/ws"
	cWS, _, err := websocket.Dial(sigCtx, clientWSURL, nil)
	if err != nil {
		t.Fatalf("client dial ntfy ws: %v", err)
	}
	defer cWS.CloseNow()

	_, openRaw, err := cWS.Read(sigCtx)
	if err != nil || !strings.Contains(string(openRaw), `"event":"open"`) {
		t.Fatalf("expected ntfy open event, got %q err=%v", string(openRaw), err)
	}

	// 2. Create PeerConnection + DataChannel, gather full offer.
	var clientSE webrtc.SettingEngine
	clientSE.SetIncludeLoopbackCandidate(true)
	clientAPI := webrtc.NewAPI(webrtc.WithSettingEngine(clientSE))
	clientPC, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection: %v", err)
	}
	defer clientPC.Close()

	ordered := true
	dc, err := clientPC.CreateDataChannel(wire.DataChannelLabel, &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		t.Fatalf("CreateDataChannel: %v", err)
	}
	clientStream := NewDCStream(dc, nil)
	defer clientStream.Close()

	dcOpened := make(chan struct{})
	dc.OnOpen(func() {
		_ = cWS.Close(websocket.StatusNormalClosure, "done")
		close(dcOpened)
	})

	gatherDone := webrtc.GatheringCompletePromise(clientPC)
	offer, err := clientPC.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if err := clientPC.SetLocalDescription(offer); err != nil {
		t.Fatalf("SetLocalDescription: %v", err)
	}
	<-gatherDone

	// 3. POST offer to hub topic with ?cache=no + Cache: no.
	offerBody, _ := json.Marshal(SignalMessage{
		Type:     "offer",
		ClientID: clientID,
		SDP:      clientPC.LocalDescription().SDP,
	})
	postReq, _ := http.NewRequestWithContext(sigCtx, http.MethodPost, mockNtfy.URL+"/"+ntfyHubTopicPrefix+"hub-ntfy-test?cache=no", bytes.NewReader(offerBody))
	postReq.Header.Set("Cache", "no")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil || postResp.StatusCode != http.StatusOK {
		t.Fatalf("POST offer failed: err=%v resp=%v", err, postResp)
	}
	_ = postResp.Body.Close()

	// 4. Read answer from client topic WS and verify Cache: no + ?cache=no were set by hub.
	_, ansEvRaw, err := cWS.Read(sigCtx)
	if err != nil {
		t.Fatalf("read answer event: %v", err)
	}
	var ansEv ntfyEvent
	if err := json.Unmarshal(ansEvRaw, &ansEv); err != nil || ansEv.Event != "message" {
		t.Fatalf("unexpected answer event: %s", string(ansEvRaw))
	}
	var ansMsg SignalMessage
	if err := json.Unmarshal([]byte(ansEv.Message), &ansMsg); err != nil || ansMsg.Type != "answer" {
		t.Fatalf("unexpected answer payload: %s", ansEv.Message)
	}
	mu.Lock()
	gotCacheHeader, gotCacheQuery := answerCacheNo, answerQueryNo
	mu.Unlock()
	if !gotCacheHeader || !gotCacheQuery {
		t.Fatalf("hub answer POST must set Cache: no (%v) and ?cache=no (%v)", gotCacheHeader, gotCacheQuery)
	}

	if err := clientPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  ansMsg.SDP,
	}); err != nil {
		t.Fatalf("SetRemoteDescription: %v", err)
	}

	select {
	case <-dcOpened:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for DataChannel open via ntfy")
	}

	// 5. Verify auth + ping over DTLS DataChannel.
	reader := bufio.NewReader(clientStream)
	authBytes, _ := json.Marshal(wire.Request{
		ID:     "auth-ntfy",
		Method: wire.MethodAuth,
		Params: mustJSONRaw(wire.AuthParams{Token: "ntfy-secret"}),
	})
	if _, err := clientStream.Write(append(authBytes, '\n')); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	if line, err := reader.ReadBytes('\n'); err != nil || !strings.Contains(string(line), `"ok":true`) {
		t.Fatalf("auth reply = %q err=%v", string(line), err)
	}

	pingBytes, _ := json.Marshal(wire.Request{ID: "ping-ntfy", Method: wire.MethodPing})
	if _, err := clientStream.Write(append(pingBytes, '\n')); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	if line, err := reader.ReadBytes('\n'); err != nil || !strings.Contains(string(line), `"pong"`) {
		t.Fatalf("ping reply = %q err=%v", string(line), err)
	}

	// 6. Clean disconnect drains host.peerCount() to 0.
	_ = clientStream.Close()
	_ = clientPC.Close()
	deadline := time.Now().Add(5 * time.Second)
	for host.peerCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if got := host.peerCount(); got != 0 {
		t.Fatalf("host.peerCount() after close = %d, want 0", got)
	}
}
