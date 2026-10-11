package transcript

import (
	"reflect"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/event"
)

func submittedFact(turnID, itemID, text string) InputFact {
	return InputFact{Status: InputSubmitted, TurnID: turnID, ItemID: itemID, Text: text}
}

func startProjectorTurn(t *testing.T, p *TranscriptProjector, turnID string) {
	t.Helper()
	if err := p.AppendInput(submittedFact(turnID, "user:"+turnID, "question")); err != nil {
		t.Fatalf("append input: %v", err)
	}
}

func snapshotItem(t *testing.T, snapshot Snapshot, itemID string) Item {
	t.Helper()
	for _, item := range snapshot.Items {
		if string(item.ID) == itemID {
			return item
		}
	}
	t.Fatalf("item %q not found in snapshot", itemID)
	return Item{}
}

func TestProjectorInputFactsAppendPromptOnceAndErrorsOnce(t *testing.T) {
	projector := NewTranscriptProjector()
	if err := projector.AppendInput(submittedFact("turn-1", "user-1", "question")); err != nil {
		t.Fatalf("append submitted: %v", err)
	}
	if err := projector.AppendInput(InputFact{Status: InputAccepted, TurnID: "turn-1"}); err != nil {
		t.Fatalf("append accepted: %v", err)
	}
	snapshot := projector.Snapshot()
	prompts := 0
	notices := 0
	for _, item := range snapshot.Items {
		if item.Kind == KindUserMessage {
			prompts++
		}
		if item.Kind == KindNotice {
			notices++
		}
	}
	if prompts != 1 || notices != 0 {
		t.Fatalf("accepted fact must not append a second prompt or a notice: prompts=%d notices=%d", prompts, notices)
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateRunning {
		t.Fatalf("accepted fact must keep the turn open: %+v", snapshot.Turns)
	}
	if err := projector.AppendInput(InputFact{Status: InputRejected, TurnID: "turn-1", Text: "boom"}); err != nil {
		t.Fatalf("append rejected: %v", err)
	}
	snapshot = projector.Snapshot()
	notices = 0
	for _, item := range snapshot.Items {
		if item.Kind == KindNotice {
			notices++
			if item.Text != "[Error: boom]" || item.State != StateFailed {
				t.Fatalf("unexpected error notice: %+v", item)
			}
		}
	}
	if notices != 1 {
		t.Fatalf("rejected fact must append exactly one error notice: %d", notices)
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateFailed {
		t.Fatalf("rejected fact must fail the open turn: %+v", snapshot.Turns)
	}
}

func TestProjectorSubmittedFactGeneratesIDsInLegacyOrder(t *testing.T) {
	projector := NewTranscriptProjector()
	if err := projector.AppendInput(InputFact{Status: InputSubmitted, Text: "question"}); err != nil {
		t.Fatalf("append submitted: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Turns) != 1 || string(snapshot.Turns[0].ID) != "turn-1" {
		t.Fatalf("generated turn ID mismatch: %+v", snapshot.Turns)
	}
	if len(snapshot.Items) != 1 || string(snapshot.Items[0].ID) != "user-2" {
		t.Fatalf("generated item ID must follow the turn ID: %+v", snapshot.Items)
	}
}

func TestProjectorAcceptedFactOpensTurnIdempotently(t *testing.T) {
	projector := NewTranscriptProjector()
	if err := projector.AppendInput(InputFact{Status: InputAccepted, TurnID: "command-1"}); err != nil {
		t.Fatalf("first accepted: %v", err)
	}
	if err := projector.AppendInput(InputFact{Status: InputAccepted, TurnID: "command-1"}); err != nil {
		t.Fatalf("repeat accepted must be idempotent: %v", err)
	}
	if err := projector.AppendInput(InputFact{Status: InputAccepted}); err != nil {
		t.Fatalf("accepted without a turn ID must be a no-op: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateRunning {
		t.Fatalf("accepted fact must open exactly one running turn: %+v", snapshot.Turns)
	}
	if len(snapshot.Items) != 0 {
		t.Fatalf("accepted fact must not append items: %+v", snapshot.Items)
	}
}

func TestProjectorRejectedFactOnUnknownTurnStartsSyntheticTurn(t *testing.T) {
	projector := NewTranscriptProjector()
	if err := projector.AppendInput(InputFact{Status: InputRejected, TurnID: "unknown-turn", Text: "boom"}); err != nil {
		t.Fatalf("append rejected: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Turns) != 1 || string(snapshot.Turns[0].ID) != "turn-1" || snapshot.Turns[0].State != StateFailed {
		t.Fatalf("rejected fact must open and fail a synthetic turn: %+v", snapshot.Turns)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].Kind != KindNotice || snapshot.Items[0].Text != "[Error: boom]" {
		t.Fatalf("rejected fact must append the error notice to the synthetic turn: %+v", snapshot.Items)
	}
}

func TestProjectorLegacyGenerationMappingGroupsStreamingRuns(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	for _, chunk := range []string{"hello ", "world"} {
		if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: chunk}); err != nil {
			t.Fatalf("append streaming chunk: %v", err)
		}
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "thinking"}); err != nil {
		t.Fatalf("append reasoning: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Generations) != 1 || string(snapshot.Generations[0].ID) != "generation-1" {
		t.Fatalf("legacy streaming events must share one mapped generation: %+v", snapshot.Generations)
	}
	text := snapshotItem(t, snapshot, "text-2")
	if text.Kind != KindAssistantText || text.Text != "hello world" {
		t.Fatalf("streaming text chunks must group into one run: %+v", text)
	}
	reasoning := snapshotItem(t, snapshot, "text-3")
	if reasoning.Kind != KindReasoning || reasoning.Text != "thinking" {
		t.Fatalf("kind switch must split the text run: %+v", reasoning)
	}
}

func TestProjectorTerminalGenerationAutoStartsUnknownAndKeepsTurnOpen(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-9", GenerationState: event.GenerationStateSucceeded}); err != nil {
		t.Fatalf("terminal generation event: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Generations) != 1 || snapshot.Generations[0].State != StateSucceeded {
		t.Fatalf("unknown terminal generation must auto-start then finish: %+v", snapshot.Generations)
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateRunning {
		t.Fatalf("terminal generation event must not finish the active turn: %+v", snapshot.Turns)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-10", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("turn must still accept a new generation: %v", err)
	}
}

func TestProjectorToolStartOutcomeMatchingAndErrors(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	start := &event.Event{TurnID: "turn-1", GenerationID: "gen-1", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, Intent: "read a", State: event.ToolCallStateStarted}}
	if err := projector.AppendEvent(start); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	outcome := &event.Event{TurnID: "turn-1", GenerationID: "gen-1", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Error: "missing file", State: event.ToolCallStateFailed}}
	if err := projector.AppendEvent(outcome); err != nil {
		t.Fatalf("tool outcome: %v", err)
	}
	snapshot := projector.Snapshot()
	tool := snapshotItem(t, snapshot, "tool-1")
	if tool.Kind != KindToolInvocation || tool.State != StateFailed || tool.Tool == nil || tool.Tool.Error != "missing file" || tool.Tool.Intent != "read a" {
		t.Fatalf("tool outcome must match the started call item: %+v", tool)
	}
	if err := projector.AppendEvent(start); err == nil || !strings.Contains(err.Error(), "duplicate tool start") {
		t.Fatalf("duplicate tool start must error: %v", err)
	}
	unknown := &event.Event{TurnID: "turn-1", GenerationID: "gen-1", ToolCall: &event.ToolCallEvent{CallID: "call-2", Name: "bash", State: event.ToolCallStateSucceeded}}
	if err := projector.AppendEvent(unknown); err == nil || !strings.Contains(err.Error(), "tool outcome for unknown call") {
		t.Fatalf("outcome for unknown call must error: %v", err)
	}
}

func TestProjectorReasoningNewlineGuard(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "\n"}); err != nil {
		t.Fatalf("leading newline reasoning: %v", err)
	}
	if len(projector.Snapshot().Items) != 1 {
		t.Fatalf("newline reasoning must be skipped when it opens the run: %+v", projector.Snapshot().Items)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "think"}); err != nil {
		t.Fatalf("reasoning content: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "\n"}); err != nil {
		t.Fatalf("newline reasoning inside an open reasoning run: %v", err)
	}
	reasoning := snapshotItem(t, projector.Snapshot(), "text-1")
	if reasoning.Text != "think\n" {
		t.Fatalf("newline reasoning must append once the run is reasoning: %q", reasoning.Text)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "\n"}); err != nil {
		t.Fatalf("newline text: %v", err)
	}
	text := snapshotItem(t, projector.Snapshot(), "text-2")
	if text.Kind != KindAssistantText || text.Text != "\n" {
		t.Fatalf("the guard must not skip newline text runs: %+v", text)
	}
}

