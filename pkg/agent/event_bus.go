package agent

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// EventPublisher manages event context stamping, fan-out subscriptions, and legacy channel delivery.
type EventPublisher interface {
	// SetContext sets the active turnID and generationID inherited by contextual events.
	SetContext(turnID, generationID string)
	// Emit stamps active turn/generation context, actor identity, and timestamp, then publishes.
	Emit(event *Event)
	// EmitStandalone stamps actor identity and timestamp (without turn/generation context), then publishes.
	EmitStandalone(event *Event)
	// EmitCommand emits a standalone command status event for request.
	EmitCommand(request *Request, status CommandStatus, code, message string)
	// Subscribe registers a subscriber and emits its initial model state if present.
	Subscribe(ModelState) (<-chan *Event, func())
	// Receive waits for the next event on the legacy single-consumer channel or returns an error when done.
	Receive() (*Event, error)
	// Close stops all active subscribers during agent shutdown.
	Close()
}

type agentStateSubscriber interface {
	subscribeWithAgentState(ModelState, AgentState) (<-chan *Event, func())
}

type executorStateSubscriber interface {
	subscribeWithExecutorState(ModelState, AgentState, ExecutorState) (<-chan *Event, func())
}

type losslessExecutorStateSubscriber interface {
	subscribeLosslessWithExecutorState(ModelState, AgentState, ExecutorState) (<-chan *Event, func())
}

type eventBus struct {
	actorID           uuid.UUID
	actorType         func() ActorType
	done              <-chan int
	chEvents          chan *Event
	eventMu           sync.RWMutex
	eventSubscribers  map[uint64]*eventSubscriber
	nextSubscriberID  uint64
	seqMu             sync.Mutex
	seq               uint64
	legacyReceiveUsed atomic.Bool
	eventContextMu    sync.RWMutex
	eventTurnID       string
	eventGenerationID string
}

func newEventBus(spec *agentSpec, done <-chan int) *eventBus {
	return &eventBus{
		actorID:          spec.ID(),
		actorType:        spec.ActorType,
		done:             done,
		chEvents:         make(chan *Event, 128),
		eventSubscribers: make(map[uint64]*eventSubscriber),
	}
}

type eventSubscriber struct {
	events    chan *Event
	done      chan struct{}
	sendMu    sync.RWMutex
	stopOnce  sync.Once
	lossless  bool
	qMu       sync.Mutex
	qCond     *sync.Cond
	q         []*Event
	qClosed   bool
	drainDone chan struct{}
}

func newLosslessEventSubscriber() *eventSubscriber {
	s := &eventSubscriber{
		events:    make(chan *Event, 128),
		done:      make(chan struct{}),
		lossless:  true,
		drainDone: make(chan struct{}),
	}
	s.qCond = sync.NewCond(&s.qMu)
	go s.drainLossless()
	return s
}

func (s *eventSubscriber) drainLossless() {
	defer close(s.drainDone)
	defer close(s.events)
	for {
		s.qMu.Lock()
		for len(s.q) == 0 && !s.qClosed {
			s.qCond.Wait()
		}
		if s.qClosed {
			s.q = nil
			s.qMu.Unlock()
			return
		}
		ev := s.q[0]
		s.q[0] = nil
		s.q = s.q[1:]
		if len(s.q) == 0 {
			s.q = nil
		}
		s.qMu.Unlock()

		select {
		case s.events <- ev:
		case <-s.done:
			return
		}
	}
}

func (s *eventSubscriber) publish(event *Event) bool {
	if s.lossless {
		s.qMu.Lock()
		if s.qClosed {
			s.qMu.Unlock()
			return true
		}
		s.q = append(s.q, event)
		s.qCond.Signal()
		s.qMu.Unlock()
		return true
	}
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
		if s.lossless {
			close(s.done)
			s.qMu.Lock()
			s.qClosed = true
			s.q = nil
			s.qCond.Broadcast()
			s.qMu.Unlock()
			<-s.drainDone
			return
		}
		s.sendMu.Lock()
		close(s.done)
		close(s.events)
		s.sendMu.Unlock()
	})
}

func (b *eventBus) SetContext(turnID, generationID string) {
	b.eventContextMu.Lock()
	b.eventTurnID = turnID
	b.eventGenerationID = generationID
	b.eventContextMu.Unlock()
}

func (b *eventBus) Emit(event *Event) {
	b.eventContextMu.RLock()
	if event.TurnID == "" {
		event.TurnID = b.eventTurnID
	}
	if event.GenerationID == "" {
		event.GenerationID = b.eventGenerationID
	}
	b.eventContextMu.RUnlock()
	b.stamp(event)
	b.publish(event)
}

func (b *eventBus) EmitStandalone(event *Event) {
	b.stamp(event)
	b.publish(event)
}

