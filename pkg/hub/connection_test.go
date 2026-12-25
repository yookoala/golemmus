package hub

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// rawWireClient is a minimal newline-JSON wire client so fan-out behavior can
// be observed independently of the TUI-side RemoteAgentClient.
type rawWireClient struct {
	conn    net.Conn
	writeMu sync.Mutex
	started chan struct{}
	frames  chan rawWireFrame
	once    sync.Once
}

type rawWireFrame struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

func newRawWireClient(conn net.Conn) *rawWireClient {
	return &rawWireClient{
		conn:    conn,
		started: make(chan struct{}),
		frames:  make(chan rawWireFrame, 8192),
	}
}

// startReader begins consuming frames: a client whose reader is never started
// models a stalled connection.
func (c *rawWireClient) startReader() {
	c.once.Do(func() {
		close(c.started)
		go func() {
			reader := bufio.NewReader(c.conn)
			for {
				line, err := reader.ReadBytes('\n')
				if len(line) > 0 {
					var frame rawWireFrame
					if decodeErr := json.Unmarshal(line, &frame); decodeErr != nil {
						continue
					}
					c.frames <- frame
				}
				if err != nil {
					close(c.frames)
					return
				}
			}
		}()
	})
}

func (c *rawWireClient) send(request wire.Request) error {
	encoded, err := json.Marshal(request)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.conn.Write(append(encoded, '\n'))
	return err
}

// drain collects frames until the hub closes the stream, or fails after the
// timeout.
func (c *rawWireClient) drain(timeout time.Duration) (seqs []uint64, gaps []rawWireFrame, closed bool, err error) {
	deadline := time.After(timeout)
	for {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return seqs, gaps, true, nil
			}
			seqs, gaps = appendFrame(seqs, gaps, frame)
		case <-deadline:
			return seqs, gaps, closed, fmt.Errorf("timed out after %v waiting for the stream to close", timeout)
		}
	}
}

// collectQuiet gathers frames until the stream has been quiet for the given
// window; it is used for connections the hub keeps open.
func (c *rawWireClient) collectQuiet(quiet time.Duration) (seqs []uint64, gaps []rawWireFrame) {
	for {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return seqs, gaps
			}
			seqs, gaps = appendFrame(seqs, gaps, frame)
		case <-time.After(quiet):
			return seqs, gaps
		}
	}
}

func appendFrame(seqs []uint64, gaps []rawWireFrame, frame rawWireFrame) ([]uint64, []rawWireFrame) {
	switch frame.Method {
	case wire.NotifyEvent:
		var event wire.EventFrame
		if err := json.Unmarshal(frame.Params, &event); err == nil {
			seqs = append(seqs, event.Seq)
		}
	case wire.NotifyEventGap:
		gaps = append(gaps, frame)
	}
	return seqs, gaps
}

// journalOldest reports the oldest sequence still buffered in the journal ring.
func journalOldest(j *journal) uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.count == 0 {
		return 0
	}
	return j.frames[j.start].Seq
}