func TestProjectorPhaseNoticesUseLegacyStrings(t *testing.T) {
	projector := NewTranscriptProjector()
	events := []*event.Event{
		{Phase: event.TurnPhaseNoRecentActivity, Detail: "12s"},
		{Phase: event.TurnPhaseCheckingProvider},
		{Phase: event.TurnPhaseProviderReachable},
		{Phase: event.TurnPhaseProviderUnavailable, Detail: "connection refused"},
		{Phase: event.TurnPhaseCanceled, End: true},
	}
	for _, e := range events {
		if err := projector.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
	snapshot := projector.Snapshot()
	want := []string{
		"[No activity for 12s]",
		"[Checking provider reachability]",
		"[Provider reachable; active stream may still be stalled]",
		"[Provider unavailable: connection refused]",
		"[Turn canceled]",
	}
	if len(snapshot.Items) != len(want) {
		t.Fatalf("notice count mismatch: %+v", snapshot.Items)
	}
	for index, text := range want {
		if snapshot.Items[index].Kind != KindNotice || snapshot.Items[index].Text != text {
			t.Fatalf("notice %d mismatch: %+v", index, snapshot.Items[index])
		}
	}
	if snapshot.Items[4].State != StateCanceled {
		t.Fatalf("canceled phase notice must carry the canceled state: %+v", snapshot.Items[4])
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateCanceled {
		t.Fatalf("end event must cancel the synthetic turn: %+v", snapshot.Turns)
	}
}

func TestProjectorEndClosesAllTurnGenerations(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-a", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start gen-a: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-a", GenerationState: event.GenerationStateSucceeded}); err != nil {
		t.Fatalf("finish gen-a: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-b", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start gen-b: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", Phase: event.TurnPhaseFailed, End: true}); err != nil {
		t.Fatalf("end event: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateFailed {
		t.Fatalf("end event must fail the turn: %+v", snapshot.Turns)
	}
	if len(snapshot.Generations) != 2 {
		t.Fatalf("both generations must be closed: %+v", snapshot.Generations)
	}
	for _, generation := range snapshot.Generations {
		if generation.ID == "gen-a" && generation.State != StateSucceeded {
			t.Fatalf("already-finished generation must keep its outcome: %+v", generation)
		}
		if generation.ID == "gen-b" && generation.State != StateFailed {
			t.Fatalf("open generation must close with the turn outcome: %+v", generation)
		}
	}
	// Whitebox: the End handler must also close the projector's own
	// open-generation map entries, not only the transcript's cascade.
	for key, open := range projector.generations {
		if key.turnID == "turn-1" && open {
			t.Fatalf("End must clear the projector's open-generation map entry: %+v", key)
		}
	}
}

func TestProjectorStreamIsolationAcrossInterleavedFixtures(t *testing.T) {
	primary := NewTranscriptProjector()
	child := NewTranscriptProjector()
	if err := primary.AppendInput(submittedFact("primary-turn", "user-primary", "primary question")); err != nil {
		t.Fatalf("primary prompt: %v", err)
	}
	if err := child.AppendInput(submittedFact("child-turn", "user-child", "child question")); err != nil {
		t.Fatalf("child prompt: %v", err)
	}
	pairs := []struct {
		primaryEvent *event.Event
		childEvent   *event.Event
	}{
		{
			primaryEvent: &event.Event{TurnID: "primary-turn", GenerationID: "gen-primary", GenerationState: event.GenerationStateStarted},
			childEvent:   &event.Event{TurnID: "child-turn", GenerationID: "gen-child", GenerationState: event.GenerationStateStarted},
		},
		{
			primaryEvent: &event.Event{TurnID: "primary-turn", GenerationID: "gen-primary", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "primary answer"},
			childEvent:   &event.Event{TurnID: "child-turn", GenerationID: "gen-child", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "child answer"},
		},
		{
			primaryEvent: &event.Event{TurnID: "primary-turn", GenerationID: "gen-primary", GenerationState: event.GenerationStateSucceeded},
			childEvent:   &event.Event{TurnID: "child-turn", GenerationID: "gen-child", Phase: event.TurnPhaseCompleted, End: true},
		},
	}
	for _, pair := range pairs {
		if err := primary.AppendEvent(pair.primaryEvent); err != nil {
			t.Fatalf("primary event: %v", err)
		}
		if err := child.AppendEvent(pair.childEvent); err != nil {
			t.Fatalf("child event: %v", err)
		}
	}
	primarySnapshot := primary.Snapshot()
	if len(primarySnapshot.Turns) != 1 || string(primarySnapshot.Turns[0].ID) != "primary-turn" || primarySnapshot.Turns[0].State != StateRunning {
		t.Fatalf("primary stream must stay independent and open: %+v", primarySnapshot.Turns)
	}
	for _, item := range primarySnapshot.Items {
		if string(item.TurnID) == "child-turn" {
			t.Fatalf("child output contaminated the primary stream: %+v", item)
		}
	}
	childSnapshot := child.Snapshot()
	if len(childSnapshot.Turns) != 1 || string(childSnapshot.Turns[0].ID) != "child-turn" || childSnapshot.Turns[0].State != StateSucceeded {
		t.Fatalf("child stream must reduce independently: %+v", childSnapshot.Turns)
	}
}

func TestProjectorStreamFilterRejectsForeignChildCompletion(t *testing.T) {
	primary := NewTranscriptProjector(WithStreamFilter(func(e *event.Event) bool {
		return e.ActorType != event.ActorTypeSubAgent
	}))
	startProjectorTurn(t, primary, "primary-turn")
	if err := primary.AppendEvent(&event.Event{TurnID: "primary-turn", GenerationID: "gen-primary", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	if err := primary.AppendEvent(&event.Event{TurnID: "primary-turn", GenerationID: "gen-primary", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "primary answer"}); err != nil {
		t.Fatalf("streaming text: %v", err)
	}
	foreign := &event.Event{ActorType: event.ActorTypeSubAgent, TurnID: "child-turn", GenerationID: "gen-child", Phase: event.TurnPhaseCompleted, End: true}
	if err := primary.AppendEvent(foreign); err != nil {
		t.Fatalf("foreign child completion must be ignored, not an error: %v", err)
	}
	snapshot := primary.Snapshot()
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateRunning {
		t.Fatalf("foreign child completion must not finish the primary turn: %+v", snapshot.Turns)
	}
	for _, item := range snapshot.Items {
		if string(item.TurnID) == "child-turn" {
			t.Fatalf("foreign child event must not attach to the primary stream: %+v", item)
		}
	}
	if err := primary.AppendEvent(&event.Event{TurnID: "primary-turn", GenerationID: "gen-primary", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: " continued"}); err != nil {
		t.Fatalf("primary run must stay open after a filtered foreign event: %v", err)
	}
	text := snapshotItem(t, primary.Snapshot(), "text-1")
	if text.Text != "primary answer continued" {
		t.Fatalf("primary text run must stay intact: %+v", text)
	}
}

func TestProjectorRestoreIsIdempotentAndAdvancesIDs(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	events := []*event.Event{
		{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted},
		{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "thinking"},
		{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "answer"},
		{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateSucceeded},
		{TurnID: "turn-1", GenerationID: "gen-2", GenerationState: event.GenerationStateStarted},
		{TurnID: "turn-1", GenerationID: "gen-2", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, State: event.ToolCallStateStarted}},
		{TurnID: "turn-1", GenerationID: "gen-2", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Result: "contents", State: event.ToolCallStateSucceeded}},
		{TurnID: "turn-1", GenerationID: "gen-2", GenerationState: event.GenerationStateSucceeded},
		{TurnID: "turn-1", Phase: event.TurnPhaseCompleted, End: true},
	}
	for _, e := range events {
		if err := projector.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
	first := projector.Snapshot()
	restored, err := RestoreTranscriptProjector(first)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	second := restored.Snapshot()
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("restore must reproduce the snapshot exactly:\nfirst=%+v\nsecond=%+v", first, second)
	}
	again, err := RestoreTranscriptProjector(second)
	if err != nil {
		t.Fatalf("restore again: %v", err)
	}
	if !reflect.DeepEqual(second, again.Snapshot()) {
		t.Fatalf("restore must be idempotent")
	}
	if err := restored.AppendInput(InputFact{Status: InputSubmitted, Text: "next question"}); err != nil {
		t.Fatalf("append after restore: %v", err)
	}
	next := restored.Snapshot()
	if len(next.Turns) != 2 || string(next.Turns[1].ID) != "turn-4" {
		t.Fatalf("restored projector must continue the ID sequence past saved IDs: %+v", next.Turns)
	}
	if err := next.Validate(); err != nil {
		t.Fatalf("restored continuation snapshot invalid: %v", err)
	}
}

func TestProjectorRestoreDoesNotRestartNormalizedWork(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "partial"}); err != nil {
		t.Fatalf("streaming text: %v", err)
	}
	normalized, err := NormalizeInterrupted(projector.Snapshot())
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	again, err := NormalizeInterrupted(normalized)
	if err != nil {
		t.Fatalf("normalize again: %v", err)
	}
	if !reflect.DeepEqual(normalized, again) {
		t.Fatalf("NormalizeInterrupted must be idempotent")
	}
	restored, err := RestoreTranscriptProjector(normalized)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !reflect.DeepEqual(restored.Snapshot(), normalized) {
		t.Fatalf("restore must reproduce the normalized snapshot exactly")
	}
	if err := restored.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err == nil {
		t.Fatalf("restored terminal turn must not restart a saved generation")
	}
	if err := restored.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "more"}); err == nil {
		t.Fatalf("restored terminal turn must not accept new streaming work")
	}
	if !reflect.DeepEqual(restored.Snapshot(), normalized) {
		t.Fatalf("rejected events must not mutate the restored transcript")
	}
}

