package component

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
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
	items map[transcript.ItemID]transcriptRenderCacheEntry
}

type transcriptRenderCacheKey struct {
	kind      transcript.Kind
	state     transcript.State
	text      string
	tool      bool
	callID    string
	name      string
	arguments string
	result    string
	error     string
	width     int
	selected  bool
	expanded  bool
	collapsed bool
}

type transcriptRenderCacheEntry struct {
	key      transcriptRenderCacheKey
	wrapped  string
	visible  bool
	rowCount int
}

func RenderTranscript(snapshot transcript.Snapshot, width int) (RenderedTranscript, error) {
	return renderTranscriptWithState(snapshot, width, "", nil, nil)
}

func renderTranscriptWithState(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool) (RenderedTranscript, error) {
	return renderTranscriptWithCache(snapshot, width, selectedItemID, expandedItems, collapsedItems, nil)
}

func renderTranscriptWithCache(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache) (RenderedTranscript, error) {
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
	for _, item := range snapshot.Items {
		itemID := string(item.ID)
		expanded, collapsed := expandedItems[itemID], collapsedItems[itemID]
		selected := itemID == selectedItemID
		key := transcriptRenderCacheKeyFor(item, width, selected, expanded, collapsed)
		entry, cached := transcriptRenderCacheEntry{}, false
		if cache != nil {
			entry, cached = cache.items[item.ID]
		}
		if !cached || entry.key != key {
			text, visible := renderTranscriptItem(item, expanded, collapsed)
			if visible {
				if selected {
					text = "* " + text
				}
				wrapped := ansi.Wrap(text, width, " ")
				entry = transcriptRenderCacheEntry{
					key:      key,
					wrapped:  wrapped,
					visible:  true,
					rowCount: strings.Count(wrapped, "\n") + 1,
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
		}
		start := row
		content.WriteString(entry.wrapped)
		row += entry.rowCount
		itemRows[string(item.ID)] = RowSpan{Start: start, End: row}
		visibleItemCount++
	}
	return RenderedTranscript{Content: content.String(), ItemRows: itemRows}, nil
}

func transcriptRenderCacheKeyFor(item transcript.Item, width int, selected, expanded, collapsed bool) transcriptRenderCacheKey {
	key := transcriptRenderCacheKey{
		kind: item.Kind, state: item.State, text: item.Text, width: width,
		selected: selected, expanded: expanded, collapsed: collapsed,
	}
	if item.Tool != nil {
		key.tool = true
		key.callID = item.Tool.CallID
		key.name = item.Tool.Name
		key.arguments = item.Tool.Arguments
		key.result = item.Tool.Result
		key.error = item.Tool.Error
	}
	return key
}

func renderTranscriptItem(item transcript.Item, expanded, collapsed bool) (string, bool) {
	switch item.Kind {
	case transcript.KindUserMessage:
		text := safeTranscriptText(item.Text)
		return "> " + text, text != ""
	case transcript.KindAssistantText:
		text := safeTranscriptText(item.Text)
		return text, text != ""
	case transcript.KindReasoning:
		text := safeTranscriptText(item.Text)
		if text == "" {
			return "", false
		}
		if collapsed {
			text = "[collapsed]"
		}
		return "\x1b[37mThinking: \x1b[0m\x1b[38;5;245m" + text + "\x1b[0m", true
	case transcript.KindToolInvocation:
		if item.Tool == nil {
			return "", false
		}
		summary := toolSummary(item)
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
		if item.State == transcript.StateFailed || item.State == transcript.StateCanceled || item.State == transcript.StateIncomplete {
			return "\x1b[31m" + summary + "\x1b[0m", true
		}
		return "\x1b[93m" + summary + "\x1b[0m", true
	case transcript.KindNotice:
		text := safeTranscriptText(item.Text)
		if strings.TrimSpace(text) == "" {
			return "", false
		}
		if item.State == transcript.StateFailed || item.State == transcript.StateCanceled || item.State == transcript.StateIncomplete {
			return "\x1b[31m" + text + "\x1b[0m", true
		}
		return text, true
	default:
		return "", false
	}
}

func toolSummary(item transcript.Item) string {
	name := safeTranscriptText(item.Tool.Name)
	callID := safeTranscriptText(item.Tool.CallID)
	switch item.State {
	case transcript.StateRunning:
		return fmt.Sprintf("[Running tool: %s; call ID: %s]", name, callID)
	case transcript.StateSucceeded:
		return fmt.Sprintf("[Tool succeeded: %s; call ID: %s]", name, callID)
	case transcript.StateFailed:
		message := fmt.Sprintf("[Tool %s failed; call ID: %s", name, callID)
		if item.Tool.Error != "" {
			message += ": " + safeTranscriptText(item.Tool.Error)
		}
		return message + "]"
	case transcript.StateCanceled:
		return fmt.Sprintf("[Tool %s canceled; call ID: %s]", name, callID)
	case transcript.StateIncomplete:
		return fmt.Sprintf("[Tool %s incomplete; call ID: %s]", name, callID)
	default:
		return fmt.Sprintf("[Tool: %s; call ID: %s]", name, callID)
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
