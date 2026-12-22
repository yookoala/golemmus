package tui

import (
	"path/filepath"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestSessionDraftSwitchSubmitAndRestartPersistence(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "session_drafts.json")
	store := NewFileDraftStore(storePath)

	m := NewBasicStateModel()
	m.DraftStore = store
	m.SessionID = "sess-a"
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// Type a multiline draft in Session A and move cursor to line 0, col 3.
	m.SetInput("alpha\nbeta")
	m.InputBox.SetCursorPos(0, 3)
	m.saveCurrentSessionDraft()

	// Switch to Session B -> Session A draft is saved, Session B starts empty.
	_, err := m.applyAttachedSession(wire.SessionsAttachResult{SessionID: "sess-b", Role: "controller"}, wire.Window{}, false, component.SessionBrowserRow{ID: "sess-b"})
	if err != nil {
		t.Fatalf("attach sess-b err = %v", err)
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("sess-b draft = %q, want empty", m.InputBox.Value())
	}

	// Type a draft in Session B.
	m.SetInput("draft in B")

	// Switch back to Session A -> restores Session A's draft and exact cursor position.
	_, err = m.applyAttachedSession(wire.SessionsAttachResult{SessionID: "sess-a", Role: "controller"}, wire.Window{}, false, component.SessionBrowserRow{ID: "sess-a"})
	if err != nil {
		t.Fatalf("attach sess-a err = %v", err)
	}
	if m.InputBox.Value() != "alpha\nbeta" {
		t.Fatalf("restored sess-a draft = %q, want %q", m.InputBox.Value(), "alpha\nbeta")
	}
	if line, col := m.InputBox.CursorPos(); line != 0 || col != 3 {
		t.Fatalf("restored sess-a cursor = (%d,%d), want (0,3)", line, col)
	}

	// Submitting in Session A clears only Session A's draft, leaving Session B intact.
	m.Agent = &browserFlowTestClient{}
	updated, _ = m.Update(component.InputSubmitMsg{Value: "alpha\nbeta"})
	m = updated.(BasicStateModel)
	if m.InputBox.Value() != "" {
		t.Fatalf("after submit, InputBox = %q, want empty", m.InputBox.Value())
	}
	persisted, err := store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll err = %v", err)
	}
	if _, exists := persisted["sess-a"]; exists {
		t.Fatalf("expected sess-a draft to be cleared on submit")
	}
	if persisted["sess-b"].Text != "draft in B" {
		t.Fatalf("expected sess-b draft to remain persisted, got %+v", persisted["sess-b"])
	}

	// Simulated TUI restart: brand new BasicStateModel pointed at the same FileDraftStore
	// restores Session B's persisted draft when attaching to Session B.
	m2 := NewBasicStateModel()
	m2.DraftStore = NewFileDraftStore(storePath)
	updated, _ = m2.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m2 = updated.(BasicStateModel)
	_, err = m2.applyAttachedSession(wire.SessionsAttachResult{SessionID: "sess-b", Role: "controller"}, wire.Window{}, false, component.SessionBrowserRow{ID: "sess-b"})
	if err != nil {
		t.Fatalf("restart attach sess-b err = %v", err)
	}
	if m2.InputBox.Value() != "draft in B" {
		t.Fatalf("restarted TUI sess-b draft = %q, want %q", m2.InputBox.Value(), "draft in B")
	}
}

func TestSessionDraftDoesNotClobberCLIPromptOnStartup(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "session_drafts.json")
	store := NewFileDraftStore(storePath)
	if err := store.Save("sess-cli", SessionDraft{Text: "old saved draft"}); err != nil {
		t.Fatalf("Save err = %v", err)
	}

	m := NewBasicStateModel()
	m.DraftStore = store
	m.InitialMessage = "from cli --prompt"
	_, err := m.applyAttachedSession(wire.SessionsAttachResult{SessionID: "sess-cli", Role: "controller"}, wire.Window{}, false, component.SessionBrowserRow{ID: "sess-cli"})
	if err != nil {
		t.Fatalf("attach err = %v", err)
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("expected saved draft not to clobber CLI --prompt startup, got %q", m.InputBox.Value())
	}
}