func TestProjectorSnapshotIsDefensiveCopy(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, State: event.ToolCallStateStarted}}); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	before := projector.Snapshot()
	snapshot := projector.Snapshot()
	snapshot.Turns[0].State = StateFailed
	snapshot.Items[0].Text = "mutated"
	snapshot.Items[1].Tool.Result = "mutated"
	snapshot.Items = append(snapshot.Items, Item{ID: "extra", TurnID: "turn-1", Kind: KindNotice, State: StateSucceeded, Text: "extra"})
	if !reflect.DeepEqual(projector.Snapshot(), before) {
		t.Fatalf("mutating a returned snapshot must not change projector state")
	}
}

func TestProjectorSubscribeDeliversSnapshotCopies(t *testing.T) {
	projector := NewTranscriptProjector()
	var received []Snapshot
	cancel := projector.Subscribe(func(snapshot Snapshot) {
		received = append(received, snapshot)
	})
	defer cancel()
	if len(received) != 1 || len(received[0].Items) != 0 {
		t.Fatalf("subscription must deliver the current snapshot immediately: %+v", received)
	}
	startProjectorTurn(t, projector, "turn-1")
	if len(received) < 2 {
		t.Fatalf("subscription must deliver mutations: %d", len(received))
	}
	last := received[len(received)-1]
	if len(last.Items) != 1 || string(last.Items[0].ID) != "user:turn-1" {
		t.Fatalf("subscription snapshot mismatch: %+v", last.Items)
	}
}

