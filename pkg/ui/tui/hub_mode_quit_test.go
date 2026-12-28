package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func TestSettingsPaletteHubModeToggleAndPersist(t *testing.T) {
	var saved []string
	model := NewBasicStateModel()
	model.SaveHubMode = func(mode string) error {
		saved = append(saved, mode)
		return nil
	}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	model = updated.(BasicStateModel)

	model, _ = model.openSettingsPalette()
	found := false
	for _, item := range model.SettingsPalette.Items {
		if item.Key == component.SettingKeyHubMode {
			found = true
			if item.Value != "Semi-persistent (until idle)" {
				t.Fatalf("default Hub Mode value = %q, want Semi-persistent (until idle)", item.Value)
			}
		}
	}
	if !found {
		t.Fatal("Hub Mode item missing from /settings palette")
	}

	// Toggle -> persistent.
	updated, cmd := model.Update(component.SettingsPaletteToggleMsg{Key: component.SettingKeyHubMode})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("toggling Hub Mode did not return save command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.HubMode != config.HubModePersistent {
		t.Fatalf("HubMode = %q, want %q", model.HubMode, config.HubModePersistent)
	}
	if len(saved) != 1 || saved[0] != config.HubModePersistent {
		t.Fatalf("saved modes = %v, want [%s]", saved, config.HubModePersistent)
	}
	for _, item := range model.SettingsPalette.Items {
		if item.Key == component.SettingKeyHubMode && item.Value != "Persistent (stay running)" {
			t.Fatalf("toggled Hub Mode value = %q, want Persistent (stay running)", item.Value)
		}
	}

	// Toggle -> ephemeral.
	updated, cmd = model.Update(component.SettingsPaletteToggleMsg{Key: component.SettingKeyHubMode})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.HubMode != config.HubModeEphemeral {
		t.Fatalf("HubMode = %q, want %q", model.HubMode, config.HubModeEphemeral)
	}
	if len(saved) != 2 || saved[1] != config.HubModeEphemeral {
		t.Fatalf("saved modes = %v, want [persistent ephemeral]", saved)
	}
	for _, item := range model.SettingsPalette.Items {
		if item.Key == component.SettingKeyHubMode && item.Value != "Ephemeral (terminate on exit)" {
			t.Fatalf("toggled Hub Mode value = %q, want Ephemeral (terminate on exit)", item.Value)
		}
	}

	// Toggle back -> semi-persistent.
	updated, cmd = model.Update(component.SettingsPaletteToggleMsg{Key: component.SettingKeyHubMode})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.HubMode != config.HubModeSemiPersistent {
		t.Fatalf("HubMode = %q, want %q", model.HubMode, config.HubModeSemiPersistent)
	}
	if len(saved) != 3 || saved[2] != config.HubModeSemiPersistent {
		t.Fatalf("saved modes = %v, want [persistent ephemeral semi-persistent]", saved)
	}
}

func TestModeAwareQuitConfirmationWhileSessionRunning(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)

	newModel := func(mode string, external bool) BasicStateModel {
		m := NewBasicStateModel()
		m.nowFunc = func() time.Time { return now }
		m.HubMode = mode
		m.HubExternal = external
		updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
		return updated.(BasicStateModel)
	}

	t.Run("semi-persistent warns continue in background and requires second Ctrl+D", func(t *testing.T) {
		m := newModel(config.HubModeSemiPersistent, false)
		m.Receiving = true

		// First Ctrl+D arms confirmation (does NOT quit).
		updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		m = updated.(BasicStateModel)
		if cmd == nil {
			t.Fatal("expected tick cmd for quit confirmation")
		}
		footer := ansi.Strip(m.footerBarView(120))
		if !strings.Contains(footer, "Session is running — will continue in background. Press Ctrl+D again to exit") {
			t.Fatalf("semi-persistent running footer = %q", footer)
		}

		// Pressing another key cancels confirmation.
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
		m = updated.(BasicStateModel)
		if m.quitConfirmActive(now) {
			t.Fatal("other key did not clear quit confirmation")
		}

		// Arm again, then confirm with second Ctrl+D within 5s window -> tea.Quit.
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		m = updated.(BasicStateModel)
		now = now.Add(3 * time.Second) // still within 5s running window!
		_, quitCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		if quitCmd == nil {
			t.Fatal("second Ctrl+D within 5s did not return tea.Quit")
		}
		if _, ok := quitCmd().(tea.QuitMsg); !ok {
			t.Fatalf("second Ctrl+D returned %T, want tea.QuitMsg", quitCmd())
		}
	})

	t.Run("persistent warns continue in background and requires second Ctrl+D", func(t *testing.T) {
		m := newModel(config.HubModePersistent, false)
		m.Receiving = true

		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		m = updated.(BasicStateModel)
		footer := ansi.Strip(m.footerBarView(120))
		if !strings.Contains(footer, "Session is running — will continue in background. Press Ctrl+D again to exit") {
			t.Fatalf("persistent running footer = %q", footer)
		}
	})

	t.Run("ephemeral warns will be terminated and requires second Ctrl+D", func(t *testing.T) {
		m := newModel(config.HubModeEphemeral, false)
		m.Subagents = []*SubagentTabState{{ID: "sub-1", Status: agent.SubagentStatusRunning}}

		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		m = updated.(BasicStateModel)
		footer := ansi.Strip(m.footerBarView(120))
		if !strings.Contains(footer, "Session is running — will be terminated! Press Ctrl+D again to exit") {
			t.Fatalf("ephemeral running footer = %q", footer)
		}

		_, quitCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		if quitCmd == nil {
			t.Fatal("second Ctrl+D did not return tea.Quit")
		}
		if _, ok := quitCmd().(tea.QuitMsg); !ok {
			t.Fatalf("second Ctrl+D returned %T, want tea.QuitMsg", quitCmd())
		}
	})

	t.Run("external hub always shows continue in background", func(t *testing.T) {
		m := newModel(config.HubModeEphemeral, true)
		m.BashJobs = map[string]*BashJobViewState{"job-1": {JobID: "job-1", Background: true, State: "running"}}
		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		m = updated.(BasicStateModel)
		footer := ansi.Strip(m.footerBarView(120))
		if !strings.Contains(footer, "will continue in background") {
			t.Fatalf("external hub footer = %q, want continue in background", footer)
		}
	})

	t.Run("Ctrl+C while Receiving cancels active turn instead of quitting", func(t *testing.T) {
		m := newModel(config.HubModeEphemeral, false)
		m.Receiving = true
		updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
		m = updated.(BasicStateModel)
		if !m.CancelRequested || m.quitConfirmActive(now) || cmd != nil {
			t.Fatalf("Ctrl+C while Receiving: cancel=%t quitArmed=%t cmd=%v", m.CancelRequested, m.quitConfirmActive(now), cmd)
		}
	})

	t.Run("idle session keeps standard Press Ctrl+D again to exit", func(t *testing.T) {
		m := newModel(config.HubModeEphemeral, false)
		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
		m = updated.(BasicStateModel)
		footer := ansi.Strip(m.footerBarView(120))
		if footer != " Press Ctrl+D again to exit " && strings.TrimSpace(footer) != "Press Ctrl+D again to exit" {
			t.Fatalf("idle footer = %q, want standard prompt", footer)
		}
	})
}
