package hub

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func sendRawRPC(t *testing.T, conn net.Conn, reader *bufio.Reader, id, method string, params any) wire.Response {
	t.Helper()
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal %s params: %v", method, err)
		}
		rawParams = b
	}
	reqBytes, err := json.Marshal(wire.Request{ID: id, Method: method, Params: rawParams})
	if err != nil {
		t.Fatalf("marshal %s request: %v", method, err)
	}
	if _, err := conn.Write(append(reqBytes, '\n')); err != nil {
		t.Fatalf("write %s: %v", method, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	_ = conn.SetReadDeadline(deadline)
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read response for %s: %v", method, err)
		}
		var resp wire.Response
		if err := json.Unmarshal(line, &resp); err == nil && resp.ID == id {
			return resp
		}
	}
}

func TestHubPauseUnpauseRPCAndRoleGating(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	defer a.Exit()

	rt, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub: %v", err)
	}
	defer h.Close()

	// Controller connection.
	hubCtrl, ctrlConn := net.Pipe()
	go h.ServeConn(hubCtrl)
	defer ctrlConn.Close()
	ctrlReader := bufio.NewReader(ctrlConn)

	attachResp := sendRawRPC(t, ctrlConn, ctrlReader, "1", wire.MethodSessionsAttach, wire.SessionsAttachParams{
		SessionID: rt.SessionID(),
	})
	if attachResp.Error != "" {
		t.Fatalf("attach error: %s", attachResp.Error)
	}

	// Viewer connection.
	hubView, viewConn := net.Pipe()
	go h.ServeConn(hubView)
	defer viewConn.Close()
	viewReader := bufio.NewReader(viewConn)

	viewResp := sendRawRPC(t, viewConn, viewReader, "v1", wire.MethodSessionsView, wire.SessionsSessionParams{
		SessionID: rt.SessionID(),
	})
	if viewResp.Error != "" {
		t.Fatalf("view error: %s", viewResp.Error)
	}

	// Viewer cannot call pause or unpause.
	if resp := sendRawRPC(t, viewConn, viewReader, "v2", wire.MethodPause, nil); resp.Error == "" {
		t.Fatal("expected viewer pause RPC to be rejected")
	}
	if resp := sendRawRPC(t, viewConn, viewReader, "v3", wire.MethodUnpause, nil); resp.Error == "" {
		t.Fatal("expected viewer unpause RPC to be rejected")
	}

	// Controller pauses idle session -> immediately paused.
	pauseResp := sendRawRPC(t, ctrlConn, ctrlReader, "2", wire.MethodPause, nil)
	if pauseResp.Error != "" {
		t.Fatalf("pause error: %s", pauseResp.Error)
	}
	var status agent.PauseStatus
	if err := json.Unmarshal(pauseResp.Result, &status); err != nil {
		t.Fatalf("unmarshal pause status: %v", err)
	}
	if status.State != agent.PauseStatePaused {
		t.Fatalf("pause state = %q, want paused", status.State)
	}

	// Paused runtime counts as having active work (non-evictable during sleep).
	if !rt.hasActiveWork() {
		t.Fatal("expected paused runtime to report hasActiveWork() == true")
	}

	// Newly viewing client immediately receives PauseState in SessionsAttachResult.
	hubView2, view2Conn := net.Pipe()
	go h.ServeConn(hubView2)
	defer view2Conn.Close()
	view2Reader := bufio.NewReader(view2Conn)
	view2Resp := sendRawRPC(t, view2Conn, view2Reader, "v2-1", wire.MethodSessionsView, wire.SessionsSessionParams{
		SessionID: rt.SessionID(),
	})
	if view2Resp.Error != "" {
		t.Fatalf("view2 error: %s", view2Resp.Error)
	}
	var attachRes wire.SessionsAttachResult
	if err := json.Unmarshal(view2Resp.Result, &attachRes); err != nil {
		t.Fatalf("unmarshal attach result: %v", err)
	}
	if attachRes.PauseState != string(agent.PauseStatePaused) {
		t.Fatalf("attach PauseState = %q, want %q", attachRes.PauseState, agent.PauseStatePaused)
	}

	// Normal human prompt while paused is rejected with clear message.
	sendResp := sendRawRPC(t, ctrlConn, ctrlReader, "3", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "hello while paused", TurnID: "turn-paused-reject"},
	})
	if !strings.Contains(sendResp.Error, "session is paused") {
		t.Fatalf("send while paused error = %q, want message mentioning 'session is paused'", sendResp.Error)
	}

	// Controller unpauses -> back to active.
	unpauseResp := sendRawRPC(t, ctrlConn, ctrlReader, "4", wire.MethodUnpause, nil)
	if unpauseResp.Error != "" {
		t.Fatalf("unpause error: %s", unpauseResp.Error)
	}
	if err := json.Unmarshal(unpauseResp.Result, &status); err != nil {
		t.Fatalf("unmarshal unpause status: %v", err)
	}
	if status.State != agent.PauseStateActive {
		t.Fatalf("unpause state = %q, want active", status.State)
	}
}

func TestTurnHookDefersBranchOutAndAutoAdvanceWhilePaused(t *testing.T) {
	q := NewQueue()
	q.SetPaused(false)
	_, err := q.Add("first queued task")
	if err != nil {
		t.Fatalf("queue add: %v", err)
	}

	var paused atomic.Bool
	paused.Store(true)

	var dispatched atomic.Int32
	dispatchedCh := make(chan struct{}, 4)
	hook := newTurnHook(q)
	hook.isPaused = paused.Load
	hook.dispatch = func(item QueueItem, turnID string) error {
		dispatched.Add(1)
		dispatchedCh <- struct{}{}
		return nil
	}

	// Turn ends while paused -> must defer auto-advance.
	hook.onTurnIdle("turn-1", agent.TurnPhaseCompleted)
	if dispatched.Load() != 0 {
		t.Fatalf("dispatched %d times while paused, want 0", dispatched.Load())
	}

	// Unpause -> deferred idle boundary re-evaluates and dispatches asynchronously.
	paused.Store(false)
	hook.onUnpause()
	select {
	case <-dispatchedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for async dispatch after unpause (dispatched=%d)", dispatched.Load())
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatched %d times after unpause, want 1", dispatched.Load())
	}
}
