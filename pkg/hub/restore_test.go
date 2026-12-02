package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// TestHubRestoreHandoffCommitAndReject seeds a persisted session, then has a
// second hub prepare it through the RPC handoff: commit swaps the canonical
// projector and adopts the lease; reject releases it. A pending handoff also
// blocks a second prepare through the agent operation gate.
func TestHubRestoreHandoffCommitAndReject(t *testing.T) {
	server := streamingMockServer(t, "seed answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Seed hub A: a full turn persisted into a conversation row.
	seedAgent := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go seedAgent.Run()
	runtimeA, err := NewRuntimeWithPersistence(seedAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime A: %v", err)
	}
	hubA, err := New(runtimeA)
	if err != nil {
		t.Fatalf("hub A: %v", err)
	}
	clientA := connectHub(t, hubA)
	if _, err := clientA.AttachSession(runtimeA.SessionID()); err != nil {
		t.Fatalf("attach A: %v", err)
	}
	eventsA, cancelA := clientA.Subscribe()
	defer cancelA()
	if err := clientA.Send(&agent.Request{Content: "seed prompt", TurnID: "turn-seed"}); err != nil {
		t.Fatalf("seed send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsA); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	seedID := runtimeA.SessionID()
	if seedID == "" {
		t.Fatal("hub A did not create a conversation session")
	}
	clientA.Close()
	hubA.Close()

	// Second conversation seeded through a directly-created row so the
	// reject path has its own target.
	seedAgentB := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	seedAgentB.InitializeHistory()
	historyBytes, err := seedAgentB.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	rejectTranscript := projector.New()
	if err := rejectTranscript.AppendUserMessageForTurn("user:turn-reject", "turn-reject", "reject target", "test-model", "test"); err != nil {
		t.Fatalf("seed transcript: %v", err)
	}
	rejectSnapshot := rejectTranscript.Snapshot()
	rejectData, _ := json.Marshal(rejectSnapshot)
	rejectRow, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History:    historyBytes,
		Transcript: rejectData,
		Preview:    "reject target",
	})
	if err != nil {
		t.Fatalf("create reject row: %v", err)
	}

	hubB, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("hub B: %v", err)
	}
	defer hubB.Close()
	clientB := connectHub(t, hubB)
	defer clientB.Close()

	// Cold attach the seeded session: the result carries the attach ID, the
	// session summary, and the normalized transcript baseline.
	prepared, err := clientB.AttachSession(seedID)
	if err != nil {
		t.Fatalf("sessions_attach: %v", err)
	}
	if prepared.AttachID == "" || prepared.Session == nil || prepared.Session.ID != seedID || prepared.Window == nil {
		t.Fatalf("attach result = %+v, want attach id, window, and session %s", prepared, seedID)
	}
	var haveSeedUser bool
	for _, item := range prepared.Window.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "seed prompt" {
			haveSeedUser = true
		}
	}
	if !haveSeedUser {
		t.Fatalf("prepared transcript items = %#v, want the seeded user message", prepared.Window.Items)
	}

	// The handoff holds the lease: an outsider cannot take the row.
	if _, err := database.LeaseConversationSession(seedID, directory, "outsider", 30*time.Second); err == nil {
		t.Fatal("outsider lease succeeded while the restore handoff was pending")
	}

	// Commit installs the restored conversation as hub B's canonical state.
	committedBaseline, err := clientB.RestoreCommit(prepared.AttachID)
	if err != nil {
		t.Fatalf("restore_commit: %v", err)
	}
	var baselineSeed bool
	for _, item := range committedBaseline.Window.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "seed prompt" {
			baselineSeed = true
		}
	}
	if !baselineSeed {
		t.Fatalf("commit baseline transcript = %#v, want the seeded conversation", committedBaseline.Window.Items)
	}
	runtimeB := hubB.sup.runtimeFor(seedID)
	if runtimeB == nil {
		t.Fatal("hub B has no runtime for restored session")
	}
	runtimeB.projMu.Lock()
	committed := runtimeB.Projector.Snapshot()
	runtimeB.projMu.Unlock()
	var committedSeed bool
	for _, item := range committed.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "seed prompt" {
			committedSeed = true
		}
	}
	if !committedSeed {
		t.Fatalf("hub B projector after commit = %#v, want the seeded conversation", committed.Items)
	}
	// The hub coordinator adopted the restored session lease.
	runtimeB.coordinatorMu.Lock()
	adoptedID := runtimeB.coordinator.ID()
	runtimeB.coordinatorMu.Unlock()
	if adoptedID != seedID {
		t.Fatalf("coordinator session = %s, want the restored %s", adoptedID, seedID)
	}

	// Hub B continues as a normal hub on top of the restored conversation.
	eventsB, cancelB := clientB.Subscribe()
	defer cancelB()
	if err := clientB.Send(&agent.Request{Content: "continued", TurnID: "turn-continue"}); err != nil {
		t.Fatalf("post-restore send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsB); err != nil {
		t.Fatalf("post-restore turn: %v", err)
	}
	runtimeB.projMu.Lock()
	afterContinue := runtimeB.Projector.Snapshot()
	runtimeB.projMu.Unlock()
	var sawContinue bool
	for _, item := range afterContinue.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "continued" {
			sawContinue = true
		}
	}
	if !sawContinue {
		t.Fatalf("post-restore projector = %#v, want the follow-up turn", afterContinue.Items)
	}

	// Reject path: cold-attach the second row and refuse it; the lease is
	// released for others.
	preparedReject, err := clientB.AttachSession(rejectRow.ID)
	if err != nil {
		t.Fatalf("sessions_attach reject row: %v", err)
	}
	if err := clientB.RestoreReject(preparedReject.AttachID, "user declined"); err != nil {
		t.Fatalf("restore_reject: %v", err)
	}
	leased, err := database.LeaseConversationSession(rejectRow.ID, directory, "outsider", 30*time.Second)
	if err != nil {
		t.Fatalf("outsider lease after reject: %v", err)
	}
	if leased.ID != rejectRow.ID {
		t.Fatalf("leased %s, want %s", leased.ID, rejectRow.ID)
	}
	if err := database.ReleaseConversationSessionLease(rejectRow.ID, "outsider"); err != nil {
		t.Fatalf("release outsider lease: %v", err)
	}

	// Unknown attach ids are reported as hub errors.
	if _, err := clientB.RestoreCommit("no-such-attach"); err == nil || !strings.Contains(err.Error(), "no-such-attach") {
		t.Fatalf("commit unknown attach = %v, want unknown-attach error", err)
	}

	if err := seedAgent.Exit(); err != nil {
		t.Fatalf("seed agent exit: %v", err)
	}
	if err := seedAgentB.Exit(); err != nil {
		t.Fatalf("seed agent B exit: %v", err)
	}
}

