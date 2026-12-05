package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/session"
)

func TestRewindPickerNavigationDividersPreviewAndConfirm(t *testing.T) {
	entries := []RewindPickerEntry{
		{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "first prompt\nwith second line", TurnID: "t1", ItemID: "user:t1"},
		{ID: "compact-1", Kind: session.CheckpointKindCompaction},
		{ID: "cp-2", Kind: session.CheckpointKindPrompt, Prompt: "second prompt", TurnID: "t2", ItemID: "user:t2"},
		{ID: "cp-3", Kind: session.CheckpointKindPrompt, Prompt: strings.Repeat("longword ", 20), TurnID: "t3", ItemID: "user:t3"},
	}

	// Rewind mode at Head (position == 4): cursor starts at bottom-most selectable prompt (cp-3).
	m := NewRewindPickerModel(RewindModeRewind, entries, 4, false)
	m.SetSize(80, 24)

	hl, ok := m.HighlightedEntry()
	if !ok || hl.ID != "cp-3" {
		t.Fatalf("initial highlighted = %+v (ok=%t), want cp-3", hl, ok)
	}
	view := m.View()
	if !strings.Contains(view, "Conversation compacted") {
		t.Fatalf("picker view missing compaction divider:\n%s", view)
	}
	if !strings.Contains(view, "current") {
		t.Fatalf("picker view missing current position marker:\n%s", view)
	}
	// Multi-line prompt should be shortened/collapsed onto one line.
	if strings.Contains(view, "first prompt\nwith second line") {
		t.Fatalf("picker view must collapse newlines in prompt summary:\n%s", view)
	}

	// Move up to cp-2, then up again -> must skip compaction divider and land on cp-1.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if hl, _ = m.HighlightedEntry(); hl.ID != "cp-2" {
		t.Fatalf("after 1st up = %+v, want cp-2", hl)
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if hl, _ = m.HighlightedEntry(); hl.ID != "cp-1" {
		t.Fatalf("after 2nd up (skipping divider) = %+v, want cp-1", hl)
	}

	// Space triggers preview request for cp-1.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if cmd == nil {
		t.Fatal("Space did not return preview command")
	}
	prevMsg, ok := cmd().(RewindPreviewRequestMsg)
	if !ok || prevMsg.Entry.ID != "cp-1" {
		t.Fatalf("preview msg = %#v, want cp-1", prevMsg)
	}

	// Enter triggers confirm for cp-1.
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter did not return confirm command")
	}
	confirmMsg, ok := cmd().(RewindConfirmMsg)
	if !ok || confirmMsg.TargetID != "cp-1" || confirmMsg.Mode != RewindModeRewind {
		t.Fatalf("confirm msg = %#v, want cp-1 / rewind", confirmMsg)
	}

	// Esc triggers cancel.
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("Esc did not return cancel command")
	}
	if _, ok := cmd().(RewindCancelMsg); !ok {
		t.Fatalf("Esc cmd did not return RewindCancelMsg")
	}
}

func TestFastForwardPickerHighlightsCurrentAndTargetsForwardAndHead(t *testing.T) {
	entries := []RewindPickerEntry{
		{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "one", TurnID: "t1", ItemID: "user:t1"},
		{ID: "compact-1", Kind: session.CheckpointKindCompaction},
		{ID: "cp-2", Kind: session.CheckpointKindPrompt, Prompt: "two", TurnID: "t2", ItemID: "user:t2"},
		{ID: "cp-3", Kind: session.CheckpointKindPrompt, Prompt: "three", TurnID: "t3", ItemID: "user:t3"},
	}

	// Rewound to before cp-1 (position == 0, hasForward == true).
	m := NewRewindPickerModel(RewindModeFastForward, entries, 0, true)
	m.SetSize(80, 24)

	// Initial cursor should be on first selectable forward item (cp-2, skipping divider).
	hl, ok := m.HighlightedEntry()
	if !ok || hl.ID != "cp-2" {
		t.Fatalf("initial fast-forward highlighted = %+v (ok=%t), want cp-2", hl, ok)
	}
	view := m.View()
	if !strings.Contains(view, "Latest") || !strings.Contains(view, "current") {
		t.Fatalf("fast-forward view missing Latest or current marker:\n%s", view)
	}

	// Move down to cp-3, then down to Head ("head").
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if hl, _ = m.HighlightedEntry(); hl.ID != "cp-3" {
		t.Fatalf("after 1st down = %+v, want cp-3", hl)
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if hl, _ = m.HighlightedEntry(); hl.ID != session.RewindHeadTargetID {
		t.Fatalf("after 2nd down = %+v, want head", hl)
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	confirmMsg, ok := cmd().(RewindConfirmMsg)
	if !ok || confirmMsg.TargetID != session.RewindHeadTargetID || confirmMsg.Mode != RewindModeFastForward {
		t.Fatalf("confirm msg = %#v, want head / fast-forward", confirmMsg)
	}
}
