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

// publish stamps the next sequence and enqueues a copy to every subscriber
// under the same hub lock, so one subscriber never sees a larger sequence
// before a smaller one from the same hub. Subscriber enqueues are
// non-blocking: an overflowing subscriber is disconnected without delaying
// the producer or the other subscribers. The legacy Receive queue is served
// after subscriber dispatch; delivery observes the shutdown signal.
func (h *EventHub) publish(event *Event) {
	h.mu.Lock()
	h.sequence++
	event.Sequence = h.sequence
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

	if h.legacyUsed.Load() {
		select {
		case h.legacy <- event.Clone():
		case <-h.done:
			return
		}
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
// the hub as having a legacy consumer.
func (h *EventHub) receive() (*Event, error) {
	h.legacyUsed.Store(true)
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
