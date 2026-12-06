package component

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// BashModalMode distinguishes live monitoring of a running bash job from post-run review.
type BashModalMode string

const (
	BashModalModeMonitor BashModalMode = "monitor"
	BashModalModeReview  BashModalMode = "review"
)

// BashStreamFilter controls which output streams are displayed in the Bash modal.
type BashStreamFilter string

const (
	BashStreamFilterMixed  BashStreamFilter = "mixed"
	BashStreamFilterStdout BashStreamFilter = "stdout"
	BashStreamFilterStderr BashStreamFilter = "stderr"
)

// BashModalChunk is a chronologically ordered output chunk for the Bash modal.
type BashModalChunk struct {
	Stream string
	Data   string
}

// BashModalData holds the command, status, and output chunks displayed by BashModalModel.
type BashModalData struct {
	JobID        string
	CallID       string
	Command      string
	Description  string
	State        string
	Background   bool
	ExitCode     *int
	Error        string
	StartedAt    time.Time
	FinishedAt   *time.Time
	Truncated    bool
	Chunks       []BashModalChunk
	CanTerminate bool
}

// BashModalCloseMsg is emitted when the user closes the Bash modal.
type BashModalCloseMsg struct{}

// BashModalTerminateMsg is emitted when a controller confirms terminating a running bash job.
type BashModalTerminateMsg struct {
	JobID  string
	CallID string
}

// BashModalModel is the Monitor / Review modal for bash tool invocations.
type BashModalModel struct {
	Data             BashModalData
	Mode             BashModalMode
	Filter           BashStreamFilter
	Viewport         viewport.Model
	Width            int
	Height           int
	AutoFollow       bool
	ScriptExpanded   bool
	ConfirmTerminate bool
}

// NewBashModalModel builds a BashModalModel sized to fit within termWidth x termHeight.
func NewBashModalModel(data BashModalData, termWidth, termHeight int) BashModalModel {
	mode := BashModalModeReview
	if data.State == "running" {
		mode = BashModalModeMonitor
	}
	m := BashModalModel{
		Data:       data,
		Mode:       mode,
		Filter:     BashStreamFilterMixed,
		AutoFollow: mode == BashModalModeMonitor,
	}
	m.SetSize(termWidth, termHeight)
	m.rebuildOutput(true)
	return m
}

// ApplyUpdate refreshes the modal in-place with updated live job data, transitioning
// smoothly from Monitor to Review when the job reaches a terminal state.
func (m *BashModalModel) ApplyUpdate(data BashModalData) {
	wasRunning := m.Mode == BashModalModeMonitor
	m.Data = data
	if data.State == "running" {
		m.Mode = BashModalModeMonitor
	} else {
		m.Mode = BashModalModeReview
		m.ConfirmTerminate = false
	}
	m.syncViewportSize()
	m.rebuildOutput(wasRunning && m.AutoFollow)
}

// SetSize recalculates modal and viewport dimensions for the current terminal size.
func (m *BashModalModel) SetSize(termWidth, termHeight int) {
	if termWidth <= 0 {
		termWidth = 80
	}
	if termHeight <= 0 {
		termHeight = 24
	}
	modalW := termWidth - 6
	if modalW > 110 {
		modalW = 110
	}
	if modalW < 44 {
		modalW = min(termWidth, 44)
	}
	modalH := termHeight - 4
	if modalH > 36 {
		modalH = 36
	}
	if modalH < 14 {
		modalH = min(termHeight, 14)
	}
	m.Width = modalW
	m.Height = modalH
	m.syncViewportSize()
	m.rebuildOutput(m.AutoFollow)
}

const (
	bashModalBg       = lipgloss.Color("#14161B")
	bashModalScriptBg = lipgloss.Color("#1E222B")
	bashModalPadX     = 2
)

func (m *BashModalModel) innerWidth() int {
	if m.Width >= bashModalPadX*2+1 {
		return m.Width - bashModalPadX*2
	}
	return max(1, m.Width)
}

func (m *BashModalModel) scriptLines() ([]string, int) {
	cmd := strings.TrimRight(safeTranscriptText(m.Data.Command), "\n")
	if cmd == "" {
		return []string{"(no command)"}, 0
	}
	wrapW := max(10, m.innerWidth()-4)
	wrapped := ansi.Wrap(cmd, wrapW, " ")
	lines := strings.Split(wrapped, "\n")
	maxLines := 4
	if m.ScriptExpanded {
		maxLines = max(4, m.Height/2)
	}
	if len(lines) <= maxLines {
		return lines, 0
	}
	hidden := len(lines) - maxLines
	return lines[:maxLines], hidden
}

