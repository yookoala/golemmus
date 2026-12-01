package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// setSessionsScope pins one raw connection's hub-side sessions listing scope
// and reports what the hub settled on.
func setSessionsScope(t *testing.T, client *rawWireClient, id, scope string) string {
	t.Helper()
	frame := mustRPC(t, client, id, wire.MethodSessionsScopeSet, wire.ScopeSetParams{Scope: scope})
	var result wire.ScopeResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode sessions_scope_set: %v", err)
	}
	return result.Scope
}

// waitForSelectionFrame parks on the event stream until the agent publishes a
// selection request for the named command.
func waitForSelectionFrame(t *testing.T, client *rawWireClient, command agent.CommandName) agent.SelectionRequest {
	t.Helper()
	frame := waitForEventFrame(t, client, 10*time.Second, "a sessions selection request", func(frame wire.EventFrame) bool {
		return frame.Kind == agent.EventKindSelection && frame.Selection != nil && frame.Selection.Name == command
	})
	return *frame.Selection
}

// waitForForeignResumeFrame waits for the attach_foreign command event the
// capable agent emits for a foreign-directory resume; a rejected
// session_unavailable fails immediately.
func waitForForeignResumeFrame(t *testing.T, client *rawWireClient) agent.CommandEvent {
	t.Helper()
	frame := waitForEventFrame(t, client, 10*time.Second, "the attach_foreign command event", func(frame wire.EventFrame) bool {
		if frame.Kind != agent.EventKindCommand || frame.Command == nil || frame.Command.Name != agent.CommandSessions {
			return false
		}
		if frame.Command.Status == agent.CommandStatusRejected {
			t.Fatalf("foreign resume was rejected with %+v, want the attach_foreign hand-off", frame.Command)
		}
		return frame.Command.Code == "attach_foreign"
	})
	return *frame.Command
}

