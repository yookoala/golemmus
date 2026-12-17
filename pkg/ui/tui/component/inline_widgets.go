package component

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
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
	Filter            BashStreamFilter
	AutoFollow        bool
	ScriptExpanded    bool
	ConfirmTerminate  bool
	ScrollY           int
	FocusedChip       int
	FocusedOnControls bool
	TotalOutputLines  int
	ViewportRows      int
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
		fmt.Fprintf(&b, "%s|%t|%t|%t|%d|%d|%t", state.Filter, state.AutoFollow, state.ScriptExpanded, state.ConfirmTerminate, state.ScrollY, state.FocusedChip, state.FocusedOnControls)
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

// actionBarButton describes a single button or non-interactive label in a
// widget action bar (e.g. Bash controls or spawn_subagent Open Session).
type actionBarButton struct {
	Label   string
	Action  string
	Active  bool
	Danger  bool
	Warning bool
}

// actionBarSpec captures the rendered button bar metadata so the transcript
// renderer can re-render the bar undimmed whenever FocusedRow lands on it
// without invalidating the item render cache.
type actionBarSpec struct {
	LocalRow   int
	ItemID     string
	Prefix     string
	Buttons    []actionBarButton
	FocusedBtn int
	WrapWidth  int
}

func renderActionBarButtons(spec actionBarSpec, rowFocused, ascii bool) (string, []MouseHitRegion) {
	actionCount := 0
	for _, btn := range spec.Buttons {
		if btn.Action != "" {
			actionCount++
		}
	}
	focusedBtn := spec.FocusedBtn
	if actionCount > 0 {
		focusedBtn = min(max(0, focusedBtn), actionCount-1)
	}

	dimNormalStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#64748B")).Background(lipgloss.Color("#1E222A"))
	dimActiveStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#3F7A5A")).Background(lipgloss.Color("#15241F"))
	dimDangerStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#8F4F56")).Background(lipgloss.Color("#28191C"))

	normalStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#CBD5E1")).Background(lipgloss.Color("#2A2F3A"))
	activeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#4ADE80")).Background(lipgloss.Color("#16352B"))
	dangerStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#FCA5A5")).Background(lipgloss.Color("#3B1D22"))

	focusedStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0F172A")).Background(lipgloss.Color("#5EEAD4"))
	focusedDangerStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(lipgloss.Color("#EF4444"))

	warnStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#F59E0B"))
	mutedTextStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#64748B"))

	var b strings.Builder
	var hits []MouseHitRegion
	col := 0
	actionIdx := 0
	for i, btn := range spec.Buttons {
		var text string
		if btn.Action == "" {
			text = btn.Label
		} else if ascii {
			text = "[" + btn.Label + "]"
		} else if btn.Active {
			text = " ● " + btn.Label + " "
		} else {
			text = " " + btn.Label + " "
		}
		w := ansi.StringWidth(text)
		sep := 0
		if i > 0 {
			sep = 1
		}
		if col+sep+w > spec.WrapWidth {
			break
		}
		if sep > 0 {
			b.WriteByte(' ')
			col++
		}
		startX := col
		if ascii {
			b.WriteString(text)
		} else if btn.Action == "" {
			if btn.Warning {
				b.WriteString(warnStyle.Render(text))
			} else {
				b.WriteString(mutedTextStyle.Render(text))
			}
		} else if !rowFocused {
			if btn.Danger {
				b.WriteString(dimDangerStyle.Render(text))
			} else if btn.Active {
				b.WriteString(dimActiveStyle.Render(text))
			} else {
				b.WriteString(dimNormalStyle.Render(text))
			}
		} else if actionIdx == focusedBtn {
			if btn.Danger {
				b.WriteString(focusedDangerStyle.Render(text))
			} else {
				b.WriteString(focusedStyle.Render(text))
			}
		} else if btn.Danger {
			b.WriteString(dangerStyle.Render(text))
		} else if btn.Active {
			b.WriteString(activeStyle.Render(text))
		} else {
			b.WriteString(normalStyle.Render(text))
		}
		col += w
		if btn.Action != "" {
			hits = append(hits, MouseHitRegion{
				Row:    spec.LocalRow,
				StartX: startX,
				EndX:   col,
				ItemID: spec.ItemID,
				Action: btn.Action,
			})
			actionIdx++
		}
	}
	return spec.Prefix + b.String(), hits
}

