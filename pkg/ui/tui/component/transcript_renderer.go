package component

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

type RowSpan struct {
	Start int
	End   int
}

type RenderedTranscript struct {
	Content  string
	ItemRows map[string]RowSpan
}

type transcriptRenderCache struct {
	items  map[transcript.ItemID]transcriptRenderCacheEntry
	groups map[string]transcriptGroupRenderCacheEntry
}

type transcriptGroupRenderCacheEntry struct {
	key        string
	wrapped    string
	rowCount   int
	headerRows int
	childSpans []groupChildSpan
}

type groupChildSpan struct {
	itemID string
	start  int
	end    int
}

type transcriptRenderCacheKey struct {
	kind                transcript.Kind
	state               transcript.State
	stateful            bool
	text                string
	runner              string
	model               string
	provider            string
	tool                bool
	callID              string
	name                string
	arguments           string
	intent              string
	result              string
	error               string
	bashState           string
	bashBackground      bool
	subagentSetup       string
	reasoningElapsedSec int
	reasoningFinished   bool
	width               int
	selected            bool
	selectedTableIndex  int
	highlighted         bool
	expanded            bool
	collapsed           bool
	streamingSpinner    bool
}

type transcriptRenderCacheEntry struct {
	key        transcriptRenderCacheKey
	wrapped    string
	visible    bool
	rowCount   int
	tableSpans []MarkdownTableSpan
}

type transcriptRenderOptions struct {
	runner               string
	liveStatus           string
	highlightItemID      string
	showStreamingSpinner bool
	groupTools           bool
	bashStates           map[string]BashWidgetStatus
	now                  time.Time
}

func RenderTranscript(snapshot transcript.Snapshot, width int) (RenderedTranscript, error) {
	return renderTranscriptWithState(snapshot, width, "", nil, nil)
}

func renderTranscriptWithState(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool) (RenderedTranscript, error) {
	return renderTranscriptWithCache(snapshot, width, selectedItemID, expandedItems, collapsedItems, nil)
}

func renderTranscriptWithCache(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache) (RenderedTranscript, error) {
	return renderTranscriptWithCacheAndRunner(snapshot, width, selectedItemID, expandedItems, collapsedItems, cache, "[runner]")
}

func renderTranscriptWithCacheAndRunner(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache, runner string) (RenderedTranscript, error) {
	return renderTranscriptWithOptions(snapshot, width, selectedItemID, expandedItems, collapsedItems, cache, transcriptRenderOptions{runner: runner})
}

