package component

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

type toolGroupCategory string

const (
	toolCategoryExplore toolGroupCategory = "explore"
	toolCategoryEdit    toolGroupCategory = "edit"
	toolCategoryCommand toolGroupCategory = "command"
	toolCategoryOther   toolGroupCategory = "other"
)

type toolGroupBlock struct {
	ID       string
	Category toolGroupCategory
	ToolName string
	Items    []transcript.Item
}

type transcriptRenderBlock struct {
	Item  *transcript.Item
	Group *toolGroupBlock
}

func toolGroupID(firstItemID transcript.ItemID) string {
	return "group:" + string(firstItemID)
}

func classifyToolCategory(name string) toolGroupCategory {
	switch strings.TrimSpace(name) {
	case "read", "read_file", "glob_search", "grep", "find", "list_skills", "skill":
		return toolCategoryExplore
	case "edit_file", "write_file", "append_file", "delete_file":
		return toolCategoryEdit
	case "bash", "git":
		return toolCategoryCommand
	default:
		return toolCategoryOther
	}
}

func isExploreFileTool(name string) bool {
	switch strings.TrimSpace(name) {
	case "read", "read_file":
		return true
	default:
		return false
	}
}

func groupTranscriptItems(items []transcript.Item) []transcriptRenderBlock {
	blocks := make([]transcriptRenderBlock, 0, len(items))
	for i := 0; i < len(items); {
		item := items[i]
		if item.Kind != transcript.KindToolInvocation || item.Tool == nil {
			itemCopy := item
			blocks = append(blocks, transcriptRenderBlock{Item: &itemCopy})
			i++
			continue
		}
		category := classifyToolCategory(item.Tool.Name)
		j := i + 1
		for j < len(items) {
			next := items[j]
			if next.Kind != transcript.KindToolInvocation || next.Tool == nil || next.TurnID != item.TurnID {
				break
			}
			nextCategory := classifyToolCategory(next.Tool.Name)
			if nextCategory != category {
				break
			}
			if category == toolCategoryOther && (strings.TrimSpace(item.Tool.Name) == "" || next.Tool.Name != item.Tool.Name) {
				break
			}
			j++
		}
		if j-i >= 2 {
			run := make([]transcript.Item, j-i)
			copy(run, items[i:j])
			blocks = append(blocks, transcriptRenderBlock{
				Group: &toolGroupBlock{
					ID:       toolGroupID(run[0].ID),
					Category: category,
					ToolName: run[0].Tool.Name,
					Items:    run,
				},
			})
		} else {
			itemCopy := item
			blocks = append(blocks, transcriptRenderBlock{Item: &itemCopy})
		}
		i = j
	}
	return blocks
}

func toolGroupStateWithBash(items []transcript.Item, bashStates map[string]BashWidgetStatus) transcript.State {
	hasFailed := false
	hasCanceled := false
	for _, item := range items {
		if st := effectiveBashStatus(item, bashStates); st != nil {
			switch st.State {
			case "running":
				return transcript.StateRunning
			case "failed", "incomplete":
				hasFailed = true
				continue
			case "terminated", "canceled":
				hasCanceled = true
				continue
			case "succeeded":
				continue
			}
		}
		switch item.State {
		case transcript.StateRunning:
			return transcript.StateRunning
		case transcript.StateFailed, transcript.StateIncomplete:
			hasFailed = true
		case transcript.StateCanceled:
			hasCanceled = true
		}
	}
	if hasFailed {
		return transcript.StateFailed
	}
	if hasCanceled {
		return transcript.StateCanceled
	}
	return transcript.StateSucceeded
}

func toolGroupState(items []transcript.Item) transcript.State {
	return toolGroupStateWithBash(items, nil)
}

