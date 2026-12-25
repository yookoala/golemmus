package hub

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// supervisorConfigFor builds the supervisor configuration the daemon hands
// its supervisor: application config, database, and the default work dir.
func supervisorConfigFor(serverURL string, database *db.DB, directory string) supervisorConfig {
	return supervisorConfig{
		AppConfig:            mockAgentConfig(serverURL),
		DB:                   database,
		WorkDir:              directory,
		DefaultLocalExecutor: true,
	}
}

// TestSupervisorDefaultRuntimeParity drives the full Phase 3 hub scenario —
// send, stream, journal subscribe, persistence, and the restore handoff —
// through a hub whose state lives in a supervisor-owned runtime. Every
// observable wire behavior must match the pre-supervisor hub: same client
// calls, same events, same persisted row, same restore semantics.
func TestSupervisorExplicitSessionLifecycle(t *testing.T) {
	server := streamingMockServer(t, "supervisor answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Seed a closed conversation row in the hub directory for the restore leg.
	seedAgent := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	seedAgent.InitializeHistory()
	historyBytes, err := seedAgent.EncodeHistory()
	if err != nil {
		t.Fatalf("encode seed history: %v", err)
	}
	seedProjector := projector.New()
	if err := seedProjector.AppendUserMessageForTurn("user:turn-seed", "turn-seed", "supervisor seed", "test-model", "test"); err != nil {
		t.Fatalf("seed transcript: %v", err)
	}
	seedData, err := json.Marshal(seedProjector.Snapshot())
	if err != nil {
		t.Fatalf("encode seed transcript: %v", err)
	}
	seeded, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History:    historyBytes,
		Transcript: seedData,
		Preview:    "supervisor seed",
	})
	if err != nil {
		t.Fatalf("create seed row: %v", err)
	}
	if err := seedAgent.Exit(); err != nil {
		t.Fatalf("seed agent exit: %v", err)
	}

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}

	// A fresh supervised hub holds zero runtimes until a client explicitly
	// creates or attaches a session.
	if count := h.sup.runtimeCount(); count != 0 {
		t.Fatalf("supervisor runtime count = %d, want 0 before any session create/attach", count)
	}

	client := connectHub(t, h)
	defer client.Close()

	// Unattached connections cannot send until they create or attach a session.
	if err := client.Send(&agent.Request{Content: "rejected", TurnID: "turn-rejected"}); err == nil {
		t.Fatal("send on an unattached connection succeeded, want rejection")
	}

	created, err := client.CreateSession(directory)
	if err != nil {
		t.Fatalf("sessions_create: %v", err)
	}
	sessionID := created.SessionID
	if sessionID == "" || created.Role != RoleWireController || created.Session == nil || created.Session.ID != sessionID {
		t.Fatalf("sessions_create result = %+v, want session id, controller role, and summary", created)
	}
	if count := h.sup.runtimeCount(); count != 1 {
		t.Fatalf("supervisor runtime count = %d, want 1", count)
	}
	createdRuntime := h.sup.runtimeFor(sessionID)
	if createdRuntime == nil || createdRuntime.Agent == nil || createdRuntime.Projector == nil || createdRuntime.Journal == nil {
		t.Fatalf("created runtime is not fully built: %#v", createdRuntime)
	}
	if createdRuntime.Directory != directory {
		t.Fatalf("created runtime directory = %q, want %q", createdRuntime.Directory, directory)
	}

	events, cancel := client.Subscribe()
	defer cancel()

	// Send/stream on the created session.
	if err := client.Send(&agent.Request{Content: "hello supervisor", TurnID: "turn-abc"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}

	// The canonical transcript is the runtime's projector.
	snapshot := createdRuntime.Projector.Snapshot()
	var sawUser, sawAssistant bool
	for _, item := range snapshot.Items {
		switch item.Kind {
		case transcript.KindUserMessage:
			if item.ID == "user:turn-abc" && item.Text == "hello supervisor" {
				sawUser = true
			}
		case transcript.KindAssistantText:
			if item.Text == "supervisor answer" {
				sawAssistant = true
			}
		}
	}
	if !sawUser || !sawAssistant {
		t.Fatalf("runtime projector = %#v, want the turn's user and assistant items", snapshot.Items)
	}

	// Persistence: the row existed from birth and carries the same transcript
	// once the turn-end flush completes.
	var rowSnapshot transcript.Snapshot
	waitFor(t, "hub row transcript to match projector snapshot", func() bool {
		row, err := database.GetConversationSession(sessionID, "")
		if err != nil {
			return false
		}
		var decoded transcript.Snapshot
		if err := json.Unmarshal(row.Transcript, &decoded); err != nil {
			return false
		}
		rowSnapshot = decoded
		return jsonEqual(decoded, snapshot)
	})
	if !jsonEqual(rowSnapshot, snapshot) {
		t.Fatalf("hub row transcript does not match the projector snapshot:\nrow:  %#v\nproj: %#v", rowSnapshot.Items, snapshot.Items)
	}
	if _, err := database.LeaseConversationSession(sessionID, "", "outsider", 30*time.Second); err == nil {
		if releaseErr := database.ReleaseConversationSessionLease(sessionID, "outsider"); releaseErr != nil {
			t.Errorf("release outsider lease: %v", releaseErr)
		}
		t.Fatal("outsider leased the row the hub coordinator holds")
	}

	// A second connection views the same runtime's stream.
	second := connectHub(t, h)
	defer second.Close()
	if _, err := second.ViewSession(sessionID); err != nil {
		t.Fatalf("view session: %v", err)
	}
	secondEvents, cancelSecond := second.Subscribe()
	defer cancelSecond()
	if err := client.Send(&agent.Request{Content: "second turn", TurnID: "turn-second"}); err != nil {
		t.Fatalf("second send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	var secondSawTurn bool
	deadline := time.After(10 * time.Second)
	for !secondSawTurn {
		select {
		case event := <-secondEvents:
			if event != nil && event.Kind == agent.EventKindTurn && event.End && event.TurnID == "turn-second" {
				secondSawTurn = true
			}
		case <-deadline:
			t.Fatal("the second client never received the turn it was replayed")
		}
	}

	// Cold attach + restore_commit on the seeded row opens a dedicated runtime
	// and adopts the restored row.
	attached, err := client.AttachSession(seeded.ID)
	if err != nil {
		t.Fatalf("sessions_attach: %v", err)
	}
	if attached.AttachID == "" || attached.Session == nil || attached.Session.ID != seeded.ID {
		t.Fatalf("cold attach result = %+v, want attach id and session %s", attached, seeded.ID)
	}
	committed, err := client.RestoreCommit(attached.AttachID)
	if err != nil {
		t.Fatalf("restore_commit: %v", err)
	}
	var committedSeed bool
	for _, item := range committed.Window.Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "supervisor seed" {
			committedSeed = true
		}
	}
	if !committedSeed {
		t.Fatalf("commit baseline = %#v, want the seeded conversation", committed.Window.Items)
	}
	restoredRuntime := h.sup.runtimeFor(seeded.ID)
	if restoredRuntime == nil || restoredRuntime.SessionID() != seeded.ID {
		t.Fatalf("restored runtime = %+v, want session %s", restoredRuntime, seeded.ID)
	}

	// Close saves every runtime, releases every lease, and exits agents.
	h.Close()
	if persistenceErr := h.PersistenceError(); persistenceErr != nil {
		t.Fatalf("hub persistence error: %v", persistenceErr)
	}
	if _, err := database.LeaseConversationSession(seeded.ID, "", "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease after hub close: %v", err)
	}
	_ = database.ReleaseConversationSessionLease(seeded.ID, "outsider")
	if _, err := database.LeaseConversationSession(sessionID, "", "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease on the first row after hub close: %v", err)
	}
	_ = database.ReleaseConversationSessionLease(sessionID, "outsider")
}