// waitForJournalAdvance blocks until the recorder has appended at least one
// new frame, so the send loops stay in step with the agent's turn throughput.
// The per-turn window is generous enough for -race-instrumented turns; a truly
// dropped hub bus subscriber stalls it after a few sends.
func waitForJournalAdvance(t *testing.T, rt *Runtime) {
	t.Helper()
	watched := rt.Journal.lastSeq()
	deadline := time.Now().Add(15 * time.Second)
	for rt.Journal.lastSeq() == watched || rt.hasActiveMainTurn() {
		if time.Now().After(deadline) {
			dump := make([]byte, 8<<20)
			n := runtime.Stack(dump, true)
			t.Logf("goroutine dump at stall:\n%s", dump[:n])
			t.Fatalf("journal stalled at seq %d: the hub bus subscriber was dropped", watched)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestHubSlowConnectionGapAndIsolation pins the slow-consumer contract: a
// stalled connection must never backpressure the hub recorder. The stalled
// connection receives exactly one event_gap and is closed, while a healthy
// connection keeps a contiguous, lossless event stream and the journal keeps
// advancing (the agent bus subscriber is never dropped).
func TestHubSlowConnectionGapAndIsolation(t *testing.T) {
	server := streamingMockServer(t, "Hi there")
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	// A deliberately small journal ring so the fan-out outruns it during the
	// stall and oldest() proves the recorder kept draining the bus.
	rt.Journal = newJournal(64)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	// Shrink the connection queue alongside the 64-frame journal so 1000 frames
	// reliably overflow the stalled client in this test.
	h.setConnectionQueueSize(256)
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	hubHealthy, healthySide := net.Pipe()
	hubStalled, stalledSide := net.Pipe()
	go h.ServeConn(hubHealthy)
	go h.ServeConn(hubStalled)

	healthy := newRawWireClient(healthySide)
	healthy.startReader()
	stalled := newRawWireClient(stalledSide) // reader deliberately never started

	if err := healthy.send(wire.Request{
		ID:     "attach-healthy",
		Method: wire.MethodSessionsAttach,
		Params: mustJSON(wire.SessionsAttachParams{SessionID: rt.SessionID()}),
	}); err != nil {
		t.Fatalf("healthy attach: %v", err)
	}
	for {
		select {
		case frame := <-healthy.frames:
			if frame.Method == wire.NotifySessionState || frame.Method == wire.NotifySessionPresence || frame.Method == wire.NotifyQueueUpdate {
				continue
			}
			if frame.ID != "attach-healthy" || frame.Error != "" {
				t.Fatalf("healthy attach response = %+v", frame)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("healthy client did not receive its attach response")
		}
		break
	}

	subscribe := func(id string) wire.Request {
		return wire.Request{
			ID:     id,
			Method: wire.MethodEventsSubscribe,
			Params: mustJSON(wire.EventsSubscribeParams{FromSeq: 0, SessionID: rt.SessionID()}),
		}
	}
	if err := healthy.send(subscribe("sub-healthy")); err != nil {
		t.Fatalf("healthy subscribe: %v", err)
	}
	if err := stalled.send(subscribe("sub-stalled")); err != nil {
		t.Fatalf("stalled subscribe: %v", err)
	}
	// The healthy client reads its subscribe response first.
	for {
		select {
		case frame := <-healthy.frames:
			if frame.Method == wire.NotifySessionState || frame.Method == wire.NotifyQueueUpdate || frame.Method == wire.NotifySessionPresence {
				continue
			}
			if frame.ID != "sub-healthy" || frame.Method != "" {
				t.Fatalf("first healthy frame = %+v, want the subscribe response", frame)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("healthy client did not receive its subscribe response")
		}
		break
	}

	// Stream at least 1000 events through the hub while the stalled client
	// never reads anything. Each turn is paced on its events reaching the
	// journal: blasting unbounded sends would only stress the agent request
	// gate, and the point here is fan-out behavior, not queueing.
	const targetFrames = 1000
	for sent := 0; rt.Journal.lastSeq() < targetFrames; sent++ {
		params := mustJSON(wire.SendParams{Request: agent.Request{
			Kind:    agent.RequestKindUser,
			Content: fmt.Sprintf("stall prompt %d", sent),
			TurnID:  fmt.Sprintf("stall-turn-%d", sent),
		}})
		if err := healthy.send(wire.Request{ID: fmt.Sprintf("send-%d", sent), Method: wire.MethodSend, Params: params}); err != nil {
			t.Fatalf("send %d: %v", sent, err)
		}
		waitForJournalAdvance(t, rt)
	}

	stalledSeq := rt.Journal.lastSeq()
	stalledOldest := journalOldest(rt.Journal)
	if stalledOldest <= 1 {
		t.Fatalf("journal oldest seq = %d during the stall, want the ring to have advanced past seq 1", stalledOldest)
	}

	// Keep recording after the stall: the hub subscriber must still be alive.
	for sent := 0; rt.Journal.lastSeq() < stalledSeq+200; sent++ {
		params := mustJSON(wire.SendParams{Request: agent.Request{
			Kind:    agent.RequestKindUser,
			Content: fmt.Sprintf("post stall prompt %d", sent),
			TurnID:  fmt.Sprintf("post-stall-turn-%d", sent),
		}})
		if err := healthy.send(wire.Request{ID: fmt.Sprintf("post-send-%d", sent), Method: wire.MethodSend, Params: params}); err != nil {
			t.Fatalf("post-stall send %d: %v", sent, err)
		}
		waitForJournalAdvance(t, rt)
	}
	finalSeq := rt.Journal.lastSeq()

	// The stalled connection now drains: it receives the frames it queued,
	// exactly one event_gap, and then the hub closes the stream.
	stalled.startReader()
	stalledSeqs, gaps, closed, err := stalled.drain(10 * time.Second)
	if err != nil {
		t.Fatalf("stalled client drain: %v (received %d frames, %d gaps)", err, len(stalledSeqs), len(gaps))
	}
	if len(gaps) != 1 {
		t.Fatalf("stalled client received %d event_gap notifications, want exactly one (after %d frames)", len(gaps), len(stalledSeqs))
	}
	if len(stalledSeqs) == 0 {
		t.Fatal("stalled client received no event frames before the gap")
	}
	var gap struct {
		FromSeq   uint64 `json:"from_seq"`
		OldestSeq uint64 `json:"oldest_seq"`
	}
	if err := json.Unmarshal(gaps[0].Params, &gap); err != nil {
		t.Fatalf("decode event_gap params %s: %v", gaps[0].Params, err)
	}
	if gap.FromSeq == 0 || gap.OldestSeq == 0 {
		t.Fatalf("event_gap params = %+v, want non-zero from_seq and oldest_seq", gap)
	}
	if gap.FromSeq <= stalledSeqs[len(stalledSeqs)-1] {
		t.Fatalf("event_gap from_seq = %d, want it ahead of the last delivered seq %d", gap.FromSeq, stalledSeqs[len(stalledSeqs)-1])
	}
	if gap.OldestSeq > gap.FromSeq {
		t.Fatalf("event_gap oldest_seq = %d, want it not newer than from_seq %d", gap.OldestSeq, gap.FromSeq)
	}
	if !closed {
		t.Fatal("stalled connection was not closed after the event_gap")
	}

	// The healthy client lost nothing: every frame is contiguous and the run
	// reaches the final journal sequence.
	healthySeqs, healthyGaps := healthy.collectQuiet(2 * time.Second)
	if len(healthyGaps) != 0 {
		t.Fatalf("healthy client received %d event_gap notifications, want none", len(healthyGaps))
	}
	if len(healthySeqs) == 0 {
		t.Fatal("healthy client received no event frames")
	}
	for index := 1; index < len(healthySeqs); index++ {
		if healthySeqs[index] != healthySeqs[index-1]+1 {
			t.Fatalf("healthy client seq jump: %d after %d, want a contiguous stream", healthySeqs[index], healthySeqs[index-1])
		}
	}
	if last := healthySeqs[len(healthySeqs)-1]; last < finalSeq {
		t.Fatalf("healthy client last seq = %d, want at least the final journal seq %d", last, finalSeq)
	}
	if last := healthySeqs[len(healthySeqs)-1]; last < gap.FromSeq {
		t.Fatalf("healthy client last seq = %d, want it past the stalled client's gap seq %d", last, gap.FromSeq)
	}
}

func TestHubConnRespondPrioritizedWhenEventQueueFull(t *testing.T) {
	hubSide, peerSide := net.Pipe()
	defer peerSide.Close()

	h := &Hub{writeTimeout: 5 * time.Second}
	h.setConnectionQueueSize(4)
	c := newConn(h, hubSide)
	defer c.beginClose()

	// Fill the event queue completely while peerSide is not reading yet.
	// One frame is picked up by serveWriter (blocked in net.Pipe Write), and
	// the remaining 4 fill c.queue.
	for seq := uint64(1); seq <= 5; seq++ {
		notif := wire.Notification{Method: wire.NotifyEvent, Params: mustJSON(wire.EventFrame{Seq: seq})}
		c.enqueue(outboundFrame{notification: &notif, seq: seq})
	}
	// Queue an RPC response while c.queue is full; respond() must NOT drop it.
	c.respond(wire.Response{ID: "term-1", Result: mustJSON(map[string]bool{"ok": true})})

	reader := bufio.NewReader(peerSide)
	sawResponse := false
	// First frame may be the one serveWriter was already writing; the very next
	// frame must be our prioritized RPC response ahead of the remaining events!
	for i := 0; i < 6; i++ {
		_ = peerSide.SetReadDeadline(time.Now().Add(2 * time.Second))
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		var frame rawWireFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatalf("unmarshal frame %d: %v", i, err)
		}
		if frame.ID == "term-1" {
			sawResponse = true
			if i > 1 {
				t.Fatalf("expected prioritized RPC response within first 2 frames, got at index %d", i)
			}
			break
		}
	}
	if !sawResponse {
		t.Fatal("RPC response was dropped when event queue was full")
	}
}
