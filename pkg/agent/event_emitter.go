package agent

import (
	"time"

	"github.com/google/uuid"
)

// EventEmitter binds immutable actor identity and operation metadata (turn
// and generation correlation) to the hub sink. Producers receive an emitter
// from the scope that owns the operation; there is no shared mutable
// turn/generation context to inherit, so simultaneous producers cannot
// attribute events to each other's active turn.
//
// A turn loop derives a turn-scoped emitter and passes generation children
// to its producers. Command, selection, model-state, and session producers
// use standalone emitters: their correlation lives in their own payload
// (CommandID), and they never inherit an unrelated active turn.
type EventEmitter struct {
	hub          *EventHub
	actorID      uuid.UUID
	actorType    ActorType
	turnID       string
	generationID string
}

// generation derives a child emitter for one generation within the same turn.
func (e EventEmitter) generation(generationID string) EventEmitter {
	child := e
	child.generationID = generationID
	return child
}

// emit stamps the bound attribution and operation metadata onto the event,
// defaults the kind to a turn event, and publishes through the hub. The
// emitter's values are authoritative: an event cannot carry a different
// attribution than the scope that produced it.
func (e EventEmitter) emit(event *Event) {
	if event.Kind == "" {
		event.Kind = EventKindTurn
	}
	event.ActorID = e.actorID
	event.ActorType = e.actorType
	event.TurnID = e.turnID
	event.GenerationID = e.generationID
	event.OccurredAt = time.Now()
	e.hub.publish(event)
}

// emitter binds the agent's actor identity and the given operation
// correlation to the hub.
func (a *Agent) emitter(turnID, generationID string) EventEmitter {
	return EventEmitter{
		hub:          a.events,
		actorID:      a.id,
		actorType:    a.policy().ActorRole,
		turnID:       turnID,
		generationID: generationID,
	}
}

// emitStandaloneEvent publishes an event that belongs to no active turn. It is
// also the command dispatcher's whole view of event delivery: the commandEventSink
// seam is this method and operationEmitter, and nothing else.
func (a *Agent) emitStandaloneEvent(event *Event) {
	a.emitter("", "").emit(event)
}

// operationEmitter binds one command operation's turn attribution to the hub. The
// compact command runs its one terminal and progress events on such an emitter, so
// a command's turn events carry the command's own correlation and never an
// unrelated active turn.
func (a *Agent) operationEmitter(turnID string) EventEmitter {
	return a.emitter(turnID, "")
}