// stalledPeerBufferFrames is how many frames the stalled client's socket buffer
// holds, and stalledPeerDrainInterval how long it takes it to consume one. The
// hub's injected write timeout is shorter than the drain interval, so the first
// write that finds the buffer full is the one the deadline cancels.
const (
	stalledPeerBufferFrames  = 4
	stalledPeerDrainInterval = 300 * time.Millisecond
)

// stalledPeerConn models a client that stops draining its socket: writes that
// find its buffer full block until a slot frees or the hub's write deadline
// expires. It implements net.Conn so conn.writeFrame's deadline assertion
// applies to it.
type stalledPeerConn struct {
	mu        sync.Mutex
	deadline  time.Time
	buffered  int
	lastDrain time.Time
	frames    []rawWireFrame
	pending   []byte

	closeOnce sync.Once
	closed    chan struct{}
}

func newStalledPeerConn(request wire.Request) *stalledPeerConn {
	encoded, err := json.Marshal(request)
	if err != nil {
		panic(err)
	}
	return &stalledPeerConn{
		pending:   append(encoded, '\n'),
		lastDrain: time.Now(),
		closed:    make(chan struct{}),
	}
}

func (c *stalledPeerConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()
	<-c.closed
	return 0, net.ErrClosed
}

func (c *stalledPeerConn) Write(p []byte) (int, error) {
	for {
		c.mu.Lock()
		c.drainLocked()
		if c.buffered < stalledPeerBufferFrames {
			c.buffered++
			var frame rawWireFrame
			if err := json.Unmarshal(p, &frame); err == nil {
				c.frames = append(c.frames, frame)
			}
			c.mu.Unlock()
			return len(p), nil
		}
		deadline := c.deadline
		c.mu.Unlock()
		if deadline.IsZero() {
			return 0, os.ErrDeadlineExceeded
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		if remaining > 10*time.Millisecond {
			remaining = 10 * time.Millisecond
		}
		time.Sleep(remaining)
	}
}

// drainLocked releases the frames the client has consumed since its last drain.
func (c *stalledPeerConn) drainLocked() {
	now := time.Now()
	for c.buffered > 0 && now.Sub(c.lastDrain) >= stalledPeerDrainInterval {
		c.buffered--
		c.lastDrain = c.lastDrain.Add(stalledPeerDrainInterval)
	}
}

func (c *stalledPeerConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *stalledPeerConn) SetDeadline(value time.Time) error { return c.SetWriteDeadline(value) }

func (c *stalledPeerConn) SetReadDeadline(value time.Time) error { return nil }

func (c *stalledPeerConn) SetWriteDeadline(value time.Time) error {
	c.mu.Lock()
	c.deadline = value
	c.mu.Unlock()
	return nil
}

func (c *stalledPeerConn) LocalAddr() net.Addr  { return localhostAddr("stalled-local") }
func (c *stalledPeerConn) RemoteAddr() net.Addr { return localhostAddr("stalled-remote") }

func (c *stalledPeerConn) delivered() []rawWireFrame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]rawWireFrame(nil), c.frames...)
}

