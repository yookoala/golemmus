package agent

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestScopedEmittersIsolateAttributionAcrossConcurrentProducers(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	stream, unsubscribe := hub.subscribe(nil)
	defer unsubscribe()

	type producer struct {
		emitter      EventEmitter
		label        string
		wantTurnID   string
		wantGenID    string
		wantActor    uuid.UUID
		wantActorTyp ActorType
	}
	producers := []producer{
		{label: "turn-a", wantTurnID: "turn-a", wantGenID: "gen-a1"},
		{label: "turn-b", wantTurnID: "turn-b", wantGenID: "gen-b1"},
		{label: "command", wantTurnID: "", wantGenID: ""},
	}
	for index := range producers {
		producers[index].wantActor = uuid.New()
		producers[index].wantActorTyp = ActorType(index % 3)
		producers[index].emitter = EventEmitter{
			hub:          hub,
			actorID:      producers[index].wantActor,
			actorType:    producers[index].wantActorTyp,
			turnID:       producers[index].wantTurnID,
			generationID: producers[index].wantGenID,
		}
	}
	byLabel := make(map[string]producer, len(producers))
	var publishers sync.WaitGroup
	for _, current := range producers {
		byLabel[current.label] = current
		publishers.Add(1)
		go func(current producer) {
			defer publishers.Done()
			for round := 0; round < 20; round++ {
				current.emitter.emit(&Event{Content: current.label})
			}
		}(current)
	}
	publishers.Wait()

	events := collectEvents(t, stream, len(producers)*20)
	for _, event := range events {
		want, ok := byLabel[event.Content]
		if !ok {
			t.Fatalf("unexpected event: %+v", event)
		}
		if event.TurnID != want.wantTurnID || event.GenerationID != want.wantGenID {
			t.Fatalf("producer %q delivered attribution turn=%q generation=%q, want turn=%q generation=%q: simultaneous producers leaked context",
				event.Content, event.TurnID, event.GenerationID, want.wantTurnID, want.wantGenID)
		}
		if event.ActorID != want.wantActor || event.ActorType != want.wantActorTyp {
			t.Fatalf("producer %q delivered actor %s/%s, want %s/%s", event.Content, event.ActorID, event.ActorType, want.wantActor, want.wantActorTyp)
		}
		if event.Kind != EventKindTurn {
			t.Fatalf("emitter must default the kind to a turn event: %+v", event)
		}
	}
}

func TestAgentCommandEventsDoNotInheritAnActiveTurn(t *testing.T) {
	a := NewAgent()
	defer a.Exit()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	// A standalone (command-style) producer runs while a turn-scoped emitter
	// exists: the command event must carry only its own correlation.
	turn := a.emitter("active-turn", "active-generation")
	turn.emit(&Event{Content: "turn"})
	a.commands.emitCommandEvent(&Request{ID: "cmd-1", Command: &UserCommand{Name: CommandModel}}, CommandStatusAccepted, "", "standalone")
	seen := map[string]*Event{}
	for len(seen) < 2 {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn {
				seen["turn"] = event
			} else if event.Kind == EventKindCommand {
				seen["command"] = event
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out collecting attributed events")
		}
	}
	if seen["turn"].TurnID != "active-turn" || seen["turn"].GenerationID != "active-generation" {
		t.Fatalf("turn emitter attribution = %q/%q", seen["turn"].TurnID, seen["turn"].GenerationID)
	}
	if seen["command"].TurnID != "" || seen["command"].GenerationID != "" {
		t.Fatalf("command event inherited an unrelated active turn: %+v", seen["command"])
	}
	if seen["command"].Command == nil || seen["command"].Command.RequestID != "cmd-1" {
		t.Fatalf("command correlation lost: %+v", seen["command"])
	}
}

func TestLegacyReceiveOverflowDisconnectsWithoutBlocking(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	fastStream, unsubscribeFast := hub.subscribe(nil)
	defer unsubscribeFast()
	delivered := make(chan *Event)
	go func() {
		for event := range fastStream {
			delivered <- event
		}
	}()

	hub.legacyUsed.Store(true)
	const total = eventQueueCapacity * 3
	published := make(chan struct{})
	go func() {
		defer close(published)
		for index := 0; index < total; index++ {
			hub.publish(&Event{Content: fmt.Sprint(index)})
			select {
			case <-delivered:
			case <-time.After(2 * time.Second):
				t.Errorf("subscriber delivery stalled behind the abandoned legacy queue at event %d", index)
				return
			}
		}
	}()
	select {
	case <-published:
	case <-time.After(4 * time.Second):
		t.Fatal("publish blocked on a full legacy queue")
	}
	if !hub.legacyDisconnected.Load() {
		t.Fatal("legacy consumer was not disconnected on overflow")
	}

	drained := 0
	for {
		if _, err := hub.receive(); err != nil {
			if drained != eventQueueCapacity {
				t.Fatalf("legacy consumer drained %d events, want %d before the disconnection report", drained, eventQueueCapacity)
			}
			return
		}
		drained++
		if drained > eventQueueCapacity {
			t.Fatal("legacy receive kept delivering after disconnection")
		}
	}
}

func TestAbandonedLegacyReceiverDoesNotBlockDeliveryOrShutdown(t *testing.T) {
	hub, done := newTestHub()
	hub.legacyUsed.Store(true)
	stream, unsubscribe := hub.subscribe(nil)
	defer unsubscribe()

	published := make(chan struct{})
	go func() {
		defer close(published)
		for index := 0; index < eventQueueCapacity*2; index++ {
			hub.publish(&Event{Content: fmt.Sprint(index)})
		}
	}()
	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("an abandoned legacy receiver blocked the producer")
	}
	queued := 0
	for range stream {
		queued++
	}
	if queued != eventQueueCapacity {
		t.Fatalf("subscriber retained %d events, want %d", queued, eventQueueCapacity)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		close(done)
		hub.close()
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown blocked behind the abandoned legacy queue")
	}
}

func TestReceiveReportsClosureAfterHubClose(t *testing.T) {
	hub, done := newTestHub()
	close(done)
	hub.close()
	if _, err := hub.receive(); err == nil {
		t.Fatal("receive after close must report closure, not completion")
	}
}

func TestAgentExitIsIdempotentAndClosesSubscriptions(t *testing.T) {
	a := NewAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	if err := a.Exit(); err != nil {
		t.Fatalf("second Exit: %v", err)
	}
	select {
	case event, ok := <-events:
		if ok {
			t.Fatalf("subscription still open after Exit: %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Exit did not close the subscription")
	}
	if _, err := a.Receive(); err == nil {
		t.Fatal("Receive after Exit must report closure")
	}
}
