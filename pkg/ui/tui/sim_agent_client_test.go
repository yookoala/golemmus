package tui

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestSimAgentClientProducesDeterministicChunks(t *testing.T) {
	first := collectSimChunks(t, 417)
	second := collectSimChunks(t, 417)
	if strings.Join(first, "|") != strings.Join(second, "|") {
		t.Fatalf("same seed produced different chunks: %q != %q", first, second)
	}
	if len(first) != 5 {
		t.Fatalf("received %d chunks, want 5", len(first))
	}
}

func TestSimAgentClientListsBuiltInCommands(t *testing.T) {
	client := NewSimAgentClient(SimAgentConfig{})
	want := []agent.CommandInfo{
		{Name: agent.CommandModel, Description: "Show or switch the active model"},
		{Name: agent.CommandCompact, Description: "Compact the conversation to free context"},
		{Name: agent.CommandCompactFlush, Description: "Flush the cached model context size"},
		{Name: agent.CommandAgents, Description: "Switch the active agent"},
	}
	if got := client.Commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Commands() = %#v, want %#v", got, want)
	}
}

func TestSimAgentClientAlternatesEnglishAndTraditionalChineseParagraphs(t *testing.T) {
	if DefaultSimInterval != 25*time.Millisecond {
		t.Fatalf("default interval = %s, want 25ms", DefaultSimInterval)
	}
	client := NewSimAgentClient(SimAgentConfig{Seed: 417})
	paragraphLengths := make([]int, 0, 6)
	paragraphChunks := 0
	paragraphLanguageSet := false
	paragraphIsChinese := false
	previousParagraphIsChinese := false
	havePreviousParagraph := false
	for len(paragraphLengths) < cap(paragraphLengths) {
		chunk := client.nextChunk(simStylePlain)
		chunkIsChinese := containsTraditionalChineseRune(chunk)
		if !paragraphLanguageSet {
			paragraphIsChinese = chunkIsChinese
			paragraphLanguageSet = true
		} else if chunkIsChinese != paragraphIsChinese {
			t.Fatalf("paragraph mixed languages at chunk %q", chunk)
		}
		paragraphChunks++
		if !strings.HasSuffix(chunk, "\n\n") {
			continue
		}
		if paragraphChunks < minimumSimParagraphWords || paragraphChunks > maximumSimParagraphWords {
			t.Errorf("paragraph has %d chunks, want %d..%d", paragraphChunks, minimumSimParagraphWords, maximumSimParagraphWords)
		}
		if havePreviousParagraph && paragraphIsChinese == previousParagraphIsChinese {
			t.Errorf("adjacent paragraphs used the same language: Chinese=%t", paragraphIsChinese)
		}
		paragraphLengths = append(paragraphLengths, paragraphChunks)
		previousParagraphIsChinese = paragraphIsChinese
		havePreviousParagraph = true
		paragraphChunks = 0
		paragraphLanguageSet = false
	}
	allSameLength := true
	for _, length := range paragraphLengths[1:] {
		if length != paragraphLengths[0] {
			allSameLength = false
			break
		}
	}
	if allSameLength {
		t.Fatalf("paragraph lengths did not vary: %v", paragraphLengths)
	}
}

func TestSimAgentClientEmitsToolBetweenParagraphs(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSimAgentClient(SimAgentConfig{Seed: 417, ticks: ticks})
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{TurnID: "tool-turn"}); err != nil {
		t.Fatal(err)
	}

	conversation := component.NewConversationModel()
	if err := conversation.AppendUserMessageForTurn("user:tool-turn", "tool-turn", "show simulation tools", "", ""); err != nil {
		t.Fatal(err)
	}
	modelState := receiveSimEvent(t, events)
	if modelState.Kind != agent.EventKindModelState || modelState.ModelState == nil {
		t.Fatalf("first event = %+v, want model state", modelState)
	}
	started := receiveSimEvent(t, events)
	if err := conversation.AppendEvent(started); err != nil {
		t.Fatal(err)
	}
	paragraphEnded := false
	toolStartSeen := false
	toolResultSeen := false
	toolCallID := ""
	for range 1000 {
		ticks <- time.Time{}
		event := receiveSimEvent(t, events)
		if err := conversation.AppendEvent(event); err != nil {
			t.Fatalf("append simulation event %+v: %v", event, err)
		}
		switch {
		case event.Type == agent.EventTypeText || event.Type == agent.EventTypeReasoning:
			paragraphEnded = strings.HasSuffix(event.Content, "\n\n")
		case event.GenerationState == agent.GenerationStateSucceeded:
			if !paragraphEnded {
				t.Fatal("text generation ended before a paragraph boundary")
			}
		case event.ToolCall != nil && event.ToolCall.State == agent.ToolCallStateStarted:
			if !paragraphEnded {
				t.Fatal("fake tool call did not occur after a paragraph break")
			}
			if toolStartSeen || event.Type != agent.EventTypeToolCallResponse || event.Phase != agent.TurnPhaseExecutingTool {
				t.Fatalf("unexpected fake tool start event: %+v", event)
			}
			toolStartSeen = true
			toolCallID = event.ToolCall.CallID
		case event.ToolCall != nil && event.ToolCall.State == agent.ToolCallStateSucceeded:
			if !toolStartSeen || event.Type != agent.EventTypeOperation || event.ToolCall.CallID != toolCallID || event.ToolCall.Result == "" {
				t.Fatalf("unexpected fake tool result event: %+v", event)
			}
			toolResultSeen = true
		case event.GenerationState == agent.GenerationStateStarted && toolResultSeen:
			if event.GenerationID == started.GenerationID {
				t.Fatalf("text generation was not restarted after tool call: %+v", event)
			}
			items := conversation.Transcript.Snapshot().Items
			foundSucceededTool := false
			for _, item := range items {
				if item.Kind == transcript.KindToolInvocation && item.Tool.CallID == toolCallID && item.Tool.Result != "" && item.State == transcript.StateSucceeded {
					foundSucceededTool = true
					break
				}
			}
			if !foundSucceededTool {
				t.Fatalf("completed fake tool missing from transcript: %+v", items)
			}
			client.Terminate()
			for {
				terminal := receiveSimEvent(t, events)
				if terminal.End {
					break
				}
			}
			return
		}
	}
	t.Fatal("seeded stream did not emit a fake tool within 1000 chunks")
}

