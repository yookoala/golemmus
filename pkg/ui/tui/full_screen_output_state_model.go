package tui

import (
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// FullScreenOutputStateModel presents the transcript without the prompt and sidebar.
type FullScreenOutputStateModel struct {
	GlobalState
	OutputBox      component.OutputBoxCompModel
	HelpVisible    bool
	activityActive bool
	activityFrame  int
	activityColor  int
}

func NewFullScreenOutputStateModel(global GlobalState, output component.OutputBoxCompModel) FullScreenOutputStateModel {
	model := FullScreenOutputStateModel{
		GlobalState:    global,
		OutputBox:      output,
		activityActive: global.LatestToken != "",
	}
	model.resize(global.ViewWidth, global.ViewHeight)
	return model
}

func (m FullScreenOutputStateModel) Init() tea.Cmd { return nil }

func (m FullScreenOutputStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyMsg); ok {
		if m.HelpVisible {
			switch key.String() {
			case "esc", "f1":
				m.HelpVisible = false
				return m, nil
			case "q", "ctrl+c":
				return m.returnToBasic(nil), nil
			default:
				return m, nil
			}
		}
		if key.Type == tea.KeyCtrlP {
			m.TokenPeekVisible = !m.TokenPeekVisible
			return m, nil
		}
	}
	previousToken := m.LatestToken
	sessionUpdate := (&m.GlobalState).Update(msg)
	if sessionUpdate.Handled {
		if sessionUpdate.TokenPeek != "" {
			m.activityActive = true
			m.activityFrame = (m.activityFrame + 1) % len(fullScreenActivityFrames)
			m.activityColor = (m.activityColor + 1) % len(fullScreenActivityColors)
		} else if previousToken != "" && m.LatestToken == "" {
			m.activityActive = false
		}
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
	case "f1":
		m.HelpVisible = !m.HelpVisible
		return m, nil
	}
	switch key.String() {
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
	view := strings.Join(append(visible, m.statusBar()), "\n")
	if m.HelpVisible {
		return m.overlayHelp(view)
	}
	return view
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
	leftWidth, centerWidth, rightWidth := fullScreenStatusColumnWidths(m.ViewWidth)
	return fullScreenStatusColumn(leftWidth, lipgloss.Left, m.statusSegment(leftWidth)) +
		fullScreenStatusColumn(centerWidth, lipgloss.Center, ansi.Truncate(m.scrollPercent(), centerWidth, "")) +
		fullScreenStatusColumn(rightWidth, lipgloss.Right, m.mouseHelpSegment(rightWidth))
}

var fullScreenActivityFrames = spinner.Dot.Frames

var fullScreenActivityColors = []lipgloss.Color{"#2DD4BF", "#60A5FA", "#C084FC", "#FB923C"}

var fullScreenStatusBarStyle = lipgloss.NewStyle().
	Background(lipgloss.Color("#4A4A4A")).
	Foreground(lipgloss.Color("#F5F5F5"))

var fullScreenStatusActiveStyle = fullScreenStatusBarStyle.Foreground(lipgloss.Color("#F5F5F5"))

var fullScreenStatusInactiveStyle = fullScreenStatusBarStyle.Foreground(lipgloss.Color("#9CA3AF"))

func fullScreenStatusColumn(width int, alignment lipgloss.Position, content string) string {
	if width <= 0 {
		return ""
	}
	return fullScreenStatusBarStyle.Width(width).Align(alignment).Render(ansi.Truncate(content, width, ""))
}

func fullScreenStatusColumnWidths(width int) (int, int, int) {
	if width <= 0 {
		return 0, 0, 0
	}
	left := width / 3
	center := width / 3
	return left, center, width - left - center
}

func (m FullScreenOutputStateModel) statusSegment(width int) string {
	status := fullScreenTurnStatus(m.GlobalState)
	if m.TokenPeekVisible && width >= ansi.StringWidth(status)+2 {
		return ansi.Truncate(
			m.activityCell()+fullScreenStatusBarStyle.Render(" "+status),
			width,
			"",
		)
	}
	if ansi.StringWidth(status) > width {
		status = compactFullScreenTurnStatus(m.GlobalState)
	}
	return fullScreenStatusBarStyle.Render(ansi.Truncate(status, width, ""))
}

func (m FullScreenOutputStateModel) activityCell() string {
	color := lipgloss.Color("#6B7280")
	if m.activityActive {
		color = fullScreenActivityColors[m.activityColor]
	}
	frame := strings.TrimSpace(fullScreenActivityFrames[m.activityFrame])
	return fullScreenStatusBarStyle.Foreground(color).Render(frame)
}

func (m FullScreenOutputStateModel) mouseHelpSegment(width int) string {
	mouseStyle := fullScreenStatusInactiveStyle
	if m.MouseMode {
		mouseStyle = fullScreenStatusActiveStyle
	}
	peekStyle := fullScreenStatusInactiveStyle
	if m.TokenPeekVisible {
		peekStyle = fullScreenStatusActiveStyle
	}
	return ansi.Truncate(
		mouseStyle.Render("Mouse")+fullScreenStatusBarStyle.Render(" ")+peekStyle.Render("Peek")+fullScreenStatusBarStyle.Render(" Help [F1]"),
		width,
		"",
	)
}

func compactFullScreenTurnStatus(global GlobalState) string {
	if global.Receiving && global.CancelRequested {
		return "Cancel"
	}
	switch global.TurnPhase {
	case agent.TurnPhaseConnecting:
		return "Connect"
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		return "Stream"
	case agent.TurnPhaseStreamingToolCall, agent.TurnPhaseExecutingTool:
		return "Tool"
	case agent.TurnPhaseWaitingForModel, agent.TurnPhaseCheckingProvider, agent.TurnPhaseProviderReachable, agent.TurnPhaseProviderUnavailable:
		return "Wait"
	case agent.TurnPhaseCompacting:
		return "Compact"
	case agent.TurnPhaseCanceled:
		return "Canceled"
	case agent.TurnPhaseFailed:
		return "Failed"
	default:
		return "Ready"
	}
}

func (m FullScreenOutputStateModel) overlayHelp(view string) string {
	modal := m.helpModal()
	if modal == "" || m.contentHeight() <= 0 {
		return view
	}
	modalWidth, modalHeight := lipgloss.Width(modal), lipgloss.Height(modal)
	if modalWidth > m.ViewWidth || modalHeight > m.contentHeight() {
		return view
	}
	left := max(0, (m.ViewWidth-modalWidth)/2)
	top := max(0, (m.contentHeight()-modalHeight)/2)
	lines := strings.Split(view, "\n")
	for index, modalLine := range strings.Split(modal, "\n") {
		row := top + index
		if row >= len(lines)-1 {
			break
		}
		prefix := ansi.Cut(lines[row], 0, left)
		prefix += strings.Repeat(" ", max(0, left-ansi.StringWidth(prefix)))
		suffix := ansi.Cut(lines[row], left+modalWidth, m.ViewWidth)
		lines[row] = prefix + modalLine + suffix
	}
	return strings.Join(lines, "\n")
}

func (m FullScreenOutputStateModel) helpModal() string {
	innerWidth := min(46, max(1, m.ViewWidth-4))
	style := lipgloss.NewStyle().
		Width(innerWidth).
		Padding(0, 1).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("#94A3B8")).
		Background(lipgloss.Color("#1F1F1F")).
		Foreground(lipgloss.Color("#F5F5F5"))
	for _, lines := range [][]string{
		{"FULL-SCREEN KEYS", "", "Esc           Close help", "q Ctrl+C       Return to basic", "Ctrl+P        Toggle peek", "Ctrl+E        Toggle mouse", "F1            Close help", "Up/k Down/j   Scroll", "PgUp/PgDn Home/End  Page / boundary"},
		{"FULL-SCREEN KEYS", "Esc close", "q/Ctrl+C return", "Ctrl+P peek", "Ctrl+E mouse", "F1 close"},
		{"F1 closes help"},
	} {
		content := make([]string, len(lines))
		for index, line := range lines {
			content[index] = ansi.Truncate(line, innerWidth, "")
		}
		modal := style.Render(strings.Join(content, "\n"))
		if lipgloss.Height(modal) <= m.contentHeight() {
			return modal
		}
	}
	return ""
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
