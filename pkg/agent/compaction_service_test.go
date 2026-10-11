package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/provider"
)

// newStandaloneEventEmitter builds the scoped emitter a direct service test
// publishes through: a hub with no agent behind it, so a service run that works
// against it demonstrably reaches no Agent state.
func newStandaloneEventEmitter() (EventEmitter, <-chan *Event, func()) {
	hub := newEventHub(make(chan int, 1), slog.Default())
	stream, unsubscribe := hub.subscribe(func() *Event { return nil })
	emitter := EventEmitter{hub: hub, actorID: uuid.New(), actorType: ActorTypeUnknown}
	return emitter, stream, unsubscribe
}

func collectTurnEvents(t *testing.T, stream <-chan *Event) []*Event {
	t.Helper()
	var events []*Event
	for {
		select {
		case event := <-stream:
			if event.Kind != EventKindTurn {
				continue
			}
			events = append(events, event)
			if event.End {
				return events
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for compaction event")
		}
	}
}

func serviceTestHistory() *ConversationHistory {
	history := newConversationHistory()
	history.Install([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "original system and skills"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "latest response"),
	}, 3)
	return history
}

// historyMutatingCompactor returns a valid result while mutating the history
// owner it was handed, so the service's captured version is stale by the time
// it compares-and-replaces.
type historyMutatingCompactor struct {
	history *ConversationHistory
	prompt  string
	result  CompactionResult
}

func (c *historyMutatingCompactor) Compact(_ context.Context, _ CompactionInput) (CompactionResult, error) {
	c.history.AppendUserPrompt(c.prompt)
	return c.result, nil
}

// cancelBeforeReturnCompactor ends the operation it runs on and then reports a
// valid result, so the service must reject its own result before replacing.
type cancelBeforeReturnCompactor struct {
	agent  *Agent
	result CompactionResult
}

func (c *cancelBeforeReturnCompactor) Compact(_ context.Context, _ CompactionInput) (CompactionResult, error) {
	c.agent.Terminate()
	return c.result, nil
}

func TestCompactionServiceCompactsAConversationWithoutAnAgent(t *testing.T) {
	history := serviceTestHistory()
	var recorder mutationRecorder
	history.Subscribe(recorder.record)
	compactor := &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}}
	emitter, stream, unsubscribe := newStandaloneEventEmitter()
	defer unsubscribe()

	service := newCompactionService(newActivityMonitor(newProviderTypeLifecycle(provider.Index)), compactor, slog.Default())
	outcome := service.Compact(context.Background(), CompactionRequest{
		History: history,
		Model:   modelRuntimeSnapshot{ProviderKey: "service-test", ModelID: "service-model"},
		Monitor: DefaultTurnMonitorOptions(),
		Emitter: emitter,
	})

	events := collectTurnEvents(t, stream)
	if len(events) != 3 || events[0].Phase != TurnPhaseCompacting || events[0].Content != "[Compacting prior context]" ||
		events[1].Phase != TurnPhaseCompacting || events[1].Content != "[Compacting recent work]" ||
		events[2].Phase != TurnPhaseCompacted || events[2].Content != "[Conversation compacted]" || !events[2].End {
		t.Fatalf("service compaction events: %+v", events)
	}
	if outcome.Phase != TurnPhaseCompacted || outcome.Detail != "" {
		t.Fatalf("service outcome = %+v", outcome)
	}

	messages, lastUserIndex, version := history.Snapshot()
	if len(messages) != 4 || lastUserIndex != 2 || messages[2].Parts[0].(llms.TextContent).Text != "latest prompt" {
		t.Fatalf("service did not replace the history under its contract: %d messages, index %d", len(messages), lastUserIndex)
	}
	if version != 2 {
		t.Fatalf("history version after replacement = %d, want 2", version)
	}

	// The observer received the committed replacement: the published mutation
	// carries the replaced version and decodes back to the compacted history,
	// so persistence sees the committed version and the last user prompt is
	// retained inside it.
	mutations := recorder.all()
	if len(mutations) != 2 || mutations[1].Version != version || mutations[1].Err != nil {
		t.Fatalf("mutation deliveries after replacement: %+v", mutations)
	}
	decoded, decodedIndex, err := DecodeHistory(mutations[1].Data)
	if err != nil || decodedIndex != 2 || len(decoded) != 4 || decoded[2].Parts[0].(llms.TextContent).Text != "latest prompt" {
		t.Fatalf("published mutation does not carry the compacted history: %+v, %v", mutations[1], err)
	}
}