func toolGroupFailureCountWithBash(items []transcript.Item, bashStates map[string]BashWidgetStatus) int {
	count := 0
	for _, item := range items {
		if st := effectiveBashStatus(item, bashStates); st != nil {
			switch st.State {
			case "failed", "terminated", "canceled", "incomplete":
				count++
			}
			continue
		}
		switch item.State {
		case transcript.StateFailed, transcript.StateCanceled, transcript.StateIncomplete:
			count++
		}
	}
	return count
}

func toolGroupFailureCount(items []transcript.Item) int {
	return toolGroupFailureCountWithBash(items, nil)
}

func toolGroupEdgeColor(state transcript.State) string {
	switch state {
	case transcript.StateRunning:
		return "#854D0E"
	case transcript.StateSucceeded:
		return "#166534"
	default:
		return "#7F1D1D"
	}
}

func toolGroupIsExpandedWithBash(group toolGroupBlock, expandedItems map[string]bool, bashStates map[string]BashWidgetStatus) bool {
	if expandedItems != nil {
		if expanded, hasOverride := expandedItems[group.ID]; hasOverride {
			return expanded
		}
	}
	return toolGroupFailureCountWithBash(group.Items, bashStates) > 0
}

func toolGroupIsExpanded(group toolGroupBlock, expandedItems map[string]bool) bool {
	return toolGroupIsExpandedWithBash(group, expandedItems, nil)
}

func extractToolTarget(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"filename", "path", "file_path"} {
		if raw, ok := payload[key].(string); ok {
			cleaned := strings.TrimSpace(safeTranscriptText(raw))
			if cleaned != "" {
				base := filepath.Base(cleaned)
				if base != "." && base != "/" && base != "" {
					return base
				}
			}
		}
	}
	return ""
}

func collectGroupTargets(items []transcript.Item) []string {
	seen := make(map[string]bool, len(items))
	targets := make([]string, 0, len(items))
	for _, item := range items {
		if item.Tool == nil {
			continue
		}
		target := extractToolTarget(item.Tool.Arguments)
		if target == "" || seen[target] {
			continue
		}
		seen[target] = true
		targets = append(targets, target)
	}
	return targets
}

func formatGroupTargets(targets []string, limit int) string {
	if len(targets) == 0 {
		return ""
	}
	if len(targets) <= limit {
		return " (" + strings.Join(targets, ", ") + ")"
	}
	return fmt.Sprintf(" (%s, +%d more)", strings.Join(targets[:limit], ", "), len(targets)-limit)
}

func pluralize(count int, singular, plural string) string {
	if count == 1 {
		return singular
	}
	return plural
}

func toolGroupSummary(group toolGroupBlock, runner string, expanded bool) string {
	return toolGroupSummaryWithBash(group, runner, expanded, nil)
}

