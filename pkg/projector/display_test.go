package projector

import (
	"encoding/json"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestProjectorPersistsToolDisplayAndRestoresCleanly(t *testing.T) {
	p := New()
	if err := p.Apply(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
		Type:            agent.EventTypeOperation,
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{
			CallID:    "c1",
			Name:      "edit_file",
			Arguments: `{"filename":"a.go","old_text":"x","new_text":"y"}`,
			State:     agent.ToolCallStateStarted,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeOperation,
		ToolCall: &agent.ToolCallEvent{
			CallID:    "c1",
			Name:      "edit_file",
			Arguments: `{"filename":"a.go","old_text":"x","new_text":"y"}`,
			Result:    `{"status":"success","message":"file edited"}`,
			State:     agent.ToolCallStateSucceeded,
			Display: &tool.DisplayData{
				Kind: tool.DisplayKindDiff,
				Diff: &tool.DiffDisplay{
					Path:          "a.go",
					Operation:     "edit",
					OldStartLine:  5,
					NewStartLine:  5,
					BeforeContext: []string{"before"},
					OldText:       "x\n",
					NewText:       "y\n",
					LinesAdded:    1,
					LinesRemoved:  1,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	snap := p.Snapshot()
	if len(snap.Items) != 1 || snap.Items[0].Tool == nil || snap.Items[0].Tool.Display == nil || snap.Items[0].Tool.Display.Diff == nil {
		t.Fatalf("expected persisted ToolDisplay on snapshot item, got %+v", snap.Items)
	}
	if snap.Items[0].Tool.Display.Diff.OldStartLine != 5 {
		t.Fatalf("unexpected OldStartLine: %d", snap.Items[0].Tool.Display.Diff.OldStartLine)
	}

	// JSON round-trip and Restore
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var decoded transcript.Snapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	restored, err := Restore(decoded)
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	restoredSnap := restored.Snapshot()
	if restoredSnap.Items[0].Tool.Display == nil || restoredSnap.Items[0].Tool.Display.Diff.Path != "a.go" {
		t.Fatalf("Display lost on Restore: %+v", restoredSnap.Items[0].Tool.Display)
	}
}