func TestCompactionServiceStaleVersionReplacementIsRejected(t *testing.T) {
	history := serviceTestHistory()
	var recorder mutationRecorder
	history.Subscribe(recorder.record)
	_, _, versionBefore := history.Snapshot()
	compactor := &historyMutatingCompactor{
		history: history,
		prompt:  "a prompt arrived during compaction",
		result:  CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"},
	}
	emitter, stream, unsubscribe := newStandaloneEventEmitter()
	defer unsubscribe()

	service := newCompactionService(newActivityMonitor(newProviderTypeLifecycle(provider.Index)), compactor, slog.Default())
	outcome := service.Compact(context.Background(), CompactionRequest{
		History: history,
		Model:   modelRuntimeSnapshot{ProviderKey: "service-test", ModelID: "service-model"},
		Monitor: DefaultTurnMonitorOptions(),
		Emitter: emitter,
	})

	event := receiveEvent(t, stream, func(event *Event) bool { return event.Kind == EventKindTurn && event.End })
	if event.Phase != TurnPhaseFailed || event.Type != EventTypeError || !event.End {
		t.Fatalf("stale replacement terminal = %+v", event)
	}
	if outcome.Phase != TurnPhaseFailed || outcome.Detail != "conversation changed while compaction was running" {
		t.Fatalf("stale replacement outcome = %+v", outcome)
	}

	messages, lastUserIndex, version := history.Snapshot()
	if len(messages) != 6 || lastUserIndex != 5 || messages[5].Parts[0].(llms.TextContent).Text != "a prompt arrived during compaction" {
		t.Fatalf("a rejected replacement changed the conversation: %d messages, index %d", len(messages), lastUserIndex)
	}
	if version != versionBefore+1 {
		t.Fatalf("a rejected replacement changed the version from %d to %d", versionBefore, version)
	}
	// Only the initial snapshot and the compactor's own append were published;
	// the rejected replacement published nothing.
	if got := recorder.count(); got != 2 {
		t.Fatalf("mutation deliveries after a rejected replacement = %d, want 2", got)
	}
}

func TestCompactionCanceledDuringCompactorLeavesHistoryUntouched(t *testing.T) {
	compactor := &cancelBeforeReturnCompactor{result: CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}}
	a := NewAgent(WithConversationCompactor(compactor))
	compactor.agent = a
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}, 3)
	var recorder mutationRecorder
	defer a.SubscribeHistory(recorder.record)()
	_, _, versionBefore := a.history.Snapshot()

	events := runCompactionAndCollectEvents(t, a)
	if len(events) != 1 {
		t.Fatalf("canceled-before-replacement events: %+v", events)
	}
	event := events[0]
	if event.Phase != TurnPhaseCanceled || event.Type != EventTypeError || event.Content != "[Compaction canceled]" || !event.End {
		t.Fatalf("canceled-before-replacement terminal = %+v", event)
	}

	messages, lastUserIndex, version := a.history.Snapshot()
	if len(messages) != 4 || lastUserIndex != 3 || messages[3].Parts[0].(llms.TextContent).Text != "latest prompt" {
		t.Fatalf("a canceled compaction changed the conversation: %d messages, index %d", len(messages), lastUserIndex)
	}
	if version != versionBefore {
		t.Fatalf("a canceled compaction changed the version from %d to %d", versionBefore, version)
	}
	if got := recorder.count(); got != 1 {
		t.Fatalf("mutation deliveries after a canceled compaction = %d, want only the initial snapshot", got)
	}
}

func TestCompactionInvalidSummaryLeavesHistoryUntouched(t *testing.T) {
	compactor := &fixedConversationCompactor{result: CompactionResult{PostPromptWork: "work summary"}}
	a := NewAgent(WithConversationCompactor(compactor))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "latest response"),
	}, 3)
	var recorder mutationRecorder
	defer a.SubscribeHistory(recorder.record)()
	_, _, versionBefore := a.history.Snapshot()

	events := runCompactionAndCollectEvents(t, a)
	event := events[len(events)-1]
	if event.Phase != TurnPhaseFailed || event.Type != EventTypeError || !event.End {
		t.Fatalf("invalid-summary terminal = %+v", event)
	}
	if event.Detail != "compactor returned an empty prior-context summary" {
		t.Fatalf("invalid-summary detail = %q", event.Detail)
	}

	messages, lastUserIndex, version := a.history.Snapshot()
	if len(messages) != 5 || lastUserIndex != 3 {
		t.Fatalf("an invalid summary changed the conversation: %d messages, index %d", len(messages), lastUserIndex)
	}
	if version != versionBefore {
		t.Fatalf("an invalid summary changed the version from %d to %d", versionBefore, version)
	}
	if got := recorder.count(); got != 1 {
		t.Fatalf("mutation deliveries after an invalid summary = %d, want only the initial snapshot", got)
	}
}

