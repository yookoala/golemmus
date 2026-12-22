package tui

import (
	"errors"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func (m *BasicStateModel) openRenamePrompt() (BasicStateModel, tea.Cmd) {
	if m.SessionRole == "viewer" {
		m.OutputBox.AppendError(errors.New("rename is only available to the session controller"))
		return *m, nil
	}
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.SessionBrowserVisible = false
	m.DirBrowserVisible = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.BackgroundDrawerOpen = false
	m.ExecutorsPopupVisible = false
	m.RewindPickerVisible = false
	m.QueueOverlayVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePrompt = component.NewRenamePromptModel(m.SessionTitle)
	m.RenamePromptVisible = true
	m.Focus = FocusRenamePrompt
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.RenamePrompt.FocusCmd()
}

func (m *BasicStateModel) closeRenamePrompt() (BasicStateModel, tea.Cmd) {
	m.RenamePromptVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

func (m BasicStateModel) inlineRenamePromptHeight(viewHeight int) int {
	if !m.RenamePromptVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	panel := m.RenamePrompt
	panel.SetSize(max(1, m.ViewWidth), maxH)
	return min(panel.Height(), maxH)
}
