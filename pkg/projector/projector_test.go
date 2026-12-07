package projector

import (
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestStatefulNoticeIdleOwnedTurnLifecycle(t *testing.T) {
	p := New()

	id := p.StartStatefulNotice("Starting sandbox: Go Dev...")
	if id == "" {
		t.Fatal("StartStatefulNotice returned empty item ID")
	}
	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("running snapshot invalid: %v", err)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].State != transcript.StateRunning {
		t.Fatalf("turns = %+v, want 1 running owned turn", snap.Turns)
	}
	if len(snap.Items) != 1 || snap.Items[0].Kind != transcript.KindNotice || !snap.Items[0].Stateful || snap.Items[0].State != transcript.StateRunning {
		t.Fatalf("items = %+v, want 1 running stateful notice", snap.Items)
	}

	p.UpdateStatefulNotice(id, "Pulling image golang:1.26...", transcript.StateRunning)
	snap = p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("updated running snapshot invalid: %v", err)
	}
	if snap.Items[0].Text != "Pulling image golang:1.26..." || snap.Turns[0].State != transcript.StateRunning {
		t.Fatalf("after running update: item=%+v turn=%+v", snap.Items[0], snap.Turns[0])
	}

	p.UpdateStatefulNotice(id, "Sandbox ready", transcript.StateSucceeded)
	snap = p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("settled snapshot invalid: %v", err)
	}
	if snap.Items[0].State != transcript.StateSucceeded || snap.Items[0].Text != "Sandbox ready" {
		t.Fatalf("settled item = %+v", snap.Items[0])
	}
	if snap.Turns[0].State != transcript.StateSucceeded {
		t.Fatalf("owned turn = %+v, want StateSucceeded", snap.Turns[0])
	}
}

func TestStatefulNoticeAttachesToActiveTurnWithoutClosingIt(t *testing.T) {
	p := New()
	if err := p.BeginTurn("turn-user"); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}

	id := p.StartStatefulNotice("Restarting sandbox...")
	if id == "" {
		t.Fatal("StartStatefulNotice returned empty item ID")
	}
	p.UpdateStatefulNotice(id, "Sandbox restarted", transcript.StateSucceeded)

	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].ID != "turn-user" || snap.Turns[0].State != transcript.StateRunning {
		t.Fatalf("turns = %+v, want active turn-user still running", snap.Turns)
	}
	if len(snap.Items) != 1 || snap.Items[0].TurnID != "turn-user" || snap.Items[0].State != transcript.StateSucceeded || !snap.Items[0].Stateful {
		t.Fatalf("items = %+v", snap.Items)
	}
}

func TestCloseStatefulNoticeRemovesItemAndClosesOwnedTurn(t *testing.T) {
	p := New()
	id := p.StartStatefulNotice("Fetching models...")
	if id == "" {
		t.Fatal("StartStatefulNotice returned empty item ID")
	}

	p.CloseStatefulNotice(id)

	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("closed snapshot invalid: %v", err)
	}
	if len(snap.Items) != 0 {
		t.Fatalf("items = %+v, want the notice removed", snap.Items)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].State != transcript.StateSucceeded {
		t.Fatalf("turns = %+v, want the owned turn closed", snap.Turns)
	}

	// Closing an empty or already-closed ID is a no-op.
	p.CloseStatefulNotice("")
	p.CloseStatefulNotice(id)
	snap = p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot after no-op closes invalid: %v", err)
	}
	if len(snap.Items) != 0 || len(snap.Turns) != 1 {
		t.Fatalf("no-op closes changed the record: %+v", snap)
	}
}

func TestCloseStatefulNoticeKeepsAttachedTurnOpen(t *testing.T) {
	p := New()
	if err := p.BeginTurn("turn-user"); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	id := p.StartStatefulNotice("Fetching models...")
	if id == "" {
		t.Fatal("StartStatefulNotice returned empty item ID")
	}

	p.CloseStatefulNotice(id)

	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("closed snapshot invalid: %v", err)
	}
	if len(snap.Items) != 0 {
		t.Fatalf("items = %+v, want the notice removed", snap.Items)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].ID != "turn-user" || snap.Turns[0].State != transcript.StateRunning {
		t.Fatalf("turns = %+v, want the attached turn left open", snap.Turns)
	}
}