func (c *stalledPeerConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

type localhostAddr string

func (a localhostAddr) Network() string { return string(a) }
func (a localhostAddr) String() string  { return string(a) }

// TestConnWriteDeadlineDisconnectsStalledConnection pins master §5.3's
// slow-subscriber backstop: a connection whose write deadline expires gets one
// final event_gap frame and is closed, while a healthy connection on the same
// hub keeps streaming without gaps.
func TestConnWriteDeadlineDisconnectsStalledConnection(t *testing.T) {
	server := streamingMockServer(t, "deadline answer")
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	// Populate the journal so the stalled connection has a replay to drain.
	hubHealthy, healthySide := net.Pipe()
	go h.ServeConn(hubHealthy)
	healthy := newRawWireClient(healthySide)
	healthy.startReader()
	mustRPC(t, healthy, "attach-healthy", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()})
	if err := healthy.send(hubRequest("sub-healthy", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})); err != nil {
		t.Fatalf("healthy subscribe: %v", err)
	}
	for {
		frame := nextFrame(t, healthy, 5*time.Second)
		if frame.Method == wire.NotifySessionState || frame.Method == wire.NotifyQueueUpdate || frame.Method == wire.NotifySessionPresence {
			continue
		}
		if frame.ID != "sub-healthy" {
			t.Fatalf("first healthy frame = %+v, want the subscribe response", frame)
		}
		break
	}
	for turn := 0; turn < 3; turn++ {
		if err := healthy.send(hubRequest("send-health", wire.MethodSend, wire.SendParams{
			Request: agent.Request{Kind: agent.RequestKindUser, Content: "deadline prompt", TurnID: "deadline-turn"},
		})); err != nil {
			t.Fatalf("send: %v", err)
		}
		waitForJournalAdvance(t, rt)
	}

	// The stalled connection subscribes and then drains slower than the hub's
	// injected write timeout, so one of its writes is cut off by the deadline.
	stalled := newStalledPeerConn(hubRequest("sub-stalled", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0, SessionID: rt.SessionID()}))
	h.SetWriteTimeout(stalledPeerDrainInterval / 3)
	done := make(chan struct{})
	go func() {
		h.ServeConn(stalled)
		close(done)
	}()
	waitFor(t, "the stalled connection to be closed by its write deadline", func() bool {
		return stalled.isClosed()
	})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ServeConn did not return for the stalled connection")
	}

	frames := stalled.delivered()
	if len(frames) == 0 {
		t.Fatal("stalled connection received no frames before its close")
	}
	last := frames[len(frames)-1]
	if last.Method != wire.NotifyEventGap {
		t.Fatalf("stalled connection's last frame = %+v, want the final event_gap", last)
	}
	if len(frames) > stalledPeerBufferFrames+1 {
		t.Fatalf("stalled connection received %d frames, want at most its socket buffer (%d) plus the final gap", len(frames), stalledPeerBufferFrames)
	}
	var gap wire.EventGapParams
	if err := json.Unmarshal(last.Params, &gap); err != nil {
		t.Fatalf("decode final event_gap: %v", err)
	}
	if gap.FromSeq == 0 || gap.OldestSeq == 0 {
		t.Fatalf("final event_gap = %+v, want non-zero from_seq and oldest_seq", gap)
	}
	var lastEventSeq uint64
	for _, frame := range frames[:len(frames)-1] {
		if frame.ID != "" || frame.Method == wire.NotifySessionState || frame.Method == wire.NotifySessionPresence {
			// Skip the subscribe response and session_state/session_presence lifecycle transitions.
			continue
		}
		if frame.Method != wire.NotifyEvent {
			t.Fatalf("stalled connection frame = %+v, want an event frame", frame)
		}
		var event wire.EventFrame
		if err := json.Unmarshal(frame.Params, &event); err != nil {
			t.Fatalf("decode delivered event: %v", err)
		}
		lastEventSeq = event.Seq
	}
	if gap.FromSeq <= lastEventSeq {
		t.Fatalf("final event_gap from_seq = %d, want it ahead of the last delivered seq %d", gap.FromSeq, lastEventSeq)
	}
	if gap.OldestSeq > gap.FromSeq {
		t.Fatalf("final event_gap oldest_seq = %d, want it not newer than from_seq %d", gap.OldestSeq, gap.FromSeq)
	}

	// Healthy connections are unaffected: the hub keeps streaming and serving.
	if err := healthy.send(hubRequest("send-after", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, Content: "after deadline", TurnID: "after-deadline-turn"},
	})); err != nil {
		t.Fatalf("post-deadline send: %v", err)
	}
	events, gaps, responses := collectFrames(t, healthy, 2*time.Second)
	if len(gaps) != 0 {
		t.Fatalf("healthy client received %d event_gap notifications, want none", len(gaps))
	}
	if len(events) == 0 {
		t.Fatal("healthy client received no event frames")
	}
	for index := 1; index < len(events); index++ {
		if events[index].Seq != events[index-1].Seq+1 {
			t.Fatalf("healthy client seq jump: %d after %d, want a contiguous stream", events[index].Seq, events[index-1].Seq)
		}
	}
	if last := events[len(events)-1].Seq; last < rt.Journal.lastSeq() {
		t.Fatalf("healthy client last seq = %d, want at least the journal seq %d", last, rt.Journal.lastSeq())
	}
	var answered bool
	for _, response := range responses {
		if response.ID == "send-after" {
			answered = true
		}
	}
	if !answered {
		t.Fatalf("healthy client responses = %+v, want the send-after response", responses)
	}
}

// hubRequest builds one wire request with marshalled params.
func hubRequest(id, method string, params any) wire.Request {
	return wire.Request{ID: id, Method: method, Params: mustJSON(params)}
}

// nextFrame waits for the next frame one raw wire client receives.
func nextFrame(t *testing.T, client *rawWireClient, timeout time.Duration) rawWireFrame {
	t.Helper()
	select {
	case frame, ok := <-client.frames:
		if !ok {
			t.Fatal("the hub closed the client's stream")
		}
		return frame
	case <-time.After(timeout):
		t.Fatalf("no frame received within %v", timeout)
	}
	return rawWireFrame{}
}

// collectFrames consumes everything one raw wire client receives within the
// quiet window, split into event frames, gap notifications, and responses.
func collectFrames(t *testing.T, client *rawWireClient, quiet time.Duration) ([]wire.EventFrame, []rawWireFrame, []rawWireFrame) {
	t.Helper()
	var events []wire.EventFrame
	var gaps, responses []rawWireFrame
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				return events, gaps, responses
			}
			switch {
			case frame.ID != "":
				responses = append(responses, frame)
			case frame.Method == wire.NotifyEvent:
				var event wire.EventFrame
				if err := json.Unmarshal(frame.Params, &event); err == nil {
					events = append(events, event)
				}
			case frame.Method == wire.NotifyEventGap:
				gaps = append(gaps, frame)
			}
		case <-time.After(quiet):
			return events, gaps, responses
		}
	}
}

