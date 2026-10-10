package agent

import (
	"fmt"
	"log/slog"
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
// ordering authority: one hub-wide sequence counter is shared by all streams,
// and the sequence is stamped on each delivery copy under the same hub lock
// that enqueues it, so every stream sees monotonic, gapless order.
//
// Every delivery is a per-consumer copy (Event.Clone): one subscriber editing
// its event cannot change another subscriber's event or the producer's
// original, and publishing never mutates the producer's event. The opaque
// SessionHandoff capability pointer is shared across the copies because local
// consumers rely on its identity; it is a credential, not payload data.
//
// The hub is not durable. It promises no replay, no lossless recording, and
// no terminal delivery after a subscriber is disconnected or the hub is
// closed; consumers observe closure through the closed channel or a Receive
// error rather than a silently implied completion. Closing the hub also
// releases a parked legacy receiver, independent of the agent's done signal.
// Execution results remain a separate contract.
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

	// logger reports overflow disconnections to the producer side.
	logger *slog.Logger
}

// newEventHub builds a hub whose delivery observes the given shutdown signal.
// A nil logger falls back to slog.Default().
func newEventHub(done <-chan int, logger *slog.Logger) *EventHub {
	if logger == nil {
		logger = slog.Default()
	}
	return &EventHub{
		subscribers: make(map[uint64]*eventSubscriber),
		legacy:      make(chan *Event, eventQueueCapacity),
		done:        done,
		logger:      logger,
	}
}

// publish stamps the next hub sequence onto each delivery copy and enqueues
// it under the same hub lock, so every consumer sees monotonic, gapless order
// from the one hub-wide counter. The producer's own event is never mutated.
// All enqueues are non-blocking: an overflowing subscriber or a full legacy
// queue disconnects that consumer (logged at Warn) without delaying the
// producer, the shutdown path, or the other consumers. Publishing after
// close delivers to nobody.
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
	sequence := h.sequence
	if h.legacyUsed.Load() && !h.legacyDisconnected.Load() {
		delivery := event.Clone()
		delivery.Sequence = sequence
		select {
		case h.legacy <- delivery:
		default:
			h.legacyDisconnected.Store(true)
			h.logger.Warn("legacy event receiver disconnected after queue overflow", "consumer", "legacy", "sequence", sequence)
		}
	}
	var overflowed []*eventSubscriber
	var overflowedIDs []uint64
	for id, subscriber := range h.subscribers {
		delivery := event.Clone()
		delivery.Sequence = sequence
		if !subscriber.publish(delivery) {
			overflowed = append(overflowed, subscriber)
			overflowedIDs = append(overflowedIDs, id)
			delete(h.subscribers, id)
		}
	}
	h.mu.Unlock()
	for index, subscriber := range overflowed {
		h.logger.Warn("event subscriber disconnected after queue overflow", "subscriber_id", overflowedIDs[index], "sequence", sequence)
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
				delivery := event.Clone()
				delivery.Sequence = h.sequence
				subscriber.publish(delivery)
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
// the consumer was disconnected, receive drains what is still queued and then
// reports the disconnection as an error; when the hub is closed it drains the
// remaining buffered events and reports closure. It never blocks forever on
// an abandoned or closed queue, and it never silently implies completion.
// After the agent is done, receive reports closure.
func (h *EventHub) receive() (*Event, error) {
	h.legacyUsed.Store(true)
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		// Receiving from the closed legacy queue never blocks: it drains the
		// buffered events and then reports closure.
		if event, ok := <-h.legacy; ok {
			return event, nil
		}
		return nil, fmt.Errorf("event hub is closed")
	}
	if h.legacyDisconnected.Load() {
		select {
		case event, ok := <-h.legacy:
			if !ok {
				return nil, fmt.Errorf("event hub is closed")
			}
			return event, nil
		default:
			return nil, fmt.Errorf("legacy event receiver disconnected after queue overflow")
		}
	}
	select {
	case <-h.done:
		return nil, fmt.Errorf("agent is done")
	case event, ok := <-h.legacy:
		if !ok {
			return nil, fmt.Errorf("event hub is closed")
		}
		return event, nil
	}
}

// close disconnects every subscriber exactly once, marks the hub closed, and
// releases a parked legacy receiver: the legacy queue is closed under the hub
// lock, so a consumer waiting in receive wakes and reports closure even when
// the agent's done signal is not closed. Later subscribes return closed
// channels and later publishes deliver to nobody.
func (h *EventHub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.legacy)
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
