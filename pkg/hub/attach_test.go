package hub

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

// slowStreamingMockServer streams its reply in delayed chunks so a test can act
// on the hub while a turn is still running.
func slowStreamingMockServer(t *testing.T, text string, chunks int, delay time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		flusher, canFlush := writer.(http.Flusher)
		if canFlush {
			flusher.Flush()
		}
		per := (len(text) + chunks - 1) / chunks
		for start := 0; start < len(text); start += per {
			end := start + per
			if end > len(text) {
				end = len(text)
			}
			encoded, err := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": text[start:end]}}},
			})
			if err != nil {
				t.Errorf("encode stream chunk: %v", err)
				return
			}
			fmt.Fprintf(writer, "data: %s\n\n", encoded)
			if canFlush {
				flusher.Flush()
			}
			time.Sleep(delay)
		}
		fmt.Fprint(writer, "data: [DONE]\n\n")
		if canFlush {
			flusher.Flush()
		}
	}))
}

// dialRawHub opens a raw wire client on a hub-level hub connection. The client
// is closed when the test ends, exercising the hub's transport-close path.
func dialRawHub(t *testing.T, h *Hub) *rawWireClient {
	t.Helper()
	hubSide, clientSide := net.Pipe()
	go h.ServeConn(hubSide)
	client := newRawWireClient(clientSide)
	client.startReader()
	t.Cleanup(func() { clientSide.Close() })
	return client
}

// rpcRoundTrip sends one request and returns its response frame, buffering any
// event or status notifications that interleave with it.
func rpcRoundTrip(t *testing.T, client *rawWireClient, id, method string, params any) rawWireFrame {
	t.Helper()
	if err := client.send(hubRequest(id, method, params)); err != nil {
		t.Fatalf("%s send: %v", method, err)
	}
	deadline := time.After(15 * time.Second)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				t.Fatalf("%s response: the hub closed the stream", method)
			}
			if frame.ID == id {
				return frame
			}
		case <-deadline:
			t.Fatalf("%s: no response within the deadline", method)
		}
	}
}

// mustRPC fails when a call the connection is allowed to make reports an error.
func mustRPC(t *testing.T, client *rawWireClient, id, method string, params any) rawWireFrame {
	t.Helper()
	frame := rpcRoundTrip(t, client, id, method, params)
	if frame.Error != "" {
		t.Fatalf("%s: unexpected error %q", method, frame.Error)
	}
	return frame
}

// waitForEventFrame waits on one client's event stream for a frame matching the
// predicate, failing after the timeout.
func waitForEventFrame(t *testing.T, client *rawWireClient, timeout time.Duration, description string, match func(wire.EventFrame) bool) wire.EventFrame {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				t.Fatalf("the hub closed the stream while waiting for %s", description)
			}
			if frame.ID != "" || frame.Method != wire.NotifyEvent {
				continue
			}
			var event wire.EventFrame
			if err := json.Unmarshal(frame.Params, &event); err != nil {
				continue
			}
			if match(event) {
				return event
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", description)
		}
	}
}

// sessionRuntimeInfo asks for one session's sessions_list entry through an
// already-connected raw client.
func sessionRuntimeInfo(t *testing.T, client *rawWireClient, callID, sessionID string) wire.SessionRuntimeInfo {
	t.Helper()
	frame := mustRPC(t, client, callID, wire.MethodSessionsList, wire.SessionsListParams{})
	var infos []wire.SessionRuntimeInfo
	if err := json.Unmarshal(frame.Result, &infos); err != nil {
		t.Fatalf("decode sessions_list: %v", err)
	}
	for _, info := range infos {
		if info.ID == sessionID {
			return info
		}
	}
	t.Fatalf("sessions_list omits session %s: %+v", sessionID, infos)
	return wire.SessionRuntimeInfo{}
}

// decodeAttachResult decodes one sessions_attach result.
func decodeAttachResult(t *testing.T, frame rawWireFrame) wire.SessionsAttachResult {
	t.Helper()
	var result wire.SessionsAttachResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode sessions_attach result: %v", err)
	}
	return result
}

