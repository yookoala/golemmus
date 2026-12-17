package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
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
// TestQueuedSectionIsRenderedButNotSelectable: plan §7/§9 — queued
// instructions render in a separate "queued" section. They are never rewind
// targets: Enter can never confirm one and space/v preview never fires for
// one. Plan §9 supersedes §7's "cursor can never rest on" wording: the
// queued rows ARE cursor-restable so the plan §9 Edit/Send actions
// (left/right) can target them, but they remain unselectable as rewind
// targets.
func TestQueuedSectionIsRenderedButNotSelectable(t *testing.T) {
	entries := []RewindPickerEntry{
		{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "first prompt", TurnID: "t1", ItemID: "user:t1"},
		{ID: "cp-2", Kind: session.CheckpointKindPrompt, Prompt: "second prompt", TurnID: "t2", ItemID: "user:t2"},
	}
	m := NewRewindPickerModel(RewindModeRewind, entries, 2, false)
	m.SetQueued([]RewindPickerEntry{
		{ID: "q-0", Kind: wire.RewindEntryKindQueued, Prompt: "queued instruction"},
		{ID: "q-1", Kind: wire.RewindEntryKindQueued, Prompt: "another queued instruction"},
	})
	m.SetSize(80, 24)

	view := m.View()
	if !strings.Contains(view, "Queued") {
		t.Fatalf("picker view missing the queued section header:\n%s", view)
	}
	if !strings.Contains(view, "queued instruction") {
		t.Fatalf("picker view missing queued item text:\n%s", view)
	}

	// Down from the initial cursor (cp-2, the last selectable from below)
	// lands on the first queued row — the §9 Edit/Send target — but the
	// queued row is not a rewind target: HighlightedEntry refuses it.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if hl, ok := m.HighlightedEntry(); ok {
		t.Fatalf("a queued row must never highlight as a rewind target: %+v", hl)
	}
	if m.rows[m.cursor].entry.ID != "q-0" {
		t.Fatalf("after down = %+v, want the cursor on queued row q-0", m.rows[m.cursor])
	}
	// Enter on a queued row must not confirm anything; the preview likewise.
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil {
		t.Fatalf("enter on a queued row must not fire a rewind command")
	}
	// Up walks back to the timeline (cp-2).
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if hl, ok := m.HighlightedEntry(); !ok || hl.ID != "cp-2" {
		t.Fatalf("after up = %+v (ok=%t), want cp-2", hl, ok)
	}

	// From a timeline row, down never lands on a queued row above cp-1:
	// queued rows sit after the timeline, and cp-2 is the last of them.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if hl, ok := m.HighlightedEntry(); !ok || hl.ID != "cp-1" {
		t.Fatalf("after up = %+v (ok=%t), want cp-1", hl, ok)
	}

	// Enter confirms a checkpoint target, never a queued item id.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	confirmMsg, ok := cmd().(RewindConfirmMsg)
	if !ok || confirmMsg.TargetID == "q-0" || confirmMsg.TargetID == "q-1" {
		t.Fatalf("confirm msg = %#v (ok=%t), must never confirm a queued item", confirmMsg, ok)
	}

	// Space preview likewise never fires for a queued row: left on a queued
	// row is the §9 edit action, never a preview.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if hl, ok := m.HighlightedEntry(); !ok || hl.ID == "q-0" || hl.ID == "q-1" {
		t.Fatalf("highlighted after space = %+v (ok=%t), queued rows must stay unselectable", hl, ok)
	}
}

// TestQueuedSectionEditSendActions: plan §9 — left on a queued row opens the
// /queue editor, right manually sends the item; both emit the entry, and
// neither is reachable from a timeline row.
func TestQueuedSectionEditSendActions(t *testing.T) {
	entries := []RewindPickerEntry{
		{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "first prompt", TurnID: "t1", ItemID: "user:t1"},
	}
	m := NewRewindPickerModel(RewindModeRewind, entries, 1, false)
	m.SetQueued([]RewindPickerEntry{
		{ID: "q-0", Kind: wire.RewindEntryKindQueued, Prompt: "queued instruction"},
	})
	m.SetSize(80, 24)

	// From cp-1 (the cursor start), down lands on the queued row.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	editMsg, ok := cmd().(RewindQueueEditMsg)
	if !ok || editMsg.Entry.ID != "q-0" {
		t.Fatalf("left on a queued row = %#v (ok=%t), want an edit action for q-0", cmd, ok)
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	sendMsg, ok := cmd().(RewindQueueSendMsg)
	if !ok || sendMsg.Entry.ID != "q-0" {
		t.Fatalf("right on a queued row = %#v (ok=%t), want a send action for q-0", cmd, ok)
	}

	// Back on a timeline row, left/right are inert (no queued action).
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if cmd := m.keyCmd(t, tea.KeyLeft); cmd != nil {
		t.Fatalf("left on a timeline row must not fire a queue action: %#v", cmd)
	}
	if cmd := m.keyCmd(t, tea.KeyRight); cmd != nil {
		t.Fatalf("right on a timeline row must not fire a queue action: %#v", cmd)
	}
}

func (m RewindPickerModel) keyCmd(t *testing.T, keyType tea.KeyType) tea.Cmd {
	_, cmd := m.Update(tea.KeyMsg{Type: keyType})
	if cmd != nil {
		// Discard the produced command: the test only asserts none is fired.
		_ = cmd()
	}
	return cmd
}

// TestQueuedSectionFastForwardMode: the queued section renders identically in
// fast-forward mode and remains unselectable there too.
func TestQueuedSectionFastForwardMode(t *testing.T) {
	entries := []RewindPickerEntry{
		{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "one", TurnID: "t1", ItemID: "user:t1"},
		{ID: "cp-2", Kind: session.CheckpointKindPrompt, Prompt: "two", TurnID: "t2", ItemID: "user:t2"},
	}
	m := NewRewindPickerModel(RewindModeFastForward, entries, 0, true)
	m.SetQueued([]RewindPickerEntry{{ID: "q-0", Kind: wire.RewindEntryKindQueued, Prompt: "queued"}})
	m.SetSize(80, 24)

	if !strings.Contains(m.View(), "Queued") {
		t.Fatalf("fast-forward view missing the queued section:\n%s", m.View())
	}
	// Walk the whole list downward; no row ever highlights a queued entry.
	for i := 0; i < len(m.rows)+2; i++ {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
		if hl, ok := m.HighlightedEntry(); ok && (hl.ID == "q-0" || hl.Kind == wire.RewindEntryKindQueued) {
			t.Fatalf("cursor landed on queued row %+v", hl)
		}
	}
}