func (m *BashModalModel) syncViewportSize() {
	scriptLines, hidden := m.scriptLines()
	scriptSectionHeight := len(scriptLines) + 2 // title + lines + divider
	if hidden > 0 {
		scriptSectionHeight++
	}
	// Top/bottom padding (2) + header (1) + description (0..1) + script section + filter bar (1) + footer (1)
	overhead := 2 + 1 + scriptSectionHeight + 1 + 1
	if strings.TrimSpace(m.Data.Description) != "" {
		overhead++
	}
	vpHeight := max(3, m.Height-overhead)
	vpWidth := m.innerWidth()
	if m.Viewport.Width != vpWidth || m.Viewport.Height != vpHeight {
		offset := m.Viewport.YOffset
		atBottom := m.Viewport.AtBottom()
		m.Viewport.Width = vpWidth
		m.Viewport.Height = vpHeight
		if atBottom && m.AutoFollow {
			m.Viewport.GotoBottom()
		} else {
			m.Viewport.SetYOffset(offset)
		}
	}
}

func (m *BashModalModel) rebuildOutput(scrollToBottom bool) {
	wrapW := max(10, m.Viewport.Width)
	content := m.formatFilteredOutput(wrapW)
	prevOffset := m.Viewport.YOffset
	m.Viewport.SetContent(content)
	if scrollToBottom {
		m.Viewport.GotoBottom()
	} else {
		m.Viewport.SetYOffset(prevOffset)
	}
}

func (m *BashModalModel) formatFilteredOutput(wrapW int) string {
	var b strings.Builder
	stderrStyle := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#F59E0B"))
	stdoutStyle := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#E2E8F0"))

	hasAny := false
	for _, chunk := range m.Data.Chunks {
		isErr := chunk.Stream == "stderr"
		if m.Filter == BashStreamFilterStdout && isErr {
			continue
		}
		if m.Filter == BashStreamFilterStderr && !isErr {
			continue
		}
		text := safeTranscriptText(chunk.Data)
		if text == "" {
			continue
		}
		hasAny = true
		if m.Filter == BashStreamFilterMixed {
			if isErr {
				// Tint each stderr line so stdout and stderr are visibly distinct in Mixed mode.
				parts := strings.Split(text, "\n")
				for i, part := range parts {
					if part != "" {
						parts[i] = stderrStyle.Render(part)
					}
				}
				b.WriteString(strings.Join(parts, "\n"))
			} else {
				parts := strings.Split(text, "\n")
				for i, part := range parts {
					if part != "" {
						parts[i] = stdoutStyle.Render(part)
					}
				}
				b.WriteString(strings.Join(parts, "\n"))
			}
		} else if isErr {
			parts := strings.Split(text, "\n")
			for i, part := range parts {
				if part != "" {
					parts[i] = stderrStyle.Render(part)
				}
			}
			b.WriteString(strings.Join(parts, "\n"))
		} else {
			b.WriteString(text)
		}
	}

	if !hasAny {
		placeholder := "(no output)"
		switch m.Filter {
		case BashStreamFilterStdout:
			placeholder = "(no stdout output)"
		case BashStreamFilterStderr:
			placeholder = "(no stderr output)"
		}
		if m.Data.Error != "" && m.Filter != BashStreamFilterStdout {
			return stderrStyle.Render(safeTranscriptText(m.Data.Error))
		}
		return lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("245")).Render(placeholder)
	}
	return sealANSILines(ansi.Wrap(strings.TrimRight(b.String(), "\n"), wrapW, " "))
}