func renderTranscriptWithOptions(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache, opts transcriptRenderOptions) (RenderedTranscript, error) {
	runner := opts.runner
	now := opts.now
	if now.IsZero() {
		now = time.Now()
	}
	if width <= 0 {
		return RenderedTranscript{}, fmt.Errorf("render width must be positive")
	}
	if err := snapshot.Validate(); err != nil {
		return RenderedTranscript{}, fmt.Errorf("validate transcript snapshot: %w", err)
	}

	var content strings.Builder
	itemRows := make(map[string]RowSpan)
	row := 0
	visibleItemCount := 0
	var streamingItemID transcript.ItemID
	if opts.showStreamingSpinner && strings.TrimSpace(opts.liveStatus) == "" {
		streamingItemID = latestVisibleStreamingItemID(snapshot.Items)
	}
	var blocks []transcriptRenderBlock
	if opts.groupTools {
		blocks = groupTranscriptItems(snapshot.Items)
	} else {
		blocks = make([]transcriptRenderBlock, len(snapshot.Items))
		for i := range snapshot.Items {
			blocks[i] = transcriptRenderBlock{Item: &snapshot.Items[i]}
		}
	}
	for _, block := range blocks {
		if block.Group != nil {
			entry := renderToolGroupCached(*block.Group, width, selectedItemID, expandedItems, cache, runner, opts.bashStates)
			if visibleItemCount > 0 {
				content.WriteString("\n\n")
				row++
			} else {
				content.WriteString("\n")
				row++
			}
			start := row
			content.WriteString(entry.wrapped)
			row += entry.rowCount
			itemRows[block.Group.ID] = RowSpan{Start: start, End: start + entry.headerRows}
			for _, child := range entry.childSpans {
				itemRows[child.itemID] = RowSpan{Start: start + child.start, End: start + child.end}
			}
			visibleItemCount++
			continue
		}
		item := *block.Item
		itemID := string(item.ID)
		expanded, collapsed := expandedItems[itemID], collapsedItems[itemID]
		selected := itemID == selectedItemID
		selectedTableIndex := -1
		if selItemID, idx, ok := ParseTableSubwidgetID(selectedItemID); ok && selItemID == itemID {
			selectedTableIndex = idx
		}
		streamingSpinner := streamingItemID != "" && item.ID == streamingItemID
		highlighted := opts.highlightItemID != "" && string(item.ID) == opts.highlightItemID
		bashStatus := effectiveBashStatus(item, opts.bashStates)
		key := transcriptRenderCacheKeyFor(item, width, selected, selectedTableIndex, highlighted, expanded, collapsed, runner, streamingSpinner, bashStatus, now)
		entry, cached := transcriptRenderCacheEntry{}, false
		if cache != nil {
			entry, cached = cache.items[item.ID]
		}
		if !cached || entry.key != key {
			text, visible := renderTranscriptItemWithBash(item, expanded, collapsed, runner, bashStatus)
			if visible {
				var wrapped string
				var tableSpans []MarkdownTableSpan
				if item.Kind == transcript.KindUserMessage {
					wrapped = renderUserMessageBlock(item, width, highlighted)
				} else {
					edgeColor, edgeGlyph := transcriptEdgeWithBash(item, selected, bashStatus)
					hasEdge := edgeGlyph != "" && width >= 3
					spinnerText, spinnerWidth := normalizedSpinnerText(runner)
					useStreamingSpinner := streamingSpinner && width >= spinnerWidth+2
					gutterWidth := 0
					if hasEdge {
						gutterWidth = 2
					}
					if useStreamingSpinner && spinnerWidth+1 > gutterWidth {
						gutterWidth = spinnerWidth + 1
					}
					wrapWidth := max(1, width-gutterWidth)
					if item.Kind == transcript.KindAssistantText {
						wrapped, tableSpans = renderMarkdownWithTables(text, wrapWidth, lipgloss.NewStyle(), false, selectedTableIndex, true)
					} else if item.Kind == transcript.KindReasoning {
						baseStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
						title := renderReasoningTitle(item, text, now)
						prefixWrapped := sealANSILines(ansi.Wrap(title, wrapWidth, " "))
						if collapsed {
							wrapped = prefixWrapped
						} else {
							bodyWrapped, spans := renderMarkdownWithTables(text, wrapWidth, baseStyle, true, selectedTableIndex, true)
							prefixRows := strings.Count(prefixWrapped, "\n") + 1
							for i := range spans {
								spans[i].Span.Start += prefixRows + 1
								spans[i].Span.End += prefixRows + 1
							}
							tableSpans = spans
							wrapped = prefixWrapped + "\n\n" + bodyWrapped
						}
					} else {
						wrapped = sealANSILines(ansi.Wrap(text, wrapWidth, " "))
					}
					if hasEdge || useStreamingSpinner {
						edgeCell := " "
						if hasEdge && lipgloss.ColorProfile() != termenv.Ascii {
							edgeCell = lipgloss.NewStyle().Foreground(lipgloss.Color(edgeColor)).Render(edgeGlyph)
						}
						spinnerCell := spinnerText
						if useStreamingSpinner && lipgloss.ColorProfile() != termenv.Ascii {
							spinnerCell = spinnerStyle.Render(spinnerText)
						}
						lines := strings.Split(wrapped, "\n")
						for index := range lines {
							if index == 0 && useStreamingSpinner {
								pad := max(1, gutterWidth-spinnerWidth)
								lines[index] = spinnerCell + strings.Repeat(" ", pad) + lines[index]
							} else if hasEdge {
								pad := max(1, gutterWidth-1)
								lines[index] = edgeCell + strings.Repeat(" ", pad) + lines[index]
							} else {
								lines[index] = strings.Repeat(" ", gutterWidth) + lines[index]
							}
						}
						wrapped = strings.Join(lines, "\n")
					}
				}
				entry = transcriptRenderCacheEntry{
					key:        key,
					wrapped:    wrapped,
					visible:    true,
					rowCount:   strings.Count(wrapped, "\n") + 1,
					tableSpans: tableSpans,
				}
			} else {
				entry = transcriptRenderCacheEntry{key: key}
			}
			if cache != nil {
				if cache.items == nil {
					cache.items = make(map[transcript.ItemID]transcriptRenderCacheEntry)
				}
				cache.items[item.ID] = entry
			}
		}
		if !entry.visible {
			continue
		}
		if visibleItemCount > 0 {
			content.WriteString("\n\n")
			row++
		} else {
			content.WriteString("\n")
			row++
		}
		start := row
		content.WriteString(entry.wrapped)
		row += entry.rowCount
		itemRows[string(item.ID)] = RowSpan{Start: start, End: row}
		for _, ts := range entry.tableSpans {
			itemRows[TableSubwidgetID(itemID, ts.Index)] = RowSpan{
				Start: start + ts.Span.Start,
				End:   start + ts.Span.End,
			}
		}
		visibleItemCount++
	}
	if statusBlock := renderLiveStatusBlock(opts.liveStatus, runner, width); statusBlock != "" {
		if visibleItemCount > 0 {
			content.WriteString("\n\n")
		} else {
			content.WriteString("\n")
		}
		content.WriteString(statusBlock)
	}
	return RenderedTranscript{Content: content.String(), ItemRows: itemRows}, nil
}

