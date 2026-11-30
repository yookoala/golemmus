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
	seedID := hubA.coordinator.ID()
	clientA := connectHub(t, hubA)
	eventsA, cancelA := clientA.Subscribe()
	defer cancelA()
	if err := clientA.Send(&agent.Request{Content: "seed prompt", TurnID: "turn-seed"}); err != nil {
		t.Fatalf("seed send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsA); err != nil {
		t.Fatalf("seed turn: %v", err)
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

	go seedAgentB.Run()
	runtimeB, err := NewRuntimeWithPersistence(seedAgentB, database, directory)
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
	eventsB, cancelB := clientB.Subscribe()
	defer cancelB()

	// Prepare the seeded session: the result carries the attach ID, the
	// session summary, and the normalized transcript baseline.
	prepared, err := clientB.PrepareRestore(seedID)
	if err != nil {
		t.Fatalf("prepare_restore: %v", err)
	}
	if prepared.AttachID == "" || prepared.Session.ID != seedID {
		t.Fatalf("prepare result = %+v, want attach id and session %s", prepared, seedID)
	}
	var haveSeedUser bool
	for _, item := range prepared.Transcript.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "seed prompt" {
			haveSeedUser = true
		}
	}
	if !haveSeedUser {
		t.Fatalf("prepared transcript items = %#v, want the seeded user message", prepared.Transcript.Items)
	}

	// The handoff holds the lease: an outsider cannot take the row.
	if _, err := database.LeaseConversationSession(seedID, directory, "outsider", 30*time.Second); err == nil {
		t.Fatal("outsider lease succeeded while the restore handoff was pending")
	}

	// A pending handoff occupies the agent operation gate.
	if _, err := clientB.PrepareRestore(rejectRow.ID); err == nil {
		t.Fatal("second prepare_restore succeeded while a handoff was pending")
	}

	// Commit installs the restored conversation as hub B's canonical state.
	if err := clientB.RestoreCommit(prepared.AttachID); err != nil {
		t.Fatalf("restore_commit: %v", err)
	}
	hubB.projMu.Lock()
	committed := hubB.rt.Projector.Snapshot()
	hubB.projMu.Unlock()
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
	hubB.coordinatorMu.Lock()
	adoptedID := hubB.coordinator.ID()
	hubB.coordinatorMu.Unlock()
	if adoptedID != seedID {
		t.Fatalf("coordinator session = %s, want the restored %s", adoptedID, seedID)
	}

	// Hub B continues as a normal hub on top of the restored conversation.
	if err := clientB.Send(&agent.Request{Content: "continued", TurnID: "turn-continue"}); err != nil {
		t.Fatalf("post-restore send: %v", err)
	}
	if err := waitForTurnEnd(t, eventsB); err != nil {
		t.Fatalf("post-restore turn: %v", err)
	}
	hubB.projMu.Lock()
	afterContinue := hubB.rt.Projector.Snapshot()
	hubB.projMu.Unlock()
	var sawContinue bool
	for _, item := range afterContinue.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "continued" {
			sawContinue = true
		}
	}
	if !sawContinue {
		t.Fatalf("post-restore projector = %#v, want the follow-up turn", afterContinue.Items)
	}

	// Reject path: prepare the second row and refuse it; the lease is
	// released for others.
	preparedReject, err := clientB.PrepareRestore(rejectRow.ID)
	if err != nil {
		t.Fatalf("prepare_restore reject row: %v", err)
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
	if err := clientB.RestoreCommit("no-such-attach"); err == nil || !strings.Contains(err.Error(), "no-such-attach") {
		t.Fatalf("commit unknown attach = %v, want unknown-attach error", err)
	}

	if err := seedAgent.Exit(); err != nil {
		t.Fatalf("seed agent exit: %v", err)
	}
	if err := seedAgentB.Exit(); err != nil {
		t.Fatalf("hub B agent exit: %v", err)
	}
}
