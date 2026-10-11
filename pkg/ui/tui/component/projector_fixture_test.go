package component

import (
	"errors"
	"reflect"
	"testing"

	"github.com/yookoala/golemmus/pkg/event"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// assemblyTarget lets one event fixture replay through the old presentation
// path (ConversationModel) and the new projector so their snapshots can be
// compared ID-for-ID.
type assemblyTarget interface {
	AppendUserMessage(text string)
	AppendUserMessageForTurn(itemID, turnID, text string) error
	AppendEvent(e *event.Event) error
	AppendError(err error)
	AppendErrorForTurn(turnID string, err error)
	Snapshot() transcript.Snapshot
}

type conversationTarget struct{ model *ConversationModel }

func (t conversationTarget) AppendUserMessage(text string) { t.model.AppendUserMessage(text) }

func (t conversationTarget) AppendUserMessageForTurn(itemID, turnID, text string) error {
	return t.model.AppendUserMessageForTurn(itemID, turnID, text)
}

func (t conversationTarget) AppendEvent(e *event.Event) error { return t.model.AppendEvent(e) }

func (t conversationTarget) AppendError(err error) { t.model.AppendError(err) }

func (t conversationTarget) AppendErrorForTurn(turnID string, err error) {
	t.model.AppendErrorForTurn(turnID, err)
}

func (t conversationTarget) Snapshot() transcript.Snapshot { return t.model.Projector.Snapshot() }

type projectorTarget struct {
	projector *transcript.TranscriptProjector
}

func (t projectorTarget) AppendUserMessage(text string) {
	if err := t.projector.AppendInput(transcript.InputFact{Status: transcript.InputSubmitted, Text: text}); err != nil {
		t.projector.AppendInput(transcript.InputFact{Status: transcript.InputRejected, Text: err.Error()})
	}
}

func (t projectorTarget) AppendUserMessageForTurn(itemID, turnID, text string) error {
	return t.projector.AppendInput(transcript.InputFact{Status: transcript.InputSubmitted, TurnID: turnID, ItemID: itemID, Text: text})
}

func (t projectorTarget) AppendEvent(e *event.Event) error { return t.projector.AppendEvent(e) }

func (t projectorTarget) AppendError(err error) {
	if err == nil {
		return
	}
	t.projector.AppendInput(transcript.InputFact{Status: transcript.InputRejected, Text: err.Error()})
}

func (t projectorTarget) AppendErrorForTurn(turnID string, err error) {
	if err == nil {
		return
	}
	t.projector.AppendInput(transcript.InputFact{Status: transcript.InputRejected, TurnID: turnID, Text: err.Error()})
}

func (t projectorTarget) Snapshot() transcript.Snapshot { return t.projector.Snapshot() }

func fixtureInterleavedTextReasoningTools(t *testing.T, target assemblyTarget) {
	t.Helper()
	if err := target.AppendUserMessageForTurn("user:turn-1", "turn-1", "question"); err != nil {
		t.Fatalf("append prompt: %v", err)
	}
	events := []*event.Event{
		{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: event.GenerationStateStarted},
		{TurnID: "turn-1", GenerationID: "generation-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "thinking "},
		{TurnID: "turn-1", GenerationID: "generation-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "carefully"},
		{TurnID: "turn-1", GenerationID: "generation-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "answer "},
		{TurnID: "turn-1", GenerationID: "generation-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "visible"},
		{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: event.GenerationStateSucceeded},
		{TurnID: "turn-1", GenerationID: "generation-2", GenerationState: event.GenerationStateStarted},
		{TurnID: "turn-1", GenerationID: "generation-2", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"notes.txt"}`, Intent: "read notes", State: event.ToolCallStateStarted}},
		{TurnID: "turn-1", GenerationID: "generation-2", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Result: "contents", State: event.ToolCallStateSucceeded}},
		{TurnID: "turn-1", GenerationID: "generation-2", ToolCall: &event.ToolCallEvent{CallID: "call-2", Name: "bash", Arguments: `{"command":"ls"}`, State: event.ToolCallStateStarted}},
		{TurnID: "turn-1", GenerationID: "generation-2", ToolCall: &event.ToolCallEvent{CallID: "call-2", Name: "bash", Error: "exit status 1", State: event.ToolCallStateFailed}},
		{TurnID: "turn-1", GenerationID: "generation-2", GenerationState: event.GenerationStateSucceeded},
		{TurnID: "turn-1", Phase: event.TurnPhaseCompleted, End: true},
	}
	for _, e := range events {
		if err := target.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
}

func fixtureLegacyEventsWithoutIDs(t *testing.T, target assemblyTarget) {
	t.Helper()
	target.AppendUserMessage("question")
	events := []*event.Event{
		{Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "first "},
		{Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "second"},
		{Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "reasoning"},
		{Phase: event.TurnPhaseNoRecentActivity, Detail: "12s"},
		{Phase: event.TurnPhaseCheckingProvider},
		{Phase: event.TurnPhaseCompleted, End: true},
	}
	for _, e := range events {
		if err := target.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
}

func fixtureMonitorPhaseNotices(t *testing.T, target assemblyTarget) {
	t.Helper()
	events := []*event.Event{
		{Phase: event.TurnPhaseNoRecentActivity, Detail: "30s"},
		{Phase: event.TurnPhaseCheckingProvider},
		{Phase: event.TurnPhaseProviderReachable},
		{Phase: event.TurnPhaseProviderUnavailable, Detail: "connection refused"},
		{Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "token"},
		{Phase: event.TurnPhaseFailed, Detail: "stream stalled", End: true},
	}
	for _, e := range events {
		if err := target.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
}

func fixtureErrorBoundaries(t *testing.T, target assemblyTarget) {
	t.Helper()
	target.AppendErrorForTurn("turn-1", errors.New("first failure"))
	target.AppendErrorForTurn("turn-1", errors.New("second failure"))
	target.AppendError(errors.New("third failure"))
}

func TestConversationModelAndProjectorProduceIdenticalSnapshots(t *testing.T) {
	fixtures := map[string]func(*testing.T, assemblyTarget){
		"interleaved text reasoning tools": fixtureInterleavedTextReasoningTools,
		"legacy events without IDs":        fixtureLegacyEventsWithoutIDs,
		"monitor phase notices":            fixtureMonitorPhaseNotices,
		"error boundaries":                 fixtureErrorBoundaries,
	}
	for name, apply := range fixtures {
		wrapper := conversationTarget{model: NewConversationModel()}
		apply(t, wrapper)
		projector := projectorTarget{projector: transcript.NewTranscriptProjector()}
		apply(t, projector)
		if !reflect.DeepEqual(wrapper.Snapshot(), projector.Snapshot()) {
			t.Fatalf("fixture %q snapshots differ:\nwrapper=%+v\nprojector=%+v", name, wrapper.Snapshot(), projector.Snapshot())
		}
		if err := projector.Snapshot().Validate(); err != nil {
			t.Fatalf("fixture %q snapshot invalid: %v", name, err)
		}
	}
}

func TestRestoreConversationModelAndRestoreTranscriptProjectorMatch(t *testing.T) {
	wrapper := conversationTarget{model: NewConversationModel()}
	fixtureInterleavedTextReasoningTools(t, wrapper)
	snapshot := wrapper.Snapshot()
	restoredModel, err := RestoreConversationModel(snapshot)
	if err != nil {
		t.Fatalf("restore conversation model: %v", err)
	}
	restoredProjector, err := transcript.RestoreTranscriptProjector(snapshot)
	if err != nil {
		t.Fatalf("restore projector: %v", err)
	}
	if !reflect.DeepEqual(restoredModel.Projector.Snapshot(), restoredProjector.Snapshot()) {
		t.Fatalf("restore paths differ")
	}
	if !reflect.DeepEqual(restoredModel.Projector.Snapshot(), snapshot) {
		t.Fatalf("restore must reproduce the saved snapshot exactly")
	}
}
