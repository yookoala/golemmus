package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestPromptStoreRecordReturnsStoredEntry(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	entry, err := NewPromptStore(database).Record(context.Background(), "  multiline\nprompt  ")
	if err != nil {
		t.Fatalf("record prompt: %v", err)
	}
	if entry.ID == 0 {
		t.Fatalf("recorded entry has no identity: %+v", entry)
	}
	if entry.Content != "  multiline\nprompt  " {
		t.Errorf("recorded content = %q, want the exact submitted text", entry.Content)
	}
	if entry.CreatedAt.IsZero() {
		t.Errorf("recorded entry has no creation time: %+v", entry)
	}

	stored, err := NewPromptStore(database).List(context.Background())
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	if len(stored) != 1 || stored[0].ID != entry.ID || stored[0].Content != entry.Content {
		t.Fatalf("listed entry does not match the recorded entry: %#v", stored)
	}
	if drift := stored[0].CreatedAt.Sub(entry.CreatedAt); drift > time.Millisecond || drift < -time.Millisecond {
		t.Fatalf("listed creation time %v drifted from recorded %v", stored[0].CreatedAt, entry.CreatedAt)
	}
}

func TestPromptStoreDuplicateContentGetsIndependentIDs(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	store := NewPromptStore(database)

	first, err := store.Record(context.Background(), "same prompt")
	if err != nil {
		t.Fatalf("record first prompt: %v", err)
	}
	second, err := store.Record(context.Background(), "same prompt")
	if err != nil {
		t.Fatalf("record second prompt: %v", err)
	}
	if first.ID == second.ID {
		t.Fatalf("duplicate content shares identity %d", first.ID)
	}

	stored, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	if len(stored) != 2 || stored[0].ID != second.ID || stored[1].ID != first.ID {
		t.Fatalf("duplicate prompts are not independently ordered: %#v", stored)
	}
}

func TestPromptStoreHonorsContextCancellation(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	store := NewPromptStore(database)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := store.Record(ctx, "canceled write"); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("record with canceled context = %v, want a context.Canceled error", err)
	}
	if _, err := store.List(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("list with canceled context = %v, want a context.Canceled error", err)
	}
}
