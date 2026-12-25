package hub

import (
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultConnectionWriteTimeout bounds how long one connection write may block
// before the hub treats the client as stalled (master §5.3). It applies to the
// whole hub; tests that need a stalled client fast inject a shorter one through
// Hub.SetWriteTimeout.
const DefaultConnectionWriteTimeout = 10 * time.Second

// MaxConnectionQueue is how many outbound event/notification frames one
// connection may fall behind before the hub stops buffering for it.
const MaxConnectionQueue = 4096

// MaxConnectionResponseQueue is the dedicated prioritized buffer for RPC
// response frames so control responses (terminate, shutdown, ping) are never
// dropped or starved by fast token bursts.
const MaxConnectionResponseQueue = 256

// MaxConnectionGapReports is how many event_gap notifications one connection
// gets before the hub closes it. Each report is one chance for the client to
// re-subscribe from its own last delivered sequence.
const MaxConnectionGapReports = 2

// eventGapCloseGrace is how long a connection that reported an event_gap stays
// open for the client to re-subscribe on it. A client that is merely slow
// re-attaches; a client that is stalled gets its stream closed.
const eventGapCloseGrace = 2 * time.Second

// conn is one client connection: a read loop dispatching requests to
// per-request goroutines, plus a writer goroutine fed by a bounded outbound
// queue so journal fan-out never blocks on a client.
//
// Slow-consumer contract: when the queue is full the hub drops the frame,
// reports exactly one event_gap {from_seq, oldest_seq} per overflow cycle, and
// stops queueing events until the connection re-subscribes (events_subscribe
// on the same connection clears the drop state and stops the pending close).
// A connection that gaps MaxConnectionGapReports times is closed.
type conn struct {
	hub        *Hub
	rw         io.ReadWriteCloser
	user       wire.Principal
	queue      chan outboundFrame
	respQueue  chan outboundFrame
	flush      chan struct{}
	writerDone chan struct{}

	// runtime is the session runtime this connection is attached to: its
	// journal is the event stream, its agent the target of send/terminate.
	// New connections start unattached with roleNone until they call
	// sessions_create, sessions_attach, or sessions_view.
	runtimeMu sync.Mutex
	runtime   *Runtime
	role      sessionRole

	// attachMu serializes an attach replay against live fan-out: handleSubscribe
	// holds it while it queues the replay, so live frames cannot land ahead of
	// the frames the client asked to replay.
	attachMu sync.Mutex

	mu       sync.Mutex
	closing  bool
	dropping bool
	gaps     int
	timer    *time.Timer
	// deliveredSeq is the newest event frame the writer got onto the stream; a
	// write failure that carries no journal sequence reports the range after it.
	deliveredSeq uint64

	closedOnce       sync.Once
	flushOnce        sync.Once
	cancelMu         sync.Mutex
	subscribeCancels []func()
}

func defaultLocalPrincipal() wire.Principal {
	return wire.Principal{
		UserID:      "local",
		DisplayName: "local",
		Role:        "member",
		ClientID:    uuid.NewString(),
	}
}

// newConn starts the connection's writer goroutine with the default "local"
// principal (used by in-process unit tests that bypass Daemon.authenticate).
func newConn(h *Hub, rw io.ReadWriteCloser) *conn {
	return newConnWithPrincipal(h, rw, defaultLocalPrincipal())
}

// newConnWithPrincipal starts the connection's writer goroutine with an
// immutable authenticated Principal.
func newConnWithPrincipal(h *Hub, rw io.ReadWriteCloser, principal wire.Principal) *conn {
	if principal.UserID == "" {
		principal.UserID = "local"
	}
	if principal.DisplayName == "" {
		principal.DisplayName = principal.UserID
	}
	if principal.Role == "" {
		principal.Role = "member"
	}
	if principal.ClientID == "" {
		principal.ClientID = uuid.NewString()
	}
	qSize := MaxConnectionQueue
	if h != nil {
		qSize = h.currentConnectionQueueSize()
	}
	c := &conn{
		hub:        h,
		rw:         rw,
		user:       principal,
		queue:      make(chan outboundFrame, qSize),
		respQueue:  make(chan outboundFrame, MaxConnectionResponseQueue),
		flush:      make(chan struct{}),
		writerDone: make(chan struct{}),
		role:       roleNone,
	}
	go c.serveWriter()
	return c
}

// principal returns the immutable Principal authenticated for this connection.
func (c *conn) principal() wire.Principal {
	if c == nil {
		return wire.Principal{}
	}
	return c.user
}

// attachedRuntime reports the runtime this connection is attached to, or nil
// when unattached.
func (c *conn) attachedRuntime() *Runtime {
	c.runtimeMu.Lock()
	defer c.runtimeMu.Unlock()
	return c.runtime
}

// attachesTo reports whether the connection is attached to the given runtime.
func (c *conn) attachesTo(runtime *Runtime) bool {
	attached := c.attachedRuntime()
	return attached != nil && attached == runtime
}

// currentRole reports this connection's role on its attached runtime:
// roleNone before attach or after detach, roleController after
// sessions_create or sessions_attach, and roleViewer after sessions_view.
func (c *conn) currentRole() sessionRole {
	c.runtimeMu.Lock()
	defer c.runtimeMu.Unlock()
	return c.role
}

// outboundFrame is one line the writer sends: a notification or a response.
// Responses share the queue with event frames so a stalled client delays them
// the same way (and never the other way round), keeping the stream ordered.
// seq carries the journal sequence of an event frame, so a dropped or
// unwritable frame can be reported as a gap range.
type outboundFrame struct {
	notification *wire.Notification
	response     *wire.Response
	seq          uint64
}

func (f outboundFrame) encode() ([]byte, error) {
	if f.response != nil {
		return json.Marshal(f.response)
	}
	return json.Marshal(f.notification)
}

// serveWriter writes queued frames in order, prioritizing RPC responses over
// event/notification frames, then flushes and closes the stream once the
// connection requests its close.
func (c *conn) serveWriter() {
	defer c.rw.Close()
	defer close(c.writerDone)
	for {
		// Prioritize pending RPC responses ahead of buffered event frames.
		select {
		case frame := <-c.respQueue:
			if !c.writeFrame(frame) {
				return
			}
			continue
		default:
		}
		select {
		case frame := <-c.respQueue:
			if !c.writeFrame(frame) {
				return
			}
		case frame := <-c.queue:
			if !c.writeFrame(frame) {
				return
			}
		case <-c.flush:
			for {
				select {
				case frame := <-c.respQueue:
					if !c.writeFrame(frame) {
						return
					}
				default:
					select {
					case frame := <-c.queue:
						if !c.writeFrame(frame) {
							return
						}
					default:
						return
					}
				}
			}
		}
	}
}

// writeFrame writes one line under the hub's connection write deadline. A
// client that cannot drain its socket within it is a stalled client: the write
// fails, closeWriteFailure reports the gap it caused, and the stream is closed
// so the recorder is never held up by it.
func (c *conn) writeFrame(frame outboundFrame) bool {
	if !c.write(frame, c.hub.currentWriteTimeout()) {
		c.closeWriteFailure(frame)
		return false
	}
	if frame.seq > 0 {
		c.mu.Lock()
		if frame.seq > c.deliveredSeq {
			c.deliveredSeq = frame.seq
		}
		c.mu.Unlock()
	}
	return true
}

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

// write encodes and writes one frame, setting the peer's write deadline when
// the stream supports one. The returned false is the caller's signal that the
// stream is no longer usable.
func (c *conn) write(frame outboundFrame, timeout time.Duration) bool {
	encoded, err := frame.encode()
	if err != nil {
		return true
	}
	if timeout > 0 {
		if peer, ok := c.rw.(writeDeadliner); ok {
			_ = peer.SetWriteDeadline(time.Now().Add(timeout))
		}
	}
	if _, err := c.rw.Write(append(encoded, '\n')); err != nil {
		return false
	}
	return true
}

// closeWriteFailure tears a stalled connection down (master §5.3): the queued
// backlog is abandoned — a client that missed its write deadline is not going
// to drain it — and exactly one final event_gap is forced out for the frames it
// did not receive, under the same close grace a reported gap gets. Then the
// stream closes.
func (c *conn) closeWriteFailure(frame outboundFrame) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		// The hub is shutting down: no journal remains to gap-report against.
		return
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return
	}
	c.closing = true
	c.dropping = true
	c.gaps++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	from := frame.seq
	if from == 0 {
		from = c.deliveredSeq + 1
	}
	oldest := runtime.Journal.oldest()
	if oldest == 0 || oldest > from {
		oldest = from
	}
	c.mu.Unlock()

	// Abandon the queued backlog: it is bounded by MaxConnectionQueue frames and
	// a client that already missed its write deadline will not drain it.
