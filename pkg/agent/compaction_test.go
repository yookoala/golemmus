package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
)

type fixedConversationCompactor struct {
	result CompactionResult
	err    error
	input  CompactionInput
	calls  int
}

func (c *fixedConversationCompactor) Compact(_ context.Context, input CompactionInput) (CompactionResult, error) {
	c.calls++
	c.input = input
	if input.Progress != nil {
		input.Progress(CompactionStagePriorContext)
		input.Progress(CompactionStageRecentWork)
	}
	return c.result, c.err
}

func runCompactionAndCollectEvents(t *testing.T, a *Agent) []*Event {
	t.Helper()
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	operation, ok := a.tryAcquireOperation()
	if !ok {
		t.Fatal("compaction could not take the operation boundary")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.commands.runCompaction(operation, a.emitter("", ""))
		operation.finish()
	}()
	var events []*Event
	for {
		select {
		case event := <-eventStream:
			if event.Kind != EventKindTurn {
				continue
			}
			events = append(events, event)
			if event.End {
				<-done
				return events
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for compaction event")
		}
	}
}

func TestAgentCompactionReplacesHistoryAndPreservesLatestPrompt(t *testing.T) {
	compactor := &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}}
	a := NewAgent(WithConversationCompactor(compactor))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "original system and skills"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: " latest prompt \n"}}},
		llms.TextParts(llms.ChatMessageTypeAI, "latest response"),
	}, 3)
	var mutations []HistoryMutation
	defer a.SubscribeHistory(func(mutation HistoryMutation) { mutations = append(mutations, mutation) })()
	events := runCompactionAndCollectEvents(t, a)
	if len(events) != 3 || events[0].Phase != TurnPhaseCompacting || events[1].Phase != TurnPhaseCompacting || events[2].Phase != TurnPhaseCompacted || !events[2].End {
		t.Fatalf("unexpected compaction events: %+v", events)
	}
	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 4 || history[0].Parts[0].(llms.TextContent).Text != "original system and skills" || history[1].Role != llms.ChatMessageTypeSystem || history[2].Parts[0].(llms.TextContent).Text != " latest prompt \n" || history[3].Role != llms.ChatMessageTypeAI {
		t.Fatalf("compacted history did not preserve the four-part contract: %+v", history)
	}
	if len(compactor.input.BeforeLastUser) != 2 || len(compactor.input.AfterLastUser) != 1 {
		t.Fatalf("compactor received wrong segments: before=%d after=%d", len(compactor.input.BeforeLastUser), len(compactor.input.AfterLastUser))
	}
	encoded, err := a.EncodeHistory()
	if err != nil || len(mutations) != 2 || mutations[1].Err != nil || string(mutations[1].Data) != string(encoded) {
		t.Fatalf("compaction did not publish the replaced history: %+v, %v", mutations, err)
	}
}

func TestAgentCompactionFailurePreservesHistory(t *testing.T) {
	compactor := &fixedConversationCompactor{err: errors.New("compaction provider failed")}
	a := NewAgent(WithConversationCompactor(compactor))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "work"),
	}, 2)
	before, _ := a.GetHistory()
	events := runCompactionAndCollectEvents(t, a)
	if events[len(events)-1].Phase != TurnPhaseFailed || !events[len(events)-1].End {
		t.Fatalf("failure did not terminate compaction: %+v", events)
	}
	after, _ := a.GetHistory()
	if len(after) != len(before) {
		t.Fatalf("failed compaction changed history length from %d to %d", len(before), len(after))
	}
	for i := range before {
		if before[i].Role != after[i].Role || before[i].Parts[0].(llms.TextContent).Text != after[i].Parts[0].(llms.TextContent).Text {
			t.Fatalf("failed compaction changed message %d", i)
		}
	}
}