func TestSimAgentClientEmitsThinkingBeforeAnswer(t *testing.T) {
	events := runSimTurn(t, 417, 5)
	started := events[0]
	if started.TurnID != "section-turn" || started.GenerationState != agent.GenerationStateStarted || started.Phase != agent.TurnPhaseStreamingReasoning {
		t.Fatalf("turn did not start streaming reasoning: %+v", started)
	}
	reasoningParagraphs, textParagraphs := assertSimSectionOrder(t, events)
	if reasoningParagraphs == 0 {
		t.Fatal("stream contained no thinking paragraphs")
	}
	if textParagraphs < 2 || textParagraphs > 3 {
		t.Fatalf("stream contained %d text paragraphs, want 2..3", textParagraphs)
	}
	if total := reasoningParagraphs + textParagraphs; total != 5 {
		t.Fatalf("stream contained %d paragraphs, want 5", total)
	}
}

func TestSimAgentClientClampsThinkingAndAnswerSections(t *testing.T) {
	t.Run("single paragraph is the first answer paragraph", func(t *testing.T) {
		events := runSimTurn(t, 417, 1)
		if events[0].Phase != agent.TurnPhaseStreamingText {
			t.Fatalf("turn started in phase %q, want streaming text", events[0].Phase)
		}
		reasoningParagraphs, textParagraphs := assertSimSectionOrder(t, events)
		if reasoningParagraphs != 0 || textParagraphs != 1 {
			t.Fatalf("sections = %d reasoning + %d text, want 0 + 1", reasoningParagraphs, textParagraphs)
		}
	})
	t.Run("three paragraphs are mostly answer", func(t *testing.T) {
		events := runSimTurn(t, 417, 3)
		reasoningParagraphs, textParagraphs := assertSimSectionOrder(t, events)
		if reasoningParagraphs > 1 || textParagraphs < 2 {
			t.Fatalf("sections = %d reasoning + %d text, want <=1 reasoning + >=2 text", reasoningParagraphs, textParagraphs)
		}
	})
}

func runSimTurn(t *testing.T, seed int64, paragraphs int) []*agent.Event {
	t.Helper()
	ticks := make(chan time.Time)
	client := NewSimAgentClient(SimAgentConfig{Seed: seed, MinParagraphs: paragraphs, MaxParagraphs: paragraphs, ticks: ticks})
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{TurnID: "section-turn"}); err != nil {
		t.Fatal(err)
	}
	collected := make([]*agent.Event, 0, 128)
	for {
		event := receiveSimEvent(t, events)
		if event.Kind == agent.EventKindModelState {
			continue
		}
		collected = append(collected, event)
		if event.End {
			return collected
		}
		if event.Kind == agent.EventKindTurn {
			ticks <- time.Time{}
		}
	}
}

func assertSimSectionOrder(t *testing.T, events []*agent.Event) (reasoningParagraphs, textParagraphs int) {
	t.Helper()
	pendingStartPhase := agent.TurnPhase("")
	sawTextParagraph := false
	for _, event := range events {
		switch {
		case event.Type == agent.EventTypeReasoning || event.Type == agent.EventTypeText:
			wantPhase := agent.TurnPhaseStreamingReasoning
			if event.Type == agent.EventTypeText {
				wantPhase = agent.TurnPhaseStreamingText
			}
			if event.Phase != wantPhase {
				t.Errorf("%s event carried phase %q, want %q", event.Type, event.Phase, wantPhase)
			}
			if pendingStartPhase != "" && event.Phase != pendingStartPhase {
				t.Errorf("streaming section changed mid-generation: started %q then streamed %q", pendingStartPhase, event.Phase)
			}
			pendingStartPhase = ""
			if !strings.HasSuffix(event.Content, "\n\n") {
				continue
			}
			if event.Type == agent.EventTypeReasoning {
				if sawTextParagraph {
					t.Error("reasoning paragraph streamed after a text paragraph")
				}
				reasoningParagraphs++
			} else {
				sawTextParagraph = true
				textParagraphs++
			}
		case event.GenerationState == agent.GenerationStateStarted:
			pendingStartPhase = event.Phase
		}
	}
	return reasoningParagraphs, textParagraphs
}

func TestSimAgentClientEmitsModelStateOnSubscribe(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		client := NewSimAgentClient(SimAgentConfig{})
		events, cancel := client.Subscribe()
		defer cancel()
		event := receiveSimEvent(t, events)
		if event.Kind != agent.EventKindModelState || event.ModelState == nil {
			t.Fatalf("first event = %+v, want model state", event)
		}
		if event.ModelState.ModelID != DefaultSimModelName || event.ModelState.ProviderName != DefaultSimProviderName {
			t.Fatalf("model state = %+v, want %q/%q", event.ModelState, DefaultSimModelName, DefaultSimProviderName)
		}
		if err := client.Send(&agent.Request{TurnID: "model-turn"}); err != nil {
			t.Fatal(err)
		}
		started := receiveSimEvent(t, events)
		if started.TurnID != "model-turn" || started.GenerationState != agent.GenerationStateStarted {
			t.Fatalf("event after model state = %+v, want generation start", started)
		}
	})
	t.Run("custom names", func(t *testing.T) {
		client := NewSimAgentClient(SimAgentConfig{ModelName: "Custom Model", ProviderName: "Custom Provider"})
		events, cancel := client.Subscribe()
		defer cancel()
		event := receiveSimEvent(t, events)
		if event.Kind != agent.EventKindModelState || event.ModelState == nil {
			t.Fatalf("first event = %+v, want model state", event)
		}
		if event.ModelState.ModelID != "Custom Model" || event.ModelState.ProviderName != "Custom Provider" {
			t.Fatalf("model state = %+v, want Custom Model/Custom Provider", event.ModelState)
		}
	})
}

