package hub

import (
	"sync"

	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultJournalWindow is the number of serialized event frames the journal
// buffers per session for events_subscribe replay.
const DefaultJournalWindow = 4096

// journal is the per-session ring of sequenced event frames. It stores wire
// DTO copies (never shared *agent.Event pointers) so replay and live delivery
// are independent of the runtime event objects.
type journal struct {
	mu          sync.Mutex
	window      int
	frames      []wire.EventFrame
	start       int
	count       int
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
// Seq greater than fromSeq. When fromSeq predates the buffered ring,
// oldestSeq reports the oldest buffered sequence (the durable transcript
// snapshot covers the gap per the master plan).
func (j *journal) subscribe(fromSeq uint64, emit func(wire.EventFrame)) (cancel func(), replayed []wire.EventFrame, oldestSeq uint64) {
	j.mu.Lock()
	if emit == nil {
		emit = func(wire.EventFrame) {}
	}
	replayed = make([]wire.EventFrame, 0, j.count)
	var oldestBuffered uint64
	if j.count > 0 {
		oldestBuffered = j.frames[j.start].Seq
	}
	for index := 0; index < j.count; index++ {
		frame := j.frames[(j.start+index)%j.window]
		if frame.Seq > fromSeq {
			replayed = append(replayed, frame)
		}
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
	return cancel, replayed, oldestSeq
}
