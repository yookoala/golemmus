package agent

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/session"
)

func newTestHub() (*EventHub, chan int) {
	done := make(chan int)
	return newEventHub(done, nil), done
}

func collectEvents(t *testing.T, stream <-chan *Event, count int) []*Event {
	t.Helper()
	events := make([]*Event, 0, count)
	timeout := time.After(2 * time.Second)
	for len(events) < count {
		select {
		case event, ok := <-stream:
			if !ok {
				t.Fatalf("stream closed after %d events, want %d", len(events), count)
			}
			events = append(events, event)
		case <-timeout:
			t.Fatalf("timed out after %d events, want %d", len(events), count)
		}
	}
	return events
}

func TestEventHubAssignsDeliveryOrderedSequences(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	firstStream, unsubscribeFirst := hub.subscribe(nil)
	defer unsubscribeFirst()
	secondStream, unsubscribeSecond := hub.subscribe(nil)
	defer unsubscribeSecond()

	const producers, perProducer = 4, 25
	var publishers sync.WaitGroup
	for producer := 0; producer < producers; producer++ {
		publishers.Add(1)
		go func() {
			defer publishers.Done()
			for index := 0; index < perProducer; index++ {
				hub.publish(&Event{Content: "event"})
			}
		}()
	}
	publishers.Wait()

	total := producers * perProducer
	for name, stream := range map[string]<-chan *Event{"first": firstStream, "second": secondStream} {
		events := collectEvents(t, stream, total)
		seen := make(map[uint64]bool, total)
		previous := uint64(0)
		for _, event := range events {
			if event.Sequence <= previous {
				t.Fatalf("%s stream delivered sequence %d after %d: delivery order and sequence disagree", name, event.Sequence, previous)
			}
			if seen[event.Sequence] {
				t.Fatalf("%s stream delivered duplicate sequence %d", name, event.Sequence)
			}
			seen[event.Sequence] = true
			previous = event.Sequence
		}
		for sequence := uint64(1); sequence <= uint64(total); sequence++ {
			if !seen[sequence] {
				t.Fatalf("%s stream missed sequence %d", name, sequence)
			}
		}
	}
}

func TestEventHubDeliversIsolatedPayloadCopies(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	firstStream, unsubscribeFirst := hub.subscribe(nil)
	defer unsubscribeFirst()
	secondStream, unsubscribeSecond := hub.subscribe(nil)
	defer unsubscribeSecond()

	original := &Event{
		Kind:       EventKindSelection,
		Selection:  &SelectionRequest{CommandID: "cmd", Options: []SelectionOption{{ID: "o", Label: "one"}}, Continuation: json.RawMessage(`{"state":1}`)},
		ToolCall:   &ToolCallEvent{CallID: "call", Name: "tool", Result: "ok"},
		ModelState: &ModelState{ModelID: "model"},
		Session:    &session.Session{ID: "s", History: []byte("history")},
	}
	hub.publish(original)

	first := collectEvents(t, firstStream, 1)[0]
	second := collectEvents(t, secondStream, 1)[0]
	if first == original || second == original || first == second {
		t.Fatal("subscribers shared one event pointer")
	}
	first.Selection.Options[0].Label = "mutated"
	first.Selection.Continuation[0] = 'x'
	first.ToolCall.Result = "mutated"
	first.ModelState.ModelID = "mutated"
	first.Session.History[0] = 'x'

	if second.Selection.Options[0].Label != "one" || string(second.Selection.Continuation) != `{"state":1}` {
		t.Fatalf("subscriber mutation leaked into another subscriber: %+v", second.Selection)
	}
	if second.ToolCall.Result != "ok" || second.ModelState.ModelID != "model" || string(second.Session.History) != "history" {
		t.Fatal("subscriber mutation leaked into another subscriber's payload")
	}
	if original.Selection.Options[0].Label != "one" || string(original.Selection.Continuation) != `{"state":1}` || original.ToolCall.Result != "ok" || string(original.Session.History) != "history" {
		t.Fatal("subscriber mutation leaked into the producer's event")
	}
}

func TestEventHubSharesHandoffCapabilityIdentity(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	firstStream, unsubscribeFirst := hub.subscribe(nil)
	defer unsubscribeFirst()
	secondStream, unsubscribeSecond := hub.subscribe(nil)
	defer unsubscribeSecond()

	type capability struct{ marker int }
	value := &capability{marker: 1}
	hub.publish(&Event{Kind: EventKindSession, SessionHandoff: value})

	first := collectEvents(t, firstStream, 1)[0]
	second := collectEvents(t, secondStream, 1)[0]
	if first.SessionHandoff != value || second.SessionHandoff != value {
		t.Fatal("delivery copies must share the handoff capability pointer identity")
	}
}