func normalizedSpinnerText(runner string) (string, int) {
	spinnerText := strings.TrimSpace(ansi.Strip(runner))
	if spinnerText == "" {
		spinnerText = "⠋"
	}
	return spinnerText, ansi.StringWidth(spinnerText)
}

func isReasoningStreaming(item transcript.Item) bool {
	return item.Kind == transcript.KindReasoning && item.State == transcript.StateStreaming && item.FinishedAt == nil
}

// shortcut: UTF-8 byte/4 estimate; upgrade if providers emit per-chunk reasoning token usage
func estimateReasoningTokens(text string) int {
	if text == "" {
		return 0
	}
	return max(1, (len(text)+3)/4)
}

func formatCompactTokenEstimate(tokens int) string {
	if tokens <= 1 {
		return "~1 token"
	}
	if tokens < 1000 {
		return fmt.Sprintf("~%d tokens", tokens)
	}
	k := strings.TrimSuffix(fmt.Sprintf("%.1f", float64(tokens)/1000.0), ".0")
	return fmt.Sprintf("~%sk tokens", k)
}

func formatReasoningDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "<1s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return fmt.Sprintf("%dm %ds", int(d/time.Minute), int((d%time.Minute)/time.Second))
}

func reasoningDuration(item transcript.Item, now time.Time) (time.Duration, bool) {
	if item.StartedAt == nil {
		return 0, false
	}
	end := now
	if item.FinishedAt != nil {
		end = *item.FinishedAt
	}
	d := end.Sub(*item.StartedAt)
	if d < 0 {
		d = 0
	}
	return d, true
}

func renderReasoningTitle(item transcript.Item, rawText string, now time.Time) string {
	active := isReasoningStreaming(item)
	label := "Thought"
	if active {
		label = "Thinking..."
	}
	var parts []string
	if d, ok := reasoningDuration(item, now); ok {
		parts = append(parts, formatReasoningDuration(d))
	}
	if tokens := estimateReasoningTokens(rawText); tokens > 0 {
		parts = append(parts, formatCompactTokenEstimate(tokens))
	}
	statusPrefix := ""
	if !active {
		switch item.State {
		case transcript.StateCanceled:
			statusPrefix = "canceled"
		case transcript.StateFailed:
			statusPrefix = "failed"
		case transcript.StateIncomplete:
			statusPrefix = "incomplete"
		}
	}
	meta := ""
	if statusPrefix != "" && len(parts) > 0 {
		meta = fmt.Sprintf(" (%s · %s)", statusPrefix, strings.Join(parts, ", "))
	} else if statusPrefix != "" {
		meta = fmt.Sprintf(" (%s)", statusPrefix)
	} else if len(parts) > 0 {
		meta = fmt.Sprintf(" (%s)", strings.Join(parts, ", "))
	}
	titleStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))
	metaStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	if meta == "" {
		return titleStyle.Render(label)
	}
	return titleStyle.Render(label) + metaStyle.Render(meta)
}

func latestVisibleStreamingItemID(items []transcript.Item) transcript.ItemID {
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		if !transcriptItemVisible(item) {
			continue
		}
		if item.Kind == transcript.KindReasoning {
			if isReasoningStreaming(item) {
				return item.ID
			}
			return ""
		}
		if item.Kind == transcript.KindAssistantText && item.State == transcript.StateStreaming {
			return item.ID
		}
		return ""
	}
	return ""
}