// renderInlineBashLines renders an expanded inline bash widget without the left
// transcript gutter bar. Returned hitRegions have Row relative to the widget
// (0-based) and X coordinates relative to the inner content (before gutter).
func renderInlineBashLines(
	item transcript.Item,
	runner string,
	bashStatus *BashWidgetStatus,
	sessionPause agent.PauseState,
	live *BashModalData,
	canTerminate bool,
	state *InlineBashState,
	wrapWidth int,
) ([]string, []MouseHitRegion, *actionBarSpec) {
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

	title := truncateSingleLine(renderCompactBashItem(item, runner, bashStatus, sessionPause, false), wrapWidth)
	lines := []string{title}
	var hits []MouseHitRegion

	// Control bar (row 1).
	itemID := string(item.ID)
	ctrlRow := len(lines)
	ctrlLine, ctrlHits, ctrlSpec := renderInlineBashControls(itemID, ctrlRow, data, state, wrapWidth, ascii)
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

	return lines, hits, &ctrlSpec
}

func renderInlineBashControls(itemID string, ctrlRow int, data BashModalData, state *InlineBashState, wrapWidth int, ascii bool) (string, []MouseHitRegion, actionBarSpec) {
	var buttons []actionBarButton
	if state.ConfirmTerminate && data.State == "running" && data.CanTerminate {
		buttons = []actionBarButton{
			{Label: "Terminate?", Warning: true},
			{Label: "Yes", Action: "bash_confirm_stop", Danger: true},
			{Label: "No", Action: "bash_cancel_stop"},
		}
	} else {
		buttons = []actionBarButton{
			{Label: "Mixed", Action: "bash_filter_mixed", Active: state.Filter == BashStreamFilterMixed},
			{Label: "Stdout", Action: "bash_filter_stdout", Active: state.Filter == BashStreamFilterStdout},
			{Label: "Stderr", Action: "bash_filter_stderr", Active: state.Filter == BashStreamFilterStderr},
			{Label: "Follow", Action: "bash_toggle_follow", Active: state.AutoFollow},
			{Label: "Cmd", Action: "bash_toggle_cmd", Active: state.ScriptExpanded},
			{Label: "▲", Action: "bash_scroll_up"},
			{Label: "▼", Action: "bash_scroll_down"},
		}
		if data.State == "running" && data.CanTerminate {
			buttons = append(buttons, actionBarButton{Label: "Stop", Action: "bash_request_stop", Danger: true})
		}
	}

	actionCount := 0
	for _, b := range buttons {
		if b.Action != "" {
			actionCount++
		}
	}
	if actionCount > 0 {
		state.FocusedChip = min(max(0, state.FocusedChip), actionCount-1)
	}
	spec := actionBarSpec{
		LocalRow:   ctrlRow,
		ItemID:     itemID,
		Buttons:    buttons,
		FocusedBtn: state.FocusedChip,
		WrapWidth:  wrapWidth,
	}
	line, hits := renderActionBarButtons(spec, false, ascii)
	return line, hits, spec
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

// SubagentWidgetInfo carries live subagent state for rendering expanded
// spawn_subagent tool widgets.
type SubagentWidgetInfo struct {
	SubagentID   string
	Status       string
	Background   bool
	PauseState   agent.PauseState
	Setup        *transcript.SubagentSetupInfo
	FinalMessage string
}

// OpenSubagentFocusMsg requests opening the given subagent session in Focus Mode.
type OpenSubagentFocusMsg struct {
	SubagentID string
}

func subagentInfoCacheFragment(info *SubagentWidgetInfo) string {
	if info == nil {
		return ""
	}
	bg := "0"
	if info.Background {
		bg = "1"
	}
	return info.SubagentID + "|" + info.Status + "|" + bg + "|" + string(info.PauseState) + "|" + info.FinalMessage + "|" + subagentSetupCacheKey(info.Setup)
}

const subfieldSubwidgetPrefix = "subfield:"

// SubfieldSpan records the row span of a collapsible subfield (e.g. "prompt",
// "result") relative to its parent widget's rendered lines.
type SubfieldSpan struct {
	Field    string
	Span     RowSpan
	Expanded bool
}

// SubfieldSubwidgetID returns the deterministic subwidget ID for a collapsible
// subfield inside itemID.
func SubfieldSubwidgetID(itemID, field string) string {
	return fmt.Sprintf("%s%s:%s", subfieldSubwidgetPrefix, itemID, field)
}

// ParseSubfieldSubwidgetID parses a subwidget ID created by SubfieldSubwidgetID.
func ParseSubfieldSubwidgetID(id string) (itemID, field string, ok bool) {
	if !strings.HasPrefix(id, subfieldSubwidgetPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(id, subfieldSubwidgetPrefix)
	sep := strings.LastIndexByte(rest, ':')
	if sep <= 0 || sep == len(rest)-1 {
		return "", "", false
	}
	return rest[:sep], rest[sep+1:], true
}

func subfieldExpandedCacheFragment(itemID string, expandedItems map[string]bool) string {
	if len(expandedItems) == 0 || itemID == "" {
		return ""
	}
	p := expandedItems[SubfieldSubwidgetID(itemID, "prompt")]
	r := expandedItems[SubfieldSubwidgetID(itemID, "result")]
	if !p && !r {
		return ""
	}
	return fmt.Sprintf("p=%t,r=%t", p, r)
}

type labeledSection struct {
	Label       string
	Content     string
	Collapsible bool
	Field       string
}

func subagentSetupSections(info *transcript.SubagentSetupInfo) []labeledSection {
	if info == nil {
		return nil
	}
	var sections []labeledSection
	if sid := strings.TrimSpace(safeTranscriptText(info.SessionID)); sid != "" {
		sections = append(sections, labeledSection{Label: "Session ID", Content: sid})
	}
	name := strings.TrimSpace(safeTranscriptText(info.ProfileName))
	if name == "" {
		name = "subagent"
	}
	if desc := strings.TrimSpace(safeTranscriptText(info.ProfileDescription)); desc != "" {
		sections = append(sections, labeledSection{Label: "Profile", Content: name + " — " + desc})
	} else {
		sections = append(sections, labeledSection{Label: "Profile", Content: name})
	}
	if task := strings.TrimSpace(safeTranscriptText(info.TaskDescription)); task != "" {
		sections = append(sections, labeledSection{Label: "Task", Content: task})
	}
	provider := strings.TrimSpace(safeTranscriptText(info.ProviderName))
	if provider == "" {
		provider = strings.TrimSpace(safeTranscriptText(info.ProviderKey))
	}
	modelID := strings.TrimSpace(safeTranscriptText(info.ModelID))
	var modelParts []string
	if modelID != "" {
		modelParts = append(modelParts, modelID)
	}
	if provider != "" {
		modelParts = append(modelParts, provider)
	}
	if ctxLabel := formatContextSize(info.ContextSize); ctxLabel != "" {
		modelParts = append(modelParts, ctxLabel+" ctx")
	}
	if len(modelParts) > 0 {
		sections = append(sections, labeledSection{Label: "Model", Content: strings.Join(modelParts, " · ")})
	}
	mode := "foreground"
	if info.Background {
		mode = "background"
	}
	if execID := strings.TrimSpace(safeTranscriptText(info.ExecutorID)); execID != "" {
		mode += " · Executor: " + execID
	}
	sections = append(sections, labeledSection{Label: "Mode", Content: mode})
	if len(info.AllowedTools) > 0 {
		tools := make([]string, 0, len(info.AllowedTools))
		for _, t := range info.AllowedTools {
			if cleaned := strings.TrimSpace(safeTranscriptText(t)); cleaned != "" {
				tools = append(tools, cleaned)
			}
		}
		if len(tools) > 0 {
			sections = append(sections, labeledSection{
				Label:   fmt.Sprintf("Tools (%d)", len(tools)),
				Content: strings.Join(tools, ", "),
			})
		}
	}
	if len(info.Permissions) > 0 {
		perms := make([]string, 0, len(info.Permissions))
		for _, p := range info.Permissions {
			if cleaned := strings.TrimSpace(safeTranscriptText(p)); cleaned != "" {
				perms = append(perms, cleaned)
			}
		}
		if len(perms) > 0 {
			sections = append(sections, labeledSection{Label: "Permissions", Content: strings.Join(perms, ", ")})
		}
	}
	if prompt := strings.TrimSpace(safeTranscriptText(info.Prompt)); prompt != "" {
		sections = append(sections, labeledSection{
			Label:       "Prompt",
			Content:     prompt,
			Collapsible: true,
			Field:       "prompt",
		})
	}
	return sections
}

func renderLabeledSections(itemID string, sections []labeledSection, expandedItems map[string]bool, wrapWidth int) ([]string, []SubfieldSpan) {
	if len(sections) == 0 {
		return nil, nil
	}
	wrapWidth = max(1, wrapWidth)
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	labelStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#38BDF8"))
	contentStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))

	renderLabel := func(s string) string {
		if ascii {
			return s
		}
		return labelStyle.Render(s)
	}
	renderContent := func(s string) string {
		if ascii {
			return s
		}
		return contentStyle.Render(s)
	}

	var out []string
	var spans []SubfieldSpan
	hasPrev := false
	prevExpanded := false

	for _, sec := range sections {
		currExpanded := true
		if sec.Collapsible {
			subID := SubfieldSubwidgetID(itemID, sec.Field)
			currExpanded = expandedItems != nil && expandedItems[subID]
		}
		if hasPrev && (prevExpanded || currExpanded) {
			out = append(out, "")
		}
		startRow := len(out)
		secWidth := wrapWidth
		if sec.Collapsible {
			// Reserve 1 extra cell for the tight nested second gutter bar.
			secWidth = max(1, wrapWidth-1)
		}
		if sec.Collapsible && !currExpanded {
			preview := strings.Join(strings.Fields(sec.Content), " ")
			line := renderLabel(sec.Label)
			if preview != "" {
				line += "  " + renderContent(preview)
			}
			out = append(out, truncateSingleLine(line, secWidth))
		} else {
			out = append(out, truncateSingleLine(renderLabel(sec.Label), secWidth))
			wrapped := strings.Split(sealANSILines(ansi.Wrap(sec.Content, secWidth, " ")), "\n")
			for _, wLine := range wrapped {
				if wLine == "" {
					out = append(out, "")
				} else {
					out = append(out, renderContent(wLine))
				}
			}
		}
		if sec.Collapsible {
			spans = append(spans, SubfieldSpan{
				Field:    sec.Field,
				Span:     RowSpan{Start: startRow, End: len(out)},
				Expanded: currExpanded,
			})
		}
		hasPrev = true
		prevExpanded = currExpanded
	}
	return out, spans
}