// Update handles keyboard and mouse wheel input when the Bash modal is focused.
func (m BashModalModel) Update(msg tea.Msg) (BashModalModel, tea.Cmd) {
	if mouse, ok := msg.(tea.MouseMsg); ok {
		switch mouse.Button {
		case tea.MouseButtonWheelUp:
			m.Viewport.LineUp(3)
			m.AutoFollow = false
		case tea.MouseButtonWheelDown:
			m.Viewport.LineDown(3)
			if m.Viewport.AtBottom() {
				m.AutoFollow = true
			}
		}
		return m, nil
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}

	if m.ConfirmTerminate {
		switch key.String() {
		case "y", "Y":
			m.ConfirmTerminate = false
			jobID, callID := m.Data.JobID, m.Data.CallID
			return m, func() tea.Msg {
				return BashModalTerminateMsg{JobID: jobID, CallID: callID}
			}
		case "n", "N", "esc":
			m.ConfirmTerminate = false
		}
		return m, nil
	}

	switch key.String() {
	case "esc", "q":
		return m, func() tea.Msg { return BashModalCloseMsg{} }
	case "1", "m":
		m.setFilter(BashStreamFilterMixed)
	case "2", "o":
		m.setFilter(BashStreamFilterStdout)
	case "3", "e":
		m.setFilter(BashStreamFilterStderr)
	case "tab":
		switch m.Filter {
		case BashStreamFilterMixed:
			m.setFilter(BashStreamFilterStdout)
		case BashStreamFilterStdout:
			m.setFilter(BashStreamFilterStderr)
		default:
			m.setFilter(BashStreamFilterMixed)
		}
	case "s":
		m.ScriptExpanded = !m.ScriptExpanded
		m.syncViewportSize()
		m.rebuildOutput(m.AutoFollow)
	case "x":
		if m.Mode == BashModalModeMonitor && m.Data.CanTerminate {
			m.ConfirmTerminate = true
		}
	case "up", "k":
		m.Viewport.LineUp(1)
		m.AutoFollow = false
	case "down", "j":
		m.Viewport.LineDown(1)
		if m.Viewport.AtBottom() {
			m.AutoFollow = true
		}
	case "pgup", "b":
		m.Viewport.HalfViewUp()
		m.AutoFollow = false
	case "pgdown", "f":
		m.Viewport.HalfViewDown()
		if m.Viewport.AtBottom() {
			m.AutoFollow = true
		}
	case "home", "g":
		m.Viewport.GotoTop()
		m.AutoFollow = false
	case "end", "G":
		m.Viewport.GotoBottom()
		m.AutoFollow = true
	}
	return m, nil
}

func (m *BashModalModel) setFilter(f BashStreamFilter) {
	if m.Filter == f {
		return
	}
	m.Filter = f
	m.rebuildOutput(m.AutoFollow)
}

func bashModalBgPrefix(bg lipgloss.Color) string {
	styled := lipgloss.NewStyle().Background(bg).Render(" ")
	start := strings.Index(styled, "\x1b[")
	if start < 0 {
		return ""
	}
	end := strings.IndexByte(styled[start:], 'm')
	if end < 0 {
		return ""
	}
	return styled[start : start+end+1]
}

func bashModalRestoreBg(text string, bg lipgloss.Color) string {
	prefix := bashModalBgPrefix(bg)
	if prefix == "" {
		return text
	}
	text = strings.ReplaceAll(text, "\x1b[0m", "\x1b[0m"+prefix)
	text = strings.ReplaceAll(text, "\x1b[m", "\x1b[m"+prefix)
	return prefix + text + "\x1b[0m"
}

func bashModalBlankRow(width int, bg lipgloss.Color) string {
	return lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", max(0, width)))
}

func bashModalRenderRow(content string, width, innerWidth int, rowBg lipgloss.Color) string {
	pad := 0
	if width >= bashModalPadX*2+1 {
		pad = bashModalPadX
	}
	text := ""
	if innerWidth > 0 {
		text = ansi.Truncate(content, innerWidth, "")
	}
	visW := ansi.StringWidth(text)
	fill := strings.Repeat(" ", max(0, innerWidth-visW))
	rowBgStyle := lipgloss.NewStyle().Background(rowBg)
	outerBgStyle := lipgloss.NewStyle().Background(bashModalBg)
	painted := bashModalRestoreBg(text, rowBg) + rowBgStyle.Render(fill)
	if pad == 0 {
		return painted
	}
	padStr := outerBgStyle.Render(strings.Repeat(" ", pad))
	return padStr + painted + padStr
}

