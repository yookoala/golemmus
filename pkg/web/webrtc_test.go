package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestEnsureWebRTCCertificatePersistenceAndPerms(t *testing.T) {
	certPath := filepath.Join(t.TempDir(), "hub", "webrtc-cert.pem")
	cert1, fp1, err := EnsureWebRTCCertificate(certPath)
	if err != nil {
		t.Fatalf("first EnsureWebRTCCertificate: %v", err)
	}
	if cert1 == nil || fp1 == "" {
		t.Fatalf("expected non-empty cert and fingerprint, got fp=%q", fp1)
	}

	info, err := os.Stat(certPath)
	if err != nil {
		t.Fatalf("stat cert: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("cert permissions = %o, want 0600", perm)
	}

	// Reload and verify identical SHA-256 fingerprint across restarts.
	cert2, fp2, err := EnsureWebRTCCertificate(certPath)
	if err != nil {
		t.Fatalf("second EnsureWebRTCCertificate: %v", err)
	}
	if cert2 == nil || fp2 != fp1 {
		t.Fatalf("reloaded fingerprint = %q, want %q", fp2, fp1)
	}
}

func TestBuildPairingURLUsesFragmentOnly(t *testing.T) {
	uStr := BuildPairingURL("https://example.github.io/golemmus/", "wss://sig.example.com/ws", "hub-123", "AA:BB:CC")
	u, err := url.Parse(uStr)
	if err != nil {
		t.Fatalf("parse pairing URL: %v", err)
	}
	if u.RawQuery != "" {
		t.Fatalf("pairing URL must not contain query params, got %q", u.RawQuery)
	}
	frag, err := url.ParseQuery(u.Fragment)
	if err != nil {
		t.Fatalf("parse fragment: %v", err)
	}
	if frag.Get("signal") != "wss://sig.example.com/ws" || frag.Get("hub") != "hub-123" || frag.Get("fp") != "AA:BB:CC" {
		t.Fatalf("unexpected fragment params: %v", frag)
	}
	if frag.Get("token") != "" {
		t.Fatalf("pairing URL must never embed token")
	}
}

func TestWebRTCLoopbackAuthPingLargeTranscriptAndEvents(t *testing.T) {
	// Generate a >1.1MB assistant response to exercise >70 chunks of 16KB framing
	// in both live streaming events and transcript_tail.
	largeReply := strings.Repeat("GolemmusWebRTCChunkTest0123456789\n", 34000) // ~1.15 MB
	llm := mockLLMServer(t, largeReply)
	defer llm.Close()

	appCfg := &config.Config{
		DefaultProvider: "mock",
		Providers: map[string]provider.ProviderConfig{
			"mock": {
				BaseURL: llm.URL,
				APIKey:  "test-key",
				Model:   "mock-model",
			},
		},
	}
	a := agent.NewAgent(agent.WithAppConfig(appCfg))
	go a.Run()
	rt := hub.NewRuntime(a)
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	d := hub.NewDaemon(h, "webrtc-secret", 0)
	t.Cleanup(func() {
		d.Close()
		_ = a.Exit()
	})

	host, err := NewWebRTCHost(WebRTCHostConfig{
		HubID:         "test-hub-loopback",
		CertPath:      filepath.Join(t.TempDir(), "webrtc-cert.pem"),
		DisableSTUN:   true,
		StreamHandler: d.ServeStream,
	})
	if err != nil {
		t.Fatalf("NewWebRTCHost: %v", err)
	}
	defer host.Close()

	// Create client-side PeerConnection + ordered reliable DataChannel.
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
	dc.OnOpen(func() { close(dcOpened) })

	// Gather client ICE candidates into the offer SDP before handing to host.
	gatherDone := webrtc.GatheringCompletePromise(clientPC)
	offer, err := clientPC.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if err := clientPC.SetLocalDescription(offer); err != nil {
		t.Fatalf("client SetLocalDescription: %v", err)
	}
	<-gatherDone

	answerSDP, hostPC, err := host.HandleOffer("c1", clientPC.LocalDescription().SDP, nil)
	if err != nil {
		t.Fatalf("host.HandleOffer: %v", err)
	}
	<-webrtc.GatheringCompletePromise(hostPC)
	answerSDP = hostPC.LocalDescription().SDP

	// Verify the SDP answer carries the hub's persistent SHA-256 fingerprint.
	if !strings.Contains(strings.ToUpper(answerSDP), "A=FINGERPRINT:SHA-256 "+host.Fingerprint()) {
		t.Fatalf("answer SDP missing expected persistent fingerprint %s", host.Fingerprint())
	}

	if err := clientPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  answerSDP,
	}); err != nil {
		t.Fatalf("client SetRemoteDescription: %v", err)
	}

	select {
	case <-dcOpened:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for WebRTC DataChannel to open")
	}

	reader := bufio.NewReader(clientStream)
	sendReq := func(req wire.Request) {
		t.Helper()
		b, _ := json.Marshal(req)
		if _, err := clientStream.Write(append(b, '\n')); err != nil {
			t.Fatalf("write req %s: %v", req.Method, err)
		}
	}
	readFrame := func() wsFrame {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		var f wsFrame
		if err := json.Unmarshal(line, &f); err != nil {
			t.Fatalf("unmarshal frame: %v", err)
		}
		return f
	}
	awaitID := func(id string) wsFrame {
		t.Helper()
		for {
			f := readFrame()
			if f.ID == id {
				return f
			}
		}
	}

	// 1. Auth inside DTLS.
	sendReq(wire.Request{
		ID:     "auth-1",
		Method: wire.MethodAuth,
		Params: mustJSONRaw(wire.AuthParams{Token: "webrtc-secret"}),
	})
	if f := awaitID("auth-1"); f.Error != "" {
		t.Fatalf("auth error: %s", f.Error)
	}

	// 2. Ping.
	sendReq(wire.Request{ID: "ping-1", Method: wire.MethodPing})
	if f := awaitID("ping-1"); f.Error != "" || !strings.Contains(string(f.Result), `"pong"`) {
		t.Fatalf("ping = %+v", f)
	}

	// 3. Attach, subscribe, send prompt -> receive >1.1MB streamed response.
	sendReq(wire.Request{
		ID:     "attach-1",
		Method: wire.MethodSessionsAttach,
		Params: mustJSONRaw(wire.SessionsAttachParams{SessionID: rt.SessionID()}),
	})
	if f := awaitID("attach-1"); f.Error != "" {
		t.Fatalf("attach error: %s", f.Error)
	}
	sendReq(wire.Request{
		ID:     "sub-1",
		Method: wire.MethodEventsSubscribe,
		Params: mustJSONRaw(wire.EventsSubscribeParams{FromSeq: 0}),
	})
	if f := awaitID("sub-1"); f.Error != "" {
		t.Fatalf("subscribe error: %s", f.Error)
	}
	sendReq(wire.Request{
		ID:     "send-1",
		Method: wire.MethodSend,
		Params: mustJSONRaw(wire.SendParams{Request: agent.Request{Kind: agent.RequestKindUser, Content: "big reply"}}),
	})
	if f := awaitID("send-1"); f.Error != "" {
		t.Fatalf("send error: %s", f.Error)
	}

	var gotStreamed strings.Builder
	for {
		f := readFrame()
		if f.Method == wire.NotifyEvent {
			var ev wire.EventFrame
			if json.Unmarshal(f.Params, &ev) == nil {
				if ev.Content != "" {
					gotStreamed.WriteString(ev.Content)
				}
				if ev.End {
					break
				}
			}
		}
	}
	if gotStreamed.String() != largeReply {
		t.Fatalf("streamed reply len=%d, want %d", gotStreamed.Len(), len(largeReply))
	}

	// 4. Fetch >1.1MB transcript_tail over chunked DataChannel.
	sendReq(wire.Request{
		ID:     "tail-1",
		Method: wire.MethodTranscriptTail,
		Params: mustJSONRaw(wire.TranscriptTailParams{SessionID: rt.SessionID(), Limit: 50}),
	})
	tailFrame := awaitID("tail-1")
	if tailFrame.Error != "" {
		t.Fatalf("transcript_tail error: %s", tailFrame.Error)
	}
	var tailRes wire.TranscriptTailResult
	if err := json.Unmarshal(tailFrame.Result, &tailRes); err != nil {
		t.Fatalf("unmarshal transcript_tail: %v", err)
	}
	foundLarge := false
	for _, it := range tailRes.Window.Items {
		if it.Text == largeReply {
			foundLarge = true
			break
		}
	}
	if !foundLarge {
		t.Fatalf("expected >1.1MB reply in transcript_tail, got %d items", len(tailRes.Window.Items))
	}

	// 5. Close client PeerConnection cleanly and verify host peer map drains to 0.
	_ = clientStream.Close()
	_ = clientPC.Close()
	drainDeadline := time.Now().Add(5 * time.Second)
	for host.peerCount() > 0 && time.Now().Before(drainDeadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if got := host.peerCount(); got != 0 {
		t.Fatalf("host.peerCount() after client close = %d, want 0", got)
	}
}

