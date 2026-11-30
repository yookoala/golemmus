package agent

import (
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

// TestEventSeqMonotonicAndShared pins the hub contract: every published
// event — emitted through Emit/EmitCommand/EmitStandalone, delivered as a
// synthetic subscribe-state frame, or forwarded from a subagent publisher —
// carries a bus-monotonic Seq, and every subscriber observes the same Seq
// for the same published event.
func TestEventSeqMonotonicAndShared(t *testing.T) {
	a := NewAgent(WithAppConfig(&config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
		"test": {BaseURL: "http://127.0.0.1:1", APIKey: "dummy", Model: "test"},
	}}))
	defer a.Exit()

	type frame struct {
		kind       EventKind
		subagentID string
		seq        uint64
	}
	nextFrame := func(t *testing.T, events <-chan *Event) frame {
		t.Helper()
		select {
		case event := <-events:
			if event == nil {
				t.Fatalf("subscription closed early")
			}
			return frame{kind: event.Kind, subagentID: event.SubagentID, seq: event.Seq}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for an event")
		}
		return frame{}
	}

	first, cancelFirst := a.Subscribe()
	defer cancelFirst()
	// Synthetic subscribe-state frames carry bus sequences in bus order.
	wantStateKinds := []EventKind{EventKindModelState, EventKindAgentState, EventKindExecutorState}
	lastSeq := uint64(0)
	for _, want := range wantStateKinds {
		got := nextFrame(t, first)
		if got.kind != want {
			t.Fatalf("subscribe-state frame = %q, want %q", got.kind, want)
		}
		if got.seq <= lastSeq {
			t.Fatalf("subscribe-state frame %q seq %d did not exceed previous seq %d", got.kind, got.seq, lastSeq)
		}
		lastSeq = got.seq
	}

	second, cancelSecond := a.Subscribe()
	defer cancelSecond()
	for _, want := range wantStateKinds {
		got := nextFrame(t, second)
		if got.kind != want {
			t.Fatalf("second subscriber state frame = %q, want %q", got.kind, want)
		}
		if got.seq <= lastSeq {
			t.Fatalf("second subscriber state frame %q seq %d did not exceed previous seq %d", got.kind, got.seq, lastSeq)
		}
		lastSeq = got.seq
	}

	// Published events share one pointer — and therefore one Seq — across
	// all subscribers, and sequences strictly increase per bus.
	a.emitEvent(&Event{Kind: EventKindTurn, TurnID: "turn-1", Content: "emit"})
	a.events.EmitCommand(&Request{ID: "req-1", Command: &UserCommand{Name: CommandSessions}}, CommandStatusAccepted, "", "listed")
	a.emitStandaloneEvent(&Event{Kind: EventKindAgentState, AgentState: &AgentState{Name: "default"}})
	wantPublished := []EventKind{EventKindTurn, EventKindCommand, EventKindAgentState}
	for _, want := range wantPublished {
		gotFirst := nextFrame(t, first)
		gotSecond := nextFrame(t, second)
		if gotFirst.kind != want || gotSecond.kind != want {
			t.Fatalf("published frames = %q/%q, want %q", gotFirst.kind, gotSecond.kind, want)
		}
		if gotFirst != gotSecond {
			t.Fatalf("subscribers diverge for %q: %+v vs %+v", want, gotFirst, gotSecond)
		}
		if gotFirst.seq <= lastSeq {
			t.Fatalf("published event seq %d did not exceed previous seq %d", gotFirst.seq, lastSeq)
		}
		lastSeq = gotFirst.seq
	}

	// Subagent-forwarded copies are stamped by the parent bus and therefore
	// carry parent-bus sequences.
	forwarder := &subagentEventPublisher{
		parent:        a.events,
		subagentID:    "sub-1",
		parentActorID: a.spec.ID(),
		record:        &subagentRecord{},
	}
	forwarder.Emit(&Event{Content: "forwarded turn work"})
	forwarder.EmitStandalone(&Event{Kind: EventKindCommand, Type: EventTypeOperation, Command: &CommandEvent{RequestID: "req-2", Name: CommandSessions, Status: CommandStatusSucceeded}})

	wantForwarded := []EventKind{EventKindTurn, EventKindCommand}
	for _, want := range wantForwarded {
		gotFirst := nextFrame(t, first)
		gotSecond := nextFrame(t, second)
		if gotFirst.kind != want || gotFirst.subagentID != "sub-1" {
			t.Fatalf("forwarded frame = %+v, want kind %q from sub-1", gotFirst, want)
		}
		if gotFirst != gotSecond {
			t.Fatalf("subscribers diverge for forwarded %q: %+v vs %+v", want, gotFirst, gotSecond)
		}
		if gotFirst.seq <= lastSeq {
			t.Fatalf("forwarded event seq %d did not exceed previous seq %d", gotFirst.seq, lastSeq)
		}
		lastSeq = gotFirst.seq
	}
}
