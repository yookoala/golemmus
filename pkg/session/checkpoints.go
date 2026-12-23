package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"
)

const (
	CheckpointKindPrompt     = "prompt"
	CheckpointKindCompaction = "compaction"
	RewindHeadTargetID       = "head"
)

// TimelineEntry is one chronological marker in a session's rewind timeline:
// either a selectable user prompt checkpoint (holding the state immediately
// before that prompt) or an unselectable compaction boundary divider.
type TimelineEntry struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Prompt     string `json:"prompt,omitempty"`
	TurnID     string `json:"turn_id,omitempty"`
	History    []byte `json:"history,omitempty"`
	Transcript []byte `json:"transcript,omitempty"`
}

// Timeline tracks persisted rewind checkpoints up to the current position and
// the uncommitted in-memory forward tail created by /rewind before the next
// user prompt is committed.
//
// shortcut: each prompt checkpoint stores full encoded history and transcript
// snapshots; if very long sessions ever show noticeable SQLite bloat, switch
// to compaction-anchored message indices + transcript item IDs.
type Timeline struct {
	mu             sync.RWMutex
	entries        []TimelineEntry
	position       int
	nextSeq        int
	version        uint64
	headHistory    []byte
	headTranscript []byte
}

func NewTimeline() *Timeline {
	return &Timeline{}
}

// Version returns a monotonic counter incremented on every timeline mutation.
func (t *Timeline) Version() uint64 {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.version
}

func (t *Timeline) RecordPrompt(turnID, prompt string, history, transcript []byte) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.position < len(t.entries) {
		t.entries = append([]TimelineEntry(nil), t.entries[:t.position]...)
		t.headHistory = nil
		t.headTranscript = nil
	}
	t.nextSeq++
	id := fmt.Sprintf("cp-%d", t.nextSeq)
	t.entries = append(t.entries, TimelineEntry{
		ID:         id,
		Kind:       CheckpointKindPrompt,
		Prompt:     prompt,
		TurnID:     turnID,
		History:    cloneBytes(history),
		Transcript: cloneBytes(transcript),
	})
	t.position = len(t.entries)
	t.version++
	return id
}

func (t *Timeline) RecordCompaction() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.position < len(t.entries) {
		t.entries = append([]TimelineEntry(nil), t.entries[:t.position]...)
		t.headHistory = nil
		t.headTranscript = nil
	}
	t.nextSeq++
	id := fmt.Sprintf("compact-%d", t.nextSeq)
	t.entries = append(t.entries, TimelineEntry{
		ID:   id,
		Kind: CheckpointKindCompaction,
	})
	t.position = len(t.entries)
	t.version++
	return id
}

// Entries returns a cloned snapshot of the full timeline (active + forward
// tail), the current position index, and whether a forward tail exists.
func (t *Timeline) Entries() ([]TimelineEntry, int, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]TimelineEntry, len(t.entries))
	for i, e := range t.entries {
		e.History = cloneBytes(e.History)
		e.Transcript = cloneBytes(e.Transcript)
		out[i] = e
	}
	return out, t.position, t.position < len(t.entries)
}

func (t *Timeline) CanRewindTo(id string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	idx := t.indexOfLocked(id)
	return idx >= 0 && idx < t.position && t.entries[idx].Kind == CheckpointKindPrompt
}

func (t *Timeline) CanFastForwardTo(id string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.position >= len(t.entries) {
		return false
	}
	if id == RewindHeadTargetID {
		return true
	}
	idx := t.indexOfLocked(id)
	return idx > t.position && idx < len(t.entries) && t.entries[idx].Kind == CheckpointKindPrompt
}

func (t *Timeline) RewindTo(id string, headHistory, headTranscript []byte) (TimelineEntry, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	idx := t.indexOfLocked(id)
	if idx < 0 || idx >= t.position || t.entries[idx].Kind != CheckpointKindPrompt {
		return TimelineEntry{}, fmt.Errorf("rewind target %q is not an earlier prompt", id)
	}
	if t.position == len(t.entries) {
		t.headHistory = cloneBytes(headHistory)
		t.headTranscript = cloneBytes(headTranscript)
	}
	t.position = idx
	t.version++
	target := t.entries[idx]
	target.History = cloneBytes(target.History)
	target.Transcript = cloneBytes(target.Transcript)
	return target, nil
}

func (t *Timeline) FastForwardTo(id string) ([]byte, []byte, string, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.position >= len(t.entries) {
		return nil, nil, "", false, fmt.Errorf("nothing to fast-forward to")
	}
	if id == RewindHeadTargetID {
		h, tr := cloneBytes(t.headHistory), cloneBytes(t.headTranscript)
		t.position = len(t.entries)
		t.headHistory = nil
		t.headTranscript = nil
		t.version++
		return h, tr, "", true, nil
	}
	idx := t.indexOfLocked(id)
	if idx <= t.position || idx >= len(t.entries) || t.entries[idx].Kind != CheckpointKindPrompt {
		return nil, nil, "", false, fmt.Errorf("fast-forward target %q is not a later prompt", id)
	}
	t.position = idx
	t.version++
	target := t.entries[idx]
	return cloneBytes(target.History), cloneBytes(target.Transcript), target.Prompt, false, nil
}

// PreviewTranscript returns the pre-rewind head transcript when rewound so
// users can inspect context before and after any prompt in the full timeline.
func (t *Timeline) PreviewTranscript(currentTranscript []byte) []byte {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.position < len(t.entries) && len(t.headTranscript) > 0 {
		return cloneBytes(t.headTranscript)
	}
	return cloneBytes(currentTranscript)
}

type persistedTimeline struct {
	Version int             `json:"version"`
	NextSeq int             `json:"next_seq"`
	Entries []TimelineEntry `json:"entries"`
}

// EncodePersisted encodes only the active checkpoints up to Position (the
// uncommitted forward tail is in-memory only).
func (t *Timeline) EncodePersisted() ([]byte, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	active := make([]TimelineEntry, t.position)
	for i := 0; i < t.position; i++ {
		e := t.entries[i]
		e.History = cloneBytes(e.History)
		e.Transcript = cloneBytes(e.Transcript)
		active[i] = e
	}
	return json.Marshal(persistedTimeline{
		Version: 1,
		NextSeq: t.nextSeq,
		Entries: active,
	})
}

func DecodeTimeline(data []byte) (*Timeline, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return NewTimeline(), nil
	}
	var persisted persistedTimeline
	if err := json.Unmarshal(data, &persisted); err != nil {
		return nil, fmt.Errorf("decode timeline checkpoints: %w", err)
	}
	nextSeq := persisted.NextSeq
	if nextSeq < len(persisted.Entries) {
		nextSeq = len(persisted.Entries)
	}
	return &Timeline{
		entries:  persisted.Entries,
		position: len(persisted.Entries),
		nextSeq:  nextSeq,
	}, nil
}

func (t *Timeline) indexOfLocked(id string) int {
	for i, e := range t.entries {
		if e.ID == id {
			return i
		}
	}
	return -1
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte(nil), b...)
}