func TestEventHubLegacyReceiveGetsOwnCopy(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	stream, unsubscribe := hub.subscribe(nil)
	defer unsubscribe()

	received := make(chan *Event, 1)
	// Register the legacy consumer deterministically before publishing, the
	// way the first Receive call does in normal use.
	hub.legacyUsed.Store(true)
	go func() {
		event, err := hub.receive()
		if err != nil {
			t.Errorf("legacy receive: %v", err)
			close(received)
			return
		}
		received <- event
	}()
	original := &Event{ToolCall: &ToolCallEvent{Result: "ok"}}
	hub.publish(original)
	legacyEvent := <-received
	subscriberEvent := collectEvents(t, stream, 1)[0]
	if legacyEvent == original || subscriberEvent == original || legacyEvent == subscriberEvent {
		t.Fatal("legacy receiver and subscriber shared one event pointer")
	}
	if original.Sequence != 0 {
		t.Fatalf("publish stamped the producer's event: sequence %d", original.Sequence)
	}
	if legacyEvent.Sequence == 0 || subscriberEvent.Sequence == 0 || legacyEvent.Sequence != subscriberEvent.Sequence {
		t.Fatalf("delivery copies carry inconsistent sequences: legacy=%d subscriber=%d", legacyEvent.Sequence, subscriberEvent.Sequence)
	}
	legacyEvent.ToolCall.Result = "mutated"
	if subscriberEvent.ToolCall.Result != "ok" || original.ToolCall.Result != "ok" {
		t.Fatal("legacy copy mutation leaked")
	}
}

func TestEventHubSubscribeDeliversInitialEventOnlyToNewSubscriber(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	earlyStream, unsubscribeEarly := hub.subscribe(nil)
	defer unsubscribeEarly()

	lateStream, unsubscribeLate := hub.subscribe(func() *Event {
		return &Event{Kind: EventKindModelState, ModelState: &ModelState{ModelID: "active"}}
	})
	defer unsubscribeLate()

	initial := collectEvents(t, lateStream, 1)[0]
	if initial.Kind != EventKindModelState || initial.ModelState.ModelID != "active" || initial.Sequence == 0 {
		t.Fatalf("initial model-state event = %+v", initial)
	}
	select {
	case event := <-earlyStream:
		t.Fatalf("initial event leaked to an existing subscriber: %+v", event)
	default:
	}
}

func TestEventHubSubscribeAfterCloseReturnsClosedChannel(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	hub.close()
	stream, unsubscribe := hub.subscribe(func() *Event {
		return &Event{Kind: EventKindModelState, ModelState: &ModelState{ModelID: "active"}}
	})
	unsubscribe()
	if _, ok := <-stream; ok {
		t.Fatal("subscribe after close must return a closed channel")
	}
	hub.publish(&Event{Content: "after close"})
}

func TestEventHubCloseAndUnsubscribeAreIdempotent(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	stream, unsubscribe := hub.subscribe(nil)
	unsubscribe()
	unsubscribe()
	select {
	case _, ok := <-stream:
		if ok {
			t.Fatal("unsubscribed subscriber still open")
		}
	case <-time.After(time.Second):
		t.Fatal("unsubscribe did not close the delivery channel")
	}
	hub.close()
	hub.close()
}

func TestEventHubUnsubscribeDuringPublishRace(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	_, unsubscribe := hub.subscribe(nil)
	otherStream, unsubscribeOther := hub.subscribe(nil)
	defer unsubscribeOther()

	stop := make(chan struct{})
	var publishers sync.WaitGroup
	for producer := 0; producer < 4; producer++ {
		publishers.Add(1)
		go func() {
			defer publishers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				hub.publish(&Event{Content: "race"})
			}
		}()
	}
	// Drain one stream so publishers keep making progress; unsubscribe the
	// other repeatedly while publishers run.
	published := make(chan struct{})
	go func() {
		for range otherStream {
		}
		close(published)
	}()
	for round := 0; round < 50; round++ {
		unsubscribe()
	}
	close(stop)
	publishers.Wait()
	unsubscribeOther()
	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("other subscriber's delivery did not finish")
	}
}

