package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// transcriptTailWindow asks one connection for a transcript page of a session
// and fails when the hub reports an error.
func transcriptTailWindow(t *testing.T, client *rawWireClient, callID, sessionID string, limit int, beforeItemID string) wire.TranscriptTailResult {
	t.Helper()
	frame := mustRPC(t, client, callID, wire.MethodTranscriptTail, wire.TranscriptTailParams{
		SessionID: sessionID, Limit: limit, BeforeItemID: beforeItemID,
	})
	var result wire.TranscriptTailResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode transcript_tail: %v", err)
	}
	return result
}

// TestCrossDirectoryAttachAndResume attaches a conversation row of another
// directory to a connection whose default runtime lives elsewhere: the attached
// runtime is bound to the row's own directory (sessions manager, executor), the
// turn persists on that row, and the hub's own directory gains nothing.
func TestCrossDirectoryAttachAndResume(t *testing.T) {
	server := streamingMockServer(t, "cross directory answer")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)
	rowB := createConversationRow(t, database, dirB, "cross directory row")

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
	attached := decodeAttachResult(t, mustRPC(t, client, "cd-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rowB.ID}))
	if attached.AttachID == "" || attached.Session == nil || attached.Session.ID != rowB.ID {
		t.Fatalf("cross-directory attach result = %+v, want a restore handoff over row %s", attached, rowB.ID)
	}
	runtimeB := h.sup.runtimeFor(rowB.ID)
	if runtimeB == nil || runtimeB == h.defaultRuntime() {
		t.Fatalf("attached runtime = %v, want a second runtime for the row's directory", runtimeB)
	}
	if runtimeB.Directory != dirB {
		t.Fatalf("attached runtime directory = %q, want %q", runtimeB.Directory, dirB)
	}
	if scope := runtimeB.Agent.SessionsScope(); scope != dirB {
		t.Fatalf("attached runtime sessions scope = %q, want %q", scope, dirB)
	}
	if workDir := runtimeB.Agent.ActiveExecutor().Identity().WorkDir; workDir != dirB {
		t.Fatalf("attached runtime executor workdir = %q, want %q", workDir, dirB)
	}

	commit := mustRPC(t, client, "cd-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})
	var commitResult wire.PrepareRestoreResult
	if err := json.Unmarshal(commit.Result, &commitResult); err != nil {
		t.Fatalf("decode restore_commit: %v", err)
	}
	if commitResult.Session.ID != rowB.ID {
		t.Fatalf("restore_commit session = %s, want %s", commitResult.Session.ID, rowB.ID)
	}
	if info := sessionRuntimeInfo(t, client, "cd-list", rowB.ID); !info.Live || info.State != string(RuntimeStateLive) {
		t.Fatalf("attached session state = %+v, want live", info)
	}

	// Every RPC on this connection now runs on the attached runtime.
	mustRPC(t, client, "cd-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, client, "cd-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "cross directory prompt", TurnID: "cross-directory-turn"},
	})
	waitForEventFrame(t, client, 15*time.Second, "the attached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "cross-directory-turn"
	})

	var row db.ConversationSession
	waitFor(t, "the cross-directory turn persisted on its own row", func() bool {
		var loadErr error
		row, loadErr = database.GetConversationSession(rowB.ID, "")
		return loadErr == nil && strings.Contains(string(row.Transcript), "cross directory prompt") &&
			strings.Contains(string(row.Transcript), "cross directory answer")
	})
	if row.Directory != dirB {
		t.Fatalf("persisted row directory = %q, want %q", row.Directory, dirB)
	}
	if rowsA, listErr := database.ListConversationSessions(dirA); listErr != nil || len(rowsA) != 0 {
		t.Fatalf("hub directory rows = %v (%v), want the default runtime untouched", rowsA, listErr)
	}
	if sessionID := h.SessionID(); sessionID != "" {
		t.Fatalf("default runtime coordinator = %s, want the hub directory to gain no session", sessionID)
	}

	// transcript_tail on the connection now pages the attached transcript.
	page := transcriptTailWindow(t, client, "cd-tail", rowB.ID, 50, "")
	if page.TotalItems == 0 || !strings.Contains(strings.Join(itemTexts(page.Window.Items), "\n"), "cross directory answer") {
		t.Fatalf("attached transcript_tail = %+v, want the attached session's transcript", page)
	}
}