func TestSimAgentClientInlineParagraphSections(t *testing.T) {
	tests := []struct {
		style        simParagraphStyle
		boldMinMax   [2]int
		italicMinMax [2]int
	}{
		{simStyleBold, [2]int{1, 2}, [2]int{0, 0}},
		{simStyleItalic, [2]int{0, 0}, [2]int{1, 2}},
		{simStyleBoldItalic, [2]int{1, 2}, [2]int{1, 2}},
	}
	for _, test := range tests {
		t.Run(test.style.String(), func(t *testing.T) {
			plan, chunks := collectSimParagraph(t, test.style)
			words := len(plan.words)
			if words < minimumSimParagraphWords || words > maximumSimParagraphWords {
				t.Fatalf("paragraph has %d words, want %d..%d", words, minimumSimParagraphWords, maximumSimParagraphWords)
			}
			if len(chunks) != words {
				t.Fatalf("paragraph streamed %d chunks, want one per word (%d)", len(chunks), words)
			}
			boldCount := 0
			italicCount := 0
			codeCount := 0
			for _, section := range plan.sections {
				length := section.end - section.start + 1
				if section.kind == simSectionCode {
					codeCount++
					if length != 1 {
						t.Errorf("code section at word %d has %d words, want 1", section.start, length)
					}
					if !slices.Contains(defaultSimCodeWords, plan.words[section.start]) {
						t.Errorf("code section word %q is not from the code pool", plan.words[section.start])
					}
				} else if length < minimumSimInlineSectionWords || length > maximumSimInlineSectionWords {
					t.Errorf("section at word %d has %d words, want %d..%d", section.start, length, minimumSimInlineSectionWords, maximumSimInlineSectionWords)
				}
				if section.kind == simSectionBold {
					boldCount++
				} else if section.kind == simSectionItalic {
					italicCount++
				}
				if chunk := chunks[section.start]; !strings.HasPrefix(chunk, section.marker()) {
					t.Errorf("section start chunk %q lacks prefix %q", chunk, section.marker())
				}
				if chunk := chunks[section.end]; !strings.Contains(chunk, section.marker()) {
					t.Errorf("section end chunk %q lacks marker %q", chunk, section.marker())
				}
			}
			if codeCount > maximumSimCodeSpans {
				t.Fatalf("code sections = %d, want <= %d", codeCount, maximumSimCodeSpans)
			}
			for index := 1; index < len(plan.sections); index++ {
				if !simSectionsCompatible(plan.sections[index-1], plan.sections[index]) {
					t.Errorf("sections %d and %d partially overlap: %+v", index-1, index, plan.sections)
				}
			}
			if boldCount < test.boldMinMax[0] || boldCount > test.boldMinMax[1] {
				t.Fatalf("bold sections = %d, want %d..%d", boldCount, test.boldMinMax[0], test.boldMinMax[1])
			}
			if italicCount < test.italicMinMax[0] || italicCount > test.italicMinMax[1] {
				t.Fatalf("italic sections = %d, want %d..%d", italicCount, test.italicMinMax[0], test.italicMinMax[1])
			}
		})
	}
}

func TestSimAgentClientListParagraphs(t *testing.T) {
	for _, style := range []simParagraphStyle{simStyleOrderedList, simStyleUnorderedList} {
		t.Run(style.String(), func(t *testing.T) {
			plan, chunks := collectSimParagraph(t, style)
			words := len(plan.words)
			if words < minimumSimParagraphWords || words > maximumSimParagraphWords {
				t.Fatalf("paragraph has %d words, want %d..%d", words, minimumSimParagraphWords, maximumSimParagraphWords)
			}
			if len(chunks) != words {
				t.Fatalf("paragraph streamed %d chunks, want one per word (%d)", len(chunks), words)
			}
			itemCount := len(plan.itemSizes)
			if itemCount < minimumSimListItems || itemCount > maximumSimListItems {
				t.Fatalf("paragraph has %d list items, want %d..%d", itemCount, minimumSimListItems, maximumSimListItems)
			}
			listWords := 0
			offset := 0
			for item, size := range plan.itemSizes {
				if size < 1 || size > 3 {
					t.Fatalf("item %d has %d words, want 1..3", item+1, size)
				}
				chunk := chunks[plan.proseWords+offset]
				wantPrefix := "- "
				if style == simStyleOrderedList {
					wantPrefix = fmt.Sprintf("%d. ", item+1)
				}
				if !strings.HasPrefix(chunk, wantPrefix) {
					t.Errorf("item %d first chunk %q lacks prefix %q", item+1, chunk, wantPrefix)
				}
				listWords += size
				offset += size
			}
			if plan.proseWords+listWords != words {
				t.Fatalf("paragraph words = %d prose + %d list, want %d total", plan.proseWords, listWords, words)
			}
			for index := plan.proseWords; index < words; index++ {
				if strings.Contains(chunks[index], "`") {
					t.Errorf("list item chunk %d %q carries a code marker", index-plan.proseWords, chunks[index])
				}
			}
			if chunk := chunks[plan.proseWords-1]; !strings.HasSuffix(chunk, "\n") {
				t.Errorf("last prose chunk %q does not break the line before the list", chunk)
			}
			offset = 0
			for item, size := range plan.itemSizes {
				last := chunks[plan.proseWords+offset+size-1]
				if item == itemCount-1 {
					if !strings.HasSuffix(last, "\n\n") {
						t.Errorf("final item chunk %q does not end the paragraph", last)
					}
				} else if !strings.HasSuffix(last, "\n") {
					t.Errorf("item %d last chunk %q does not break the line", item+1, last)
				}
				offset += size
			}
		})
	}
}

