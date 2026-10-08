package tui

import (
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// FullScreenOutputStateModel presents the transcript without the prompt and sidebar.
type FullScreenOutputStateModel struct {
	GlobalState
	OutputBox component.OutputBoxCompModel
}

func NewFullScreenOutputStateModel(global GlobalState, output component.OutputBoxCompModel) FullScreenOutputStateModel {
	model := FullScreenOutputStateModel{GlobalState: global, OutputBox: output}
	model.resize(global.ViewWidth, global.ViewHeight)
	return model
}

func (m FullScreenOutputStateModel) Init() tea.Cmd { return nil }

func (m FullScreenOutputStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	sessionUpdate := (&m.GlobalState).Update(msg)
	if sessionUpdate.Handled {
		if sessionUpdate.RefreshConversation {
			m.OutputBox.Refresh()
		}
		if sessionUpdate.WindowSize {
			windowSize := msg.(tea.WindowSizeMsg)
			m.resize(windowSize.Width, windowSize.Height)
		}
		if sessionUpdate.ActivityTick {
			m.OutputBox.AdvanceToolSpinner()
		}
		if sessionUpdate.Selection != nil {
			return m.returnToBasic(sessionUpdate.Selection), sessionUpdate.Command
		}
		return m, sessionUpdate.Command
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "esc", "q", "ctrl+c":
		return m.returnToBasic(nil), nil
	case "up", "k":
		m.scroll(-1)
	case "down", "j":
		m.scroll(1)
	case "pgup":
		m.scroll(-m.contentHeight())
	case "pgdown":
		m.scroll(m.contentHeight())
	case "home":
		m.OutputBox.Viewport.SetYOffset(0)
	case "end":
		m.OutputBox.Viewport.GotoBottom()
	}
	return m, nil
}

func (m FullScreenOutputStateModel) View() string {
	if !m.Initialized || m.ViewWidth <= 0 || m.ViewHeight <= 0 {
		return ""
	}
	if m.ViewHeight == 1 {
		return m.statusBar()
	}

	lines := strings.Split(m.OutputBox.Content, "\n")
	if m.OutputBox.Content == "" {
		lines = nil
	}
	start := min(m.OutputBox.Viewport.YOffset, max(0, len(lines)-m.contentHeight()))
	end := min(len(lines), start+m.contentHeight())
	visible := append([]string(nil), lines[start:end]...)
	for len(visible) < m.contentHeight() {
		visible = append(visible, "")
	}
	return strings.Join(append(visible, m.statusBar()), "\n")
}

func (m *FullScreenOutputStateModel) resize(width, height int) {
	if width <= 0 || height <= 0 {
		return
	}
	m.OutputBox.SetSize(width, height)
}

func (m *FullScreenOutputStateModel) scroll(delta int) {
	maxOffset := max(0, len(strings.Split(m.OutputBox.Content, "\n"))-m.contentHeight())
	m.OutputBox.Viewport.SetYOffset(min(max(0, m.OutputBox.Viewport.YOffset+delta), maxOffset))
}

func (m FullScreenOutputStateModel) contentHeight() int {
	return max(0, m.ViewHeight-1)
}

func (m FullScreenOutputStateModel) statusBar() string {
	status := fullScreenTurnStatus(m.GlobalState)
	token := component.FormatTokenPeek(m.LatestToken)
	if token != "" {
		status += " [" + token + "]"
	}
	status += " | " + m.scrollPercent() + " | Esc/q/^C back | Mouse: "
	if m.MouseMode {
		status += "On ^P"
	} else {
		status += "Off ^P"
	}
	status = ansi.Truncate(status, max(0, m.ViewWidth), "")
	return lipgloss.NewStyle().Reverse(true).Width(max(0, m.ViewWidth)).Render(status)
}

func (m FullScreenOutputStateModel) scrollPercent() string {
	lineCount := 0
	if m.OutputBox.Content != "" {
		lineCount = len(strings.Split(m.OutputBox.Content, "\n"))
	}
	maxOffset := max(0, lineCount-m.contentHeight())
	if maxOffset == 0 {
		return "100%"
	}
	return strconv.Itoa(m.OutputBox.Viewport.YOffset*100/maxOffset) + "%"
}

func (m FullScreenOutputStateModel) returnToBasic(selection *agent.SelectionRequest) BasicStateModel {
	model := NewBasicStateModelFromGlobalState(m.GlobalState)
	model.OutputBox = m.OutputBox
	model.resize(model.ViewWidth, model.ViewHeight)
	if selection == nil {
		return model
	}
	model.Selection = selection
	model.ModelSelector = component.NewModelSelectorModel(selection.Options)
	model.ModelSelector.Title = selection.Title
	model.ModelSelector.Cancellable = selection.Cancellable
	model.ModelSelectorVisible = true
	model.Focus = FocusModelSelector
	return model
}

func fullScreenTurnStatus(global GlobalState) string {
	if global.Receiving && global.CancelRequested {
		return "Canceling"
	}
	if global.SessionError != "" && global.TurnPhase == agent.TurnPhaseFailed {
		return "Failed"
	}
	switch global.TurnPhase {
	case agent.TurnPhaseConnecting:
		return "Connecting"
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		return "Streaming"
	case agent.TurnPhaseStreamingToolCall:
		return "Receiving tool call"
	case agent.TurnPhaseExecutingTool:
		return "Running tool"
	case agent.TurnPhaseWaitingForModel, agent.TurnPhaseCheckingProvider, agent.TurnPhaseProviderReachable, agent.TurnPhaseProviderUnavailable:
		return "Waiting for model"
	case agent.TurnPhaseCompacting:
		return "Compacting"
	case agent.TurnPhaseCanceled:
		return "Canceled"
	case agent.TurnPhaseFailed:
		return "Failed"
	default:
		return "Ready"
	}
}