// View renders the borderless, solid-background Bash Monitor / Review modal.
func (m BashModalModel) View() string {
	width := max(1, m.Width)
	innerW := m.innerWidth()
	dividerStyle := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#334155"))
	dimStyle := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("245"))
	spacerStyle := lipgloss.NewStyle().Background(bashModalBg)

	rows := make([]string, 0, m.Height)
	// Top solid padding row.
	rows = append(rows, bashModalBlankRow(width, bashModalBg))

	// 1. Header bar
	modeTitle := "Bash Review"
	if m.Mode == BashModalModeMonitor {
		modeTitle = "Bash Monitor"
	}
	titleStyled := lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#F8FAFC")).Render(modeTitle)
	badge := m.statusBadge()
	elapsed := m.elapsedLabel()
	headerLeft := titleStyled + spacerStyle.Render("  ") + badge
	if elapsed != "" {
		headerLeft += spacerStyle.Render("  ") + dimStyle.Render(elapsed)
	}
	rows = append(rows, bashModalRenderRow(ansi.Truncate(headerLeft, innerW, "…"), width, innerW, bashModalBg))

	if desc := strings.TrimSpace(safeTranscriptText(m.Data.Description)); desc != "" {
		rows = append(rows, bashModalRenderRow(dimStyle.Render(ansi.Truncate(desc, innerW, "…")), width, innerW, bashModalBg))
	}

	// 2. Script pane (visibly separated tinted block)
	scriptHeader := lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#93C5FD")).Render("Script")
	rows = append(rows, bashModalRenderRow(scriptHeader, width, innerW, bashModalBg))
	scriptLines, hidden := m.scriptLines()
	scriptTextStyle := lipgloss.NewStyle().Background(bashModalScriptBg).Foreground(lipgloss.Color("#E2E8F0"))
	scriptHintStyle := lipgloss.NewStyle().Background(bashModalScriptBg).Foreground(lipgloss.Color("245"))
	scriptContentW := max(1, innerW-2)
	for _, line := range scriptLines {
		padded := " " + ansi.Truncate(line, scriptContentW, "…") + " "
		rows = append(rows, bashModalRenderRow(scriptTextStyle.Render(padded), width, innerW, bashModalScriptBg))
	}
	if hidden > 0 {
		hint := fmt.Sprintf("... (+%d more lines, press s to toggle)", hidden)
		padded := " " + ansi.Truncate(hint, scriptContentW, "…") + " "
		rows = append(rows, bashModalRenderRow(scriptHintStyle.Render(padded), width, innerW, bashModalScriptBg))
	}

	// 3. Stream filter bar (visual divider between Script and Output)
	rows = append(rows, bashModalRenderRow(dividerStyle.Render(strings.Repeat("─", innerW)), width, innerW, bashModalBg))
	rows = append(rows, bashModalRenderRow(m.renderFilterBar(innerW), width, innerW, bashModalBg))

	// 4. Output viewport (paint every line including empty lines with solid popup background)
	vpLines := strings.Split(m.Viewport.View(), "\n")
	vpHeight := max(1, m.Viewport.Height)
	for len(vpLines) < vpHeight {
		vpLines = append(vpLines, "")
	}
	if len(vpLines) > vpHeight {
		vpLines = vpLines[:vpHeight]
	}
	for _, line := range vpLines {
		rows = append(rows, bashModalRenderRow(line, width, innerW, bashModalBg))
	}

	// 5. Footer bar
	rows = append(rows, bashModalRenderRow(m.renderFooter(innerW), width, innerW, bashModalBg))

	// Bottom solid padding row.
	rows = append(rows, bashModalBlankRow(width, bashModalBg))

	return strings.Join(rows, "\n")
}

func (m BashModalModel) statusBadge() string {
	switch m.Data.State {
	case "running":
		if m.Data.Background {
			return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#F59E0B")).Render("● Background")
		}
		return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#F59E0B")).Render("● Running")
	case "succeeded":
		return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#22C55E")).Render("✅ Succeeded")
	case "failed":
		label := "❌ Failed"
		if m.Data.ExitCode != nil {
			label = fmt.Sprintf("❌ Failed (exit %d)", *m.Data.ExitCode)
		}
		return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#EF4444")).Render(label)
	case "terminated":
		return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#EF4444")).Render("⏹ Terminated")
	case "canceled":
		return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#F59E0B")).Render("⏹ Canceled")
	case "incomplete":
		return lipgloss.NewStyle().Bold(true).Background(bashModalBg).Foreground(lipgloss.Color("#F59E0B")).Render("⚠ Incomplete")
	default:
		return lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("245")).Render(m.Data.State)
	}
}