drain:
	for {
		select {
		case <-c.queue:
		case <-c.respQueue:
		default:
			break drain
		}
	}

	notification := wire.Notification{
		Method: wire.NotifyEventGap,
		Params: mustJSON(wire.EventGapParams{FromSeq: from, OldestSeq: oldest}),
	}
	c.write(outboundFrame{notification: &notification}, eventGapCloseGrace)
	c.flushOnce.Do(func() { close(c.flush) })
	c.closeSubscriptions()
}

// enqueue hands one frame to the writer without ever blocking the caller: a
// connection that cannot take the frame is already on its way out.
func (c *conn) enqueue(frame outboundFrame) bool {
	c.mu.Lock()
	closing := c.closing
	c.mu.Unlock()
	if closing {
		return false
	}
	select {
	case c.queue <- frame:
		return true
	case <-c.writerDone:
		c.beginClose()
		return false
	default:
		return false
	}
}

// deliverEvent is the journal fan-out target for this connection. It runs on
// the recorder goroutine and never blocks on the client.
func (c *conn) deliverEvent(frame wire.EventFrame) {
	c.attachMu.Lock()
	defer c.attachMu.Unlock()
	c.queueEvent(frame)
}

// queueEvent buffers one event frame, applying the gap policy when the
// connection cannot hold it. Callers that must keep an attach replay ordered
// ahead of live frames hold attachMu around it.
func (c *conn) queueEvent(frame wire.EventFrame) bool {
	c.mu.Lock()
	if c.closing || c.dropping {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()
	notification := wire.Notification{Method: wire.NotifyEvent, Params: mustJSON(frame)}
	select {
	case c.queue <- outboundFrame{notification: &notification, seq: frame.Seq}:
		return true
	case <-c.writerDone:
		c.beginClose()
		return false
	default:
		c.reportGap(frame.Seq)
		return false
	}
}

// reportGap tells the client that frames from missingSeq onward were dropped,
// with oldestSeq the oldest frame the journal can still replay (the durable
// transcript baseline covers anything older, per the master plan). The
// notification is queued, not written inline, so it arrives after the frames
// the connection did hold; queueing it must not block the recorder, so it
// happens off the fan-out goroutine.
func (c *conn) reportGap(missingSeq uint64) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		c.beginClose()
		return
	}
	oldest := runtime.Journal.oldest()
	if oldest == 0 || oldest > missingSeq {
		oldest = missingSeq
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return
	}
	c.dropping = true
	c.gaps++
	final := c.gaps >= MaxConnectionGapReports
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()

	notification := wire.Notification{Method: wire.NotifyEventGap, Params: mustJSON(wire.EventGapParams{FromSeq: missingSeq, OldestSeq: oldest})}
	go func() {
		select {
		case c.queue <- outboundFrame{notification: &notification}:
		case <-c.writerDone:
			c.beginClose()
			return
		}
		if final {
			c.beginClose()
			return
		}
		c.mu.Lock()
		if !c.closing && c.timer == nil {
			c.timer = time.AfterFunc(eventGapCloseGrace, c.closeAfterGrace)
		}
		c.mu.Unlock()
	}()
}

