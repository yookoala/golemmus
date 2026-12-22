package tui

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestResolveEditorCommand(t *testing.T) {
	tests := []struct {
		name     string
		visual   string
		editor   string
		wantName string
		wantArgs []string
	}{
		{
			name:     "fallback to vi",
			wantName: "vi",
		},
		{
			name:     "prefers VISUAL over EDITOR",
			visual:   "code --wait --reuse-window",
			editor:   "nano",
			wantName: "code",
			wantArgs: []string{"--wait", "--reuse-window"},
		},
		{
			name:     "uses EDITOR when VISUAL empty",
			editor:   "nvim -u NONE",
			wantName: "nvim",
			wantArgs: []string{"-u", "NONE"},
		},
		{
			name:     "handles quoted path with spaces",
			visual:   `"/Applications/Visual Studio Code.app/code" --wait`,
			wantName: "/Applications/Visual Studio Code.app/code",
			wantArgs: []string{"--wait"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotArgs := resolveEditorCommand(tc.visual, tc.editor)
			if gotName != tc.wantName {
				t.Fatalf("name = %q, want %q", gotName, tc.wantName)
			}
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("args = %#v, want %#v", gotArgs, tc.wantArgs)
			}
		})
	}
}

func TestNormalizeExternalEditorContent(t *testing.T) {
	if got := normalizeExternalEditorContent("hello\n"); got != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}
	if got := normalizeExternalEditorContent("line1\r\nline2\r\n"); got != "line1\nline2" {
		t.Fatalf("got %q, want %q", got, "line1\nline2")
	}
	if got := normalizeExternalEditorContent("line1\nline2\n\n"); got != "line1\nline2\n" {
		t.Fatalf("got %q, want %q", got, "line1\nline2\n")
	}
}

func TestExternalEditorResultUndoableAndErrorPreservesDraft(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "drafts.json")
	m := NewBasicStateModel()
	m.DraftStore = NewFileDraftStore(storePath)
	m.SessionID = "sess-editor"
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	m.SetInput("original draft")

	// Error preserves draft and sets non-fatal status.
	updated, _ = m.Update(externalEditorResultMsg{Err: errors.New("editor exited 1")})
	m = updated.(BasicStateModel)
	if m.InputBox.Value() != "original draft" {
		t.Fatalf("draft lost on editor error: got %q", m.InputBox.Value())
	}
	if m.StatusText != "Editor failed" || m.APIStatusText != "editor exited 1" {
		t.Fatalf("unexpected status on editor error: status=%q api=%q", m.StatusText, m.APIStatusText)
	}

	// Success replaces draft, persists it, and is undoable via Ctrl+Z.
	updated, _ = m.Update(externalEditorResultMsg{Content: "edited in vim\nsecond line"})
	m = updated.(BasicStateModel)
	if m.InputBox.Value() != "edited in vim\nsecond line" || m.PromptDraft != "edited in vim\nsecond line" {
		t.Fatalf("draft not updated from editor: box=%q prompt=%q", m.InputBox.Value(), m.PromptDraft)
	}
	loaded, err := m.DraftStore.LoadAll()
	if err != nil || loaded["sess-editor"].Text != "edited in vim\nsecond line" {
		t.Fatalf("edited draft not persisted: loaded=%v err=%v", loaded, err)
	}

	// Ctrl+Z restores the pre-editor draft.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlZ})
	m = updated.(BasicStateModel)
	if m.InputBox.Value() != "original draft" {
		t.Fatalf("ctrl+z did not restore pre-editor draft: got %q", m.InputBox.Value())
	}
}

func TestCtrlCClearsInputIdleAndStreamingWithUndoRecovery(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "drafts.json")
	m := NewBasicStateModel()
	m.DraftStore = NewFileDraftStore(storePath)
	m.SessionID = "sess-ctrlc"
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// 1. Idle + non-empty input: Ctrl+C clears input without arming quit; Ctrl+Z restores it.
	m.SetInput("unsent draft")
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if cmd != nil {
		t.Fatalf("ctrl+c on non-empty input should not arm quit timer or quit")
	}
	if m.InputBox.Value() != "" || m.PromptDraft != "" {
		t.Fatalf("ctrl+c did not clear input: box=%q draft=%q", m.InputBox.Value(), m.PromptDraft)
	}
	if m.quitConfirmShortcut != "" {
		t.Fatalf("ctrl+c on non-empty input armed quit confirm: %q", m.quitConfirmShortcut)
	}

	// Undo restores cleared draft.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlZ})
	m = updated.(BasicStateModel)
	if m.InputBox.Value() != "unsent draft" {
		t.Fatalf("ctrl+z did not recover ctrl+c cleared draft: got %q", m.InputBox.Value())
	}

	// 2. Streaming (Receiving == true) + non-empty input: Ctrl+C clears input WITHOUT cancelling turn.
	m.Receiving = true
	m.CancelRequested = false
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if cmd != nil {
		t.Fatalf("ctrl+c on non-empty input while streaming should not cancel turn")
	}
	if m.CancelRequested {
		t.Fatalf("ctrl+c on non-empty input while streaming unexpectedly requested cancellation")
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("ctrl+c while streaming did not clear input: %q", m.InputBox.Value())
	}

	// 3. Streaming + EMPTY input: Ctrl+C requests turn cancellation.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.CancelRequested {
		t.Fatalf("ctrl+c on empty input while streaming should request cancellation")
	}

	// 4. Idle + EMPTY input: double Ctrl+C quits.
	m.Receiving = false
	m.CancelRequested = false
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if m.quitConfirmShortcut != "Ctrl+C" {
		t.Fatalf("1st ctrl+c on empty idle input should arm quit confirm, got %q", m.quitConfirmShortcut)
	}
	_, quitCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if quitCmd == nil {
		t.Fatalf("2nd ctrl+c on empty idle input should return tea.Quit")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("2nd ctrl+c cmd did not produce tea.QuitMsg")
	}
}
