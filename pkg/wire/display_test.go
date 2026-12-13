package wire

import (
	"encoding/json"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/tool"
)

func TestEventFrameToolDisplayRoundTrip(t *testing.T) {
	ev := &agent.Event{
		Kind: agent.EventKindTurn,
		Type: agent.EventTypeOperation,
		ToolCall: &agent.ToolCallEvent{
			CallID: "call-1",
			Name:   "edit_file",
			State:  agent.ToolCallStateSucceeded,
			Display: &tool.DisplayData{
				Kind: tool.DisplayKindDiff,
				Diff: &tool.DiffDisplay{
					Path:          "main.go",
					Operation:     "edit",
					OldStartLine:  10,
					NewStartLine:  10,
					BeforeContext: []string{"ctx1"},
					AfterContext:  []string{"ctx2"},
					OldText:       "old",
					NewText:       "new",
					LinesAdded:    1,
					LinesRemoved:  1,
				},
			},
		},
	}

	frame := EventFrameOf(ev)
	// Mutating original must not mutate frame (deep copy check).
	ev.ToolCall.Display.Diff.BeforeContext[0] = "mutated"
	if frame.ToolCall.Display.Diff.BeforeContext[0] != "ctx1" {
		t.Fatalf("EventFrameOf did not deep-copy Display.Diff.BeforeContext")
	}

	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	var decoded EventFrame
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	reconstructed := EventOf(decoded)
	if reconstructed.ToolCall == nil || reconstructed.ToolCall.Display == nil || reconstructed.ToolCall.Display.Diff == nil {
		t.Fatalf("Display lost after wire round-trip")
	}
	d := reconstructed.ToolCall.Display.Diff
	if d.Path != "main.go" || d.OldStartLine != 10 || d.LinesAdded != 1 || d.LinesRemoved != 1 {
		t.Fatalf("unexpected reconstructed diff: %+v", d)
	}
}
