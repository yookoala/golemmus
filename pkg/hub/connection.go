package hub

import (
	"encoding/json"
	"io"
	"net"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultConnectionWriteTimeout bounds how long one connection write may block
// before the hub treats the client as stalled (master §5.3). It applies to the
// whole hub; tests that need a stalled client fast inject a shorter one through
// Hub.SetWriteTimeout.
const DefaultConnectionWriteTimeout = 10 * time.Second

// MaxConnectionQueue is how many outbound frames one connection may fall
// behind before the hub stops buffering for it. Journal fan-out runs on the
// single recorder goroutine: buffering is bounded so a stalled client can never
// backpressure the recorder into the agent bus's silent subscriber drop.
const MaxConnectionQueue = 256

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
	queue      chan outboundFrame
	flush      chan struct{}
	writerDone chan struct{}

	// runtime is the session runtime this connection is attached to: its
	// journal is the event stream, its agent the target of send/terminate. A
	// connection that never attached a session follows the hub's default
	// runtime, which is the Phase 3 single-session behavior. claim is the
	// runtime this connection holds an explicit controller claim on through
	// sessions_attach, and role is its role on the attached runtime: an
	// attached connection with no explicit claim is the implicit controller
	// (the Phase 3 behavior), sessions_view makes it a viewer, and a detached
	// connection holds roleNone.
	runtimeMu sync.Mutex
	runtime   *Runtime
	claim     *Runtime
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
	cancels          []func()
	subscribeCancels []func()
}

// newConn starts the connection's writer goroutine. The writer owns all
// stream writes; everything else hands it frames through the queue. The
// connection starts unattached: following the hub's default runtime is
// resolved dynamically, so connecting never constructs the default runtime.
func newConn(h *Hub, rw io.ReadWriteCloser) *conn {
	c := &conn{
		hub:        h,
		rw:         rw,
		queue:      make(chan outboundFrame, MaxConnectionQueue),
		flush:      make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	go c.serveWriter()
	return c
}

// attachedRuntime reports the runtime this connection drives and streams from.
func (c *conn) attachedRuntime() *Runtime {
	c.runtimeMu.Lock()
	defer c.runtimeMu.Unlock()
	if c.runtime != nil {
		return c.runtime
	}
	return c.hub.defaultRuntime()
}

// ownedRuntime reports the runtime this connection attached explicitly —
// without the default-runtime fallback, so it never triggers a lazy build.
func (c *conn) ownedRuntime() *Runtime {
	c.runtimeMu.Lock()
	defer c.runtimeMu.Unlock()
	return c.runtime
}

// attachesTo reports whether the connection follows the given runtime, either
// by explicit attachment or as an unattached connection following the hub's
// default runtime. Unlike attachedRuntime it never constructs the default
// runtime: counting, notification, and connection-release paths must not build
// one just to observe it.
func (c *conn) attachesTo(runtime *Runtime) bool {
	attached := c.ownedRuntime()
	if attached == nil {
		attached = c.hub.sup.peekDefaultRuntime()
	}
	return attached != nil && attached == runtime
}

// currentRole reports this connection's role on its attached runtime: unset is
// the implicit controller (Phase 3 parity), sessions_attach records the
// explicit controller claim, sessions_view the read-only viewer, and a detach
// leaves the connection with no role on that runtime.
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

// serveWriter writes queued frames in order, then flushes and closes the
// stream once the connection requests its close.
func (c *conn) serveWriter() {
	defer c.rw.Close()
	defer close(c.writerDone)
	for {
		select {
		case frame := <-c.queue:
			if !c.writeFrame(frame) {
				return
			}
		case <-c.flush:
			for {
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

// write encodes and writes one frame, setting the peer's write deadline when
// the stream supports one. The returned false is the caller's signal that the
// stream is no longer usable.
func (c *conn) write(frame outboundFrame, timeout time.Duration) bool {
	encoded, err := frame.encode()
	if err != nil {
		return true
	}
	if timeout > 0 {
		if peer, ok := c.rw.(net.Conn); ok {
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
	c.enqueue(outboundFrame{response: &response})
}

func (c *conn) notify(method string, params any) {
	notification := wire.Notification{Method: method, Params: mustJSON(params)}
	c.enqueue(outboundFrame{notification: &notification})
}

func (c *conn) addCancel(cancel func()) {
	c.cancelMu.Lock()
	c.cancels = append(c.cancels, cancel)
	c.cancelMu.Unlock()
}

// replaceSubscribeCancel detaches the connection's previous journal
// subscription (a re-subscribe must not leave two live emit closures behind)
// without tearing down the connection's other cancellers.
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
		cancels := append(c.cancels, c.subscribeCancels...)
		c.cancels = nil
		c.subscribeCancels = nil
		c.cancelMu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
	})
}
