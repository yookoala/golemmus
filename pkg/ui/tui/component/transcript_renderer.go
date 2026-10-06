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
		text, visible := renderTranscriptItem(item)
		if !visible {
			continue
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

func renderTranscriptItem(item transcript.Item) (string, bool) {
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
		return "\x1b[37mThinking: \x1b[0m\x1b[38;5;245m" + text + "\x1b[0m", true
	case transcript.KindToolInvocation:
		if item.Tool == nil {
			return "", false
		}
		if item.State == transcript.StateFailed || item.State == transcript.StateCanceled || item.State == transcript.StateIncomplete {
			message := fmt.Sprintf("[Tool %s failed; call ID: %s", safeTranscriptText(item.Tool.Name), safeTranscriptText(item.Tool.CallID))
			if item.Tool.Error != "" {
				message += ": " + safeTranscriptText(item.Tool.Error)
			}
			message += "]"
			return "\x1b[31m" + message + "\x1b[0m", true
		}
		return "\x1b[93m" + fmt.Sprintf("[Executing tool: %s; call ID: %s]", safeTranscriptText(item.Tool.Name), safeTranscriptText(item.Tool.CallID)) + "\x1b[0m", true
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