// TestControllerClaimAndViewerRejections walks the complete role gate over the
// dispatch table: a second attach on a live session reports session_busy, a
// viewer may use every viewer-allowed method and is refused every
// controller-only method, and detach semantics hold for controllers and viewers
// separately. It also pins the cold (closed-row) attach handshake shape.
func TestControllerClaimAndViewerRejections(t *testing.T) {
	server := streamingMockServer(t, "claim answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "c-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	sessionID := created.SessionID
	if sessionID == "" || created.Role != RoleWireController {
		t.Fatalf("sessions_create result = %+v, want session id and controller role", created)
	}
	mustRPC(t, controller, "c-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{})
	mustRPC(t, controller, "c-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "claim prompt", TurnID: "claim-turn"},
	})
	waitForEventFrame(t, controller, 15*time.Second, "the claim turn's end event", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "claim-turn"
	})

	// A second connection cannot claim the live session out from under its
	// controller: attach reports the typed busy reason.
	second := dialRawHub(t, h)
	if frame := rpcRoundTrip(t, second, "b-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID}); frame.Error == "" ||
		!strings.Contains(frame.Error, sessionBusyReason) {
		t.Fatalf("attach on a live session = %q, want a %s rejection", frame.Error, sessionBusyReason)
	}

	// It may take the viewer role instead.
	viewFrame := mustRPC(t, second, "b-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionID})
	viewResult := decodeAttachResult(t, viewFrame)
	if viewResult.Role != RoleWireViewer || viewResult.SessionID != sessionID {
		t.Fatalf("sessions_view result = %+v, want the viewer role on session %s", viewResult, sessionID)
	}

	// Every controller-only method is refused with a role error (attach keeps
	// its busy semantics rather than a role error).
	controllerOnly := []struct {
		method string
		params any
	}{
		{wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "viewer send", TurnID: "viewer-turn"}}},
		{wire.MethodTerminate, nil},
		{wire.MethodBackgroundSubagents, nil},
		{wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: "gate-probe"}},
		{wire.MethodRestoreReject, wire.RestoreRejectParams{AttachID: "gate-probe"}},
	}
	for i, probe := range controllerOnly {
		frame := rpcRoundTrip(t, second, fmt.Sprintf("b-gate-%d", i), probe.method, probe.params)
		if frame.Error == "" || !strings.Contains(frame.Error, "controller") {
			t.Fatalf("%s from a viewer = %q, want a controller-role rejection", probe.method, frame.Error)
		}
	}
	if frame := rpcRoundTrip(t, second, "b-attach-2", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID}); frame.Error == "" ||
		!strings.Contains(frame.Error, sessionBusyReason) {
		t.Fatalf("attach from a viewer of the same session = %q, want %s", frame.Error, sessionBusyReason)
	}

	// Every viewer-allowed method succeeds, including the hub-global data RPCs.
	viewerAllowed := []struct {
		method string
		params any
	}{
		{wire.MethodPing, nil},
		{wire.MethodTranscriptTail, wire.TranscriptTailParams{Limit: 10}},
		{wire.MethodCommandsList, nil},
		{wire.MethodSessionsList, wire.SessionsListParams{Directory: directory}},
		{wire.MethodSessionsDirectories, struct{}{}},
		{wire.MethodSessionsNewestAvailable, wire.NewestAvailableParams{Directory: directory}},
		{wire.MethodPromptHistoryRecord, wire.PromptHistoryRecordParams{Content: "viewer recorded prompt"}},
		{wire.MethodPromptHistoryList, nil},
		{wire.MethodSettingsGet, nil},
		{wire.MethodSettingsSet, wire.SettingsSetParams{Key: "theme", Value: "dark"}},
		{wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 1}},
		{wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionID}},
	}
	for i, probe := range viewerAllowed {
		mustRPC(t, second, fmt.Sprintf("b-allowed-%d", i), probe.method, probe.params)
	}
	// A viewer's sessions_detach removes only its own viewer role: the runtime
	// stays live for its controller.
	mustRPC(t, second, "b-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})
	if frame := rpcRoundTrip(t, second, "b-after-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "still not controller", TurnID: "viewer-turn-2"},
	}); frame.Error == "" || !strings.Contains(frame.Error, "controller") {
		t.Fatalf("send after viewer detach = %q, want a controller-role rejection", frame.Error)
	}
	if info := sessionRuntimeInfo(t, second, "b-list-live", sessionID); !info.Live || info.State != wire.SessionStateAttached {
		t.Fatalf("session state after a viewer detach = %+v, want the runtime to stay attached", info)
	}

	// The controller detaches: the runtime goes idle in cooldown, then a re-attach
	// within cooldown returns a live-join controller result.
	mustRPC(t, controller, "c-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})
	waitFor(t, "the default runtime to report idle", func() bool {
		runtime := h.sup.runtimeFor(sessionID)
		return runtime != nil && h.sup.publicState(runtime) == wire.SessionStateIdle
	})
	reattach := decodeAttachResult(t, mustRPC(t, controller, "c-reattach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID}))
	if reattach.Role != RoleWireController || reattach.SessionID != sessionID || reattach.AttachSeq == 0 {
		t.Fatalf("live-join result = %+v, want the controller role with a journal cursor", reattach)
	}
	if runtime := h.sup.runtimeFor(sessionID); runtime == nil || h.sup.publicState(runtime) != wire.SessionStateAttached {
		t.Fatalf("re-attach did not return the runtime to attached: %+v", runtime)
	}

	// A cold attach on a closed row opens an internally restoring runtime (reporting
	// public state attached), holds the controller claim for its conn (busy for
	// others, viewer allowed), and completes through the unchanged restore_commit protocol.
	row := createConversationRow(t, database, directory, "cold attach row")
	cold := dialRawHub(t, h)
	coldResult := decodeAttachResult(t, mustRPC(t, cold, "cold-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	if coldResult.AttachID == "" || coldResult.Role != RoleWireController ||
		coldResult.Session == nil || coldResult.Session.ID != row.ID {
		t.Fatalf("cold attach result = %+v, want a PrepareRestore-shaped claim", coldResult)
	}
	if runtime := h.sup.runtimeFor(row.ID); runtime == nil || !runtime.isRestoring() || h.sup.publicState(runtime) != wire.SessionStateAttached {
		t.Fatalf("cold attach runtime = %v, want restoring=true and public state=%q", runtime, wire.SessionStateAttached)
	}
	if frame := rpcRoundTrip(t, second, "cold-busy", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}); frame.Error == "" ||
		!strings.Contains(frame.Error, sessionBusyReason) {
		t.Fatalf("attach during restoring = %q, want %s", frame.Error, sessionBusyReason)
	}
	mustRPC(t, second, "cold-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: row.ID})
	commit := mustRPC(t, cold, "cold-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: coldResult.AttachID})
	var commitResult wire.PrepareRestoreResult
	if err := json.Unmarshal(commit.Result, &commitResult); err != nil {
		t.Fatalf("decode restore_commit result: %v", err)
	}
	if commitResult.AttachID != coldResult.AttachID || commitResult.Session.ID != row.ID {
		t.Fatalf("restore_commit result = %+v, want the cold attach's handoff %s", commitResult, coldResult.AttachID)
	}
	if info := sessionRuntimeInfo(t, second, "b-list-cold", row.ID); info.State != wire.SessionStateAttached || !info.Live {
		t.Fatalf("cold-attached session after commit = %+v, want attached", info)
	}
}

// TestDetachGraceKeepAliveAndReattach pins the grace lifecycle while a turn is
// in flight: the controller detaches mid-turn, the turn completes and persists,
// the lease keeps renewing, a viewer keeps streaming, and a re-attach within
// grace returns the runtime to live with its agent still running.
func TestDetachGraceKeepAliveAndReattach(t *testing.T) {
	server := slowStreamingMockServer(t, "grace keepalive answer", 10, 120*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.DetachGrace = 15 * time.Second
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "g-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	sessionID := created.SessionID
	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "v-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionID})
	mustRPC(t, viewer, "v-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, controller, "g-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "grace keepalive prompt", TurnID: "grace-turn"},
	})
	// The turn is still streaming (10 chunks at 120ms); detach while it runs.
	mustRPC(t, controller, "g-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})
	waitFor(t, "the running state while the turn is in flight", func() bool {
		runtime := h.sup.runtimeFor(sessionID)
		return runtime != nil && h.sup.publicState(runtime) == wire.SessionStateRunning
	})

	// The in-flight turn completes despite the detach, and the viewer keeps
	// streaming it.
	waitForEventFrame(t, viewer, 15*time.Second, "the detached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "grace-turn"
	})

	// The completed turn was persisted, and the lease is still the hub's.
	var row db.ConversationSession
	waitFor(t, "the detached runtime's persisted turn", func() bool {
		var loadErr error
		row, loadErr = database.GetConversationSession(sessionID, "")
		return loadErr == nil && strings.Contains(string(row.Transcript), "grace keepalive answer")
	})
	if row.LeaseToken == "" || row.LeaseExpiresAt == nil || !row.LeaseExpiresAt.After(time.Now()) {
		t.Fatalf("detached session lease = %+v, want the hub lease renewed throughout grace", row)
	}
	if info := sessionRuntimeInfo(t, viewer, "v-list", sessionID); info.Live || info.State != wire.SessionStateIdle {
		t.Fatalf("sessions_list after turn with viewer only = %+v, want idle (live=false)", info)
	}

	// Re-attach within grace: same runtime, controller role, agent still
	// running (a new turn streams through it).
	rejoin := decodeAttachResult(t, mustRPC(t, controller, "g-rejoin", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionID}))
	if rejoin.Role != RoleWireController || rejoin.AttachSeq == 0 {
		t.Fatalf("re-attach result = %+v, want a live-join controller claim", rejoin)
	}
	if runtime := h.sup.runtimeFor(sessionID); runtime == nil || h.sup.publicState(runtime) != wire.SessionStateAttached {
		t.Fatal("re-attach did not restore the attached state")
	}
	mustRPC(t, controller, "g-send-2", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "post rejoin prompt", TurnID: "grace-turn-2"},
	})
	waitForEventFrame(t, viewer, 15*time.Second, "the post-rejoin turn's end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "grace-turn-2"
	})
}