// closeAfterGrace closes a connection that reported a gap and was not
// re-subscribed within the grace window.
func (c *conn) closeAfterGrace() {
	c.mu.Lock()
	c.timer = nil
	c.mu.Unlock()
	c.beginClose()
}

// resumeAfterGap reopens a connection's event delivery for a re-subscribe: the
// pending gap close is cancelled and the journal fan-out starts queueing again.
func (c *conn) resumeAfterGap() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return false
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.dropping = false
	return true
}

// beginClose stops queueing and asks the writer to flush what is already
// queued and close the stream.
func (c *conn) beginClose() {
	c.mu.Lock()
	c.closing = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	c.flushOnce.Do(func() { close(c.flush) })
	c.closeSubscriptions()
}

func (c *conn) respond(response wire.Response) {
	c.mu.Lock()
	closing := c.closing
	c.mu.Unlock()
	if closing {
		return
	}
	frame := outboundFrame{response: &response}
	select {
	case c.respQueue <- frame:
	case <-c.writerDone:
		c.beginClose()
	case <-c.flush:
	}
}

func (c *conn) notify(method string, params any) {
	notification := wire.Notification{Method: method, Params: mustJSON(params)}
	c.enqueue(outboundFrame{notification: &notification})
}

// replaceSubscribeCancel detaches the connection's previous journal
// subscription (a re-subscribe must not leave two live emit closures behind).
func (c *conn) replaceSubscribeCancel(cancel func()) {
	c.cancelMu.Lock()
	previous := c.subscribeCancels
	c.subscribeCancels = []func(){cancel}
	c.cancelMu.Unlock()
	for _, cancelPrevious := range previous {
		cancelPrevious()
	}
}

func (c *conn) closeSubscriptions() {
	c.closedOnce.Do(func() {
		c.cancelMu.Lock()
		cancels := c.subscribeCancels
		c.subscribeCancels = nil
		c.cancelMu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
	})
}
