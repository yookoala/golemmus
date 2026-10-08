package tui

import (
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
)

func TestSyntheticAgentClientProducesDeterministicChunks(t *testing.T) {
	first := collectSyntheticChunks(t, 417)
	second := collectSyntheticChunks(t, 417)
	if strings.Join(first, "|") != strings.Join(second, "|") {
		t.Fatalf("same seed produced different chunks: %q != %q", first, second)
	}
	if len(first) != 5 {
		t.Fatalf("received %d chunks, want 5", len(first))
	}
}

func TestSyntheticAgentClientAlternatesEnglishAndTraditionalChineseParagraphs(t *testing.T) {
	if DefaultSyntheticInterval != 25*time.Millisecond {
		t.Fatalf("default interval = %s, want 25ms", DefaultSyntheticInterval)
	}
	client := NewSyntheticAgentClient(SyntheticAgentConfig{Seed: 417})
	paragraphLengths := make([]int, 0, 6)
	paragraphChunks := 0
	paragraphLanguageSet := false
	paragraphIsChinese := false
	previousParagraphIsChinese := false
	havePreviousParagraph := false
	for len(paragraphLengths) < cap(paragraphLengths) {
		chunk := client.nextChunk()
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
		if paragraphChunks < minimumSyntheticParagraphWords || paragraphChunks > maximumSyntheticParagraphWords {
			t.Errorf("paragraph has %d chunks, want %d..%d", paragraphChunks, minimumSyntheticParagraphWords, maximumSyntheticParagraphWords)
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

func TestSyntheticAgentClientEmitsToolBetweenParagraphs(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSyntheticAgentClient(SyntheticAgentConfig{Seed: 417, ticks: ticks})
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{TurnID: "tool-turn"}); err != nil {
		t.Fatal(err)
	}

	conversation := component.NewConversationModel()
	if err := conversation.AppendUserMessageForTurn("user:tool-turn", "tool-turn", "show synthetic tools"); err != nil {
		t.Fatal(err)
	}
	started := receiveSyntheticEvent(t, events)
	if err := conversation.AppendEvent(started); err != nil {
		t.Fatal(err)
	}
	paragraphEnded := false
	toolStartSeen := false
	toolResultSeen := false
	toolCallID := ""
	for range 1000 {
		ticks <- time.Time{}
		event := receiveSyntheticEvent(t, events)
		if err := conversation.AppendEvent(event); err != nil {
			t.Fatalf("append synthetic event %+v: %v", event, err)
		}
		switch {
		case event.Type == agent.EventTypeText:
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
				terminal := receiveSyntheticEvent(t, events)
				if terminal.End {
					break
				}
			}
			return
		}
	}
	t.Fatal("seeded stream did not emit a fake tool within 1000 chunks")
}

func TestSyntheticAgentClientCompletesBoundedSegmentAndAcceptsNextPrompt(t *testing.T) {
	if DefaultSyntheticMinParagraphs != 10 || DefaultSyntheticMaxParagraphs != 20 {
		t.Fatalf("default paragraph bounds = %d..%d, want 10..20", DefaultSyntheticMinParagraphs, DefaultSyntheticMaxParagraphs)
	}
	ticks := make(chan time.Time)
	client := NewSyntheticAgentClient(SyntheticAgentConfig{
		Seed:          417,
		MinParagraphs: 2,
		MaxParagraphs: 3,
		ticks:         ticks,
	})
	events, cancel := client.Subscribe()
	defer cancel()

	paragraphCount := completeSyntheticSegment(t, client, events, ticks, "first-segment")
	if paragraphCount < 2 || paragraphCount > 3 {
		t.Fatalf("segment contained %d paragraphs, want 2..3", paragraphCount)
	}
	if err := client.Send(&agent.Request{TurnID: "second-segment"}); err != nil {
		t.Fatalf("send next prompt after completed segment: %v", err)
	}
	started := receiveSyntheticEvent(t, events)
	if started.TurnID != "second-segment" || started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("next prompt did not start a new generation: %+v", started)
	}
	client.Terminate()
	terminal := receiveSyntheticEvent(t, events)
	if terminal.TurnID != "second-segment" || terminal.GenerationState != agent.GenerationStateCanceled || !terminal.End {
		t.Fatalf("interrupted next segment did not end as canceled: %+v", terminal)
	}
}