func TestSimAgentClientAnswerShapeIsProseOptionalRulerOptionalCodeThenList(t *testing.T) {
	sawCodeBlock := false
	sawTable := false
	sawHeading := false
	sawProseOnlyList := false
	for seed := int64(1); seed <= 24; seed++ {
		answerParagraphs := collectSimAnswerParagraphs(runSimTurn(t, seed, 8))
		if len(answerParagraphs) < 2 || len(answerParagraphs) > 6 {
			t.Fatalf("seed %d answer has %d paragraphs, want 2..6", seed, len(answerParagraphs))
		}
		index := 0
		if strings.HasPrefix(answerParagraphs[index], "#") {
			sawHeading = true
			index++
		}
		prose, list := answerParagraphs[index], answerParagraphs[len(answerParagraphs)-1]
		if !strings.Contains(prose, "*") {
			t.Errorf("seed %d answer prose lacks a bold/italic section: %q", seed, prose)
		}
		if !strings.Contains(list, "1. ") && !strings.Contains(list, "- ") {
			t.Errorf("seed %d answer list is missing: %q", seed, list)
		}
		middleIndex := index + 1
		if len(answerParagraphs) > middleIndex && answerParagraphs[middleIndex] == "---\n\n" {
			middleIndex++
			if len(answerParagraphs) > middleIndex && strings.HasPrefix(answerParagraphs[middleIndex], "#") {
				sawHeading = true
				middleIndex++
			}
		}
		if middleIndex < len(answerParagraphs)-1 {
			middle := answerParagraphs[middleIndex]
			switch {
			case strings.HasPrefix(middle, "```") && strings.Contains(middle, "```\n\n") && middleIndex == len(answerParagraphs)-2:
				sawCodeBlock = true
			case strings.HasPrefix(middle, "|") && middleIndex == len(answerParagraphs)-2:
				sawTable = true
			default:
				t.Errorf("seed %d optional middle paragraph is misplaced or malformed: %q", seed, answerParagraphs)
			}
		} else {
			sawProseOnlyList = true
		}
	}
	if !sawCodeBlock || !sawTable || !sawHeading || !sawProseOnlyList {
		t.Fatalf("answer shapes did not vary across seeds: heading=%t codeBlock=%t table=%t proseList=%t", sawHeading, sawCodeBlock, sawTable, sawProseOnlyList)
	}
}

func TestSimAgentClientEmitsStandaloneHorizontalRuleAtMostOnce(t *testing.T) {
	sawRule := false
	sawTurnWithoutRule := false
	for seed := int64(1); seed <= 32; seed++ {
		events := runSimTurn(t, seed, 8)
		paragraphs := collectSimAnswerParagraphs(events)
		ruleCount := 0
		ruleChunks := 0
		for _, event := range events {
			if event.Content == "---\n\n" {
				ruleChunks++
			} else if strings.Contains(event.Content, "---") && !strings.Contains(event.Content, "|") {
				t.Errorf("seed %d streamed a horizontal rule as part of another chunk: %q", seed, event.Content)
			}
		}
		for _, paragraph := range paragraphs {
			if paragraph == "---\n\n" {
				ruleCount++
			} else if strings.Contains(paragraph, "---") && !strings.HasPrefix(paragraph, "|") {
				t.Errorf("seed %d embedded a horizontal rule in another paragraph: %q", seed, paragraph)
			}
		}
		if ruleCount > 1 {
			t.Errorf("seed %d emitted %d horizontal rules in one turn", seed, ruleCount)
		}
		if ruleCount == 1 {
			if ruleChunks != 1 {
				t.Errorf("seed %d horizontal rule used %d chunks, want one", seed, ruleChunks)
			}
			sawRule = true
			ruleIdx := slices.Index(paragraphs, "---\n\n")
			if ruleIdx < 1 || ruleIdx > 2 {
				t.Errorf("seed %d horizontal rule was not a standalone paragraph after opening prose: %q", seed, paragraphs)
			}
			continue
		}
		sawTurnWithoutRule = true
		if len(paragraphs) < 2 || len(paragraphs) > 4 {
			t.Errorf("seed %d without a ruler has %d answer paragraphs, want 2..4", seed, len(paragraphs))
		}
		if len(paragraphs) > 1 && !strings.Contains(paragraphs[len(paragraphs)-1], "1. ") && !strings.Contains(paragraphs[len(paragraphs)-1], "- ") {
			t.Errorf("seed %d final answer paragraph is not the existing list: %q", seed, paragraphs)
		}
	}
	if !sawRule || !sawTurnWithoutRule {
		t.Fatalf("seeded turns did not cover both ruler outcomes: emitted=%t absent=%t", sawRule, sawTurnWithoutRule)
	}
}