func TestCompactionNothingToCompactWithoutTrackedPrompt(t *testing.T) {
	compactor := &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior", PostPromptWork: "work"}}
	a := NewAgent(WithConversationCompactor(compactor))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
	}, -1)
	messagesBefore, indexBefore, versionBefore := a.history.Snapshot()

	events := runCompactionAndCollectEvents(t, a)
	if len(events) != 1 {
		t.Fatalf("no-tracked-prompt events: %+v", events)
	}
	event := events[0]
	if event.Phase != TurnPhaseCompacted || event.Type != EventTypeOperation || event.Content != "[Nothing to compact]" ||
		event.Detail != "no tracked user prompt" || !event.End {
		t.Fatalf("no-tracked-prompt terminal = %+v", event)
	}
	if compactor.calls != 0 {
		t.Fatalf("the no-op guard ran the compactor %d times", compactor.calls)
	}
	messagesAfter, indexAfter, versionAfter := a.history.Snapshot()
	if len(messagesAfter) != len(messagesBefore) || indexAfter != indexBefore {
		t.Fatalf("the no-op guard changed the conversation from %d messages/index %d to %d messages/index %d",
			len(messagesBefore), indexBefore, len(messagesAfter), indexAfter)
	}
	if versionAfter != versionBefore {
		t.Fatalf("the no-op guard changed the version from %d to %d", versionBefore, versionAfter)
	}
}

func TestCompactionNothingToCompactWithoutMessagesToSummarize(t *testing.T) {
	compactor := &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior", PostPromptWork: "work"}}
	a := NewAgent(WithConversationCompactor(compactor))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "only prompt"),
	}, 1)
	messagesBefore, indexBefore, versionBefore := a.history.Snapshot()

	events := runCompactionAndCollectEvents(t, a)
	if len(events) != 1 {
		t.Fatalf("empty-segments events: %+v", events)
	}
	event := events[0]
	if event.Phase != TurnPhaseCompacted || event.Type != EventTypeOperation || event.Content != "[Nothing to compact]" ||
		event.Detail != "no messages to summarize" || !event.End {
		t.Fatalf("empty-segments terminal = %+v", event)
	}
	if compactor.calls != 0 {
		t.Fatalf("the no-op guard ran the compactor %d times", compactor.calls)
	}
	messagesAfter, indexAfter, versionAfter := a.history.Snapshot()
	if len(messagesAfter) != len(messagesBefore) || indexAfter != indexBefore {
		t.Fatalf("the no-op guard changed the conversation from %d messages/index %d to %d messages/index %d",
			len(messagesBefore), indexBefore, len(messagesAfter), indexAfter)
	}
	if versionAfter != versionBefore {
		t.Fatalf("the no-op guard changed the version from %d to %d", versionBefore, versionAfter)
	}
}

// stagedCancelContext reports no error on its first Err read and
// context.Canceled on every later read. The compaction service reads Err once
// after the compactor returns and once before the replacement, so this context
// places a cancellation exactly between those two checks: the run passes its
// post-compactor recheck with a valid result and must still be stopped by the
// pre-replacement recheck.
type stagedCancelContext struct {
	context.Context
	reads int
}

func (c *stagedCancelContext) Err() error {
	c.reads++
	if c.reads >= 2 {
		return context.Canceled
	}
	return nil
}

// recordingCompactionHistory is a CompactionHistory seam that counts the calls
// a run makes and keeps its state fixed unless Replace is actually reached.
type recordingCompactionHistory struct {
	messages      []llms.MessageContent
	lastUserIndex int
	version       uint64
	snapshots     int
	replacements  int
}

func (h *recordingCompactionHistory) Snapshot() ([]llms.MessageContent, int, uint64) {
	h.snapshots++
	return cloneMessages(h.messages), h.lastUserIndex, h.version
}

func (h *recordingCompactionHistory) Replace(expectedVersion uint64, messages []llms.MessageContent, lastUserIndex int) error {
	h.replacements++
	return nil
}

