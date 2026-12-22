package component

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestFormatPromptTimeLabel(t *testing.T) {
	// Use a fixed wall-clock moment so the test is timezone-independent.
	now := time.Date(2026, 12, 15, 14, 30, 0, 0, time.Local)
	for _, tc := range []struct {
		name string
		days int
		want string
	}{
		{name: "today", days: 0, want: "14:30"},
		{name: "yesterday", days: 1, want: "Yesterday, 14:30"},
		{name: "two days ago", days: 2, want: "2 days ago, 14:30"},
		{name: "ten days ago", days: 10, want: "10 days ago, 14:30"},
		{name: "eleven days ago", days: 11, want: "2026-12-04, 14:30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := now.AddDate(0, 0, -tc.days)
			if got := FormatPromptTimeLabel(at, now); got != tc.want {
				t.Fatalf("FormatPromptTimeLabel(-%d) = %q, want %q", tc.days, got, tc.want)
			}
		})
	}
}

func TestRenderTranscriptUserMessageInputBoxBlock(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "a prompt that wraps across rows", "qwen3-coder", "llama-remote"); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 24)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(rendered.Content, "\n")
	if len(lines) != 6 || lines[0] != "" {
		t.Fatalf("user block rows = %q, want top margin then title/blank/text/wrapped/blank", lines)
	}
	block := lines[1:]
	if len(block) != 5 || !isBlankUserBlockRow(block[1]) || !isBlankUserBlockRow(block[4]) {
		t.Fatalf("user block lacks full-width blank padding rows: %q", block)
	}
	if strings.Contains(ansi.Strip(strings.Join(block, "\n")), "▀") {
		t.Fatalf("user block contains a half-height row: %q", block)
	}
	if !strings.Contains(strings.Join(block, "\n"), "a prompt") || !strings.Contains(strings.Join(block, "\n"), "wraps") || !strings.Contains(strings.Join(block, "\n"), "across rows") {
		t.Fatalf("wrapped prompt content lost: %q", block)
	}
	title := ansi.Strip(block[0])
	if !strings.HasPrefix(title, "▎ Prompt") || !strings.Contains(title, "(qwen3-cod") || !strings.Contains(title, "…") {
		t.Fatalf("title row = %q, want truncated 'Prompt (qwen3-cod…' title", title)
	}
	for index, line := range block {
		if width := ansi.StringWidth(line); width != 24 {
			t.Errorf("block row %d width = %d, want 24: %q", index, width, line)
		}
		if !strings.Contains(line, "48;2;38;38;38") {
			t.Errorf("block row %d lacks #262626 background: %q", index, line)
		}
		wantFg := "38;2;43;107;99"
		if index == 0 {
			wantFg = "38;2;94;234;211"
		}
		if !strings.Contains(line, wantFg) || !strings.Contains(ansi.Strip(line), "▎") {
			t.Errorf("block row %d lacks expected teal bar edge (%s): %q", index, wantFg, line)
		}
	}
	if !strings.Contains(strings.Join(block, "\n"), "38;2;226;232;240") {
		t.Fatalf("user text/title lacks input foreground: %q", block)
	}
	if !strings.Contains(strings.Join(block, "\n"), "38;2;107;113;128") {
		t.Fatalf("title spec lacks grey #6B7280: %q", block)
	}
	span := rendered.ItemRows["prompt"]
	if span.Start != 1 || span.End != len(lines) {
		t.Fatalf("user row span = %+v, want start 1 end %d", span, len(lines))
	}
}

func TestRenderTranscriptUserMessageBlockFallbackAndNarrowASCII(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "narrow prompt", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		profile termenv.Profile
	}{{name: "truecolor", profile: termenv.TrueColor}, {name: "ascii", profile: termenv.Ascii}} {
		t.Run(test.name, func(t *testing.T) {
			profile := test.profile
			setTranscriptTestColorProfile(t, profile)
			rendered, err := RenderTranscript(model.Snapshot(), 5)
			if err != nil {
				t.Fatal(err)
			}
			for index, line := range strings.Split(rendered.Content, "\n") {
				if width := ansi.StringWidth(line); width > 5 {
					t.Errorf("narrow row %d width = %d: %q", index, width, line)
				}
			}
			if profile == termenv.Ascii {
				if strings.Contains(rendered.Content, "48;") || strings.Contains(rendered.Content, "▌") {
					t.Fatalf("ASCII profile retained block styling: %q", rendered.Content)
				}
			}
		})
	}
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	fallback, err := RenderTranscript(model.Snapshot(), 12)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ansi.Strip(fallback.Content), "▎ Prompt") {
		t.Fatalf("prompt title missing: %q", ansi.Strip(fallback.Content))
	}
	if strings.Contains(ansi.Strip(fallback.Content), "(- · -)") {
		t.Fatalf("empty model/provider should not render a parenthesised spec: %q", ansi.Strip(fallback.Content))
	}
}

func isBlankUserBlockRow(row string) bool {
	plain := ansi.Strip(row)
	return (strings.HasPrefix(plain, "▎") && strings.TrimSpace(strings.TrimPrefix(plain, "▎")) == "") ||
		(strings.HasPrefix(plain, "▌") && strings.TrimSpace(strings.TrimPrefix(plain, "▌")) == "")
}

func TestRenderTranscriptCollapsedPromptOneLiner(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "fix   the\nlogin  bug", "gpt-4", "openai"); err != nil {
		t.Fatal(err)
	}

	rendered, err := renderTranscriptWithOptions(model.Snapshot(), 60, "", map[string]bool{}, map[string]bool{"prompt": true}, nil, transcriptRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	line := ansi.Strip(rendered.Content)
	if !strings.Contains(line, "Prompt: ") {
		t.Fatalf("collapsed prompt missing 'Prompt: ' label: %q", line)
	}
	if !strings.Contains(line, "fix the login bug") {
		t.Fatalf("collapsed prompt preview not whitespace-collapsed: %q", line)
	}
	if strings.Contains(strings.TrimPrefix(line, "\n"), "\n") {
		t.Fatalf("collapsed prompt must be a single line: %q", rendered.Content)
	}

	// Narrow width must truncate the preview with an ellipsis instead of
	// overflowing the row.
	narrow, err := renderTranscriptWithOptions(model.Snapshot(), 12, "", map[string]bool{}, map[string]bool{"prompt": true}, nil, transcriptRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	narrowLine := ansi.Strip(narrow.Content)
	if ansi.StringWidth(narrowLine) > 12 {
		t.Fatalf("collapsed prompt overflows narrow width: %q", narrowLine)
	}
	if !strings.Contains(narrowLine, "…") {
		t.Fatalf("collapsed prompt preview should be ellipsis-truncated: %q", narrowLine)
	}
}

func TestRenderTranscriptFrozenPromptMatchesLiveRendering(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "fix the login bug", "gpt-4", "openai"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()

	live, err := renderTranscriptWithOptions(model.Snapshot(), 40, "", nil, nil, nil, transcriptRenderOptions{now: now})
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := renderTranscriptWithOptions(model.Snapshot(), 40, "", nil, nil, nil, transcriptRenderOptions{now: now, frozen: true})
	if err != nil {
		t.Fatal(err)
	}
	if live.Content != frozen.Content {
		t.Fatalf("frozen prompt rendering differs from live:\nlive:   %q\nfrozen: %q", live.Content, frozen.Content)
	}
}

func TestRenderTranscriptEmptyHasNoTopMargin(t *testing.T) {
	rendered, err := RenderTranscript(transcript.New().Snapshot(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if rendered.Content != "" || len(rendered.ItemRows) != 0 {
		t.Fatalf("empty transcript rendering = %+v", rendered)
	}
}

func TestRenderTranscriptCacheIncludesUserModelAndProvider(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question", "model-a", "provider-a"); err != nil {
		t.Fatal(err)
	}
	snapshot := model.Snapshot()
	cache := &transcriptRenderCache{}
	render := func() string {
		t.Helper()
		result, err := renderTranscriptWithCache(snapshot, 40, "", nil, nil, cache)
		if err != nil {
			t.Fatal(err)
		}
		return ansi.Strip(result.Content)
	}
	first := render()
	if !strings.Contains(first, "model-a · provider-a") {
		t.Fatalf("initial user footer missing: %q", first)
	}
	snapshot.Items[0].Model, snapshot.Items[0].Provider = "model-b", "provider-b"
	second := render()
	if !strings.Contains(second, "model-b · provider-b") || strings.Contains(second, "model-a · provider-a") {
		t.Fatalf("cached user footer was stale: %q", second)
	}
}

func TestRenderTranscriptPreservesSemanticContentAndStyles(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question", "", ""); err != nil {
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
	if err := model.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{"filename":"a"}`, `Read file "a"`); err != nil {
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
	if !strings.HasPrefix(visible, "\n▎ Prompt") || !strings.Contains(visible, "\n▎ question") {
		t.Fatalf("user input-box block missing: %q", visible)
	}
	for _, expected := range []string{"▎ ○ Thought (<1s, ~2 tokens)\n▎ \n▎ thinking", "  answer", "▎ ● Read file \"a\"", "▎ ● Conversation compacted"} {
		if !strings.Contains(visible, expected) {
			t.Errorf("rendered transcript missing %q in %q", expected, visible)
		}
	}
	if !strings.Contains(rendered.Content, "Thought\x1b[0m\x1b[38;5;245m") || !strings.Contains(rendered.Content, "38;2;34;197;94m●") {
		t.Fatalf("renderer-owned styles missing: %q", rendered.Content)
	}
	if strings.Contains(rendered.Content, "file contents") {
		t.Fatalf("stage-3 tool result should not yet be displayed: %q", rendered.Content)
	}
}

func TestRenderTranscriptRendersAssistantMarkdown(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("answer", "plain **bold** *italic* `code`\n---\n```go\nx := 1\n```"); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 40)
	if err != nil {
		t.Fatal(err)
	}
	visible := ansi.Strip(rendered.Content)
	for _, expected := range []string{"plain bold italic code", strings.Repeat("─", 38), "┌─ go", "│ x := 1", "└"} {
		if !strings.Contains(visible, expected) {
			t.Errorf("rendered markdown missing %q in %q", expected, visible)
		}
	}
	for _, expected := range []string{"\x1b[1;38;2;251;146;60m", "38;2;103;232;249", "38;2;251;191;36", "38;2;51;65;85"} {
		if !strings.Contains(rendered.Content, expected) {
			t.Errorf("rendered markdown missing ANSI style %q in %q", expected, rendered.Content)
		}
	}
}

func TestRenderTranscriptMarkdownKeepsReasoningBaseStyleAndUsesSelectedEdge(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	reasoningSnap := markdownTranscriptSnapshot(transcript.KindReasoning, "plain **bold** tail")
	reasoning, err := renderTranscriptWithOptions(reasoningSnap, 80, "", nil, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		focusedRow: 1,
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	visible := ansi.Strip(reasoning.Content)
	if !strings.Contains(visible, "▌ ⠋ Thinking... (~5 tokens)") || !strings.Contains(visible, "\n▎ \n▎ plain bold tail") {
		t.Fatalf("focused reasoning = %q", visible)
	}
	focusedEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinking)).Background(lipgloss.Color(focusLineTintBg)).Render("▌")
	unfocusedDimEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinkingDim)).Render("▎") + " "
	rLines := strings.Split(strings.TrimPrefix(reasoning.Content, "\n"), "\n")
	if !strings.HasPrefix(rLines[0], focusedEdge) {
		t.Errorf("focused reasoning row 0 lacks slate focused tinted bar: %q", rLines[0])
	}
	for row := 1; row < len(rLines); row++ {
		if !strings.HasPrefix(rLines[row], unfocusedDimEdge) {
			t.Errorf("unfocused reasoning row %d lacks dimmed slate unfocused bar: %q", row, rLines[row])
		}
	}
	if !strings.Contains(reasoning.Content, "\x1b[38;5;245mplain ") || !strings.Contains(reasoning.Content, "\x1b[38;5;245m tail\x1b[0m") {
		t.Fatalf("unstyled reasoning text lost dim grey around bold segment: %q", reasoning.Content)
	}
	if !strings.Contains(reasoning.Content, "\x1b[1;38;2;251;146;60m") {
		t.Fatalf("reasoning bold segment missing bold orange style: %q", reasoning.Content)
	}

	assistantSnap := markdownTranscriptSnapshot(transcript.KindAssistantText, "*italic*")
	focusedAssistant, err := renderTranscriptWithOptions(assistantSnap, 80, "", nil, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		focusedRow: 1,
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ansi.Strip(focusedAssistant.Content); !strings.Contains(got, "▌ italic") || strings.Contains(got, "* ") {
		t.Fatalf("focused assistant did not use only its edge: %q", got)
	}

	collapsed := renderMarkdownTranscriptItem(t, transcript.KindReasoning, "**hidden**", 80, false, true)
	if got := ansi.Strip(collapsed.Content); !strings.Contains(got, "Thinking... (~3 tokens)") || strings.Contains(got, "[collapsed]") || strings.Contains(got, "hidden") {
		t.Fatalf("collapsed reasoning was markdown-rendered: %q", got)
	}
}

func TestRenderTranscriptSelectedAssistantKeepsMarkdownBlocksIntact(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	snap := markdownTranscriptSnapshot(transcript.KindAssistantText, "```go\nx := 1\n```\n---")
	rendered, err := renderTranscriptWithOptions(snap, 32, "", nil, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		focusedRow: 2,
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	focusedEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorAssistant)).Render("▌") + " "
	lines := strings.Split(rendered.Content, "\n")
	lines = lines[1:]
	if len(lines) != 4 {
		t.Fatalf("assistant has %d rows, want box + ruler: %q", len(lines), rendered.Content)
	}
	for row, line := range lines {
		if row == 1 {
			if !strings.HasPrefix(line, focusedEdge) {
				t.Errorf("focused assistant row %d lacks teal block edge: %q", row, line)
			}
		} else {
			if !strings.HasPrefix(line, "  ") {
				t.Errorf("unfocused assistant row %d lacks blank 2-cell gutter: %q", row, line)
			}
		}
		if width := ansi.StringWidth(line); width != 32 {
			t.Errorf("assistant row %d width = %d, want 32: %q", row, width, line)
		}
	}
	if !strings.HasSuffix(ansi.Strip(lines[0]), "┐") || !strings.Contains(ansi.Strip(lines[3]), strings.Repeat("─", 30)) {
		t.Fatalf("gutter damaged box or ruler: %q", rendered.Content)
	}
}

func TestRenderTranscriptSelectedToolUsesTealBlockEdge(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	rendered, err := renderTranscriptWithOptions(toolTranscriptSnapshot(transcript.StateSucceeded), 80, "", nil, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		focusedRow: 1,
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorTool)).Background(lipgloss.Color(focusLineTintBg)).Render("▌")
	if !strings.HasPrefix(strings.TrimPrefix(rendered.Content, "\n"), wantEdge) {
		t.Fatalf("focused tool edge = %q, want blue tinted block prefix %q", rendered.Content, wantEdge)
	}
	if strings.Contains(ansi.Strip(rendered.Content), "* ") {
		t.Fatalf("focused tool retained selection prefix: %q", ansi.Strip(rendered.Content))
	}
}

func TestRenderTranscriptReasoningLabelPrecedesBlockAndRulerRows(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	for _, test := range []struct {
		name string
		text string
		body string
	}{
		{name: "fence-start", text: "```go\nx := 1\n```", body: "┌─ go"},
		{name: "ruler-start", text: "---", body: strings.Repeat("─", 14)},
	} {
		t.Run(test.name, func(t *testing.T) {
			rendered := renderMarkdownTranscriptItem(t, transcript.KindReasoning, test.text, 40, false, false)
			lines := strings.Split(ansi.Strip(rendered.Content), "\n")
			lines = lines[1:]
			if len(lines) < 3 || !strings.Contains(lines[0], "Thinking...") || lines[1] != "▎ " {
				t.Fatalf("reasoning label + blank bar row = %q, want title + blank bar row", lines)
			}
			wantBody := test.body
			if test.name == "ruler-start" {
				wantBody = strings.Repeat("─", 38)
			}
			if !strings.HasPrefix(lines[2], "▎ "+wantBody) {
				t.Fatalf("markdown did not start intact below the label + blank row: %q", lines)
			}
			for row, line := range strings.Split(rendered.Content, "\n") {
				if width := ansi.StringWidth(line); width > 40 {
					t.Errorf("reasoning row %d width = %d, want <=40: %q", row, width, line)
				}
			}
			if width := ansi.StringWidth(lines[2]); width != 40 {
				t.Errorf("first markdown row width = %d, want 40: %q", width, lines[2])
			}
			if test.name == "fence-start" && !strings.HasSuffix(lines[2], "┐") {
				t.Errorf("top border did not remain on one intact row: %q", lines[2])
			}
		})
	}
}

func TestRenderTranscriptMarkdownFallbackAndEdgeComposition(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	for _, kind := range []transcript.Kind{transcript.KindAssistantText, transcript.KindReasoning} {
		t.Run(string(kind), func(t *testing.T) {
			rendered := renderMarkdownTranscriptItem(t, kind, "okay\n```go\nx := 1\n```\n---", 40, false, false)
			span := rendered.ItemRows["markdown"]
			lines := strings.Split(rendered.Content, "\n")
			wantRows := 5
			if kind == transcript.KindReasoning {
				wantRows += 2 // title + blank bar row
			}
			if span.End-span.Start != wantRows {
				t.Fatalf("markdown rows = %+v, want %d rows (prose + box + ruler + label + blank)", span, wantRows)
			}
			line0Edge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinking)).Render("▎") + " "
			bodyEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinkingDim)).Render("▎") + " "
			if kind == transcript.KindAssistantText {
				line0Edge = "  "
				bodyEdge = "  "
			}
			for row := span.Start; row < span.End; row++ {
				want := bodyEdge
				if row == span.Start {
					want = line0Edge
				}
				if !strings.HasPrefix(lines[row], want) {
					t.Errorf("row %d lacks expected gutter: %q", row-span.Start, lines[row])
				}
			}
		})
	}

	setTranscriptTestColorProfile(t, termenv.Ascii)
	ascii := renderMarkdownTranscriptItem(t, transcript.KindAssistantText, "```go\nx := 1\n```\n---", 14, false, false)
	if got := ansi.Strip(ascii.Content); !strings.Contains(got, "+- go") || !strings.Contains(got, "| x := 1") || !strings.Contains(got, strings.Repeat("-", 12)) {
		t.Fatalf("ASCII markdown fallback = %q", got)
	}
	if strings.Contains(ascii.Content, "\x1b[") || strings.Contains(ascii.Content, "┌") || strings.Contains(ascii.Content, "─") {
		t.Fatalf("ASCII markdown fallback retained styled/drawing output: %q", ascii.Content)
	}

	setTranscriptTestColorProfile(t, termenv.TrueColor)
	narrow := renderMarkdownTranscriptItem(t, transcript.KindAssistantText, "```\nabcdef\n```", 2, false, false)
	if got := strings.TrimPrefix(ansi.Strip(narrow.Content), "\n"); got != "ab\ncd\nef" {
		t.Fatalf("narrow code block = %q, want wrapped plain code", got)
	}
}

func TestRenderTranscriptMarkdownUnclosedMarkersAndFences(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	inline := renderMarkdownTranscriptItem(t, transcript.KindAssistantText, "unclosed **bold *italic `code", 80, false, false)
	if got := strings.TrimPrefix(ansi.Strip(inline.Content), "\n"); got != "  unclosed **bold *italic `code" {
		t.Fatalf("unclosed inline markers changed: %q", got)
	}
	if body := strings.TrimPrefix(strings.TrimPrefix(inline.Content, "\n"), "  "); strings.Contains(body, "\x1b[") {
		t.Fatalf("unclosed inline markers were styled: %q", body)
	}

	block := renderMarkdownTranscriptItem(t, transcript.KindAssistantText, "```go\n**not markdown**", 22, false, false)
	visible := ansi.Strip(block.Content)
	for _, expected := range []string{"┌─ go", "│ **not markdown** │", "└"} {
		if !strings.Contains(visible, expected) {
			t.Errorf("unclosed code block missing %q in %q", expected, visible)
		}
	}
	if strings.Contains(block.Content, "\x1b[1m") {
		t.Fatalf("inline styles were applied inside code block: %q", block.Content)
	}
}

func TestRenderTranscriptDoesNotMarkdownRenderUserMessages(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "**literal** --- ```go", "", ""); err != nil {
		t.Fatal(err)
	}
	rendered, err := RenderTranscript(model.Snapshot(), 80)
	if err != nil {
		t.Fatal(err)
	}
	plain := ansi.Strip(rendered.Content)
	if !strings.Contains(plain, "**literal** --- ```go") || strings.Contains(rendered.Content, "38;2;251;146;60m") {
		t.Fatalf("user markdown-ish text changed: %q", rendered.Content)
	}
}

func TestRenderTranscriptMarkdownCacheRefreshesStreamingRows(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	snapshot := markdownTranscriptSnapshot(transcript.KindAssistantText, "```go\nx")
	cache := &transcriptRenderCache{}
	render := func() RenderedTranscript {
		t.Helper()
		result, err := renderTranscriptWithCache(snapshot, 20, "", nil, nil, cache)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := render()
	if got, want := first.ItemRows["markdown"].End-first.ItemRows["markdown"].Start, 3; got != want {
		t.Fatalf("streaming block rows = %d, want %d", got, want)
	}
	snapshot.Items[0].Text = "```go\nx\ny"
	partial := render()
	if got, want := partial.ItemRows["markdown"].End-partial.ItemRows["markdown"].Start, 4; got != want {
		t.Fatalf("streaming block rows = %d, want %d", got, want)
	}
	if !strings.Contains(ansi.Strip(partial.Content), "│ y ") || !strings.Contains(ansi.Strip(partial.Content), "└") {
		t.Fatalf("streaming block was not kept boxed: %q", partial.Content)
	}
	snapshot.Items[0].Text += "\n```"
	closed := render()
	if closed.Content != partial.Content {
		t.Fatalf("closing streaming fence changed rendered block:\npartial: %q\nclosed:  %q", partial.Content, closed.Content)
	}
}

func renderMarkdownTranscriptItem(t *testing.T, kind transcript.Kind, text string, width int, selected, collapsed bool) RenderedTranscript {
	t.Helper()
	snapshot := markdownTranscriptSnapshot(kind, text)
	selectedID := ""
	if selected {
		selectedID = "markdown"
	}
	collapsedItems := map[string]bool(nil)
	if collapsed {
		collapsedItems = map[string]bool{"markdown": true}
	}
	rendered, err := renderTranscriptWithState(snapshot, width, selectedID, nil, collapsedItems)
	if err != nil {
		t.Fatal(err)
	}
	return rendered
}

func markdownTranscriptSnapshot(kind transcript.Kind, text string) transcript.Snapshot {
	return transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{ID: "generation-1", TurnID: "turn-1", State: transcript.StateRunning}},
		Items:       []transcript.Item{{ID: "markdown", TurnID: "turn-1", GenerationID: "generation-1", Kind: kind, State: transcript.StateStreaming, Text: text}},
	}
}

