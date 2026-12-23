package hub

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/wire"
	"gorm.io/gorm"
)

func openTestDatabase(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.InitDB(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	return database
}

func testSessionDirectory(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	canonical, err := db.CanonicalDirectory(directory)
	if err != nil {
		t.Fatalf("canonicalize directory: %v", err)
	}
	return canonical
}

// waitFor polls until check passes or the deadline expires.
func waitFor(t *testing.T, description string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

// connectHub wires a remote client to the hub over an in-memory pipe.
func connectHub(t *testing.T, h *Hub) *tui.RemoteAgentClient {
	t.Helper()
	hubSide, clientSide := net.Pipe()
	go h.ServeConn(hubSide)
	return tui.NewRemoteAgentClient(clientSide)
}

// TestHubPersistenceReproducesLegacySnapshot drives a full hub turn, reads
// the hub-written conversation row back, and restores it through the legacy
// TUI restore path. The restored transcript must match the hub projector
// snapshot exactly.
func TestHubPersistenceReproducesLegacySnapshot(t *testing.T) {
	server := streamingMockServer(t, "persisted answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}

	client := connectHub(t, h)
	if _, err := client.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach: %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{Content: "persist this", TurnID: "turn-persist"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}
	sessionID := runtime.SessionID()
	if sessionID == "" {
		t.Fatal("hub coordinator did not create a conversation session")
	}

	var row db.ConversationSession
	waitFor(t, "autosaved conversation row", func() bool {
		var err error
		row, err = database.GetConversationSession(sessionID, directory)
		if err != nil {
			return false
		}
		if !strings.Contains(string(row.Transcript), "persist this") ||
			!strings.Contains(string(row.Transcript), "persisted answer") ||
			!strings.Contains(string(row.History), "persist this") {
			return false
		}
		var snap transcript.Snapshot
		if err := json.Unmarshal(row.Transcript, &snap); err != nil {
			return false
		}
		for _, turn := range snap.Turns {
			if turn.ID == "turn-persist" && turn.State == transcript.StateSucceeded {
				return true
			}
		}
		return false
	})
	if row.Preview != "persist this" {
		t.Fatalf("preview = %q, want the first user message", row.Preview)
	}
	if row.LeaseToken == "" {
		t.Fatal("hub did not hold the conversation lease")
	}

	// Legacy restore path: decode → normalize → RestoreConversationModel,
	// the exact sequence the pre-hub TUI used for resume.
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &snapshot); err != nil {
		t.Fatalf("decode row transcript: %v", err)
	}
	normalized, err := transcript.NormalizeInterrupted(snapshot)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	runtime.projMu.Lock()
	hubSnapshot := runtime.Projector.Snapshot()
	runtime.projMu.Unlock()
	if !jsonEqual(normalized, hubSnapshot) {
		t.Fatalf("normalized row transcript differs from hub projector snapshot:\nrow:  %#v\nhub: %#v", normalized, hubSnapshot)
	}

	h.Close()
	if persistenceErr := h.PersistenceError(); persistenceErr != nil {
		t.Fatalf("hub persistence error: %v", persistenceErr)
	}

	// Closing released the lease.
	if _, err := database.LeaseConversationSession(sessionID, directory, "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease after hub close: %v", err)
	}
	if err := database.ReleaseConversationSessionLease(sessionID, "outsider"); err != nil {
		t.Fatalf("release outsider lease: %v", err)
	}
	if err := a.Exit(); err != nil {
		t.Fatalf("agent exit: %v", err)
	}
}

// TestHubCoordinatorSingleOwner pins that the hub coordinator holds the
// conversation lease exclusively while running (heartbeat keeps it fresh)
// and releases it on Close.
func TestHubCoordinatorSingleOwner(t *testing.T) {
	server := streamingMockServer(t, "owner")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	client := connectHub(t, h)
	if _, err := client.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach: %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{Content: "own this", TurnID: "turn-owner"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}
	client.Close()
	sessionID := runtime.SessionID()
	if sessionID == "" {
		t.Fatal("hub coordinator did not create a conversation session")
	}

	// The hub holds the lease; an outsider cannot take it.
	if _, err := database.LeaseConversationSession(sessionID, directory, "outsider", 30*time.Second); !errors.Is(err, db.ErrSessionLeased) {
		t.Fatalf("outsider lease while hub running = %v, want %v", err, db.ErrSessionLeased)
	}

	// The heartbeat renews the lease past its original window: after one
	// heartbeat tick (TTL/3) the stored expiry has moved forward.
	var firstExpiry time.Time
	row, err := database.GetConversationSession(sessionID, directory)
	if err != nil {
		t.Fatalf("get row: %v", err)
	}
	if row.LeaseExpiresAt == nil {
		t.Fatal("hub lease has no expiry")
	}
	firstExpiry = *row.LeaseExpiresAt
	time.Sleep(sessionLeaseTTL/3 + 2*time.Second)
	row, err = database.GetConversationSession(sessionID, directory)
	if err != nil {
		t.Fatalf("get row after heartbeat: %v", err)
	}
	if row.LeaseExpiresAt == nil || !row.LeaseExpiresAt.After(firstExpiry) {
		t.Fatalf("lease expiry %v did not advance past %v through heartbeat", row.LeaseExpiresAt, firstExpiry)
	}

	h.Close()
	if _, err := database.LeaseConversationSession(sessionID, directory, "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease after hub close: %v", err)
	}
	if err := a.Exit(); err != nil {
		t.Fatalf("agent exit: %v", err)
	}
}