// TestGraceExpiryClosesRuntimeAndReleasesLease pins the expiry side with a
// short injectable grace: nobody re-attaches, the runtime final-saves, releases
// its lease, drops out of the registry, and the row becomes cleanly
// resumable — no lease-skip window.
func TestGraceExpiryClosesRuntimeAndReleasesLease(t *testing.T) {
	server := streamingMockServer(t, "expiry answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.DetachGrace = 2 * time.Second
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	row := createConversationRow(t, database, directory, "expiry session row")
	client := dialRawHub(t, h)
	attached := decodeAttachResult(t, mustRPC(t, client, "x-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	mustRPC(t, client, "x-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})
	mustRPC(t, client, "x-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, client, "x-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "expiry prompt", TurnID: "expiry-turn"},
	})
	waitForEventFrame(t, client, 15*time.Second, "the attached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "expiry-turn"
	})
	waitFor(t, "the attached runtime's persisted turn and lease", func() bool {
		current, loadErr := database.GetConversationSession(row.ID, "")
		return loadErr == nil && strings.Contains(current.Preview, "expiry prompt") && current.LeaseToken != ""
	})

	mustRPC(t, client, "x-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: row.ID})
	waitFor(t, "the attached runtime to report idle", func() bool {
		runtime := h.sup.runtimeFor(row.ID)
		return runtime != nil && h.sup.publicState(runtime) == wire.SessionStateIdle
	})
	// Nobody re-attaches and the connection goes away: the grace timer expires.
	client.conn.Close()

	waitFor(t, "the grace-expired runtime to leave the registry", func() bool {
		return h.sup.runtimeFor(row.ID) == nil
	})
	var closed db.ConversationSession
	waitFor(t, "the grace-expired lease release", func() bool {
		var loadErr error
		closed, loadErr = database.GetConversationSession(row.ID, "")
		return loadErr == nil && closed.LeaseToken == "" && closed.LeaseExpiresAt == nil
	})
	if !strings.Contains(closed.Preview, "expiry prompt") {
		t.Fatalf("grace-expired row = %q, want the final save of the attached session", closed.Preview)
	}

	// The row is cleanly resumable: it is newest-available (no lease-skip), and
	// a fresh cold attach opens a new restoring runtime over the same row.
	probe := dialRawHub(t, h)
	newest := mustRPC(t, probe, "p-newest", wire.MethodSessionsNewestAvailable, wire.NewestAvailableParams{Directory: directory})
	var available wire.NewestAvailableResult
	if err := json.Unmarshal(newest.Result, &available); err != nil {
		t.Fatalf("decode sessions_newest_available: %v", err)
	}
	if !available.Available || available.Session.ID != row.ID {
		t.Fatalf("post-grace resume pick = %+v, want row %s available without a lease-skip", available, row.ID)
	}
	reopened := decodeAttachResult(t, mustRPC(t, probe, "p-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	if reopened.AttachID == "" || reopened.Session == nil || reopened.Session.ID != row.ID {
		t.Fatalf("post-grace attach = %+v, want a cold attach handoff over the same row", reopened)
	}
}

// TestShutdownSavesAllRuntimes pins shutdown-all: the shutdown RPC final-saves
// every runtime — including a detached, attached one — and releases every
// lease.
func TestShutdownSavesAllRuntimes(t *testing.T) {
	server := streamingMockServer(t, "shutdown all answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	hookDone := make(chan struct{})
	h.SetShutdownHook(func() {
		h.Close()
		select {
		case <-hookDone:
		default:
			close(hookDone)
		}
	})
	defer h.Close()

	first := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, first, "s1-create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	firstID := created.SessionID
	if firstID == "" {
		t.Fatal("sessions_create returned empty session id")
	}
	mustRPC(t, first, "s1-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{})
	mustRPC(t, first, "s1-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "shutdown prompt one", TurnID: "shutdown-turn-1"},
	})
	waitForEventFrame(t, first, 15*time.Second, "the first runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "shutdown-turn-1"
	})

	secondRow := createConversationRow(t, database, directory, "shutdown second session")
	second := dialRawHub(t, h)
	attached := decodeAttachResult(t, mustRPC(t, second, "s2-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: secondRow.ID}))
	mustRPC(t, second, "s2-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})
	mustRPC(t, second, "s2-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, second, "s2-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "shutdown prompt two", TurnID: "shutdown-turn-2"},
	})
	waitForEventFrame(t, second, 15*time.Second, "the attached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "shutdown-turn-2"
	})
	mustRPC(t, second, "s2-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: secondRow.ID})
	waitFor(t, "the attached runtime to report idle before shutdown", func() bool {
		runtime := h.sup.runtimeFor(secondRow.ID)
		return runtime != nil && h.sup.publicState(runtime) == wire.SessionStateIdle
	})

	mustRPC(t, first, "s-shutdown", wire.MethodShutdown, nil)
	select {
	case <-hookDone:
	case <-time.After(15 * time.Second):
		t.Fatal("the shutdown hook did not run after the shutdown RPC")
	}

	for _, sessionID := range []string{firstID, secondRow.ID} {
		var row db.ConversationSession
		waitFor(t, "the shutdown final save of "+sessionID, func() bool {
			var loadErr error
			row, loadErr = database.GetConversationSession(sessionID, "")
			return loadErr == nil && row.LeaseToken == "" && row.LeaseExpiresAt == nil
		})
		if !strings.Contains(row.Preview, "shutdown prompt") {
			t.Fatalf("shutdown-saved row %s = %q, want the persisted prompt", sessionID, row.Preview)
		}
	}
	if count := h.sup.runtimeCount(); count != 0 {
		t.Fatalf("supervisor runtime count after shutdown = %d, want every runtime closed", count)
	}
}

// TestViewerDepartureReArmsExpiredDetachGrace pins reviewer finding F1: when
// the detach grace expires while a viewer is attached, expireGrace leaves the
// runtime alone — and the departing viewer must re-arm that grace, or the
// uncontrolled runtime stays registered detached forever with its heartbeat
// renewing the lease and holding its MaxLiveRuntimes slot.
func TestViewerDepartureReArmsExpiredDetachGrace(t *testing.T) {
	server := streamingMockServer(t, "viewer rearm answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.DetachGrace = 2 * time.Second
	cfg.MaxLiveRuntimes = 1
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	row := createConversationRow(t, database, directory, "viewer rearm row")
	controller := dialRawHub(t, h)
	attached := decodeAttachResult(t, mustRPC(t, controller, "v-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	mustRPC(t, controller, "v-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})
	mustRPC(t, controller, "v-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, controller, "v-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "viewer rearm prompt", TurnID: "viewer-rearm-turn"},
	})
	waitForEventFrame(t, controller, 15*time.Second, "the attached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "viewer-rearm-turn"
	})
	waitFor(t, "the attached runtime's lease", func() bool {
		current, loadErr := database.GetConversationSession(row.ID, "")
		return loadErr == nil && current.LeaseToken != ""
	})

	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "v-view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: row.ID})
	mustRPC(t, controller, "v-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: row.ID})
	waitFor(t, "the idle runtime state", func() bool {
		runtime := h.sup.runtimeFor(row.ID)
		return runtime != nil && h.sup.publicState(runtime) == wire.SessionStateIdle
	})
	controller.conn.Close()

	// The grace window elapses while the viewer is still attached: the runtime is
	// kept warm in memory, heartbeat renewing its lease, while reporting idle.
	time.Sleep(cfg.DetachGrace + time.Second)
	runtime := h.sup.runtimeFor(row.ID)
	if runtime == nil {
		t.Fatal("the runtime closed while its viewer was still attached")
	}
	if state := h.sup.publicState(runtime); state != wire.SessionStateIdle {
		t.Fatalf("viewer-held runtime state = %s, want %s", state, wire.SessionStateIdle)
	}

	// The last attached connection — the viewer — departs after the grace
	// expired: the grace must be re-armed (a fresh window, not an instant
	// close) and then close the runtime for good.
	viewer.conn.Close()
	time.Sleep(500 * time.Millisecond)
	if h.sup.runtimeFor(row.ID) == nil {
		t.Fatal("the departed viewer's runtime closed instantly instead of re-arming its grace")
	}
	waitFor(t, "the re-armed grace to close the viewer-orphaned runtime", func() bool {
		return h.sup.runtimeFor(row.ID) == nil
	})
	select {
	case <-runtime.heartbeatDone:
	default:
		t.Fatal("the closed runtime's heartbeat is still renewing its lease")
	}
	var closed db.ConversationSession
	waitFor(t, "the re-armed grace's lease release", func() bool {
		var loadErr error
		closed, loadErr = database.GetConversationSession(row.ID, "")
		return loadErr == nil && closed.LeaseToken == "" && closed.LeaseExpiresAt == nil
	})
	if !strings.Contains(closed.Preview, "viewer rearm prompt") {
		t.Fatalf("closed row preview = %q, want the final save of the viewer-held session", closed.Preview)
	}

	// The cap slot is free again: with MaxLiveRuntimes = 2 and the default
	// runtime resident, a fresh cold attach over the just-closed row succeeds.
	probe := dialRawHub(t, h)
	reopened := decodeAttachResult(t, mustRPC(t, probe, "v-reopen", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	if reopened.AttachID == "" || reopened.Session == nil || reopened.Session.ID != row.ID {
		t.Fatalf("reopen attach = %+v, want a cold handoff over the same row", reopened)
	}
}

func TestDetachedRunningTurnSurvivesPastCooldown(t *testing.T) {
	// Stream lasts longer than DetachGrace; detaching must keep the session
	// "running" past DetachGrace and only evict once the turn completes + cooldown elapses.
	server := slowStreamingMockServer(t, "long running background reply", 6, 150*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = 250 * time.Millisecond
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID

	mustRPC(t, controller, "send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "run in background", TurnID: "bg-turn"},
	})
	// Wait until the runtime observes active work, then detach the controller.
	waitFor(t, "runtime to enter running state", func() bool {
		rt := h.sup.runtimeFor(sessionID)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateRunning
	})
	mustRPC(t, controller, "detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})

	// Past DetachGrace while the turn is still streaming: runtime must stay alive and "running".
	time.Sleep(cfg.DetachGrace + 100*time.Millisecond)
	observer := dialRawHub(t, h)
	info := sessionRuntimeInfo(t, observer, "list-running", sessionID)
	if info.State != wire.SessionStateRunning || !info.Live {
		t.Fatalf("detached running session = %+v, want state=%q live=true", info, wire.SessionStateRunning)
	}

	// Once the turn finishes and cooldown expires, the runtime evicts cleanly and reports "idle".
	waitFor(t, "runtime to evict after turn completes and cooldown expires", func() bool {
		return h.sup.runtimeFor(sessionID) == nil
	})
	info = sessionRuntimeInfo(t, observer, "list-idle", sessionID)
	if info.State != wire.SessionStateIdle || info.Live {
		t.Fatalf("post-cooldown session = %+v, want state=%q live=false", info, wire.SessionStateIdle)
	}
}

func TestIdleViewerKeepsRuntimeWarmAndReportsIdle(t *testing.T) {
	server := streamingMockServer(t, "viewer warm reply")
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = 200 * time.Millisecond
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	mustRPC(t, controller, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, controller, "send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, TurnID: "t-view", Content: "viewer prompt"},
	})
	for {
		frame := nextFrame(t, controller, 5*time.Second)
		if frame.Method == wire.NotifyEvent {
			var ev wire.EventFrame
			if json.Unmarshal(frame.Params, &ev) == nil && ev.End {
				break
			}
		}
	}

	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "view", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionID})

	// Controller leaves: session reports "idle" (Live=false), but viewer keeps runtime warm past DetachGrace.
	mustRPC(t, controller, "detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionID})
	time.Sleep(cfg.DetachGrace + 150*time.Millisecond)
	if h.sup.runtimeFor(sessionID) == nil {
		t.Fatal("runtime was evicted while viewer was still attached")
	}
	info := sessionRuntimeInfo(t, viewer, "list-viewed-idle", sessionID)
	if info.State != wire.SessionStateIdle || info.Live {
		t.Fatalf("viewer-held idle session = %+v, want state=%q live=false", info, wire.SessionStateIdle)
	}

	// Closing the last viewer arms cooldown and evicts the runtime.
	viewer.conn.Close()
	waitFor(t, "runtime to evict after last viewer disconnects", func() bool {
		return h.sup.runtimeFor(sessionID) == nil
	})
}

func TestDetachedRunningSessionMarksUnreadAndClearsOnAttachAndView(t *testing.T) {
	server := slowStreamingMockServer(t, "background unread reply", 4, 100*time.Millisecond)
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = 2 * time.Second
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	observer := dialRawHub(t, h)

	// 1. Detached finish -> Unread=true persisted and broadcast via session_state.
	createdA := decodeAttachResult(t, mustRPC(t, controller, "create-a", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionA := createdA.SessionID
	mustRPC(t, controller, "send-a", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, Content: "detached work A", TurnID: "turn-unread-a"},
	})
	waitFor(t, "session A to enter running state", func() bool {
		rt := h.sup.runtimeFor(sessionA)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateRunning
	})
	mustRPC(t, controller, "detach-a", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionA})

	// Wait for observer to receive the session_state notification with Unread=true.
	deadline := time.After(5 * time.Second)
	gotUnreadNotify := false
	for !gotUnreadNotify {
		select {
		case frame := <-observer.frames:
			if frame.Method != wire.NotifySessionState {
				continue
			}
			var state wire.SessionStateParams
			if json.Unmarshal(frame.Params, &state) == nil && state.SessionID == sessionA && state.State == wire.SessionStateIdle && state.Unread {
				gotUnreadNotify = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for unread session_state notification on observer")
		}
	}

	infoA := sessionRuntimeInfo(t, observer, "list-unread-a", sessionA)
	if !infoA.Unread || infoA.State != wire.SessionStateIdle {
		t.Fatalf("session A after detached finish = %+v, want state=%q unread=true", infoA, wire.SessionStateIdle)
	}
	rowA, err := database.GetConversationSession(sessionA, dir)
	if err != nil || !rowA.Unread {
		t.Fatalf("DB row A unread = %v (err=%v), want true", rowA.Unread, err)
	}

	// Attaching clears Unread=false.
	attachedA := decodeAttachResult(t, mustRPC(t, controller, "reattach-a", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: sessionA}))
	if attachedA.Session != nil && attachedA.Session.Unread {
		t.Fatalf("reattach summary reported Unread=true, want false")
	}
	infoA = sessionRuntimeInfo(t, observer, "list-read-a", sessionA)
	if infoA.Unread {
		t.Fatalf("session A after attach = %+v, want unread=false", infoA)
	}
	rowA, err = database.GetConversationSession(sessionA, dir)
	if err != nil || rowA.Unread {
		t.Fatalf("DB row A unread after attach = %v (err=%v), want false", rowA.Unread, err)
	}

	// 2. View also clears Unread=false on a warm unread runtime.
	mustRPC(t, controller, "send-a2", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, Content: "detached work A2", TurnID: "turn-unread-a2"},
	})
	waitFor(t, "session A to enter running state again", func() bool {
		rt := h.sup.runtimeFor(sessionA)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateRunning
	})
	mustRPC(t, controller, "detach-a2", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: sessionA})
	waitFor(t, "session A to become unread again", func() bool {
		rt := h.sup.runtimeFor(sessionA)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateIdle && rt.isUnread()
	})
	mustRPC(t, observer, "view-a", wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: sessionA})
	infoA = sessionRuntimeInfo(t, controller, "list-viewed-a", sessionA)
	if infoA.Unread {
		t.Fatalf("session A after sessions_view = %+v, want unread=false", infoA)
	}
}

