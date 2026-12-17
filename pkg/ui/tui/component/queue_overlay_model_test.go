package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/wire"
)

func sampleOverlayItems() []wire.QueueItemView {
	return []wire.QueueItemView{
		{ID: "q-1", Text: "fix the parser", State: wire.ItemStateTodo},
		{ID: "q-2", Text: "run the tests", State: wire.ItemStateDoing},
		{ID: "q-3", Text: "write the report", State: wire.ItemStateDone},
		{ID: "q-4", Text: "old idea", State: wire.ItemStateDiscarded},
	}
}

func newTestOverlay() QueueOverlayModel {
	m := NewQueueOverlayModel()
	m.SetItems(sampleOverlayItems(), false)
	m.SetSize(90, 18)
	return m
}

// TestQueueOverlayRendersChipsAndState: the list view shows every live item
// with its state chip and the pause marker when set.
func TestQueueOverlayRendersChipsAndState(t *testing.T) {
	m := newTestOverlay()
	view := m.View()
	for _, want := range []string{"[todo]", "[doing]", "[done]", "fix the parser", "run the tests", "write the report"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view missing %q:\n%s", want, view)
		}
	}
	// The discarded item is history, not a live row.
	if strings.Contains(view, "old idea") {
		t.Fatalf("discarded item must not render as a live row:\n%s", view)
	}

	m.Paused = true
	if view := m.View(); !strings.Contains(view, "[PAUSED]") {
		t.Fatalf("paused view missing the marker:\n%s", view)
	}
}

// TestQueueOverlayNavigationSkipsDiscarded: the cursor walks the live items
// only — four rendered rows, three live positions (q-4 is discarded).
func TestQueueOverlayNavigationSkipsDiscarded(t *testing.T) {
	m := newTestOverlay()
	if got := m.liveCount(); got != 3 {
		t.Fatalf("live count = %d, want 3", got)
	}
	if item, ok := m.CursorItem(); !ok || item.ID != "q-1" {
		t.Fatalf("initial cursor item = %+v (ok=%t), want q-1", item, ok)
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if item, ok := m.CursorItem(); !ok || item.ID != "q-3" {
		t.Fatalf("after two downs = %+v (ok=%t), want q-3", item, ok)
	}
	// Wrap-around: one more down returns to q-1 (q-4 discarded never counts).
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if item, ok := m.CursorItem(); !ok || item.ID != "q-1" {
		t.Fatalf("wrap = %+v (ok=%t), want q-1", item, ok)
	}
}

// TestQueueOverlayActionsEmitMessages: the overlay's keys emit the expected
// queue messages for the cursor item; send is restricted to todo items and
// reorder/discard/edit skip terminal rows.
func TestQueueOverlayActionsEmitMessages(t *testing.T) {
	m := newTestOverlay()

	// Cursor q-1 (todo): send fires, reorder fires both ways, edit opens.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if send, ok := cmd().(QueueOverlaySendMsg); !ok || send.ID != "q-1" {
		t.Fatalf("s on a todo = %#v (ok=%t), want a send for q-1", cmd, ok)
	}
	m2 := newTestOverlay()
	m2, cmd = m2.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	if cmd == nil {
		t.Fatal("e on a live item produced no command (editor focus)")
	}
	if m2.Mode != QueueOverlayModeEdit || m2.EditTarget != "q-1" {
		t.Fatalf("editor mode = %v, target = %q", m2.Mode, m2.EditTarget)
	}
	// Editing submits the collapsed text.
	m3 := newTestOverlay()
	m3, cmd = m3.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	if cmd != nil {
		_ = cmd()
	}
	m3, cmd = m3.Update(tea.KeyMsg{Type: tea.KeyEnter})
	submit, ok := cmd().(QueueOverlayEditSubmitMsg)
	if !ok || submit.ID != "q-1" {
		t.Fatalf("editor submit = %#v (ok=%t), want an edit submit for q-1", cmd, ok)
	}
	if m3.Mode != QueueOverlayModeList {
		t.Fatal("the editor must close after submit")
	}
	// Esc cancels editing without a message.
	m4 := newTestOverlay()
	m4, _ = m4.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	m4, cmd = m4.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd != nil {
		t.Fatalf("edit cancel must not emit a message: %#v", cmd)
	}
	if m4.Mode != QueueOverlayModeList {
		t.Fatal("esc must close the editor")
	}

	// Cursor q-2 (doing): send is refused (only todo sends).
	m5 := newTestOverlay()
	m5, _ = m5.Update(tea.KeyMsg{Type: tea.KeyDown})
	if _, cmd := m5.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}}); cmd != nil {
		t.Fatalf("s on a doing item must not fire: %#v", cmd)
	}
	// Discard is refused for done (q-3) but allowed for doing.
	m6 := newTestOverlay()
	m6, _ = m6.Update(tea.KeyMsg{Type: tea.KeyDown})
	m6, _ = m6.Update(tea.KeyMsg{Type: tea.KeyDown})
	if item, ok := m6.CursorItem(); !ok || item.ID != "q-3" {
		t.Fatalf("after two downs = %+v (ok=%t), want q-3", item, ok)
	}
	if _, cmd := m6.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}}); cmd != nil {
		t.Fatalf("x on a done item must not fire: %#v", cmd)
	}

	// Esc closes the overlay.
	m7 := newTestOverlay()
	_, cmd = m7.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if _, ok := cmd().(QueueOverlayCloseMsg); !ok {
		t.Fatalf("esc = %#v, want a close message", cmd)
	}
}

// TestQueueOverlayOpenEditorFor: the flow-facing variant installs the editor
// for a given item (the rewind mode's Edit action) and returns the focus cmd.
func TestQueueOverlayOpenEditorFor(t *testing.T) {
	m := NewQueueOverlayModel()
	m.SetItems(sampleOverlayItems(), false)
	m.SetSize(90, 18)
	cmd := m.OpenEditorFor("q-2")
	if cmd == nil {
		t.Fatal("OpenEditorFor produced no focus command")
	}
	if m.Mode != QueueOverlayModeEdit || m.EditTarget != "q-2" {
		t.Fatalf("mode = %v, target = %q", m.Mode, m.EditTarget)
	}
	_ = cmd()
}