func waitForTurnEnd(t *testing.T, events <-chan *agent.Event) error {
	deadline := time.After(15 * time.Second)
	for {
		select {
		case event := <-events:
			if event == nil {
				return errors.New("subscription closed")
			}
			if event.Kind == agent.EventKindTurn && event.End {
				return nil
			}
		case <-deadline:
			return errors.New("timed out waiting for turn end")
		}
	}
}

func jsonEqual(left, right transcript.Snapshot) bool {
	leftData, leftErr := json.Marshal(left)
	rightData, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftData) == string(rightData)
}

// TestHubCoordinatorSnapshotRaceDuringFirstSend reproduces a coordinator
// snapshot racing with the recorder applying still-streaming command events:
// ensureCoordinator must see a stable projector view.
func TestHubCoordinatorSnapshotRaceDuringFirstSend(t *testing.T) {
	server := streamingMockServer(t, "race answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	a.InitializeHistory()
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() {
		_ = runtime.close()
		if exitErr := a.Exit(); exitErr != nil {
			t.Errorf("agent exit: %v", exitErr)
		}
	})

	// Simulate the window where command events are being journaled and
	// projected concurrently with coordinator creation and initial snapshot.
	const burst = 50
	events := make(chan *agent.Event, burst)
	for i := 0; i < burst; i++ {
		events <- &agent.Event{Seq: uint64(i + 1), Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
			Name: agent.CommandCompact, Status: agent.CommandStatusAccepted,
			Message: "streaming command notice",
		}}
	}
	close(events)
	go runtime.record(events)

	summary, err := runtime.ensureCoordinator()
	if err != nil {
		t.Fatalf("coordinator creation: %v", err)
	}
	if summary.ID == "" {
		t.Fatal("ensureCoordinator returned empty session id")
	}
	waitFor(t, "recorder to drain the command burst", func() bool {
		return runtime.Journal.lastSeq() >= burst
	})
	runtime.projMu.Lock()
	_ = runtime.Projector.AppendUserMessageForTurn("user:burst", "burst", "burst prompt", "", "")
	runtime.projMu.Unlock()
	sessionID := runtime.SessionID()
	if sessionID != summary.ID {
		t.Fatalf("runtime.SessionID() = %q, want %q", sessionID, summary.ID)
	}
	if closeErr := runtime.close(); closeErr != nil {
		t.Fatalf("runtime close persistence error: %v", closeErr)
	}
	row, err := database.GetConversationSession(sessionID, directory)
	if err != nil {
		t.Fatalf("row after concurrent burst: %v", err)
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &snapshot); err != nil {
		t.Fatalf("row transcript is not a valid snapshot: %v", err)
	}
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("row transcript invalid: %v", err)
	}
}

