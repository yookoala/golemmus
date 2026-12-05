package session

import (
	"bytes"
	"testing"
)

func TestTimelineRewindFastForwardAndCommitDiscard(t *testing.T) {
	tl := NewTimeline()

	id1 := tl.RecordPrompt("turn-1", "first prompt", []byte("h0"), []byte("t0"))
	id2 := tl.RecordPrompt("turn-2", "second prompt", []byte("h1"), []byte("t1"))
	compactID := tl.RecordCompaction()
	id3 := tl.RecordPrompt("turn-3", "third prompt", []byte("h2-compacted"), []byte("t2-compacted"))

	entries, pos, hasForward := tl.Entries()
	if len(entries) != 4 || pos != 4 || hasForward {
		t.Fatalf("Entries() = len:%d pos:%d hasForward:%t, want 4/4/false", len(entries), pos, hasForward)
	}
	if entries[2].ID != compactID || entries[2].Kind != CheckpointKindCompaction {
		t.Fatalf("entries[2] = %+v, want compaction divider", entries[2])
	}
	if tl.CanRewindTo(compactID) {
		t.Fatal("compaction divider must not be rewindable")
	}

	// Rewind past compaction to prompt 1.
	target, err := tl.RewindTo(id1, []byte("h3-head"), []byte("t3-head"))
	if err != nil {
		t.Fatalf("RewindTo(id1) failed: %v", err)
	}
	if target.Prompt != "first prompt" || !bytes.Equal(target.History, []byte("h0")) || !bytes.Equal(target.Transcript, []byte("t0")) {
		t.Fatalf("RewindTo(id1) = %+v", target)
	}
	_, pos, hasForward = tl.Entries()
	if pos != 0 || !hasForward {
		t.Fatalf("after rewind to id1: pos=%d hasForward=%t, want 0/true", pos, hasForward)
	}
	if tl.CanRewindTo(id1) {
		t.Fatal("cannot rewind to current position id1")
	}
	if !tl.CanFastForwardTo(id2) || !tl.CanFastForwardTo(id3) || !tl.CanFastForwardTo(RewindHeadTargetID) {
		t.Fatal("expected id2, id3, and head to be fast-forward targets")
	}
	if tl.CanFastForwardTo(compactID) {
		t.Fatal("compaction divider must not be fast-forwardable")
	}

	// Fast-forward past compaction to prompt 3.
	h, tr, prompt, isHead, err := tl.FastForwardTo(id3)
	if err != nil {
		t.Fatalf("FastForwardTo(id3) failed: %v", err)
	}
	if isHead || prompt != "third prompt" || !bytes.Equal(h, []byte("h2-compacted")) || !bytes.Equal(tr, []byte("t2-compacted")) {
		t.Fatalf("FastForwardTo(id3) = h:%q tr:%q prompt:%q isHead:%t", h, tr, prompt, isHead)
	}

	// Fast-forward to Head (latest before rewind).
	h, tr, prompt, isHead, err = tl.FastForwardTo(RewindHeadTargetID)
	if err != nil {
		t.Fatalf("FastForwardTo(head) failed: %v", err)
	}
	if !isHead || prompt != "" || !bytes.Equal(h, []byte("h3-head")) || !bytes.Equal(tr, []byte("t3-head")) {
		t.Fatalf("FastForwardTo(head) = h:%q tr:%q prompt:%q isHead:%t", h, tr, prompt, isHead)
	}
	_, pos, hasForward = tl.Entries()
	if pos != 4 || hasForward {
		t.Fatalf("after fast-forward to head: pos=%d hasForward=%t, want 4/false", pos, hasForward)
	}

	// Rewind to prompt 2, then commit a new prompt 4 -> forward tail (prompt 2, compaction, prompt 3, head) is permanently discarded.
	if _, err := tl.RewindTo(id2, []byte("h3-head"), []byte("t3-head")); err != nil {
		t.Fatalf("RewindTo(id2) failed: %v", err)
	}
	id4 := tl.RecordPrompt("turn-4", "replacement prompt", []byte("h1"), []byte("t1"))
	entries, pos, hasForward = tl.Entries()
	if len(entries) != 2 || pos != 2 || hasForward {
		t.Fatalf("after commit from rewound state: len=%d pos=%d hasForward=%t, want 2/2/false", len(entries), pos, hasForward)
	}
	if entries[0].ID != id1 || entries[1].ID != id4 || entries[1].Prompt != "replacement prompt" {
		t.Fatalf("entries after commit = %+v", entries)
	}
}

func TestTimelineEncodeDecodePersistedAndLegacyEmpty(t *testing.T) {
	for _, raw := range [][]byte{nil, {}, []byte("   ")} {
		tl, err := DecodeTimeline(raw)
		if err != nil {
			t.Fatalf("DecodeTimeline(%q) failed: %v", raw, err)
		}
		entries, pos, hasForward := tl.Entries()
		if len(entries) != 0 || pos != 0 || hasForward {
			t.Fatalf("empty DecodeTimeline = len:%d pos:%d hasForward:%t", len(entries), pos, hasForward)
		}
	}

	tl := NewTimeline()
	tl.RecordPrompt("turn-1", "one", []byte("h0"), []byte("t0"))
	id2 := tl.RecordPrompt("turn-2", "two", []byte("h1"), []byte("t1"))
	if _, err := tl.RewindTo(id2, []byte("h2"), []byte("t2")); err != nil {
		t.Fatal(err)
	}

	encoded, err := tl.EncodePersisted()
	if err != nil {
		t.Fatalf("EncodePersisted failed: %v", err)
	}
	restored, err := DecodeTimeline(encoded)
	if err != nil {
		t.Fatalf("DecodeTimeline failed: %v", err)
	}
	entries, pos, hasForward := restored.Entries()
	if len(entries) != 1 || pos != 1 || hasForward || entries[0].Prompt != "one" {
		t.Fatalf("restored = entries:%+v pos:%d hasForward:%t, want 1 active entry 'one'", entries, pos, hasForward)
	}
}

func TestTimelinePreviewTranscriptUsesHeadWhenRewound(t *testing.T) {
	tl := NewTimeline()
	id1 := tl.RecordPrompt("turn-1", "one", []byte("h0"), []byte("t0"))
	if got := tl.PreviewTranscript([]byte("live")); !bytes.Equal(got, []byte("live")) {
		t.Fatalf("PreviewTranscript at head = %q, want live", got)
	}
	if _, err := tl.RewindTo(id1, []byte("h-head"), []byte("t-head")); err != nil {
		t.Fatal(err)
	}
	if got := tl.PreviewTranscript([]byte("t0")); !bytes.Equal(got, []byte("t-head")) {
		t.Fatalf("PreviewTranscript while rewound = %q, want t-head", got)
	}
}
