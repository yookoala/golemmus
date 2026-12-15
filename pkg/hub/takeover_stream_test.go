package hub

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

type pipeReadWriteCloser struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeReadWriteCloser) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeReadWriteCloser) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeReadWriteCloser) Close() error {
	_ = p.r.Close()
	return p.w.Close()
}

func newPipePair() (clientSide, serverSide io.ReadWriteCloser) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	return &pipeReadWriteCloser{r: s2cR, w: c2sW}, &pipeReadWriteCloser{r: c2sR, w: s2cW}
}

type streamWireClient struct {
	rw     io.ReadWriteCloser
	mu     sync.Mutex
	frames chan rawWireFrame
}

func newStreamWireClient(rw io.ReadWriteCloser) *streamWireClient {
	c := &streamWireClient{
		rw:     rw,
		frames: make(chan rawWireFrame, 128),
	}
	go func() {
		defer close(c.frames)
		reader := bufio.NewReader(rw)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				var frame rawWireFrame
				if json.Unmarshal(line, &frame) == nil {
					c.frames <- frame
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

func (c *streamWireClient) send(req wire.Request) error {
	encoded, err := json.Marshal(req)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.rw.Write(append(encoded, '\n'))
	return err
}

func awaitStreamFrame(t *testing.T, client *streamWireClient, timeout time.Duration) rawWireFrame {
	t.Helper()
	select {
	case frame, ok := <-client.frames:
		if !ok {
			t.Fatal("hub closed the stream before replying")
		}
		return frame
	case <-time.After(timeout):
		t.Fatal("timed out waiting for a hub frame")
	}
	return rawWireFrame{}
}

func TestAuthAndPingProtocolVersion(t *testing.T) {
	_, _, socketPath := newTestDaemon(t, "proto-secret", 0)

	client := dialHubDaemon(t, socketPath)
	if err := client.send(authRequest("auth-1", "proto-secret")); err != nil {
		t.Fatalf("send auth: %v", err)
	}
	authFrame := awaitFrame(t, client, 5*time.Second)
	if authFrame.Error != "" {
		t.Fatalf("auth error: %s", authFrame.Error)
	}
	var authRes wire.AuthResult
	if err := json.Unmarshal(authFrame.Result, &authRes); err != nil {
		t.Fatalf("unmarshal AuthResult: %v", err)
	}
	if !authRes.OK || authRes.ProtocolVersion != wire.ProtocolVersion {
		t.Fatalf("AuthResult = %+v, want OK=true ProtocolVersion=%d", authRes, wire.ProtocolVersion)
	}

	if err := client.send(wire.Request{ID: "ping-1", Method: wire.MethodPing}); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	pingFrame := awaitFrame(t, client, 5*time.Second)
	if pingFrame.Error != "" {
		t.Fatalf("ping error: %s", pingFrame.Error)
	}
	var pingRes struct {
		Status          string `json:"status"`
		ProtocolVersion int    `json:"protocol_version"`
	}
	if err := json.Unmarshal(pingFrame.Result, &pingRes); err != nil {
		t.Fatalf("unmarshal ping result: %v", err)
	}
	if pingRes.Status != "pong" || pingRes.ProtocolVersion != wire.ProtocolVersion {
		t.Fatalf("ping result = %+v, want status=pong protocol_version=%d", pingRes, wire.ProtocolVersion)
	}
}

func TestDaemonServeStreamPipe(t *testing.T) {
	d, _, _ := newTestDaemon(t, "pipe-secret", 0)
	d.authHandshakeTimeout = 100 * time.Millisecond

	// 1. Valid auth + ping + client accounting over io.Pipe (non-net.Conn).
	clientPipe, serverPipe := newPipePair()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.ServeStream(serverPipe)
	}()

	client := newStreamWireClient(clientPipe)
	if err := client.send(authRequest("a1", "pipe-secret")); err != nil {
		t.Fatalf("send auth: %v", err)
	}
	authFrame := awaitStreamFrame(t, client, 2*time.Second)
	if authFrame.Error != "" {
		t.Fatalf("auth failed: %+v", authFrame)
	}

	if err := client.send(wire.Request{ID: "p1", Method: wire.MethodPing}); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	pingFrame := awaitStreamFrame(t, client, 2*time.Second)
	if pingFrame.ID != "p1" || pingFrame.Error != "" {
		t.Fatalf("ping frame = %+v, want id=p1 no error", pingFrame)
	}

	d.mu.Lock()
	clients, hadClient := d.clients, d.hadClient
	d.mu.Unlock()
	if clients != 1 || !hadClient {
		t.Fatalf("daemon accounting while connected: clients=%d hadClient=%v, want 1/true", clients, hadClient)
	}

	_ = clientPipe.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStream did not exit after client closed pipe")
	}

	d.mu.Lock()
	clientsAfter := d.clients
	d.mu.Unlock()
	if clientsAfter != 0 {
		t.Fatalf("daemon clients after close = %d, want 0", clientsAfter)
	}

	// 2. Handshake timeout on non-net.Conn stream when no auth frame is sent.
	idleClient, idleServer := newPipePair()
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		d.ServeStream(idleServer)
	}()
	select {
	case <-idleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStream did not enforce handshake timeout on io.Pipe")
	}
	_ = idleClient.Close()

	// 3. Bad token is rejected and stream closes.
	badClientPipe, badServerPipe := newPipePair()
	badDone := make(chan struct{})
	go func() {
		defer close(badDone)
		d.ServeStream(badServerPipe)
	}()
	badClient := newStreamWireClient(badClientPipe)
	if err := badClient.send(authRequest("bad-1", "wrong-token")); err != nil {
		t.Fatalf("send bad auth: %v", err)
	}
	badFrame := awaitStreamFrame(t, badClient, 2*time.Second)
	if badFrame.Error != authFailure {
		t.Fatalf("bad auth error = %q, want %q", badFrame.Error, authFailure)
	}
	select {
	case <-badDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStream did not exit after bad token")
	}
	_ = badClientPipe.Close()
}