func TestRenderTranscriptWrapsItemsAndReturnsViewportRowSpans(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "abc", "", ""); err != nil {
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
	if got, want := rendered.ItemRows["prompt"], (RowSpan{Start: 1, End: 5}); got != want {
		t.Fatalf("prompt row span = %+v, want %+v", got, want)
	}
	if got, want := rendered.ItemRows["answer"], (RowSpan{Start: 6, End: 8}); got != want {
		t.Fatalf("answer row span = %+v, want %+v", got, want)
	}
	lines := strings.Split(rendered.Content, "\n")
	for row, line := range lines {
		if width := ansi.StringWidth(line); width > 8 {
			t.Errorf("rendered row %d width = %d: %q", row, width, line)
		}
	}
	want := "\n▎ Prompt\n▎       \n▎ abc   \n▎       \n\n  123456\n  789"
	if got := ansi.Strip(rendered.Content); got != want {
		t.Fatalf("wrapped output = %q", got)
	}
}

func TestRenderTranscriptWrapsWideUnicodeAndMultilineText(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "界界界\nxy", "", ""); err != nil {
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
	if got := strings.Join(strings.Fields(strings.ReplaceAll(ansi.Strip(rendered.Content), "▎", "")), ""); !strings.Contains(got, "界界界xy") {
		t.Fatalf("wide/multiline content = %q", got)
	}
	if got, want := rendered.ItemRows["prompt"], (RowSpan{Start: 1, End: 8}); got != want {
		t.Fatalf("multiline prompt span = %+v, want %+v", got, want)
	}
}

