package component

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestRenderTranscriptPreservesSemanticContentAndStyles(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("reasoning", "turn-1", "generation-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("reasoning", "thinking"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("answer", "answer"); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishGeneration("turn-1", "generation-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{"filename":"a"}`); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishTool("tool", "file contents", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.AddNotice("notice", "turn-1", "[Conversation compacted]"); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 80)
	if err != nil {
		t.Fatal(err)
	}
	visible := ansi.Strip(rendered.Content)
	want := "> question\n\nThinking: thinking\n\nanswer\n\n[Tool succeeded: read_file; call ID: call-1]\n\n[Conversation compacted]"
	if visible != want {
		t.Fatalf("rendered text = %q, want %q", visible, want)
	}
	if !strings.Contains(rendered.Content, "\x1b[37mThinking: ") || !strings.Contains(rendered.Content, "\x1b[93m[Tool succeeded:") {
		t.Fatalf("renderer-owned styles missing: %q", rendered.Content)
	}
	if strings.Contains(rendered.Content, "file contents") {
		t.Fatalf("stage-3 tool result should not yet be displayed: %q", rendered.Content)
	}
}

func TestRenderTranscriptWrapsItemsAndReturnsViewportRowSpans(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "abc"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("answer", "123456789"); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 8)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rendered.ItemRows["prompt"], (RowSpan{Start: 0, End: 1}); got != want {
		t.Fatalf("prompt row span = %+v, want %+v", got, want)
	}
	if got, want := rendered.ItemRows["answer"], (RowSpan{Start: 2, End: 4}); got != want {
		t.Fatalf("answer row span = %+v, want %+v", got, want)
	}
	lines := strings.Split(rendered.Content, "\n")
	for row, line := range lines {
		if width := ansi.StringWidth(line); width > 8 {
			t.Errorf("rendered row %d width = %d: %q", row, width, line)
		}
	}
	if got := ansi.Strip(rendered.Content); got != "> abc\n\n12345678\n9" {
		t.Fatalf("wrapped output = %q", got)
	}
}

func TestRenderTranscriptWrapsWideUnicodeAndMultilineText(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "界界界\nxy"); err != nil {
		t.Fatal(err)
	}
	rendered, err := RenderTranscript(model.Snapshot(), 4)
	if err != nil {
		t.Fatal(err)
	}
	for row, line := range strings.Split(rendered.Content, "\n") {
		if width := ansi.StringWidth(line); width > 4 {
			t.Errorf("rendered row %d width = %d: %q", row, width, line)
		}
	}
	if got := strings.ReplaceAll(ansi.Strip(rendered.Content), "\n", ""); got != ">界界界xy" {
		t.Fatalf("wide/multiline content = %q", got)
	}
	if got, want := rendered.ItemRows["prompt"], (RowSpan{Start: 0, End: 4}); got != want {
		t.Fatalf("multiline prompt span = %+v, want %+v", got, want)
	}
}

func TestRenderTranscriptOmitsEmptyItemsAndHandlesEmptySnapshot(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("empty-prompt", "turn-1", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("empty-answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishGeneration("turn-1", "generation-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	rendered, err := RenderTranscript(model.Snapshot(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if rendered.Content != "" || len(rendered.ItemRows) != 0 {
		t.Fatalf("empty items rendered content/spans: %q / %+v", rendered.Content, rendered.ItemRows)
	}

	empty, err := RenderTranscript(transcript.New().Snapshot(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Content != "" || len(empty.ItemRows) != 0 {
		t.Fatalf("empty snapshot rendered content/spans: %q / %+v", empty.Content, empty.ItemRows)
	}
}

func TestRenderTranscriptEscapesUntrustedTerminalSequencesAndDoesNotMutate(t *testing.T) {
	model := transcript.New()
	unsafeText := "safe\x1b[31mred\x1b[0m\x1b]52;c;clipboard\a end"
	if err := model.AddUserMessage("prompt", "turn-1", unsafeText); err != nil {
		t.Fatal(err)
	}
	before := model.Snapshot()
	first, err := RenderTranscript(before, 80)
	if err != nil {
		t.Fatal(err)
	}
	second, err := RenderTranscript(before, 80)
	if err != nil {
		t.Fatal(err)
	}
	if first.Content != second.Content || !reflect.DeepEqual(first.ItemRows, second.ItemRows) {
		t.Fatal("rendering is not deterministic")
	}
	if strings.Contains(first.Content, "\x1b[31m") || strings.Contains(first.Content, "\x1b]52;") || strings.Contains(first.Content, "\a") {
		t.Fatalf("untrusted terminal sequence survived rendering: %q", first.Content)
	}
	if !strings.Contains(ansi.Strip(first.Content), "safered end") {
		t.Fatalf("safe text was not retained: %q", first.Content)
	}
	if !reflect.DeepEqual(model.Snapshot(), before) {
		t.Fatal("renderer mutated semantic transcript")
	}
}

func TestRenderTranscriptSanitizesFailedToolMetadataAndControlBytes(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "request"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTool("tool", "turn-1", "generation-1", "call\x1b[2J", "read\x1b]52;c;copy\a_file", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishTool("tool", "", "failure\r\b\a\x1b[31m", transcript.StateFailed); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"\x1b[2J", "\x1b]52;", "\r", "\b", "\a"} {
		if strings.Contains(rendered.Content, forbidden) {
			t.Errorf("untrusted terminal sequence %q survived rendering: %q", forbidden, rendered.Content)
		}
	}
	if !strings.Contains(ansi.Strip(rendered.Content), "[Tool read_file failed; call ID: call: failure]") {
		t.Fatalf("safe failed-tool details were lost: %q", rendered.Content)
	}
}

func TestRenderTranscriptRemovesTabsAndOmitsSanitizedEmptyText(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "left\tright"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("empty-answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("empty-answer", "\x1b[31m\x1b[0m"); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishGeneration("turn-1", "generation-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 40)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered.Content, "\t") {
		t.Fatalf("tab survived rendering: %q", rendered.Content)
	}
	if strings.Contains(rendered.Content, "\x1b[31m\x1b[0m") || len(rendered.ItemRows) != 1 {
		t.Fatalf("sanitized-empty text was rendered or assigned a span: %+v / %q", rendered.ItemRows, rendered.Content)
	}
	if rendered.Content != "> leftright" {
		t.Fatalf("sanitized prompt = %q", rendered.Content)
	}
}

func TestRenderTranscriptRejectsInvalidWidthOrSnapshot(t *testing.T) {
	if _, err := RenderTranscript(transcript.Snapshot{}, 0); err == nil {
		t.Fatal("expected non-positive width to be rejected")
	}
	if _, err := RenderTranscript(transcript.Snapshot{Version: transcript.SnapshotVersion + 1}, 20); err == nil {
		t.Fatal("expected snapshot without required versioned data to be rejected")
	}
}

func TestRenderTranscriptShowsExplicitToolLifecycleStates(t *testing.T) {
	snapshot := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns:   []transcript.Turn{{ID: "turn-1", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{
			ID: "generation-1", TurnID: "turn-1", State: transcript.StateSucceeded,
		}},
		Items: []transcript.Item{
			{ID: "running", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateRunning, Tool: &transcript.ToolInvocation{CallID: "call-running", Name: "read_file"}},
			{ID: "succeeded", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "call-succeeded", Name: "read_file"}},
			{ID: "failed", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateFailed, Tool: &transcript.ToolInvocation{CallID: "call-failed", Name: "read_file", Error: "permission denied"}},
			{ID: "canceled", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateCanceled, Tool: &transcript.ToolInvocation{CallID: "call-canceled", Name: "read_file"}},
			{ID: "incomplete", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateIncomplete, Tool: &transcript.ToolInvocation{CallID: "call-incomplete", Name: "read_file"}},
		},
	}
	rendered, err := RenderTranscript(snapshot, 100)
	if err != nil {
		t.Fatal(err)
	}
	visible := ansi.Strip(rendered.Content)
	for _, expected := range []string{
		"[Running tool: read_file; call ID: call-running]",
		"[Tool succeeded: read_file; call ID: call-succeeded]",
		"[Tool read_file failed; call ID: call-failed: permission denied]",
		"[Tool read_file canceled; call ID: call-canceled]",
		"[Tool read_file incomplete; call ID: call-incomplete]",
	} {
		if !strings.Contains(visible, expected) {
			t.Errorf("render missing tool state %q: %q", expected, visible)
		}
	}
}

func BenchmarkRenderTranscriptStreaming(b *testing.B) {
	for _, width := range []int{80, 120} {
		b.Run(fmt.Sprintf("width-%d", width), func(b *testing.B) {
			model := transcript.New()
			expandedItems := make(map[string]bool, 40)
			for turnIndex := 0; turnIndex < 40; turnIndex++ {
				turnID := fmt.Sprintf("turn-%d", turnIndex)
				generationID := fmt.Sprintf("generation-%d", turnIndex)
				if err := model.AddUserMessage(transcript.ItemID("prompt-"+turnID), transcript.TurnID(turnID), "Summarize the current state and inspect the relevant files."); err != nil {
					b.Fatal(err)
				}
				if err := model.StartGeneration(transcript.TurnID(turnID), transcript.GenerationID(generationID)); err != nil {
					b.Fatal(err)
				}
				if err := model.StartTextRun(transcript.ItemID("answer-"+turnID), transcript.TurnID(turnID), transcript.GenerationID(generationID), transcript.KindAssistantText); err != nil {
					b.Fatal(err)
				}
				if err := model.AppendText(transcript.ItemID("answer-"+turnID), "The inspected files are consistent, and the requested changes are complete.\n"); err != nil {
					b.Fatal(err)
				}
				if err := model.StartTool(transcript.ItemID("tool-"+turnID), transcript.TurnID(turnID), transcript.GenerationID(generationID), "call-"+turnID, "read_file", `{"path":"pkg/ui/tui/component/transcript_renderer.go"}`); err != nil {
					b.Fatal(err)
				}
				toolID := transcript.ItemID("tool-" + turnID)
				if err := model.FinishTool(toolID, strings.Repeat("line of tool output with representative content\n", 12), "", transcript.StateSucceeded); err != nil {
					b.Fatal(err)
				}
				expandedItems[string(toolID)] = true
				if err := model.FinishGeneration(transcript.TurnID(turnID), transcript.GenerationID(generationID), transcript.StateSucceeded); err != nil {
					b.Fatal(err)
				}
			}

			if err := model.AddUserMessage("stream-prompt", "stream-turn", "Continue the analysis."); err != nil {
				b.Fatal(err)
			}
			if err := model.StartGeneration("stream-turn", "stream-generation"); err != nil {
				b.Fatal(err)
			}
			if err := model.StartTextRun("stream-answer", "stream-turn", "stream-generation", transcript.KindAssistantText); err != nil {
				b.Fatal(err)
			}
			snapshot := model.Snapshot()
			answerIndex := len(snapshot.Items) - 1
			baseAnswer := "The response is arriving in small chunks."
			snapshot.Items[answerIndex].Text = baseAnswer
			chunks := make([]string, 128)
			for index := range chunks {
				chunks[index] = fmt.Sprintf(" next small chunk %d", index)
			}
			for _, cacheMode := range []string{"uncached", "cached"} {
				b.Run(cacheMode, func(b *testing.B) {
					var cache *transcriptRenderCache
					if cacheMode == "cached" {
						cache = &transcriptRenderCache{}
					}
					b.ResetTimer()
					for index := 0; index < b.N; index++ {
						snapshot.Items[answerIndex].Text = baseAnswer + chunks[index%len(chunks)]
						var err error
						if cache == nil {
							_, err = renderTranscriptWithState(snapshot, width, "stream-answer", expandedItems, nil)
						} else {
							_, err = renderTranscriptWithCache(snapshot, width, "stream-answer", expandedItems, nil, cache)
						}
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

func TestTranscriptRenderCacheMatchesUncachedOutputAfterUpdates(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("reasoning", "turn-1", "generation-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("reasoning", "inspect the files"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("answer", "initial answer"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{"path":"file.go"}`); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishTool("tool", "first result\nsecond result", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishGeneration("turn-1", "generation-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	cache := &transcriptRenderCache{}
	check := func(snapshot transcript.Snapshot, width int, selected string, expanded, collapsed map[string]bool) {
		t.Helper()
		cached, err := renderTranscriptWithCache(snapshot, width, selected, expanded, collapsed, cache)
		if err != nil {
			t.Fatal(err)
		}
		uncached, err := renderTranscriptWithState(snapshot, width, selected, expanded, collapsed)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cached, uncached) {
			t.Fatalf("cached render differs from uncached render:\ncached:   %+v\nuncached: %+v", cached, uncached)
		}
	}

	snapshot := model.Snapshot()
	check(snapshot, 24, "", map[string]bool{"tool": true}, nil)

	promptText := snapshot.Items[0].Text
	snapshot.Items[0].Text = "\x1b[31m"
	check(snapshot, 24, "", map[string]bool{"tool": true}, nil)
	snapshot.Items[0].Text = promptText
	check(snapshot, 24, "", map[string]bool{"tool": true}, nil)

	snapshot.Items[0].Text = "updated prompt with wrapping"
	check(snapshot, 24, "", map[string]bool{"tool": true}, nil)

	snapshot.Items[1].Text = "reasoning updated"
	check(snapshot, 24, "reasoning", map[string]bool{"tool": true}, nil)
	check(snapshot, 17, "reasoning", map[string]bool{"tool": true}, nil)
	check(snapshot, 17, "reasoning", map[string]bool{"tool": false}, map[string]bool{"reasoning": true})

	snapshot.Items[3].Tool.Result = "replacement result\nwith more output"
	snapshot.Items[3].Tool.Error = "read failed"
	snapshot.Items[3].State = transcript.StateFailed
	check(snapshot, 17, "tool", map[string]bool{"tool": true}, map[string]bool{"reasoning": true})
}