func TestSessionsTakeoverDemotesPreviousControllerAndPreservesTurn(t *testing.T) {
	// Gate the streaming LLM response so we can perform a takeover mid-turn
	// and verify the in-flight turn completes without interruption while both
	// the demoted previous controller (now viewer) and the new controller
	// receive events.
	turnStarted := make(chan struct{}, 2)
	releaseTurn := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		select {
		case turnStarted <- struct{}{}:
		default:
		}
		<-releaseTurn
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"still running\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	t.Cleanup(func() {
		h.Close()
		_ = a.Exit()
	})
	sessionID := rt.SessionID()

	// Connect client A and client B via in-memory pipes directly to Hub.ServeConn.
	aClientPipe, aServerPipe := newPipePair()
	bClientPipe, bServerPipe := newPipePair()
	go h.ServeConn(aServerPipe)
	go h.ServeConn(bServerPipe)
	t.Cleanup(func() {
		_ = aClientPipe.Close()
		_ = bClientPipe.Close()
	})

	clientA := newStreamWireClient(aClientPipe)
	clientB := newStreamWireClient(bClientPipe)

	// Client A attaches as controller and subscribes to events.
	if err := clientA.send(wire.Request{
		ID:     "a-attach",
		Method: wire.MethodSessionsAttach,
		Params: mustJSON(wire.SessionsAttachParams{SessionID: sessionID}),
	}); err != nil {
		t.Fatalf("A attach send: %v", err)
	}
	attachResp := awaitResponseID(t, clientA, "a-attach", 3*time.Second)
	if attachResp.Error != "" {
		t.Fatalf("A attach error: %s", attachResp.Error)
	}

	if err := clientA.send(wire.Request{
		ID:     "a-sub",
		Method: wire.MethodEventsSubscribe,
		Params: mustJSON(wire.EventsSubscribeParams{FromSeq: 0}),
	}); err != nil {
		t.Fatalf("A subscribe send: %v", err)
	}
	if subResp := awaitResponseID(t, clientA, "a-sub", 3*time.Second); subResp.Error != "" {
		t.Fatalf("A subscribe error: %s", subResp.Error)
	}

	// Client A starts a turn (blocks on releaseTurn).
	if err := clientA.send(wire.Request{
		ID:     "a-send-1",
		Method: wire.MethodSend,
		Params: mustJSON(wire.SendParams{Request: agent.Request{Content: "hello mid-turn"}}),
	}); err != nil {
		t.Fatalf("A send: %v", err)
	}
	if sendResp := awaitResponseID(t, clientA, "a-send-1", 3*time.Second); sendResp.Error != "" {
		t.Fatalf("A send error: %s", sendResp.Error)
	}

	select {
	case <-turnStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight turn to reach mock LLM")
	}

	// Client B calls sessions_takeover while A's turn is in flight.
	if err := clientB.send(wire.Request{
		ID:     "b-takeover",
		Method: wire.MethodSessionsTakeover,
		Params: mustJSON(wire.SessionsTakeoverParams{SessionID: sessionID}),
	}); err != nil {
		t.Fatalf("B takeover send: %v", err)
	}

	// Verify B gets controller role in takeover result AND session_state{role:"controller"}.
	var bGotControllerState bool
	var takeoverResp rawWireFrame
	deadline := time.After(3 * time.Second)
	for takeoverResp.ID == "" || !bGotControllerState {
		select {
		case f := <-clientB.frames:
			if f.ID == "b-takeover" {
				takeoverResp = f
			} else if f.Method == wire.NotifySessionState {
				var st wire.SessionStateParams
				if json.Unmarshal(f.Params, &st) == nil && st.SessionID == sessionID && st.Role == RoleWireController {
					bGotControllerState = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for B takeover resp (%+v) and controller state (%v)", takeoverResp, bGotControllerState)
		}
	}
	if takeoverResp.Error != "" {
		t.Fatalf("B takeover error: %s", takeoverResp.Error)
	}
	var takeoverRes wire.SessionsAttachResult
	if err := json.Unmarshal(takeoverResp.Result, &takeoverRes); err != nil {
		t.Fatalf("unmarshal takeover result: %v", err)
	}
	if takeoverRes.Role != RoleWireController || takeoverRes.SessionID != sessionID {
		t.Fatalf("takeover result = %+v, want role=controller session=%s", takeoverRes, sessionID)
	}

	// Subscribe B so B also sees the in-flight turn finish.
	if err := clientB.send(wire.Request{
		ID:     "b-sub",
		Method: wire.MethodEventsSubscribe,
		Params: mustJSON(wire.EventsSubscribeParams{FromSeq: 0}),
	}); err != nil {
		t.Fatalf("B subscribe send: %v", err)
	}
	if subResp := awaitResponseID(t, clientB, "b-sub", 3*time.Second); subResp.Error != "" {
		t.Fatalf("B subscribe error: %s", subResp.Error)
	}

	// Release the in-flight turn so it finishes.
	close(releaseTurn)

	// Verify A received session_state{role: "viewer"} AND still receives the live turn output ("still running").
	var aDemotedToViewer bool
	var aSawTurnContent bool
	deadlineA := time.After(4 * time.Second)
	for !aDemotedToViewer || !aSawTurnContent {
		select {
		case f := <-clientA.frames:
			if f.Method == wire.NotifySessionState {
				var st wire.SessionStateParams
				if json.Unmarshal(f.Params, &st) == nil && st.SessionID == sessionID && st.Role == RoleWireViewer {
					aDemotedToViewer = true
				}
			} else if f.Method == wire.NotifyEvent {
				var ev wire.EventFrame
				if json.Unmarshal(f.Params, &ev) == nil && strings.Contains(ev.Content, "still running") {
					aSawTurnContent = true
				}
			}
		case <-deadlineA:
			t.Fatalf("timed out waiting on A: demoted=%v sawTurnContent=%v", aDemotedToViewer, aSawTurnContent)
		}
	}

	// Verify A is now rejected if it tries to send (controller-only RPC).
	if err := clientA.send(wire.Request{
		ID:     "a-send-denied",
		Method: wire.MethodSend,
		Params: mustJSON(wire.SendParams{Request: agent.Request{Content: "should fail"}}),
	}); err != nil {
		t.Fatalf("A denied send: %v", err)
	}
	deniedResp := awaitResponseID(t, clientA, "a-send-denied", 3*time.Second)
	if !strings.Contains(deniedResp.Error, "controller") {
		t.Fatalf("A send after demotion error = %q, want controller role rejection", deniedResp.Error)
	}

	// Verify B also saw the in-flight turn complete and can now drive the session.
	var bSawTurnContent bool
	deadlineB := time.After(4 * time.Second)
	for !bSawTurnContent {
		select {
		case f := <-clientB.frames:
			if f.Method == wire.NotifyEvent {
				var ev wire.EventFrame
				if json.Unmarshal(f.Params, &ev) == nil && strings.Contains(ev.Content, "still running") {
					bSawTurnContent = true
				}
			}
		case <-deadlineB:
			t.Fatal("timed out waiting for B to receive in-flight turn content")
		}
	}
}

func awaitResponseID(t *testing.T, client *streamWireClient, id string, timeout time.Duration) rawWireFrame {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-client.frames:
			if !ok {
				t.Fatalf("stream closed while waiting for response id %q", id)
			}
			if f.ID == id {
				return f
			}
		case <-deadline:
			t.Fatalf("timed out waiting for response id %q", id)
		}
	}
}