func TestApplySandboxStatusEvents(t *testing.T) {
	p := New()

	// Nil payload should be ignored cleanly.
	if err := p.Apply(&agent.Event{Kind: agent.EventKindSandboxStatus}); err != nil {
		t.Fatalf("Apply(nil sandbox status): %v", err)
	}
	if len(p.Snapshot().Items) != 0 {
		t.Fatalf("expected 0 items after nil sandbox status, got %d", len(p.Snapshot().Items))
	}

	// Initiation cycle: running -> running progress -> succeeded.
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{
			ID:    "sandbox-init-1",
			Label: "Go Dev",
			State: agent.SandboxStateRunning,
			Text:  "Starting sandbox: Go Dev...",
		},
	}); err != nil {
		t.Fatalf("Apply(running 1): %v", err)
	}
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{
			ID:    "sandbox-init-1",
			Label: "Go Dev",
			State: agent.SandboxStateRunning,
			Text:  "Building image...",
		},
	}); err != nil {
		t.Fatalf("Apply(running 2): %v", err)
	}
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{
			ID:    "sandbox-init-1",
			Label: "Go Dev",
			State: agent.SandboxStateSucceeded,
			Text:  "Sandbox ready: Go Dev",
		},
	}); err != nil {
		t.Fatalf("Apply(succeeded): %v", err)
	}

	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	if len(snap.Items) != 1 {
		t.Fatalf("items count = %d, want 1 (updated in place)", len(snap.Items))
	}
	if snap.Items[0].Text != "Sandbox ready: Go Dev" || snap.Items[0].State != transcript.StateSucceeded || !snap.Items[0].Stateful {
		t.Fatalf("item[0] = %+v", snap.Items[0])
	}
	if len(snap.Turns) != 1 || snap.Turns[0].State != transcript.StateSucceeded {
		t.Fatalf("turns = %+v", snap.Turns)
	}

	// Subsequent canceled cycle with a new ID creates a second item, and immediate failure creates a third.
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{
			ID:    "sandbox-init-2",
			State: agent.SandboxStateRunning,
			Text:  "Starting sandbox 2...",
		},
	}); err != nil {
		t.Fatalf("Apply(init-2 running): %v", err)
	}
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{
			ID:    "sandbox-init-2",
			State: agent.SandboxStateCanceled,
			Text:  "Sandbox start canceled",
		},
	}); err != nil {
		t.Fatalf("Apply(init-2 canceled): %v", err)
	}
	if err := p.Apply(&agent.Event{
		Kind: agent.EventKindSandboxStatus,
		SandboxStatus: &agent.SandboxStatusEvent{
			ID:    "sandbox-init-3",
			State: agent.SandboxStateFailed,
			Text:  "Podman not found",
		},
	}); err != nil {
		t.Fatalf("Apply(init-3 failed): %v", err)
	}

	snap = p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("final snapshot invalid: %v", err)
	}
	if len(snap.Items) != 3 {
		t.Fatalf("items count = %d, want 3", len(snap.Items))
	}
	if snap.Items[1].State != transcript.StateCanceled || snap.Items[1].Text != "Sandbox start canceled" {
		t.Fatalf("item[1] = %+v", snap.Items[1])
	}
	if snap.Items[2].State != transcript.StateFailed || snap.Items[2].Text != "Podman not found" {
		t.Fatalf("item[2] = %+v", snap.Items[2])
	}
}