// TestHubSubagentCommandEventsNotPersisted pins transcript parity with the
// legacy TUI: forwarded child-agent command events carry SubagentID on the
// parent bus (subagentEventPublisher) and the legacy TUI routed them to the
// subagent tab, never the main conversation transcript. The hub's canonical
// persisted transcript must exclude them while parent-scoped command notices
// stay persisted.
func TestHubSubagentCommandEventsNotPersisted(t *testing.T) {
	server := streamingMockServer(t, "parent answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	client := connectHub(t, h)
	defer client.Close()
	if _, err := client.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach: %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{Content: "parent prompt", TurnID: "turn-parity"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}
	sessionID := runtime.SessionID()
	if sessionID == "" {
		t.Fatal("hub did not create a conversation session")
	}

	// Replay a child-forwarded command event (stamped with SubagentID on the
	// parent bus) followed by a parent-scoped command notice.
	runtime.record(chanSpy(t, []*agent.Event{
		{Kind: agent.EventKindCommand, SubagentID: "child-1", Command: &agent.CommandEvent{
			RequestID: "cmd-child", Name: agent.CommandCompact, Status: agent.CommandStatusAccepted, Message: "child compact notice",
		}},
		{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
			RequestID: "cmd-parent", Name: agent.CommandCompact, Status: agent.CommandStatusAccepted, Message: "parent compact notice",
		}},
	}))
	waitFor(t, "autosave of the parent command notice", func() bool {
		row, err := database.GetConversationSession(sessionID, directory)
		return err == nil && strings.Contains(string(row.Transcript), "parent compact notice")
	})
	row, err := database.GetConversationSession(sessionID, directory)
	if err != nil {
		t.Fatalf("row read: %v", err)
	}
	if strings.Contains(string(row.Transcript), "child compact notice") {
		t.Fatalf("subagent command notice leaked into the canonical persisted transcript: %s", row.Transcript)
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &snapshot); err != nil {
		t.Fatalf("decode row: %v", err)
	}
	if !containsItemText(snapshot.Items, "child compact notice") {
		return
	}
	t.Fatalf("canonical projector holds the subagent command notice: %#v", snapshot.Items)
}

func chanSpy(t *testing.T, batch []*agent.Event) <-chan *agent.Event {
	t.Helper()
	stream := make(chan *agent.Event, len(batch))
	for _, event := range batch {
		stream <- event
	}
	close(stream)
	return stream
}

func containsItemText(items []transcript.Item, needle string) bool {
	for _, item := range items {
		if strings.Contains(item.Text, needle) {
			return true
		}
	}
	return false
}