// createConversationRow seeds one blob-bearing conversation row in one
// directory and returns it.
func createConversationRow(t *testing.T, database *db.DB, directory, preview string) db.ConversationSession {
	t.Helper()
	transcriptData, err := json.Marshal(projector.New().Snapshot())
	if err != nil {
		t.Fatalf("encode empty transcript: %v", err)
	}
	historyBytes, err := json.Marshal(map[string]any{
		"version": 1,
		"messages": []map[string]any{
			{"role": "system", "parts": []map[string]any{{"type": "text", "text": "hub stub history"}}},
			{"role": "human", "parts": []map[string]any{{"type": "text", "text": preview}}},
		},
		"last_user_index": 1,
	})
	if err != nil {
		t.Fatalf("encode seed history: %v", err)
	}
	row, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History:    historyBytes,
		Transcript: transcriptData,
		Preview:    preview,
		Title:      preview,
	})
	if err != nil {
		t.Fatalf("create conversation row in %s: %v", directory, err)
	}
	return row
}

// promptOfAgent returns the agent's composed system prompt from its installed
// history: the skills block and any configured prompt live there.
func promptOfAgent(t *testing.T, a *agent.Agent) string {
	t.Helper()
	history, err := a.GetHistory()
	if err != nil || len(history) == 0 {
		t.Fatalf("agent history unavailable: %v", err)
	}
	if len(history[0].Parts) == 0 {
		t.Fatalf("agent system message has no content part")
	}
	text, ok := history[0].Parts[0].(session.TextPart)
	if !ok {
		t.Fatalf("agent system message is not text content: %#v", history[0].Parts[0])
	}
	return text.Text
}

// TestDirectoryBoundRuntimeConstruction pins the factory contract: every
// runtime it opens is bound to its conversation row's directory — session
// manager, local executor, and skill discovery — and attach parameters apply
// only to the runtime they built.
func TestDirectoryBoundRuntimeConstruction(t *testing.T) {
	server := streamingMockServer(t, "factory answer")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)

	skillDir := filepath.Join(dirB, ".golemmus", "skills", "bravo-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: bravo-skill\ndescription: A session-scoped skill\n---\nBravo instruction body\n"), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	rowB := createConversationRow(t, database, dirB, "session in b")

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirA))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// Creating a session in dirA builds a directory-bound runtime for dirA.
	clientA := connectHub(t, h)
	defer clientA.Close()
	createdA, err := clientA.CreateSession(dirA)
	if err != nil {
		t.Fatalf("create session A: %v", err)
	}
	hubRuntime := h.sup.runtimeFor(createdA.SessionID)
	if hubRuntime == nil {
		t.Fatal("missing runtime for created session A")
	}
	if hubRuntime.Directory != dirA {
		t.Fatalf("runtime A directory = %q, want %q", hubRuntime.Directory, dirA)
	}
	if workDir := hubRuntime.Agent.ActiveExecutor().Identity().WorkDir; workDir != dirA {
		t.Fatalf("runtime A executor workdir = %q, want %q", workDir, dirA)
	}

	runtimeB, err := h.sup.openRuntime(rowB.ID, wire.AttachParams{SystemPrompt: "b-only prompt"})
	if err != nil {
		t.Fatalf("open runtime for %s: %v", rowB.ID, err)
	}
	if runtimeB == hubRuntime {
		t.Fatal("opening a second session reused the default runtime")
	}
	if runtimeB.Directory != dirB {
		t.Fatalf("runtime B directory = %q, want %q", runtimeB.Directory, dirB)
	}
	if workDir := runtimeB.Agent.ActiveExecutor().Identity().WorkDir; workDir != dirB {
		t.Fatalf("runtime B executor workdir = %q, want the row directory %q", workDir, dirB)
	}
	if registered := h.sup.runtimeFor(rowB.ID); registered != runtimeB {
		t.Fatal("runtime B is not registered under its conversation row")
	}
	if count := h.sup.runtimeCount(); count != 2 {
		t.Fatalf("supervisor runtime count = %d, want the default runtime plus runtime B", count)
	}

	// Skill discovery is directory-bound: dirB's skill reaches only B's agent.
	if prompt := promptOfAgent(t, runtimeB.Agent); !strings.Contains(prompt, "bravo-skill") {
		t.Fatalf("runtime B system prompt does not carry the skill of %s:\n%s", dirB, prompt)
	}
	if prompt := promptOfAgent(t, hubRuntime.Agent); strings.Contains(prompt, "bravo-skill") {
		t.Fatalf("default runtime system prompt carries a skill of another directory:\n%s", prompt)
	}
	// Attach params apply only at factory construction.
	if prompt := promptOfAgent(t, runtimeB.Agent); !strings.Contains(prompt, "b-only prompt") {
		t.Fatalf("runtime B system prompt does not carry the attach system prompt:\n%s", prompt)
	}
	if prompt := promptOfAgent(t, hubRuntime.Agent); strings.Contains(prompt, "b-only prompt") {
		t.Fatalf("the attach system prompt leaked into the default runtime:\n%s", prompt)
	}
	// The skill tools are registered on the built agent (registry probe).
	if !runtimeB.Agent.HasTool("skill") || !runtimeB.Agent.HasTool("list_skills") {
		t.Fatal("runtime B's tool registry does not carry the skill tools")
	}

	// An unknown agent profile is a factory failure, not a silent default.
	rowD := createConversationRow(t, database, dirB, "session d")
	if _, err := h.sup.openRuntime(rowD.ID, wire.AttachParams{AgentProfile: "no-such-profile"}); err == nil ||
		!strings.Contains(err.Error(), "no-such-profile") {
		t.Fatalf("open with an unknown agent profile = %v, want a profile-not-found failure", err)
	}
	if count := h.sup.runtimeCount(); count != 2 {
		t.Fatalf("supervisor runtime count after a failed open = %d, want the failed runtime not to be kept", count)
	}
}