func renderExpandedSubagentSetupLines(itemID string, info *transcript.SubagentSetupInfo, expandedItems map[string]bool, wrapWidth int) ([]string, []SubfieldSpan) {
	if info == nil {
		return nil, nil
	}
	headerStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#E2E8F0"))
	title := renderStatusCircle(statusColorNeutral) + " " + headerStyle.Render("Subagent Setup")
	lines := []string{truncateSingleLine(title, wrapWidth), ""}
	bodyOffset := len(lines)
	bodyLines, spans := renderLabeledSections(itemID, subagentSetupSections(info), expandedItems, wrapWidth)
	lines = append(lines, bodyLines...)
	for i := range spans {
		spans[i].Span.Start += bodyOffset
		spans[i].Span.End += bodyOffset
	}
	return lines, spans
}

type spawnSubagentParsedResult struct {
	SubagentID string `json:"subagent_id"`
	Status     string `json:"status"`
	Output     string `json:"output"`
	Error      string `json:"error"`
}

type spawnSubagentParsedArgs struct {
	Prompt      string `json:"prompt"`
	Description string `json:"description"`
	Agent       string `json:"agent"`
	Model       string `json:"model"`
	Background  bool   `json:"background"`
}

func parseSpawnSubagentID(item transcript.Item) string {
	if item.Tool == nil || strings.TrimSpace(item.Tool.Result) == "" {
		return ""
	}
	var res spawnSubagentParsedResult
	if err := json.Unmarshal([]byte(item.Tool.Result), &res); err == nil {
		return strings.TrimSpace(res.SubagentID)
	}
	return ""
}