func toolGroupSummaryWithBash(group toolGroupBlock, runner string, expanded bool, bashStates map[string]BashWidgetStatus) string {
	state := toolGroupStateWithBash(group.Items, bashStates)
	running := state == transcript.StateRunning
	failCount := toolGroupFailureCountWithBash(group.Items, bashStates)
	targets := collectGroupTargets(group.Items)

	var text string
	switch group.Category {
	case toolCategoryExplore:
		fileReads := 0
		searches := 0
		for _, item := range group.Items {
			if item.Tool != nil && isExploreFileTool(item.Tool.Name) {
				fileReads++
			} else {
				searches++
			}
		}
		verb := "Explored "
		if running {
			verb = "Exploring "
		}
		var parts []string
		if fileReads > 0 {
			fileCount := fileReads
			if len(targets) > 0 && len(targets) < fileReads {
				fileCount = len(targets)
			}
			parts = append(parts, fmt.Sprintf("%d %s", fileCount, pluralize(fileCount, "file", "files")))
		}
		if searches > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", searches, pluralize(searches, "search", "searches")))
		}
		if len(parts) == 0 {
			parts = append(parts, fmt.Sprintf("%d %s", len(group.Items), pluralize(len(group.Items), "step", "steps")))
		}
		text = verb + strings.Join(parts, ", ")
		if !running && failCount > 0 {
			text += fmt.Sprintf(" (%d failed)", failCount)
		}
		text += formatGroupTargets(targets, 3)
	case toolCategoryEdit:
		verb := "Edited "
		if running {
			verb = "Editing "
		}
		if len(targets) > 0 {
			text = fmt.Sprintf("%s%d %s", verb, len(targets), pluralize(len(targets), "file", "files"))
			if len(targets) < len(group.Items) {
				text += fmt.Sprintf(" (%d edits)", len(group.Items))
			}
		} else {
			text = fmt.Sprintf("%s%d %s", verb, len(group.Items), pluralize(len(group.Items), "file", "files"))
		}
		if !running && failCount > 0 {
			text += fmt.Sprintf(" (%d failed)", failCount)
		}
		text += formatGroupTargets(targets, 3)
	case toolCategoryCommand:
		verb := "Ran "
		if running {
			verb = "Running "
		}
		text = fmt.Sprintf("%s%d %s", verb, len(group.Items), pluralize(len(group.Items), "command", "commands"))
		if !running && failCount > 0 {
			text += fmt.Sprintf(" (%d failed)", failCount)
		}
	default:
		verb := "Ran "
		if running {
			verb = "Running "
		}
		name := safeTranscriptText(group.ToolName)
		if name == "" {
			name = "tool"
		}
		text = fmt.Sprintf("%s%d %s %s", verb, len(group.Items), name, pluralize(len(group.Items), "call", "calls"))
		if !running && failCount > 0 {
			text += fmt.Sprintf(" (%d failed)", failCount)
		}
	}

	if running {
		text += "..."
	}
	chevron := "▸"
	if expanded {
		chevron = "▾"
	}
	summary := text + " " + chevron

	switch state {
	case transcript.StateRunning:
		return "\x1b[93m" + runner + "  " + summary + "\x1b[0m"
	case transcript.StateSucceeded:
		return "\x1b[32m✅  " + summary + "\x1b[0m"
	default:
		return "\x1b[31m❌  " + summary + "\x1b[0m"
	}
}

func toolGroupCacheKey(group toolGroupBlock, width int, selectedItemID string, expanded bool, expandedItems map[string]bool, runner string, bashStates map[string]BashWidgetStatus) string {
	state := toolGroupStateWithBash(group.Items, bashStates)
	var b strings.Builder
	b.WriteString(group.ID)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(width))
	b.WriteByte('|')
	b.WriteString(strconv.FormatBool(expanded))
	b.WriteByte('|')
	if selectedItemID == group.ID {
		b.WriteString("sel:group")
	}
	b.WriteByte('|')
	if state == transcript.StateRunning {
		b.WriteString(runner)
	}
	for _, item := range group.Items {
		b.WriteByte('\x00')
		b.WriteString(string(item.ID))
		b.WriteByte('|')
		b.WriteString(string(item.State))
		if selectedItemID == string(item.ID) {
			b.WriteString("|sel")
		}
		if expanded && expandedItems != nil && expandedItems[string(item.ID)] {
			b.WriteString("|exp")
		}
		if item.Tool != nil {
			b.WriteByte('|')
			b.WriteString(item.Tool.CallID)
			b.WriteByte('|')
			b.WriteString(item.Tool.Name)
			b.WriteByte('|')
			b.WriteString(item.Tool.Arguments)
			b.WriteByte('|')
			b.WriteString(item.Tool.Intent)
			b.WriteByte('|')
			b.WriteString(item.Tool.Result)
			b.WriteByte('|')
			b.WriteString(item.Tool.Error)
			if st := effectiveBashStatus(item, bashStates); st != nil {
				b.WriteByte('|')
				b.WriteString(st.State)
				if st.Background {
					b.WriteString("|bg")
				}
			}
		}
	}
	return b.String()
}