// TestHubSessionHandoffAttachCommit exercises the interactive /sessions
// restore chain: a published EventKindSession handoff is held hub-side
// under a frame attach id, the client commits it through restore_commit,
// and the returned baseline matches the restored conversation.
func TestHubSessionHandoffAttachCommit(t *testing.T) {
	server := streamingMockServer(t, "attach answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	seedAgent := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go seedAgent.Run()
	runtimeA, err := NewRuntimeWithPersistence(seedAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime A: %v", err)
	}
	hubA, err := New(runtimeA)
	if err != nil {
		t.Fatalf("hub A: %v", err)
	}
	clientA := connectHub(t, hubA)
	if _, err := clientA.AttachSession(runtimeA.SessionID()); err != nil {
		t.Fatalf("attach A: %v", err)
	}
	eventsA, cancelA := clientA.Subscribe()
	defer cancelA()
	if err := clientA.Send(&agent.Request{Content: "attach seed", TurnID: "turn-attach-seed"}); err != nil {
		t.Fatalf("seed send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsA); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	seedID := runtimeA.SessionID()
	if seedID == "" {
		t.Fatal("hub A did not create a conversation session")
	}
	clientA.Close()
	hubA.Close()
	if err := seedAgent.Exit(); err != nil {
		t.Fatalf("seed agent exit: %v", err)
	}

	liveAgent := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	go liveAgent.Run()
	runtimeB, err := NewRuntimeWithPersistence(liveAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime B: %v", err)
	}
	hubB, err := New(runtimeB)
	if err != nil {
		t.Fatalf("hub B: %v", err)
	}
	defer hubB.Close()
	clientB := connectHub(t, hubB)
	defer clientB.Close()
	if _, err := clientB.AttachSession(runtimeB.SessionID()); err != nil {
		t.Fatalf("attach B: %v", err)
	}
	eventsB, cancelB := clientB.Subscribe()
	defer cancelB()

	handoff, err := liveAgent.PrepareSessionRestore(seedID)
	if err != nil {
		t.Fatalf("prepare session restore: %v", err)
	}
	// Feed the published handoff event through the recorder exactly as the
	// agent event stream would deliver it during a /sessions selection.
	recorded := make(chan *agent.Event, 1)
	recorded <- &agent.Event{Kind: agent.EventKindSession, SessionHandoff: handoff}
	close(recorded)
	runtimeB.record(recorded)

	var attachID string
	waitFor(t, "session frame with attach id", func() bool {
		select {
		case event := <-eventsB:
			if event != nil && event.Kind == agent.EventKindSession && event.AttachID != "" {
				attachID = event.AttachID
				return true
			}
		default:
		}
		return false
	})

	baseline, err := clientB.RestoreCommit(attachID)
	if err != nil {
		t.Fatalf("restore_commit published handoff: %v", err)
	}
	if baseline.Session.ID != seedID {
		t.Fatalf("commit baseline session = %s, want %s", baseline.Session.ID, seedID)
	}
	var sawSeed bool
	for _, item := range baseline.Window.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "attach seed" {
			sawSeed = true
		}
	}
	if !sawSeed {
		t.Fatalf("baseline transcript = %#v, want the seeded conversation", baseline.Window.Items)
	}
	runtimeB.coordinatorMu.Lock()
	adoptedID := runtimeB.coordinator.ID()
	runtimeB.coordinatorMu.Unlock()
	if adoptedID != seedID {
		t.Fatalf("coordinator session = %s, want the restored %s", adoptedID, seedID)
	}
	if _, err := database.LeaseConversationSession(seedID, directory, "outsider", 30*time.Second); err == nil {
		t.Fatal("outsider lease succeeded after hub adopted the restored session")
	}
}

// TestHubRestoreCommitRowMatchesBaseline pins the restore swap window: the
// restored row's transcript right after restore_commit (before any further
// mutation) must equal the normalized baseline, not the outgoing hub
// conversation that the previous projector held.
func TestHubRestoreCommitRowMatchesBaseline(t *testing.T) {
	server := streamingMockServer(t, "baseline answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	seedAgent := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go seedAgent.Run()
	runtimeA, err := NewRuntimeWithPersistence(seedAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime A: %v", err)
	}
	hubA, err := New(runtimeA)
	if err != nil {
		t.Fatalf("hub A: %v", err)
	}
	clientA := connectHub(t, hubA)
	if _, err := clientA.AttachSession(runtimeA.SessionID()); err != nil {
		t.Fatalf("attach A: %v", err)
	}
	eventsA, cancelA := clientA.Subscribe()
	defer cancelA()
	if err := clientA.Send(&agent.Request{Content: "baseline seed", TurnID: "turn-baseline"}); err != nil {
		t.Fatalf("seed send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsA); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	seedID := runtimeA.SessionID()
	if seedID == "" {
		t.Fatal("hub A did not create a conversation session")
	}
	clientA.Close()
	hubA.Close()
	if err := seedAgent.Exit(); err != nil {
		t.Fatalf("seed agent exit: %v", err)
	}

	hubB, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("hub B: %v", err)
	}
	defer hubB.Close()
	clientB := connectHub(t, hubB)
	defer clientB.Close()
	if _, err := clientB.CreateSession(directory); err != nil {
		t.Fatalf("create session B: %v", err)
	}
	eventsB, cancelB := clientB.Subscribe()
	defer cancelB()

	// Hub B carries its own outgoing conversation before the restore.
	if err := clientB.Send(&agent.Request{Content: "outgoing conversation", TurnID: "turn-outgoing"}); err != nil {
		t.Fatalf("outgoing send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsB); err != nil {
		t.Fatalf("outgoing turn: %v", err)
	}

	prepared, err := clientB.AttachSession(seedID)
	if err != nil {
		t.Fatalf("sessions_attach: %v", err)
	}
	// A concurrent poller makes the swap window observable: if the hub ever
	// persists the outgoing conversation into the restored row — even
	// transiently, where a crash between saves would make it durable — the
	// poller catches it.
	stopPoll := make(chan struct{})
	staleSeen := make(chan struct{})
	go func() {
		ticker := time.NewTicker(500 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopPoll:
				return
			case <-ticker.C:
				current, err := database.GetConversationSession(seedID, directory)
				if err == nil && strings.Contains(string(current.Transcript), "outgoing conversation") {
					close(staleSeen)
					return
				}
			}
		}
	}()
	committed, err := clientB.RestoreCommit(prepared.AttachID)
	close(stopPoll)
	select {
	case <-staleSeen:
		t.Fatal("restored row held the outgoing conversation transcript during the restore swap window")
	default:
	}
	if err != nil {
		t.Fatalf("restore_commit: %v", err)
	}
	row, err := database.GetConversationSession(seedID, directory)
	if err != nil {
		t.Fatalf("restored row read after commit: %v", err)
	}
	var rowSnapshot transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &rowSnapshot); err != nil {
		t.Fatalf("decode restored row transcript: %v", err)
	}
	if !jsonEqual(rowSnapshot, wire.SnapshotFromWindow(committed.Window)) {
		t.Fatalf("restored row transcript after commit does not match the normalized baseline:\nrow:  %#v\nbase: %#v", rowSnapshot.Items, committed.Window.Items)
	}
	var sawBaselineSeed, sawOutgoing bool
	for _, item := range rowSnapshot.Items {
		if item.Text == "baseline seed" {
			sawBaselineSeed = true
		}
		if item.Text == "outgoing conversation" {
			sawOutgoing = true
		}
	}
	if !sawBaselineSeed || sawOutgoing {
		t.Fatalf("restored row items = %#v, want the baseline conversation without the outgoing one", rowSnapshot.Items)
	}
}

// TestColdAttachRejectAndReattach verifies that rejecting a cold-attach
// restore handoff releases its lease and allows a fresh sessions_attach +
// restore_commit to succeed cleanly.
func TestColdAttachRejectAndReattach(t *testing.T) {
	server := streamingMockServer(t, "reattach answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	seeded := createConversationRow(t, database, directory, "reattach handoff row")

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := dialRawHub(t, h)
	first := decodeAttachResult(t, mustRPC(t, client, "rc-attach-1", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: seeded.ID}))
	if first.AttachID == "" || first.Session == nil || first.Session.ID != seeded.ID {
		t.Fatalf("first cold attach = %+v, want attach id and session %s", first, seeded.ID)
	}
	runtime := h.sup.runtimeFor(seeded.ID)
	if runtime == nil {
		t.Fatal("missing runtime for cold-attached session")
	}
	if ids := runtime.pendingRestoreIDs(); len(ids) != 1 {
		t.Fatalf("pending handoffs = %v, want exactly one", ids)
	}

	// Resolving the handoff releases it: a later attach for the same session
	// mints a fresh handoff, never the stale attach id.
	mustRPC(t, client, "rc-reject-1", wire.MethodRestoreReject, wire.RestoreRejectParams{AttachID: first.AttachID})
	if ids := runtime.pendingRestoreIDs(); len(ids) != 0 {
		t.Fatalf("pending handoffs after reject = %v, want none", ids)
	}
	fresh := decodeAttachResult(t, mustRPC(t, client, "rc-attach-2", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: seeded.ID}))
	if fresh.AttachID == "" || fresh.AttachID == first.AttachID {
		t.Fatalf("attach after reject = %+v, want a fresh handoff distinct from %q", fresh, first.AttachID)
	}
	if ids := runtime.pendingRestoreIDs(); len(ids) != 1 {
		t.Fatalf("pending handoffs after fresh attach = %v, want exactly one", ids)
	}
	if frame := rpcRoundTrip(t, client, "rc-commit-2", wire.MethodRestoreCommit, wire.RestoreCommitParams{AttachID: fresh.AttachID}); frame.Error != "" {
		t.Fatalf("restore_commit on the fresh handoff: %s", frame.Error)
	}
	if ids := runtime.pendingRestoreIDs(); len(ids) != 0 {
		t.Fatalf("pending handoffs after commit = %v, want none", ids)
	}
	if runtime.SessionID() != seeded.ID || runtime.currentState() != RuntimeStateLive {
		t.Fatalf("runtime after commit = (%s, %s), want (%s, live)", runtime.SessionID(), runtime.currentState(), seeded.ID)
	}
}
