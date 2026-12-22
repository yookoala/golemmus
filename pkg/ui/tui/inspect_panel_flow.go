package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type sessionSkillsClient interface {
	SessionSkills(ctx context.Context) (agent.SkillsSnapshot, error)
}

type sessionToolsClient interface {
	SessionTools(ctx context.Context) (agent.ToolsSnapshot, error)
}

type sessionSkillsLoadedMsg struct {
	snapshot agent.SkillsSnapshot
	err      error
}

type sessionToolsLoadedMsg struct {
	snapshot agent.ToolsSnapshot
	err      error
}

func (m *BasicStateModel) openSkillsPanel() (BasicStateModel, tea.Cmd) {
	if client, ok := m.Agent.(sessionSkillsClient); ok {
		return *m, func() tea.Msg {
			snapshot, err := client.SessionSkills(context.Background())
			return sessionSkillsLoadedMsg{snapshot: snapshot, err: err}
		}
	}
	if direct, ok := m.Agent.(interface {
		LoadedSkills(string) agent.SkillsSnapshot
	}); ok {
		dir := m.SessionDirectory
		return *m, func() tea.Msg {
			return sessionSkillsLoadedMsg{snapshot: direct.LoadedSkills(dir)}
		}
	}
	dir := m.SessionDirectory
	return *m, func() tea.Msg {
		return sessionSkillsLoadedMsg{
			snapshot: agent.SkillsSnapshot{
				Directory:    dir,
				SearchedDirs: tool.SkillDirsForWorkdir(dir),
				Skills:       []agent.SkillInspectionEntry{},
			},
		}
	}
}

func (m *BasicStateModel) openToolsPanel() (BasicStateModel, tea.Cmd) {
	if client, ok := m.Agent.(sessionToolsClient); ok {
		return *m, func() tea.Msg {
			snapshot, err := client.SessionTools(context.Background())
			return sessionToolsLoadedMsg{snapshot: snapshot, err: err}
		}
	}
	if direct, ok := m.Agent.(interface {
		LoadedTools() agent.ToolsSnapshot
	}); ok {
		return *m, func() tea.Msg {
			return sessionToolsLoadedMsg{snapshot: direct.LoadedTools()}
		}
	}
	return *m, func() tea.Msg {
		return sessionToolsLoadedMsg{
			snapshot: agent.ToolsSnapshot{
				AgentProfile: "default",
				Tools:        []agent.ToolInspectionEntry{},
			},
		}
	}
}

func (m *BasicStateModel) showInspectPanel(panel component.InspectPanelModel) (BasicStateModel, tea.Cmd) {
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.SessionBrowserVisible = false
	m.DirBrowserVisible = false
	m.ContextPanelVisible = false
	m.BackgroundDrawerOpen = false
	m.ExecutorsPopupVisible = false
	m.RewindPickerVisible = false
	m.QueueOverlayVisible = false
	m.ShortcutHelpVisible = false
	m.RenamePromptVisible = false
	m.InspectPanel = panel
	m.InspectPanelVisible = true
	m.Focus = FocusInspectPanel
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

func (m *BasicStateModel) closeInspectPanel() (BasicStateModel, tea.Cmd) {
	m.InspectPanelVisible = false
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

func (m BasicStateModel) inlineInspectPanelHeight(viewHeight int) int {
	if !m.InspectPanelVisible {
		return 0
	}
	maxH := m.inlinePickerMaxHeight(viewHeight)
	if maxH <= 0 {
		return 0
	}
	panel := m.InspectPanel
	panel.SetSize(max(1, m.ViewWidth), maxH)
	return min(panel.Height(), maxH)
}