func TestCompactionCanceledBeforeReplacementStopsTheCommit(t *testing.T) {
	history := &recordingCompactionHistory{
		messages: []llms.MessageContent{
			llms.TextParts(llms.ChatMessageTypeSystem, "original system and skills"),
			llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
			llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
			llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
			llms.TextParts(llms.ChatMessageTypeAI, "latest response"),
		},
		lastUserIndex: 3,
		version:       7,
	}
	compactor := &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}}
	emitter, stream, unsubscribe := newStandaloneEventEmitter()
	defer unsubscribe()

	service := newCompactionService(newActivityMonitor(newProviderTypeLifecycle(provider.Index)), compactor, slog.Default())
	outcome := service.Compact(&stagedCancelContext{Context: context.Background()}, CompactionRequest{
		History: history,
		Model:   modelRuntimeSnapshot{ProviderKey: "service-test", ModelID: "service-model"},
		Monitor: DefaultTurnMonitorOptions(),
		Emitter: emitter,
	})

	event := receiveEvent(t, stream, func(event *Event) bool { return event.Kind == EventKindTurn && event.End })
	if event.Phase != TurnPhaseCanceled || event.Type != EventTypeError || event.Content != "[Compaction canceled]" ||
		event.Detail != "context canceled" || !event.End {
		t.Fatalf("pre-replacement cancellation terminal = %+v", event)
	}
	if outcome.Phase != TurnPhaseCanceled || outcome.Detail != "context canceled" {
		t.Fatalf("pre-replacement cancellation outcome = %+v", outcome)
	}
	// The cancellation landed after the post-compactor recheck passed and
	// before the replacement: the run produced a valid result and still never
	// reached Replace, and the history kept its messages, index, and version.
	if history.replacements != 0 {
		t.Fatalf("a canceled run reached Replace %d times", history.replacements)
	}
	if len(history.messages) != 5 || history.lastUserIndex != 3 || history.version != 7 {
		t.Fatalf("a canceled run changed the history state: %d messages, index %d, version %d",
			len(history.messages), history.lastUserIndex, history.version)
	}
}

func TestCompactionReportsFailureAndCancellationThroughItsLogger(t *testing.T) {
	failureLogs := &bytes.Buffer{}
	compactor := &fixedConversationCompactor{err: errors.New("compaction provider failed")}
	a := NewAgent(WithConversationCompactor(compactor), WithLogger(slog.New(slog.NewTextHandler(failureLogs, nil))))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "work"),
	}, 2)
	events := runCompactionAndCollectEvents(t, a)
	if events[len(events)-1].Phase != TurnPhaseFailed {
		t.Fatalf("compactor failure terminal = %+v", events[len(events)-1])
	}
	if !strings.Contains(failureLogs.String(), `level=ERROR msg="Compaction failed"`) {
		t.Fatalf("a failed compaction did not report through the agent logger: %q", failureLogs.String())
	}

	cancelLogs := &bytes.Buffer{}
	cancelCompactor := &cancelBeforeReturnCompactor{result: CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}}
	a = NewAgent(WithConversationCompactor(cancelCompactor), WithLogger(slog.New(slog.NewTextHandler(cancelLogs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	cancelCompactor.agent = a
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}, 3)
	events = runCompactionAndCollectEvents(t, a)
	if events[len(events)-1].Phase != TurnPhaseCanceled {
		t.Fatalf("canceled compaction terminal = %+v", events[len(events)-1])
	}
	if !strings.Contains(cancelLogs.String(), `level=DEBUG msg="Compaction canceled"`) {
		t.Fatalf("a canceled compaction did not report through the agent logger: %q", cancelLogs.String())
	}
}

// delayedConversationCompactor keeps the run open long enough for a monitor
// started on it to report idle activity, so a test can tell whether the
// compaction run started a monitor at all.
type delayedConversationCompactor struct {
	delay  time.Duration
	result CompactionResult
}

func (c *delayedConversationCompactor) Compact(ctx context.Context, input CompactionInput) (CompactionResult, error) {
	if input.Progress != nil {
		input.Progress(CompactionStagePriorContext)
		input.Progress(CompactionStageRecentWork)
	}
	select {
	case <-time.After(c.delay):
		return c.result, nil
	case <-ctx.Done():
		return CompactionResult{}, ctx.Err()
	}
}

func TestCompactionWithInjectedCompactorStartsNoMonitor(t *testing.T) {
	compactor := &delayedConversationCompactor{
		delay:  100 * time.Millisecond,
		result: CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"},
	}
	// The provider is configured and the monitor timings are short, so a
	// monitor started on this run would report idle activity well before the
	// compactor returns. An injected compactor is the caller's own strategy
	// and must not be watched.
	a := newCommandTestAgent(
		WithConversationCompactor(compactor),
		WithTurnMonitorOptions(TurnMonitorOptions{
			IdleWarningAfter:    10 * time.Millisecond,
			PingDelayAfterIdle:  0,
			MinimumPingInterval: 10 * time.Millisecond,
		}),
	)
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "latest response"),
	}, 3)

	events := runCompactionAndCollectEvents(t, a)
	if len(events) != 3 || events[0].Phase != TurnPhaseCompacting || events[1].Phase != TurnPhaseCompacting ||
		events[2].Phase != TurnPhaseCompacted || !events[2].End {
		t.Fatalf("injected-compactor compaction events: %+v", events)
	}
	for _, event := range events {
		switch event.Phase {
		case TurnPhaseNoRecentActivity, TurnPhaseCheckingProvider, TurnPhaseProviderReachable, TurnPhaseProviderUnavailable:
			t.Fatalf("an injected compaction run started a monitor: %+v", event)
		}
	}
}