func (b *eventBus) EmitCommand(request *Request, status CommandStatus, code, message string) {
	if request == nil {
		request = &Request{}
	}
	name := CommandName("")
	if request.Command != nil {
		name = request.Command.Name
	}
	b.EmitStandalone(&Event{
		Kind: EventKindCommand,
		Type: EventTypeOperation,
		Command: &CommandEvent{
			RequestID: request.ID,
			Name:      name,
			Status:    status,
			Code:      code,
			Message:   message,
		},
	})
}

func (b *eventBus) nextSeq() uint64 {
	b.seqMu.Lock()
	defer b.seqMu.Unlock()
	b.seq++
	return b.seq
}

func (b *eventBus) stamp(event *Event) {
	event.Seq = b.nextSeq()
	event.ActorID = b.actorID
	event.ActorType = b.actorType()
	event.OccurredAt = time.Now()
	if event.Kind == "" {
		event.Kind = EventKindTurn
	}
}

func (b *eventBus) publish(event *Event) {
	if b.legacyReceiveUsed.Load() {
		select {
		case b.chEvents <- event:
		case <-b.done:
			return
		}
	}
	b.eventMu.RLock()
	subscribers := make([]*eventSubscriber, 0, len(b.eventSubscribers))
	for _, subscriber := range b.eventSubscribers {
		subscribers = append(subscribers, subscriber)
	}
	b.eventMu.RUnlock()
	for _, subscriber := range subscribers {
		if !subscriber.publish(event) {
			b.removeEventSubscriber(subscriber)
		}
	}
}

func (b *eventBus) removeEventSubscriber(target *eventSubscriber) {
	b.eventMu.Lock()
	for id, subscriber := range b.eventSubscribers {
		if subscriber == target {
			delete(b.eventSubscribers, id)
			break
		}
	}
	b.eventMu.Unlock()
	target.stop()
}

func (b *eventBus) Subscribe(initialState ModelState) (<-chan *Event, func()) {
	return b.subscribe(initialState, AgentState{}, false, nil, false)
}

func (b *eventBus) SubscribeLossless(initialState ModelState) (<-chan *Event, func()) {
	return b.subscribe(initialState, AgentState{}, false, nil, true)
}

func (b *eventBus) subscribeWithAgentState(initialState ModelState, initialAgent AgentState) (<-chan *Event, func()) {
	return b.subscribe(initialState, initialAgent, true, nil, false)
}

func (b *eventBus) subscribeWithExecutorState(initialState ModelState, initialAgent AgentState, initialExecutor ExecutorState) (<-chan *Event, func()) {
	return b.subscribe(initialState, initialAgent, true, &initialExecutor, false)
}

func (b *eventBus) subscribeLosslessWithExecutorState(initialState ModelState, initialAgent AgentState, initialExecutor ExecutorState) (<-chan *Event, func()) {
	return b.subscribe(initialState, initialAgent, true, &initialExecutor, true)
}

func (b *eventBus) subscribe(initialState ModelState, initialAgent AgentState, includeAgentState bool, initialExecutor *ExecutorState, lossless bool) (<-chan *Event, func()) {
	var subscriber *eventSubscriber
	if lossless {
		subscriber = newLosslessEventSubscriber()
	} else {
		subscriber = &eventSubscriber{events: make(chan *Event, 128), done: make(chan struct{})}
	}
	b.eventMu.Lock()
	select {
	case <-b.done:
		b.eventMu.Unlock()
		subscriber.stop()
		return subscriber.events, func() {}
	default:
	}
	b.nextSubscriberID++
	id := b.nextSubscriberID
	b.eventSubscribers[id] = subscriber
	b.eventMu.Unlock()
	if initialState.ModelID != "" {
		stateEvent := &Event{
			Kind:       EventKindModelState,
			ModelState: &initialState,
		}
		b.stamp(stateEvent)
		subscriber.publish(stateEvent)
	}
	if includeAgentState {
		agentEvent := &Event{
			Kind:       EventKindAgentState,
			AgentState: &initialAgent,
		}
		b.stamp(agentEvent)
		subscriber.publish(agentEvent)
	}
	if initialExecutor != nil {
		executorEvent := &Event{
			Kind:          EventKindExecutorState,
			ExecutorState: initialExecutor,
		}
		b.stamp(executorEvent)
		subscriber.publish(executorEvent)
	}
	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.eventMu.Lock()
			delete(b.eventSubscribers, id)
			b.eventMu.Unlock()
			subscriber.stop()
		})
	}
	return subscriber.events, unsubscribe
}

func (b *eventBus) Receive() (*Event, error) {
	b.legacyReceiveUsed.Store(true)
	select {
	case <-b.done:
		return nil, fmt.Errorf("agent is done")
	case event := <-b.chEvents:
		return event, nil
	}
}

func (b *eventBus) Close() {
	b.eventMu.Lock()
	subscribers := make([]*eventSubscriber, 0, len(b.eventSubscribers))
	for id, subscriber := range b.eventSubscribers {
		subscribers = append(subscribers, subscriber)
		delete(b.eventSubscribers, id)
	}
	b.eventMu.Unlock()
	for _, subscriber := range subscribers {
		subscriber.stop()
	}
}