// resolveSpawnSubagentInfo resolves the subagent ID and live SubagentWidgetInfo
// for a spawn_subagent tool invocation. When the tool is still running in the
// foreground (Tool.Result is empty), it matches against live subagentInfos by
// prompt/description/profile, preferring active subagents.
func resolveSpawnSubagentInfo(item transcript.Item, subagentInfos map[string]SubagentWidgetInfo) (string, *SubagentWidgetInfo) {
	subagentID := parseSpawnSubagentID(item)
	if subagentID != "" {
		if subagentInfos != nil {
			if info, ok := subagentInfos[subagentID]; ok {
				copyInfo := info
				return subagentID, &copyInfo
			}
		}
		return subagentID, nil
	}
	if len(subagentInfos) == 0 || item.Tool == nil {
		return "", nil
	}
	var parsedArgs spawnSubagentParsedArgs
	if strings.TrimSpace(item.Tool.Arguments) != "" {
		_ = json.Unmarshal([]byte(item.Tool.Arguments), &parsedArgs)
	}
	wantPrompt := strings.TrimSpace(parsedArgs.Prompt)
	wantDesc := strings.TrimSpace(parsedArgs.Description)
	wantAgent := strings.TrimSpace(parsedArgs.Agent)

	ids := make([]string, 0, len(subagentInfos))
	for id := range subagentInfos {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	bestID := ""
	bestScore := -1
	activeCount := 0
	onlyActiveID := ""
	for _, id := range ids {
		info := subagentInfos[id]
		active := info.Status == "running" || info.Status == "waiting_for_subagent"
		if active {
			activeCount++
			onlyActiveID = id
		}
		if info.Setup == nil {
			continue
		}
		score := 0
		if wantPrompt != "" && strings.TrimSpace(info.Setup.Prompt) == wantPrompt {
			score += 10
		}
		if wantDesc != "" && strings.TrimSpace(info.Setup.TaskDescription) == wantDesc {
			score += 4
		}
		if wantAgent != "" && strings.TrimSpace(info.Setup.ProfileName) == wantAgent {
			score += 2
		}
		if score == 0 {
			continue
		}
		if active {
			score += 5
		}
		if score > bestScore {
			bestScore = score
			bestID = id
		}
	}
	if bestID == "" && item.State == transcript.StateRunning && activeCount == 1 {
		bestID = onlyActiveID
	}
	if bestID != "" {
		copyInfo := subagentInfos[bestID]
		return bestID, &copyInfo
	}
	return "", nil
}

func renderExpandedSpawnSubagentLines(
	item transcript.Item,
	runner string,
	sessionPause agent.PauseState,
	subagentInfos map[string]SubagentWidgetInfo,
	expandedItems map[string]bool,
	wrapWidth int,
) ([]string, []MouseHitRegion, []SubfieldSpan, *actionBarSpec) {
	wrapWidth = max(1, wrapWidth)
	ascii := lipgloss.ColorProfile() == termenv.Ascii

	var parsedRes spawnSubagentParsedResult
	if item.Tool != nil && strings.TrimSpace(item.Tool.Result) != "" {
		_ = json.Unmarshal([]byte(item.Tool.Result), &parsedRes)
	}
	var parsedArgs spawnSubagentParsedArgs
	if item.Tool != nil && strings.TrimSpace(item.Tool.Arguments) != "" {
		_ = json.Unmarshal([]byte(item.Tool.Arguments), &parsedArgs)
	}

	subagentID, liveInfo := resolveSpawnSubagentInfo(item, subagentInfos)

	// Build effective SubagentSetupInfo (preferring live setup, falling back to tool arguments).
	setup := &transcript.SubagentSetupInfo{
		SessionID:       subagentID,
		ProfileName:     strings.TrimSpace(parsedArgs.Agent),
		TaskDescription: strings.TrimSpace(parsedArgs.Description),
		Prompt:          strings.TrimSpace(parsedArgs.Prompt),
		ModelID:         strings.TrimSpace(parsedArgs.Model),
		Background:      parsedArgs.Background,
	}
	if liveInfo != nil && liveInfo.Setup != nil {
		copied := *liveInfo.Setup
		if copied.SessionID == "" {
			copied.SessionID = subagentID
		}
		setup = &copied
	}

	sections := subagentSetupSections(setup)

	// Append collapsible Result section (collapsed by default to 1-line preview).
	finalMsg := strings.TrimSpace(safeTranscriptText(parsedRes.Output))
	if finalMsg == "" && liveInfo != nil {
		finalMsg = strings.TrimSpace(safeTranscriptText(liveInfo.FinalMessage))
	}
	if finalMsg == "" {
		finalMsg = strings.TrimSpace(safeTranscriptText(parsedRes.Error))
	}
	if finalMsg == "" && item.Tool != nil {
		finalMsg = strings.TrimSpace(safeTranscriptText(item.Tool.Error))
	}
	if finalMsg != "" {
		sections = append(sections, labeledSection{
			Label:       "Result",
			Content:     finalMsg,
			Collapsible: true,
			Field:       "result",
		})
	} else if item.State == transcript.StateRunning || (liveInfo != nil && (liveInfo.Status == "running" || liveInfo.Status == "waiting_for_subagent")) {
		sections = append(sections, labeledSection{
			Label:       "Result",
			Content:     "(running…)",
			Collapsible: true,
			Field:       "result",
		})
	}

	title := truncateSingleLine(renderCompactSpawnSubagentItem(item, runner, liveInfo, sessionPause, false), wrapWidth)
	lines := []string{title}

	// Button bar (row 1): Open Session (or dimmed Starting… before ID arrives).
	var hits []MouseHitRegion
	var barSpec *actionBarSpec
	btnRow := len(lines)
	if subagentID != "" {
		spec := actionBarSpec{
			LocalRow: btnRow,
			ItemID:   string(item.ID),
			Buttons: []actionBarButton{
				{Label: "Open Session", Action: "open_subagent:" + subagentID},
			},
			FocusedBtn: 0,
			WrapWidth:  wrapWidth,
		}
		renderedBtn, btnHits := renderActionBarButtons(spec, false, ascii)
		lines = append(lines, renderedBtn)
		hits = append(hits, btnHits...)
		barSpec = &spec
	} else {
		pendingLabel := "Starting…"
		if ascii {
			pendingLabel = "[Starting…]"
		} else {
			pendingLabel = lipgloss.NewStyle().Foreground(lipgloss.Color("#64748B")).Render(" " + pendingLabel + " ")
		}
		lines = append(lines, truncateSingleLine(pendingLabel, wrapWidth))
	}

	lines = append(lines, "")
	bodyOffset := len(lines)
	bodyLines, spans := renderLabeledSections(string(item.ID), sections, expandedItems, wrapWidth)
	lines = append(lines, bodyLines...)
	for i := range spans {
		spans[i].Span.Start += bodyOffset
		spans[i].Span.End += bodyOffset
	}
	return lines, hits, spans, barSpec
}
