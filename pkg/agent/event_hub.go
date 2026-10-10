package agent

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// eventQueueCapacity is the bounded per-subscriber and legacy queue depth.
// Overflow disconnects that consumer instead of blocking the producer or
// other consumers.
const eventQueueCapacity = 128

// eventSubscriber is one hub subscription: a bounded delivery queue plus the
// stop protocol that closes it exactly once.
type eventSubscriber struct {
	events   chan *Event
	done     chan struct{}
	sendMu   sync.RWMutex
	stopOnce sync.Once
}

// publish delivers one event copy without blocking. It reports false when the
// subscriber's queue overflowed and the subscriber must be disconnected.
func (s *eventSubscriber) publish(event *Event) bool {
	s.sendMu.RLock()
	defer s.sendMu.RUnlock()
	select {
	case <-s.done:
		return true
	default:
	}
	select {
	case s.events <- event:
		return true
	default:
		return false
	}
}

func (s *eventSubscriber) stop() {
	s.stopOnce.Do(func() {
		s.sendMu.Lock()
		close(s.done)
		close(s.events)
		s.sendMu.Unlock()
	})
}

// EventHub owns subscriber registration, per-subscriber queues, the legacy
// Receive compatibility queue, ordered dispatch, and closure. It is the single
// ordering authority: it assigns each event's Sequence and enqueues it under
// the same hub lock, so one subscriber never sees a larger sequence before a
// smaller one from the same hub.
//
// Every delivery is a per-consumer copy (Event.Clone): one subscriber editing
// its event cannot change another subscriber's event or the producer's
// original. The opaque SessionHandoff capability pointer is shared across the
// copies because local consumers rely on its identity; it is a credential,
// not payload data.
//
// The hub is not durable. It promises no replay, no lossless recording, and
// no terminal delivery after a subscriber is disconnected or the hub is
// closed; consumers observe closure through the closed channel or a Receive
// error rather than a silently implied completion. Execution results remain a
// separate contract.
type EventHub struct {
	mu               sync.Mutex
	subscribers      map[uint64]*eventSubscriber
	nextSubscriberID uint64
	sequence         uint64
	closed           bool

	legacy     chan *Event
	legacyUsed atomic.Bool
	// legacyDisconnected reports that the bounded legacy queue overflowed
	// while its consumer was not keeping up; the consumer is disconnected
	// rather than delaying producers or subscribers.
	legacyDisconnected atomic.Bool

	// done is the owning agent's shutdown signal; delivery observes it.
	done <-chan int
}

func newEventHub(done <-chan int) *EventHub {
	return &EventHub{
		subscribers: make(map[uint64]*eventSubscriber),
		legacy:      make(chan *Event, eventQueueCapacity),
		done:        done,
	}
}

// publish stamps the next sequence and enqueues a copy to every consumer
// under the same hub lock, so one consumer never sees a larger sequence
// before a smaller one from the same hub. All enqueues are non-blocking: an
// overflowing subscriber or a full legacy queue disconnects that consumer
// without delaying the producer, the shutdown path, or the other consumers.
// Publishing after close delivers to nobody.
//
// Delivery policy (labeled change): the legacy Receive queue used to block
// the producer when its consumer fell behind, which could indefinitely stall
// inference and unrelated subscribers. Overflow now disconnects only the
// legacy consumer; Receive then reports the disconnection instead of
// silently implying completion.
func (h *EventHub) publish(event *Event) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.sequence++
	event.Sequence = h.sequence
	if h.legacyUsed.Load() && !h.legacyDisconnected.Load() {
		select {
		case h.legacy <- event.Clone():
		default:
			h.legacyDisconnected.Store(true)
		}
	}
	var overflowed []*eventSubscriber
	for id, subscriber := range h.subscribers {
		if !subscriber.publish(event.Clone()) {
			overflowed = append(overflowed, subscriber)
			delete(h.subscribers, id)
		}
	}
	h.mu.Unlock()
	for _, subscriber := range overflowed {
		subscriber.stop()
	}
}

// subscribe registers a new consumer and returns its delivery channel plus an
// idempotent unsubscribe. Subscribing after the hub or its agent is closed
// returns a closed channel and a no-op unsubscribe. The initial hook may
// return one event (the active model state) delivered only to this new
// subscriber; a nil hook, or a hook returning nil, publishes nothing.
func (h *EventHub) subscribe(initial func() *Event) (<-chan *Event, func()) {
	subscriber := &eventSubscriber{events: make(chan *Event, eventQueueCapacity), done: make(chan struct{})}
	h.mu.Lock()
	if h.closed || hubDoneClosed(h.done) {
		h.mu.Unlock()
		subscriber.stop()
		return subscriber.events, func() {}
	}
	h.nextSubscriberID++
	id := h.nextSubscriberID
	h.subscribers[id] = subscriber
	h.mu.Unlock()

	if initial != nil {
		if event := initial(); event != nil {
			h.mu.Lock()
			if _, active := h.subscribers[id]; active {
				h.sequence++
				event.Sequence = h.sequence
				subscriber.publish(event)
			}
			h.mu.Unlock()
		}
	}

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subscribers, id)
			h.mu.Unlock()
			subscriber.stop()
		})
	}
	return subscriber.events, unsubscribe
}

// receive delivers from the legacy compatibility queue. The first call marks
// the hub as having a legacy consumer. When the legacy queue overflowed and
// the consumer was disconnected, receive drains what is still queued and
// then reports the disconnection as an error; it never blocks forever on an
// abandoned queue, and it never silently implies completion. After the agent
// is done, receive reports closure.
func (h *EventHub) receive() (*Event, error) {
	h.legacyUsed.Store(true)
	if h.legacyDisconnected.Load() {
		select {
		case event := <-h.legacy:
			return event, nil
		default:
			return nil, fmt.Errorf("legacy event receiver disconnected after queue overflow")
		}
	}
	select {
	case <-h.done:
		return nil, fmt.Errorf("agent is done")
	case event := <-h.legacy:
		return event, nil
	}
}

// close disconnects every subscriber exactly once and marks the hub closed;
// later subscribes return closed channels and later publishes deliver to
// nobody.
func (h *EventHub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	subscribers := make([]*eventSubscriber, 0, len(h.subscribers))
	for id, subscriber := range h.subscribers {
		subscribers = append(subscribers, subscriber)
		delete(h.subscribers, id)
	}
	h.mu.Unlock()
	for _, subscriber := range subscribers {
		subscriber.stop()
	}
}

// hubDoneClosed reports whether the owning agent's shutdown channel is closed.
func hubDoneClosed(done <-chan int) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}
