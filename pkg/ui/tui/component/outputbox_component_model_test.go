package component

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestOutputBoxRendersVisibleAgentEvents(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(40, 8)
	model.AppendEvent(&agent.Event{Type: agent.EventTypeToolCallRequest, Content: "hidden"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeReasoning, Content: "thinking"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "answer"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeToolCallResponse, Content: "tool ran"})

	for _, expected := range []string{"Thinking: ", "thinking", "answer", "tool ran"} {
		if !strings.Contains(model.Content, expected) {
			t.Errorf("expected output to contain %q, got %q", expected, model.Content)
		}
	}
	if strings.Contains(model.Content, "hidden") {
		t.Fatalf("tool call request should not be rendered: %q", model.Content)
	}
}

func TestOutputBoxRendersOnlyPhaseMilestones(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseNoRecentActivity, Detail: "12s"})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseCheckingProvider})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseProviderUnavailable, Detail: "connection refused"})
	model.AppendEvent(&agent.Event{Phase: agent.TurnPhaseStreamingText, Content: "token"})
	for _, expected := range []string{"No activity for 12s", "Checking provider reachability", "Provider unavailable: connection refused", "token"} {
		if !strings.Contains(model.Content, expected) {
			t.Errorf("output missing %q: %q", expected, model.Content)
		}
	}
}

func TestOutputBoxSeparatesAndHighlightsFailures(t *testing.T) {
	model := NewOutputBoxModel()
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "partial answer"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Phase: agent.TurnPhaseFailed, Content: "truncated response"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeError, Content: "read_file (call_a): missing filename"})
	model.AppendEvent(&agent.Event{Type: agent.EventTypeError, Content: "requesting correction 1/2"})
	for _, expected := range []string{"\n\n\x1b[31mtruncated response", "\n\n\x1b[31mread_file (call_a): missing filename", "\n\n\x1b[31mrequesting correction 1/2"} {
		if !strings.Contains(model.Content, expected) {
			t.Errorf("missing visible failure %q: %q", expected, model.Content)
		}
	}
}

func TestOutputBoxFollowsBottomButPreservesManualScroll(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(40, 5)
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: strings.Repeat("line\n", 12)})
	if !model.Viewport.AtBottom() {
		t.Fatal("expected output viewport to follow initial content to the bottom")
	}

	model.Viewport.ScrollUp(2)
	manualOffset := model.Viewport.YOffset
	if model.Viewport.AtBottom() {
		t.Fatal("expected viewport to be above the bottom after scrolling up")
	}

	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "new output\n"})
	if model.Viewport.YOffset != manualOffset {
		t.Fatalf("expected manual scroll offset %d to remain stable, got %d", manualOffset, model.Viewport.YOffset)
	}

	model.Viewport.GotoBottom()
	model.AppendEvent(&agent.Event{Type: agent.EventTypeText, Content: "latest output\n"})
	if !model.Viewport.AtBottom() {
		t.Fatal("expected viewport at bottom to follow newly appended output")
	}
}

func TestOutputBoxWrapsLongANSIStyledOutput(t *testing.T) {
	model := NewOutputBoxModel()
	model.SetSize(8, 5)
	model.AppendEvent(&agent.Event{Type: agent.EventTypeError, Content: "abcdefghijklmnopq"})

	for _, line := range strings.Split(model.Viewport.View(), "\n") {
		if width := ansi.StringWidth(line); width > 8 {
			t.Fatalf("expected wrapped line width <= 8, got %d: %q", width, line)
		}
	}
	visibleOutput := strings.ReplaceAll(ansi.Strip(model.Viewport.View()), "\n", "")
	if !strings.Contains(visibleOutput, "abcdefghijklmnopq") {
		t.Fatalf("expected wrapped viewport to retain output, got %q", model.Viewport.View())
	}
}