// TestMaxLiveRuntimesRejection pins the cap: the default runtime counts, a
// second open is allowed, and the third is a typed max_sessions_reached
// rejection rather than an eviction.
func TestMaxLiveRuntimesRejection(t *testing.T) {
	server := streamingMockServer(t, "capacity answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	rowB := createConversationRow(t, database, directory, "session b")
	rowC := createConversationRow(t, database, directory, "session c")

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.MaxLiveRuntimes = 2
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()
	if _, err := client.CreateSession(directory); err != nil {
		t.Fatalf("create session A: %v", err)
	}
	if _, err := h.sup.openRuntime(rowB.ID, wire.AttachParams{}); err != nil {
		t.Fatalf("open runtime B: %v", err)
	}
	if _, err := h.sup.openRuntime(rowC.ID, wire.AttachParams{}); !errors.Is(err, ErrMaxSessionsReached) {
		t.Fatalf("open runtime C = %v, want %s", err, maxSessionsReason)
	}
	if _, err := client.CreateSession(directory); err == nil || !strings.Contains(err.Error(), maxSessionsReason) {
		t.Fatalf("sessions_create at capacity = %v, want %s", err, maxSessionsReason)
	}
	if count := h.sup.runtimeCount(); count != 2 {
		t.Fatalf("supervisor runtime count = %d after a rejected open, want the cap (2) to stay intact", count)
	}
	// Re-opening a session that is already live returns that runtime: the cap
	// is about distinct sessions, not about calls.
	again, err := h.sup.openRuntime(rowB.ID, wire.AttachParams{})
	if err != nil {
		t.Fatalf("re-open runtime B: %v", err)
	}
	if again != h.sup.runtimeFor(rowB.ID) {
		t.Fatal("re-opening a live session built a second runtime for the same row")
	}
}

// TestSessionsListCarriesLiveState pins the hub-level listing: blob-free
// summaries for every row, each one tagged with the live state the supervisor
// holds for it, and scoped by directory.
func TestSessionsListCarriesLiveState(t *testing.T) {
	server := streamingMockServer(t, "listing answer")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)
	rowB := createConversationRow(t, database, dirB, "listing session b")
	rowC := createConversationRow(t, database, dirA, "listing session c")

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirA))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// Attach a second client to rowB, then create a session in dirA and drive a
	// turn so dirA is newest while both sessions have active controllers.
	clientB := dialRawHub(t, h)
	mustRPC(t, clientB, "attach-b", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rowB.ID})

	client := connectHub(t, h)
	defer client.Close()
	created, err := client.CreateSession(dirA)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	defaultID := created.SessionID
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{Content: "listing prompt", TurnID: "listing-turn"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}

	connSide, serverSide := net.Pipe()
	go h.ServeConn(serverSide)
	wireClient := newRawWireClient(connSide)
	wireClient.startReader()
	defer connSide.Close()

	if err := wireClient.send(hubRequest("list-all", wire.MethodSessionsList, wire.SessionsListParams{})); err != nil {
		t.Fatalf("sessions_list: %v", err)
	}
	listed := decodeResult(t, nextFrame(t, wireClient, 5*time.Second), wire.MethodSessionsList)
	if len(listed) != 3 {
		t.Fatalf("sessions_list returned %d rows, want the hub row plus rows %s and %s", len(listed), rowB.ID, rowC.ID)
	}
	byID := make(map[string]wire.SessionRuntimeInfo, len(listed))
	for _, info := range listed {
		byID[info.ID] = info
	}
	hubRow, ok := byID[defaultID]
	if !ok {
		t.Fatalf("sessions_list omits the hub conversation %s: %+v", defaultID, listed)
	}
	if hubRow.Directory != dirA || hubRow.Preview != "listing prompt" {
		t.Fatalf("hub row summary = %+v, want its directory and prompt preview", hubRow)
	}
	if !hubRow.Live || hubRow.State != wire.SessionStateAttached {
		t.Fatalf("hub row state = %+v, want attached", hubRow)
	}
	openedRow, ok := byID[rowB.ID]
	if !ok {
		t.Fatalf("sessions_list omits the opened row %s: %+v", rowB.ID, listed)
	}
	if openedRow.Directory != dirB || openedRow.Preview != "listing session b" {
		t.Fatalf("opened row summary = %+v, want the stored directory and preview", openedRow)
	}
	if !openedRow.Live || openedRow.State != wire.SessionStateAttached {
		t.Fatalf("opened row state = %+v, want attached", openedRow)
	}
	quietRow, ok := byID[rowC.ID]
	if !ok {
		t.Fatalf("sessions_list omits row %s: %+v", rowC.ID, listed)
	}
	if quietRow.Live || quietRow.State != wire.SessionStateIdle {
		t.Fatalf("unopened row state = %+v, want idle", quietRow)
	}

	if err := wireClient.send(hubRequest("list-dir-b", wire.MethodSessionsList, wire.SessionsListParams{Directory: dirB})); err != nil {
		t.Fatalf("scoped sessions_list: %v", err)
	}
	scoped := decodeResult(t, nextFrame(t, wireClient, 5*time.Second), wire.MethodSessionsList)
	if len(scoped) != 1 || scoped[0].ID != rowB.ID {
		t.Fatalf("scoped sessions_list = %+v, want only the row of %s", scoped, dirB)
	}

	if err := wireClient.send(hubRequest("list-dirs", wire.MethodSessionsDirectories, struct{}{})); err != nil {
		t.Fatalf("sessions_directories: %v", err)
	}
	directories := decodeDirectories(t, nextFrame(t, wireClient, 5*time.Second))
	if len(directories) != 2 || directories[0] != dirA || directories[1] != dirB {
		t.Fatalf("sessions_directories = %v, want both session directories newest-first", directories)
	}
}