func TestEventHubOverflowDisconnectsOnlyTheSlowSubscriber(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	slowStream, unsubscribeSlow := hub.subscribe(nil)
	defer unsubscribeSlow()
	fastStream, unsubscribeFast := hub.subscribe(nil)
	defer unsubscribeFast()

	for index := 0; index < eventQueueCapacity+1; index++ {
		hub.publish(&Event{Content: "flood"})
		if _, ok := <-fastStream; !ok {
			t.Fatal("fast subscriber was disconnected by a slow subscriber")
		}
	}
	queued := 0
	for range slowStream {
		queued++
	}
	if queued != eventQueueCapacity {
		t.Fatalf("slow subscriber retained %d queued events, want %d before disconnection", queued, eventQueueCapacity)
	}
}

func TestEventHubCloseWakesParkedLegacyReceiver(t *testing.T) {
	hub, done := newTestHub()
	defer close(done) // the agent's done signal stays open until the test ends

	hub.legacyUsed.Store(true)
	hub.publish(&Event{Content: "queued"})
	delivered := make(chan *Event, 1)
	erroneous := make(chan error, 1)
	go func() {
		event, err := hub.receive()
		if err != nil {
			erroneous <- err
			return
		}
		delivered <- event
		// Park in receive: no further events and done is still open. Hub
		// closure alone must release this consumer.
		_, err = hub.receive()
		erroneous <- err
	}()
	select {
	case <-delivered:
	case err := <-erroneous:
		t.Fatalf("first legacy receive errored: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("legacy receiver did not deliver the queued event")
	}

	hub.close()
	select {
	case err := <-erroneous:
		if err == nil {
			t.Fatal("hub close must report closure to the legacy receiver, not completion")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub close did not release the parked legacy receiver")
	}
}

func TestEventHubInitialEventsAreIsolatedCopies(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	shared := &Event{Kind: EventKindModelState, ModelState: &ModelState{ModelID: "active"}}
	firstStream, unsubscribeFirst := hub.subscribe(func() *Event { return shared })
	defer unsubscribeFirst()
	secondStream, unsubscribeSecond := hub.subscribe(func() *Event { return shared })
	defer unsubscribeSecond()

	first := collectEvents(t, firstStream, 1)[0]
	second := collectEvents(t, secondStream, 1)[0]
	if first == shared || second == shared || first == second {
		t.Fatal("initial model-state events were delivered without per-subscriber copies")
	}
	if first.Sequence == 0 || second.Sequence <= first.Sequence {
		t.Fatalf("initial events sequences = %d and %d, want distinct hub sequences", first.Sequence, second.Sequence)
	}
	first.ModelState.ModelID = "mutated"
	if second.ModelState.ModelID != "active" {
		t.Fatalf("initial-event mutation leaked into another subscriber: %+v", second.ModelState)
	}
	if shared.ModelState.ModelID != "active" {
		t.Fatal("initial-event mutation leaked into the hook's event")
	}
}

func TestEventHubLogsOverflowDisconnects(t *testing.T) {
	var logs bytes.Buffer
	done := make(chan int)
	defer close(done)
	hub := newEventHub(done, slog.New(slog.NewJSONHandler(&logs, nil)))
	hub.legacyUsed.Store(true)
	_, unsubscribe := hub.subscribe(nil)
	defer unsubscribe()

	for index := 0; index < eventQueueCapacity+1; index++ {
		hub.publish(&Event{Content: "flood"})
	}
	text := logs.String()
	if !strings.Contains(text, "legacy event receiver disconnected after queue overflow") {
		t.Fatalf("legacy overflow disconnect was not logged: %s", text)
	}
	if !strings.Contains(text, "event subscriber disconnected after queue overflow") || !strings.Contains(text, "subscriber_id") {
		t.Fatalf("subscriber overflow disconnect was not logged with its id: %s", text)
	}
	if !strings.Contains(text, "\"sequence\":129") {
		t.Fatalf("overflow logs did not name the overflowing sequence: %s", text)
	}
}

func TestEventHubPublishLeavesProducerEventUnmutated(t *testing.T) {
	hub, done := newTestHub()
	defer close(done)
	stream, unsubscribe := hub.subscribe(nil)
	defer unsubscribe()

	original := &Event{Content: "original"}
	for round := 0; round < 3; round++ {
		hub.publish(original)
	}
	if original.Sequence != 0 {
		t.Fatalf("publish stamped the producer's event: sequence %d", original.Sequence)
	}
	events := collectEvents(t, stream, 3)
	for index, event := range events {
		if event.Sequence != uint64(index+1) {
			t.Fatalf("delivery copy %d sequence = %d, want %d", index, event.Sequence, index+1)
		}
	}
}
