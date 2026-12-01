package hub

import (
	"encoding/json"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// supervisorConfigFor builds the supervisor configuration the daemon hands
// its supervisor: application config, database, and the default work dir.
func supervisorConfigFor(serverURL string, database *db.DB, directory string) supervisorConfig {
	return supervisorConfig{
		AppConfig: mockAgentConfig(serverURL),
		DB:        database,
		WorkDir:   directory,
	}
}

// TestSupervisorDefaultRuntimeParity drives the full Phase 3 hub scenario —
// send, stream, journal subscribe, persistence, and the restore handoff —
// through a hub whose state lives in a supervisor-owned runtime. Every
// observable wire behavior must match the pre-supervisor hub: same client
// calls, same events, same persisted row, same restore semantics.
func TestSupervisorDefaultRuntimeParity(t *testing.T) {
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

	// The supervisor owns exactly one runtime at startup: the default one, and
	// the hub-level Phase 3 surface is that same runtime.
	if count := h.sup.runtimeCount(); count != 1 {
		t.Fatalf("supervisor runtime count = %d, want the single default runtime", count)
	}
	defaultRuntime := h.sup.defaultRuntime()
	if defaultRuntime == nil {
		t.Fatal("supervisor has no default runtime")
	}
	if defaultRuntime != h.rt {
		t.Fatal("the hub's runtime is not the supervisor's default runtime")
	}
	if defaultRuntime.Agent == nil || defaultRuntime.Projector == nil || defaultRuntime.Journal == nil {
		t.Fatalf("default runtime is not fully built: %#v", defaultRuntime)
	}
	if defaultRuntime.Directory != directory {
		t.Fatalf("default runtime directory = %q, want %q", defaultRuntime.Directory, directory)
	}

	client := connectHub(t, h)
	defer client.Close()
	events, cancel := client.Subscribe()
	defer cancel()

	// Send/stream: identical RPC sequence and event stream as Phase 3.
	if err := client.Send(&agent.Request{Content: "hello supervisor", TurnID: "turn-abc"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := waitForTurnEnd(t, events); err != nil {
		t.Fatalf("turn: %v", err)
	}

	// The canonical transcript is the default runtime's projector.
	snapshot := h.rt.Projector.Snapshot()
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
		t.Fatalf("default runtime projector = %#v, want the turn's user and assistant items", snapshot.Items)
	}

	// Persistence: the first send created the coordinator row, and the hub
	// wrote the same transcript the projector holds.
	sessionID := h.SessionID()
	if sessionID == "" {
		t.Fatal("supervised hub did not create a conversation session")
	}
	runtime := h.sup.runtimeFor(sessionID)
	if runtime == nil || runtime != defaultRuntime {
		t.Fatal("the default runtime is not registered under its conversation session id")
	}
	row, err := database.GetConversationSession(sessionID, "")
	if err != nil {
		t.Fatalf("read hub row: %v", err)
	}
	var rowSnapshot transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &rowSnapshot); err != nil {
		t.Fatalf("decode hub row transcript: %v", err)
	}
	if !jsonEqual(rowSnapshot, snapshot) {
		t.Fatalf("hub row transcript does not match the projector snapshot:\nrow:  %#v\nproj: %#v", rowSnapshot.Items, snapshot.Items)
	}
	if _, err := database.LeaseConversationSession(sessionID, "", "outsider", 30*time.Second); err == nil {
		if releaseErr := database.ReleaseConversationSessionLease(sessionID, "outsider"); releaseErr != nil {
			t.Errorf("release outsider lease: %v", releaseErr)
		}
		t.Fatal("outsider leased the row the hub coordinator holds")
	}

	// A second connection on the same hub joins the same runtime's stream.
	second := connectHub(t, h)
	defer second.Close()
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

	// Restore handoff: the supervisor resolves prepare_restore/restore_commit
	// through the default runtime, which adopts the restored row exactly as the
	// Phase 3 hub did.
	prepared, err := client.PrepareRestore(seeded.ID)
	if err != nil {
		t.Fatalf("prepare_restore: %v", err)
	}
	if prepared.AttachID == "" || prepared.Session.ID != seeded.ID {
		t.Fatalf("prepare result = %+v, want attach id and session %s", prepared, seeded.ID)
	}
	committed, err := client.RestoreCommit(prepared.AttachID)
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
	defaultRuntime.coordinatorMu.Lock()
	adoptedID := defaultRuntime.coordinator.ID()
	defaultRuntime.coordinatorMu.Unlock()
	if adoptedID != seeded.ID {
		t.Fatalf("default runtime coordinator = %s, want the restored %s", adoptedID, seeded.ID)
	}
	if h.SessionID() != seeded.ID {
		t.Fatalf("hub session id after restore = %s, want %s", h.SessionID(), seeded.ID)
	}
	if count := h.sup.runtimeCount(); count != 1 {
		t.Fatalf("supervisor runtime count after restore = %d, want the single default runtime", count)
	}

	// Close saves every runtime and releases its lease.
	h.Close()
	if persistenceErr := h.PersistenceError(); persistenceErr != nil {
		t.Fatalf("hub persistence error: %v", persistenceErr)
	}
	if err := h.sup.exitRuntimes(); err != nil {
		t.Fatalf("exit runtimes: %v", err)
	}
	if _, err := database.LeaseConversationSession(seeded.ID, "", "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease after hub close: %v", err)
	}
	_ = database.ReleaseConversationSessionLease(seeded.ID, "outsider")
	if _, err := database.LeaseConversationSession(sessionID, "", "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease on the replaced row after hub close: %v", err)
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
	if err := healthy.send(hubRequest("sub-healthy", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})); err != nil {
		t.Fatalf("healthy subscribe: %v", err)
	}
	if frame := nextFrame(t, healthy, 5*time.Second); frame.ID != "sub-healthy" {
		t.Fatalf("first healthy frame = %+v, want the attach response", frame)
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
	stalled := newStalledPeerConn(hubRequest("sub-stalled", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0}))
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
		if frame.ID != "" {
			// The subscribe response itself, which is not an event frame.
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