func TestAgentCompactionCommitRejectsAConversationThatMovedOn(t *testing.T) {
	compactor := &gatedCompactor{started: make(chan struct{}), release: make(chan struct{})}
	defer func() {
		select {
		case <-compactor.release:
		default:
			close(compactor.release)
		}
	}()
	a := NewAgent(WithConversationCompactor(compactor))
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}, 3)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	var recorder mutationRecorder
	defer a.SubscribeHistory(recorder.record)()

	operation, ok := a.tryAcquireOperation()
	if !ok {
		t.Fatal("compaction could not take the operation boundary")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.commands.runCompaction(operation, a.emitter("", ""))
		operation.finish()
	}()
	select {
	case <-compactor.started:
	case <-time.After(time.Second):
		t.Fatal("compaction did not start")
	}

	a.appendUserPrompt("a new prompt arrived during compaction")
	deliveries := recorder.count()
	close(compactor.release)

	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindTurn && event.End })
	if event.Phase != TurnPhaseFailed || !strings.Contains(event.Detail, "conversation changed while compaction was running") {
		t.Fatalf("stale compaction commit = %+v", event)
	}
	<-done

	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 5 || history[3].Parts[0].(llms.TextContent).Text != "latest prompt" || history[4].Parts[0].(llms.TextContent).Text != "a new prompt arrived during compaction" {
		t.Fatalf("a rejected compaction commit changed the conversation: %+v", history)
	}
	if got := recorder.count(); got != deliveries {
		t.Fatalf("a rejected compaction commit published %d extra mutations", got-deliveries)
	}
}

type recordingCompactionGenerator struct {
	systems []string
	sources []string
	results []string
	err     error
	errorAt int
}

func (g *recordingCompactionGenerator) Generate(_ context.Context, system, source string) (string, error) {
	g.systems = append(g.systems, system)
	g.sources = append(g.sources, source)
	if g.err != nil && len(g.sources) == g.errorAt {
		return "", g.err
	}
	result := g.results[0]
	g.results = g.results[1:]
	return result, nil
}

func TestLLMCompactorSeparatesPriorAndPostPromptCalls(t *testing.T) {
	generator := &recordingCompactionGenerator{results: []string{"prior", "recent"}}
	compactor := llmConversationCompactor{generator: generator}
	input := CompactionInput{
		BeforeLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "earlier only")},
		LastUser:       llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
		AfterLastUser:  []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "recent only")},
	}
	result, err := compactor.Compact(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if result.PriorContext != "prior" || result.PostPromptWork != "recent" || len(generator.sources) != 2 {
		t.Fatalf("result/calls = %+v / %d", result, len(generator.sources))
	}
	if generator.systems[0] == generator.systems[1] || !strings.Contains(generator.systems[0], "historical context") || !strings.Contains(generator.systems[1], "do not answer") {
		t.Fatalf("compaction prompts were not distinct: %#v", generator.systems)
	}
	if !strings.Contains(generator.sources[0], "earlier only") || strings.Contains(generator.sources[0], "latest prompt") || strings.Contains(generator.sources[0], "recent only") {
		t.Fatalf("prior call received an out-of-segment message: %s", generator.sources[0])
	}
	if !strings.Contains(generator.sources[1], "latest prompt") || !strings.Contains(generator.sources[1], "recent only") || strings.Contains(generator.sources[1], "earlier only") {
		t.Fatalf("post-prompt call received an out-of-segment message: %s", generator.sources[1])
	}
}

func TestLLMCompactorLeavesPriorSummaryOutWhenPostPromptCallFails(t *testing.T) {
	generator := &recordingCompactionGenerator{results: []string{"prior"}, err: errors.New("second call failed"), errorAt: 2}
	compactor := llmConversationCompactor{generator: generator}
	_, err := compactor.Compact(context.Background(), CompactionInput{
		BeforeLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "earlier")},
		LastUser:       llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
		AfterLastUser:  []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "work")},
	})
	if err == nil || len(generator.sources) != 2 {
		t.Fatalf("expected both calls and an error, got calls=%d err=%v", len(generator.sources), err)
	}
}

