package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/wire"
)

func mockLLMServer(t *testing.T, reply string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"content": reply}},
			},
		})
		_, _ = io.WriteString(w, "data: "+string(chunk)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
}

func newTestWebHub(t *testing.T, token string, allowOrigins []string, reply string) (*httptest.Server, *hub.Daemon, *hub.Runtime) {
	t.Helper()
	llm := mockLLMServer(t, reply)
	t.Cleanup(llm.Close)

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
	d := hub.NewDaemon(h, token, 0)

	srv, err := NewServer(Config{
		AllowOrigins:  allowOrigins,
		StreamHandler: d.ServeStream,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		d.Close()
		_ = a.Exit()
	})
	return ts, d, rt
}

type wsFrame struct {
	ID     string          `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

func dialWS(t *testing.T, baseURL, origin string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws"
	opts := &websocket.DialOptions{}
	if origin != "" {
		opts.HTTPHeader = http.Header{"Origin": []string{origin}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, opts)
	if err != nil {
		t.Fatalf("websocket.Dial(%s, origin=%q): %v", wsURL, origin, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func wsSendReq(t *testing.T, conn *websocket.Conn, req wire.Request) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("ws write: %v", err)
	}
}

func wsReadFrame(t *testing.T, conn *websocket.Conn) wsFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	var f wsFrame
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("unmarshal ws frame %q: %v", string(data), err)
	}
	return f
}

func wsAwaitID(t *testing.T, conn *websocket.Conn, id string) wsFrame {
	t.Helper()
	for {
		f := wsReadFrame(t, conn)
		if f.ID == id {
			return f
		}
	}
}

func mustJSONRaw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func TestHealthzAndStaticIndex(t *testing.T) {
	ts, _, _ := newTestWebHub(t, "top-secret-token-xyz", nil, "hi")

	// /healthz returns ok + protocol_version and zero sensitive info.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	body := string(bodyBytes)
	if strings.Contains(body, "top-secret-token-xyz") {
		t.Fatalf("/healthz leaked token: %s", body)
	}
	var health map[string]any
	if err := json.Unmarshal(bodyBytes, &health); err != nil {
		t.Fatalf("unmarshal /healthz: %v", err)
	}
	if len(health) != 2 || health["status"] != "ok" || health["protocol_version"] != float64(wire.ProtocolVersion) {
		t.Fatalf("/healthz payload = %v, want only status=ok and protocol_version=%d", health, wire.ProtocolVersion)
	}

	// Embedded index.html served on /.
	idxResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer idxResp.Body.Close()
	if idxResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", idxResp.StatusCode)
	}
	idxBody, _ := io.ReadAll(idxResp.Body)
	if !strings.Contains(string(idxBody), "<title>Golemmus</title>") || !strings.Contains(string(idxBody), `id="app"`) {
		t.Fatalf("GET / body missing expected SPA index content: %s", string(idxBody))
	}
}

func TestStaticDirOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("custom-ui-build"), 0644); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Config{
		StaticDir:     dir,
		StreamHandler: func(rw io.ReadWriteCloser) { _ = rw.Close() },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "custom-ui-build" {
		t.Fatalf("static dir body = %q, want %q", string(body), "custom-ui-build")
	}
}

func TestWebSocketOriginChecks(t *testing.T) {
	ts, _, _ := newTestWebHub(t, "secret", []string{"https://allowed.example.com"}, "ok")
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	// 1. Disallowed cross-origin is rejected with 403.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example.com"}},
	})
	if err == nil {
		t.Fatal("expected cross-origin websocket dial to be rejected")
	}
	if resp != nil && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rejected origin status = %d, want 403", resp.StatusCode)
	}

	// 2. Localhost origin is allowed by default.
	connLocal := dialWS(t, ts.URL, "http://localhost:5173")
	_ = connLocal.CloseNow()

	// 3. Explicitly allowed origin via --allow-origin is accepted.
	connAllowed := dialWS(t, ts.URL, "https://allowed.example.com")
	_ = connAllowed.CloseNow()
}

func TestWebSocketAuthPingSendEventsAndTakeover(t *testing.T) {
	ts, _, rt := newTestWebHub(t, "ws-secret", nil, "hello from web bridge")
	sessionID := rt.SessionID()

	// 1. Unauthenticated RPC is rejected on first frame.
	unauth := dialWS(t, ts.URL, ts.URL)
	wsSendReq(t, unauth, wire.Request{ID: "p-unauth", Method: wire.MethodPing})
	unauthResp := wsReadFrame(t, unauth)
	if unauthResp.Error == "" {
		t.Fatalf("expected unauthenticated ping to fail, got %+v", unauthResp)
	}

	// 2. Authenticated client A: auth -> ping -> attach -> subscribe -> send -> receive events.
	connA := dialWS(t, ts.URL, ts.URL)
	wsSendReq(t, connA, wire.Request{
		ID:     "auth-a",
		Method: wire.MethodAuth,
		Params: mustJSONRaw(wire.AuthParams{Token: "ws-secret"}),
	})
	authA := wsReadFrame(t, connA)
	if authA.Error != "" {
		t.Fatalf("auth A failed: %+v", authA)
	}
	var authRes wire.AuthResult
	if err := json.Unmarshal(authA.Result, &authRes); err != nil || !authRes.OK || authRes.ProtocolVersion != wire.ProtocolVersion {
		t.Fatalf("auth A result = %s, want ok+protocol_version=%d", string(authA.Result), wire.ProtocolVersion)
	}

	wsSendReq(t, connA, wire.Request{ID: "ping-a", Method: wire.MethodPing})
	pingA := wsReadFrame(t, connA)
	if pingA.Error != "" || !strings.Contains(string(pingA.Result), `"pong"`) {
		t.Fatalf("ping A = %+v", pingA)
	}

	wsSendReq(t, connA, wire.Request{
		ID:     "attach-a",
		Method: wire.MethodSessionsAttach,
		Params: mustJSONRaw(wire.SessionsAttachParams{SessionID: sessionID}),
	})
	if f := wsAwaitID(t, connA, "attach-a"); f.Error != "" {
		t.Fatalf("attach A error: %s", f.Error)
	}

	wsSendReq(t, connA, wire.Request{
		ID:     "sub-a",
		Method: wire.MethodEventsSubscribe,
		Params: mustJSONRaw(wire.EventsSubscribeParams{FromSeq: 0}),
	})
	if f := wsAwaitID(t, connA, "sub-a"); f.Error != "" {
		t.Fatalf("subscribe A error: %s", f.Error)
	}

	wsSendReq(t, connA, wire.Request{
		ID:     "send-a",
		Method: wire.MethodSend,
		Params: mustJSONRaw(wire.SendParams{Request: agent.Request{Content: "hi"}}),
	})
	if f := wsAwaitID(t, connA, "send-a"); f.Error != "" {
		t.Fatalf("send A error: %s", f.Error)
	}

	// Read streamed events until we see the mock LLM reply.
	sawReply := false
	for !sawReply {
		f := wsReadFrame(t, connA)
		if f.Method == wire.NotifyEvent {
			var ev wire.EventFrame
			if json.Unmarshal(f.Params, &ev) == nil && strings.Contains(ev.Content, "hello from web bridge") {
				sawReply = true
			}
		}
	}

	// 3. Client B connects over WebSocket and takes over controller role.
	connB := dialWS(t, ts.URL, ts.URL)
	wsSendReq(t, connB, wire.Request{
		ID:     "auth-b",
		Method: wire.MethodAuth,
		Params: mustJSONRaw(wire.AuthParams{Token: "ws-secret"}),
	})
	if f := wsReadFrame(t, connB); f.Error != "" {
		t.Fatalf("auth B failed: %+v", f)
	}

	wsSendReq(t, connB, wire.Request{
		ID:     "takeover-b",
		Method: wire.MethodSessionsTakeover,
		Params: mustJSONRaw(wire.SessionsTakeoverParams{SessionID: sessionID}),
	})
	takeoverResp := wsAwaitID(t, connB, "takeover-b")
	if takeoverResp.Error != "" {
		t.Fatalf("takeover B error: %s", takeoverResp.Error)
	}
	var takeoverRes wire.SessionsAttachResult
	if err := json.Unmarshal(takeoverResp.Result, &takeoverRes); err != nil {
		t.Fatalf("unmarshal takeover result: %v", err)
	}
	if takeoverRes.Role != hub.RoleWireController {
		t.Fatalf("takeover role = %q, want controller", takeoverRes.Role)
	}

	// Verify A receives session_state with role=viewer.
	for {
		f := wsReadFrame(t, connA)
		if f.Method == wire.NotifySessionState {
			var st wire.SessionStateParams
			if json.Unmarshal(f.Params, &st) == nil && st.SessionID == sessionID && st.Role == hub.RoleWireViewer {
				break
			}
		}
	}
}

func TestWebSocketWrongTokenDeliversAuthErrorBeforeClose(t *testing.T) {
	ts, _, _ := newTestWebHub(t, "real-secret", nil, "ok")

	conn := dialWS(t, ts.URL, ts.URL)
	wsSendReq(t, conn, wire.Request{
		ID:     "auth-bad",
		Method: wire.MethodAuth,
		Params: mustJSONRaw(wire.AuthParams{Token: "wrong-secret"}),
	})
	resp := wsReadFrame(t, conn)
	if resp.ID != "auth-bad" || resp.Error != "authentication failed" {
		t.Fatalf("wrong token reply = %+v, want id=auth-bad error=%q", resp, "authentication failed")
	}

	// Next read should observe clean WebSocket closure.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("expected WebSocket to close after auth failure")
	}
}

func TestIsLoopbackListenAddr(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8080", true},
		{"localhost:8080", true},
		{"[::1]:8080", true},
		{"0.0.0.0:8080", false},
		{":8080", false},
		{"192.168.1.10:8080", false},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := IsLoopbackListenAddr(tc.addr); got != tc.want {
			t.Errorf("IsLoopbackListenAddr(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}