func TestSimAgentClientHeadingPlacementAndTableRowInvariants(t *testing.T) {
	sawOpeningHeading := false
	sawCompactTable := false
	sawWideTable := false
	levelsSeen := make(map[int]bool)

	for seed := int64(1); seed <= 60; seed++ {
		for _, paraCount := range []int{1, 3, 6, 10} {
			client := NewSimAgentClient(SimAgentConfig{Seed: seed})
			styles, thinkingCount := client.planTurnStyles(paraCount)

			// Thinking section: never ends with a heading.
			if thinkingCount > 0 {
				if styles[thinkingCount-1] == simStyleHeading {
					t.Fatalf("seed %d (n=%d): thinking section ended with heading: %v", seed, paraCount, styles[:thinkingCount])
				}
				if styles[0] == simStyleHeading {
					sawOpeningHeading = true
				}
			}
			// Answer section: never ends with a heading.
			answerStyles := styles[thinkingCount:]
			if len(answerStyles) > 0 {
				if answerStyles[len(answerStyles)-1] == simStyleHeading {
					t.Fatalf("seed %d (n=%d): answer section ended with heading: %v", seed, paraCount, answerStyles)
				}
				if answerStyles[0] == simStyleHeading {
					sawOpeningHeading = true
				}
			}
		}

		// Verify generated heading levels and non-empty titles.
		client := NewSimAgentClient(SimAgentConfig{Seed: seed})
		headingPara := collectSimParagraphFrom(client, simStyleHeading)
		trimmedHeading := strings.TrimSpace(headingPara)
		hashes := 0
		for hashes < len(trimmedHeading) && trimmedHeading[hashes] == '#' {
			hashes++
		}
		if hashes < 1 || hashes > 4 || len(trimmedHeading) <= hashes+1 || trimmedHeading[hashes] != ' ' {
			t.Fatalf("seed %d malformed sim heading: %q", seed, headingPara)
		}
		levelsSeen[hashes] = true

		// Verify generated tables always have >= 3 data rows and cover both compact and wide tables.
		tablePara := collectSimParagraphFrom(client, simStyleTable)
		tbl, ok := component.ExtractMarkdownTable(strings.TrimSpace(tablePara), 0)
		if !ok {
			t.Fatalf("seed %d generated invalid markdown table:\n%s", seed, tablePara)
		}
		if len(tbl.Rows) < 3 {
			t.Fatalf("seed %d table has %d data rows, want >= 3:\n%s", seed, len(tbl.Rows), tablePara)
		}
		if len(tbl.Headers) <= 4 {
			sawCompactTable = true
		} else {
			sawWideTable = true
		}
	}

	if !sawOpeningHeading {
		t.Fatal("expected headings to appear at the start of blocks across seeds")
	}
	if len(levelsSeen) < 3 {
		t.Fatalf("expected mixed heading levels (#..####), saw only %v", levelsSeen)
	}
	if !sawCompactTable || !sawWideTable {
		t.Fatalf("expected mix of compact and wide tables, got compact=%t wide=%t", sawCompactTable, sawWideTable)
	}
}

func TestSimAgentClientNoDanglingHeadingBeforeToolCall(t *testing.T) {
	isATXHeading := func(line string) bool {
		trimmed := strings.TrimSpace(line)
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		return hashes >= 1 && hashes <= 6 && len(trimmed) > hashes && trimmed[hashes] == ' '
	}

	sawTool := false
	for seed := int64(1); seed <= 40; seed++ {
		events := runSimTurn(t, seed, 8)
		conv := component.NewConversationModel()
		if err := conv.AppendUserMessageForTurn("user-1", "section-turn", "check headings", "", ""); err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if err := conv.AppendEvent(ev); err != nil {
				t.Fatalf("seed %d append event: %v", seed, err)
			}
		}
		for _, item := range conv.Transcript.Snapshot().Items {
			if item.Kind == transcript.KindToolInvocation {
				sawTool = true
				continue
			}
			if item.Kind != transcript.KindReasoning && item.Kind != transcript.KindAssistantText {
				continue
			}
			lines := strings.Split(strings.TrimRight(item.Text, "\n"), "\n")
			lastLine := ""
			for i := len(lines) - 1; i >= 0; i-- {
				if strings.TrimSpace(lines[i]) != "" {
					lastLine = lines[i]
					break
				}
			}
			if isATXHeading(lastLine) {
				t.Fatalf("seed %d %s block %q ended with dangling heading %q", seed, item.Kind, item.ID, lastLine)
			}
		}
	}
	if !sawTool {
		t.Fatal("expected seeded runs to emit tool calls")
	}
}

func TestSimAgentClientCodeBlockParagraphs(t *testing.T) {
	plan, chunks := collectSimParagraph(t, simStyleCodeBlock)
	if plan.style != simStyleCodeBlock {
		t.Fatalf("plan style = %v, want code-block", plan.style)
	}
	if plan.lang == "" && len(plan.lines) == 0 {
		t.Fatal("code block plan is empty")
	}
	if len(chunks) != len(plan.lines)+2 {
		t.Fatalf("code block streamed %d chunks, want %d (fence + %d lines + close)", len(chunks), len(plan.lines)+2, len(plan.lines))
	}
	if !strings.HasPrefix(chunks[0], "```") || !strings.HasSuffix(chunks[0], "\n") {
		t.Errorf("opening fence chunk %q is malformed", chunks[0])
	}
	if !slices.Contains(simCodeBlockLanguages, chunks[0][3:len(chunks[0])-1]) {
		t.Errorf("opening fence language %q is not from the language pool", chunks[0][3:len(chunks[0])-1])
	}
	for index, line := range plan.lines {
		if chunk := chunks[index+1]; chunk != line+"\n" {
			t.Errorf("line %d chunk %q, want %q", index+1, chunk, line+"\n")
		}
	}
	if chunk := chunks[len(chunks)-1]; chunk != "```\n\n" {
		t.Errorf("closing fence chunk %q, want %q", chunk, "```\n\n")
	}
}

func TestSimAgentClientThinkingCanStreamCodeBlocks(t *testing.T) {
	sawCodeBlock := false
	for seed := int64(1); seed <= 6 && !sawCodeBlock; seed++ {
		for _, event := range runSimTurn(t, seed, 8) {
			if event.Type == agent.EventTypeReasoning && strings.HasSuffix(event.Content, "\n\n") && strings.HasPrefix(event.Content, "```") {
				sawCodeBlock = true
				break
			}
		}
	}
	if !sawCodeBlock {
		t.Fatal("no thinking code block across six 8-paragraph turns")
	}
}

func TestSimAgentClientCodeSpansSkipChineseParagraphs(t *testing.T) {
	client := NewSimAgentClient(SimAgentConfig{Seed: 417})
	for range 8 {
		paragraph := collectSimParagraphFrom(client, simStylePlain)
		if !containsTraditionalChineseRune(paragraph) {
			continue
		}
		if strings.Contains(paragraph, "`") {
			t.Fatalf("Chinese paragraph carries a code span: %q", paragraph)
		}
	}
}

func collectSimParagraph(t *testing.T, style simParagraphStyle) (simParagraphPlan, []string) {
	t.Helper()
	client := NewSimAgentClient(SimAgentConfig{Seed: 417})
	chunks := make([]string, 0, maximumSimParagraphWords)
	for {
		chunk := client.nextChunk(style)
		chunks = append(chunks, chunk)
		if strings.HasSuffix(chunk, "\n\n") {
			return client.simParagraph, chunks
		}
	}
}

