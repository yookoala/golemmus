package component

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// projectionTarget adapts the two canonical transcript builders — the
// ConversationModel wrapper and the extracted projector.Projector — so the
// parity script can drive both with identical input sequences.
type projectionTarget interface {
	BeginTurn(turnID string) error
	AppendUserMessage(text, model, provider string)
	AppendUserMessageForTurn(itemID, turnID, text, model, provider string) error
	AppendEventOrApply(event *agent.Event) error
	AppendError(err error)
	AppendErrorForTurn(turnID string, err error)
	PendingUserMessage(text, model, provider string)
	AppendCommandNotice(event *agent.Event) error
	Snapshot() transcript.Snapshot
}

type modelTarget struct{ m *ConversationModel }

func (t modelTarget) BeginTurn(turnID string) error { return t.m.BeginTurn(turnID) }
func (t modelTarget) AppendUserMessage(text, model, provider string) {
	t.m.AppendUserMessage(text, model, provider)
}
func (t modelTarget) AppendUserMessageForTurn(itemID, turnID, text, model, provider string) error {
	return t.m.AppendUserMessageForTurn(itemID, turnID, text, model, provider)
}
func (t modelTarget) AppendEventOrApply(event *agent.Event) error { return t.m.AppendEvent(event) }
func (t modelTarget) AppendError(err error)                       { t.m.AppendError(err) }
func (t modelTarget) AppendErrorForTurn(turnID string, err error) {
	t.m.AppendErrorForTurn(turnID, err)
}
func (t modelTarget) PendingUserMessage(text, model, provider string) {
	t.m.PendingUserMessage(text, model, provider)
}
func (t modelTarget) AppendCommandNotice(event *agent.Event) error {
	return t.m.AppendCommandNotice(event)
}
func (t modelTarget) Snapshot() transcript.Snapshot { return t.m.Transcript.Snapshot() }

type projectorTarget struct{ p *projector.Projector }

func (t projectorTarget) BeginTurn(turnID string) error { return t.p.BeginTurn(turnID) }
func (t projectorTarget) AppendUserMessage(text, model, provider string) {
	t.p.AppendUserMessage(text, model, provider)
}
func (t projectorTarget) AppendUserMessageForTurn(itemID, turnID, text, model, provider string) error {
	return t.p.AppendUserMessageForTurn(itemID, turnID, text, model, provider)
}
func (t projectorTarget) AppendEventOrApply(event *agent.Event) error { return t.p.Apply(event) }
func (t projectorTarget) AppendError(err error)                       { t.p.AppendError(err) }
func (t projectorTarget) AppendErrorForTurn(turnID string, err error) {
	t.p.AppendErrorForTurn(turnID, err)
}
func (t projectorTarget) PendingUserMessage(text, model, provider string) {
	t.p.PendingUserMessage(text, model, provider)
}
func (t projectorTarget) AppendCommandNotice(event *agent.Event) error {
	return t.p.AppendCommandNotice(event)
}
func (t projectorTarget) Snapshot() transcript.Snapshot { return t.p.Snapshot() }

func record(errs *[]error, label string, err error) {
	if err != nil {
		*errs = append(*errs, errors.New(label+": "+err.Error()))
		return
	}
	*errs = append(*errs, nil)
}

// streaming, reasoning-run splitting, tool lifecycle, and legacy-generation
// synthesis on a user turn.
func streamingScript(t projectionTarget, errs *[]error) {
	record(errs, "user", t.AppendUserMessageForTurn("user:turn-1", "turn-1", "read the file", "gpt-4", "openai"))
	record(errs, "gen-start", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateStarted}))
	record(errs, "text-1", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "Hello"}))
	record(errs, "text-2", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: " world"}))
	// A reasoning run splits the assistant-text run.
	record(errs, "reasoning", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "thinking..."}))
	record(errs, "text-after-reasoning", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "After thinking"}))
	// A bare-newline reasoning separator is suppressed at a kind boundary.
	record(errs, "newline-separator", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "\n"}))
	// Tool start/finish lifecycle.
	record(errs, "tool-start", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallRequest, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, Intent: "read a", State: agent.ToolCallStateStarted}}))
	record(errs, "tool-finish", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallResponse, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Result: "contents", State: agent.ToolCallStateSucceeded}}))
	// A duplicate tool start is rejected and the caller records a notice,
	// which finishes the turn failed.
	duplicateErr := t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallRequest, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, State: agent.ToolCallStateStarted}})
	record(errs, "duplicate-tool-start", duplicateErr)
	if duplicateErr != nil {
		t.AppendErrorForTurn("turn-1", duplicateErr)
	} else {
		t.AppendError(errors.New("expected duplicate tool start to fail"))
	}
	// Terminal generation state after the turn was already finished.
	record(errs, "gen-terminal-after-turn-finish", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateSucceeded}))
	// Legacy-generation synthesis for streaming events without a GenerationID.
	record(errs, "legacy-generation", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "legacy chunk"}))
	record(errs, "turn-end", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", End: true, Phase: agent.TurnPhaseCompleted}))
}