func TestProjectorRestoreContinuesRunningTurn(t *testing.T) {
	build := func() *TranscriptProjector {
		projector := NewTranscriptProjector()
		if err := projector.AppendInput(submittedFact("turn-1", "user-1", "question")); err != nil {
			t.Fatalf("append prompt: %v", err)
		}
		events := []*event.Event{
			{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted},
			{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "thinking"},
			{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "partial answer"},
			{TurnID: "turn-1", GenerationID: "gen-1", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a"}`, State: event.ToolCallStateStarted}},
		}
		for _, e := range events {
			if err := projector.AppendEvent(e); err != nil {
				t.Fatalf("append event: %v", err)
			}
		}
		return projector
	}
	uninterrupted := build()
	mid := uninterrupted.Snapshot()
	restored, err := RestoreTranscriptProjector(mid)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	// Whitebox: restore must rebuild every semantic map from the open work.
	if !restored.openTurns["turn-1"] {
		t.Fatalf("restore must reopen the saved running turn")
	}
	if !restored.generations[generationKey{turnID: "turn-1", generationID: "gen-1"}] {
		t.Fatalf("restore must reopen the saved running generation")
	}
	if _, ok := restored.toolItems[toolKey{turnID: "turn-1", generationID: "gen-1", callID: "call-1"}]; !ok {
		t.Fatalf("restore must rebuild the open tool-call map")
	}
	group := runGroup{turnID: "turn-1", generationID: "gen-1"}
	if _, ok := restored.textRuns[runKey{group: group, kind: KindAssistantText}]; !ok {
		t.Fatalf("restore must rebuild the open assistant text run")
	}
	if _, ok := restored.textRuns[runKey{group: group, kind: KindReasoning}]; !ok {
		t.Fatalf("restore must rebuild the open reasoning run")
	}
	if restored.lastRunKind[group] != KindAssistantText {
		t.Fatalf("restore must rebuild the last-run kind: %v", restored.lastRunKind[group])
	}
	continuation := []*event.Event{
		{TurnID: "turn-1", GenerationID: "gen-1", ToolCall: &event.ToolCallEvent{CallID: "call-1", Name: "read_file", Result: "contents", State: event.ToolCallStateSucceeded}},
		{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: " continued"},
		{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateSucceeded},
	}
	for _, projector := range []*TranscriptProjector{uninterrupted, restored} {
		for _, e := range continuation {
			if err := projector.AppendEvent(e); err != nil {
				t.Fatalf("continuation event: %v", err)
			}
		}
		if err := projector.AppendInput(InputFact{Status: InputRejected, TurnID: "turn-1", Text: "late failure"}); err != nil {
			t.Fatalf("rejected continuation on the open turn: %v", err)
		}
	}
	if !reflect.DeepEqual(uninterrupted.Snapshot(), restored.Snapshot()) {
		t.Fatalf("restored continuation must match the uninterrupted one exactly:\nuninterrupted=%+v\nrestored=%+v", uninterrupted.Snapshot(), restored.Snapshot())
	}
}

func TestProjectorRestoreAdvancesPastGenerationIDs(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	events := []*event.Event{
		{TurnID: "turn-1", GenerationID: "generation-9", GenerationState: event.GenerationStateStarted},
		{TurnID: "turn-1", GenerationID: "generation-9", GenerationState: event.GenerationStateSucceeded},
		{TurnID: "turn-1", Phase: event.TurnPhaseCompleted, End: true},
	}
	for _, e := range events {
		if err := projector.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
	restored, err := RestoreTranscriptProjector(projector.Snapshot())
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restored.nextID != 9 {
		t.Fatalf("restore must advance the ID sequence past saved generation IDs: %d", restored.nextID)
	}
	if err := restored.AppendInput(InputFact{Status: InputSubmitted, Text: "next question"}); err != nil {
		t.Fatalf("append after restore: %v", err)
	}
	snapshot := restored.Snapshot()
	if len(snapshot.Turns) != 2 || string(snapshot.Turns[1].ID) != "turn-10" {
		t.Fatalf("generated IDs must continue past the saved generation-9: %+v", snapshot.Turns)
	}
	if len(snapshot.Items) != 2 || string(snapshot.Items[1].ID) != "user-11" {
		t.Fatalf("generated item IDs must continue past the saved IDs: %+v", snapshot.Items)
	}
}

func TestProjectorEmptyStreamingContentSkipped(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: ""}); err != nil {
		t.Fatalf("empty streaming text: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: ""}); err != nil {
		t.Fatalf("empty streaming reasoning: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Items) != 1 || snapshot.Items[0].ID != "user:turn-1" {
		t.Fatalf("empty streaming content must not open an item: %+v", snapshot.Items)
	}
}

func TestProjectorDuplicateGenerationStartErrorText(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("first generation start: %v", err)
	}
	err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted})
	if err == nil || err.Error() != `generation "gen-1" already started for turn "turn-1"` {
		t.Fatalf("duplicate generation start must report the pinned error text: %v", err)
	}
}