func collectSimParagraphFrom(client *SimAgentClient, style simParagraphStyle) string {
	var paragraph string
	for {
		chunk := client.nextChunk(style)
		paragraph += chunk
		if strings.HasSuffix(chunk, "\n\n") {
			return paragraph
		}
	}
}

func collectSimAnswerParagraphs(events []*agent.Event) []string {
	var paragraphs []string
	var current []string
	for _, event := range events {
		if event.Type != agent.EventTypeText {
			continue
		}
		current = append(current, event.Content)
		if strings.HasSuffix(event.Content, "\n\n") {
			paragraphs = append(paragraphs, strings.Join(current, ""))
			current = nil
		}
	}
	return paragraphs
}

func TestSimAgentClientCompletesBoundedSegmentAndAcceptsNextPrompt(t *testing.T) {
	if DefaultSimMinParagraphs != 10 || DefaultSimMaxParagraphs != 20 {
		t.Fatalf("default paragraph bounds = %d..%d, want 10..20", DefaultSimMinParagraphs, DefaultSimMaxParagraphs)
	}
	ticks := make(chan time.Time)
	client := NewSimAgentClient(SimAgentConfig{
		Seed:          417,
		MinParagraphs: 2,
		MaxParagraphs: 3,
		ticks:         ticks,
	})
	events, cancel := client.Subscribe()
	defer cancel()

	paragraphCount := completeSimSegment(t, client, events, ticks, "first-segment")
	if paragraphCount < 2 || paragraphCount > 3 {
		t.Fatalf("segment contained %d paragraphs, want 2..3", paragraphCount)
	}
	if err := client.Send(&agent.Request{TurnID: "second-segment"}); err != nil {
		t.Fatalf("send next prompt after completed segment: %v", err)
	}
	started := receiveSimEvent(t, events)
	if started.TurnID != "second-segment" || started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("next prompt did not start a new generation: %+v", started)
	}
	client.Terminate()
	terminal := receiveSimEvent(t, events)
	if terminal.TurnID != "second-segment" || terminal.GenerationState != agent.GenerationStateCanceled || !terminal.End {
		t.Fatalf("interrupted next segment did not end as canceled: %+v", terminal)
	}
}

func completeSimSegment(t *testing.T, client *SimAgentClient, events <-chan *agent.Event, ticks chan<- time.Time, turnID string) int {
	t.Helper()
	if err := client.Send(&agent.Request{TurnID: turnID}); err != nil {
		t.Fatal(err)
	}
	modelState := receiveSimEvent(t, events)
	if modelState.Kind != agent.EventKindModelState || modelState.ModelState == nil {
		t.Fatalf("first event = %+v, want model state", modelState)
	}
	started := receiveSimEvent(t, events)
	if started.TurnID != turnID || started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("unexpected generation start: %+v", started)
	}
	segmentEvents := []*agent.Event{started}
	for {
		ticks <- time.Time{}
		event := receiveSimEvent(t, events)
		segmentEvents = append(segmentEvents, event)
		if event.End {
			break
		}
	}

	paragraphCount := 0
	lastParagraphEvent := -1
	for index, event := range segmentEvents {
		if (event.Type == agent.EventTypeText || event.Type == agent.EventTypeReasoning) && strings.HasSuffix(event.Content, "\n\n") {
			paragraphCount++
			lastParagraphEvent = index
		}
	}
	if paragraphCount < client.config.MinParagraphs || paragraphCount > client.config.MaxParagraphs {
		t.Fatalf("segment contained %d paragraphs, want %d..%d", paragraphCount, client.config.MinParagraphs, client.config.MaxParagraphs)
	}
	for _, event := range segmentEvents[lastParagraphEvent+1:] {
		if event.ToolCall != nil {
			t.Fatalf("last paragraph was followed by a fake tool event: %+v", event)
		}
	}
	if len(segmentEvents) < 2 || segmentEvents[len(segmentEvents)-2].GenerationState != agent.GenerationStateSucceeded {
		t.Fatalf("final text generation was not marked successful before turn completion: %+v", segmentEvents[len(segmentEvents)-2:])
	}
	terminal := segmentEvents[len(segmentEvents)-1]
	if terminal.Phase != agent.TurnPhaseCompleted || !terminal.End {
		t.Fatalf("bounded segment did not finish as a completed turn: %+v", terminal)
	}
	return paragraphCount
}

func containsTraditionalChineseRune(text string) bool {
	for _, character := range text {
		if unicode.Is(unicode.Han, character) {
			return true
		}
	}
	return false
}

func collectSimChunks(t *testing.T, seed int64) []string {
	t.Helper()
	ticks := make(chan time.Time, 1)
	client := NewSimAgentClient(SimAgentConfig{
		Seed:     seed,
		Interval: time.Hour,
		Words:    []string{"birch", "界面", "01234567890123456789012345678901234567890123456789012345678901234567890123456789"},
		ticks:    ticks,
	})
	events, cancel := client.Subscribe()
	t.Cleanup(cancel)
	if err := client.Send(&agent.Request{TurnID: "fixed-turn"}); err != nil {
		t.Fatal(err)
	}
	if event := receiveSimEvent(t, events); event.Kind != agent.EventKindModelState {
		t.Fatalf("first event = %+v, want model state", event)
	}
	started := receiveSimEvent(t, events)
	if started.TurnID != "fixed-turn" || started.GenerationID != "sim-generation-1" || started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("unexpected generation start: %+v", started)
	}
	chunks := make([]string, 0, 5)
	for range 5 {
		ticks <- time.Time{}
		event := receiveSimEvent(t, events)
		if event.TurnID != started.TurnID || event.GenerationID != started.GenerationID || (event.Phase != agent.TurnPhaseStreamingText && event.Phase != agent.TurnPhaseStreamingReasoning) {
			t.Fatalf("unexpected stream event: %+v", event)
		}
		chunks = append(chunks, event.Content)
	}
	client.Terminate()
	terminal := receiveSimEvent(t, events)
	if terminal.TurnID != started.TurnID || terminal.GenerationID != started.GenerationID || terminal.GenerationState != agent.GenerationStateCanceled || terminal.Phase != agent.TurnPhaseCanceled || !terminal.End {
		t.Fatalf("unexpected terminal event: %+v", terminal)
	}
	return chunks
}