func transcriptItemVisible(item transcript.Item) bool {
	switch item.Kind {
	case transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindReasoning:
		return safeTranscriptText(item.Text) != ""
	case transcript.KindToolInvocation:
		return item.Tool != nil
	case transcript.KindNotice:
		return strings.TrimSpace(safeTranscriptText(item.Text)) != ""
	case transcript.KindSubagentSetup:
		return item.SubagentSetup != nil
	default:
		return false
	}
}

func renderLiveStatusBlock(status, runner string, width int) string {
	text := strings.TrimSpace(safeTranscriptText(status))
	if text == "" || width <= 0 {
		return ""
	}
	statusStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	spinnerText, spinnerWidth := normalizedSpinnerText(runner)
	hasPrefix := width >= spinnerWidth+2
	wrapWidth := width
	if hasPrefix {
		wrapWidth = width - spinnerWidth - 1
	}
	wrapped := sealANSILines(ansi.Wrap(statusStyle.Render(text), max(1, wrapWidth), " "))
	if !hasPrefix {
		return wrapped
	}
	prefix := spinnerText
	if lipgloss.ColorProfile() != termenv.Ascii {
		prefix = spinnerStyle.Render(spinnerText)
	}
	indent := strings.Repeat(" ", spinnerWidth+1)
	lines := strings.Split(wrapped, "\n")
	for index := range lines {
		if index == 0 {
			lines[index] = prefix + " " + lines[index]
		} else {
			lines[index] = indent + lines[index]
		}
	}
	return strings.Join(lines, "\n")
}

func effectiveBashStatus(item transcript.Item, bashStates map[string]BashWidgetStatus) *BashWidgetStatus {
	if item.Kind != transcript.KindToolInvocation || item.Tool == nil || item.Tool.Name != "bash" {
		return nil
	}
	if bashStates != nil {
		if st, ok := bashStates[item.Tool.CallID]; ok {
			copySt := st
			return &copySt
		}
	}
	if item.Tool.BashState != "" {
		return &BashWidgetStatus{
			JobID:    item.Tool.BashJobID,
			State:    item.Tool.BashState,
			ExitCode: item.Tool.BashExitCode,
		}
	}
	return nil
}

func transcriptRenderCacheKeyFor(item transcript.Item, width int, selected bool, selectedTableIndex int, highlighted, expanded, collapsed bool, runner string, streamingSpinner bool, bashStatus *BashWidgetStatus, now time.Time) transcriptRenderCacheKey {
	key := transcriptRenderCacheKey{
		kind: item.Kind, state: item.State, stateful: item.Stateful, text: item.Text, width: width,
		selected: selected, selectedTableIndex: selectedTableIndex, highlighted: highlighted, expanded: expanded, collapsed: collapsed, streamingSpinner: streamingSpinner,
		reasoningElapsedSec: -1,
	}
	if item.Kind == transcript.KindReasoning {
		key.reasoningFinished = !isReasoningStreaming(item)
		if d, ok := reasoningDuration(item, now); ok {
			key.reasoningElapsedSec = int(d / time.Second)
		}
	}
	if item.Kind == transcript.KindUserMessage {
		key.model = item.Model
		key.provider = item.Provider
	}
	if streamingSpinner {
		key.runner = runner
	}
	if item.Kind == transcript.KindNotice && item.Stateful && item.State == transcript.StateRunning {
		key.runner = runner
	}
	if item.Tool != nil {
		key.tool = true
		key.callID = item.Tool.CallID
		key.name = item.Tool.Name
		key.arguments = item.Tool.Arguments
		key.intent = item.Tool.Intent
		key.result = item.Tool.Result
		key.error = item.Tool.Error
		if bashStatus != nil {
			key.bashState = bashStatus.State
			key.bashBackground = bashStatus.Background
		}
		if item.State == transcript.StateRunning || (bashStatus != nil && bashStatus.State == "running") {
			key.runner = runner
		}
	}
	if item.SubagentSetup != nil {
		key.subagentSetup = subagentSetupCacheKey(item.SubagentSetup)
	}
	return key
}