// TestHubNoPromotedRuntimeState pins that Hub embeds no Runtime, holds no
// default runtime pointer, and mirrors none of Runtime's fields.
func TestHubNoPromotedRuntimeState(t *testing.T) {
	hubType := reflect.TypeOf(Hub{})
	for index := 0; index < hubType.NumField(); index++ {
		field := hubType.Field(index)
		if field.Anonymous {
			t.Fatalf("Hub embeds %s; runtimes must only be managed by supervisor", field.Type)
		}
	}
	for _, name := range []string{
		"rt", "Agent", "Projector", "Journal", "Database", "Directory",
		"coordinator", "coordinatorMu", "projMu", "recorderCancel", "recorderDone",
		"heartbeatDone", "restores", "controller", "cooldownTimer",
		"activeTurnID", "agentExitOnce",
	} {
		if _, found := hubType.FieldByName(name); found {
			t.Fatalf("Hub still mirrors runtime state in field %q", name)
		}
	}

	server := streamingMockServer(t, "promoted answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}

	client := connectHub(t, h)
	defer client.Close()
	created, err := client.CreateSession(directory)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{Content: "promoted prompt", TurnID: "promoted-turn"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}

	runtime := h.sup.runtimeFor(created.SessionID)
	if runtime == nil {
		t.Fatal("supervisor has no runtime for created session")
	}

	h.Close()
	if !runtime.isClosed() {
		t.Fatalf("runtime not closed after Hub.Close: Close must route through the supervisor's runtimes")
	}
}

// decodeResult decodes one successful RPC result into session runtime info.
func decodeResult(t *testing.T, frame rawWireFrame, method string) []wire.SessionRuntimeInfo {
	t.Helper()
	if frame.ID == "" {
		t.Fatalf("frame = %+v, want the %s response", frame, method)
	}
	if frame.Error != "" {
		t.Fatalf("%s failed: %s", method, frame.Error)
	}
	var result []wire.SessionRuntimeInfo
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode %s result: %v", method, err)
	}
	return result
}

// decodeDirectories decodes the sessions_directories result.
func decodeDirectories(t *testing.T, frame rawWireFrame) []string {
	t.Helper()
	if frame.Error != "" {
		t.Fatalf("sessions_directories failed: %s", frame.Error)
	}
	var result []string
	if err := json.Unmarshal(frame.Result, &result); err != nil {
		t.Fatalf("decode sessions_directories result: %v", err)
	}
	return result
}

// TestSessionAttachParamsFirstWins pins that AttachParams shape a runtime only
// on its construction — a later connection joining that live/detached runtime
// with different flags cannot replace the live runtime's system prompt.
func TestSessionAttachParamsFirstWins(t *testing.T) {
	server := streamingMockServer(t, "first wins answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	firstConn := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, firstConn, "fw-create-1", wire.MethodSessionsCreate, wire.SessionsCreateParams{
		Directory:    directory,
		AttachParams: wire.AttachParams{SystemPrompt: "first-wins alpha prompt"},
	}))
	runtime := h.sup.runtimeFor(created.SessionID)
	if runtime == nil {
		t.Fatal("sessions_create with attach params did not build a runtime")
	}
	if prompt := promptOfAgent(t, runtime.Agent); !strings.Contains(prompt, "first-wins alpha prompt") {
		t.Fatalf("runtime prompt built without the first request's attach params:\n%s", prompt)
	}
	mustRPC(t, firstConn, "fw-detach-1", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: created.SessionID})

	secondConn := dialRawHub(t, h)
	mustRPC(t, secondConn, "fw-attach-2", wire.MethodSessionsAttach, wire.SessionsAttachParams{
		SessionID:    created.SessionID,
		AttachParams: wire.AttachParams{SystemPrompt: "second bravo prompt"},
	})

	if live := h.sup.runtimeFor(created.SessionID); live != runtime {
		t.Fatal("a later attach request replaced the live runtime instead of joining it")
	}
	prompt := promptOfAgent(t, runtime.Agent)
	if !strings.Contains(prompt, "first-wins alpha prompt") {
		t.Fatalf("live runtime lost the first-wins prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "second bravo prompt") {
		t.Fatalf("the second connection hijacked the live runtime's prompt:\n%s", prompt)
	}
}

// TestCreatedSessionGraceClosesAndNewSessionStartsFresh pins uniform grace on
// sessions created via sessions_create: disconnecting puts the runtime under
// detach grace, expiry final-saves and releases its lease, and a subsequent
// sessions_create starts a fresh runtime and row.
func TestCreatedSessionGraceClosesAndNewSessionStartsFresh(t *testing.T) {
	server := streamingMockServer(t, "grace rebuild answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	cfg := supervisorConfigFor(server.URL, database, directory)
	cfg.DetachGrace = 150 * time.Millisecond
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	created, err := client.CreateSession(directory)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionID := created.SessionID
	first := h.sup.runtimeFor(sessionID)
	if first == nil {
		t.Fatal("supervisor has no runtime for created session")
	}

	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{Content: "grace prompt", TurnID: "grace-turn"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}
	cancel()
	if state := h.sup.publicState(first); state != wire.SessionStateAttached {
		t.Fatalf("runtime state = %q, want %q", state, wire.SessionStateAttached)
	}

	// The last connection leaving puts the runtime under cooldown; expiry
	// closes it and releases its lease.
	client.Close()
	waitFor(t, "cooldown-expiry close of the created runtime", func() bool {
		return first.isClosed() && h.sup.runtimeCount() == 0
	})
	if _, err := database.LeaseConversationSession(sessionID, "", "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease after grace close: %v", err)
	}
	_ = database.ReleaseConversationSessionLease(sessionID, "outsider")

	// A new connection calling CreateSession gets a fresh runtime and fresh row.
	retry := connectHub(t, h)
	defer retry.Close()
	created2, err := retry.CreateSession(directory)
	if err != nil {
		t.Fatalf("second create session: %v", err)
	}
	rebuilt := h.sup.runtimeFor(created2.SessionID)
	if rebuilt == nil || rebuilt == first {
		t.Fatal("second sessions_create did not build a fresh runtime")
	}
	if created2.SessionID == "" || created2.SessionID == sessionID {
		t.Fatalf("second session id = %q, want a fresh row (old %q)", created2.SessionID, sessionID)
	}
	if rebuilt.Directory != directory {
		t.Fatalf("rebuilt runtime directory = %q, want %q", rebuilt.Directory, directory)
	}
	if state := h.sup.publicState(rebuilt); state != wire.SessionStateAttached {
		t.Fatalf("rebuilt runtime state = %q, want %q", state, wire.SessionStateAttached)
	}
}

