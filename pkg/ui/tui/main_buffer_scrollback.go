package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

const mainBufferClearSeq = "\x1b[2J\x1b[3J\x1b[H"

// Injectable emitters for unit tests; production uses Bubble Tea's synchronized
// main-buffer print commands so output never races with View().
var (
	mainBufferPrintln = tea.Println
	mainBufferClear   = func() tea.Cmd { return tea.Printf(mainBufferClearSeq) }
)

func (m *BasicStateModel) flushFinalizedScrollbackCmd() tea.Cmd {
	if m.InAltScreenOverlay || !m.Initialized || m.ViewWidth <= 0 || m.Conversation == nil || m.Conversation.Transcript == nil {
		return nil
	}
	if m.PendingMainBufferClear {
		return m.rewriteMainBufferCmd()
	}
	var cmds []tea.Cmd
	if !m.WelcomeBannerPrinted {
		if m.DirBrowserVisible && m.DirBrowser.Required && strings.TrimSpace(m.SessionDirectory) == "" {
			return nil
		}
		m.WelcomeBannerPrinted = true
		cmds = append(cmds, mainBufferPrintln(renderWelcomeBanner(AppVersion(), m.welcomeDirectory(), m.ViewWidth)))
	}
	width := max(1, m.ViewWidth-2)
	finalized, _ := component.PartitionTranscriptForMainBuffer(
		m.Conversation.Transcript.Snapshot(),
		width,
		m.Receiving,
		m.ReasoningCollapsed,
		m.bashWidgetStatuses(),
		m.subagentWidgetInfos(),
		m.OutputBox.SpinnerView(),
		time.Now(),
	)
	if len(finalized) > 0 {
		if m.FlushedBlockKeys == nil {
			m.FlushedBlockKeys = make(map[string]bool, len(finalized))
		}
		for _, block := range finalized {
			if block.Key == "" || m.FlushedBlockKeys[block.Key] {
				continue
			}
			m.FlushedBlockKeys[block.Key] = true
			payload := block.Content
			if !m.HasFlushedBlock || m.LastFlushedBlockExpanded || block.Expanded {
				payload = "\n" + payload
			}
			m.HasFlushedBlock = true
			m.LastFlushedBlockExpanded = block.Expanded
			cmds = append(cmds, mainBufferPrintln(payload))
		}
	}
	switch len(cmds) {
	case 0:
		return nil
	case 1:
		return cmds[0]
	default:
		return tea.Sequence(cmds...)
	}
}

func (m *BasicStateModel) rewriteMainBufferCmd() tea.Cmd {
	m.FlushedBlockKeys = nil
	m.HasFlushedBlock = false
	m.LastFlushedBlockExpanded = false
	m.WelcomeBannerPrinted = false
	if m.InAltScreenOverlay {
		m.PendingMainBufferClear = true
		return nil
	}
	m.PendingMainBufferClear = false
	clearCmd := mainBufferClear()
	flushCmd := m.flushFinalizedScrollbackCmd()
	if flushCmd == nil {
		return clearCmd
	}
	return tea.Sequence(clearCmd, flushCmd)
}

func (m BasicStateModel) activeTailView(width, maxHeight int) string {
	if width <= 0 || maxHeight <= 0 || m.Conversation == nil || m.Conversation.Transcript == nil {
		return ""
	}
	snap := m.Conversation.Transcript.Snapshot()
	bashStates := m.bashWidgetStatuses()
	subagentInfos := m.subagentWidgetInfos()
	_, activeTail := component.PartitionTranscriptForMainBuffer(
		snap,
		max(1, width-2),
		m.Receiving,
		m.ReasoningCollapsed,
		bashStates,
		subagentInfos,
		m.OutputBox.SpinnerView(),
		time.Now(),
	)
	activeTail = strings.TrimPrefix(activeTail, "\n")
	activeTail = strings.TrimRight(activeTail, "\n")
	if strings.TrimSpace(ansi.Strip(activeTail)) == "" {
		return ""
	}
	lines := strings.Split(activeTail, "\n")
	needTopGap := !m.HasFlushedBlock || m.LastFlushedBlockExpanded || component.ActiveTailStartsExpanded(
		snap,
		m.Receiving,
		m.ReasoningCollapsed,
		bashStates,
		subagentInfos,
	)
	if needTopGap && maxHeight > 1 {
		lines = append([]string{""}, lines...)
	}
	if len(lines) > maxHeight {
		hint := footerMutedStyle.Render(ansi.Truncate("… (Ctrl+F for full view)", max(1, width-footerMutedStyle.GetHorizontalFrameSize()), "…"))
		if maxHeight == 1 {
			return hint
		}
		tail := lines[len(lines)-(maxHeight-1):]
		lines = append([]string{hint}, tail...)
	}
	return strings.Join(lines, "\n")
}
