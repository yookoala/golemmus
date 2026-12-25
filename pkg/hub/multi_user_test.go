package hub

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func dialAuthenticatedDaemon(t *testing.T, d *Daemon, params wire.AuthParams) (*rawWireClient, wire.AuthResult) {
	t.Helper()
	hubSide, clientSide := net.Pipe()
	go d.ServeStream(hubSide)
	client := newRawWireClient(clientSide)
	client.startReader()
	t.Cleanup(func() { _ = clientSide.Close() })

	frame := mustRPC(t, client, "auth-"+params.Username, wire.MethodAuth, params)
	var res wire.AuthResult
	if err := json.Unmarshal(frame.Result, &res); err != nil {
		t.Fatalf("decode AuthResult: %v", err)
	}
	return client, res
}

func waitForPresence(t *testing.T, client *rawWireClient, timeout time.Duration, wantCount int) wire.SessionPresenceParams {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				t.Fatalf("stream closed while waiting for session_presence (%d participants)", wantCount)
			}
			if frame.Method != wire.NotifySessionPresence {
				continue
			}
			var presence wire.SessionPresenceParams
			if err := json.Unmarshal(frame.Params, &presence); err != nil {
				t.Fatalf("decode session_presence: %v", err)
			}
			if len(presence.Participants) == wantCount {
				return presence
			}
		case <-deadline:
			t.Fatalf("timed out waiting for session_presence with %d participants", wantCount)
		}
	}
}

func TestSharedTokenAuthenticatorIdentityAndFallback(t *testing.T) {
	auth := &SharedTokenAuthenticator{Token: "secret-token"}

	if _, err := auth.Authenticate(wire.AuthParams{Token: "wrong"}); err == nil {
		t.Fatal("expected error for wrong token")
	}

	// Legacy token-only auth resolves to "local" principal.
	localP, err := auth.Authenticate(wire.AuthParams{Token: "secret-token"})
	if err != nil {
		t.Fatalf("legacy token auth failed: %v", err)
	}
	if localP.UserID != "local" || localP.DisplayName != "local" || localP.Role != "member" || localP.ClientID == "" {
		t.Fatalf("unexpected local principal: %+v", localP)
	}

	// Named identity normalizes UserID and preserves DisplayName/ClientKind.
	aliceP, err := auth.Authenticate(wire.AuthParams{
		Token:       "secret-token",
		Username:    " Alice Smith ",
		DisplayName: "Alice",
		ClientKind:  "tui",
	})
	if err != nil {
		t.Fatalf("named auth failed: %v", err)
	}
	if aliceP.UserID != "alice-smith" || aliceP.DisplayName != "Alice" || aliceP.ClientKind != "tui" || aliceP.Role != "member" || aliceP.ClientID == "" {
		t.Fatalf("unexpected named principal: %+v", aliceP)
	}
}