func TestAppendCommandNoticeMorphsModelSwitchAndDropsUserCancel(t *testing.T) {
	p := New()

	// Pending -> Accepted -> Succeeded morphs a single stateful notice.
	for _, cmd := range []*agent.CommandEvent{
		{RequestID: "req-1", Name: agent.CommandModel, Status: agent.CommandStatusPending, Message: "model change will apply after the current operation"},
		{RequestID: "req-1", Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Message: "model change started"},
		{RequestID: "req-1", Name: agent.CommandModel, Status: agent.CommandStatusSucceeded, Message: "Model switched: a (P1) → b (P2)"},
	} {
		if err := p.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: cmd}); err != nil {
			t.Fatal(err)
		}
	}
	snap := p.Snapshot()
	if len(snap.Items) != 1 || !snap.Items[0].Stateful || snap.Items[0].State != transcript.StateSucceeded || snap.Items[0].Text != "Model switched: a (P1) → b (P2)" {
		t.Fatalf("after succeeded switch, items = %+v", snap.Items)
	}

	// Accepted -> Failed morphs in-place to StateFailed.
	for _, cmd := range []*agent.CommandEvent{
		{RequestID: "req-2", Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Message: "model change started"},
		{RequestID: "req-2", Name: agent.CommandModel, Status: agent.CommandStatusFailed, Code: "switch_failed", Message: "provider not found"},
	} {
		if err := p.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: cmd}); err != nil {
			t.Fatal(err)
		}
	}
	snap = p.Snapshot()
	if len(snap.Items) != 2 || !snap.Items[1].Stateful || snap.Items[1].State != transcript.StateFailed || snap.Items[1].Text != "provider not found" {
		t.Fatalf("after failed switch, items = %+v", snap.Items)
	}

	// User-initiated cancel (Code == "") closes any open switch notice without leaving a record.
	for _, cmd := range []*agent.CommandEvent{
		{RequestID: "req-3", Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Message: "model change started"},
		{RequestID: "req-3", Name: agent.CommandModel, Status: agent.CommandStatusCanceled, Message: "model selection canceled"},
	} {
		if err := p.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: cmd}); err != nil {
			t.Fatal(err)
		}
	}
	snap = p.Snapshot()
	if len(snap.Items) != 2 {
		t.Fatalf("user-canceled switch should leave no transcript item, got %+v", snap.Items)
	}

	// Unintended shutdown cancel (Code == "shutdown") remains recorded.
	for _, cmd := range []*agent.CommandEvent{
		{RequestID: "req-4", Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Message: "model change started"},
		{RequestID: "req-4", Name: agent.CommandModel, Status: agent.CommandStatusCanceled, Code: "shutdown", Message: "model switch canceled during shutdown"},
	} {
		if err := p.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: cmd}); err != nil {
			t.Fatal(err)
		}
	}
	snap = p.Snapshot()
	if len(snap.Items) != 3 || !snap.Items[2].Stateful || snap.Items[2].State != transcript.StateCanceled || snap.Items[2].Text != "model switch canceled during shutdown" {
		t.Fatalf("after shutdown cancel, items = %+v", snap.Items)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
}

func TestApplyPreservesStampedTurnIDAcrossGenerationAndTools(t *testing.T) {
	p := New()
	events := []*agent.Event{
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateStarted},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", Phase: agent.TurnPhaseStreamingReasoning, Type: agent.EventTypeReasoning, Content: "thinking "},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "hello "},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "world"},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallRequest, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read", Arguments: `{"path":"a.go"}`, Intent: "Read a.go", State: agent.ToolCallStateStarted}},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallResponse, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read", Result: "package a", State: agent.ToolCallStateSucceeded}},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateSucceeded},
	}
	for i, ev := range events {
		if err := p.Apply(ev); err != nil {
			t.Fatalf("event %d Apply failed: %v", i, err)
		}
	}
	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	if len(snap.Turns) != 1 || snap.Turns[0].ID != "child-turn-1" {
		t.Fatalf("turns = %+v, want single turn child-turn-1", snap.Turns)
	}
	if len(snap.Generations) != 1 || snap.Generations[0].ID != "gen-1" || snap.Generations[0].State != transcript.StateSucceeded {
		t.Fatalf("generations = %+v, want single succeeded generation gen-1", snap.Generations)
	}
	if len(snap.Items) != 3 ||
		snap.Items[0].Kind != transcript.KindReasoning || snap.Items[0].Text != "thinking " ||
		snap.Items[1].Kind != transcript.KindAssistantText || snap.Items[1].Text != "hello world" ||
		snap.Items[2].Kind != transcript.KindToolInvocation || snap.Items[2].State != transcript.StateSucceeded {
		t.Fatalf("items = %+v, want reasoning + merged assistant text + succeeded tool item", snap.Items)
	}
}