func TestSimAgentClientCancellationUnblocksBackpressuredStream(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSimAgentClient(SimAgentConfig{ticks: ticks})
	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{TurnID: "blocked-turn"}); err != nil {
		t.Fatal(err)
	}
	if event := receiveSimEvent(t, events); event.Kind != agent.EventKindModelState {
		t.Fatalf("first event = %+v, want model state", event)
	}
	started := receiveSimEvent(t, events)
	if started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("second event = %+v, want generation start", started)
	}
	ticks <- time.Time{}
	client.Terminate()
	for {
		event := receiveSimEvent(t, events)
		if event.End {
			if event.GenerationState != agent.GenerationStateCanceled {
				t.Fatalf("termination event = %+v, want canceled end", event)
			}
			break
		}
	}
	cancel()
	if _, open := <-events; open {
		t.Fatal("subscription channel remained open after cancellation")
	}
	client.Terminate()
	cancel()
}

func TestSimAgentClientPublishesStartBeforeImmediateCancellation(t *testing.T) {
	client := NewSimAgentClient(SimAgentConfig{})
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{TurnID: "immediate-cancel"}); err != nil {
		t.Fatal(err)
	}
	client.Terminate()
	if event := receiveSimEvent(t, events); event.Kind != agent.EventKindModelState {
		t.Fatalf("first event = %+v, want model state", event)
	}
	started := receiveSimEvent(t, events)
	if started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("second event = %+v, want generation start", started)
	}
	terminal := receiveSimEvent(t, events)
	if terminal.GenerationState != agent.GenerationStateCanceled || !terminal.End {
		t.Fatalf("third event = %+v, want canceled terminal event", terminal)
	}
}

func TestSimAgentClientSubscriptionCancellationStopsProducer(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSimAgentClient(SimAgentConfig{ticks: ticks})
	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{TurnID: "closing-turn"}); err != nil {
		t.Fatal(err)
	}
	if event := receiveSimEvent(t, events); event.Kind != agent.EventKindModelState {
		t.Fatalf("first event = %+v, want model state", event)
	}
	cancel()
	drainSimEventsUntilClosed(t, events)
	if err := client.Send(&agent.Request{TurnID: "after-close"}); err == nil {
		t.Fatal("send after subscription cancellation succeeded")
	}
}

func TestSimAgentClientConcurrentTerminationAndUnsubscribe(t *testing.T) {
	client := NewSimAgentClient(SimAgentConfig{})
	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{TurnID: "concurrent-turn"}); err != nil {
		t.Fatal(err)
	}
	if event := receiveSimEvent(t, events); event.Kind != agent.EventKindModelState {
		t.Fatalf("first event = %+v, want model state", event)
	}
	var callers sync.WaitGroup
	callers.Add(3)
	go func() {
		defer callers.Done()
		client.Terminate()
	}()
	go func() {
		defer callers.Done()
		cancel()
	}()
	go func() {
		defer callers.Done()
		cancel()
	}()
	callers.Wait()
	drainSimEventsUntilClosed(t, events)
}