func completeSyntheticSegment(t *testing.T, client *SyntheticAgentClient, events <-chan *agent.Event, ticks chan<- time.Time, turnID string) int {
	t.Helper()
	if err := client.Send(&agent.Request{TurnID: turnID}); err != nil {
		t.Fatal(err)
	}
	started := receiveSyntheticEvent(t, events)
	if started.TurnID != turnID || started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("unexpected generation start: %+v", started)
	}
	segmentEvents := []*agent.Event{started}
	for {
		ticks <- time.Time{}
		event := receiveSyntheticEvent(t, events)
		segmentEvents = append(segmentEvents, event)
		if event.End {
			break
		}
	}

	paragraphCount := 0
	lastParagraphEvent := -1
	for index, event := range segmentEvents {
		if event.Type == agent.EventTypeText && strings.HasSuffix(event.Content, "\n\n") {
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

func collectSyntheticChunks(t *testing.T, seed int64) []string {
	t.Helper()
	ticks := make(chan time.Time, 1)
	client := NewSyntheticAgentClient(SyntheticAgentConfig{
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
	started := receiveSyntheticEvent(t, events)
	if started.TurnID != "fixed-turn" || started.GenerationID != "synthetic-generation-1" || started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("unexpected generation start: %+v", started)
	}
	chunks := make([]string, 0, 5)
	for range 5 {
		ticks <- time.Time{}
		event := receiveSyntheticEvent(t, events)
		if event.TurnID != started.TurnID || event.GenerationID != started.GenerationID || event.Phase != agent.TurnPhaseStreamingText {
			t.Fatalf("unexpected stream event: %+v", event)
		}
		chunks = append(chunks, event.Content)
	}
	client.Terminate()
	terminal := receiveSyntheticEvent(t, events)
	if terminal.TurnID != started.TurnID || terminal.GenerationID != started.GenerationID || terminal.GenerationState != agent.GenerationStateCanceled || terminal.Phase != agent.TurnPhaseCanceled || !terminal.End {
		t.Fatalf("unexpected terminal event: %+v", terminal)
	}
	return chunks
}

func TestSyntheticAgentClientCancellationUnblocksBackpressuredStream(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSyntheticAgentClient(SyntheticAgentConfig{ticks: ticks})
	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{TurnID: "blocked-turn"}); err != nil {
		t.Fatal(err)
	}
	started := receiveSyntheticEvent(t, events)
	if started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("first event = %+v, want generation start", started)
	}
	ticks <- time.Time{}
	client.Terminate()
	for {
		event := receiveSyntheticEvent(t, events)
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

func TestSyntheticAgentClientPublishesStartBeforeImmediateCancellation(t *testing.T) {
	client := NewSyntheticAgentClient(SyntheticAgentConfig{})
	events, cancel := client.Subscribe()
	defer cancel()
	if err := client.Send(&agent.Request{TurnID: "immediate-cancel"}); err != nil {
		t.Fatal(err)
	}
	client.Terminate()
	started := receiveSyntheticEvent(t, events)
	if started.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("first event = %+v, want generation start", started)
	}
	terminal := receiveSyntheticEvent(t, events)
	if terminal.GenerationState != agent.GenerationStateCanceled || !terminal.End {
		t.Fatalf("second event = %+v, want canceled terminal event", terminal)
	}
}

func TestSyntheticAgentClientSubscriptionCancellationStopsProducer(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSyntheticAgentClient(SyntheticAgentConfig{ticks: ticks})
	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{TurnID: "closing-turn"}); err != nil {
		t.Fatal(err)
	}
	if event := receiveSyntheticEvent(t, events); event.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("first event = %+v, want generation start", event)
	}
	cancel()
	if _, open := <-events; open {
		t.Fatal("subscription channel remained open after cancellation")
	}
	if err := client.Send(&agent.Request{TurnID: "after-close"}); err == nil {
		t.Fatal("send after subscription cancellation succeeded")
	}
}