func renderUserMessageBlock(item transcript.Item, width int, highlighted bool) string {
	contentWidth, accentWidth, padding := inputHorizontalLayout(width)
	text := sealANSILines(ansi.Wrap(safeTranscriptText(item.Text), contentWidth, " "))
	textRows := strings.Split(text, "\n")
	footer := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render(inputFooterText(item.Model, item.Provider, contentWidth))
	rows := make([]string, 0, len(textRows)+5)
	if highlighted {
		banner := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#F59E0B")).Render("▶ REWIND TARGET")
		rows = append(rows, banner)
	} else {
		rows = append(rows, "")
	}
	rows = append(rows, textRows...)
	rows = append(rows, "", footer, "")
	accentColor := inputAccentFocused
	if highlighted {
		accentColor = "#F59E0B"
	}
	for index := range rows {
		rows[index] = userMessageSurfaceRow(accentWidth, padding, contentWidth, accentColor, rows[index])
	}
	return strings.Join(rows, "\n")
}

func userMessageSurfaceRow(accentWidth, padding, contentWidth int, accentColor, content string) string {
	content = ansi.Truncate(content, contentWidth, "")
	remaining := max(0, contentWidth-ansi.StringWidth(content))
	var row strings.Builder
	if accentWidth > 0 {
		glyph := "▌"
		if lipgloss.ColorProfile() == termenv.Ascii {
			glyph = " "
		}
		edge := lipgloss.NewStyle().Foreground(lipgloss.Color(accentColor)).Background(lipgloss.Color(inputBackground)).Render(glyph)
		row.WriteString(edge)
	}
	if padding > 0 {
		row.WriteString(inputSurface(strings.Repeat(" ", padding)))
	}
	styledContent := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render(content)
	row.WriteString(inputSurface(styledContent + strings.Repeat(" ", remaining)))
	if padding > 0 {
		row.WriteString(inputSurface(strings.Repeat(" ", padding)))
	}
	return row.String()
}

func renderTranscriptItem(item transcript.Item, expanded, collapsed bool, runner string) (string, bool) {
	return renderTranscriptItemWithBash(item, expanded, collapsed, runner, nil)
}

func renderTranscriptItemWithBash(item transcript.Item, expanded, collapsed bool, runner string, bashStatus *BashWidgetStatus) (string, bool) {
	switch item.Kind {
	case transcript.KindUserMessage:
		text := safeTranscriptText(item.Text)
		return text, text != ""
	case transcript.KindAssistantText:
		text := safeTranscriptText(item.Text)
		return text, text != ""
	case transcript.KindReasoning:
		text := safeTranscriptText(item.Text)
		if text == "" {
			return "", false
		}
		return text, true
	case transcript.KindToolInvocation:
		if item.Tool == nil {
			return "", false
		}
		if item.Tool.Name == "bash" {
			return renderCompactBashItem(item, runner, bashStatus), true
		}
		summary := toolSummary(item, runner)
		if expanded {
			lines := []string{summary, "Arguments:", safeTranscriptText(item.Tool.Arguments)}
			if item.Tool.Result != "" {
				lines = append(lines, "Result:", safeTranscriptText(item.Tool.Result))
			}
			if item.Tool.Error != "" {
				lines = append(lines, "Error:", safeTranscriptText(item.Tool.Error))
			}
			return strings.Join(lines, "\n"), true
		}
		switch item.State {
		case transcript.StateRunning:
			return "\x1b[93m" + summary + "\x1b[0m", true
		case transcript.StateSucceeded:
			return "\x1b[32m" + summary + "\x1b[0m", true
		default:
			return "\x1b[31m" + summary + "\x1b[0m", true
		}
	case transcript.KindNotice:
		text := safeTranscriptText(item.Text)
		if strings.TrimSpace(text) == "" {
			return "", false
		}
		if item.Stateful {
			return renderStatefulNotice(text, item.State, runner), true
		}
		return renderPlainNotice(text, item.State), true
	case transcript.KindSubagentSetup:
		if item.SubagentSetup == nil {
			return "", false
		}
		return renderSubagentSetupItem(item.SubagentSetup, collapsed), true
	default:
		return "", false
	}
}

func subagentSetupCacheKey(info *transcript.SubagentSetupInfo) string {
	if info == nil {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%t\x00%s",
		info.ProfileName,
		info.ProfileDescription,
		info.TaskDescription,
		info.Prompt,
		info.ProviderKey,
		info.ProviderName,
		info.ModelID,
		info.ContextSize,
		strings.Join(info.AllowedTools, ","),
		strings.Join(info.Permissions, ","),
		info.Background,
		info.ExecutorID,
	)
}