func TestAttachedSessionFinishDoesNotMarkUnread(t *testing.T) {
	server := streamingMockServer(t, "attached reply")
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dir))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	mustRPC(t, controller, "sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, controller, "send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, TurnID: "t-attached", Content: "attached prompt"},
	})
	for {
		frame := nextFrame(t, controller, 5*time.Second)
		if frame.Method == wire.NotifyEvent {
			var ev wire.EventFrame
			if json.Unmarshal(frame.Params, &ev) == nil && ev.End {
				break
			}
		}
	}
	waitFor(t, "runtime to settle to attached", func() bool {
		rt := h.sup.runtimeFor(sessionID)
		return rt != nil && h.sup.publicState(rt) == wire.SessionStateAttached
	})
	info := sessionRuntimeInfo(t, controller, "list-attached", sessionID)
	if info.Unread {
		t.Fatalf("attached session after finish = %+v, want unread=false", info)
	}
	row, err := database.GetConversationSession(sessionID, dir)
	if err != nil || row.Unread {
		t.Fatalf("DB row unread = %v (err=%v), want false", row.Unread, err)
	}
}

func TestEventsSubscribeReturnsSnapshotOnRingBufferGap(t *testing.T) {
	server := streamingMockServer(t, "gap test reply")
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dir))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir}))
	sessionID := created.SessionID
	rt := h.sup.runtimeFor(sessionID)
	if rt == nil {
		t.Fatalf("runtimeFor(%q) = nil", sessionID)
	}

	// Replace with a small ring buffer so we can trigger eviction deterministically.
	rt.Journal = newJournal(8)
	rt.Journal.append(wire.EventFrame{Seq: 1, Kind: agent.EventKindTurn, TurnID: "turn-1"})
	rt.Journal.append(wire.EventFrame{
		Seq:           2,
		Kind:          agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{ID: "sb-1", State: agent.SandboxStateRunning},
	})
	rt.Journal.append(wire.EventFrame{Seq: 3, Kind: agent.EventKindTurn, TurnID: "turn-1", End: true})
	for seq := uint64(4); seq <= 23; seq++ {
		rt.Journal.append(wire.EventFrame{Seq: seq, Kind: agent.EventKindModelState})
	}

	// Subscribing from FromSeq=2 hits a ring-buffer eviction gap (OldestSeq=16).
	// The response must carry the current snapshot: turn-1 already ended, sb-1 is still running.
	resp := mustRPC(t, controller, "sub-gap-1", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{
		FromSeq:   2,
		SessionID: sessionID,
	})
	var sub1 wire.EventsSubscribeResult
	if err := json.Unmarshal(resp.Result, &sub1); err != nil {
		t.Fatalf("decode events_subscribe result 1: %v", err)
	}
	if sub1.OldestSeq != 16 || sub1.AttachSeq != 23 {
		t.Fatalf("sub1 cursors = (oldest=%d, attach=%d), want (16, 23)", sub1.OldestSeq, sub1.AttachSeq)
	}
	if sub1.ActiveTurnID != "" {
		t.Fatalf("sub1.ActiveTurnID = %q, want empty (turn-1 ended before eviction)", sub1.ActiveTurnID)
	}
	if !sub1.SandboxInitiating || sub1.SandboxInitID != "sb-1" {
		t.Fatalf("sub1 sandbox = (%v, %q), want (true, sb-1)", sub1.SandboxInitiating, sub1.SandboxInitID)
	}

	// Now finish sb-1, start turn-2, and evict again.
	rt.Journal.append(wire.EventFrame{
		Seq:           24,
		Kind:          agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{ID: "sb-1", State: agent.SandboxStateSucceeded},
	})
	rt.Journal.append(wire.EventFrame{Seq: 25, Kind: agent.EventKindTurn, TurnID: "turn-2"})
	for seq := uint64(26); seq <= 35; seq++ {
		rt.Journal.append(wire.EventFrame{Seq: seq, Kind: agent.EventKindModelState})
	}

	resp2 := mustRPC(t, controller, "sub-gap-2", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{
		FromSeq:   2,
		SessionID: sessionID,
	})
	var sub2 wire.EventsSubscribeResult
	if err := json.Unmarshal(resp2.Result, &sub2); err != nil {
		t.Fatalf("decode events_subscribe result 2: %v", err)
	}
	if sub2.OldestSeq != 28 || sub2.AttachSeq != 35 {
		t.Fatalf("sub2 cursors = (oldest=%d, attach=%d), want (28, 35)", sub2.OldestSeq, sub2.AttachSeq)
	}
	if sub2.ActiveTurnID != "turn-2" {
		t.Fatalf("sub2.ActiveTurnID = %q, want turn-2", sub2.ActiveTurnID)
	}
	if sub2.SandboxInitiating || sub2.SandboxInitID != "" {
		t.Fatalf("sub2 sandbox = (%v, %q), want (false, \"\")", sub2.SandboxInitiating, sub2.SandboxInitID)
	}
}
