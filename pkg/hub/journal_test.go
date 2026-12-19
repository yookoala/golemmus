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
	cancel, replayed, _, oldestSeq := live.subscribe(1000, func(frame wire.EventFrame) {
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
	_, replayed, _, oldestSeq = evicted.subscribe(100, func(frame wire.EventFrame) {})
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
	deep.append(wire.EventFrameOf(source))
	source.Content = "mutated"
	source.ToolCall.Name = "mutated tool"
	_, replayed, _, _ = deep.subscribe(0, func(frame wire.EventFrame) {})
	if len(replayed) != 1 {
		t.Fatalf("buffered frames = %d, want 1", len(replayed))
	}
	if replayed[0].Content != "original" {
		t.Fatalf("buffered content = %q, want the pre-mutation value", replayed[0].Content)
	}
	if replayed[0].ToolCall == nil || replayed[0].ToolCall.Name != "original tool" {
		t.Fatalf("buffered tool call = %+v, want the pre-mutation copy", replayed[0].ToolCall)
	}
}

func TestJournalStateSnapshots(t *testing.T) {
	j := newJournal(16)
	modelState := &agent.ModelState{ProviderKey: "p1", ProviderName: "Provider 1", ModelID: "model-1"}
	agentState := &agent.AgentState{Name: "coder", Description: "Coding agent"}
	execState := &agent.ExecutorState{ID: "local", Label: "Local", WorkDir: "/work"}

	j.append(wire.EventFrame{Seq: 1, Kind: agent.EventKindModelState, ModelState: modelState})
	j.append(wire.EventFrame{Seq: 2, Kind: agent.EventKindAgentState, AgentState: agentState})
	j.append(wire.EventFrame{Seq: 3, Kind: agent.EventKindExecutorState, ExecutorState: execState})
	j.append(wire.EventFrame{Seq: 4, Kind: agent.EventKindTurn, Content: "hello"})

	// Mutating source pointers after append must not alias cached state snapshots.
	modelState.ModelID = "mutated-model"
	agentState.Name = "mutated-agent"
	execState.Label = "mutated-exec"

	// Subscribing from FromSeq == lastSeq replays nothing but returns Seq=0
	// snapshots for all three standalone state kinds.
	cancel1, replayed, snapshots, oldest := j.subscribe(4, nil)
	defer cancel1()
	if oldest != 0 {
		t.Fatalf("oldest = %d, want 0", oldest)
	}
	if len(replayed) != 0 {
		t.Fatalf("replayed = %d, want 0", len(replayed))
	}
	if len(snapshots) != 3 {
		t.Fatalf("snapshots = %d, want 3", len(snapshots))
	}
	if snapshots[0].Seq != 0 || snapshots[0].Kind != agent.EventKindModelState || snapshots[0].ModelState == nil || snapshots[0].ModelState.ModelID != "model-1" {
		t.Fatalf("snapshots[0] = %+v, want Seq=0 model_state model-1", snapshots[0])
	}
	if snapshots[1].Seq != 0 || snapshots[1].Kind != agent.EventKindAgentState || snapshots[1].AgentState == nil || snapshots[1].AgentState.Name != "coder" {
		t.Fatalf("snapshots[1] = %+v, want Seq=0 agent_state coder", snapshots[1])
	}
	if snapshots[2].Seq != 0 || snapshots[2].Kind != agent.EventKindExecutorState || snapshots[2].ExecutorState == nil || snapshots[2].ExecutorState.Label != "Local" {
		t.Fatalf("snapshots[2] = %+v, want Seq=0 executor_state Local", snapshots[2])
	}

	// Mutating returned snapshot must not alias cached journal state.
	snapshots[0].ModelState.ModelID = "caller-mutated"
	cancel2, _, snapshotsAgain, _ := j.subscribe(4, nil)
	defer cancel2()
	if snapshotsAgain[0].ModelState.ModelID != "model-1" {
		t.Fatalf("cached model_state mutated by caller: got %q, want model-1", snapshotsAgain[0].ModelState.ModelID)
	}

	// Subscribing from FromSeq == 0 already replays all three state kinds, so
	// stateSnapshots must be empty (no duplicates).
	cancel3, replayedZero, snapshotsZero, _ := j.subscribe(0, nil)
	defer cancel3()
	if len(replayedZero) != 4 {
		t.Fatalf("replayedZero = %d, want 4", len(replayedZero))
	}
	if len(snapshotsZero) != 0 {
		t.Fatalf("snapshotsZero = %+v, want empty when FromSeq==0", snapshotsZero)
	}

	// When a newer model_state is in replayed, only the missing state kinds are
	// returned as Seq=0 snapshots.
	j.append(wire.EventFrame{
		Seq:        5,
		Kind:       agent.EventKindModelState,
		ModelState: &agent.ModelState{ProviderKey: "p2", ProviderName: "Provider 2", ModelID: "model-2"},
	})
	cancel4, replayedPartial, snapshotsPartial, _ := j.subscribe(4, nil)
	defer cancel4()
	if len(replayedPartial) != 1 || replayedPartial[0].Seq != 5 || replayedPartial[0].Kind != agent.EventKindModelState {
		t.Fatalf("replayedPartial = %+v, want [seq=5 model_state]", replayedPartial)
	}
	if len(snapshotsPartial) != 2 {
		t.Fatalf("snapshotsPartial = %+v, want 2 (agent_state + executor_state)", snapshotsPartial)
	}
	if snapshotsPartial[0].Kind != agent.EventKindAgentState || snapshotsPartial[1].Kind != agent.EventKindExecutorState {
		t.Fatalf("snapshotsPartial kinds = [%s, %s], want [agent_state, executor_state]", snapshotsPartial[0].Kind, snapshotsPartial[1].Kind)
	}
}
