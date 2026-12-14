package agent

import (
	"testing"
	"time"
)

func TestEventBusSubscribeLosslessNeverEvictsUnderBurst(t *testing.T) {
	done := make(chan int)
	defer close(done)
	spec := newAgentSpec()
	bus := newEventBus(&spec, done)
	defer bus.Close()

	ch, unsubscribe := bus.SubscribeLossless(ModelState{})
	defer unsubscribe()

	// Burst >1000 events synchronously before the consumer reads a single event.
	// A bounded 128-slot subscriber would have been permanently evicted.
	const total = 1500
	for i := 0; i < total; i++ {
		bus.Emit(&Event{
			Kind:    EventKindTurn,
			Content: "tok",
			End:     i == total-1,
		})
	}

	received := 0
	sawEnd := false
	deadline := time.After(5 * time.Second)
	for received < total {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("lossless subscriber channel closed early after %d/%d events", received, total)
			}
			received++
			if ev.End {
				sawEnd = true
			}
		case <-deadline:
			t.Fatalf("timed out after %d/%d lossless events", received, total)
		}
	}
	if !sawEnd {
		t.Fatal("lossless subscriber did not receive terminal End=true event")
	}

	// Unsubscribing closes the output channel cleanly.
	unsubscribe()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected closed channel after unsubscribe")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("channel did not close after unsubscribe")
	}
}