func TestRenderTranscriptOmitsEmptyItemsAndHandlesEmptySnapshot(t *testing.T) {
	model := transcript.New()
	if err := model.AddUserMessage("empty-prompt", "turn-1", "", "", ""); err != nil {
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
	if err := model.AddUserMessage("prompt", "turn-1", unsafeText, "", ""); err != nil {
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
	if err := model.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTool("tool", "turn-1", "generation-1", "call\x1b[2J", "read\x1b]52;c;copy\a_file", `{}`, "Read\x1b[31m file"); err != nil {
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
	if !strings.Contains(ansi.Strip(rendered.Content), "● Read file: failure") {
		t.Fatalf("safe failed-tool details were lost: %q", rendered.Content)
	}
}

func TestRenderTranscriptRemovesTabsAndOmitsSanitizedEmptyText(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "left\tright", "", ""); err != nil {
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
	if !strings.Contains(ansi.Strip(rendered.Content), "leftright") {
		t.Fatalf("sanitized prompt = %q", rendered.Content)
	}
}

func TestRenderTranscriptDecoratesWrappedUserRowsAndKeepsSelection(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "12345678abcdefgh", "", ""); err != nil {
		t.Fatal(err)
	}
	rendered, err := RenderTranscript(model.Snapshot(), 10)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(rendered.Content, "\n")
	span := rendered.ItemRows["prompt"]
	if got, want := span, (RowSpan{Start: 1, End: 6}); got != want {
		t.Fatalf("wrapped prompt span = %+v, want %+v", got, want)
	}
	block := lines[span.Start:span.End]
	var text strings.Builder
	for row, line := range block {
		if !strings.HasPrefix(ansi.Strip(line), "▎") || strings.Contains(ansi.Strip(line), "▌") {
			t.Fatalf("user row %d lacks unfocused bar edge: %q", row, line)
		}
		if got := ansi.StringWidth(line); got != 10 {
			t.Fatalf("user row %d width = %d, want 10: %q", row, got, line)
		}
		if row >= 1 && row <= 4 {
			text.WriteString(strings.TrimSpace(strings.TrimPrefix(ansi.Strip(line), "▎")))
		}
	}
	if got, want := text.String(), "12345678abcdefgh"; got != want {
		t.Fatalf("wrapped user text = %q, want %q", got, want)
	}
	focused, err := renderTranscriptWithOptions(model.Snapshot(), 10, "", nil, nil, nil, transcriptRenderOptions{
		focusedRow: 1,
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if focused.Content == "" {
		t.Fatal("focused user block disappeared")
	}
	focusedLines := strings.Split(ansi.Strip(focused.Content), "\n")
	if !strings.HasPrefix(focusedLines[1], "▌") || !strings.HasPrefix(focusedLines[2], "▎") {
		t.Fatalf("focused user row should upgrade left rail from ▎ to ▌ on focused row only:\nfocused: %q", ansi.Strip(focused.Content))
	}
}

func TestRenderTranscriptUsesReasoningEdgeAndLeavesOtherKindsUnmarked(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("reasoning", "turn-1", "generation-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("reasoning", "detailed reasoning"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("answer", "turn-1", "generation-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("answer", "assistant response"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{}`, "Read a file"); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishTool("tool", "result", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.AddNotice("notice", "turn-1", "a notice"); err != nil {
		t.Fatal(err)
	}

	rendered, err := renderTranscriptWithState(model.Snapshot(), 80, "", nil, map[string]bool{"reasoning": true})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(rendered.Content, "\n")
	reasoningEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinking)).Render("▎") + " "
	userLine := lines[rendered.ItemRows["prompt"].Start]
	reasoningLine := lines[rendered.ItemRows["reasoning"].Start]
	if !strings.HasPrefix(ansi.Strip(userLine), "▎") || strings.Contains(userLine, "▌") {
		t.Fatalf("user block lacks unfocused bar edge: %q", userLine)
	}
	if !strings.HasPrefix(reasoningLine, reasoningEdge) || !strings.Contains(ansi.Strip(reasoningLine), "Thinking...") {
		t.Fatalf("collapsed reasoning line lacks slate edge or label: %q", reasoningLine)
	}
	if span := rendered.ItemRows["reasoning"]; span.End-span.Start != 1 {
		t.Fatalf("collapsed reasoning span = %+v, want single title row", span)
	}
	answerSpan := rendered.ItemRows["answer"]
	for row := answerSpan.Start; row < answerSpan.End; row++ {
		if !strings.HasPrefix(lines[row], "  ") || strings.Contains(lines[row], "▎") {
			t.Errorf("unfocused expanded answer row %d should stay gutterless: %q", row, lines[row])
		}
	}
	noticeLine := lines[rendered.ItemRows["notice"].Start]
	noticeEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorNotice)).Render("▎") + " "
	if !strings.HasPrefix(noticeLine, noticeEdge) || !strings.Contains(ansi.Strip(noticeLine), "● a notice") {
		t.Fatalf("info notice line lacks slate edge or circle: %q", noticeLine)
	}
	toolLine := lines[rendered.ItemRows["tool"].Start]
	toolEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorTool)).Render("▎") + " "
	if !strings.HasPrefix(toolLine, toolEdge) {
		t.Fatalf("succeeded tool line lacks blue tool edge: %q", toolLine)
	}
	if !strings.HasSuffix(reasoningLine, "\x1b[0m") {
		t.Fatalf("reasoning ANSI state is not sealed before following content: %q", reasoningLine)
	}
}

func TestRenderTranscriptUsesSpaceEdgeInASCIITerminal(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.Ascii)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "a wrapped prompt", "", ""); err != nil {
		t.Fatal(err)
	}
	rendered, err := RenderTranscript(model.Snapshot(), 8)
	if err != nil {
		t.Fatal(err)
	}
	for row, line := range strings.Split(rendered.Content, "\n")[1:] {
		if !strings.HasPrefix(line, " ") {
			t.Fatalf("ASCII user row %d lacks two-cell space edge: %q", row, line)
		}
		if strings.Contains(line, "▎") {
			t.Fatalf("ASCII user row %d contains block glyph: %q", row, line)
		}
	}
}

func TestRenderTranscriptUsesPlainTextForNarrowEdgedItems(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "abc", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("reasoning", "turn-1", "generation-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("reasoning", "xyz"); err != nil {
		t.Fatal(err)
	}

	for _, width := range []int{1, 2} {
		rendered, err := RenderTranscript(model.Snapshot(), width)
		if err != nil {
			t.Fatal(err)
		}
		for row, line := range strings.Split(rendered.Content, "\n") {
			if got := ansi.StringWidth(line); got > width {
				t.Errorf("width %d row %d is over-wide (%d cells): %q", width, row, got, line)
			}
		}
		visible := strings.ReplaceAll(strings.ReplaceAll(ansi.Strip(rendered.Content), "\n", ""), "▎", "")
		if !strings.Contains(visible, "abc") || !strings.Contains(visible, "Thinking...") || !strings.Contains(visible, "xyz") {
			t.Fatalf("width %d lost narrow user/reasoning content: %q", width, visible)
		}
	}
}

func setTranscriptTestColorProfile(t *testing.T, profile termenv.Profile) {
	t.Helper()
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(profile)
	t.Cleanup(func() { lipgloss.SetColorProfile(previous) })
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
			{ID: "running", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateRunning, Tool: &transcript.ToolInvocation{CallID: "call-running", Name: "read_file", Intent: `Read file "running.txt"`}},
			{ID: "succeeded", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "call-succeeded", Name: "read_file", Intent: `Read file "done.txt"`}},
			{ID: "failed", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateFailed, Tool: &transcript.ToolInvocation{CallID: "call-failed", Name: "read_file", Intent: `Read file "private.txt"`, Error: "permission denied"}},
			{ID: "canceled", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateCanceled, Tool: &transcript.ToolInvocation{CallID: "call-canceled", Name: "read_file", Intent: `Read file "cancel.txt"`}},
			{ID: "incomplete", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateIncomplete, Tool: &transcript.ToolInvocation{CallID: "call-incomplete", Name: "read_file", Intent: `Read file "partial.txt"`}},
			{ID: "legacy", TurnID: "turn-1", GenerationID: "generation-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "call-legacy", Name: "read_file"}},
		},
	}
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	rendered, err := RenderTranscript(snapshot, 100)
	if err != nil {
		t.Fatal(err)
	}
	visible := ansi.Strip(rendered.Content)
	for _, expected := range []string{
		`[runner] Read file "running.txt"`,
		`● Read file "done.txt"`,
		`● Read file "private.txt": permission denied`,
		`● Read file "cancel.txt" (canceled)`,
		`● Read file "partial.txt" (incomplete)`,
		"Use tool read_file",
	} {
		if !strings.Contains(visible, expected) {
			t.Errorf("render missing tool state %q: %q", expected, visible)
		}
	}
	for _, style := range []string{
		renderStatusCircle(statusColorSuccess),
		renderStatusCircle(statusColorFailure),
		renderStatusCircle(statusColorWarning),
	} {
		if !strings.Contains(rendered.Content, style) {
			t.Errorf("render missing status circle style %q: %q", style, rendered.Content)
		}
	}
}

func TestRenderTranscriptUsesStateColorsForToolEdges(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)

	cases := []struct {
		name  string
		state transcript.State
	}{
		{name: "running", state: transcript.StateRunning},
		{name: "succeeded", state: transcript.StateSucceeded},
		{name: "failed", state: transcript.StateFailed},
		{name: "canceled", state: transcript.StateCanceled},
		{name: "incomplete", state: transcript.StateIncomplete},
	}
	wantEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorTool)).Render("▎") + " "
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := toolTranscriptSnapshot(tc.state)
			rendered, err := RenderTranscript(snapshot, 80)
			if err != nil {
				t.Fatal(err)
			}
			line := rendered.Content
			if !strings.HasPrefix(strings.TrimPrefix(line, "\n"), wantEdge) {
				t.Fatalf("%s tool edge = %q, want blue prefix %q", tc.state, line, wantEdge)
			}
		})
	}
}

func TestRenderTranscriptEdgesEveryLineOfExpandedToolBlock(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	snapshot := toolTranscriptSnapshot(transcript.StateFailed)
	snapshot.Items[0].Tool.Arguments = `{"path":"a long argument value"}`
	snapshot.Items[0].Tool.Result = "a long result value"
	snapshot.Items[0].Tool.Error = "a long failure detail"
	rendered, err := renderTranscriptWithState(snapshot, 18, "", map[string]bool{"tool": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	span := rendered.ItemRows["tool"]
	if span.End-span.Start < 6 {
		t.Fatalf("expanded tool block has %d rows, want multiple summary/argument/result/error rows: %+v", span.End-span.Start, span)
	}
	lines := strings.Split(rendered.Content, "\n")
	wantLine0Edge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorTool)).Render("▎") + " "
	wantBodyEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorToolDim)).Render("▎") + " "
	for row := span.Start; row < span.End; row++ {
		want := wantBodyEdge
		if row == span.Start {
			want = wantLine0Edge
		}
		if !strings.HasPrefix(lines[row], want) {
			t.Errorf("expanded tool row %d lacks expected tool edge %q: %q", row-span.Start, want, lines[row])
		}
	}
}

func TestRenderTranscriptCacheRefreshesToolEdgeWhenStateChanges(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	snapshot := toolTranscriptSnapshot(transcript.StateRunning)
	cache := &transcriptRenderCache{}
	render := func() string {
		t.Helper()
		rendered, err := renderTranscriptWithCache(snapshot, 80, "", nil, nil, cache)
		if err != nil {
			t.Fatal(err)
		}
		return rendered.Content
	}
	running := render()
	wantEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorTool)).Render("▎") + " "
	if !strings.HasPrefix(strings.TrimPrefix(running, "\n"), wantEdge) {
		t.Fatalf("running edge = %q, want prefix %q", running, wantEdge)
	}

	snapshot.Items[0].State = transcript.StateSucceeded
	succeeded := render()
	if !strings.Contains(succeeded, renderStatusCircle(statusColorSuccess)) {
		t.Fatalf("succeeded status circle after state update missing: %q", succeeded)
	}
	if succeeded == running {
		t.Fatal("cached tool output did not change after its state changed")
	}
}

func toolTranscriptSnapshot(state transcript.State) transcript.Snapshot {
	return transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{ID: "generation", TurnID: "turn", State: transcript.StateRunning}},
		Items: []transcript.Item{{
			ID: "tool", TurnID: "turn", GenerationID: "generation", Kind: transcript.KindToolInvocation, State: state,
			Tool: &transcript.ToolInvocation{CallID: "call", Name: "read_file", Intent: "Read file", Arguments: `{"path":"a"}`},
		}},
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
				if err := model.AddUserMessage(transcript.ItemID("prompt-"+turnID), transcript.TurnID(turnID), "Summarize the current state and inspect the relevant files.", "", ""); err != nil {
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
				if err := model.StartTool(transcript.ItemID("tool-"+turnID), transcript.TurnID(turnID), transcript.GenerationID(generationID), "call-"+turnID, "read_file", `{"path":"pkg/ui/tui/component/transcript_renderer.go"}`, "Read transcript renderer"); err != nil {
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

			if err := model.AddUserMessage("stream-prompt", "stream-turn", "Continue the analysis.", "", ""); err != nil {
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
	if err := model.AddUserMessage("prompt", "turn-1", "question", "", ""); err != nil {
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
	if err := model.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{"path":"file.go"}`, "Read file"); err != nil {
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
	snapshot.Items[3].Tool.Intent = "Updated read intent"
	check(snapshot, 17, "tool", map[string]bool{"tool": true}, map[string]bool{"reasoning": true})
}

func TestRenderTranscriptSealsMultilineANSISpansAcrossWrappedAndBlankLines(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	model := transcript.New()
	if err := model.AddUserMessage("prompt", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("reasoning", "turn-1", "generation-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("reasoning", "first thinking line wraps\n\nsecond paragraph also wraps"); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishGeneration("turn-1", "generation-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{"path":"a.txt"}`, "Read a very long file path that wraps across lines"); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishTool("tool", "ok", "", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := model.AddNoticeWithState("error", "turn-1", "failure notice that wraps across multiple lines", transcript.StateFailed); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderTranscript(model.Snapshot(), 16)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(rendered.Content, "\n")

	reasoningSpan := rendered.ItemRows["reasoning"]
	if reasoningSpan.End-reasoningSpan.Start < 5 {
		t.Fatalf("expected reasoning to span at least 5 rows, got %+v", reasoningSpan)
	}
	reasoningLine0Edge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinking)).Render("▎") + " "
	reasoningBodyEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorThinkingDim)).Render("▎") + " "
	for row := reasoningSpan.Start; row < reasoningSpan.End; row++ {
		line := lines[row]
		wantEdge := reasoningBodyEdge
		if row == reasoningSpan.Start {
			wantEdge = reasoningLine0Edge
		}
		if !strings.HasPrefix(line, wantEdge) {
			t.Fatalf("reasoning row %d lacks slate edge and gap %q: %q", row, wantEdge, line)
		}
		if strings.Contains(ansi.Strip(line), "Thought") {
			if !strings.Contains(line, "\x1b[38;2;226;232;240m") || !strings.HasSuffix(line, "\x1b[0m") {
				t.Fatalf("reasoning label row %d lacks self-contained title SGR formatting: %q", row, line)
			}
			continue
		}
		if strings.TrimSpace(strings.TrimPrefix(ansi.Strip(line), "▎")) == "" {
			continue
		}
		if !strings.Contains(line, "\x1b[38;5;245m") || !strings.HasSuffix(line, "\x1b[0m") {
			t.Fatalf("reasoning row %d lacks self-contained grey SGR formatting: %q", row, line)
		}
	}

	toolSpan := rendered.ItemRows["tool"]
	if toolSpan.End-toolSpan.Start != 1 {
		t.Fatalf("expected collapsed tool summary to stay strictly 1 row, got %+v", toolSpan)
	}
	toolEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorTool)).Render("▎") + " "
	if !strings.HasPrefix(lines[toolSpan.Start], toolEdge) || !strings.Contains(lines[toolSpan.Start], renderStatusCircle(statusColorSuccess)) {
		t.Fatalf("tool row lacks blue edge or green status circle: %q", lines[toolSpan.Start])
	}

	errorSpan := rendered.ItemRows["error"]
	if errorSpan.End-errorSpan.Start < 2 {
		t.Fatalf("expected error notice to wrap across multiple rows, got %+v", errorSpan)
	}
	errorEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorNotice)).Render("▎") + " "
	for row := errorSpan.Start; row < errorSpan.End; row++ {
		line := lines[row]
		if !strings.HasPrefix(line, errorEdge) || !strings.Contains(line, "\x1b[31m") || !strings.HasSuffix(line, "\x1b[0m") {
			t.Fatalf("error row %d lacks self-contained red SGR formatting: %q", row, line)
		}
	}

	narrow, err := RenderTranscript(model.Snapshot(), 5)
	if err != nil {
		t.Fatal(err)
	}
	narrowLines := strings.Split(narrow.Content, "\n")
	narrowReasoning := narrow.ItemRows["reasoning"]
	if !strings.HasSuffix(narrowLines[narrowReasoning.Start], "\x1b[0m") {
		t.Fatalf("expected narrow wrapped Thought prefix row to seal SGR: %q", narrowLines[narrowReasoning.Start])
	}
	if !strings.Contains(narrowLines[narrowReasoning.Start+1], "\x1b[38;2;226;232;240m") || !strings.HasSuffix(narrowLines[narrowReasoning.Start+1], "\x1b[0m") {
		t.Fatalf("expected narrow wrapped Thought title row to seal title SGR: %q", narrowLines[narrowReasoning.Start+1])
	}
	if !strings.Contains(narrowLines[narrowReasoning.End-1], "\x1b[38;5;245m") || !strings.HasSuffix(narrowLines[narrowReasoning.End-1], "\x1b[0m") {
		t.Fatalf("expected narrow wrapped reasoning body row to seal \\x1b[38;5;245m: %q", narrowLines[narrowReasoning.End-1])
	}
}

func TestRenderStatefulNoticeVsPlainNotice(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)

	conv := NewConversationModel()
	noticeID := conv.StartStatefulNotice("Starting sandbox: Go Dev...\nWARN: layer cached")
	if noticeID == "" {
		t.Fatal("StartStatefulNotice returned empty ItemID")
	}

	// Verify NormalizeInterrupted + RestoreConversationModel works on running stateful notice.
	interruptedSnap, err := transcript.NormalizeInterrupted(conv.Transcript.Snapshot())
	if err != nil {
		t.Fatalf("NormalizeInterrupted: %v", err)
	}
	if _, err := RestoreConversationModel(interruptedSnap); err != nil {
		t.Fatalf("RestoreConversationModel(interrupted): %v", err)
	}

	noticeEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorNotice)).Render("▎") + " "

	// 1. Running stateful notice renders spinner + notice slate edge, and invalidates cache when runner or text changes.
	var cache transcriptRenderCache
	rendered, err := renderTranscriptWithCache(conv.Transcript.Snapshot(), 80, "", nil, nil, &cache)
	if err != nil {
		t.Fatalf("render running stateful notice: %v", err)
	}
	span := rendered.ItemRows[string(noticeID)]
	rows := strings.Split(rendered.Content, "\n")
	if !strings.HasPrefix(rows[span.Start], noticeEdge) {
		t.Fatalf("running stateful notice row lacks notice edge %q: %q", noticeEdge, rows[span.Start])
	}
	if stripped := ansi.Strip(rows[span.Start]); !strings.Contains(stripped, "[runner] Starting sandbox: Go Dev...") {
		t.Fatalf("running stateful notice header = %q, want [runner] prefix", stripped)
	}

	renderedFrame2, err := renderTranscriptWithCacheAndRunner(conv.Transcript.Snapshot(), 80, "", nil, nil, &cache, "⠋ ")
	if err != nil {
		t.Fatalf("render running stateful notice frame 2: %v", err)
	}
	if stripped := ansi.Strip(renderedFrame2.Content); !strings.Contains(stripped, "⠋ Starting sandbox: Go Dev...") {
		t.Fatalf("spinner frame change did not invalidate cache: %q", stripped)
	}

	conv.UpdateStatefulNotice(noticeID, "Pulling image golang:1.26...\nWARN: layer cached", transcript.StateRunning)
	renderedTextUpdate, err := renderTranscriptWithCacheAndRunner(conv.Transcript.Snapshot(), 80, "", nil, nil, &cache, "⠋ ")
	if err != nil {
		t.Fatalf("render running stateful notice after text update: %v", err)
	}
	if stripped := ansi.Strip(renderedTextUpdate.Content); !strings.Contains(stripped, "⠋ Pulling image golang:1.26...") {
		t.Fatalf("text update on same spinner frame did not invalidate cache: %q", stripped)
	}

	// 2. Settling to StateSucceeded renders green ● + notice slate edge and closes synthetic notice turn cleanly.
	conv.UpdateStatefulNotice(noticeID, "Sandbox ready: Go Dev\nWARN: layer cached", transcript.StateSucceeded)
	renderedSucceeded, err := renderTranscriptWithCache(conv.Transcript.Snapshot(), 80, "", nil, nil, &cache)
	if err != nil {
		t.Fatalf("render succeeded stateful notice: %v", err)
	}
	span = renderedSucceeded.ItemRows[string(noticeID)]
	rows = strings.Split(renderedSucceeded.Content, "\n")
	if !strings.HasPrefix(rows[span.Start], noticeEdge) {
		t.Fatalf("succeeded stateful notice row lacks notice edge %q: %q", noticeEdge, rows[span.Start])
	}
	if !strings.Contains(rows[span.Start], renderStatusCircle(statusColorSuccess)) || !strings.Contains(ansi.Strip(rows[span.Start]), "● Sandbox ready: Go Dev") {
		t.Fatalf("succeeded stateful notice header = %q, want green ● prefix", rows[span.Start])
	}
	for _, turn := range conv.Transcript.Snapshot().Turns {
		if turn.State == transcript.StateRunning {
			t.Fatalf("expected synthetic notice turn to be closed after settling, got %+v", turn)
		}
	}

	// 3. Settling to StateFailed renders red ● + notice slate edge.
	failedID := conv.StartStatefulNotice("Starting broken sandbox...")
	conv.UpdateStatefulNotice(failedID, "Sandbox failed: image not found", transcript.StateFailed)
	// 4. Plain AddNotice (Stateful == false) renders with notice slate edge and grey ●.
	if err := conv.BeginTurn("turn-plain"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.AddNotice("plain-id", "turn-plain", "[Executor switched to local]"); err != nil {
		t.Fatal(err)
	}
	if err := conv.Transcript.FinishTurn("turn-plain", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	renderedMixed, err := renderTranscriptWithCache(conv.Transcript.Snapshot(), 80, "", nil, nil, &cache)
	if err != nil {
		t.Fatalf("render mixed notices: %v", err)
	}
	rows = strings.Split(renderedMixed.Content, "\n")
	failSpan := renderedMixed.ItemRows[string(failedID)]
	if !strings.HasPrefix(rows[failSpan.Start], noticeEdge) {
		t.Fatalf("failed stateful notice row lacks notice edge %q: %q", noticeEdge, rows[failSpan.Start])
	}
	if !strings.Contains(rows[failSpan.Start], renderStatusCircle(statusColorFailure)) || !strings.Contains(ansi.Strip(rows[failSpan.Start]), "● Sandbox failed: image not found") {
		t.Fatalf("failed stateful notice = %q, want red ● prefix", rows[failSpan.Start])
	}

	plainSpan := renderedMixed.ItemRows["plain-id"]
	plainRow := rows[plainSpan.Start]
	if !strings.HasPrefix(plainRow, noticeEdge) || strings.Contains(plainRow, "[✓]") || strings.Contains(plainRow, "[✗]") {
		t.Fatalf("plain AddNotice should render notice edge without stateful bracketed prefix: %q", plainRow)
	}
	if ansi.Strip(plainRow) != "▎ ● Executor switched to local" {
		t.Fatalf("plain AddNotice text = %q, want %q", ansi.Strip(plainRow), "▎ ● Executor switched to local")
	}
}

func TestRenderTranscriptPlainNoticeOptionATones(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tr := transcript.New()
	if err := tr.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		id          transcript.ItemID
		text        string
		state       transcript.State
		statusColor string
		ansiColor   string
		wantStrip   string
	}{
		{"n-unavail", "[Provider unavailable: connection refused]", transcript.StateSucceeded, statusColorFailure, "\x1b[31m", "▎ ● Provider unavailable: connection refused"},
		{"n-unavail-ipv6", "[Provider unavailable: dial tcp [::1]:8080: connection refused]", transcript.StateSucceeded, statusColorFailure, "\x1b[31m", "▎ ● Provider unavailable: dial tcp [::1]:8080: connection refused"},
		{"n-failed", "[Turn failed: deadline exceeded]", transcript.StateFailed, statusColorFailure, "\x1b[31m", "▎ ● Turn failed: deadline exceeded"},
		{"n-cancel", "[Turn canceled]", transcript.StateCanceled, statusColorWarning, "\x1b[93m", "▎ ● Turn canceled"},
		{"n-warn", "[Auto-compaction skipped: unknown window]", transcript.StateSucceeded, statusColorWarning, "\x1b[93m", "▎ ● Auto-compaction skipped: unknown window"},
		{"n-compact", "[Conversation compacted]", transcript.StateSucceeded, statusColorSuccess, "\x1b[32m", "▎ ● Conversation compacted"},
		{"n-info", "[Subagent researcher completed (succeeded)]", transcript.StateSucceeded, statusColorNeutral, "\x1b[38;5;245m", "▎ ● Subagent researcher completed (succeeded)"},
	}
	for _, tc := range cases {
		if err := tr.AddNoticeWithState(tc.id, "turn-1", tc.text, tc.state); err != nil {
			t.Fatal(err)
		}
	}

	rendered, err := RenderTranscript(tr.Snapshot(), 80)
	if err != nil {
		t.Fatalf("RenderTranscript failed: %v", err)
	}
	rows := strings.Split(rendered.Content, "\n")
	wantEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorNotice)).Render("▎") + " "
	for _, tc := range cases {
		span := rendered.ItemRows[string(tc.id)]
		row := rows[span.Start]
		if !strings.HasPrefix(row, wantEdge) {
			t.Errorf("%s edge mismatch: got %q, want prefix %q", tc.id, row, wantEdge)
		}
		if !strings.Contains(row, renderStatusCircle(tc.statusColor)) {
			t.Errorf("%s missing status circle %q in %q", tc.id, tc.statusColor, row)
		}
		if !strings.Contains(row, tc.ansiColor) {
			t.Errorf("%s missing color %q in %q", tc.id, tc.ansiColor, row)
		}
		if got := ansi.Strip(row); got != tc.wantStrip {
			t.Errorf("%s stripped = %q, want %q", tc.id, got, tc.wantStrip)
		}
	}

	// Narrow width (< 3) omits edge cleanly without panicking.
	if _, err := RenderTranscript(tr.Snapshot(), 2); err != nil {
		t.Fatalf("narrow RenderTranscript failed: %v", err)
	}
}

func TestRenderTranscriptTopLeftSpinnerOnLatestStreamingWidget(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tr := transcript.New()
	if err := tr.AddUserMessage("user-1", "turn-1", "hi", "gpt-4", "openai"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTextRun("reason-1", "turn-1", "gen-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("reason-1", "line one\nline two"); err != nil {
		t.Fatal(err)
	}

	var cache transcriptRenderCache
	// 1. Streaming reasoning gets spinner after vertical bar on row 0, blank ▎ row 1, and ▎ on body rows.
	rendered, err := renderTranscriptWithOptions(tr.Snapshot(), 40, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠋",
		showStreamingSpinner: true,
	})
	if err != nil {
		t.Fatalf("render streaming reasoning: %v", err)
	}
	rows := strings.Split(ansi.Strip(rendered.Content), "\n")
	span := rendered.ItemRows["reason-1"]
	if !strings.HasPrefix(rows[span.Start], "▎ ⠋ Thinking... (") {
		t.Fatalf("streaming reasoning row 0 = %q, want prefix %q", rows[span.Start], "▎ ⠋ Thinking... (")
	}
	if rows[span.Start+1] != "▎ " || rows[span.Start+2] != "▎ line one" {
		t.Fatalf("streaming reasoning blank/body rows = %q", rows[span.Start+1:span.Start+3])
	}
	for row, line := range rows {
		if w := ansi.StringWidth(line); w > 40 {
			t.Fatalf("row %d width = %d > 40: %q", row, w, line)
		}
	}

	// 2. Collapsed streaming reasoning shows single title row with spinner after vertical bar.
	renderedCollapsed, err := renderTranscriptWithOptions(tr.Snapshot(), 40, "", nil, map[string]bool{"reason-1": true}, nil, transcriptRenderOptions{
		runner:               "⠙",
		showStreamingSpinner: true,
	})
	if err != nil {
		t.Fatalf("render collapsed streaming reasoning: %v", err)
	}
	collapsedRows := strings.Split(ansi.Strip(renderedCollapsed.Content), "\n")
	cSpan := renderedCollapsed.ItemRows["reason-1"]
	if cSpan.End-cSpan.Start != 1 || !strings.HasPrefix(collapsedRows[cSpan.Start], "▎ ⠙ Thinking... (") {
		t.Fatalf("collapsed streaming reasoning = %q", collapsedRows[cSpan.Start:cSpan.End])
	}

	// 3. Once assistant text starts streaming in the same generation, spinner moves to assistant text.
	if err := tr.StartTextRun("text-1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("text-1", "hello world\nsecond line"); err != nil {
		t.Fatal(err)
	}
	renderedText, err := renderTranscriptWithOptions(tr.Snapshot(), 40, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠹",
		showStreamingSpinner: true,
	})
	if err != nil {
		t.Fatalf("render streaming assistant text: %v", err)
	}
	rows = strings.Split(ansi.Strip(renderedText.Content), "\n")
	tSpan := renderedText.ItemRows["text-1"]
	if rows[tSpan.Start] != "⠹ hello world" || rows[tSpan.Start+1] != "  second line" {
		t.Fatalf("streaming assistant text = %q", rows[tSpan.Start:tSpan.End])
	}

	// 4. When liveStatus is non-empty (mid-stream stall), only the ephemeral status widget spins.
	renderedStalled, err := renderTranscriptWithOptions(tr.Snapshot(), 40, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠸",
		liveStatus:           "Waiting for provider...10s",
		showStreamingSpinner: true,
	})
	if err != nil {
		t.Fatalf("render stalled stream: %v", err)
	}
	stalledRows := strings.Split(ansi.Strip(renderedStalled.Content), "\n")
	tSpan = renderedStalled.ItemRows["text-1"]
	if stalledRows[tSpan.Start] != "  hello world" {
		t.Fatalf("stalled assistant text should not double-spin: %q", stalledRows[tSpan.Start])
	}
	if !strings.Contains(stalledRows[len(stalledRows)-1], "⠸ Waiting for provider...10s") {
		t.Fatalf("expected ephemeral status spinner at bottom: %q", stalledRows[len(stalledRows)-1])
	}

	// 5. Finishing the generation removes the spinner from assistant text (retaining 2-cell blank gutter).
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	renderedDone, err := renderTranscriptWithOptions(tr.Snapshot(), 24, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠼",
		showStreamingSpinner: true,
	})
	if err != nil {
		t.Fatalf("render finished generation: %v", err)
	}
	doneRows := strings.Split(ansi.Strip(renderedDone.Content), "\n")
	tSpan = renderedDone.ItemRows["text-1"]
	if doneRows[tSpan.Start] != "  hello world" || doneRows[tSpan.Start+1] != "  second line" {
		t.Fatalf("finished assistant text should stay gutterless on line 0 and body: %q", doneRows[tSpan.Start:tSpan.End])
	}

	// 6. Narrow width (< 3) does not panic or overflow.
	if _, err := renderTranscriptWithOptions(tr.Snapshot(), 2, "", nil, nil, nil, transcriptRenderOptions{
		runner:               "⠋",
		liveStatus:           "Waiting",
		showStreamingSpinner: true,
	}); err != nil {
		t.Fatalf("narrow render failed: %v", err)
	}
}

func TestRenderTranscriptEmitsTableSubwidgetSpansAndCacheInvalidation(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tr := transcript.New()
	if err := tr.AddUserMessage("user-1", "turn-1", "# not a heading\n| a | b |\n|---|---|\n| 1 | 2 |", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	reasoningMD := "Long reasoning prose that wraps across multiple lines before the table appears here.\n\n| K | V |\n|---|---|\n| a | 1 |\n"
	if err := tr.StartTextRun("reason-1", "turn-1", "gen-1", transcript.KindReasoning); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("reason-1", reasoningMD); err != nil {
		t.Fatal(err)
	}
	assistantMD := "# Summary\n\n| Col1 | Col2 |\n|---|---|\n| x | y |\n"
	if err := tr.StartTextRun("text-1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("text-1", assistantMD); err != nil {
		t.Fatal(err)
	}
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}

	var cache transcriptRenderCache
	rendered, err := renderTranscriptWithCache(tr.Snapshot(), 32, "", nil, nil, &cache)
	if err != nil {
		t.Fatalf("render transcript: %v", err)
	}
	lines := strings.Split(ansi.Strip(rendered.Content), "\n")

	// User message must not emit table subwidgets.
	if _, ok := rendered.ItemRows[TableSubwidgetID("user-1", 0)]; ok {
		t.Fatal("user message should not emit table subwidget span")
	}

	// Reasoning table span must land strictly on the table border lines (after "Thinking:" + wrapped prose).
	rTableID := TableSubwidgetID("reason-1", 0)
	rSpan, ok := rendered.ItemRows[rTableID]
	if !ok {
		t.Fatalf("missing reasoning table span %q in %+v", rTableID, rendered.ItemRows)
	}
	if !strings.Contains(lines[rSpan.Start], "┌") || !strings.Contains(lines[rSpan.End-1], "└") {
		t.Fatalf("reasoning table span rows [%d..%d) did not align with table borders:\n%q", rSpan.Start, rSpan.End, lines[rSpan.Start:rSpan.End])
	}

	// Assistant table span must align with its table borders.
	aTableID := TableSubwidgetID("text-1", 0)
	aSpan, ok := rendered.ItemRows[aTableID]
	if !ok {
		t.Fatalf("missing assistant table span %q", aTableID)
	}
	if !strings.Contains(lines[aSpan.Start], "┌") || !strings.Contains(lines[aSpan.End-1], "└") {
		t.Fatalf("assistant table span rows [%d..%d) did not align with table borders:\n%q", aSpan.Start, aSpan.End, lines[aSpan.Start:aSpan.End])
	}

	// Capturing an overflowing assistant table invalidates only text-1's cache entry, not reason-1's.
	prevReasonKey := cache.items["reason-1"].key
	// Use narrow width 12 so text-1's table overflows horizontally and is capturable.
	_, err = renderTranscriptWithCache(tr.Snapshot(), 12, "", nil, nil, &cache)
	if err != nil {
		t.Fatalf("render narrow transcript: %v", err)
	}
	prevReasonKey = cache.items["reason-1"].key
	renderedCaptured, err := renderTranscriptWithCache(tr.Snapshot(), 12, aTableID, nil, nil, &cache)
	if err != nil {
		t.Fatalf("render transcript with captured table: %v", err)
	}
	if cache.items["reason-1"].key != prevReasonKey {
		t.Fatal("capturing assistant table unexpectedly changed reasoning cache key")
	}
	if cache.items["text-1"].key.capturedTableIndex != 0 {
		t.Fatalf("text-1 capturedTableIndex = %d, want 0", cache.items["text-1"].key.capturedTableIndex)
	}
	wantTealBorder := lipgloss.NewStyle().Foreground(lipgloss.Color("#5EEAD4")).Render("│")
	if !strings.Contains(renderedCaptured.Content, wantTealBorder) {
		t.Fatal("captured overflowing assistant table missing teal highlight")
	}

	// Collapsing reasoning removes its nested table span.
	renderedCollapsed, err := renderTranscriptWithCache(tr.Snapshot(), 32, "", nil, map[string]bool{"reason-1": true}, &cache)
	if err != nil {
		t.Fatalf("render collapsed reasoning: %v", err)
	}
	if _, exists := renderedCollapsed.ItemRows[rTableID]; exists {
		t.Fatal("collapsed reasoning should not emit nested table span")
	}
}

func TestRenderThinkingWidgetStatesFormattingAndLiveTick(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)

	// Compact token & duration formatting.
	if got := formatCompactTokenEstimate(1); got != "~1 token" {
		t.Fatalf("formatCompactTokenEstimate(1) = %q", got)
	}
	if got := formatCompactTokenEstimate(340); got != "~340 tokens" {
		t.Fatalf("formatCompactTokenEstimate(340) = %q", got)
	}
	if got := formatCompactTokenEstimate(1000); got != "~1k tokens" {
		t.Fatalf("formatCompactTokenEstimate(1000) = %q", got)
	}
	if got := formatCompactTokenEstimate(1200); got != "~1.2k tokens" {
		t.Fatalf("formatCompactTokenEstimate(1200) = %q", got)
	}
	if got := formatReasoningDuration(400 * time.Millisecond); got != "<1s" {
		t.Fatalf("formatReasoningDuration(400ms) = %q", got)
	}
	if got := formatReasoningDuration(7 * time.Second); got != "7s" {
		t.Fatalf("formatReasoningDuration(7s) = %q", got)
	}
	if got := formatReasoningDuration(65 * time.Second); got != "1m 5s" {
		t.Fatalf("formatReasoningDuration(65s) = %q", got)
	}

	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tr := transcript.New()
	if err := tr.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := tr.StartTextRunAt("reason-1", "turn-1", "gen-1", transcript.KindReasoning, t0); err != nil {
		t.Fatal(err)
	}
	if err := tr.AppendText("reason-1", strings.Repeat("a", 4800)); err != nil { // 1200 tokens
		t.Fatal(err)
	}

	var cache transcriptRenderCache
	// Active streaming at t0 + 3s: leading spinner, dim metadata, live tick.
	r1, err := renderTranscriptWithOptions(tr.Snapshot(), 60, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠋",
		showStreamingSpinner: true,
		now:                  t0.Add(3 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	lines1 := strings.Split(ansi.Strip(r1.Content), "\n")
	span1 := r1.ItemRows["reason-1"]
	if lines1[span1.Start] != "▎ ⠋ Thinking... (3s, ~1.2k tokens)" {
		t.Fatalf("active row 0 = %q, want %q", lines1[span1.Start], "▎ ⠋ Thinking... (3s, ~1.2k tokens)")
	}
	if lines1[span1.Start+1] != "▎ " {
		t.Fatalf("active blank bar row 1 = %q, want %q", lines1[span1.Start+1], "▎ ")
	}
	if !strings.Contains(r1.Content, "\x1b[38;2;226;232;240mThinking...\x1b[0m\x1b[38;5;245m (3s, ~1.2k tokens)\x1b[0m") {
		t.Fatalf("expected normal title + dim metadata ANSI styling, got:\n%q", r1.Content)
	}

	// Advancing opts.now by 1s busts cache and ticks elapsed duration live.
	r2, err := renderTranscriptWithOptions(tr.Snapshot(), 60, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠋",
		showStreamingSpinner: true,
		now:                  t0.Add(4 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	lines2 := strings.Split(ansi.Strip(r2.Content), "\n")
	if lines2[r2.ItemRows["reason-1"].Start] != "▎ ⠋ Thinking... (4s, ~1.2k tokens)" {
		t.Fatalf("live tick row 0 = %q, want 4s", lines2[r2.ItemRows["reason-1"].Start])
	}

	// FinishReasoningAt flips to "○ Thought (12s, ~1.2k tokens)" and stops spinner.
	if err := tr.FinishReasoningAt("reason-1", t0.Add(12*time.Second)); err != nil {
		t.Fatal(err)
	}
	rDone, err := renderTranscriptWithOptions(tr.Snapshot(), 60, "", nil, nil, &cache, transcriptRenderOptions{
		runner:               "⠋",
		showStreamingSpinner: true,
		now:                  t0.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	linesDone := strings.Split(ansi.Strip(rDone.Content), "\n")
	if linesDone[rDone.ItemRows["reason-1"].Start] != "▎ ○ Thought (12s, ~1.2k tokens)" {
		t.Fatalf("finished row 0 = %q, want %q", linesDone[rDone.ItemRows["reason-1"].Start], "▎ ○ Thought (12s, ~1.2k tokens)")
	}

	// Collapsed finished reasoning shows only single title line (no colon, no chevron, no [collapsed]).
	rCollapsed, err := renderTranscriptWithOptions(tr.Snapshot(), 60, "", nil, map[string]bool{"reason-1": true}, &cache, transcriptRenderOptions{
		now: t0.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	cSpan := rCollapsed.ItemRows["reason-1"]
	cLines := strings.Split(ansi.Strip(rCollapsed.Content), "\n")
	if cSpan.End-cSpan.Start != 1 || cLines[cSpan.Start] != "▎ ○ Thought (12s, ~1.2k tokens)" {
		t.Fatalf("collapsed finished reasoning = %q", cLines[cSpan.Start:cSpan.End])
	}

	// Canceled reasoning shows yellow ● + "Thought (canceled · 12s, ~1.2k tokens)".
	if err := tr.FinishGeneration("turn-1", "gen-1", transcript.StateCanceled); err != nil {
		t.Fatal(err)
	}
	rCanceled, err := renderTranscriptWithOptions(tr.Snapshot(), 60, "", nil, nil, nil, transcriptRenderOptions{now: t0.Add(20 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	canceledLines := strings.Split(ansi.Strip(rCanceled.Content), "\n")
	if canceledLines[rCanceled.ItemRows["reason-1"].Start] != "▎ ○ Thought (canceled · 12s, ~1.2k tokens)" {
		t.Fatalf("canceled row 0 = %q", canceledLines[rCanceled.ItemRows["reason-1"].Start])
	}

	// Legacy restored item without StartedAt omits duration gracefully.
	legacySnap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-old", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-old", TurnID: "turn-old", State: transcript.StateSucceeded}},
		Items: []transcript.Item{{
			ID: "reason-old", TurnID: "turn-old", GenerationID: "gen-old",
			Kind: transcript.KindReasoning, State: transcript.StateSucceeded, Text: "legacy thought",
		}},
	}
	rLegacy, err := renderTranscriptWithOptions(legacySnap, 60, "", nil, nil, nil, transcriptRenderOptions{now: t0})
	if err != nil {
		t.Fatal(err)
	}
	legacyLines := strings.Split(ansi.Strip(rLegacy.Content), "\n")
	if legacyLines[rLegacy.ItemRows["reason-old"].Start] != "▎ ○ Thought (~4 tokens)" {
		t.Fatalf("legacy row 0 = %q, want %q", legacyLines[rLegacy.ItemRows["reason-old"].Start], "▎ ○ Thought (~4 tokens)")
	}
}

func TestRenderTranscriptStandardizedBarsCirclesGapsAndLineFocus(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tr := transcript.New()
	_ = tr.AddUserMessage("u1", "turn-1", "hello", "gpt-5", "openai")
	_ = tr.StartGeneration("turn-1", "gen-1")
	_ = tr.StartTool("t1", "turn-1", "gen-1", "c1", "read_file", `{"path":"a.go"}`, "Read a very long file name that must truncate to one line when collapsed")
	_ = tr.FinishTool("t1", "ok", "", transcript.StateSucceeded)
	_ = tr.StartTool("t2", "turn-1", "gen-1", "c2", "write_file", `{"path":"b.go"}`, "Write b.go")
	_ = tr.FinishTool("t2", "", "denied", transcript.StateFailed)
	_ = tr.StartTextRun("a1", "turn-1", "gen-1", transcript.KindAssistantText)
	_ = tr.AppendText("a1", "line one\nline two")
	_ = tr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded)
	_ = tr.AddNotice("n1", "turn-1", "Done")

	rendered, err := renderTranscriptWithOptions(tr.Snapshot(), 36, "", nil, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		focusedRow: 9, // t2 or a1
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(rendered.Content, "\n")
	// 1. Collapsed tools t1 and t2 are strictly 1 line each with 0 blank rows between them.
	t1Span := rendered.ItemRows["t1"]
	t2Span := rendered.ItemRows["t2"]
	if t1Span.End-t1Span.Start != 1 || t2Span.End-t2Span.Start != 1 {
		t.Fatalf("collapsed tools must be strictly 1 line: t1=%+v t2=%+v", t1Span, t2Span)
	}
	if t2Span.Start != t1Span.End {
		t.Fatalf("expected 0 blank rows between consecutive collapsed tools: t1=%+v t2=%+v", t1Span, t2Span)
	}
	// 2. Expanded user message u1 has 1 blank row after it (no vertical bar) before t1.
	u1Span := rendered.ItemRows["u1"]
	if t1Span.Start != u1Span.End+1 || lines[u1Span.End] != "" {
		t.Fatalf("expected 1 blank gap row between expanded u1 and collapsed t1: u1=%+v t1=%+v gap=%q", u1Span, t1Span, lines[u1Span.End])
	}
	// 3. Expanded assistant text a1 has 1 blank row before it and 1 blank row after it.
	a1Span := rendered.ItemRows["a1"]
	n1Span := rendered.ItemRows["n1"]
	if a1Span.Start != t2Span.End+1 || lines[t2Span.End] != "" {
		t.Fatalf("expected 1 blank gap row before expanded a1: t2=%+v a1=%+v", t2Span, a1Span)
	}
	if n1Span.Start != a1Span.End+1 || lines[a1Span.End] != "" {
		t.Fatalf("expected 1 blank gap row after expanded a1: a1=%+v n1=%+v", a1Span, n1Span)
	}
	// 4. RowOwners length matches rendered lines and marks gap rows as "".
	if len(rendered.RowOwners) != len(lines) {
		t.Fatalf("RowOwners len %d != lines len %d", len(rendered.RowOwners), len(lines))
	}
	if rendered.RowOwners[u1Span.End] != "" || rendered.RowOwners[t2Span.End] != "" || rendered.RowOwners[a1Span.End] != "" {
		t.Fatalf("gap rows must have empty owner")
	}
	// 5. Focusing a line of KindAssistantText renders teal ▌ only on that line.
	focusedRender, err := renderTranscriptWithOptions(tr.Snapshot(), 36, "", nil, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		focusedRow: a1Span.Start + 1,
		showFocus:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fLines := strings.Split(focusedRender.Content, "\n")
	if !strings.HasPrefix(fLines[a1Span.Start], "  ") || strings.Contains(fLines[a1Span.Start], "▎") {
		t.Fatalf("unfocused assistant line 0 should have no leading bar: %q", fLines[a1Span.Start])
	}
	wantFocusBar := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorAssistant)).Render("▌") + " "
	if !strings.HasPrefix(fLines[a1Span.Start+1], wantFocusBar) {
		t.Fatalf("focused assistant line 1 lacks teal ▌: %q", fLines[a1Span.Start+1])
	}
}

func TestCollapsedAssistantSaySubagentSetupTableAndSpawnSubagentWidget(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(3 * time.Second)

	// 1. Collapsed KindAssistantText shows "Said (<duration>, <compact tokens>): <truncated text>…" when done
	//    and "Saying (<duration>, <compact tokens>): <truncated text>…" with spinner while streaming.
	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{
				ID: "say-1", TurnID: "turn-1", GenerationID: "gen-1",
				Kind: transcript.KindAssistantText, State: transcript.StateSucceeded,
				Text:      "Here is the detailed analysis of all modules across the codebase with extra words",
				StartedAt: &t0, FinishedAt: &t1,
			},
			{
				ID: "say-legacy", TurnID: "turn-1", GenerationID: "gen-1",
				Kind: transcript.KindAssistantText, State: transcript.StateSucceeded,
				Text: "Legacy response without timestamps",
			},
			{
				ID: "setup-1", TurnID: "turn-1",
				Kind: transcript.KindSubagentSetup, State: transcript.StateSucceeded,
				SubagentSetup: &transcript.SubagentSetupInfo{
					SessionID:   "sub-99",
					ProfileName: "researcher",
					Prompt:      "Inspect all HTTP handlers and summarize auth boundaries",
					ModelID:     "gpt-5",
				},
			},
			{
				ID: "spawn-1", TurnID: "turn-1", GenerationID: "gen-1",
				Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "call-spawn-1",
					Name:      "spawn_subagent",
					Intent:    "Spawn researcher subagent",
					Arguments: `{"agent":"researcher","description":"Audit auth","prompt":"Inspect auth"}`,
					Result:    `{"subagent_id":"sub-99","status":"succeeded","output":"All auth checks passed cleanly across every handler in pkg/hub and pkg/api."}`,
				},
			},
		},
	}

	rendered, err := renderTranscriptWithOptions(snap, 48, "spawn-1", map[string]bool{"spawn-1": true}, map[string]bool{"say-1": true, "say-legacy": true, "setup-1": true}, nil, transcriptRenderOptions{
		runner: "⠋",
		now:    t1,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(rendered.Content, "\n")

	// Collapsed assistant text say-1: 1 line, leading ▎ bar, ● Said (3s, ~21 tokens): ...…
	say1Span := rendered.ItemRows["say-1"]
	if say1Span.End-say1Span.Start != 1 {
		t.Fatalf("collapsed assistant text must be 1 line, got %+v", say1Span)
	}
	wantSayEdge := lipgloss.NewStyle().Foreground(lipgloss.Color(widgetColorAssistant)).Render("▎") + " "
	if !strings.HasPrefix(lines[say1Span.Start], wantSayEdge) {
		t.Fatalf("collapsed assistant text lacks leading ▎ edge: %q", lines[say1Span.Start])
	}
	say1Line := ansi.Strip(lines[say1Span.Start])
	if !strings.Contains(say1Line, "● Said (3s, ~") || !strings.HasSuffix(say1Line, "…") {
		t.Fatalf("collapsed assistant text mismatch: %q", say1Line)
	}

	// Streaming collapsed assistant text shows spinner + "Saying (...)".
	streamingSnap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-s", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{ID: "gen-s", TurnID: "turn-s", State: transcript.StateRunning}},
		Items: []transcript.Item{
			{
				ID: "saying-1", TurnID: "turn-s", GenerationID: "gen-s",
				Kind: transcript.KindAssistantText, State: transcript.StateStreaming,
				Text: "Streaming partial response tokens", StartedAt: &t0,
			},
		},
	}
	streamingRendered, err := renderTranscriptWithOptions(streamingSnap, 60, "", nil, map[string]bool{"saying-1": true}, nil, transcriptRenderOptions{
		runner: "⠋",
		now:    t1,
	})
	if err != nil {
		t.Fatal(err)
	}
	sayingLine := ansi.Strip(strings.Split(streamingRendered.Content, "\n")[streamingRendered.ItemRows["saying-1"].Start])
	if !strings.Contains(sayingLine, "⠋ Saying (3s, ~") {
		t.Fatalf("streaming collapsed assistant text mismatch: %q", sayingLine)
	}

	// Unfocused expanded assistant text remains gutterless on Line 0 and body lines.
	expandedSay, err := renderTranscriptWithOptions(snap, 48, "", nil, nil, nil, transcriptRenderOptions{
		runner: "⠋",
		now:    t1,
	})
	if err != nil {
		t.Fatal(err)
	}
	expLines := strings.Split(expandedSay.Content, "\n")
	expSaySpan := expandedSay.ItemRows["say-1"]
	for r := expSaySpan.Start; r < expSaySpan.End; r++ {
		if !strings.HasPrefix(ansi.Strip(expLines[r]), "  ") || strings.Contains(ansi.Strip(expLines[r]), "▎") {
			t.Fatalf("unfocused expanded assistant text row %d should stay gutterless: %q", r, expLines[r])
		}
	}

	// Legacy collapsed assistant text omits duration cleanly.
	sayLegacyLine := ansi.Strip(lines[rendered.ItemRows["say-legacy"].Start])
	if !strings.Contains(sayLegacyLine, "● Said (~") || strings.Contains(sayLegacyLine, "0s") {
		t.Fatalf("legacy collapsed assistant text mismatch: %q", sayLegacyLine)
	}

	// Collapsed subagent setup: #E2E8F0 bar + "● Subagent <truncated prompt>…"
	setupRow := lines[rendered.ItemRows["setup-1"].Start]
	wantSetupEdge := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0")).Render("▎") + " "
	if !strings.HasPrefix(setupRow, wantSetupEdge) {
		t.Fatalf("collapsed subagent setup lacks #E2E8F0 edge: %q", setupRow)
	}
	if stripped := ansi.Strip(setupRow); !strings.Contains(stripped, "● Subagent Inspect all HTTP") || !strings.HasSuffix(stripped, "…") {
		t.Fatalf("collapsed subagent setup mismatch: %q", stripped)
	}

	// Expanded spawn_subagent: title + [Open Session] button bar + empty bar line + label-content sections with collapsible PROMPT & RESULT.
	spawnSpan := rendered.ItemRows["spawn-1"]
	spawnBlock := ansi.Strip(strings.Join(lines[spawnSpan.Start:spawnSpan.End], "\n"))
	for _, want := range []string{"Spawn researcher subagent", " Open Session ", "▎ \n", "Session ID", "sub-99", "Prompt  Inspect auth", "Result  All auth checks", "…"} {
		if !strings.Contains(spawnBlock, want) {
			t.Fatalf("expanded spawn_subagent missing %q:\n%s", want, spawnBlock)
		}
	}
	if strings.Contains(spawnBlock, "┌") || strings.Contains(spawnBlock, "└") {
		t.Fatalf("expanded spawn_subagent should not use ASCII box borders:\n%s", spawnBlock)
	}
	// Collapsed PROMPT and RESULT sit on consecutive rows (0 blank rows between them).
	promptSubID := SubfieldSubwidgetID("spawn-1", "prompt")
	resultSubID := SubfieldSubwidgetID("spawn-1", "result")
	pSpan, okP := rendered.ItemRows[promptSubID]
	rSpan, okR := rendered.ItemRows[resultSubID]
	if !okP || !okR || pSpan.End-pSpan.Start != 1 || rSpan.End-rSpan.Start != 1 || rSpan.Start != pSpan.End {
		t.Fatalf("collapsed PROMPT/RESULT spans invalid: prompt=%+v (ok=%v) result=%+v (ok=%v)", pSpan, okP, rSpan, okR)
	}
	// Expanding RESULT invalidates cache and renders full untruncated content with a gap before it.
	var cache transcriptRenderCache
	_, _ = renderTranscriptWithOptions(snap, 48, "spawn-1", map[string]bool{"spawn-1": true}, map[string]bool{"say-1": true, "say-legacy": true, "setup-1": true}, &cache, transcriptRenderOptions{runner: "⠋", now: t1})
	expResRendered, err := renderTranscriptWithOptions(snap, 48, "spawn-1", map[string]bool{"spawn-1": true, resultSubID: true}, map[string]bool{"say-1": true, "say-legacy": true, "setup-1": true}, &cache, transcriptRenderOptions{runner: "⠋", now: t1})
	if err != nil {
		t.Fatal(err)
	}
	expResLines := strings.Split(expResRendered.Content, "\n")
	expRSpan := expResRendered.ItemRows[resultSubID]
	if expRSpan.End-expRSpan.Start < 3 {
		t.Fatalf("expanded RESULT should span label + wrapped content rows, got %+v", expRSpan)
	}
	expRBlock := ansi.Strip(strings.Join(expResLines[expRSpan.Start:expRSpan.End], "\n"))
	if !strings.Contains(expRBlock, "pkg/hub and pkg/api.") {
		t.Fatalf("expanded RESULT missing full untruncated content:\n%s", expRBlock)
	}
	foundOpenHit := false
	for _, h := range rendered.HitRegions {
		if h.ItemID == "spawn-1" && h.Action == "open_subagent:sub-99" && h.Row == spawnSpan.Start+1 {
			foundOpenHit = true
			break
		}
	}
	if !foundOpenHit {
		t.Fatalf("missing open_subagent:sub-99 hit region on button bar row %d: %+v", spawnSpan.Start+1, rendered.HitRegions)
	}

	// Running spawn_subagent (empty Tool.Result) resolves live subagent info and renders [Open Session] button bar.
	runningSnap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-r", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{ID: "gen-r", TurnID: "turn-r", State: transcript.StateRunning}},
		Items: []transcript.Item{
			{
				ID: "spawn-running", TurnID: "turn-r", GenerationID: "gen-r",
				Kind: transcript.KindToolInvocation, State: transcript.StateRunning,
				Tool: &transcript.ToolInvocation{
					CallID:    "call-run-1",
					Name:      "spawn_subagent",
					Intent:    "Spawn running subagent",
					Arguments: `{"agent":"researcher","description":"Inspect auth","prompt":"Inspect auth flow"}`,
				},
			},
		},
	}
	runningRendered, err := renderTranscriptWithOptions(runningSnap, 64, "spawn-running", map[string]bool{"spawn-running": true}, nil, nil, transcriptRenderOptions{
		runner: "⠋",
		subagentInfos: map[string]SubagentWidgetInfo{
			"sub-live-42": {
				SubagentID: "sub-live-42",
				Status:     "running",
				Setup: &transcript.SubagentSetupInfo{
					SessionID:       "sub-live-42",
					ProfileName:     "researcher",
					TaskDescription: "Inspect auth",
					Prompt:          "Inspect auth flow",
					ModelID:         "claude-sonnet",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runSpan := runningRendered.ItemRows["spawn-running"]
	runLines := strings.Split(runningRendered.Content, "\n")
	runBlock := ansi.Strip(strings.Join(runLines[runSpan.Start:runSpan.End], "\n"))
	for _, want := range []string{" Open Session ", "sub-live-42", "claude-sonnet", "(running…)"} {
		if !strings.Contains(runBlock, want) {
			t.Fatalf("running spawn_subagent missing %q:\n%s", want, runBlock)
		}
	}
	foundRunningHit := false
	for _, h := range runningRendered.HitRegions {
		if h.ItemID == "spawn-running" && h.Action == "open_subagent:sub-live-42" && h.Row == runSpan.Start+1 {
			foundRunningHit = true
			break
		}
	}
	if !foundRunningHit {
		t.Fatalf("missing open_subagent:sub-live-42 hit region for running spawn_subagent: %+v", runningRendered.HitRegions)
	}
}

func TestSelectedWidgetGutterRail(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	now := time.Date(2026, 12, 7, 12, 0, 10, 0, time.UTC)
	started := now.Add(-2 * time.Second)
	finished := now

	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{
				ID:     "user-1",
				TurnID: "turn-1",
				Kind:   transcript.KindUserMessage,
				State:  transcript.StateSucceeded,
				Text:   "First line of user prompt\nSecond line of user prompt",
			},
			{
				ID:           "reason-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindReasoning,
				State:        transcript.StateSucceeded,
				Text:         "Thinking line one\nThinking line two",
				StartedAt:    &started,
				FinishedAt:   &finished,
			},
			{
				ID:           "text-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindAssistantText,
				State:        transcript.StateSucceeded,
				Text:         "Intro line\n\n| ColA | ColB |\n|---|---|\n| 1 | 2 |\n\nOutro line",
				StartedAt:    &started,
				FinishedAt:   &finished,
			},
			{
				ID:     "setup-1",
				TurnID: "turn-1",
				Kind:   transcript.KindSubagentSetup,
				State:  transcript.StateSucceeded,
				SubagentSetup: &transcript.SubagentSetupInfo{
					SessionID:   "sub-1",
					ProfileName: "researcher",
					Prompt:      "Detailed prompt line one\nDetailed prompt line two",
				},
			},
			{
				ID:           "tool-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindToolInvocation,
				State:        transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "c1",
					Name:      "read_file",
					Arguments: `{"path":"a.go"}`,
					Result:    "alpha\nbeta",
				},
			},
			{
				ID:           "tool-2",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindToolInvocation,
				State:        transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "c2",
					Name:      "read_file",
					Arguments: `{"path":"b.go"}`,
					Result:    "gamma\ndelta",
				},
			},
		},
	}

	promptSubID := SubfieldSubwidgetID("setup-1", "prompt")
	tableSubID := TableSubwidgetID("text-1", 0)
	groupID := toolGroupID("tool-1")
	expanded := map[string]bool{
		promptSubID: true,
		groupID:     true,
		"tool-1":    true,
		"tool-2":    true,
	}

	// Baseline render (unselected, unfocused) to inspect row spans.
	base, err := renderTranscriptWithOptions(snap, 64, "", expanded, nil, nil, transcriptRenderOptions{now: now, groupTools: true})
	if err != nil {
		t.Fatal(err)
	}
	baseLines := strings.Split(ansi.Strip(base.Content), "\n")

	// 1. Standalone KindReasoning: unfocused (▎) vs focused line (▌).
	rSpan := base.ItemRows["reason-1"]
	if !strings.HasPrefix(baseLines[rSpan.Start], "▎ ") {
		t.Fatalf("unfocused reasoning row = %q, want ▎ prefix", baseLines[rSpan.Start])
	}
	rFocusOnly, err := renderTranscriptWithOptions(snap, 64, "", expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: rSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	rfLines := strings.Split(ansi.Strip(rFocusOnly.Content), "\n")
	if !strings.HasPrefix(rfLines[rSpan.Start], "▌ ") || !strings.HasPrefix(rfLines[rSpan.Start+1], "▎ ") {
		t.Fatalf("focused reasoning rows = %q / %q, want ▌ then ▎", rfLines[rSpan.Start], rfLines[rSpan.Start+1])
	}

	// 2. Expanded KindAssistantText: gutterless when unfocused, ▌ on focused line only.
	aSpan := base.ItemRows["text-1"]
	if !strings.HasPrefix(baseLines[aSpan.Start], "  ") {
		t.Fatalf("unfocused assistant line 0 = %q, want blank gutter", baseLines[aSpan.Start])
	}
	if !strings.HasPrefix(baseLines[aSpan.End-1], "  ") {
		t.Fatalf("unfocused assistant body row = %q, want blank gutter", baseLines[aSpan.End-1])
	}
	aFocused, err := renderTranscriptWithOptions(snap, 64, "", expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: aSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	afLines := strings.Split(ansi.Strip(aFocused.Content), "\n")
	if !strings.HasPrefix(afLines[aSpan.Start], "▌ ") {
		t.Fatalf("focused assistant row = %q, want ▌ prefix", afLines[aSpan.Start])
	}
	if !strings.HasPrefix(afLines[aSpan.End-1], "  ") {
		t.Fatalf("unfocused assistant row = %q, want blank gutter", afLines[aSpan.End-1])
	}

	// 2b. Overflowing Inline Markdown Table focused vs captured inside expanded KindAssistantText.
	narrowBase, err := renderTranscriptWithOptions(snap, 14, "", expanded, nil, nil, transcriptRenderOptions{now: now})
	if err != nil {
		t.Fatal(err)
	}
	if !narrowBase.CapturableItems[tableSubID] {
		t.Fatalf("expected overflowing table %q to be marked capturable at width 14", tableSubID)
	}
	tSpan := narrowBase.ItemRows[tableSubID]
	tFocused, err := renderTranscriptWithOptions(snap, 14, "", expanded, nil, nil, transcriptRenderOptions{
		now:            now,
		showFocus:      true,
		focusedRow:     tSpan.Start,
		focusedTableID: tableSubID,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantFocusedBorder := lipgloss.NewStyle().Foreground(lipgloss.Color(transcriptTableFocusedBorderColor)).Render("│")
	if !strings.Contains(tFocused.Content, wantFocusedBorder) {
		t.Fatal("focused overflowing table missing focused border cue")
	}
	tCaptured, err := renderTranscriptWithOptions(snap, 14, tableSubID, expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: tSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	tsLines := strings.Split(ansi.Strip(tCaptured.Content), "\n")
	tsTableSpan := tCaptured.ItemRows[tableSubID]
	tsTextSpan := tCaptured.ItemRows["text-1"]
	if !strings.HasPrefix(tsLines[tsTextSpan.Start], "  ") {
		t.Fatalf("non-table assistant line 0 while table captured = %q, want blank gutter", tsLines[tsTextSpan.Start])
	}
	if !strings.HasPrefix(tsLines[tsTableSpan.Start], "█ ") || !strings.HasPrefix(tsLines[tsTableSpan.Start+1], "█ ") {
		t.Fatalf("captured table rows = %q / %q, want █ prefix on all captured table rows", tsLines[tsTableSpan.Start], tsLines[tsTableSpan.Start+1])
	}

	// 3. KindUserMessage: ▎ unfocused, ▌ on focused row only.
	uSpan := base.ItemRows["user-1"]
	if !strings.HasPrefix(baseLines[uSpan.Start], "▎") {
		t.Fatalf("unfocused user row = %q, want ▎ prefix", baseLines[uSpan.Start])
	}
	uFocused, err := renderTranscriptWithOptions(snap, 64, "", expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: uSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	ufLines := strings.Split(ansi.Strip(uFocused.Content), "\n")
	if !strings.HasPrefix(ufLines[uSpan.Start], "▌") {
		t.Fatalf("focused user row = %q, want ▌ prefix", ufLines[uSpan.Start])
	}
	for row := uSpan.Start + 1; row < uSpan.End; row++ {
		if !strings.HasPrefix(ufLines[row], "▎") {
			t.Fatalf("unfocused user row %d = %q, want ▎ prefix", row, ufLines[row])
		}
	}

	// 4. Nested focus: tool group child & collapsible subfield highlight only their focused row.
	t2Span := base.ItemRows["tool-2"]
	gSpan := base.ItemRows[groupID]
	t1Span := base.ItemRows["tool-1"]
	childFocused, err := renderTranscriptWithOptions(snap, 64, "", expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		groupTools: true,
		showFocus:  true,
		focusedRow: t2Span.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfLines := strings.Split(ansi.Strip(childFocused.Content), "\n")
	if !strings.HasPrefix(cfLines[gSpan.Start], "▎ ") || !strings.HasPrefix(cfLines[t1Span.Start], "▎ ") {
		t.Fatalf("unfocused group header/sibling should stay ▎, got %q / %q", cfLines[gSpan.Start], cfLines[t1Span.Start])
	}
	if !strings.HasPrefix(cfLines[t2Span.Start], "▌ ") || !strings.HasPrefix(cfLines[t2Span.Start+1], "▎ ") {
		t.Fatalf("focused child tool rows = %q / %q, want ▌ then ▎", cfLines[t2Span.Start], cfLines[t2Span.Start+1])
	}

	pSpan := base.ItemRows[promptSubID]
	sSpan := base.ItemRows["setup-1"]
	subFocused, err := renderTranscriptWithOptions(snap, 64, "", expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		groupTools: true,
		showFocus:  true,
		focusedRow: pSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	sfLines := strings.Split(ansi.Strip(subFocused.Content), "\n")
	if !strings.HasPrefix(sfLines[sSpan.Start], "▎ ") {
		t.Fatalf("parent setup row outside focused subfield = %q, want ▎ prefix", sfLines[sSpan.Start])
	}
	if !strings.HasPrefix(sfLines[pSpan.Start], "▎▌ ") || !strings.HasPrefix(sfLines[pSpan.Start+1], "▎▎ ") {
		t.Fatalf("focused Prompt subfield rows = %q / %q, want ▎▌ then ▎▎", sfLines[pSpan.Start], sfLines[pSpan.Start+1])
	}

	// 5. ASCII profile renders no Unicode block glyphs.
	lipgloss.SetColorProfile(termenv.Ascii)
	asciiRendered, err := renderTranscriptWithOptions(snap, 18, tableSubID, expanded, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: tSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(asciiRendered.Content, "▎▌█") {
		t.Fatalf("ASCII render should not contain Unicode block rail glyphs:\n%s", asciiRendered.Content)
	}
}

func TestActionBarButtonsAndTightNestedSubfieldGutter(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{
				ID:           "bash-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindToolInvocation,
				State:        transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "c-bash",
					Name:      "bash",
					Arguments: `{"command":"echo ok"}`,
					Result:    `{"exit_code":0,"stdout":"ok\n"}`,
				},
			},
			{
				ID:           "spawn-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindToolInvocation,
				State:        transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "c-spawn",
					Name:      "spawn_subagent",
					Arguments: `{"agent":"researcher","description":"Audit","prompt":"Inspect auth flow in detail across packages"}`,
					Result:    `{"subagent_id":"sub-77","output":"All auth checks passed across all packages."}`,
				},
			},
		},
	}

	expanded := map[string]bool{"bash-1": true, "spawn-1": true}
	bashState := map[string]*InlineBashState{
		"bash-1": {Filter: BashStreamFilterMixed, AutoFollow: true, FocusedChip: 1}, // Stdout focused, Mixed & Follow active
	}
	var cache transcriptRenderCache

	// 1. Unselected, cursor NOT on action bar -> buttons dimmed, no [] brackets.
	dimmed, err := renderTranscriptWithOptions(snap, 72, "", expanded, nil, &cache, transcriptRenderOptions{
		inlineBash: bashState,
		showFocus:  true,
		focusedRow: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	dimLines := strings.Split(dimmed.Content, "\n")
	bashBarRow := dimmed.TitleRows["bash-1"] + 1
	spawnBarRow := dimmed.TitleRows["spawn-1"] + 1

	bashDimRaw := dimLines[bashBarRow]
	bashDimPlain := ansi.Strip(bashDimRaw)
	if strings.Contains(bashDimPlain, "[Mixed]") || strings.Contains(bashDimPlain, "[Stdout]") {
		t.Fatalf("color bash action bar should not use [] brackets: %q", bashDimPlain)
	}
	if !strings.Contains(bashDimPlain, " ● Mixed ") || !strings.Contains(bashDimPlain, " Stdout ") {
		t.Fatalf("bash action bar missing padded labels / active dot: %q", bashDimPlain)
	}
	wantDimActive := lipgloss.NewStyle().Foreground(lipgloss.Color("#3F7A5A")).Background(lipgloss.Color("#15241F")).Render(" ● Mixed ")
	wantDimNormal := lipgloss.NewStyle().Foreground(lipgloss.Color("#64748B")).Background(lipgloss.Color("#1E222A")).Render(" Stdout ")
	if !strings.Contains(bashDimRaw, wantDimActive) || !strings.Contains(bashDimRaw, wantDimNormal) {
		t.Fatalf("expected dimmed bash buttons (#15241F / #1E222A), got: %q", bashDimRaw)
	}

	// 2. Unselected, cursor ON bash action bar -> undimmed, focused Stdout gets #5EEAD4, active Mixed gets #16352B.
	bashLit, err := renderTranscriptWithOptions(snap, 72, "", expanded, nil, &cache, transcriptRenderOptions{
		inlineBash: bashState,
		showFocus:  true,
		focusedRow: bashBarRow,
	})
	if err != nil {
		t.Fatal(err)
	}
	bashLitRaw := strings.Split(bashLit.Content, "\n")[bashBarRow]
	wantFocused := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0F172A")).Background(lipgloss.Color("#5EEAD4")).Render(" Stdout ")
	wantActive := lipgloss.NewStyle().Foreground(lipgloss.Color("#4ADE80")).Background(lipgloss.Color("#16352B")).Render(" ● Mixed ")
	if !strings.Contains(bashLitRaw, wantFocused) || !strings.Contains(bashLitRaw, wantActive) {
		t.Fatalf("expected focused teal (#5EEAD4) + active green (#16352B) on focused bash bar, got: %q", bashLitRaw)
	}

	// 3. Unselected, cursor ON spawn_subagent Open Session bar -> undimmed teal focus (#5EEAD4).
	spawnLit, err := renderTranscriptWithOptions(snap, 72, "", expanded, nil, &cache, transcriptRenderOptions{
		inlineBash: bashState,
		showFocus:  true,
		focusedRow: spawnBarRow,
	})
	if err != nil {
		t.Fatal(err)
	}
	spawnLitRaw := strings.Split(spawnLit.Content, "\n")[spawnBarRow]
	wantOpenFocused := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#0F172A")).Background(lipgloss.Color("#5EEAD4")).Render(" Open Session ")
	if !strings.Contains(spawnLitRaw, wantOpenFocused) {
		t.Fatalf("expected focused Open Session button (#5EEAD4) even when unselected, got: %q", spawnLitRaw)
	}

	// 4. Tight nested gutter on collapsed & unfocused Prompt: col 0 has bg #64748B (100;116;139), col 1 has ▎ in #64748B, no space between bars.
	promptID := SubfieldSubwidgetID("spawn-1", "prompt")
	pRow := dimmed.ItemRows[promptID].Start
	pCollapsedRaw := dimLines[pRow]
	pCollapsedPlain := ansi.Strip(pCollapsedRaw)
	if !strings.HasPrefix(pCollapsedPlain, "▎▎ Prompt  ") {
		t.Fatalf("collapsed unfocused Prompt tight gutter = %q, want ▎▎ Prompt  ...", pCollapsedPlain)
	}
	if !strings.Contains(pCollapsedRaw, "48;2;100;116;139") {
		t.Fatalf("collapsed unfocused Prompt missing #64748B bridge bg: %q", pCollapsedRaw)
	}

	// 5. Focused (still collapsed) Prompt: bridge bg upgrades to parentColor #60A5FA (96;165;250), inner glyph upgrades to ▌.
	pFocused, err := renderTranscriptWithOptions(snap, 72, "", expanded, nil, &cache, transcriptRenderOptions{
		inlineBash: bashState,
		showFocus:  true,
		focusedRow: pRow,
	})
	if err != nil {
		t.Fatal(err)
	}
	pFocusedRaw := strings.Split(pFocused.Content, "\n")[pRow]
	if !strings.HasPrefix(ansi.Strip(pFocusedRaw), "▎▌ Prompt  ") {
		t.Fatalf("focused collapsed Prompt tight gutter = %q, want ▎▌ Prompt  ...", ansi.Strip(pFocusedRaw))
	}
	if !strings.Contains(pFocusedRaw, "48;2;96;165;250") {
		t.Fatalf("focused Prompt missing parentColor (#60A5FA) bridge bg: %q", pFocusedRaw)
	}

	// 6. Expanded & unfocused Prompt: Line 0 has bright parentColor bridge bg (#60A5FA), body rows use dimmed bridge bg (#2E4D78), inner glyph is ▎, no line overflows width 72.
	expandedWithPrompt := map[string]bool{"bash-1": true, "spawn-1": true, promptID: true}
	pExpanded, err := renderTranscriptWithOptions(snap, 72, "", expandedWithPrompt, nil, &cache, transcriptRenderOptions{
		inlineBash: bashState,
		showFocus:  true,
		focusedRow: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	pExpLines := strings.Split(pExpanded.Content, "\n")
	pExpSpan := pExpanded.ItemRows[promptID]
	for r := pExpSpan.Start; r < pExpSpan.End; r++ {
		if !strings.HasPrefix(ansi.Strip(pExpLines[r]), "▎▎ ") {
			t.Fatalf("expanded unfocused Prompt row %d = %q, want ▎▎ prefix", r, ansi.Strip(pExpLines[r]))
		}
		wantBridge := "48;2;46;77;120"
		if r == pExpSpan.Start {
			wantBridge = "48;2;96;165;250"
		}
		if !strings.Contains(pExpLines[r], wantBridge) {
			t.Fatalf("expanded unfocused Prompt row %d missing expected bridge bg %s: %q", r, wantBridge, pExpLines[r])
		}
		if w := ansi.StringWidth(pExpLines[r]); w > 72 {
			t.Fatalf("expanded Prompt row %d width = %d, exceeds 72", r, w)
		}
	}

	// 7. ASCII profile fallback: [Open Session] and [Mixed] brackets, no Unicode rail glyphs.
	lipgloss.SetColorProfile(termenv.Ascii)
	asciiRendered, err := renderTranscriptWithOptions(snap, 72, "", expandedWithPrompt, nil, nil, transcriptRenderOptions{
		inlineBash: bashState,
		showFocus:  true,
		focusedRow: spawnBarRow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asciiRendered.Content, "[Open Session]") || !strings.Contains(asciiRendered.Content, "[Mixed]") {
		t.Fatalf("ASCII render should fall back to [Label] buttons:\n%s", asciiRendered.Content)
	}
	if strings.ContainsAny(asciiRendered.Content, "▎▌█") {
		t.Fatalf("ASCII render should not contain Unicode block rail glyphs:\n%s", asciiRendered.Content)
	}
}

func TestRenderTurnEndTimestampFocusAndMainBuffer(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	now := time.Date(2026, 12, 19, 15, 30, 0, 0, time.Local)
	finishedAt := time.Date(2026, 12, 19, 15, 25, 0, 0, time.Local)
	wantLabel := FormatPromptTimeLabel(finishedAt, now)

	snap := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns: []transcript.Turn{
			{ID: "turn-done", State: transcript.StateSucceeded, FinishedAt: &finishedAt},
			{ID: "turn-live", State: transcript.StateRunning},
		},
		Generations: []transcript.Generation{
			{ID: "gen-done", TurnID: "turn-done", State: transcript.StateSucceeded},
			{ID: "gen-live", TurnID: "turn-live", State: transcript.StateRunning},
		},
		Items: []transcript.Item{
			{ID: "u-done", TurnID: "turn-done", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "finished question"},
			{ID: "a-done", TurnID: "turn-done", GenerationID: "gen-done", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "finished answer"},
			{ID: "u-live", TurnID: "turn-live", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "running question"},
			{ID: "a-live", TurnID: "turn-live", GenerationID: "gen-live", Kind: transcript.KindAssistantText, State: transcript.StateStreaming, Text: "streaming answer"},
		},
	}

	const width = 60
	rendered, err := renderTranscriptWithOptions(snap, width, "", nil, nil, nil, transcriptRenderOptions{now: now})
	if err != nil {
		t.Fatal(err)
	}
	rawLines := strings.Split(rendered.Content, "\n")
	plainLines := strings.Split(ansi.Strip(rendered.Content), "\n")
	if len(rendered.RowOwners) != len(plainLines) {
		t.Fatalf("RowOwners len %d != rendered lines len %d", len(rendered.RowOwners), len(plainLines))
	}
	doneSpan := rendered.ItemRows["a-done"]
	tsRow := doneSpan.End
	if tsRow >= len(plainLines) {
		t.Fatalf("expected turn-end timestamp row at %d, only %d lines", tsRow, len(plainLines))
	}
	if strings.TrimSpace(plainLines[tsRow]) != wantLabel {
		t.Fatalf("turn-end timestamp row = %q, want %q", plainLines[tsRow], wantLabel)
	}
	if ansi.StringWidth(plainLines[tsRow]) != width || !strings.HasPrefix(plainLines[tsRow], " ") {
		t.Fatalf("turn-end timestamp row not right-aligned to width %d: %q (width=%d)", width, plainLines[tsRow], ansi.StringWidth(plainLines[tsRow]))
	}
	if rendered.RowOwners[tsRow] != "" {
		t.Fatalf("turn-end timestamp RowOwners[%d] = %q, want empty", tsRow, rendered.RowOwners[tsRow])
	}
	// Grey color #4B5563 -> 75;85;99 in TrueColor.
	if !strings.Contains(rawLines[tsRow], "38;2;75;85;99") {
		t.Fatalf("turn-end timestamp missing grey #4B5563 styling: %q", rawLines[tsRow])
	}
	// Running turn must NOT emit a turn-end timestamp.
	liveSpan := rendered.ItemRows["a-live"]
	if liveSpan.End != len(plainLines) {
		t.Fatalf("running turn emitted extra trailing rows after %d: %q", liveSpan.End, plainLines[liveSpan.End:])
	}

	// Main Buffer partitioning emits FrozenScrollbackBlock keyed "turn-end:turn-done" once and none for turn-live.
	finalized, activeTail := PartitionTranscriptForMainBuffer(snap, width, true, false, nil, nil, "", now)
	var foundTurnEnd *FrozenScrollbackBlock
	for i := range finalized {
		if finalized[i].Key == "turn-end:turn-done" {
			foundTurnEnd = &finalized[i]
		}
		if finalized[i].Key == "turn-end:turn-live" {
			t.Fatal("running turn-live must not emit a finalized turn-end block")
		}
	}
	if foundTurnEnd == nil {
		t.Fatalf("missing turn-end:turn-done block in finalized scrollback: %+v", finalized)
	}
	plainFrozen := ansi.Strip(foundTurnEnd.Content)
	if strings.TrimSpace(plainFrozen) != wantLabel || ansi.StringWidth(plainFrozen) != width {
		t.Fatalf("frozen turn-end block = %q (width=%d), want right-aligned %q at width %d", plainFrozen, ansi.StringWidth(plainFrozen), wantLabel, width)
	}
	if strings.Contains(ansi.Strip(activeTail), wantLabel) {
		t.Fatalf("active tail should not contain finished turn-end timestamp: %q", ansi.Strip(activeTail))
	}
}

func TestOptionALine0HandlesAndFocusTint(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{
				ID:     "user-1",
				TurnID: "turn-1",
				Kind:   transcript.KindUserMessage,
				State:  transcript.StateSucceeded,
				Text:   "User line one\nUser line two",
			},
			{
				ID:           "reason-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindReasoning,
				State:        transcript.StateSucceeded,
				Text:         "Thinking body line",
			},
			{
				ID:           "say-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindAssistantText,
				State:        transcript.StateSucceeded,
				Text:         "Assistant line one\nAssistant line two",
			},
			{
				ID:           "tool-1",
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Kind:         transcript.KindToolInvocation,
				State:        transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "c1",
					Name:      "read_file",
					Intent:    "Read main.go",
					Arguments: `{"path":"main.go"}`,
					Result:    "package main",
				},
			},
			{
				ID:     "notice-1",
				TurnID: "turn-1",
				Kind:   transcript.KindNotice,
				State:  transcript.StateSucceeded,
				Text:   "[Conversation compacted]",
			},
		},
	}

	focusTintSGR := strings.Split(lipgloss.NewStyle().Background(lipgloss.Color(focusLineTintBg)).Render(" "), " ")[0]
	userFocusTintSGR := strings.Split(lipgloss.NewStyle().Background(lipgloss.Color(userFocusLineTintBg)).Render(" "), " ")[0]

	// 1. Unfocused baseline: expanded Line 0 bright, expanded body dimmed; expanded Said has no leading bar on Line 0 or body.
	base, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{now: now})
	if err != nil {
		t.Fatal(err)
	}
	baseLines := strings.Split(base.Content, "\n")
	uSpan := base.ItemRows["user-1"]
	if !strings.Contains(baseLines[uSpan.Start], "38;2;94;234;211") {
		t.Fatalf("unfocused user Line 0 missing bright #5EEAD4: %q", baseLines[uSpan.Start])
	}
	if !strings.Contains(baseLines[uSpan.Start+1], "38;2;43;107;99") {
		t.Fatalf("unfocused user body line missing dimmed #2B6B63: %q", baseLines[uSpan.Start+1])
	}
	aSpan := base.ItemRows["say-1"]
	if !strings.HasPrefix(ansi.Strip(baseLines[aSpan.Start]), "  ") || strings.Contains(baseLines[aSpan.Start], "▎") {
		t.Fatalf("unfocused expanded Said Line 0 should have no leading bar: %q", baseLines[aSpan.Start])
	}
	if !strings.HasPrefix(ansi.Strip(baseLines[aSpan.Start+1]), "  ") || strings.Contains(baseLines[aSpan.Start+1], "▎") {
		t.Fatalf("unfocused expanded Said body line should remain gutterless: %q", baseLines[aSpan.Start+1])
	}
	// Frozen/Main UI rendering also keeps expanded Said gutterless on Line 0 and body.
	frozenBase, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{now: now, frozen: true})
	if err != nil {
		t.Fatal(err)
	}
	frozenLines := strings.Split(frozenBase.Content, "\n")
	fSaySpan := frozenBase.ItemRows["say-1"]
	if !strings.HasPrefix(ansi.Strip(frozenLines[fSaySpan.Start]), "  ") || strings.Contains(frozenLines[fSaySpan.Start], "▎") {
		t.Fatalf("frozen expanded Said Line 0 should have no leading bar: %q", frozenLines[fSaySpan.Start])
	}
	if !strings.HasPrefix(ansi.Strip(frozenLines[fSaySpan.Start+1]), "  ") || strings.Contains(frozenLines[fSaySpan.Start+1], "▎") {
		t.Fatalf("frozen expanded Said body line should remain gutterless: %q", frozenLines[fSaySpan.Start+1])
	}

	// 2. Focused Line 0 of collapsed tool -> ▌ + #161E2E tint + clean ANSI seal; unfocused expanded Said stays gutterless.
	tSpan := base.ItemRows["tool-1"]
	toolFocused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: tSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	tfLines := strings.Split(toolFocused.Content, "\n")
	tfLine := tfLines[tSpan.Start]
	if !strings.HasPrefix(ansi.Strip(tfLine), "▌ ") || !strings.Contains(tfLine, focusTintSGR) || !strings.HasSuffix(tfLine, "\x1b[0m") {
		t.Fatalf("focused collapsed tool Line 0 missing ▌ + #161E2E tint + ANSI seal: %q", tfLine)
	}
	if !strings.HasPrefix(ansi.Strip(tfLines[aSpan.Start]), "  ") || strings.Contains(tfLines[aSpan.Start], "▎") {
		t.Fatalf("Focus Mode unfocused expanded Said Line 0 should have no leading bar: %q", tfLines[aSpan.Start])
	}

	// 3. Focused Line 0 of expanded Said -> teal ▌ + #161E2E tint; focused body line of expanded Said -> teal ▌ ONLY (NO tint) while Line 0 stays gutterless.
	sayLine0Focused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: aSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	sf0 := strings.Split(sayLine0Focused.Content, "\n")[aSpan.Start]
	if !strings.Contains(sf0, "38;2;94;234;211") || !strings.HasPrefix(ansi.Strip(sf0), "▌ ") || !strings.Contains(sf0, focusTintSGR) || !strings.HasSuffix(sf0, "\x1b[0m") {
		t.Fatalf("focused expanded Said Line 0 missing teal ▌ + #161E2E tint: %q", sf0)
	}
	sayBodyFocused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: aSpan.Start + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	sbfLines := strings.Split(sayBodyFocused.Content, "\n")
	if !strings.HasPrefix(ansi.Strip(sbfLines[aSpan.Start]), "  ") || strings.Contains(sbfLines[aSpan.Start], "▎") {
		t.Fatalf("unfocused expanded Said Line 0 when body is focused should have no leading bar: %q", sbfLines[aSpan.Start])
	}
	sf1 := sbfLines[aSpan.Start+1]
	if !strings.Contains(sf1, "38;2;94;234;211") || !strings.HasPrefix(ansi.Strip(sf1), "▌ ") || strings.Contains(sf1, focusTintSGR) {
		t.Fatalf("focused expanded Said body line should have teal ▌ without row tint: %q", sf1)
	}

	// 3b. Mouse hover via OutputBoxCompModel.HoverAtRow highlights expanded Said Line 0 (teal ▌ + #161E2E tint) and body (teal ▌ without tint).
	hoverTr := transcript.New()
	if err := hoverTr.AddUserMessage("user-1", "turn-1", "User line one\nUser line two", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := hoverTr.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := hoverTr.StartTextRun("say-1", "turn-1", "gen-1", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := hoverTr.AppendText("say-1", "Assistant line one\nAssistant line two"); err != nil {
		t.Fatal(err)
	}
	if err := hoverTr.FinishGeneration("turn-1", "gen-1", transcript.StateSucceeded); err != nil {
		t.Fatal(err)
	}
	hoverConv := NewConversationModel()
	hoverConv.Transcript = hoverTr
	hoverBox := NewOutputBoxModelWithConversation(hoverConv)
	hoverBox.SetSize(60, 20)
	hoverSaySpan := hoverBox.ItemRows["say-1"]
	hoverBox.HoverAtRow(hoverSaySpan.Start)
	hoverLines0 := strings.Split(hoverBox.Content, "\n")
	if !strings.Contains(hoverLines0[hoverSaySpan.Start], "38;2;94;234;211") || !strings.HasPrefix(ansi.Strip(hoverLines0[hoverSaySpan.Start]), "▌ ") || !strings.Contains(hoverLines0[hoverSaySpan.Start], focusTintSGR) {
		t.Fatalf("mouse-hovered expanded Said Line 0 missing teal ▌ + #161E2E tint: %q", hoverLines0[hoverSaySpan.Start])
	}
	hoverBox.HoverAtRow(hoverSaySpan.Start + 1)
	hoverLines1 := strings.Split(hoverBox.Content, "\n")
	if !strings.HasPrefix(ansi.Strip(hoverLines1[hoverSaySpan.Start]), "  ") || strings.Contains(hoverLines1[hoverSaySpan.Start], "▎") {
		t.Fatalf("expanded Said Line 0 should stay gutterless while body is hovered: %q", hoverLines1[hoverSaySpan.Start])
	}
	if !strings.Contains(hoverLines1[hoverSaySpan.Start+1], "38;2;94;234;211") || !strings.HasPrefix(ansi.Strip(hoverLines1[hoverSaySpan.Start+1]), "▌ ") || strings.Contains(hoverLines1[hoverSaySpan.Start+1], focusTintSGR) {
		t.Fatalf("mouse-hovered expanded Said body line should have teal ▌ without tint: %q", hoverLines1[hoverSaySpan.Start+1])
	}

	// 3c. Collapsed Said keeps bright teal ▎ when unfocused and teal ▌ + #161E2E tint when focused.
	collapsedSayMap := map[string]bool{"say-1": true}
	sayCollapsedBase, err := renderTranscriptWithOptions(snap, 60, "", nil, collapsedSayMap, nil, transcriptRenderOptions{now: now})
	if err != nil {
		t.Fatal(err)
	}
	cSaySpan := sayCollapsedBase.ItemRows["say-1"]
	cSayLine := strings.Split(sayCollapsedBase.Content, "\n")[cSaySpan.Start]
	if !strings.Contains(cSayLine, "38;2;94;234;211") || !strings.HasPrefix(ansi.Strip(cSayLine), "▎ ") {
		t.Fatalf("unfocused collapsed Said missing bright teal ▎: %q", cSayLine)
	}
	sayCollapsedFocused, err := renderTranscriptWithOptions(snap, 60, "", nil, collapsedSayMap, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: cSaySpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	cSayFocusedLine := strings.Split(sayCollapsedFocused.Content, "\n")[cSaySpan.Start]
	if !strings.Contains(cSayFocusedLine, "38;2;94;234;211") || !strings.HasPrefix(ansi.Strip(cSayFocusedLine), "▌ ") || !strings.Contains(cSayFocusedLine, focusTintSGR) {
		t.Fatalf("focused collapsed Said missing teal ▌ + #161E2E tint: %q", cSayFocusedLine)
	}

	// 4. Focused Line 0 of expanded KindUserMessage -> ▌ + elevated #1B283D tint; focused body line -> ▌ + normal #262626 only.
	userLine0Focused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: uSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	uf0 := strings.Split(userLine0Focused.Content, "\n")[uSpan.Start]
	if !strings.HasPrefix(ansi.Strip(uf0), "▌") || !strings.Contains(uf0, userFocusTintSGR) || !strings.HasSuffix(uf0, "\x1b[0m") {
		t.Fatalf("focused expanded KindUserMessage Line 0 missing ▌ + #1B283D tint: %q", uf0)
	}
	userBodyFocused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: uSpan.Start + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	uf1 := strings.Split(userBodyFocused.Content, "\n")[uSpan.Start+1]
	if !strings.HasPrefix(ansi.Strip(uf1), "▌") || strings.Contains(uf1, userFocusTintSGR) {
		t.Fatalf("focused expanded KindUserMessage body line should not have #1B283D tint: %q", uf1)
	}

	// 5. Focused 1-line non-collapsible notice -> ▌ only (NO #161E2E tint).
	nSpan := base.ItemRows["notice-1"]
	noticeFocused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: nSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	nf := strings.Split(noticeFocused.Content, "\n")[nSpan.Start]
	if !strings.HasPrefix(ansi.Strip(nf), "▌ ") || strings.Contains(nf, focusTintSGR) {
		t.Fatalf("focused 1-line non-collapsible notice should have ▌ without row tint: %q", nf)
	}

	// 6. ASCII fallback emits zero ANSI tint or Unicode rail glyphs.
	setTranscriptTestColorProfile(t, termenv.Ascii)
	asciiFocused, err := renderTranscriptWithOptions(snap, 60, "", nil, nil, nil, transcriptRenderOptions{
		now:        now,
		showFocus:  true,
		focusedRow: tSpan.Start,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(asciiFocused.Content, "▎▌█") || strings.Contains(asciiFocused.Content, focusTintSGR) {
		t.Fatalf("ASCII fallback leaked Unicode rail glyphs or tint: %q", asciiFocused.Content)
	}
}

func TestFlushFinalizedMainBufferBlocksSkipsFlushedAndEmitsTurnEnd(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	finishedAt := now.Add(-5 * time.Second)
	const width = 80

	snap := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns: []transcript.Turn{
			{ID: "turn-1", State: transcript.StateRunning},
		},
		Generations: []transcript.Generation{
			{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded},
		},
		Items: []transcript.Item{
			{ID: "u-1", TurnID: "turn-1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "Hello"},
			{ID: "r-1", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindReasoning, State: transcript.StateSucceeded, Text: "Thinking..."},
			{ID: "a-1", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "Answer body"},
		},
	}

	alreadyFlushed := make(map[string]bool)
	first := FlushFinalizedMainBufferBlocks(snap, width, true, false, nil, nil, alreadyFlushed, now)
	if len(first) != 3 {
		t.Fatalf("first flush returned %d blocks, want 3: %+v", len(first), first)
	}
	for _, b := range first {
		if b.Key == "turn-end:turn-1" {
			t.Fatal("running turn must not emit turn-end block")
		}
		alreadyFlushed[b.Key] = true
	}

	// Second call with identical snapshot must return zero blocks.
	second := FlushFinalizedMainBufferBlocks(snap, width, true, false, nil, nil, alreadyFlushed, now)
	if len(second) != 0 {
		t.Fatalf("second flush returned %d blocks, want 0: %+v", len(second), second)
	}

	// Turn reaches terminal state after its content blocks were already flushed:
	// must emit ONLY "turn-end:turn-1".
	snap.Turns[0].State = transcript.StateSucceeded
	snap.Turns[0].FinishedAt = &finishedAt
	third := FlushFinalizedMainBufferBlocks(snap, width, false, false, nil, nil, alreadyFlushed, now)
	if len(third) != 1 || third[0].Key != "turn-end:turn-1" {
		t.Fatalf("third flush after turn completion = %+v, want single turn-end:turn-1 block", third)
	}
	alreadyFlushed[third[0].Key] = true

	// Fourth call after recording turn-end key must return zero blocks.
	fourth := FlushFinalizedMainBufferBlocks(snap, width, false, false, nil, nil, alreadyFlushed, now)
	if len(fourth) != 0 {
		t.Fatalf("fourth flush returned %d blocks, want 0: %+v", len(fourth), fourth)
	}
}

func TestRenderActiveMainBufferTailMatchesPartitionAndUsesCache(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	finishedAt := now.Add(-1 * time.Minute)
	const width = 80

	snap := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns: []transcript.Turn{
			{ID: "turn-1", State: transcript.StateSucceeded, FinishedAt: &finishedAt},
			{ID: "turn-2", State: transcript.StateRunning},
		},
		Generations: []transcript.Generation{
			{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded},
			{ID: "gen-2", TurnID: "turn-2", State: transcript.StateRunning},
		},
		Items: []transcript.Item{
			{ID: "u-1", TurnID: "turn-1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "Historical prompt"},
			{ID: "a-1", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "Historical answer"},
			{ID: "u-2", TurnID: "turn-2", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "Current prompt"},
			{ID: "a-2", TurnID: "turn-2", GenerationID: "gen-2", Kind: transcript.KindAssistantText, State: transcript.StateStreaming, Text: "Streaming token..."},
		},
	}

	_, wantTail := PartitionTranscriptForMainBuffer(snap, width, true, false, nil, nil, "*", now)
	cache := NewTranscriptRenderCache()
	gotTail := RenderActiveMainBufferTail(snap, width, true, false, nil, nil, "*", now, cache)
	if gotTail != wantTail {
		t.Fatalf("RenderActiveMainBufferTail mismatch:\ngot:\n%q\nwant:\n%q", gotTail, wantTail)
	}

	// Verify cache populated ONLY active-tail items, never finalized history.
	if _, ok := cache.items["a-2"]; !ok {
		t.Fatalf("expected active-tail item a-2 in render cache, got keys: %v", cache.items)
	}
	for _, histID := range []transcript.ItemID{"u-1", "a-1", "u-2"} {
		if _, ok := cache.items[histID]; ok {
			t.Fatalf("finalized historical item %q must not be rendered or cached by RenderActiveMainBufferTail", histID)
		}
	}

	// Second call hits cache and produces identical output.
	gotTail2 := RenderActiveMainBufferTail(snap, width, true, false, nil, nil, "*", now, cache)
	if gotTail2 != wantTail {
		t.Fatalf("cached RenderActiveMainBufferTail mismatch:\ngot:\n%q\nwant:\n%q", gotTail2, wantTail)
	}
}