func TestProjectorEnsureSubagentSetupIdempotent(t *testing.T) {
	p := New()
	setup := &agent.SubagentSetup{
		SessionID:    "sub-sess-42",
		ProfileName:  "reviewer",
		ModelID:      "gpt-5",
		ProviderName: "OpenAI",
		Prompt:       "Review changes",
		AllowedTools: []string{"read"},
	}
	p.EnsureSubagentSetup(setup)
	p.EnsureSubagentSetup(setup)

	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(snap.Items) != 1 || snap.Items[0].Kind != transcript.KindSubagentSetup || snap.Items[0].SubagentSetup == nil || snap.Items[0].SubagentSetup.SessionID != "sub-sess-42" {
		t.Fatalf("items = %+v, want single KindSubagentSetup item with SessionID sub-sess-42", snap.Items)
	}

	restored, err := Restore(snap)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored.EnsureSubagentSetup(setup)
	if len(restored.Snapshot().Items) != 1 {
		t.Fatalf("restored projector duplicated setup item: %+v", restored.Snapshot().Items)
	}
}

func TestProjectorReasoningTimestampsAndEarlyFinish(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Second)
	t2 := t0.Add(9 * time.Second)

	// Case 1: reasoning -> assistant text in same generation closes reasoning at assistant text start.
	p := New()
	for _, ev := range []*agent.Event{
		{Kind: agent.EventKindTurn, TurnID: "t1", GenerationID: "g1", GenerationState: agent.GenerationStateStarted, OccurredAt: t0},
		{Kind: agent.EventKindTurn, TurnID: "t1", GenerationID: "g1", Phase: agent.TurnPhaseStreamingReasoning, Type: agent.EventTypeReasoning, Content: "analyzing", OccurredAt: t0},
		{Kind: agent.EventKindTurn, TurnID: "t1", GenerationID: "g1", Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "answer", OccurredAt: t1},
	} {
		if err := p.Apply(ev); err != nil {
			t.Fatal(err)
		}
	}
	snap := p.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if snap.Items[0].StartedAt == nil || !snap.Items[0].StartedAt.Equal(t0) {
		t.Fatalf("StartedAt = %v, want %v", snap.Items[0].StartedAt, t0)
	}
	if snap.Items[0].FinishedAt == nil || !snap.Items[0].FinishedAt.Equal(t1) {
		t.Fatalf("FinishedAt = %v, want %v (closed on assistant text)", snap.Items[0].FinishedAt, t1)
	}

	// Case 2: reasoning -> tool call in same generation closes reasoning at tool call start.
	p2 := New()
	for _, ev := range []*agent.Event{
		{Kind: agent.EventKindTurn, TurnID: "t2", GenerationID: "g2", GenerationState: agent.GenerationStateStarted, OccurredAt: t0},
		{Kind: agent.EventKindTurn, TurnID: "t2", GenerationID: "g2", Phase: agent.TurnPhaseStreamingReasoning, Type: agent.EventTypeReasoning, Content: "planning tool", OccurredAt: t0},
		{Kind: agent.EventKindTurn, TurnID: "t2", GenerationID: "g2", Type: agent.EventTypeToolCallRequest, OccurredAt: t2, ToolCall: &agent.ToolCallEvent{
			CallID: "c1", Name: "read", Arguments: `{"path":"a.go"}`, State: agent.ToolCallStateStarted,
		}},
	} {
		if err := p2.Apply(ev); err != nil {
			t.Fatal(err)
		}
	}
	snap2 := p2.Snapshot()
	if err := snap2.Validate(); err != nil {
		t.Fatalf("Validate tool case: %v", err)
	}
	if snap2.Items[0].FinishedAt == nil || !snap2.Items[0].FinishedAt.Equal(t2) {
		t.Fatalf("FinishedAt on tool start = %v, want %v", snap2.Items[0].FinishedAt, t2)
	}
}