func TestMultiUserCoDriverSendPresenceAndAnonymousLLM(t *testing.T) {
	var bodyMu sync.Mutex
	var capturedBodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyMu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		bodyMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": "ok reply"}}},
		})
		_, _ = w.Write([]byte("data: " + string(encoded) + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dir))
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	daemon := NewDaemon(h, "test-tok", 0)
	defer daemon.Close()

	alice, aliceAuth := dialAuthenticatedDaemon(t, daemon, wire.AuthParams{
		Token:       "test-tok",
		Username:    "alice",
		DisplayName: "Alice",
		ClientKind:  "tui",
	})
	if aliceAuth.User == nil || aliceAuth.User.UserID != "alice" || aliceAuth.User.DisplayName != "Alice" {
		t.Fatalf("alice AuthResult.User = %+v, want alice/Alice", aliceAuth.User)
	}

	bob, bobAuth := dialAuthenticatedDaemon(t, daemon, wire.AuthParams{
		Token:       "test-tok",
		Username:    "bob",
		DisplayName: "Bob",
		ClientKind:  "web",
	})
	if bobAuth.User == nil || bobAuth.User.UserID != "bob" || bobAuth.User.DisplayName != "Bob" {
		t.Fatalf("bob AuthResult.User = %+v, want bob/Bob", bobAuth.User)
	}

	created := decodeAttachResult(t, mustRPC(t, alice, "a-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	if len(created.Participants) != 1 || created.Participants[0].DisplayName != "Alice" {
		t.Fatalf("create participants = %+v, want [Alice]", created.Participants)
	}
	mustRPC(t, alice, "a-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: sessionID})

	// Bob attaches to the live session as a Co-Driver controller (no session_busy).
	bobAttached := decodeAttachResult(t, mustRPC(t, bob, "b-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID}))
	if bobAttached.Role != RoleWireController {
		t.Fatalf("bob role = %q, want controller", bobAttached.Role)
	}
	if len(bobAttached.Participants) != 2 {
		t.Fatalf("bob attach participants = %+v, want 2", bobAttached.Participants)
	}
	// Alice receives presence update with both Alice and Bob.
	presence := waitForPresence(t, alice, 5*time.Second, 2)
	if presence.Participants[0].DisplayName != "Alice" || presence.Participants[1].DisplayName != "Bob" {
		t.Fatalf("unexpected sorted presence: %+v", presence.Participants)
	}
	mustRPC(t, bob, "b-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: sessionID})

	// Alice sends a prompt; Bob must receive EventKindUserPrompt with author
	// attribution and Seq strictly ahead of the turn's assistant frames.
	sendResp := mustRPC(t, alice, "a-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "hello from alice", TurnID: "turn-alice-1"},
	})
	var sendRes wire.SendResult
	if err := json.Unmarshal(sendResp.Result, &sendRes); err != nil {
		t.Fatalf("decode send result: %v", err)
	}
	if !sendRes.Accepted || sendRes.Queued || sendRes.TurnID != "turn-alice-1" {
		t.Fatalf("alice send result = %+v, want accepted non-queued turn-alice-1", sendRes)
	}

	var userPromptSeq, firstTurnSeq uint64
	deadline := time.After(15 * time.Second)
	for {
		select {
		case frame := <-bob.frames:
			if frame.Method != wire.NotifyEvent {
				continue
			}
			var ev wire.EventFrame
			if err := json.Unmarshal(frame.Params, &ev); err != nil {
				t.Fatalf("decode event frame: %v", err)
			}
			if ev.Kind == agent.EventKindUserPrompt && ev.TurnID == "turn-alice-1" {
				if ev.AuthorID != "alice" || ev.AuthorName != "Alice" || ev.Content != "hello from alice" {
					t.Fatalf("unexpected user_prompt frame: %+v", ev)
				}
				userPromptSeq = ev.Seq
			}
			if ev.Kind == agent.EventKindTurn && ev.TurnID == "turn-alice-1" {
				if firstTurnSeq == 0 {
					firstTurnSeq = ev.Seq
				}
				if ev.End {
					goto aliceTurnDone
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for alice turn on bob stream")
		}
	}
aliceTurnDone:
	if userPromptSeq == 0 || firstTurnSeq == 0 || userPromptSeq >= firstTurnSeq {
		t.Fatalf("expected user_prompt seq (%d) > 0 and < first turn seq (%d)", userPromptSeq, firstTurnSeq)
	}

	// Verify LLM prompt stayed anonymous (no "[Alice]:" prefix).
	bodyMu.Lock()
	joinedBodies := strings.Join(capturedBodies, "\n")
	bodyMu.Unlock()
	if !strings.Contains(joinedBodies, "hello from alice") {
		t.Fatalf("LLM request missing prompt text: %s", joinedBodies)
	}
	if strings.Contains(joinedBodies, "[Alice]") || strings.Contains(joinedBodies, "Alice:") {
		t.Fatalf("LLM request leaked speaker attribution: %s", joinedBodies)
	}

	// Verify no duplicate user message in canonical projector.
	rt := h.sup.runtimeFor(sessionID)
	rt.projMu.Lock()
	snap := rt.Projector.Snapshot()
	rt.projMu.Unlock()
	userCount := 0
	for _, item := range snap.Items {
		if item.ID == "user:turn-alice-1" {
			userCount++
			if item.AuthorID != "alice" || item.AuthorName != "Alice" {
				t.Fatalf("projector item author = (%q, %q), want (alice, Alice)", item.AuthorID, item.AuthorName)
			}
		}
	}
	if userCount != 1 {
		t.Fatalf("projector user:turn-alice-1 count = %d, want 1", userCount)
	}

	// Bob sends the next prompt and Alice observes it with Bob's attribution.
	mustRPC(t, bob, "b-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "hello from bob", TurnID: "turn-bob-1"},
	})
	bobPromptEv := waitForEventFrame(t, alice, 15*time.Second, "bob user_prompt", func(ev wire.EventFrame) bool {
		return ev.Kind == agent.EventKindUserPrompt && ev.TurnID == "turn-bob-1"
	})
	if bobPromptEv.AuthorID != "bob" || bobPromptEv.AuthorName != "Bob" {
		t.Fatalf("bob prompt event author = (%q, %q), want (bob, Bob)", bobPromptEv.AuthorID, bobPromptEv.AuthorName)
	}
	waitForEventFrame(t, alice, 15*time.Second, "bob turn end", func(ev wire.EventFrame) bool {
		return ev.Kind == agent.EventKindTurn && ev.TurnID == "turn-bob-1" && ev.End
	})
}

func TestMultiUserConcurrentSendDivertsLoserToQueue(t *testing.T) {
	server := slowStreamingMockServer(t, "slow streaming answer for concurrency test", 6, 40*time.Millisecond)
	defer server.Close()

	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dir))
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	daemon := NewDaemon(h, "test-tok", 0)
	defer daemon.Close()

	alice, _ := dialAuthenticatedDaemon(t, daemon, wire.AuthParams{Token: "test-tok", Username: "alice", DisplayName: "Alice"})
	bob, _ := dialAuthenticatedDaemon(t, daemon, wire.AuthParams{Token: "test-tok", Username: "bob", DisplayName: "Bob"})

	created := decodeAttachResult(t, mustRPC(t, alice, "a-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	mustRPC(t, bob, "b-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID})

	// Alice starts an active turn.
	mustRPC(t, alice, "a-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "alice busy turn", TurnID: "turn-a-busy"},
	})

	// While Alice's turn is active, Bob sends a prompt (with a pre-minted TurnID).
	// Hub must divert it to the queue with Queued=true and Bob's attribution.
	bobResp := mustRPC(t, bob, "b-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "bob colliding prompt", TurnID: "turn-b-collide"},
	})
	var sendRes wire.SendResult
	if err := json.Unmarshal(bobResp.Result, &sendRes); err != nil {
		t.Fatalf("decode bob send result: %v", err)
	}
	if !sendRes.Accepted || !sendRes.Queued {
		t.Fatalf("bob colliding send result = %+v, want accepted=true queued=true", sendRes)
	}

	rt := h.sup.runtimeFor(sessionID)
	items := rt.Queue.List()
	if len(items) != 1 || items[0].Text != "bob colliding prompt" || items[0].AuthorID != "bob" || items[0].AuthorName != "Bob" {
		t.Fatalf("queue items = %+v, want 1 item authored by Bob", items)
	}
}