func TestSyntheticAgentClientConcurrentTerminationAndUnsubscribe(t *testing.T) {
	client := NewSyntheticAgentClient(SyntheticAgentConfig{})
	events, cancel := client.Subscribe()
	if err := client.Send(&agent.Request{TurnID: "concurrent-turn"}); err != nil {
		t.Fatal(err)
	}
	if event := receiveSyntheticEvent(t, events); event.GenerationState != agent.GenerationStateStarted {
		t.Fatalf("first event = %+v, want generation start", event)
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
	if _, open := <-events; open {
		t.Fatal("subscription channel remained open after concurrent cancellation")
	}
}

func TestSyntheticAgentClientFeedsBasicAndFullScreenViews(t *testing.T) {
	ticks := make(chan time.Time)
	client := NewSyntheticAgentClient(SyntheticAgentConfig{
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
	model.ViewHeight = 4
	model.resize(model.ViewWidth, model.ViewHeight)
	model.ActiveTurnID = "view-turn"
	model.Receiving = true
	if err := model.Conversation.AppendUserMessageForTurn("user:view-turn", "view-turn", "prompt"); err != nil {
		t.Fatal(err)
	}
	if err := client.Send(&agent.Request{TurnID: "view-turn"}); err != nil {
		t.Fatal(err)
	}
	start := receiveSyntheticEvent(t, events)
	updated, _ := model.Update(agentEventMsg{event: start, events: events})
	model = updated.(BasicStateModel)
	for range 6 {
		ticks <- time.Time{}
		event := receiveSyntheticEvent(t, events)
		updated, _ = model.Update(agentEventMsg{event: event, events: events})
		model = updated.(BasicStateModel)
	}
	if model.LatestToken == "" || !strings.Contains(ansi.Strip(model.View()), "wide界") {
		t.Fatalf("basic view did not render synthetic chunks: token=%q view=%q", model.LatestToken, model.View())
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	full, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+F returned %T, want full-screen model", updated)
	}
	ticks <- time.Time{}
	event := receiveSyntheticEvent(t, events)
	updated, _ = full.Update(agentEventMsg{event: event, events: events})
	full = updated.(FullScreenOutputStateModel)
	peekFrame := strings.TrimSpace(fullScreenPeekFrames[full.peekFrame])
	if !strings.Contains(ansi.Strip(full.View()), "wide界") || !strings.Contains(ansi.Strip(full.View()), peekFrame) || hasANSIBlink(full.statusSegment(full.ViewWidth)) || !strings.Contains(ansi.Strip(full.View()), "Stre") {
		t.Fatalf("full-screen view did not render ongoing synthetic output: %q", full.View())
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
	event = receiveSyntheticEvent(t, events)
	updated, _ = full.Update(agentEventMsg{event: event, events: events})
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.Viewport.YOffset != 0 || full.scrollPercent() != "0%" {
		t.Fatalf("stream moved paused scroll offset/percentage to %d/%s", full.OutputBox.Viewport.YOffset, full.scrollPercent())
	}
	updated, _ = full.Update(tea.WindowSizeMsg{Width: 10, Height: 4})
	full = updated.(FullScreenOutputStateModel)
	if full.OutputBox.Viewport.YOffset != 0 {
		t.Fatalf("resize moved the paused logical anchor to offset %d", full.OutputBox.Viewport.YOffset)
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
	event = receiveSyntheticEvent(t, events)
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
	terminal := receiveSyntheticEvent(t, events)
	if !terminal.End || terminal.GenerationState != agent.GenerationStateCanceled {
		t.Fatalf("synthetic turn did not terminate cleanly: %+v", terminal)
	}
	updated, _ = returned.Update(agentEventMsg{event: terminal, events: events})
	returned = updated.(BasicStateModel)
	updated, _ = returned.Update(component.InputSubmitMsg{Value: "next prompt"})
	returned = updated.(BasicStateModel)
	if returned.LatestToken != "" {
		t.Fatalf("latest token was not reset for the next turn: %q", returned.LatestToken)
	}
}

func receiveSyntheticEvent(t *testing.T, events <-chan *agent.Event) *agent.Event {
	t.Helper()
	select {
	case event, open := <-events:
		if !open {
			t.Fatal("synthetic event stream closed unexpectedly")
		}
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for synthetic event")
		return nil
	}
}
