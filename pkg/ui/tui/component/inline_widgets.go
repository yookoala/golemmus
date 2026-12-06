package component

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const (
	inlineBashMaxOutputRows    = 12
	inlineBashPreviewCmdLines  = 2
	inlineBashExpandedCmdLines = 16
	inlineTableMaxRows         = 12
)

// ActionHint describes a keyboard/mouse action shown in Focus Mode's bottom bar.
type ActionHint struct {
	Key    string
	Label  string
	Action string
}

// InlineBashState holds interactive UI state for an expanded inline bash widget.
type InlineBashState struct {
	Filter           BashStreamFilter
	AutoFollow       bool
	ScriptExpanded   bool
	ConfirmTerminate bool
	ScrollY          int
	TotalOutputLines int
	ViewportRows     int
}

// InlineTableState holds interactive 2D pan offsets for an inline markdown table.
type InlineTableState struct {
	ScrollX    int
	ScrollY    int
	MaxScrollX int
	MaxScrollY int
}

func defaultInlineBashState(running bool) *InlineBashState {
	return &InlineBashState{
		Filter:     BashStreamFilterMixed,
		AutoFollow: running,
	}
}

func inlineBashCacheFragment(state *InlineBashState, live *BashModalData, canTerminate bool) string {
	var b strings.Builder
	if state != nil {
		fmt.Fprintf(&b, "%s|%t|%t|%t|%d", state.Filter, state.AutoFollow, state.ScriptExpanded, state.ConfirmTerminate, state.ScrollY)
	}
	fmt.Fprintf(&b, "|term=%t", canTerminate)
	if live != nil {
		fmt.Fprintf(&b, "|live=%s|%s|%t|%s|%d", live.JobID, live.State, live.Background, live.Error, len(live.Chunks))
		if live.ExitCode != nil {
			fmt.Fprintf(&b, "|ec=%d", *live.ExitCode)
		}
		if n := len(live.Chunks); n > 0 {
			last := live.Chunks[n-1]
			fmt.Fprintf(&b, "|last=%s:%d:%s", last.Stream, len(last.Data), last.Data)
		}
	}
	return b.String()
}

func inlineTableCacheFragment(itemID string, states map[string]*InlineTableState) string {
	if len(states) == 0 {
		return ""
	}
	prefix := tableSubwidgetPrefix + itemID + ":"
	var b strings.Builder
	for i := 0; i < 64; i++ {
		st, ok := states[fmt.Sprintf("%s%d", prefix, i)]
		if !ok || st == nil {
			continue
		}
		fmt.Fprintf(&b, "|%d:%d,%d", i, st.ScrollX, st.ScrollY)
	}
	return b.String()
}

// renderInlineBashLines renders an expanded inline bash widget without the left
// transcript gutter bar. Returned hitRegions have Row relative to the widget
// (0-based) and X coordinates relative to the inner content (before gutter).
func renderInlineBashLines(
	item transcript.Item,
	runner string,
	bashStatus *BashWidgetStatus,
	live *BashModalData,
	canTerminate bool,
	state *InlineBashState,
	wrapWidth int,
	selected bool,
) ([]string, []MouseHitRegion) {
	data := ParseBashModalDataFromItem(item, live, canTerminate)
	if state == nil {
		state = defaultInlineBashState(data.State == "running")
	}
	if state.Filter == "" {
		state.Filter = BashStreamFilterMixed
	}
	if data.State != "running" {
		state.ConfirmTerminate = false
	}
	wrapWidth = max(1, wrapWidth)
	ascii := lipgloss.ColorProfile() == termenv.Ascii

	title := truncateSingleLine(renderCompactBashItem(item, runner, bashStatus), wrapWidth)
	lines := []string{title}
	var hits []MouseHitRegion

	// Control bar (row 1).
	itemID := string(item.ID)
	ctrlRow := len(lines)
	ctrlLine, ctrlHits := renderInlineBashControls(itemID, data, state, wrapWidth, selected, ascii)
	for i := range ctrlHits {
		ctrlHits[i].Row = ctrlRow
	}
	lines = append(lines, ctrlLine)
	hits = append(hits, ctrlHits...)

	// Command preview / expanded script.
	cmdText := strings.TrimRight(safeTranscriptText(data.Command), "\n")
	if cmdText == "" {
		cmdText = "(no command)"
	}
	cmdStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#93C5FD"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	cmdLines := strings.Split(ansi.Wrap("$ "+cmdText, wrapWidth, " "), "\n")
	maxCmd := inlineBashPreviewCmdLines
	if state.ScriptExpanded {
		maxCmd = inlineBashExpandedCmdLines
	}
	hiddenCmd := 0
	if len(cmdLines) > maxCmd {
		hiddenCmd = len(cmdLines) - maxCmd
		cmdLines = cmdLines[:maxCmd]
	}
	for _, cl := range cmdLines {
		if ascii {
			lines = append(lines, cl)
		} else {
			lines = append(lines, cmdStyle.Render(cl))
		}
	}
	if hiddenCmd > 0 {
		more := fmt.Sprintf("… (+%d more lines, press c)", hiddenCmd)
		if ascii {
			lines = append(lines, truncateSingleLine(more, wrapWidth))
		} else {
			lines = append(lines, dimStyle.Render(truncateSingleLine(more, wrapWidth)))
		}
	}

	// Bounded scrollable output viewport.
	outLines := formatInlineBashOutputLines(data, state.Filter, wrapWidth, ascii)
	totalOut := len(outLines)
	vpRows := min(inlineBashMaxOutputRows, max(1, totalOut))
	maxScroll := max(0, totalOut-vpRows)
	scrollY := state.ScrollY
	if state.AutoFollow {
		scrollY = maxScroll
	}
	scrollY = min(max(0, scrollY), maxScroll)
	state.ScrollY = scrollY
	state.TotalOutputLines = totalOut
	state.ViewportRows = vpRows

	endIdx := min(totalOut, scrollY+vpRows)
	lines = append(lines, outLines[scrollY:endIdx]...)

	if totalOut > vpRows {
		scrollInfo := fmt.Sprintf("lines %d–%d of %d", scrollY+1, endIdx, totalOut)
		if data.Truncated {
			scrollInfo += " (truncated)"
		}
		if ascii {
			lines = append(lines, truncateSingleLine(scrollInfo, wrapWidth))
		} else {
			lines = append(lines, dimStyle.Render(truncateSingleLine(scrollInfo, wrapWidth)))
		}
	}

	return lines, hits
}