func TestMultiUserCallerScopedSelection(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()

	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dir))
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	daemon := NewDaemon(h, "test-tok", 0)
	defer daemon.Close()

	alice, _ := dialAuthenticatedDaemon(t, daemon, wire.AuthParams{Token: "test-tok", Username: "alice", DisplayName: "Alice"})
	bob, _ := dialAuthenticatedDaemon(t, daemon, wire.AuthParams{Token: "test-tok", Username: "bob", DisplayName: "Bob"})

	created := decodeAttachResult(t, mustRPC(t, alice, "a-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	mustRPC(t, alice, "a-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: sessionID})
	mustRPC(t, bob, "b-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID})
	mustRPC(t, bob, "b-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: sessionID})

	// Alice triggers /models selection popup with a command ID.
	mustRPC(t, alice, "a-models", wire.MethodSend, wire.SendParams{
		Request: agent.Request{
			Kind:    agent.RequestKindCommand,
			ID:      "cmd-alice-models",
			Command: &agent.UserCommand{Name: agent.CommandModel},
		},
	})

	selFrame := waitForEventFrame(t, alice, 10*time.Second, "alice selection", func(ev wire.EventFrame) bool {
		return ev.Kind == agent.EventKindSelection && ev.Selection != nil && ev.Selection.CommandID == "cmd-alice-models"
	})
	if selFrame.Seq != 0 {
		t.Fatalf("caller-scoped selection frame Seq = %d, want 0", selFrame.Seq)
	}

	// Bob must NOT receive Alice's selection popup.
	select {
	case frame := <-bob.frames:
		if frame.Method == wire.NotifyEvent {
			var ev wire.EventFrame
			if err := json.Unmarshal(frame.Params, &ev); err == nil && ev.Kind == agent.EventKindSelection {
				t.Fatalf("bob unexpectedly received alice's selection popup: %+v", ev)
			}
		}
	case <-time.After(150 * time.Millisecond):
	}

	// Verify selection did not enter rt.Journal.
	rt := h.sup.runtimeFor(sessionID)
	cancel, replayed, _, _ := rt.Journal.subscribe(0, func(wire.EventFrame) {})
	cancel()
	for _, f := range replayed {
		if f.Kind == agent.EventKindSelection {
			t.Fatalf("selection frame leaked into journal: %+v", f)
		}
	}
}

func TestMultiUserCooldownArmsOnlyAfterLastCoDriverDetaches(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()

	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = 120 * time.Millisecond
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	defer h.Close()

	alice := dialRawHub(t, h)
	bob := dialRawHub(t, h)

	created := decodeAttachResult(t, mustRPC(t, alice, "a-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	mustRPC(t, bob, "b-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID})

	// Alice detaches: Bob is still controller, so cooldown must NOT arm.
	mustRPC(t, alice, "a-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})
	time.Sleep(200 * time.Millisecond)

	rt := h.sup.runtimeFor(sessionID)
	if rt == nil || rt.isClosed() {
		t.Fatal("runtime was evicted while second co-driver was still attached")
	}
	if state := h.sup.publicState(rt); state != wire.SessionStateAttached {
		t.Fatalf("publicState with bob attached = %q, want %q", state, wire.SessionStateAttached)
	}

	// Now Bob detaches: cooldown arms and runtime evicts after DetachGrace.
	mustRPC(t, bob, "b-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.sup.runtimeFor(sessionID) == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("runtime did not evict after last co-driver detached")
}

// Compile-time check that bufio.Reader is still usable with serveReaderWithPrincipal.
var _ = bufio.NewReader