func formatContextSize(tokens int) string {
	if tokens <= 0 {
		return ""
	}
	if tokens >= 1000000 && tokens%1000000 == 0 {
		return fmt.Sprintf("%dM", tokens/1000000)
	}
	if tokens >= 1000 && tokens%1000 == 0 {
		return fmt.Sprintf("%dk", tokens/1000)
	}
	if tokens >= 1000 {
		return fmt.Sprintf("%.1fk", float64(tokens)/1000.0)
	}
	return fmt.Sprintf("%d", tokens)
}

func renderSubagentSetupItem(info *transcript.SubagentSetupInfo, collapsed bool) string {
	if info == nil {
		return ""
	}
	headerStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#38BDF8"))
	labelStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	valueStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("252"))

	name := strings.TrimSpace(safeTranscriptText(info.ProfileName))
	if name == "" {
		name = "subagent"
	}
	provider := strings.TrimSpace(safeTranscriptText(info.ProviderName))
	if provider == "" {
		provider = strings.TrimSpace(safeTranscriptText(info.ProviderKey))
	}
	modelID := strings.TrimSpace(safeTranscriptText(info.ModelID))

	if collapsed {
		parts := []string{"▸ Subagent Setup", name}
		if modelID != "" {
			if provider != "" {
				parts = append(parts, fmt.Sprintf("%s (%s)", modelID, provider))
			} else {
				parts = append(parts, modelID)
			}
		} else if provider != "" {
			parts = append(parts, provider)
		}
		if len(info.AllowedTools) > 0 {
			parts = append(parts, fmt.Sprintf("%d tools", len(info.AllowedTools)))
		}
		return headerStyle.Render(strings.Join(parts, " · "))
	}

	lines := []string{headerStyle.Render("▾ Subagent Setup")}

	profileDesc := strings.TrimSpace(safeTranscriptText(info.ProfileDescription))
	if profileDesc != "" {
		lines = append(lines, labelStyle.Render("Profile: ")+valueStyle.Render(name+" — "+profileDesc))
	} else {
		lines = append(lines, labelStyle.Render("Profile: ")+valueStyle.Render(name))
	}
	if taskDesc := strings.TrimSpace(safeTranscriptText(info.TaskDescription)); taskDesc != "" {
		lines = append(lines, labelStyle.Render("Task: ")+valueStyle.Render(taskDesc))
	}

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
		lines = append(lines, labelStyle.Render("Model: ")+valueStyle.Render(strings.Join(modelParts, " · ")))
	}

	mode := "foreground"
	if info.Background {
		mode = "background"
	}
	modeValue := mode
	if execID := strings.TrimSpace(safeTranscriptText(info.ExecutorID)); execID != "" {
		modeValue += " · Executor: " + execID
	}
	lines = append(lines, labelStyle.Render("Mode: ")+valueStyle.Render(modeValue))

	if len(info.AllowedTools) > 0 {
		tools := make([]string, 0, len(info.AllowedTools))
		for _, t := range info.AllowedTools {
			if cleaned := strings.TrimSpace(safeTranscriptText(t)); cleaned != "" {
				tools = append(tools, cleaned)
			}
		}
		if len(tools) > 0 {
			lines = append(lines, labelStyle.Render(fmt.Sprintf("Tools (%d): ", len(tools)))+valueStyle.Render(strings.Join(tools, ", ")))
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
			lines = append(lines, labelStyle.Render("Permissions: ")+valueStyle.Render(strings.Join(perms, ", ")))
		}
	}

	if prompt := strings.TrimSpace(safeTranscriptText(info.Prompt)); prompt != "" {
		lines = append(lines, labelStyle.Render("Prompt:"))
		lines = append(lines, valueStyle.Render(prompt))
	}

	return strings.Join(lines, "\n")
}