// TestRuntimeClosingGuardPreventsReclaim pins R10: once a runtime enters the
// closing phase (before its final save finishes), attachSession, viewSession,
// armGrace, releaseClaim, detachConnection, and connClosed all refuse to
// re-claim or re-arm it.
func TestRuntimeClosingGuardPreventsReclaim(t *testing.T) {
	server := streamingMockServer(t, "closing guard answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()
	created, err := client.CreateSession(directory)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	runtime := h.sup.runtimeFor(created.SessionID)
	if runtime == nil {
		t.Fatal("missing runtime for created session")
	}

	// Simulate the runtime entering final-save closing while still indexed.
	runtime.markClosing()

	if _, _, busy, attachErr := h.sup.attachSession(created.SessionID, wire.AttachParams{}, &conn{}); attachErr != nil || !busy {
		t.Fatalf("attachSession on closing runtime = (busy=%v, err=%v), want busy=true", busy, attachErr)
	}
	if _, ok := h.sup.viewSession(created.SessionID); ok {
		t.Fatal("viewSession succeeded on a closing runtime, want false")
	}
	h.sup.reconcileRuntime(runtime)
	h.sup.mu.Lock()
	armed := runtime.cooldownTimer != nil
	h.sup.mu.Unlock()
	if armed {
		t.Fatal("reconcileRuntime armed cooldown timer on a closing runtime")
	}
	var ctrl *conn
	h.sup.mu.Lock()
	for c := range runtime.controllers {
		ctrl = c
		break
	}
	h.sup.mu.Unlock()
	if h.sup.detachConnection(ctrl, runtime, roleController) {
		t.Fatal("detachConnection succeeded on a closing runtime, want false")
	}
	if h.sup.connClosed(ctrl, runtime, roleController) {
		t.Fatal("connClosed succeeded on a closing runtime, want false")
	}
	if h.sup.releaseClaim(runtime, ctrl) {
		t.Fatal("releaseClaim released claim on a closing runtime, want false")
	}
}

func TestCapacityEvictsOldestIdleCooldownRuntime(t *testing.T) {
	server := streamingMockServer(t, "capacity reply")
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)
	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.MaxLiveRuntimes = 2
	cfg.DetachGrace = time.Minute
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// Create two sessions and detach both so s1 has an earlier idleSince than s2.
	c1 := dialRawHub(t, h)
	s1 := decodeAttachResult(t, mustRPC(t, c1, "c1", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir})).SessionID
	mustRPC(t, c1, "d1", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: s1})

	time.Sleep(15 * time.Millisecond)

	c2 := dialRawHub(t, h)
	s2 := decodeAttachResult(t, mustRPC(t, c2, "c2", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir})).SessionID
	mustRPC(t, c2, "d2", wire.MethodSessionsDetach, wire.SessionsSessionParams{SessionID: s2})

	// Hub is at cap (s1 older cooldown, s2 newer cooldown). Creating s3 must evict s1 (LRU).
	c3 := dialRawHub(t, h)
	s3 := decodeAttachResult(t, mustRPC(t, c3, "c3", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir})).SessionID
	if h.sup.runtimeFor(s1) != nil {
		t.Fatal("expected oldest idle-cooldown runtime s1 to be evicted first (LRU)")
	}
	if h.sup.runtimeFor(s2) == nil || h.sup.runtimeFor(s3) == nil {
		t.Fatal("expected newer cooldown runtime s2 and active runtime s3 to remain registered")
	}

	// Hub is at cap (s2 in cooldown, s3 attached). Creating s4 must evict s2 and succeed.
	c4 := dialRawHub(t, h)
	s4 := decodeAttachResult(t, mustRPC(t, c4, "c4", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir})).SessionID
	if h.sup.runtimeFor(s2) != nil {
		t.Fatal("expected remaining idle-cooldown runtime s2 to be evicted for capacity")
	}
	if h.sup.runtimeFor(s3) == nil || h.sup.runtimeFor(s4) == nil {
		t.Fatal("expected active runtimes s3 and s4 to remain registered")
	}

	// Now both slots are attached (s3, s4); creating s5 must fail with max_sessions_reached.
	c5 := dialRawHub(t, h)
	frame := rpcRoundTrip(t, c5, "c5", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: dir})
	if !strings.Contains(frame.Error, maxSessionsReason) {
		t.Fatalf("create at full active capacity error = %q, want %q", frame.Error, maxSessionsReason)
	}
}