func (m BashModalModel) elapsedLabel() string {
	if m.Data.StartedAt.IsZero() {
		return ""
	}
	end := time.Now()
	if m.Data.FinishedAt != nil && !m.Data.FinishedAt.IsZero() {
		end = *m.Data.FinishedAt
	}
	d := end.Sub(m.Data.StartedAt)
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func (m BashModalModel) renderFilterBar(width int) string {
	active := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0F172A")).Background(lipgloss.Color("#38BDF8")).Padding(0, 1)
	inactive := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#94A3B8")).Padding(0, 1)
	labelStyle := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#E2E8F0"))
	spaceStyle := lipgloss.NewStyle().Background(bashModalBg)

	tab := func(f BashStreamFilter, label string) string {
		if m.Filter == f {
			return active.Render("[" + label + "]")
		}
		return inactive.Render(label)
	}
	bar := labelStyle.Render("Output  ") +
		tab(BashStreamFilterMixed, "1: Mixed") + spaceStyle.Render(" ") +
		tab(BashStreamFilterStdout, "2: STDOUT") + spaceStyle.Render(" ") +
		tab(BashStreamFilterStderr, "3: STDERR")
	if m.Data.Truncated {
		bar += spaceStyle.Render("  ") + lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("#F59E0B")).Render("[truncated]")
	}
	return ansi.Truncate(bar, width, "…")
}

func (m BashModalModel) renderFooter(width int) string {
	if m.ConfirmTerminate {
		warn := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FEF08A")).Background(lipgloss.Color("#7F1D1D")).Padding(0, 1)
		return ansi.Truncate(warn.Render("Terminate running bash? [y/N]"), width, "…")
	}
	dim := lipgloss.NewStyle().Background(bashModalBg).Foreground(lipgloss.Color("245"))
	if m.Mode == BashModalModeMonitor {
		if m.Data.CanTerminate {
			return dim.Render(ansi.Truncate("↑/↓ scroll • 1/2/3/Tab stream • s script • x terminate • Esc/q close", width, "…"))
		}
		return dim.Render(ansi.Truncate("↑/↓ scroll • 1/2/3/Tab stream • s script • read-only viewer • Esc/q close", width, "…"))
	}
	return dim.Render(ansi.Truncate("↑/↓ scroll • 1/2/3/Tab stream • s script • Esc/q close", width, "…"))
}

// ParseBashModalDataFromItem builds BashModalData from a transcript bash item,
// optionally overlaying live job data if available. Falls back gracefully to
// parsing stdout/stderr from item.Tool.Result JSON for historical items.
func ParseBashModalDataFromItem(item transcript.Item, live *BashModalData, canTerminate bool) BashModalData {
	var args struct {
		Command     string `json:"command"`
		Description string `json:"description"`
		Background  bool   `json:"background"`
	}
	if item.Tool != nil {
		_ = json.Unmarshal([]byte(item.Tool.Arguments), &args)
	}

	if live != nil {
		out := *live
		if out.Command == "" {
			out.Command = args.Command
		}
		if out.Description == "" {
			out.Description = args.Description
		}
		out.CanTerminate = canTerminate
		return out
	}

	data := BashModalData{
		Command:      args.Command,
		Description:  args.Description,
		Background:   args.Background,
		CanTerminate: canTerminate,
	}
	if item.Tool != nil {
		data.JobID = item.Tool.BashJobID
		data.CallID = item.Tool.CallID
		data.ExitCode = item.Tool.BashExitCode
		data.Error = item.Tool.Error
		if item.Tool.BashState != "" {
			data.State = item.Tool.BashState
		} else {
			data.State = string(item.State)
		}
		if len(item.Tool.OutputChunks) > 0 {
			data.Chunks = make([]BashModalChunk, len(item.Tool.OutputChunks))
			for i, c := range item.Tool.OutputChunks {
				data.Chunks[i] = BashModalChunk{Stream: string(c.Stream), Data: c.Data}
			}
		} else if item.Tool.Result != "" {
			var res struct {
				Stdout  string `json:"stdout"`
				Stderr  string `json:"stderr"`
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if json.Unmarshal([]byte(item.Tool.Result), &res) == nil {
				if res.Stdout != "" {
					data.Chunks = append(data.Chunks, BashModalChunk{Stream: "stdout", Data: res.Stdout})
				}
				if res.Stderr != "" {
					data.Chunks = append(data.Chunks, BashModalChunk{Stream: "stderr", Data: res.Stderr})
				}
				if data.Error == "" && res.Error != "" {
					data.Error = res.Error
				}
			}
		}
	}
	return data
}
