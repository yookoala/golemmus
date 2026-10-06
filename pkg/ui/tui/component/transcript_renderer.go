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

func RenderTranscript(snapshot transcript.Snapshot, width int) (RenderedTranscript, error) {
	return renderTranscriptWithState(snapshot, width, "", nil, nil)
}

func renderTranscriptWithState(snapshot transcript.Snapshot, width int, selectedItemID string, expandedItems, collapsedItems map[string]bool) (RenderedTranscript, error) {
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
		text, visible := renderTranscriptItem(item, expandedItems[itemID], collapsedItems[itemID])
		if !visible {
			continue
		}
		if itemID == selectedItemID {
			text = "* " + text
		}
		wrapped := ansi.Wrap(text, width, " ")
		if visibleItemCount > 0 {
			content.WriteString("\n\n")
			row++
		}
		start := row
		content.WriteString(wrapped)
		row += strings.Count(wrapped, "\n") + 1
		itemRows[string(item.ID)] = RowSpan{Start: start, End: row}
		visibleItemCount++
	}
	return RenderedTranscript{Content: content.String(), ItemRows: itemRows}, nil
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