// TestTranscriptTailClosedSession pages the transcript of a session nobody is
// driving: the hub falls back to the row's stored transcript blob and answers
// with exactly the window a live attach would have carried.
func TestTranscriptTailClosedSession(t *testing.T) {
	server := streamingMockServer(t, "closed tail answer")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)
	row := createConversationRow(t, database, dirB, "closed tail row")

	cfg := supervisorConfigFor(server.URL, database, dirA)
	cfg.DetachGrace = 2 * time.Second
	h, err := newSupervisedHub(cfg)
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
	attached := decodeAttachResult(t, mustRPC(t, client, "ct-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	mustRPC(t, client, "ct-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})
	mustRPC(t, client, "ct-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, client, "ct-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "closed tail prompt", TurnID: "closed-tail-turn"},
	})
	waitForEventFrame(t, client, 15*time.Second, "the attached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "closed-tail-turn"
	})
	waitFor(t, "the attached turn persisted on its row", func() bool {
		current, loadErr := database.GetConversationSession(row.ID, "")
		return loadErr == nil && strings.Contains(string(current.Transcript), "closed tail answer")
	})

	// The window the live session answers with, captured while it is live.
	live := transcriptTailWindow(t, client, "ct-tail-live", row.ID, 50, "")
	if live.TotalItems == 0 {
		t.Fatalf("live transcript_tail = %+v, want a non-empty window", live)
	}

	// The controller leaves and the grace expires: the runtime is gone.
	mustRPC(t, client, "ct-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: row.ID})
	client.conn.Close()
	waitFor(t, "the grace-expired runtime to leave the registry", func() bool {
		return h.sup.runtimeFor(row.ID) == nil
	})
	if info := sessionRuntimeInfo(t, dialRawHub(t, h), "ct-list-closed", row.ID); info.Live || info.State != string(RuntimeStateClosed) {
		t.Fatalf("closed session listing = %+v, want a closed row", info)
	}

	// A connection with no attachment at all pages the closed row's stored
	// transcript, and gets exactly the window a live attach carries.
	probe := dialRawHub(t, h)
	page := transcriptTailWindow(t, probe, "ct-tail-closed", row.ID, 50, "")
	if page.TotalItems != live.TotalItems || page.HasMore != live.HasMore {
		t.Fatalf("closed transcript_tail = {total %d more %v}, want the live window {total %d more %v}",
			page.TotalItems, page.HasMore, live.TotalItems, live.HasMore)
	}
	if joinItemIDs(page.Window.Items) != joinItemIDs(live.Window.Items) {
		t.Fatalf("closed transcript_tail items = %v, want the live window items %v",
			joinItemIDs(page.Window.Items), joinItemIDs(live.Window.Items))
	}
	if err := wire.SnapshotFromWindow(page.Window).Validate(); err != nil {
		t.Fatalf("closed transcript_tail window does not stand alone: %v", err)
	}

	// Paging older items works off the stored blob too.
	if page.HasMore {
		older := transcriptTailWindow(t, probe, "ct-tail-older", row.ID, 1, page.OldestItemID)
		if len(older.Window.Items) != 1 || older.Window.Items[0].ID == page.Window.Items[0].ID {
			t.Fatalf("older page = %+v, want the item before the closed window", older)
		}
	}

	// An unknown session id is a typed rejection, not an empty window.
	if frame := rpcRoundTrip(t, probe, "ct-tail-unknown", wire.MethodTranscriptTail, wire.TranscriptTailParams{
		SessionID: "no-such-session",
	}); frame.Error == "" || !strings.Contains(frame.Error, "no-such-session") {
		t.Fatalf("unknown transcript_tail = %q, want a typed rejection naming the session", frame.Error)
	}
}

