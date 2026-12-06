package projector_test

import (
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestProjector_BashForegroundAndBackgroundPersistence(t *testing.T) {
	p := projector.New()
	if err := p.BeginTurn("turn-1"); err != nil {
		t.Fatalf("BeginTurn() error = %v", err)
	}
	if err := p.Apply(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateStarted,
	}); err != nil {
		t.Fatalf("Apply(gen start) error = %v", err)
	}

	// Start and finish a background bash tool call (tool call finishes immediately with BashState=running).
	if err := p.Apply(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-bg-1",
			Name:      "bash",
			Arguments: `{"command":"echo hi; echo err >&2","background":true}`,
			Intent:    "Run background bash command",
			State:     agent.ToolCallStateStarted,
		},
	}); err != nil {
		t.Fatalf("Apply(tool start) error = %v", err)
	}
	if err := p.Apply(&agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-bg-1",
			Name:      "bash",
			Arguments: `{"command":"echo hi; echo err >&2","background":true}`,
			Intent:    "Run background bash command",
			Result:    `{"status":"success","job_id":"bash-1","state":"running","background":true}`,
			State:     agent.ToolCallStateSucceeded,
			BashJobID: "bash-1",
			BashState: "running",
		},
	}); err != nil {
		t.Fatalf("Apply(tool finish) error = %v", err)
	}

	// Close the turn while background bash is still running!
	if err := p.Apply(&agent.Event{
		TurnID:          "turn-1",
		GenerationID:    "gen-1",
		GenerationState: agent.GenerationStateSucceeded,
		End:             true,
		Phase:           agent.TurnPhaseCompleted,
	}); err != nil {
		t.Fatalf("Apply(turn end) error = %v", err)
	}

	// Verify NormalizeInterrupted turns running bash into incomplete.
	interrupted, err := transcript.NormalizeInterrupted(p.Snapshot())
	if err != nil {
		t.Fatalf("NormalizeInterrupted() error = %v", err)
	}
	if len(interrupted.Items) != 1 || interrupted.Items[0].Tool.BashState != "incomplete" {
		t.Fatalf("expected BashState=incomplete after NormalizeInterrupted, got %+v", interrupted.Items)
	}

	// Now deliver streaming & terminal EventKindBash events on the live projector.
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID:  "bash-1",
			CallID: "call-bg-1",
			State:  "running",
			Reset:  true,
			Chunks: []agent.BashEventChunk{{Seq: 0, Stream: "stdout", Data: "hi\n"}},
		},
	}); err != nil {
		t.Fatalf("Apply(bash chunk) error = %v", err)
	}
	exitCode := 0
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID:    "bash-1",
			CallID:   "call-bg-1",
			State:    "succeeded",
			ExitCode: &exitCode,
			Chunks:   []agent.BashEventChunk{{Seq: 1, Stream: "stderr", Data: "err\n"}},
		},
	}); err != nil {
		t.Fatalf("Apply(bash finish) error = %v", err)
	}

	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Snapshot.Validate() error = %v", err)
	}
	restored, err := projector.Restore(snap)
	if err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	rSnap := restored.Snapshot()
	if len(rSnap.Items) != 1 || rSnap.Items[0].Tool == nil {
		t.Fatalf("unexpected restored items: %+v", rSnap.Items)
	}
	ti := rSnap.Items[0].Tool
	if ti.BashJobID != "bash-1" || ti.BashState != "succeeded" || ti.BashExitCode == nil || *ti.BashExitCode != 0 {
		t.Fatalf("unexpected restored bash metadata: %+v", ti)
	}
	if len(ti.OutputChunks) != 2 || ti.OutputChunks[0].Stream != transcript.OutputStreamStdout || ti.OutputChunks[0].Data != "hi\n" || ti.OutputChunks[1].Stream != transcript.OutputStreamStderr || ti.OutputChunks[1].Data != "err\n" {
		t.Fatalf("unexpected restored output chunks: %+v", ti.OutputChunks)
	}
}