func renderEdgedBlockLines(text string, width int, edgeColor, edgeGlyph string) []string {
	hasEdge := edgeGlyph != "" && width >= 3
	wrapWidth := width
	if hasEdge {
		wrapWidth = width - 2
	}
	wrapped := sealANSILines(ansi.Wrap(text, max(1, wrapWidth), " "))
	lines := strings.Split(wrapped, "\n")
	if !hasEdge {
		return lines
	}
	edgeCell := " "
	if lipgloss.ColorProfile() != termenv.Ascii {
		edgeCell = lipgloss.NewStyle().Foreground(lipgloss.Color(edgeColor)).Render(edgeGlyph)
	}
	for index := range lines {
		lines[index] = edgeCell + " " + lines[index]
	}
	return lines
}

func renderToolGroupCached(group toolGroupBlock, width int, selectedItemID string, expandedItems map[string]bool, cache *transcriptRenderCache, runner string, bashStates map[string]BashWidgetStatus) transcriptGroupRenderCacheEntry {
	expanded := toolGroupIsExpandedWithBash(group, expandedItems, bashStates)
	key := toolGroupCacheKey(group, width, selectedItemID, expanded, expandedItems, runner, bashStates)
	if cache != nil && cache.groups != nil {
		if entry, ok := cache.groups[group.ID]; ok && entry.key == key {
			return entry
		}
	}

	groupState := toolGroupStateWithBash(group.Items, bashStates)
	groupEdgeColor := toolGroupEdgeColor(groupState)
	headerEdgeColor, headerEdgeGlyph := groupEdgeColor, "▎"
	if selectedItemID == group.ID {
		headerEdgeColor, headerEdgeGlyph = inputAccentFocused, "▌"
	}
	headerLines := renderEdgedBlockLines(toolGroupSummaryWithBash(group, runner, expanded, bashStates), width, headerEdgeColor, headerEdgeGlyph)

	allLines := make([]string, 0, len(headerLines)+len(group.Items))
	allLines = append(allLines, headerLines...)
	var childSpans []groupChildSpan

	if expanded {
		childSpans = make([]groupChildSpan, 0, len(group.Items))
		childWrapWidth := width
		hasEdge := width >= 3
		hasIndent := width >= 5
		if hasEdge {
			childWrapWidth -= 2
		}
		if hasIndent {
			childWrapWidth -= 2
		}
		for _, child := range group.Items {
			childID := string(child.ID)
			childExpanded := expandedItems != nil && expandedItems[childID]
			bashStatus := effectiveBashStatus(child, bashStates)
			childText, visible := renderTranscriptItemWithBash(child, childExpanded, false, runner, bashStatus)
			if !visible {
				continue
			}
			wrappedChild := sealANSILines(ansi.Wrap(childText, max(1, childWrapWidth), " "))
			childLines := strings.Split(wrappedChild, "\n")
			edgeColor, edgeGlyph := groupEdgeColor, "▎"
			if selectedItemID == childID {
				edgeColor, edgeGlyph = inputAccentFocused, "▌"
			}
			edgeCell := " "
			if hasEdge && lipgloss.ColorProfile() != termenv.Ascii {
				edgeCell = lipgloss.NewStyle().Foreground(lipgloss.Color(edgeColor)).Render(edgeGlyph)
			}
			for index := range childLines {
				prefix := ""
				if hasEdge {
					prefix += edgeCell + " "
				}
				if hasIndent {
					prefix += "  "
				}
				childLines[index] = prefix + childLines[index]
			}
			childStart := len(allLines)
			allLines = append(allLines, childLines...)
			childSpans = append(childSpans, groupChildSpan{
				itemID: childID,
				start:  childStart,
				end:    len(allLines),
			})
		}
	}

	entry := transcriptGroupRenderCacheEntry{
		key:        key,
		wrapped:    strings.Join(allLines, "\n"),
		rowCount:   len(allLines),
		headerRows: len(headerLines),
		childSpans: childSpans,
	}
	if cache != nil {
		if cache.groups == nil {
			cache.groups = make(map[string]transcriptGroupRenderCacheEntry)
		}
		cache.groups[group.ID] = entry
	}
	return entry
}