func TestSimAgentClientFeedsBasicAndFullScreenViews(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSimAgentClient(SimAgentConfig{
		Seed:     10,
		Interval: time.Hour,
		Words:    []string{"\x1b[31mwide界\x1b[0m"},
		ticks:    ticks,
	})
	events, cancel := client.Subscribe()
	defer cancel()

	model := NewBasicStateModel()
	model.Agent = client
	model.Initialized = true
	model.ViewWidth = 18
	model.ViewHeight = 10
	model.resize(model.ViewWidth, model.ViewHeight)
	model.ActiveTurnID = "view-turn"
	model.Receiving = true
	if err := model.Conversation.AppendUserMessageForTurn("user:view-turn", "view-turn", "prompt", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := client.Send(&agent.Request{TurnID: "view-turn"}); err != nil {
		t.Fatal(err)
	}
	modelState := receiveSimEvent(t, events)
	if modelState.Kind != agent.EventKindModelState {
		t.Fatalf("first event = %+v, want model state", modelState)
	}
	updated, _ := model.Update(agentEventMsg{event: modelState, events: events})
	model = updated.(BasicStateModel)
	start := receiveSimEvent(t, events)
	updated, _ = model.Update(agentEventMsg{event: start, events: events})
	model = updated.(BasicStateModel)
	for range 60 {
		ticks <- time.Time{}
		event := receiveSimEvent(t, events)
		updated, _ = model.Update(agentEventMsg{event: event, events: events})
		model = updated.(BasicStateModel)
		if model.LatestToken != "" && strings.Contains(ansi.Strip(model.View()), "wide界") {
			break
		}
	}
	if model.LatestToken == "" || !strings.Contains(ansi.Strip(model.View()), "wide界") {
		t.Fatalf("basic view did not render simulation chunks: token=%q view=%q", model.LatestToken, model.View())
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	full, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+F returned %T, want full-screen model", updated)
	}
	ticks <- time.Time{}
	event := receiveSimEvent(t, events)
	updated, _ = full.Update(agentEventMsg{event: event, events: events})
	full = updated.(FullScreenOutputStateModel)
	peekFrame := strings.TrimSpace(fullScreenPeekFrames[full.peekFrame])
	if !strings.Contains(ansi.Strip(full.View()), "wide界") || !strings.Contains(ansi.Strip(full.View()), peekFrame) || hasANSIBlink(full.statusSegment(full.ViewWidth)) || !strings.Contains(ansi.Strip(full.View()), "Stre") {
		t.Fatalf("full-screen view did not render ongoing simulation output: %q", full.View())
	}
	if !full.OutputBox.Viewport.AtBottom() {
		t.Fatal("full-screen view did not follow streamed output at the bottom")
	}
	if full.scrollPercent() != "100%" {
		t.Fatalf("bottom percentage = %s, want 100%%", full.scrollPercent())
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyHome})
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.Viewport.YOffset != 0 || full.scrollPercent() != "0%" {
		t.Fatalf("home offset/percentage = %d/%s, want 0/0%%", full.OutputBox.Viewport.YOffset, full.scrollPercent())
	}
	ticks <- time.Time{}
	event = receiveSimEvent(t, events)
	updated, _ = full.Update(agentEventMsg{event: event, events: events})
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.Viewport.YOffset != 0 || full.scrollPercent() != "0%" {
		t.Fatalf("stream moved paused scroll offset/percentage to %d/%s", full.OutputBox.Viewport.YOffset, full.scrollPercent())
	}
	updated, _ = full.Update(tea.WindowSizeMsg{Width: 10, Height: 4})
	full = updated.(FullScreenOutputStateModel)
	wantAnchorRow := -1
	for r, owner := range full.OutputBox.RowOwners {
		if owner != "" {
			wantAnchorRow = r
			break
		}
	}
	if wantAnchorRow < 0 || full.OutputBox.Viewport.YOffset != wantAnchorRow {
		t.Fatalf("resize moved the paused logical anchor to offset %d, want first transcript row %d", full.OutputBox.Viewport.YOffset, wantAnchorRow)
	}
	for row, line := range strings.Split(ansi.Strip(full.View()), "\n") {
		if width := ansi.StringWidth(line); width > 10 {
			t.Errorf("resized row %d has width %d, want <= 10: %q", row, width, line)
		}
	}
	if rowCount := len(strings.Split(ansi.Strip(full.View()), "\n")); rowCount != full.ViewHeight {
		t.Fatalf("resized view has %d rows, want %d including the status row", rowCount, full.ViewHeight)
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyEnd})
	full = updated.(FullScreenOutputStateModel)
	ticks <- time.Time{}
	event = receiveSimEvent(t, events)
	updated, _ = full.Update(agentEventMsg{event: event, events: events})
	full = updated.(FullScreenOutputStateModel)
	if !full.OutputBox.Viewport.AtBottom() || full.scrollPercent() != "100%" {
		t.Fatalf("stream did not resume following after End: offset=%d percent=%s", full.OutputBox.Viewport.YOffset, full.scrollPercent())
	}
	updated, _ = full.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	returned, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("q returned %T, want basic model", updated)
	}
	client.Terminate()
	terminal := receiveSimEvent(t, events)
	if !terminal.End || terminal.GenerationState != agent.GenerationStateCanceled {
		t.Fatalf("simulation turn did not terminate cleanly: %+v", terminal)
	}
	updated, _ = returned.Update(agentEventMsg{event: terminal, events: events})
	returned = updated.(BasicStateModel)
	updated, _ = returned.Update(component.InputSubmitMsg{Value: "next prompt"})
	returned = updated.(BasicStateModel)
	if returned.LatestToken != "" {
		t.Fatalf("latest token was not reset for the next turn: %q", returned.LatestToken)
	}
}

func receiveSimEvent(t *testing.T, events <-chan *agent.Event) *agent.Event {
	t.Helper()
	select {
	case event, open := <-events:
		if !open {
			t.Fatal("simulation event stream closed unexpectedly")
		}
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for simulation event")
		return nil
	}
}

// drainSimEventsUntilClosed reads any events left buffered in a closing stream
// until the channel closes. Safe because the channel is guaranteed closed.
func drainSimEventsUntilClosed(t *testing.T, events <-chan *agent.Event) {
	t.Helper()
	for {
		select {
		case _, open := <-events:
			if !open {
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out draining simulation events after cancellation")
			return
		}
	}
}

func TestSimAgentClientLightSandboxCRUDAndReadOnlyMountBadges(t *testing.T) {
	workDir := t.TempDir()
	client := NewSimAgentClient(SimAgentConfig{})
	events, cancel := client.Subscribe()
	defer cancel()

	created, err := client.SandboxProfileCreate(wire.SandboxProfileCreateParams{
		Name:       "Sim Go",
		SourceType: "image",
		ImageRef:   "golang:1.24",
	})
	if err != nil {
		t.Fatalf("SandboxProfileCreate: %v", err)
	}
	list, err := client.ExecutorsList()
	if err != nil || len(list.SandboxProfiles) != 1 || list.SandboxProfiles[0].ID != created.ID {
		t.Fatalf("ExecutorsList = %+v err=%v", list, err)
	}

	startRes, err := client.SandboxStart(wire.SandboxStartParams{
		ProfileID: created.ID,
		WorkDir:   workDir,
		Mounts:    []wire.SandboxMountDTO{{Path: "/etc/hosts", ReadOnly: true}},
	})
	if err != nil || startRes.InitID == "" {
		t.Fatalf("SandboxStart = %+v err=%v", startRes, err)
	}

	var sawReady, sawROSwitch bool
	deadline := time.After(3 * time.Second)
	for !sawReady || !sawROSwitch {
		select {
		case ev := <-events:
			if ev.Kind == agent.EventKindSandboxStatus && ev.SandboxStatus != nil && ev.SandboxStatus.State == agent.SandboxStateSucceeded {
				sawReady = true
			}
			if ev.Kind == agent.EventKindExecutorState && strings.Contains(ev.Content, "/etc/hosts (ro)") {
				sawROSwitch = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for sim sandbox events: sawReady=%v sawROSwitch=%v", sawReady, sawROSwitch)
		}
	}

	if err := client.SandboxProfileDelete(created.ID); err != nil {
		t.Fatalf("SandboxProfileDelete: %v", err)
	}
	list2, _ := client.ExecutorsList()
	if len(list2.SandboxProfiles) != 0 {
		t.Fatalf("expected 0 sandbox profiles after delete, got %d", len(list2.SandboxProfiles))
	}
}