// TestResumeAfterGraceNoLeaseSkip pins that a detached runtime holds its lease
// right up to its grace-expiry release: a re-attach within grace joins the same
// live runtime with the same lease token, and once grace expires the row is
// immediately resumable — no window where resume skips it.
func TestResumeAfterGraceNoLeaseSkip(t *testing.T) {
	server := streamingMockServer(t, "grace resume answer")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)
	row := createConversationRow(t, database, dirB, "grace resume row")

	cfg := supervisorConfigFor(server.URL, database, dirA)
	cfg.DetachGrace = 3 * time.Second
	h, err := newSupervisedHub(cfg)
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
	attached := decodeAttachResult(t, mustRPC(t, client, "rr-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	mustRPC(t, client, "rr-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: attached.AttachID})
	mustRPC(t, client, "rr-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, client, "rr-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "grace resume prompt", TurnID: "grace-resume-turn"},
	})
	waitForEventFrame(t, client, 15*time.Second, "the attached runtime's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "grace-resume-turn"
	})
	waitFor(t, "the attached turn persisted under hub lease", func() bool {
		current, loadErr := database.GetConversationSession(row.ID, "")
		return loadErr == nil && current.LeaseToken != "" && strings.Contains(string(current.Transcript), "grace resume prompt")
	})
	stored, err := database.GetConversationSession(row.ID, "")
	if err != nil {
		t.Fatalf("reload attached session: %v", err)
	}
	leaseToken := stored.LeaseToken

	// Detach: the runtime stays live-without-controller and keeps renewing.
	mustRPC(t, client, "rr-detach", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: row.ID})
	waitFor(t, "the detached state", func() bool {
		runtime := h.sup.runtimeFor(row.ID)
		return runtime != nil && runtime.currentState() == RuntimeStateDetached
	})
	// While grace runs, resume-over-socket correctly skips the leased row.
	if newest := newestAvailable(t, h, dirB); newest.Available {
		t.Fatalf("resume pick during grace = %+v, want the leased row skipped", newest)
	}

	// Re-attach within grace joins the very same runtime and lease.
	rejoin := decodeAttachResult(t, mustRPC(t, client, "rr-rejoin", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: row.ID}))
	if rejoin.AttachID != "" || rejoin.Role != RoleWireController || rejoin.AttachSeq == 0 {
		t.Fatalf("grace re-attach = %+v, want a live join without a new handoff", rejoin)
	}
	runtime := h.sup.runtimeFor(row.ID)
	if runtime == nil || runtime.currentState() != RuntimeStateLive {
		t.Fatalf("runtime after re-attach = %v, want the same runtime live again", runtime)
	}
	rejoined, err := database.GetConversationSession(row.ID, "")
	if err != nil {
		t.Fatalf("reload re-attached session: %v", err)
	}
	if rejoined.LeaseToken != leaseToken {
		t.Fatalf("re-attached lease = %q, want the hub lease %q to have been held throughout", rejoined.LeaseToken, leaseToken)
	}

	// Detach again and let grace run out: the lease is released as the runtime
	// closes, so resume picks the same row with no skip window.
	mustRPC(t, client, "rr-detach-2", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: row.ID})
	client.conn.Close()
	waitFor(t, "the grace-expired runtime to leave the registry", func() bool {
		return h.sup.runtimeFor(row.ID) == nil
	})
	waitFor(t, "the grace-expired lease release", func() bool {
		current, loadErr := database.GetConversationSession(row.ID, "")
		return loadErr == nil && current.LeaseToken == "" && current.LeaseExpiresAt == nil
	})
	newest := newestAvailable(t, h, dirB)
	if !newest.Available || newest.Session.ID != row.ID {
		t.Fatalf("post-grace resume pick = %+v, want row %s available immediately", newest, row.ID)
	}

	probe := dialRawHub(t, h)
	reopened := decodeAttachResult(t, mustRPC(t, probe, "rr-reopen", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: newest.Session.ID}))
	if reopened.AttachID == "" || reopened.Session == nil || reopened.Session.ID != row.ID {
		t.Fatalf("post-grace attach = %+v, want a cold attach handoff over the same row", reopened)
	}
	mustRPC(t, probe, "rr-reopen-commit", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: reopened.AttachID})
	if len(reopened.Window.Items) == 0 {
		t.Fatalf("post-grace baseline window is empty, want the persisted transcript")
	}
	mustRPC(t, probe, "rr-reopen-sub", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, probe, "rr-reopen-send", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Content: "post grace continuation", TurnID: "post-grace-turn"},
	})
	waitForEventFrame(t, probe, 15*time.Second, "the resumed session's turn-end frame", func(event wire.EventFrame) bool {
		return event.Kind == agent.EventKindTurn && event.End && event.TurnID == "post-grace-turn"
	})
	waitFor(t, "the resumed turn appended to the same row", func() bool {
		current, loadErr := database.GetConversationSession(row.ID, "")
		return loadErr == nil && strings.Contains(string(current.Transcript), "post grace continuation")
	})
}

// newestAvailable asks the hub which row a resume-over-socket would take.
func newestAvailable(t *testing.T, h *Hub, directory string) wire.NewestAvailableResult {
	t.Helper()
	client := dialRawHub(t, h)
	frame := mustRPC(t, client, "na-probe", wire.MethodSessionsNewestAvailable, wire.NewestAvailableParams{Directory: directory})
	var result wire.NewestAvailableResult
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode sessions_newest_available: %v", err)
	}
	return result
}

// itemTexts joins the text of a window's items for content assertions.
func itemTexts(items []transcript.Item) []string {
	texts := make([]string, 0, len(items))
	for _, item := range items {
		texts = append(texts, item.Text)
	}
	return texts
}

// joinItemIDs renders a window's item ids as one comparable string.
func joinItemIDs(items []transcript.Item) string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, string(item.ID))
	}
	return strings.Join(ids, ",")
}
