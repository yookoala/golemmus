package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type spyRenameClient struct {
	calls []string
}

func (s *spyRenameClient) Send(*agent.Request) error { return nil }
func (s *spyRenameClient) Subscribe() (<-chan *agent.Event, func()) {
	ch := make(chan *agent.Event)
	return ch, func() {}
}
func (s *spyRenameClient) Terminate() {}

func (s *spyRenameClient) RenameSession(title string) (wire.SessionsRenameResult, error) {
	s.calls = append(s.calls, title)
	return wire.SessionsRenameResult{Title: title}, nil
}

func runBatchMsgs(m BasicStateModel, cmd tea.Cmd) BasicStateModel {
	if cmd == nil {
		return m
	}
	msg := cmd()
	switch v := msg.(type) {
	case tea.BatchMsg:
		for _, sub := range v {
			m = runBatchMsgs(m, sub)
		}
	case nil:
	default:
		if _, isQuit := v.(tea.QuitMsg); isQuit {
			return m
		}
		updated, next := m.Update(v)
		m = updated.(BasicStateModel)
		if _, isBlink := v.(tea.Msg); isBlink && next != nil {
			// Avoid recursing infinitely on cursor blink ticks.
			if _, ok := v.(sessionRenamedMsg); ok {
				return m
			}
		}
	}
	return m
}

func TestRenameFlow_InteractiveEditAndSubmit(t *testing.T) {
	client := &spyRenameClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.setSessionTitle("Initial Title")
	m.syncSessionTitle()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// 1. Bare /rename opens the inline prompt pre-filled with current title.
	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/rename"})
	m = updated.(BasicStateModel)
	if !m.RenamePromptVisible || m.Focus != FocusRenamePrompt {
		t.Fatalf("expected bare /rename to open prompt: visible=%v focus=%v", m.RenamePromptVisible, m.Focus)
	}
	if cmd == nil {
		t.Fatal("expected FocusCmd() blink command on open")
	}
	if m.RenamePrompt.Value() != "Initial Title" {
		t.Fatalf("prompt value = %q, want %q", m.RenamePrompt.Value(), "Initial Title")
	}
	if view := ansi.Strip(m.View()); !strings.Contains(view, "Rename session") || !strings.Contains(view, "Initial Title") {
		t.Fatalf("View() missing rename prompt content:\n%s", view)
	}

	// 2. Typing '?' inserts at cursor end instead of opening ShortcutHelp.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m = updated.(BasicStateModel)
	if m.ShortcutHelpVisible || !m.RenamePromptVisible {
		t.Fatalf("'?' must not open ShortcutHelp while rename prompt is open")
	}
	if m.RenamePrompt.Value() != "Initial Title?" {
		t.Fatalf("expected '?' to be typed at cursor end, got %q", m.RenamePrompt.Value())
	}

	// Global shortcuts (Ctrl+G, Ctrl+O, Ctrl+A) are blocked while rename prompt is open.
	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyCtrlG},
		{Type: tea.KeyCtrlO},
		{Type: tea.KeyCtrlA},
	} {
		u, _ := m.Update(key)
		m = u.(BasicStateModel)
		if !m.RenamePromptVisible || m.SessionBrowserVisible || m.ShortcutHelpVisible || m.BackgroundDrawerOpen {
			t.Fatalf("shortcut %q must be blocked while rename prompt is open", key.String())
		}
	}
	// Ctrl+A moved cursor to start inside textinput; jump back to end before Ctrl+U clear.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	m = updated.(BasicStateModel)

	// 3. Clear, type new title with extra spaces, and press Enter.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = updated.(BasicStateModel)
	for _, r := range "  Updated   Title  " {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(BasicStateModel)
	}
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("Enter returned nil cmd")
	}
	// Deliver RenamePromptSubmitMsg -> closes prompt & fires RenameSession RPC.
	updated, cmd = m.Update(cmd())
	m = updated.(BasicStateModel)
	if m.RenamePromptVisible || m.Focus != FocusInputBox {
		t.Fatalf("prompt did not close after submit: visible=%v focus=%v", m.RenamePromptVisible, m.Focus)
	}
	m = runBatchMsgs(m, cmd)

	if len(client.calls) != 1 || client.calls[0] != "Updated Title" {
		t.Fatalf("RenameSession calls = %v, want [%q]", client.calls, "Updated Title")
	}
	if m.SessionTitle != "Updated Title" || m.OutputBox.Title != "Updated Title" {
		t.Fatalf("title after rename = %q / %q, want %q", m.SessionTitle, m.OutputBox.Title, "Updated Title")
	}
}

