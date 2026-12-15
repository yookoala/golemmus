package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dialRelay(t *testing.T, ts *httptest.Server) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func sendEnv(t *testing.T, conn *websocket.Conn, env signalEnvelope) {
	t.Helper()
	raw, _ := json.Marshal(env)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("write env: %v", err)
	}
}

func readEnv(t *testing.T, conn *websocket.Conn) signalEnvelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read env: %v", err)
	}
	var env signalEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}
	return env
}

func TestSignalRelayOfferAnswerICEAndReconnect(t *testing.T) {
	relay := newRelayServer(nil, nil)
	ts := httptest.NewServer(relay.handler())
	defer ts.Close()

	// Healthz works.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 1. Client joining unknown hub gets error.
	missingClient := dialRelay(t, ts)
	sendEnv(t, missingClient, signalEnvelope{Type: "join", Role: "client", HubID: "no-such-hub"})
	errEnv := readEnv(t, missingClient)
	if errEnv.Type != "error" || !strings.Contains(errEnv.Error, "not connected") {
		t.Fatalf("expected hub not connected error, got %+v", errEnv)
	}

	// 2. Hub registers on hub-1.
	hubConn := dialRelay(t, ts)
	sendEnv(t, hubConn, signalEnvelope{Type: "register", Role: "hub", HubID: "hub-1"})
	reg := readEnv(t, hubConn)
	if reg.Type != "registered" || reg.HubID != "hub-1" {
		t.Fatalf("unexpected register reply: %+v", reg)
	}

	// 3. Client joins hub-1 and exchanges offer/answer/ice.
	clientConn := dialRelay(t, ts)
	sendEnv(t, clientConn, signalEnvelope{Type: "join", Role: "client", HubID: "hub-1"})
	joined := readEnv(t, clientConn)
	if joined.Type != "joined" || joined.ClientID == "" {
		t.Fatalf("unexpected joined reply: %+v", joined)
	}

	sendEnv(t, clientConn, signalEnvelope{Type: "offer", SDP: "v=0 offer-sdp"})
	hubGotOffer := readEnv(t, hubConn)
	if hubGotOffer.Type != "offer" || hubGotOffer.ClientID != joined.ClientID || hubGotOffer.SDP != "v=0 offer-sdp" {
		t.Fatalf("hub got unexpected offer: %+v", hubGotOffer)
	}

	sendEnv(t, hubConn, signalEnvelope{Type: "answer", ClientID: joined.ClientID, SDP: "v=0 answer-sdp"})
	clientGotAnswer := readEnv(t, clientConn)
	if clientGotAnswer.Type != "answer" || clientGotAnswer.SDP != "v=0 answer-sdp" {
		t.Fatalf("client got unexpected answer: %+v", clientGotAnswer)
	}

	sendEnv(t, clientConn, signalEnvelope{Type: "ice", Candidate: json.RawMessage(`{"candidate":"cand-1"}`)})
	hubGotICE := readEnv(t, hubConn)
	if hubGotICE.Type != "ice" || !strings.Contains(string(hubGotICE.Candidate), "cand-1") {
		t.Fatalf("hub got unexpected ice: %+v", hubGotICE)
	}

	// 4. Client disconnect sends peer_left to hub.
	_ = clientConn.Close(websocket.StatusNormalClosure, "bye")
	left := readEnv(t, hubConn)
	if left.Type != "peer_left" || left.ClientID != joined.ClientID {
		t.Fatalf("expected peer_left for %s, got %+v", joined.ClientID, left)
	}

	// 5. Hub reconnect replaces previous hub socket cleanly.
	hubConn2 := dialRelay(t, ts)
	sendEnv(t, hubConn2, signalEnvelope{Type: "register", Role: "hub", HubID: "hub-1"})
	reg2 := readEnv(t, hubConn2)
	if reg2.Type != "registered" {
		t.Fatalf("expected second hub registered, got %+v", reg2)
	}
}

func TestSignalRelayRejectsOversizedMessage(t *testing.T) {
	relay := newRelayServer(nil, nil)
	ts := httptest.NewServer(relay.handler())
	defer ts.Close()

	hubConn := dialRelay(t, ts)
	sendEnv(t, hubConn, signalEnvelope{Type: "register", Role: "hub", HubID: "hub-big"})
	_ = readEnv(t, hubConn)

	// Write > 64KB frame: relay must reject and close.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	huge := make([]byte, maxSignalMessageBytes+1024)
	for i := range huge {
		huge[i] = 'a'
	}
	_ = hubConn.Write(ctx, websocket.MessageText, huge)
	if _, _, err := hubConn.Read(ctx); err == nil {
		t.Fatal("expected relay to close connection on oversized >64KB frame")
	}
}