func phaseNoticeScript(t projectionTarget, errs *[]error) {
	record(errs, "begin", t.BeginTurn("turn-monitor"))
	record(errs, "no-activity", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-monitor", Type: agent.EventTypeOperation, Phase: agent.TurnPhaseNoRecentActivity, Detail: "30s"}))
	record(errs, "checking-provider", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-monitor", Type: agent.EventTypeOperation, Phase: agent.TurnPhaseCheckingProvider}))
	record(errs, "provider-reachable", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-monitor", Type: agent.EventTypeOperation, Phase: agent.TurnPhaseProviderReachable}))
	record(errs, "provider-unavailable", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-monitor", Type: agent.EventTypeOperation, Phase: agent.TurnPhaseProviderUnavailable, Detail: "timeout"}))
	// Failed and canceled phase notices end their turns.
	record(errs, "turn-failed", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, Type: agent.EventTypeOperation, Phase: agent.TurnPhaseFailed, Detail: "boom", End: true}))
	record(errs, "turn-canceled", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, Type: agent.EventTypeOperation, Phase: agent.TurnPhaseCanceled, End: true}))
}

func unknownTurnScript(t projectionTarget, errs *[]error) {
	// An event naming an unknown turn materializes a synthesized turn.
	record(errs, "unknown-turn", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-ghost", Type: agent.EventTypeOperation, Content: "orphan notice"}))
	// An event without a turn continues the active synthesized turn.
	record(errs, "no-turn-id", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, GenerationID: "gen-ghost", GenerationState: agent.GenerationStateFailed}))
	// A terminal generation state without a prior start synthesizes its generation.
	record(errs, "late-generation", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-ghost", GenerationID: "gen-late", GenerationState: agent.GenerationStateCanceled}))
	// Auto-turn user message and standalone/turn-scoped error notices.
	t.AppendUserMessage("automatic turn", "gpt-4", "openai")
	t.AppendError(errors.New("standalone failure"))
	t.AppendErrorForTurn("turn-ghost", errors.New("turn-scoped failure"))
}