func TestWebRTCSignalingClientSurvivesPeerLeftAfterOpen(t *testing.T) {
	a := agent.NewAgent()
	go a.Run()
	rt := hub.NewRuntime(a)
	h, err := hub.New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	d := hub.NewDaemon(h, "sig-secret", 0)
	t.Cleanup(func() {
		d.Close()
		_ = a.Exit()
	})

	host, err := NewWebRTCHost(WebRTCHostConfig{
		HubID:         "hub-sig-e2e",
		CertPath:      filepath.Join(t.TempDir(), "webrtc-cert.pem"),
		DisableSTUN:   true,
		StreamHandler: d.ServeStream,
	})
	if err != nil {
		t.Fatalf("NewWebRTCHost: %v", err)
	}
	defer host.Close()

	// In-process signaling relay matching cmd/golemmus-signal behavior:
	// forwards offer/answer/ice and emits peer_left when client closes WS.
	var (
		relayMu    sync.Mutex
		hubWS      *websocket.Conn
		hubWriteMu sync.Mutex
		clientWS   *websocket.Conn
		hubRegCh   = make(chan struct{})
		peerLeftCh = make(chan struct{})
	)
	sendToHub := func(ctx context.Context, msg SignalMessage) {
		relayMu.Lock()
		c := hubWS
		relayMu.Unlock()
		if c == nil {
			return
		}
		raw, _ := json.Marshal(msg)
		hubWriteMu.Lock()
		defer hubWriteMu.Unlock()
		_ = c.Write(ctx, websocket.MessageText, raw)
	}

	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var first SignalMessage
		if json.Unmarshal(raw, &first) != nil {
			return
		}
		if first.Type == "register" {
			relayMu.Lock()
			hubWS = conn
			relayMu.Unlock()
			close(hubRegCh)
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					return
				}
				relayMu.Lock()
				cw := clientWS
				relayMu.Unlock()
				if cw != nil {
					_ = cw.Write(ctx, websocket.MessageText, data)
				}
			}
		} else if first.Type == "join" {
			relayMu.Lock()
			clientWS = conn
			relayMu.Unlock()
			joined, _ := json.Marshal(SignalMessage{Type: "joined", HubID: first.HubID, ClientID: "cli-1"})
			_ = conn.Write(ctx, websocket.MessageText, joined)
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					sendToHub(context.Background(), SignalMessage{Type: "peer_left", HubID: first.HubID, ClientID: "cli-1"})
					close(peerLeftCh)
					return
				}
				var m SignalMessage
				if json.Unmarshal(data, &m) == nil {
					m.ClientID = "cli-1"
					sendToHub(ctx, m)
				}
			}
		}
	}))
	defer relaySrv.Close()

	sigCtx, sigCancel := context.WithCancel(context.Background())
	defer sigCancel()
	sigURL := "ws" + strings.TrimPrefix(relaySrv.URL, "http") + "/ws"
	go func() { _ = host.RunSignalingClient(sigCtx, sigURL) }()

	select {
	case <-hubRegCh:
	case <-time.After(5 * time.Second):
		t.Fatal("hub did not register with signaling relay")
	}

	// Browser-side WebRTC PeerConnection + signaling WebSocket.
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

	cSig, _, err := websocket.Dial(sigCtx, sigURL, nil)
	if err != nil {
		t.Fatalf("client dial relay: %v", err)
	}
	defer cSig.CloseNow()

	dcOpened := make(chan struct{})
	dc.OnOpen(func() {
		// Mirror WebRTCTransport: close signaling WebSocket immediately on open!
		_ = cSig.Close(websocket.StatusNormalClosure, "handshake complete")
		close(dcOpened)
	})

	joinRaw, _ := json.Marshal(SignalMessage{Type: "join", Role: "client", HubID: "hub-sig-e2e"})
	if err := cSig.Write(sigCtx, websocket.MessageText, joinRaw); err != nil {
		t.Fatalf("write join: %v", err)
	}
	if _, _, err := cSig.Read(sigCtx); err != nil {
		t.Fatalf("read joined: %v", err)
	}

	gatherDone := webrtc.GatheringCompletePromise(clientPC)
	offer, err := clientPC.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if err := clientPC.SetLocalDescription(offer); err != nil {
		t.Fatalf("SetLocalDescription: %v", err)
	}
	<-gatherDone

	offerRaw, _ := json.Marshal(SignalMessage{Type: "offer", HubID: "hub-sig-e2e", SDP: clientPC.LocalDescription().SDP})
	if err := cSig.Write(sigCtx, websocket.MessageText, offerRaw); err != nil {
		t.Fatalf("write offer: %v", err)
	}

	go func() {
		for {
			_, data, err := cSig.Read(sigCtx)
			if err != nil {
				return
			}
			var m SignalMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			if m.Type == "answer" {
				_ = clientPC.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m.SDP})
			} else if m.Type == "ice" && m.Candidate != nil {
				_ = clientPC.AddICECandidate(*m.Candidate)
			}
		}
	}()

	select {
	case <-dcOpened:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for DataChannel open")
	}

	// Wait until peer_left has been emitted and processed by the hub.
	select {
	case <-peerLeftCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer_left emission")
	}
	time.Sleep(100 * time.Millisecond)

	// DataChannel MUST still be alive and complete auth + ping!
	reader := bufio.NewReader(clientStream)
	authBytes, _ := json.Marshal(wire.Request{
		ID:     "auth-1",
		Method: wire.MethodAuth,
		Params: mustJSONRaw(wire.AuthParams{Token: "sig-secret"}),
	})
	if _, err := clientStream.Write(append(authBytes, '\n')); err != nil {
		t.Fatalf("write auth after peer_left: %v", err)
	}
	authLine, err := reader.ReadBytes('\n')
	if err != nil || !strings.Contains(string(authLine), `"ok":true`) {
		t.Fatalf("auth reply after peer_left = %q, err=%v", string(authLine), err)
	}

	pingBytes, _ := json.Marshal(wire.Request{ID: "ping-1", Method: wire.MethodPing})
	if _, err := clientStream.Write(append(pingBytes, '\n')); err != nil {
		t.Fatalf("write ping after peer_left: %v", err)
	}
	pingLine, err := reader.ReadBytes('\n')
	if err != nil || !strings.Contains(string(pingLine), `"pong"`) {
		t.Fatalf("ping reply after peer_left = %q, err=%v", string(pingLine), err)
	}
}
