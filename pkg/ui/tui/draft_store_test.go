package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileDraftStoreRoundTripAtomicDeleteCapAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "session_drafts.json")
	store := NewFileDraftStore(path)

	// Missing file loads empty without error.
	got, err := store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll missing file err = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("LoadAll missing file = %v, want empty", got)
	}

	// Save & round-trip with cursor position and 0600 permissions.
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	want := SessionDraft{Text: "line1\nline2", CursorLine: 1, CursorCol: 3, UpdatedAt: t0}
	if err := store.Save("sess-a", want); err != nil {
		t.Fatalf("Save err = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat drafts file err = %v", err)
	}
	if perms := info.Mode().Perm(); perms != 0o600 {
		t.Fatalf("drafts file perms = %o, want 0600", perms)
	}
	got, err = store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll err = %v", err)
	}
	if got["sess-a"].Text != want.Text || got["sess-a"].CursorLine != 1 || got["sess-a"].CursorCol != 3 {
		t.Fatalf("loaded draft = %+v, want %+v", got["sess-a"], want)
	}

	// Saving empty text prunes the entry.
	if err := store.Save("sess-a", SessionDraft{Text: ""}); err != nil {
		t.Fatalf("Save empty err = %v", err)
	}
	got, err = store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after empty save err = %v", err)
	}
	if _, exists := got["sess-a"]; exists {
		t.Fatalf("expected sess-a to be deleted on empty save")
	}

	// Explicit Delete removes an entry.
	if err := store.Save("sess-b", SessionDraft{Text: "keep", UpdatedAt: t0}); err != nil {
		t.Fatalf("Save sess-b err = %v", err)
	}
	if err := store.Delete("sess-b"); err != nil {
		t.Fatalf("Delete sess-b err = %v", err)
	}
	got, _ = store.LoadAll()
	if len(got) != 0 {
		t.Fatalf("expected empty after delete, got %v", got)
	}

	// 200-entry LRU cap retains the most recently updated sessions.
	for i := 0; i < 210; i++ {
		id := fmt.Sprintf("sess-%03d", i)
		err := store.Save(id, SessionDraft{
			Text:      "draft " + id,
			UpdatedAt: t0.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("Save %s err = %v", id, err)
		}
	}
	got, err = store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after cap err = %v", err)
	}
	if len(got) != maxPersistedDrafts {
		t.Fatalf("len(drafts) = %d, want %d", len(got), maxPersistedDrafts)
	}
	if _, exists := got["sess-000"]; exists {
		t.Fatalf("expected oldest session sess-000 to be evicted")
	}
	if _, exists := got["sess-209"]; !exists {
		t.Fatalf("expected newest session sess-209 to be retained")
	}

	// Corrupt JSON file is tolerated cleanly and overwritten on next Save.
	if err := os.WriteFile(path, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatalf("write corrupt file err = %v", err)
	}
	got, err = store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll corrupt file err = %v, want nil", err)
	}
	if len(got) != 0 {
		t.Fatalf("LoadAll corrupt file = %v, want empty", got)
	}
	if err := store.Save("sess-recovered", SessionDraft{Text: "fresh", UpdatedAt: t0}); err != nil {
		t.Fatalf("Save after corrupt err = %v", err)
	}
	got, err = store.LoadAll()
	if err != nil || got["sess-recovered"].Text != "fresh" {
		t.Fatalf("recovery failed: got=%v err=%v", got, err)
	}
}