func renderCompactBashItem(item transcript.Item, runner string, bashStatus *BashWidgetStatus) string {
	intent := safeTranscriptText(item.Tool.Intent)
	if strings.TrimSpace(intent) == "" {
		intent = "Run bash command"
	}
	if bashStatus != nil {
		switch bashStatus.State {
		case "running":
			badge := ""
			if bashStatus.Background {
				badge = " [bg running]"
			}
			return "\x1b[93m" + runner + "  " + intent + badge + "\x1b[0m"
		case "succeeded":
			return "\x1b[32m✅  " + intent + "\x1b[0m"
		case "terminated":
			return "\x1b[31m⏹  " + intent + " (terminated)\x1b[0m"
		case "canceled":
			return "\x1b[31m⏹  " + intent + " (canceled)\x1b[0m"
		case "incomplete":
			return "\x1b[31m⚠  " + intent + " (incomplete)\x1b[0m"
		case "failed":
			suffix := ""
			if bashStatus.ExitCode != nil {
				suffix = fmt.Sprintf(" (exit %d)", *bashStatus.ExitCode)
			}
			return "\x1b[31m❌  " + intent + suffix + "\x1b[0m"
		}
	}
	summary := toolSummary(item, runner)
	switch item.State {
	case transcript.StateRunning:
		return "\x1b[93m" + summary + "\x1b[0m"
	case transcript.StateSucceeded:
		return "\x1b[32m" + summary + "\x1b[0m"
	default:
		return "\x1b[31m" + summary + "\x1b[0m"
	}
}

func transcriptEdge(item transcript.Item, selected bool) (string, string) {
	return transcriptEdgeWithBash(item, selected, nil)
}

func transcriptEdgeWithBash(item transcript.Item, selected bool, bashStatus *BashWidgetStatus) (string, string) {
	if selected {
		return inputAccentFocused, "▌"
	}
	if bashStatus != nil && item.Kind == transcript.KindToolInvocation && item.Tool != nil && item.Tool.Name == "bash" {
		switch bashStatus.State {
		case "running":
			return "#854D0E", "▎"
		case "succeeded":
			return "#166534", "▎"
		case "failed", "terminated", "canceled", "incomplete":
			return "#7F1D1D", "▎"
		}
	}
	color := ""
	switch item.Kind {
	case transcript.KindReasoning:
		color = inputBackground
	case transcript.KindSubagentSetup:
		color = "#0284C7"
	case transcript.KindToolInvocation:
		switch item.State {
		case transcript.StateRunning:
			color = "#854D0E"
		case transcript.StateSucceeded:
			color = "#166534"
		case transcript.StateFailed, transcript.StateCanceled, transcript.StateIncomplete:
			color = "#7F1D1D"
		}
	case transcript.KindNotice:
		if item.Stateful {
			switch item.State {
			case transcript.StateRunning:
				color = "#854D0E"
			case transcript.StateSucceeded:
				color = "#166534"
			case transcript.StateFailed, transcript.StateCanceled, transcript.StateIncomplete:
				color = "#7F1D1D"
			}
		} else {
			color = plainNoticeSpecFor(safeTranscriptText(item.Text), item.State).edgeColor
		}
	}
	if color == "" {
		return "", ""
	}
	return color, "▎"
}

type plainNoticeSpec struct {
	edgeColor string
	icon      string
	ansiColor string
}

func cleanNoticeText(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.Contains(trimmed, "\n") && hasSingleOuterBrackets(trimmed) {
		if inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1]); inner != "" {
			return inner
		}
	}
	return text
}

