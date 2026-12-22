package tui

import (
	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func (m *BasicStateModel) openShortcutHelp() (BasicStateModel, tea.Cmd) {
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
	m.RenamePromptVisible = false
	m.ShortcutHelp = component.NewShortcutHelpModel(m.EnterKeyMode)
	m.ShortcutHelpVisible = true
	m.Focus = FocusShortcutHelp
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

func (m *BasicStateModel) closeShortcutHelp() (BasicStateModel, tea.Cmd) {
	m.ShortcutHelpVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

func (m BasicStateModel) inlineShortcutHelpHeight(viewHeight int) int {
	if !m.ShortcutHelpVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	panel := m.ShortcutHelp
	panel.SetSize(max(1, m.ViewWidth), maxH)
	return min(panel.Height(), maxH)
}
