package hub

import (
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func testFrame(seq uint64) wire.EventFrame {
	return wire.EventFrame{Seq: seq, Kind: agent.EventKindTurn, Content: "frame"}
}

func TestJournalRingAndReplay(t *testing.T) {
	// A 4096-frame ring fed 5000 frames retains exactly 4096 frames whose
	// oldest sequence is 905.
	full := newJournal(4096)
	for seq := uint64(1); seq <= 5000; seq++ {
		full.append(testFrame(seq))
	}
	full.mu.Lock()
	retained := full.count
	var oldestStored uint64
	if full.count > 0 {
		oldestStored = full.frames[full.start].Seq
	}
	full.mu.Unlock()
	if retained != 4096 {
		t.Fatalf("retained frames = %d, want 4096", retained)
	}
	if oldestStored != 905 {
		t.Fatalf("oldest buffered seq = %d, want 905", oldestStored)
	}

	// subscribe(1000) on a full-but-not-evicted ring replays exactly the
	// 3096 buffered frames after from_seq with no reported gap, then keeps
	// delivering live frames until cancelled.
	live := newJournal(4096)
	for seq := uint64(1); seq <= 4096; seq++ {
		live.append(testFrame(seq))
	}
	received := make(chan wire.EventFrame, 8192)
	cancel, replayed, oldestSeq := live.subscribe(1000, func(frame wire.EventFrame) {
		received <- frame
	})
	if len(replayed) != 3096 {
		t.Fatalf("replayed frames = %d, want 3096", len(replayed))
	}
	if replayed[0].Seq != 1001 || replayed[len(replayed)-1].Seq != 4096 {
		t.Fatalf("replay range = %d..%d, want 1001..4096", replayed[0].Seq, replayed[len(replayed)-1].Seq)
	}
	if oldestSeq != 0 {
		t.Fatalf("oldestSeq = %d, want 0 (no eviction gap)", oldestSeq)
	}
	for seq := uint64(4097); seq <= 5000; seq++ {
		live.append(testFrame(seq))
	}
	for want := uint64(4097); want <= 5000; want++ {
		select {
		case frame := <-received:
			if frame.Seq != want {
				t.Fatalf("live frame seq = %d, want %d", frame.Seq, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for live frame %d", want)
		}
	}
	cancel()
	live.append(testFrame(5001))
	select {
	case frame := <-received:
		t.Fatalf("subscriber received %d after cancel", frame.Seq)
	case <-time.After(100 * time.Millisecond):
	}

	// from_seq predating the ring reports oldest_seq and replays what is
	// still buffered.
	evicted := newJournal(4096)
	for seq := uint64(1); seq <= 5000; seq++ {
		evicted.append(testFrame(seq))
	}
	_, replayed, oldestSeq = evicted.subscribe(100, func(frame wire.EventFrame) {})
	if oldestSeq != 905 {
		t.Fatalf("oldestSeq = %d, want 905", oldestSeq)
	}
	if len(replayed) != 4096 || replayed[0].Seq != 905 || replayed[len(replayed)-1].Seq != 5000 {
		t.Fatalf("evicted replay = %d frames %d..%d, want 4096 frames 905..5000", len(replayed), replayed[0].Seq, replayed[len(replayed)-1].Seq)
	}

	// The journal stores DTO copies: mutating the source event after append
	// must not alter buffered frames.
	deep := newJournal(16)
	source := &agent.Event{
		Seq:      1,
		Kind:     agent.EventKindTurn,
		Content:  "original",
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "original tool", Arguments: `{"a":1}`},
	}
	deep.append(wire.EventFrameOf(source, "attach-1"))
	source.Content = "mutated"
	source.ToolCall.Name = "mutated tool"
	_, replayed, _ = deep.subscribe(0, func(frame wire.EventFrame) {})
	if len(replayed) != 1 {
		t.Fatalf("buffered frames = %d, want 1", len(replayed))
	}
	if replayed[0].Content != "original" {
		t.Fatalf("buffered content = %q, want the pre-mutation value", replayed[0].Content)
	}
	if replayed[0].ToolCall == nil || replayed[0].ToolCall.Name != "original tool" {
		t.Fatalf("buffered tool call = %+v, want the pre-mutation copy", replayed[0].ToolCall)
	}
	if replayed[0].AttachID != "attach-1" {
		t.Fatalf("attach id = %q, want attach-1", replayed[0].AttachID)
	}
}