func TestSupervisorRestoresLastSelectedModelOnSessionCreate(t *testing.T) {
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	if err := database.RecordChoice("model", "chosen-model", "alt"); err != nil {
		t.Fatalf("record model choice: %v", err)
	}

	appCfg := &config.Config{
		DefaultProvider: "default",
		Providers: map[string]provider.ProviderConfig{
			"default": {
				Name:   "Default Provider",
				Type:   "openai",
				Model:  "default-model",
				Models: []string{"default-model"},
			},
			"alt": {
				Name:   "Alt Provider",
				Type:   "openai",
				Model:  "chosen-model",
				Models: []string{"chosen-model", "profile-model"},
			},
		},
	}

	h, err := newSupervisedHub(supervisorConfig{
		AppConfig: appCfg,
		DB:        database,
		WorkDir:   directory,
	})
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()

	created, err := client.CreateSession(directory)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	runtime := h.sup.runtimeFor(created.SessionID)
	if runtime == nil {
		t.Fatal("missing runtime for created session")
	}
	gotState := runtime.Agent.ActiveModelState()
	if gotState.ProviderKey != "alt" || gotState.ProviderName != "Alt Provider" || gotState.ModelID != "chosen-model" {
		t.Fatalf("active model state = %+v, want alt/Alt Provider/chosen-model", gotState)
	}

	// Verify the initial ModelState event replayed to the TUI carries the restored model.
	events, cancel := client.Subscribe()
	defer cancel()
	deadline := time.After(2 * time.Second)
	var seenModel *agent.ModelState
	for seenModel == nil {
		select {
		case ev := <-events:
			if ev != nil && ev.Kind == agent.EventKindModelState && ev.ModelState != nil {
				seenModel = ev.ModelState
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial EventKindModelState")
		}
	}
	if seenModel.ProviderName != "Alt Provider" || seenModel.ModelID != "chosen-model" {
		t.Fatalf("initial EventKindModelState = %+v, want Alt Provider/chosen-model", seenModel)
	}

	// Verify an explicit --agent profile model still overrides the restored DB choice.
	agentDir := filepath.Join(directory, ".golemmus", "agents")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("mkdir agent dir: %v", err)
	}
	profileBody := "---\nmodel: alt/profile-model\n---\nYou are a coder.\n"
	if err := os.WriteFile(filepath.Join(agentDir, "coder.md"), []byte(profileBody), 0644); err != nil {
		t.Fatalf("write agent profile: %v", err)
	}
	profileClient := connectHub(t, h)
	defer profileClient.Close()
	profileClient.SetAttachParams(wire.AttachParams{AgentProfile: "coder"})
	profileCreated, err := profileClient.CreateSession(directory)
	if err != nil {
		t.Fatalf("create profile session: %v", err)
	}
	profileRuntime := h.sup.runtimeFor(profileCreated.SessionID)
	if profileRuntime == nil {
		t.Fatal("missing runtime for profile session")
	}
	profileState := profileRuntime.Agent.ActiveModelState()
	if profileState.ProviderKey != "alt" || profileState.ModelID != "profile-model" {
		t.Fatalf("profile active model = %+v, want alt/profile-model", profileState)
	}
}

func TestSupervisorKeepsConfigDefaultWhenNoModelHistoryExists(t *testing.T) {
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	appCfg := &config.Config{
		DefaultProvider: "default",
		Providers: map[string]provider.ProviderConfig{
			"default": {
				Name:   "Default Provider",
				Type:   "openai",
				Model:  "default-model",
				Models: []string{"default-model"},
			},
		},
	}

	h, err := newSupervisedHub(supervisorConfig{
		AppConfig: appCfg,
		DB:        database,
		WorkDir:   directory,
	})
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()
	created, err := client.CreateSession(directory)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	runtime := h.sup.runtimeFor(created.SessionID)
	gotState := runtime.Agent.ActiveModelState()
	if gotState.ProviderKey != "default" || gotState.ModelID != "default-model" {
		t.Fatalf("active model state = %+v, want default/default-model", gotState)
	}
}

func TestSupervisorDiscoverSkillsPrecedence(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)

	writeSkill := func(root, name, desc string) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		body := "---\nname: " + name + "\ndescription: " + desc + "\n---\nBody\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatalf("write skill: %v", err)
		}
	}

	// Legacy <workDir>/skills should NOT be discovered.
	writeSkill(filepath.Join(workDir, "skills"), "legacy-skill", "should be ignored")

	writeSkill(filepath.Join(home, ".agents", "skills"), "s-global-agents", "global agents")
	writeSkill(filepath.Join(home, ".claude", "skills"), "s-global-claude", "global claude")
	writeSkill(filepath.Join(home, ".config", "golemmus", "skills"), "s-global-config", "global config")
	writeSkill(filepath.Join(workDir, ".agents", "skills"), "s-proj-agents", "proj agents")
	writeSkill(filepath.Join(workDir, ".claude", "skills"), "s-proj-claude", "proj claude")
	writeSkill(filepath.Join(workDir, ".golemmus", "skills"), "s-proj-golemmus", "proj golemmus")

	// Override check across global and project-local roots.
	writeSkill(filepath.Join(home, ".config", "golemmus", "skills"), "override-me", "from config")
	writeSkill(filepath.Join(workDir, ".agents", "skills"), "override-me", "from proj agents")
	writeSkill(filepath.Join(workDir, ".claude", "skills"), "override-me", "from proj claude")
	writeSkill(filepath.Join(workDir, ".golemmus", "skills"), "override-me", "from proj golemmus")

	sup := newSupervisor(supervisorConfig{WorkDir: workDir})
	skills, err := sup.discoverSkills(workDir)
	if err != nil {
		t.Fatalf("discoverSkills: %v", err)
	}
	if _, ok := skills["legacy-skill"]; ok {
		t.Fatal("legacy <workDir>/skills was discovered, want it ignored")
	}
	for _, name := range []string{
		"s-global-agents",
		"s-global-claude",
		"s-global-config",
		"s-proj-agents",
		"s-proj-claude",
		"s-proj-golemmus",
	} {
		if _, ok := skills[name]; !ok {
			t.Errorf("expected skill %q to be discovered", name)
		}
	}
	if got := skills["override-me"].Description; got != "from proj golemmus" {
		t.Errorf("override-me description = %q, want %q", got, "from proj golemmus")
	}
}
