package component

import (
	"fmt"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
)

type OutputBoxCompModel struct {
	Content  string
	Width    int
	Height   int
	Focused  bool
	Viewport viewport.Model

	lastType  agent.EventType
	hasOutput bool
}

func NewOutputBoxModel() OutputBoxCompModel {
	return OutputBoxCompModel{
		Viewport: viewport.New(0, 0),
		lastType: agent.EventTypeNeutral,
	}
}

func (m *OutputBoxCompModel) SetSize(width, height int) {
	wasAtBottom := m.Viewport.AtBottom()
	currentOffset := m.Viewport.YOffset
	m.Width = width
	m.Height = height
	m.Viewport.Width = max(1, width)
	m.Viewport.Height = max(1, height-1)
	m.setViewportContent()
	if wasAtBottom {
		m.Viewport.GotoBottom()
	} else {
		m.Viewport.SetYOffset(currentOffset)
	}
}

func (m *OutputBoxCompModel) AppendUserMessage(text string) {
	if m.Content != "" {
		m.Content += "\n\n"
	}
	m.Content += fmt.Sprintf("> %s\n\n", text)
	m.lastType = agent.EventTypeNeutral
	m.hasOutput = false
	m.refreshContent()
}

func (m *OutputBoxCompModel) AppendEvent(event *agent.Event) {
	if event == nil {
		return
	}
	if event.Content == "" {
		if notice := phaseNotice(event); notice != "" {
			eventCopy := *event
			eventCopy.Content = notice
			eventCopy.Type = agent.EventTypeOperation
			event = &eventCopy
		}
	}

	visible := event.Content != ""
	if event.Type == agent.EventTypeToolCallRequest {
		return
	}
	if event.Type == agent.EventTypeReasoning && event.Content == "\n" && m.lastType != agent.EventTypeReasoning {
		visible = false
	}
	if !visible {
		return
	}

	wasAtBottom := m.Viewport.AtBottom()
	if m.hasOutput && (m.lastType != event.Type || event.Type == agent.EventTypeError || event.Phase == agent.TurnPhaseFailed) {
		m.Content += "\n\n"
	}

	switch event.Type {
	case agent.EventTypeReasoning:
		if m.lastType != agent.EventTypeReasoning {
			m.Content += "\x1b[37mThinking: \x1b[0m"
		}
		m.Content += "\x1b[38;5;245m" + event.Content + "\x1b[0m"
	case agent.EventTypeToolCallResponse:
		m.Content += "\x1b[93m" + event.Content + "\x1b[0m"
	case agent.EventTypeError:
		m.Content += "\x1b[31m" + event.Content + "\x1b[0m"
	default:
		if event.Phase == agent.TurnPhaseFailed {
			m.Content += "\x1b[31m" + event.Content + "\x1b[0m"
		} else {
			m.Content += event.Content
		}
	}

	m.lastType = event.Type
	m.hasOutput = true
	m.refreshContentAt(wasAtBottom)
}

func phaseNotice(event *agent.Event) string {
	switch event.Phase {
	case agent.TurnPhaseNoRecentActivity:
		return "[No activity for " + event.Detail + "]"
	case agent.TurnPhaseCheckingProvider:
		return "[Checking provider reachability]"
	case agent.TurnPhaseProviderReachable:
		return "[Provider reachable; active stream may still be stalled]"
	case agent.TurnPhaseProviderUnavailable:
		return "[Provider unavailable: " + event.Detail + "]"
	case agent.TurnPhaseCanceled:
		return "[Turn canceled]"
	case agent.TurnPhaseFailed:
		if event.Detail != "" {
			return "[Turn failed: " + event.Detail + "]"
		}
		return "[Turn failed]"
	default:
		return ""
	}
}

func (m *OutputBoxCompModel) AppendError(err error) {
	if err == nil {
		return
	}
	m.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: fmt.Sprintf("\x1b[31m[Error: %s]\x1b[0m", err)})
}

func (m *OutputBoxCompModel) Update(msg tea.Msg) (OutputBoxCompModel, tea.Cmd) {
	var cmd tea.Cmd
	m.Viewport, cmd = m.Viewport.Update(msg)
	return *m, cmd
}

func (m OutputBoxCompModel) View() string {
	title := panelTitle
	if m.Focused {
		title = title.Underline(true)
	}
	content := lipgloss.JoinVertical(lipgloss.Left, title.Render("OUTPUT"), outputTextStyle.Render(m.Viewport.View()))
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

func (m *OutputBoxCompModel) refreshContent() {
	m.refreshContentAt(m.Viewport.AtBottom())
}

func (m *OutputBoxCompModel) refreshContentAt(wasAtBottom bool) {
	currentOffset := m.Viewport.YOffset
	m.setViewportContent()
	if wasAtBottom {
		m.Viewport.GotoBottom()
	} else {
		m.Viewport.SetYOffset(currentOffset)
	}
}

func (m *OutputBoxCompModel) setViewportContent() {
	m.Viewport.SetContent(ansi.Wrap(m.Content, max(1, m.Viewport.Width), " "))
}

var outputTextStyle = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#E2E8F0"})
