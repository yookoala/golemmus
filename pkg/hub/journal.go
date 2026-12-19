package hub

import (
	"sync"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultJournalWindow is the number of serialized event frames the journal
// buffers per session for events_subscribe replay.
const DefaultJournalWindow = 4096

// standaloneStateKinds lists the standalone runtime state event kinds whose
// latest frame is cached per session so late subscribers (FromSeq > 0) still
// receive the session's current model, agent, and executor state.
var standaloneStateKinds = [...]agent.EventKind{
	agent.EventKindModelState,
	agent.EventKindAgentState,
	agent.EventKindExecutorState,
}

func isStandaloneStateKind(kind agent.EventKind) bool {
	switch kind {
	case agent.EventKindModelState, agent.EventKindAgentState, agent.EventKindExecutorState:
		return true
	default:
		return false
	}
}

func cloneStateFrame(frame wire.EventFrame) wire.EventFrame {
	copied := frame
	if frame.ModelState != nil {
		state := *frame.ModelState
		copied.ModelState = &state
	}
	if frame.AgentState != nil {
		state := *frame.AgentState
		copied.AgentState = &state
	}
	if frame.ExecutorState != nil {
		state := *frame.ExecutorState
		copied.ExecutorState = &state
	}
	return copied
}

// journal is the per-session ring of sequenced event frames. It stores wire
// DTO copies (never shared *agent.Event pointers) so replay and live delivery
// are independent of the runtime event objects.
type journal struct {
	mu          sync.Mutex
	window      int
	frames      []wire.EventFrame
	start       int
	count       int
	latestState map[agent.EventKind]wire.EventFrame
	subscribers map[uint64]func(wire.EventFrame)
	nextSubID   uint64
}

func newJournal(window int) *journal {
	if window <= 0 {
		window = DefaultJournalWindow
	}
	return &journal{
		window:      window,
		frames:      make([]wire.EventFrame, window),
		latestState: make(map[agent.EventKind]wire.EventFrame, len(standaloneStateKinds)),
		subscribers: make(map[uint64]func(wire.EventFrame)),
	}
}

// append stores the frame and fans it out to live subscribers. Callers must
// pass wire DTO copies; the journal never aliases the source event.
func (j *journal) append(frame wire.EventFrame) {
	j.mu.Lock()
	if j.count == j.window {
		j.frames[j.start] = frame
		j.start = (j.start + 1) % j.window
	} else {
		j.frames[(j.start+j.count)%j.window] = frame
		j.count++
	}
	if isStandaloneStateKind(frame.Kind) {
		if j.latestState == nil {
			j.latestState = make(map[agent.EventKind]wire.EventFrame, len(standaloneStateKinds))
		}
		j.latestState[frame.Kind] = cloneStateFrame(frame)
	}
	subscribers := make([]func(wire.EventFrame), 0, len(j.subscribers))
	for _, emit := range j.subscribers {
		subscribers = append(subscribers, emit)
	}
	j.mu.Unlock()
	for _, emit := range subscribers {
		emit(frame)
	}
}

// lastSeq reports the sequence number of the most recently appended frame,
// or 0 when the journal is empty.
func (j *journal) lastSeq() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.count == 0 {
		return 0
	}
	return j.frames[(j.start+j.count-1)%j.window].Seq
}

// oldest reports the oldest sequence still buffered in the ring, or 0 when the
// journal is empty. event_gap carries it so a client can tell whether replay
// can still cover the dropped range or whether it has to fall back on the
// durable transcript baseline.
func (j *journal) oldest() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.count == 0 {
		return 0
	}
	return j.frames[j.start].Seq
}

// subscribe registers a live subscriber and returns the buffered frames with
// Seq greater than fromSeq, plus synthetic Seq=0 copies of any cached
// standalone state frames (model, agent, executor) whose kind is not already
// present in replayed. When fromSeq predates the buffered ring, oldestSeq
// reports the oldest buffered sequence (the durable transcript snapshot covers
// the gap per the master plan).
func (j *journal) subscribe(fromSeq uint64, emit func(wire.EventFrame)) (cancel func(), replayed []wire.EventFrame, stateSnapshots []wire.EventFrame, oldestSeq uint64) {
	j.mu.Lock()
	if emit == nil {
		emit = func(wire.EventFrame) {}
	}
	replayed = make([]wire.EventFrame, 0, j.count)
	replayedStateKinds := make(map[agent.EventKind]bool, len(standaloneStateKinds))
	var oldestBuffered uint64
	if j.count > 0 {
		oldestBuffered = j.frames[j.start].Seq
	}
	for index := 0; index < j.count; index++ {
		frame := j.frames[(j.start+index)%j.window]
		if frame.Seq > fromSeq {
			replayed = append(replayed, frame)
			if isStandaloneStateKind(frame.Kind) {
				replayedStateKinds[frame.Kind] = true
			}
		}
	}
	for _, kind := range standaloneStateKinds {
		if replayedStateKinds[kind] {
			continue
		}
		cached, ok := j.latestState[kind]
		if !ok {
			continue
		}
		snapshot := cloneStateFrame(cached)
		snapshot.Seq = 0
		stateSnapshots = append(stateSnapshots, snapshot)
	}
	if fromSeq > 0 && j.count > 0 && fromSeq < oldestBuffered {
		oldestSeq = oldestBuffered
	}
	j.nextSubID++
	id := j.nextSubID
	j.subscribers[id] = emit
	j.mu.Unlock()
	var once sync.Once
	cancel = func() {
		once.Do(func() {
			j.mu.Lock()
			delete(j.subscribers, id)
			j.mu.Unlock()
		})
	}
	return cancel, replayed, stateSnapshots, oldestSeq
}
