package tui

import (
	"fmt"
	"strings"
	"sync/atomic"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var forceQuitRequested atomic.Bool

// RequestForceQuit records that the user confirmed an immediate force-quit so
// transport teardown skips graceful hub Shutdown RPCs.
func RequestForceQuit() { forceQuitRequested.Store(true) }

// ResetForceQuit clears the process-wide force-quit flag at TUI startup.
func ResetForceQuit() { forceQuitRequested.Store(false) }

// WasForceQuit reports whether the TUI exited via user-confirmed force quit.
func WasForceQuit() bool { return forceQuitRequested.Load() }

// terminateResultMsg delivers the outcome of an asynchronous Terminate RPC.
type terminateResultMsg struct {
	err error
}

var (
	forceQuitBarStyle = lipgloss.NewStyle().
				Background(lipgloss.Color("#7F1D1D")).
				Foreground(lipgloss.Color("#FEF2F2")).
				Padding(0, 1)
	forceQuitBtnActiveStyle = lipgloss.NewStyle().
				Bold(true).
				Background(lipgloss.Color("#FEF2F2")).
				Foreground(lipgloss.Color("#7F1D1D"))
	forceQuitBtnInactiveStyle = lipgloss.NewStyle().
					Background(lipgloss.Color("#991B1B")).
					Foreground(lipgloss.Color("#FECACA"))
)

func (g *GlobalState) openForceQuitPrompt(reason string) {
	if reason == "" {
		reason = "Operation in progress"
	}
	g.ForceQuitPromptVisible = true
	g.ForceQuitPromptReason = reason
	g.ForceQuitSelectedYes = true
}

func (g *GlobalState) closeForceQuitPrompt() {
	g.ForceQuitPromptVisible = false
	g.ForceQuitPromptReason = ""
	g.ForceQuitSelectedYes = false
}

func executeForceQuit(client AgentClient) tea.Cmd {
	RequestForceQuit()
	if fc, ok := client.(interface{ ForceClose() error }); ok {
		go func() {
			_ = fc.ForceClose()
		}()
	}
	return tea.Quit
}

func (g *GlobalState) handleForceQuitPromptKey(msg tea.KeyMsg) (bool, tea.Cmd) {
	if !g.ForceQuitPromptVisible {
		return false, nil
	}
	switch msg.String() {
	case "ctrl+c", "ctrl+d":
		g.closeForceQuitPrompt()
		return true, executeForceQuit(g.Agent)
	case "left", "right", "tab", "shift+tab", "h", "l":
		g.ForceQuitSelectedYes = !g.ForceQuitSelectedYes
		return true, nil
	case "y", "Y":
		g.closeForceQuitPrompt()
		return true, executeForceQuit(g.Agent)
	case "n", "N", "esc":
		g.closeForceQuitPrompt()
		return true, nil
	case "enter":
		yes := g.ForceQuitSelectedYes
		g.closeForceQuitPrompt()
		if yes {
			return true, executeForceQuit(g.Agent)
		}
		return true, nil
	default:
		return true, nil
	}
}

func renderForceQuitPromptBar(reason string, selectedYes bool, width int) string {
	if width <= 0 {
		return ""
	}
	yesBtn := forceQuitBtnInactiveStyle.Render("[ Yes ]")
	noBtn := forceQuitBtnActiveStyle.Render("[ No ]")
	if selectedYes {
		yesBtn = forceQuitBtnActiveStyle.Render("[ Yes ]")
		noBtn = forceQuitBtnInactiveStyle.Render("[ No ]")
	}
	prefix := fmt.Sprintf("Force quit? (%s)  ", flattenSingleLine(reason))
	buttons := yesBtn + " " + noBtn
	innerWidth := max(1, width-forceQuitBarStyle.GetHorizontalFrameSize())
	btnWidth := ansi.StringWidth(buttons)
	if innerWidth <= btnWidth {
		return forceQuitBarStyle.Render(ansi.Truncate(buttons, innerWidth, ""))
	}
	maxPrefix := innerWidth - btnWidth
	line := ansi.Truncate(prefix, maxPrefix, "… ") + buttons
	return forceQuitBarStyle.Render(ansi.Truncate(line, innerWidth, ""))
}

func attachBottomPromptBar(body, bar string, width, height int) string {
	barLine := truncateLayoutWidth(bar, width)
	if height <= 1 {
		return barLine
	}
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if len(lines) > height-1 {
		lines = lines[:height-1]
	}
	for len(lines) < height-1 {
		lines = append(lines, "")
	}
	lines = append(lines, barLine)
	return strings.Join(lines, "\n")
}