func TestSegmentAndAssembleConversationPreservesLatestPrompt(t *testing.T) {
	originalSystem := llms.TextParts(llms.ChatMessageTypeSystem, "original system")
	firstPrompt := llms.TextParts(llms.ChatMessageTypeHuman, "first request")
	assistant := llms.TextParts(llms.ChatMessageTypeAI, "earlier work")
	lastPrompt := llms.MessageContent{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "  exact\nrequest  "}}}
	recovery := llms.TextParts(llms.ChatMessageTypeHuman, "internal correction; not the user prompt")
	messages := []llms.MessageContent{originalSystem, firstPrompt, assistant, lastPrompt, recovery}

	system, input, err := segmentConversation(messages, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(input.BeforeLastUser) != 2 || len(input.AfterLastUser) != 1 {
		t.Fatalf("segments = before %d, after %d", len(input.BeforeLastUser), len(input.AfterLastUser))
	}
	result := CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}
	got, promptIndex, err := assembleCompactedHistory(system, input, result)
	if err != nil {
		t.Fatal(err)
	}
	if promptIndex != 2 || len(got) != 4 {
		t.Fatalf("compacted history length/index = %d/%d", len(got), promptIndex)
	}
	if got[0].Parts[0].(llms.TextContent).Text != "original system" || got[1].Role != llms.ChatMessageTypeSystem || got[1].Parts[0].(llms.TextContent).Text != "prior summary" {
		t.Fatalf("system messages changed: %+v", got[:2])
	}
	if got[2].Role != lastPrompt.Role || got[2].Parts[0].(llms.TextContent).Text != "  exact\nrequest  " {
		t.Fatalf("latest prompt changed: %+v", got[2])
	}
	if got[3].Role != llms.ChatMessageTypeAI || got[3].Parts[0].(llms.TextContent).Text != "work summary" {
		t.Fatalf("post-prompt summary role/content = %+v", got[3])
	}
}

func TestCompactionClonesNestedMessageData(t *testing.T) {
	call := llms.ToolCall{ID: "call", FunctionCall: &llms.FunctionCall{Name: "read_file", Arguments: "{}"}}
	messages := []llms.MessageContent{{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{call}}}
	cloned := cloneMessages(messages)
	clonedCall := cloned[0].Parts[0].(llms.ToolCall)
	clonedCall.FunctionCall.Name = "changed"
	cloned[0].Parts[0] = clonedCall
	if messages[0].Parts[0].(llms.ToolCall).FunctionCall.Name != "read_file" {
		t.Fatal("cloned input shares nested tool-call state")
	}
}

func TestAssembleCompactedHistoryAllowsEmptySegments(t *testing.T) {
	system := llms.TextParts(llms.ChatMessageTypeSystem, "system")
	prompt := llms.TextParts(llms.ChatMessageTypeHuman, "last prompt")
	history, index, err := assembleCompactedHistory(system, CompactionInput{LastUser: prompt}, CompactionResult{})
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || index != 1 {
		t.Fatalf("history/index = %d/%d, want 2/1", len(history), index)
	}
}

func TestAssembleCompactedHistoryRejectsMissingSummary(t *testing.T) {
	_, _, err := assembleCompactedHistory(
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		CompactionInput{
			BeforeLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "earlier")},
			LastUser:       llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
		},
		CompactionResult{},
	)
	if err == nil {
		t.Fatal("expected empty summary validation error")
	}
}

func TestAssembleCompactedHistoryRejectsWhitespaceSummary(t *testing.T) {
	_, _, err := assembleCompactedHistory(
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		CompactionInput{
			AfterLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "work")},
			LastUser:      llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
		},
		CompactionResult{PostPromptWork: " \n\t "},
	)
	if err == nil {
		t.Fatal("expected whitespace-only summary validation error")
	}
}