func TestProjectorKindSwitchBackStartsNewTextRun(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-1", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	events := []*event.Event{
		{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "first"},
		{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeReasoning, Phase: event.TurnPhaseStreamingReasoning, Content: "middle"},
		{TurnID: "turn-1", GenerationID: "gen-1", Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "second"},
	}
	for _, e := range events {
		if err := projector.AppendEvent(e); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
	first := snapshotItem(t, projector.Snapshot(), "text-1")
	if first.Kind != KindAssistantText || first.Text != "first" {
		t.Fatalf("the first text run must stay separate: %+v", first)
	}
	third := snapshotItem(t, projector.Snapshot(), "text-3")
	if third.Kind != KindAssistantText || third.Text != "second" {
		t.Fatalf("switching back to text must open a new text run: %+v", third)
	}
}

func TestProjectorOrphanEventAfterEndOpensFreshTurn(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "primary")
	if err := projector.AppendEvent(&event.Event{TurnID: "primary", GenerationID: "gen-a", GenerationState: event.GenerationStateStarted}); err != nil {
		t.Fatalf("start generation: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "primary", Phase: event.TurnPhaseCompleted, End: true}); err != nil {
		t.Fatalf("end event: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{Type: event.EventTypeText, Phase: event.TurnPhaseStreamingText, Content: "orphan token"}); err != nil {
		t.Fatalf("orphan event after End: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Turns) != 2 {
		t.Fatalf("an orphan event with no turn ID must open a fresh turn, not re-home into the ended one: %+v", snapshot.Turns)
	}
	if snapshot.Turns[0].ID != "primary" || snapshot.Turns[0].State != StateSucceeded {
		t.Fatalf("the ended turn must stay terminal: %+v", snapshot.Turns[0])
	}
	if snapshot.Turns[1].ID != "turn-1" || snapshot.Turns[1].State != StateRunning {
		t.Fatalf("the synthetic turn must be running: %+v", snapshot.Turns[1])
	}
	orphan := snapshotItem(t, snapshot, "text-3")
	if string(orphan.TurnID) != "turn-1" {
		t.Fatalf("the orphan run must belong to the fresh turn: %+v", orphan)
	}
}

func TestProjectorFailedPhaseNoticeStrings(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", Phase: event.TurnPhaseFailed}); err != nil {
		t.Fatalf("bare failed phase: %v", err)
	}
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", Phase: event.TurnPhaseFailed, Detail: "stream stalled"}); err != nil {
		t.Fatalf("detailed failed phase: %v", err)
	}
	bare := snapshotItem(t, projector.Snapshot(), "notice-1")
	if bare.Kind != KindNotice || bare.Text != "[Turn failed]" || bare.State != StateFailed {
		t.Fatalf("bare failed-phase notice mismatch: %+v", bare)
	}
	detailed := snapshotItem(t, projector.Snapshot(), "notice-2")
	if detailed.Kind != KindNotice || detailed.Text != "[Turn failed: stream stalled]" || detailed.State != StateFailed {
		t.Fatalf("detailed failed-phase notice mismatch: %+v", detailed)
	}
}

func TestProjectorIncompleteGenerationIsTerminal(t *testing.T) {
	projector := NewTranscriptProjector()
	startProjectorTurn(t, projector, "turn-1")
	if err := projector.AppendEvent(&event.Event{TurnID: "turn-1", GenerationID: "gen-9", GenerationState: event.GenerationStateIncomplete}); err != nil {
		t.Fatalf("incomplete generation event: %v", err)
	}
	snapshot := projector.Snapshot()
	if len(snapshot.Generations) != 1 || snapshot.Generations[0].ID != "gen-9" || snapshot.Generations[0].State != StateIncomplete {
		t.Fatalf("an incomplete generation state must take the terminal auto-start-then-finish path: %+v", snapshot.Generations)
	}
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != StateRunning {
		t.Fatalf("the terminal generation event must not finish the turn: %+v", snapshot.Turns)
	}
}