// TestHubLeaseRevocationSurfacesOwnershipLost pins the hub-side lease
// revocation path: a foreign acquirer replaces the coordinator's lease token
// in the DB, the next heartbeat tick notices, the connected client receives
// a NotifySessionStatus{OwnershipLost:true}, and every later save through
// the coordinator fails with db.ErrSessionOwnershipLost.
func TestHubLeaseRevocationSurfacesOwnershipLost(t *testing.T) {
	server := streamingMockServer(t, "leased answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	client := connectHub(t, h)
	defer client.Close()
	if _, err := client.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach: %v", err)
	}
	status := make(chan wire.SessionStatus, 16)
	client.SetSessionStatusHandler(func(s wire.SessionStatus) { status <- s })
	events, cancel := client.Subscribe()
	defer cancel()

	if err := client.Send(&agent.Request{Content: "lease prompt", TurnID: "turn-lease"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}
	sessionID := runtime.SessionID()
	if sessionID == "" {
		t.Fatal("hub did not create a conversation session")
	}

	// A foreign acquirer revokes the coordinator's lease in the DB.
	if err := database.Exec(
		"UPDATE conversation_sessions SET lease_token = ? WHERE id = ?",
		"foreign-acquirer", sessionID,
	).Error; err != nil {
		t.Fatalf("revoke lease token: %v", err)
	}

	// The next heartbeat tick must observe the loss and fail the renewal.
	runtime.coordinatorMu.Lock()
	coordinator := runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coordinator == nil {
		t.Fatal("hub has no coordinator after a turn")
	}
	if err := coordinator.Heartbeat(); !errors.Is(err, db.ErrSessionOwnershipLost) {
		t.Fatalf("heartbeat after revocation returned %v, want ErrSessionOwnershipLost", err)
	}

	select {
	case got := <-status:
		if !got.OwnershipLost {
			t.Fatalf("client received session status %+v, want OwnershipLost", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("client never received NotifySessionStatus with OwnershipLost")
	}

	// Every later coordinator save fails with the ownership error.
	if err := coordinator.Save(); !errors.Is(err, db.ErrSessionOwnershipLost) {
		t.Fatalf("save after revocation returned %v, want ErrSessionOwnershipLost", err)
	}
	if err := client.Send(&agent.Request{Content: "post-loss prompt", TurnID: "turn-post-loss"}); err != nil {
		t.Fatalf("post-loss send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("post-loss turn: %v", err)
	}
	runtime.coordinatorMu.Lock()
	coordinator = runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coordinator == nil || coordinator.ID() != sessionID {
		t.Fatal("hub coordinator was replaced after lease loss")
	}
	if err := coordinator.Save(); !errors.Is(err, db.ErrSessionOwnershipLost) {
		t.Fatalf("save after post-loss turn returned %v, want ErrSessionOwnershipLost", err)
	}
	h.Close()
	if persistenceErr := h.PersistenceError(); !errors.Is(persistenceErr, db.ErrSessionOwnershipLost) {
		t.Fatalf("hub persistence error = %v, want ErrSessionOwnershipLost", persistenceErr)
	}
	if err := a.Exit(); err != nil {
		t.Fatalf("agent exit: %v", err)
	}
}

func TestHubLeaseSurvivesSimulatedSleepSameToken(t *testing.T) {
	server := streamingMockServer(t, "awake answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	h, err := New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer h.Close()
	defer a.Exit()

	client := connectHub(t, h)
	defer client.Close()
	if _, err := client.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach: %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()

	if err := client.Send(&agent.Request{Content: "before sleep", TurnID: "turn-sleep-1"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}
	sessionID := runtime.SessionID()

	// Simulate host sleep longer than sessionLeaseTTL (lease_expires_at in past, same token).
	if err := database.Model(&db.ConversationSession{}).
		Where("id = ?", sessionID).
		Update("lease_expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	runtime.coordinatorMu.Lock()
	coord := runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coord == nil {
		t.Fatal("expected coordinator")
	}

	// Both Heartbeat() and Save() succeed after wake when the same token still holds the row.
	if err := coord.Heartbeat(); err != nil {
		t.Fatalf("heartbeat after simulated sleep failed: %v", err)
	}
	if err := coord.Save(); err != nil {
		t.Fatalf("save after simulated sleep failed: %v", err)
	}
	if err := h.PersistenceError(); err != nil {
		t.Fatalf("unexpected persistence error after wake: %v", err)
	}

	// Also verify Save() alone recovers if called before Heartbeat() after wake.
	if err := database.Model(&db.ConversationSession{}).
		Where("id = ?", sessionID).
		Update("lease_expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatalf("expire lease again: %v", err)
	}
	if err := coord.Save(); err != nil {
		t.Fatalf("save-before-heartbeat after simulated sleep failed: %v", err)
	}
}

// TestHubRecorderStreamingDoesNotBlockOnSQLitePerToken verifies that streaming
// 500 rapid reasoning tokens through rt.record() with an active coordinator
// does not execute synchronous per-token SQLite writes, while still persisting
// the complete 500-token transcript promptly on turn end / Close.
func TestHubRecorderStreamingDoesNotBlockOnSQLitePerToken(t *testing.T) {
	server := streamingMockServer(t, "unused")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	var sqliteUpdates atomic.Int64
	if err := database.Callback().Update().After("gorm:update").Register("test:count_session_updates", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "conversation_sessions" {
			sqliteUpdates.Add(1)
		}
	}); err != nil {
		t.Fatalf("register update counter: %v", err)
	}

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	a.InitializeHistory()
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() {
		_ = runtime.close()
		if exitErr := a.Exit(); exitErr != nil {
			t.Errorf("agent exit: %v", exitErr)
		}
	})

	summary, err := runtime.ensureCoordinator()
	if err != nil {
		t.Fatalf("ensureCoordinator: %v", err)
	}
	sessionID := summary.ID

	const tokenCount = 500
	const turnID = "turn-stream-500"
	const tokenChunk = "ab "

	runtime.projMu.Lock()
	if err := runtime.Projector.AppendUserMessageForTurn("user:stream-500", turnID, "think hard", "", ""); err != nil {
		runtime.projMu.Unlock()
		t.Fatalf("append user message: %v", err)
	}
	runtime.projMu.Unlock()

	events := make(chan *agent.Event, tokenCount+1)
	for i := 0; i < tokenCount; i++ {
		events <- &agent.Event{
			Seq:          uint64(i + 1),
			Kind:         agent.EventKindTurn,
			TurnID:       turnID,
			GenerationID: "gen-stream-500",
			Type:         agent.EventTypeReasoning,
			Phase:        agent.TurnPhaseStreamingReasoning,
			Content:      tokenChunk,
		}
	}
	events <- &agent.Event{
		Seq:          tokenCount + 1,
		Kind:         agent.EventKindTurn,
		TurnID:       turnID,
		GenerationID: "gen-stream-500",
		Phase:        agent.TurnPhaseCompleted,
		End:          true,
	}
	close(events)

	updatesBefore := sqliteUpdates.Load()
	start := time.Now()
	runtime.record(events)
	recordElapsed := time.Since(start)

	if gotSeq := runtime.Journal.lastSeq(); gotSeq < tokenCount+1 {
		t.Fatalf("journal lastSeq = %d, want >= %d", gotSeq, tokenCount+1)
	}
	updatesDuringRecord := sqliteUpdates.Load() - updatesBefore
	if updatesDuringRecord >= 50 {
		t.Fatalf("SQLite updates during 500-token stream = %d, want debounced (< 50)", updatesDuringRecord)
	}
	if recordElapsed > 5*time.Second {
		t.Fatalf("rt.record took %v for 500 streaming tokens; expected non-blocking hot path", recordElapsed)
	}

	expectedReasoning := strings.Repeat(tokenChunk, tokenCount)
	waitFor(t, "turn-end flush of 500-token reasoning transcript", func() bool {
		row, err := database.GetConversationSession(sessionID, directory)
		if err != nil {
			return false
		}
		var snap transcript.Snapshot
		if err := json.Unmarshal(row.Transcript, &snap); err != nil {
			return false
		}
		for _, item := range snap.Items {
			if item.Kind == transcript.KindReasoning && item.Text == expectedReasoning {
				return true
			}
		}
		return false
	})

	if closeErr := runtime.close(); closeErr != nil {
		t.Fatalf("runtime close: %v", closeErr)
	}
	row, err := database.GetConversationSession(sessionID, directory)
	if err != nil {
		t.Fatalf("read row after close: %v", err)
	}
	var finalSnap transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &finalSnap); err != nil {
		t.Fatalf("unmarshal final transcript: %v", err)
	}
	if err := finalSnap.Validate(); err != nil {
		t.Fatalf("final transcript invalid: %v", err)
	}
	found := false
	for _, item := range finalSnap.Items {
		if item.Kind == transcript.KindReasoning && item.Text == expectedReasoning {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("persisted row after close missing full 500-token reasoning text")
	}
}

// TestHubCoordinatorConcurrentSaveAndCloseWithInFlightFlush exercises concurrent
// debounced flushes, explicit Save() calls, and Close() against active
// transcript mutations to verify that:
// 1. An older background flush can never overwrite a newer Save() snapshot.
// 2. Save() never returns before the latest dirty transcript is persisted.
// 3. Close() racing with an in-flight flush never loses the final tokens.
func TestHubCoordinatorConcurrentSaveAndCloseWithInFlightFlush(t *testing.T) {
	server := streamingMockServer(t, "unused")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	a.InitializeHistory()
	go a.Run()
	runtime, err := NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() {
		_ = runtime.close()
		if exitErr := a.Exit(); exitErr != nil {
			t.Errorf("agent exit: %v", exitErr)
		}
	})

	summary, err := runtime.ensureCoordinator()
	if err != nil {
		t.Fatalf("ensureCoordinator: %v", err)
	}
	sessionID := summary.ID

	runtime.coordinatorMu.Lock()
	coord := runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coord == nil {
		t.Fatal("expected coordinator")
	}

	const turnID = "turn-race-flush"
	runtime.projMu.Lock()
	if err := runtime.Projector.AppendUserMessageForTurn("user:race", turnID, "race prompt", "", ""); err != nil {
		runtime.projMu.Unlock()
		t.Fatalf("append user message: %v", err)
	}
	runtime.projMu.Unlock()

	// Drive rapid mutations while firing concurrent RequestFlush() and Save() calls.
	const rounds = 60
	var expected strings.Builder
	for i := 0; i < rounds; i++ {
		chunk := "tok-"
		expected.WriteString(chunk)
		runtime.projMu.Lock()
		if err := runtime.Projector.Apply(&agent.Event{
			Seq:          uint64(i + 1),
			Kind:         agent.EventKindTurn,
			TurnID:       turnID,
			GenerationID: "gen-race",
			Type:         agent.EventTypeReasoning,
			Phase:        agent.TurnPhaseStreamingReasoning,
			Content:      chunk,
		}); err != nil {
			runtime.projMu.Unlock()
			t.Fatalf("apply token %d: %v", i, err)
		}
		runtime.projMu.Unlock()

		// Trigger background flush concurrently with explicit Save().
		coord.RequestFlush()
		if i%10 == 0 {
			if err := coord.Save(); err != nil {
				t.Fatalf("concurrent Save at round %d: %v", i, err)
			}
		}
	}

	// Append a final marker token and immediately race RequestFlush() + Close().
	const finalMarker = "FINAL-MARKER"
	expected.WriteString(finalMarker)
	runtime.projMu.Lock()
	if err := runtime.Projector.Apply(&agent.Event{
		Seq:          rounds + 1,
		Kind:         agent.EventKindTurn,
		TurnID:       turnID,
		GenerationID: "gen-race",
		Type:         agent.EventTypeReasoning,
		Phase:        agent.TurnPhaseStreamingReasoning,
		Content:      finalMarker,
	}); err != nil {
		runtime.projMu.Unlock()
		t.Fatalf("apply final marker: %v", err)
	}
	runtime.projMu.Unlock()

	coord.RequestFlush()
	if err := runtime.close(); err != nil {
		t.Fatalf("runtime close: %v", err)
	}

	row, err := database.GetConversationSession(sessionID, directory)
	if err != nil {
		t.Fatalf("read row after close: %v", err)
	}
	var snap transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &snap); err != nil {
		t.Fatalf("unmarshal transcript: %v", err)
	}
	found := false
	for _, item := range snap.Items {
		if item.Kind == transcript.KindReasoning && item.Text == expected.String() {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("final persisted transcript missing expected reasoning text (len=%d); items=%+v", expected.Len(), snap.Items)
	}
}