func TestRenameFlow_LocalFallbackWithoutHubClient(t *testing.T) {
	m := NewBasicStateModel()
	m.setSessionTitle("Before")
	m.syncSessionTitle()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	updated, _ = m.Update(component.InputSubmitMsg{Value: "/rename"})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = updated.(BasicStateModel)
	for _, r := range "Local Title" {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(BasicStateModel)
	}
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)

	if m.RenamePromptVisible || m.Focus != FocusInputBox {
		t.Fatalf("prompt did not close: visible=%v focus=%v", m.RenamePromptVisible, m.Focus)
	}
	if m.SessionTitle != "Local Title" || m.OutputBox.Title != "Local Title" {
		t.Fatalf("local fallback title = %q / %q, want %q", m.SessionTitle, m.OutputBox.Title, "Local Title")
	}
}

func TestRenameFlow_UnchangedEmptyEscAndCtrlC(t *testing.T) {
	client := &spyRenameClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.setSessionTitle("Keep Me")
	m.syncSessionTitle()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// 1. Unchanged title Enter closes cleanly without calling RenameSession.
	updated, _ = m.Update(component.InputSubmitMsg{Value: "/rename"})
	m = updated.(BasicStateModel)
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("Enter on unchanged title returned nil cmd")
	}
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)
	if m.RenamePromptVisible || m.Focus != FocusInputBox {
		t.Fatalf("unchanged Enter did not close prompt: visible=%v focus=%v", m.RenamePromptVisible, m.Focus)
	}
	if len(client.calls) != 0 {
		t.Fatalf("expected 0 RenameSession calls on unchanged submit, got %v", client.calls)
	}

	// 2. Empty/whitespace Enter stays open with inline validation error.
	updated, _ = m.Update(component.InputSubmitMsg{Value: "/rename"})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("   ")})
	m = updated.(BasicStateModel)
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	if cmd != nil || !m.RenamePromptVisible || m.RenamePrompt.ErrorText == "" {
		t.Fatalf("empty submit should stay open with error: cmd=%v visible=%v err=%q", cmd != nil, m.RenamePromptVisible, m.RenamePrompt.ErrorText)
	}

	// 3. Esc closes without renaming and restores FocusInputBox.
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("Esc returned nil cmd")
	}
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)
	if m.RenamePromptVisible || m.Focus != FocusInputBox {
		t.Fatalf("Esc did not close prompt: visible=%v focus=%v", m.RenamePromptVisible, m.Focus)
	}
	if len(client.calls) != 0 || m.SessionTitle != "Keep Me" {
		t.Fatalf("Esc should not rename: calls=%v title=%q", client.calls, m.SessionTitle)
	}

	// 4. Ctrl+C closes prompt without quitting or renaming.
	updated, _ = m.Update(component.InputSubmitMsg{Value: "/rename"})
	m = updated.(BasicStateModel)
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Fatal("Ctrl+C in rename prompt must close prompt without quitting")
		}
	}
	if m.RenamePromptVisible || m.Focus != FocusInputBox {
		t.Fatalf("Ctrl+C did not close prompt: visible=%v focus=%v", m.RenamePromptVisible, m.Focus)
	}
	if len(client.calls) != 0 {
		t.Fatalf("Ctrl+C should not rename: calls=%v", client.calls)
	}
}

func TestRenameFlow_ViewerRejectedAndExplicitTitleStillImmediate(t *testing.T) {
	client := &spyRenameClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.setSessionTitle("Original")
	m.syncSessionTitle()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)

	// Explicit /rename <title> renames immediately without opening prompt.
	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/rename Explicit Title"})
	m = updated.(BasicStateModel)
	if m.RenamePromptVisible {
		t.Fatal("explicit /rename <title> must not open rename prompt")
	}
	m = runBatchMsgs(m, cmd)
	if m.SessionTitle != "Explicit Title" || len(client.calls) != 1 || client.calls[0] != "Explicit Title" {
		t.Fatalf("explicit rename failed: title=%q calls=%v", m.SessionTitle, client.calls)
	}

	// Viewer running bare /rename is rejected and does NOT open prompt.
	m.SessionRole = "viewer"
	updated, cmd = m.Update(component.InputSubmitMsg{Value: "/rename"})
	m = updated.(BasicStateModel)
	if m.RenamePromptVisible || m.Focus != FocusInputBox || cmd != nil {
		t.Fatalf("viewer bare /rename must not open prompt: visible=%v focus=%v cmd=%v", m.RenamePromptVisible, m.Focus, cmd != nil)
	}
	if !strings.Contains(m.OutputBox.View(), "rename is only available to the session controller") {
		t.Fatalf("expected controller-only error in output box")
	}
}