func hasSingleOuterBrackets(text string) bool {
	if len(text) < 2 || text[0] != '[' || text[len(text)-1] != ']' {
		return false
	}
	depth := 0
	for index := 0; index < len(text); index++ {
		switch text[index] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 && index != len(text)-1 {
				return false
			}
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func plainNoticeSpecFor(text string, state transcript.State) plainNoticeSpec {
	cleaned := strings.TrimSpace(cleanNoticeText(text))
	switch {
	case state == transcript.StateFailed || state == transcript.StateIncomplete:
		return plainNoticeSpec{edgeColor: "#7F1D1D", icon: "✗", ansiColor: "\x1b[31m"}
	case state == transcript.StateCanceled:
		return plainNoticeSpec{edgeColor: "#854D0E", icon: "⊘", ansiColor: "\x1b[93m"}
	case strings.HasPrefix(cleaned, "Provider unavailable:"),
		strings.HasPrefix(cleaned, "Error:"),
		strings.HasPrefix(cleaned, "Turn failed"),
		strings.HasPrefix(cleaned, "Compaction failed"):
		return plainNoticeSpec{edgeColor: "#7F1D1D", icon: "✗", ansiColor: "\x1b[31m"}
	case strings.HasPrefix(cleaned, "Turn canceled"),
		strings.HasPrefix(cleaned, "Compaction canceled"):
		return plainNoticeSpec{edgeColor: "#854D0E", icon: "⊘", ansiColor: "\x1b[93m"}
	case strings.HasPrefix(cleaned, "Auto-compaction skipped"),
		strings.HasPrefix(cleaned, "Warning:"):
		return plainNoticeSpec{edgeColor: "#854D0E", icon: "!", ansiColor: "\x1b[93m"}
	case cleaned == "Conversation compacted":
		return plainNoticeSpec{edgeColor: "#166534", icon: "✓", ansiColor: "\x1b[32m"}
	default:
		return plainNoticeSpec{edgeColor: "#475569", icon: "•", ansiColor: "\x1b[38;5;245m"}
	}
}

func renderPlainNotice(text string, state transcript.State) string {
	cleaned := cleanNoticeText(text)
	spec := plainNoticeSpecFor(text, state)
	body := spec.icon + "  " + cleaned
	return spec.ansiColor + body + "\x1b[0m"
}

func renderStatefulNotice(text string, state transcript.State, runner string) string {
	header, rest, hasRest := strings.Cut(text, "\n")
	switch state {
	case transcript.StateRunning:
		out := "\x1b[93m" + statefulNoticeRunnerPrefix(runner) + " " + header + "\x1b[0m"
		if hasRest {
			out += "\n" + rest
		}
		return out
	case transcript.StateSucceeded:
		out := "\x1b[32m[✓] " + header + "\x1b[0m"
		if hasRest {
			out += "\n" + rest
		}
		return out
	default:
		return "\x1b[31m[✗] " + text + "\x1b[0m"
	}
}

func statefulNoticeRunnerPrefix(runner string) string {
	trimmed := strings.TrimSpace(runner)
	if trimmed == "" {
		return "[runner]"
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		return trimmed
	}
	return "[" + trimmed + "]"
}

func toolSummary(item transcript.Item, runner string) string {
	intent := safeTranscriptText(item.Tool.Intent)
	if strings.TrimSpace(intent) == "" {
		name := safeTranscriptText(item.Tool.Name)
		if name == "" {
			intent = "Use tool"
		} else {
			intent = "Use tool " + name
		}
	}
	switch item.State {
	case transcript.StateRunning:
		return runner + "  " + intent
	case transcript.StateSucceeded:
		return "✅  " + intent
	case transcript.StateFailed:
		message := "❌  " + intent
		if item.Tool.Error != "" {
			message += ": " + safeTranscriptText(item.Tool.Error)
		}
		return message
	case transcript.StateCanceled:
		return "❌  " + intent + " (canceled)"
	case transcript.StateIncomplete:
		return "❌  " + intent + " (incomplete)"
	default:
		return intent
	}
}

func safeTranscriptText(text string) string {
	text = ansi.Strip(text)
	var safe strings.Builder
	for _, character := range text {
		if unicode.IsControl(character) && character != '\n' {
			continue
		}
		safe.WriteRune(character)
	}
	return safe.String()
}

func sealANSILines(wrapped string) string {
	if !strings.Contains(wrapped, "\x1b[") || !strings.Contains(wrapped, "\n") {
		return wrapped
	}
	lines := strings.Split(wrapped, "\n")
	active := ""
	for index, line := range lines {
		lineStartActive := active
		active = advanceANSIState(active, line)
		if ansi.Strip(line) == "" {
			lines[index] = ""
			continue
		}
		if lineStartActive != "" && !strings.HasPrefix(line, "\x1b[0m") && !strings.HasPrefix(line, "\x1b[m") && !strings.HasPrefix(line, lineStartActive) {
			line = lineStartActive + line
		}
		if active != "" && !strings.HasSuffix(line, "\x1b[0m") && !strings.HasSuffix(line, "\x1b[m") {
			line += "\x1b[0m"
		}
		lines[index] = line
	}
	return strings.Join(lines, "\n")
}

func advanceANSIState(active, line string) string {
	for index := 0; index < len(line); {
		escapeIndex := strings.Index(line[index:], "\x1b[")
		if escapeIndex < 0 {
			break
		}
		start := index + escapeIndex
		end := start + 2
		for end < len(line) && ((line[end] >= '0' && line[end] <= '9') || line[end] == ';') {
			end++
		}
		if end < len(line) && line[end] == 'm' {
			seq := line[start : end+1]
			if seq == "\x1b[0m" || seq == "\x1b[m" {
				active = ""
			} else {
				active += seq
			}
			index = end + 1
			continue
		}
		index = start + 2
	}
	return active
}
