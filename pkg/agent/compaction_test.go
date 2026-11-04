package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
)

type fixedConversationCompactor struct {
	result session.CompactionResult
	err    error
	input  session.CompactionInput
}

func (c *fixedConversationCompactor) Compact(_ context.Context, input session.CompactionInput) (session.CompactionResult, error) {
	c.input = input
	if input.Progress != nil {
		input.Progress(session.CompactionStagePriorContext)
		input.Progress(session.CompactionStageRecentWork)
	}
	return c.result, c.err
}

func runCompactionAndCollectEvents(t *testing.T, a *Agent) []*Event {
	t.Helper()
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.compactConversation()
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
	compactor := &fixedConversationCompactor{result: session.CompactionResult{PriorContext: "prior summary", PostPromptWork: "work summary"}}
	a := NewAgent(WithConversationCompactor(compactor))
	a.sess.InstallRestored([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "original system and skills"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: " latest prompt \n"}}},
		llms.TextParts(llms.ChatMessageTypeAI, "latest response"),
	}, 3)
	var mutations []session.HistoryMutation
	defer a.SubscribeHistory(func(mutation session.HistoryMutation) { mutations = append(mutations, mutation) })()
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
	a.sess.InstallRestored([]llms.MessageContent{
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
	input := session.CompactionInput{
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
	_, err := compactor.Compact(context.Background(), session.CompactionInput{
		BeforeLastUser: []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "earlier")},
		LastUser:       llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
		AfterLastUser:  []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeAI, "work")},
	})
	if err == nil || len(generator.sources) != 2 {
		t.Fatalf("expected both calls and an error, got calls=%d err=%v", len(generator.sources), err)
	}
}

func TestEstimateTokensCountsUTF8MessagePartsAndTools(t *testing.T) {
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, "abc"),
		{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: "id", Name: "tool", Content: "世界"}}},
	}
	tools := []llms.Tool{{Type: "function", Function: &llms.FunctionDefinition{Name: "test"}}}
	encodedTools, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	want := 4 + 1 + 4 + (len("世界")+3)/4 + (len(encodedTools)+3)/4
	if got := EstimateTokens(messages, tools); got != want {
		t.Fatalf("EstimateTokens() = %d, want %d", got, want)
	}
}

func TestHasCompactableWorkOnlyForUnsummarizedSegmentsOrToolWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history []llms.MessageContent
		last    int
		want    bool
	}{
		{"prior history", []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "system"), llms.TextParts(llms.ChatMessageTypeHuman, "old"), llms.TextParts(llms.ChatMessageTypeAI, "answer"), llms.TextParts(llms.ChatMessageTypeHuman, "latest")}, 3, true},
		{"already summarized", []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "system"), llms.TextParts(llms.ChatMessageTypeSystem, "summary"), llms.TextParts(llms.ChatMessageTypeHuman, "latest"), llms.TextParts(llms.ChatMessageTypeAI, "note")}, 2, false},
		{"recent tool work", []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "system"), llms.TextParts(llms.ChatMessageTypeHuman, "latest"), {Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{llms.ToolCallResponse{Content: "result"}}}}, 1, true},
		{"invalid anchor", []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "system")}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasCompactableWork(tc.history, tc.last); got != tc.want {
				t.Fatalf("hasCompactableWork() = %t, want %t", got, tc.want)
			}
		})
	}
}