func renderInlineBashControls(itemID string, data BashModalData, state *InlineBashState, wrapWidth int, selected, ascii bool) (string, []MouseHitRegion) {
	activeStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0F172A")).Background(lipgloss.Color("#5EEAD4"))
	chipStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#CBD5E1"))
	warnStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#F59E0B"))
	dangerStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#EF4444"))
	if !selected && !ascii {
		chipStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	}

	type chip struct {
		label  string
		action string
		active bool
		danger bool
		warn   bool
	}
	var chips []chip
	if state.ConfirmTerminate && data.State == "running" && data.CanTerminate {
		chips = []chip{
			{label: "Terminate?", warn: true},
			{label: "[y] Yes", action: "bash_confirm_stop", danger: true},
			{label: "[n] No", action: "bash_cancel_stop"},
		}
	} else {
		chips = []chip{
			{label: "[Mixed]", action: "bash_filter_mixed", active: state.Filter == BashStreamFilterMixed},
			{label: "[Stdout]", action: "bash_filter_stdout", active: state.Filter == BashStreamFilterStdout},
			{label: "[Stderr]", action: "bash_filter_stderr", active: state.Filter == BashStreamFilterStderr},
			{label: "[Follow]", action: "bash_toggle_follow", active: state.AutoFollow},
			{label: "[Cmd]", action: "bash_toggle_cmd", active: state.ScriptExpanded},
			{label: "[▲]", action: "bash_scroll_up"},
			{label: "[▼]", action: "bash_scroll_down"},
		}
		if data.State == "running" && data.CanTerminate {
			chips = append(chips, chip{label: "[Stop]", action: "bash_request_stop", danger: true})
		}
	}

	var b strings.Builder
	var hits []MouseHitRegion
	col := 0
	for i, c := range chips {
		w := ansi.StringWidth(c.label)
		sep := 0
		if i > 0 {
			sep = 1
		}
		if col+sep+w > wrapWidth {
			break
		}
		if sep > 0 {
			b.WriteByte(' ')
			col++
		}
		startX := col
		if ascii {
			b.WriteString(c.label)
		} else if c.active {
			b.WriteString(activeStyle.Render(c.label))
		} else if c.danger {
			b.WriteString(dangerStyle.Render(c.label))
		} else if c.warn {
			b.WriteString(warnStyle.Render(c.label))
		} else {
			b.WriteString(chipStyle.Render(c.label))
		}
		col += w
		if c.action != "" {
			hits = append(hits, MouseHitRegion{
				StartX: startX,
				EndX:   col,
				ItemID: itemID,
				Action: c.action,
			})
		}
	}
	return b.String(), hits
}

func formatInlineBashOutputLines(data BashModalData, filter BashStreamFilter, wrapWidth int, ascii bool) []string {
	stderrStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#F59E0B"))
	stdoutStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))

	var b strings.Builder
	hasAny := false
	for _, chunk := range data.Chunks {
		isErr := chunk.Stream == "stderr"
		if filter == BashStreamFilterStdout && isErr {
			continue
		}
		if filter == BashStreamFilterStderr && !isErr {
			continue
		}
		text := safeTranscriptText(chunk.Data)
		if text == "" {
			continue
		}
		hasAny = true
		if ascii {
			b.WriteString(text)
			continue
		}
		style := stdoutStyle
		if isErr {
			style = stderrStyle
		}
		parts := strings.Split(text, "\n")
		for i, part := range parts {
			if part != "" {
				parts[i] = style.Render(part)
			}
		}
		b.WriteString(strings.Join(parts, "\n"))
	}
	if !hasAny {
		placeholder := "(no output)"
		switch filter {
		case BashStreamFilterStdout:
			placeholder = "(no stdout output)"
		case BashStreamFilterStderr:
			placeholder = "(no stderr output)"
		}
		if data.Error != "" && filter != BashStreamFilterStdout {
			errText := safeTranscriptText(data.Error)
			if !ascii {
				errText = stderrStyle.Render(errText)
			}
			return strings.Split(sealANSILines(ansi.Wrap(errText, wrapWidth, " ")), "\n")
		}
		if !ascii {
			placeholder = dimStyle.Render(placeholder)
		}
		return []string{placeholder}
	}
	trimmed := strings.TrimRight(b.String(), "\n")
	wrapped := sealANSILines(ansi.Wrap(trimmed, wrapWidth, " "))
	return strings.Split(wrapped, "\n")
}