// TestSessionsForeignResumeRoutesToAttach pins the Task 7 routing on the hub
// path: selecting resume on a foreign-directory row in the agent's /sessions
// command no longer gets the flat session_unavailable rejection. The agent
// (built through the supervisor factory, which carries the capability option)
// accepts with the attach_foreign action carrying the row id, the client's
// sessions_attach then runs the cold restore handshake on the row's runtime,
// and the following turn is bound to that runtime and persisted on its row.
func TestSessionsForeignResumeRoutesToAttach(t *testing.T) {
	server := titleTestServer(t, "foreign resume title")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)
	rowB := createConversationRow(t, database, dirB, "foreign resume row")

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirA))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer func() {
		h.Close()
		if err := h.sup.exitRuntimes(); err != nil {
			t.Errorf("exit runtimes: %v", err)
		}
	}()

	client := dialRawHub(t, h)
	mustRPC(t, client, "fr-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})

	// The default runtime lives in dirA; the all-directories view makes the
	// foreign row selectable.
	if scope := setSessionsScope(t, client, "fr-scope", agent.SessionsScopeAll); scope != agent.SessionsScopeAll {
		t.Fatalf("sessions scope after cycling = %q, want the all-directories view", scope)
	}
	mustRPC(t, client, "fr-list", wire.MethodSend, wire.SendParams{Request: agent.Request{
		Kind:    agent.RequestKindCommand,
		ID:      "fr-cmd",
		Command: &agent.UserCommand{Name: agent.CommandSessions},
	}})
	selection := waitForSelectionFrame(t, client, agent.CommandSessions)
	var continuation json.RawMessage
	optionID := ""
	for _, option := range selection.Options {
		if option.ID == rowB.ID {
			optionID = option.ID
			continuation = selection.Continuation
			if option.Disabled {
				t.Fatalf("foreign option on a resume-capable agent = %+v, want it selectable", option)
			}
		}
	}
	if optionID == "" || len(continuation) == 0 {
		t.Fatalf("selection options = %+v (continuation %d bytes), want the foreign row %s selectable", selection.Options, len(continuation), rowB.ID)
	}

	// The resume selection becomes the attach_foreign hand-off. The TUI
	// reuses the selection command id as the continuation request id (the
	// correlation the agent checks), same as submitSelection does.
	mustRPC(t, client, "fr-resume", wire.MethodSend, wire.SendParams{Request: agent.Request{
		Kind: agent.RequestKindCommand,
		ID:   selection.CommandID,
		Command: &agent.UserCommand{
			Name:         agent.CommandSessions,
			Continuation: continuation,
			Result:       &agent.CommandUIResult{OptionID: optionID, Action: "resume"},
		},
	}})
	foreign := waitForForeignResumeFrame(t, client)
	if foreign.Message != rowB.ID {
		t.Fatalf("attach_foreign carries %q, want the foreign row id %s", foreign.Message, rowB.ID)
	}

	// The client-driven attach runs the cold restore handshake on the row's
	// own runtime, exactly like the browser flow.
	attached := decodeAttachResult(t, mustRPC(t, client, "fr-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rowB.ID}))
	if attached.AttachID == "" || attached.Session == nil || attached.Session.ID != rowB.ID {
		t.Fatalf("attach result = %+v, want the cold restore handshake on row %s", attached, rowB.ID)
	}
	runtimeB := h.sup.runtimeFor(rowB.ID)
	if runtimeB == nil || runtimeB == h.defaultRuntime() {
		t.Fatalf("attached runtime = %v, want a runtime distinct from the dirA default", runtimeB)
	}
	if runtimeB.Directory != dirB {
		t.Fatalf("attached runtime directory = %q, want %q", runtimeB.Directory, dirB)
	}
	mustRPC(t, client, "fr-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})

	// Re-point the subscription at the attached runtime's journal, the way
	// RemoteAgentClient.WatchSession does after a browser attach.
	mustRPC(t, client, "fr-watch", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0, SessionID: rowB.ID})

	// The turn after the attach runs on the attached (foreign) runtime and
	// persists on its row, not on the default runtime's directory.
	mustRPC(t, client, "fr-turn", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "foreign resumed turn", TurnID: "fr-turn-1"},
	})
	waitForEventFrame(t, client, 15*time.Second, "the resumed foreign turn completion", func(frame wire.EventFrame) bool {
		return frame.Kind == agent.EventKindTurn && frame.TurnID == "fr-turn-1" && frame.End
	})
	if runtime := h.sup.runtimeFor(rowB.ID); runtime == nil || runtime == h.defaultRuntime() {
		t.Fatalf("runtime after the resumed turn = %v, want the foreign runtime", runtime)
	}
	rows, err := database.ListConversationSessions(dirB)
	if err != nil {
		t.Fatalf("list dirB rows: %v", err)
	}
	var persisted bool
	for _, row := range rows {
		if row.ID == rowB.ID && strings.Contains(string(row.Transcript), "foreign resumed turn") {
			persisted = true
		}
	}
	if !persisted {
		t.Fatalf("dirB rows = %d, want the resumed turn persisted on row %s", len(rows), rowB.ID)
	}
	dirARows, err := database.ListConversationSessions(dirA)
	if err != nil {
		t.Fatalf("list dirA rows: %v", err)
	}
	for _, row := range dirARows {
		if strings.Contains(string(row.Transcript), "foreign resumed turn") {
			t.Fatalf("the foreign turn persisted on the default runtime's row %s", row.ID)
		}
	}
}

// TestSessionsForeignResumeSecondControllerBusy pins the busy half: while the
// first connection controls the foreign row's runtime, a second connection's
// sessions_attach on that row gets the typed session_busy refusal — the signal
// the client surfaces as a command notice.
func TestSessionsForeignResumeSecondControllerBusy(t *testing.T) {
	server := titleTestServer(t, "busy foreign row")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)
	rowB := createConversationRow(t, database, dirB, "busy foreign row")

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirA))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer func() {
		h.Close()
		if err := h.sup.exitRuntimes(); err != nil {
			t.Errorf("exit runtimes: %v", err)
		}
	}()

	first := dialRawHub(t, h)
	attached := decodeAttachResult(t, mustRPC(t, first, "busy-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rowB.ID}))
	if attached.AttachID == "" {
		t.Fatalf("first attach = %+v, want a restore handoff", attached)
	}
	mustRPC(t, first, "busy-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})

	second := dialRawHub(t, h)
	frame := rpcRoundTrip(t, second, "busy-attach-2", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rowB.ID})
	if !strings.Contains(frame.Error, sessionBusyReason) {
		t.Fatalf("second controller attach = %q, want the typed %s refusal", frame.Error, sessionBusyReason)
	}
}