func commandNoticeScript(t projectionTarget, errs *[]error) {
	// Pending user messages commit under user:<turnID> with their first event.
	t.PendingUserMessage("pending prompt", "gpt-4", "openai")
	record(errs, "pending-first-event", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-2", GenerationID: "gen-2", GenerationState: agent.GenerationStateStarted}))
	record(errs, "pending-text", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-2", GenerationID: "gen-2", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "answer"}))
	record(errs, "pending-gen-incomplete", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-2", GenerationID: "gen-2", GenerationState: agent.GenerationStateIncomplete}))
	// selection_required command events produce no transcript output.
	record(errs, "selection-required", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-1", Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Code: "selection_required"}}))
	// Abandoned selections — canceled or superseded — produce no transcript
	// output either; the popup closing is the visible result.
	record(errs, "model-canceled", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-6", Name: agent.CommandModel, Status: agent.CommandStatusCanceled, Message: "model selection canceled"}}))
	record(errs, "model-superseded", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-7", Name: agent.CommandModel, Status: agent.CommandStatusSuperseded, Message: "a newer model selection was received"}}))
	record(errs, "agents-canceled", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-8", Name: agent.CommandAgents, Status: agent.CommandStatusCanceled, Message: "agent selection canceled"}}))
	// Accepted notices while the projector is receiving keep their turn open (End=false).
	record(errs, "agents-accepted", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-2", Name: agent.CommandAgents, Status: agent.CommandStatusAccepted, Message: "agents listed"}}))
	record(errs, "agents-rejected", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-3", Name: agent.CommandAgents, Status: agent.CommandStatusRejected, Message: "bad usage"}}))
	// Accepted compact commands begin their turn and mark the projector receiving.
	record(errs, "compact-accepted", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-4", Name: agent.CommandCompact, Status: agent.CommandStatusAccepted, Message: "compaction started"}}))
	record(errs, "compact-phase", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "cmd-4", Type: agent.EventTypeOperation, Phase: agent.TurnPhaseCompacting, Detail: "prior_context"}))
	record(errs, "compact-result", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "cmd-4", Content: "compacted summary", Phase: agent.TurnPhaseCompacted}))
	// After the turn completes, command notices end their target turns (End=true).
	record(errs, "compact-end", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "cmd-4", End: true, Phase: agent.TurnPhaseCompleted}))
	record(errs, "agents-succeeded", t.AppendCommandNotice(&agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{RequestID: "cmd-5", Name: agent.CommandAgents, Status: agent.CommandStatusSucceeded, Message: "3 agents"}}))
}

type script struct {
	name string
	run  func(t projectionTarget, errs *[]error)
}

func normalizeSnapshotTimestamps(snap transcript.Snapshot) transcript.Snapshot {
	for i := range snap.Turns {
		if snap.Turns[i].FinishedAt != nil {
			snap.Turns[i].FinishedAt = &zeroMarkerTime
		}
	}
	for i := range snap.Items {
		if snap.Items[i].StartedAt != nil {
			snap.Items[i].StartedAt = &zeroMarkerTime
		}
		if snap.Items[i].FinishedAt != nil {
			snap.Items[i].FinishedAt = &zeroMarkerTime
		}
	}
	return snap
}

var zeroMarkerTime = time.Unix(1, 0).UTC()

func assertTargetsMatch(t *testing.T, name string, model modelTarget, proj projectorTarget, modelErrs, projErrs []error) {
	t.Helper()
	if !reflect.DeepEqual(modelErrs, projErrs) {
		t.Errorf("script %q error streams differ:\nmodel:     %v\nprojector: %v", name, errorStrings(modelErrs), errorStrings(projErrs))
	}
	modelSnap := normalizeSnapshotTimestamps(model.Snapshot())
	projSnap := normalizeSnapshotTimestamps(proj.Snapshot())
	if !reflect.DeepEqual(modelSnap, projSnap) {
		t.Errorf("script %q snapshots differ:\nmodel:     %#v\nprojector: %#v", name, modelSnap, projSnap)
	}
}

func errorStrings(errs []error) []string {
	out := make([]string, 0, len(errs))
	for _, err := range errs {
		if err == nil {
			out = append(out, "ok")
			continue
		}
		out = append(out, err.Error())
	}
	return out
}

func TestProjectorMatchesConversationModel(t *testing.T) {
	scripts := []script{
		{name: "streaming", run: streamingScript},
		{name: "phase-notices", run: phaseNoticeScript},
		{name: "unknown-turns", run: unknownTurnScript},
		{name: "command-notices", run: commandNoticeScript},
	}
	for _, script := range scripts {
		model := modelTarget{NewConversationModel()}
		proj := projectorTarget{projector.New()}
		var modelErrs, projErrs []error
		script.run(model, &modelErrs)
		script.run(proj, &projErrs)
		assertTargetsMatch(t, script.name, model, proj, modelErrs, projErrs)
	}
}

func TestProjectorMatchesConversationModelRestoredThenContinued(t *testing.T) {
	// Build a half-finished session: an open turn with an open text run, a
	// started-but-unfinished tool, and an open generation.
	seed := projectorTarget{projector.New()}
	var seedErrs []error
	record(&seedErrs, "seed-user", seed.AppendUserMessageForTurn("user:turn-1", "turn-1", "half finished", "gpt-4", "openai"))
	record(&seedErrs, "seed-gen", seed.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateStarted}))
	record(&seedErrs, "seed-text", seed.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "partial"}))
	record(&seedErrs, "seed-tool", seed.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallRequest, ToolCall: &agent.ToolCallEvent{CallID: "call-open", Name: "write_file", Arguments: `{"path":"b"}`, State: agent.ToolCallStateStarted}}))
	for _, err := range seedErrs {
		if err != nil {
			t.Fatalf("seed script errors: %v", errorStrings(seedErrs))
		}
	}
	snapshot := seed.Snapshot()

	continued := func(t projectionTarget, errs *[]error) {
		// The restored turn continues: the open tool finishes, streaming
		// continues the restored text run, and generation completion and End
		// finish the restored turn.
		record(errs, "tool-finish", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeToolCallResponse, ToolCall: &agent.ToolCallEvent{CallID: "call-open", Name: "write_file", Result: "written", State: agent.ToolCallStateSucceeded}}))
		record(errs, "continue-text", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: " continued"}))
		record(errs, "gen-finish", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", GenerationState: agent.GenerationStateSucceeded}))
		record(errs, "turn-end", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-1", End: true, Phase: agent.TurnPhaseCompleted}))
		// New activity after the restored session continues the ID sequence.
		t.PendingUserMessage("follow-up", "gpt-4", "openai")
		record(errs, "follow-up", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-9", GenerationID: "gen-9", GenerationState: agent.GenerationStateStarted}))
		record(errs, "follow-up-text", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-9", GenerationID: "gen-9", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "second answer"}))
		record(errs, "follow-up-end", t.AppendEventOrApply(&agent.Event{Kind: agent.EventKindTurn, TurnID: "turn-9", End: true, Phase: agent.TurnPhaseCompleted}))
	}

	modelConversation, err := RestoreConversationModel(snapshot)
	if err != nil {
		t.Fatalf("RestoreConversationModel: %v", err)
	}
	projectorModel, err := projector.Restore(snapshot)
	if err != nil {
		t.Fatalf("projector.Restore: %v", err)
	}
	var modelErrs, projErrs []error
	continued(modelTarget{modelConversation}, &modelErrs)
	continued(projectorTarget{projectorModel}, &projErrs)
	assertTargetsMatch(t, "restored-then-continued", modelTarget{modelConversation}, projectorTarget{projectorModel}, modelErrs, projErrs)
}
