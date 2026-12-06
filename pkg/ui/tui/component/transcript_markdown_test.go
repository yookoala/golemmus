package component

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func TestMarkdownToANSIStylesInlineSubset(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	got := markdownToANSI("plain **bold** *italic* `code`", 80, lipgloss.NewStyle())
	if visible, want := ansi.Strip(got), "plain bold italic code"; visible != want {
		t.Fatalf("inline markdown = %q, want %q", visible, want)
	}
	for _, style := range []string{
		"\x1b[1;38;2;251;146;60m",
		"\x1b[3;38;2;103;232;249m",
		"\x1b[38;2;251;191;36m",
	} {
		if !strings.Contains(got, style) {
			t.Errorf("inline markdown lacks style %q: %q", style, got)
		}
	}
}

func TestMarkdownToANSILeavesUnclosedMarkersAndDegradesNestedBold(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	base := lipgloss.NewStyle()
	unclosed := markdownToANSI("unclosed **bold *italic `code", 80, base)
	if unclosed != "unclosed **bold *italic `code" {
		t.Fatalf("unclosed markers = %q, want literal source", unclosed)
	}

	nested := markdownToANSI("**a*b**", 80, base)
	if visible := ansi.Strip(nested); visible != "ab" {
		t.Fatalf("degraded nested bold = %q, want markers removed without losing text", visible)
	}
	if !strings.Contains(nested, "\x1b[3;38;2;103;232;249m") || strings.Contains(nested, "\x1b[1;") {
		t.Fatalf("nested bold did not preserve only the inner italic style: %q", nested)
	}
}

func TestMarkdownToANSIBoxesCodeAndKeepsInlineMarkersInert(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	got := markdownToANSI("```go\n**raw**\nabcdefghij\n```", 12, lipgloss.NewStyle())
	lines := strings.Split(ansi.Strip(got), "\n")
	want := []string{
		"┌─ go ─────┐",
		"│ **raw**  │",
		"│ abcdefgh │",
		"│ ij       │",
		"└──────────┘",
	}
	if len(lines) != len(want) {
		t.Fatalf("boxed code has %d rows, want %d: %q", len(lines), len(want), lines)
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Errorf("boxed code row %d = %q, want %q", index, lines[index], want[index])
		}
		if width := ansi.StringWidth(lines[index]); width != 12 {
			t.Errorf("boxed code row %d width = %d, want 12: %q", index, width, lines[index])
		}
	}
	if strings.Contains(got, "\x1b[1;") {
		t.Fatalf("inline markdown was styled inside a fence: %q", got)
	}
}

func TestMarkdownToANSIFormatsRulesAndASCIIFallback(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	rule := markdownToANSI("--\n---\n----", 8, lipgloss.NewStyle())
	if visible, want := ansi.Strip(rule), "--\n────────\n────────"; visible != want {
		t.Fatalf("horizontal rules = %q, want %q", visible, want)
	}
	if !strings.Contains(rule, "38;2;51;65;85") {
		t.Fatalf("horizontal rules missing dim border color: %q", rule)
	}

	setTranscriptTestColorProfile(t, termenv.Ascii)
	ascii := markdownToANSI("```go\nx\n```\n---\n**bold** *italic* `code`", 12, lipgloss.NewStyle())
	visible := ansi.Strip(ascii)
	for _, expected := range []string{"+- go -----+", "| x        |", "+----------+", strings.Repeat("-", 12), "bold italic code"} {
		if !strings.Contains(visible, expected) {
			t.Errorf("ASCII markdown missing %q in %q", expected, visible)
		}
	}
	if strings.Contains(ascii, "\x1b[") || strings.Contains(ascii, "┌") || strings.Contains(ascii, "─") {
		t.Fatalf("ASCII markdown retained SGR or box drawing: %q", ascii)
	}
}

func TestMarkdownToANSIUsesNarrowPlainFallbackAndSealsWrappedStyles(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	narrow := markdownToANSI("```\nabcdef\n```", 3, lipgloss.NewStyle())
	if narrow != "abcdef" {
		t.Fatalf("narrow code block = %q, want unwrapped plain source for renderer wrapping", narrow)
	}
	narrowLive := markdownToANSI("```\n**code**", 3, lipgloss.NewStyle())
	if narrowLive != "**code**" {
		t.Fatalf("narrow unclosed code block = %q, want plain code", narrowLive)
	}

	styled := markdownToANSI("**bold words here** *italic words here*", 8, lipgloss.NewStyle())
	wrapped := sealANSILines(ansi.Wrap(styled, 8, " "))
	for row, line := range strings.Split(wrapped, "\n") {
		if ansi.Strip(line) == "" {
			continue
		}
		if (strings.Contains(line, "38;2;251;146;60") || strings.Contains(line, "38;2;103;232;249")) && !strings.HasSuffix(line, "\x1b[0m") {
			t.Errorf("wrapped styled row %d is not self-contained: %q", row, line)
		}
	}
}

func TestMarkdownHeadingsOptionAAndReasoningT2(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	src := strings.Join([]string{
		"# Title One",
		"## Title Two",
		"### Title Three",
		"#### Title Four",
		"##### Title Five",
		"###### Title Six",
		"#nospace stays literal",
		"####### seven hashes stays literal",
		"    # four spaces stays literal",
		"## Heading with `code` and **bold** and *italic* ##",
	}, "\n")

	// Option A palette for assistant text
	gotAssistant, _ := renderMarkdownWithTables(src, 80, lipgloss.NewStyle(), false, -1, false)
	lines := strings.Split(gotAssistant, "\n")
	wantOptionAHex := []string{"#5EEAD4", "#38BDF8", "#93C5FD", "#CBD5E1", "#94A3B8", "#64748B"}
	for i, hex := range wantOptionAHex {
		wantPrefix := strings.Repeat("#", i+1) + " "
		wantStyledPrefix := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(hex)).Render(wantPrefix)
		if !strings.HasPrefix(lines[i], wantStyledPrefix) {
			t.Errorf("H%d (%s) = %q, want prefix %q", i+1, hex, lines[i], wantStyledPrefix)
		}
		if !strings.HasPrefix(ansi.Strip(lines[i]), wantPrefix+"Title") {
			t.Errorf("H%d visible = %q, want prefix %q", i+1, ansi.Strip(lines[i]), wantPrefix+"Title")
		}
	}
	if ansi.Strip(lines[6]) != "#nospace stays literal" || strings.Contains(lines[6], "1;38;2;94;234;212") {
		t.Errorf("#nospace should stay literal: %q", lines[6])
	}
	if ansi.Strip(lines[7]) != "####### seven hashes stays literal" {
		t.Errorf("7 hashes should stay literal: %q", lines[7])
	}
	if ansi.Strip(lines[8]) != "    # four spaces stays literal" {
		t.Errorf("4 leading spaces should stay literal: %q", lines[8])
	}
	if visible := ansi.Strip(lines[9]); visible != "## Heading with code and bold and italic" {
		t.Errorf("inline heading visible = %q", visible)
	}
	for _, sgr := range []string{"1;38;2;56;189;248", "38;2;251;191;36", "1;38;2;251;146;60", "3;38;2;103;232;249"} {
		if !strings.Contains(lines[9], sgr) {
			t.Errorf("inline heading missing SGR %q: %q", sgr, lines[9])
		}
	}

	// Option T2 stepped grey bold for reasoning
	gotReasoning, _ := renderMarkdownWithTables(src, 80, lipgloss.NewStyle().Foreground(lipgloss.Color("245")), true, -1, false)
	rLines := strings.Split(gotReasoning, "\n")
	wantT2 := []string{"1;38;5;253", "1;38;5;251", "1;38;5;249", "1;38;5;247", "1;38;5;247", "1;38;5;247"}
	for i, wantSGR := range wantT2 {
		if !strings.Contains(rLines[i], wantSGR) {
			t.Errorf("reasoning H%d missing T2 SGR %q: %q", i+1, wantSGR, rLines[i])
		}
	}

	// ASCII fallback
	setTranscriptTestColorProfile(t, termenv.Ascii)
	gotASCII, _ := renderMarkdownWithTables("# Hello `world`", 80, lipgloss.NewStyle(), false, -1, false)
	if gotASCII != "# Hello world" {
		t.Errorf("ASCII heading = %q, want %q", gotASCII, "# Hello world")
	}
}

func TestMarkdownTablesCompactAlignmentInlineEscapedRaggedAndStreaming(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	src := strings.Join([]string{
		"| Name | Count | Note |",
		"|:---|---:|:---:|",
		"| `alpha` | 42 | **ok** |",
		"| a\\|b | 7 |",
		"| extra | 1 | c | ignored |",
	}, "\n")

	got, spans := renderMarkdownWithTables(src, 80, lipgloss.NewStyle(), false, -1, true)
	if len(spans) != 1 || spans[0].Index != 0 || spans[0].Span.Start != 0 {
		t.Fatalf("unexpected table spans: %+v", spans)
	}
	visible := strings.Split(ansi.Strip(got), "\n")
	if len(visible) != 7 { // top, header, divider, 3 body rows, bottom
		t.Fatalf("table row count = %d, want 7:\n%s", len(visible), strings.Join(visible, "\n"))
	}
	if spans[0].Span.End != 7 {
		t.Fatalf("table span end = %d, want 7", spans[0].Span.End)
	}
	if !strings.HasPrefix(visible[0], "┌") || !strings.HasSuffix(visible[0], "┐") {
		t.Errorf("top border = %q", visible[0])
	}
	if !strings.Contains(visible[3], "alpha") || !strings.Contains(visible[3], "    42") {
		t.Errorf("row 0 alignment/content = %q", visible[3])
	}
	if !strings.Contains(visible[4], "a|b") {
		t.Errorf("escaped pipe row = %q", visible[4])
	}
	if strings.Contains(visible[5], "ignored") {
		t.Errorf("extra ragged cell was not clamped: %q", visible[5])
	}
	if !strings.Contains(got, "38;2;51;65;85") {
		t.Errorf("unselected table missing #334155 border color")
	}
	if !strings.Contains(got, "38;2;251;191;36") || !strings.Contains(got, "1;38;2;251;146;60") {
		t.Errorf("table cells missing inline code/bold SGR")
	}

	// Streaming: before delimiter arrives -> plain prose
	partialNoDelim, noSpans := renderMarkdownWithTables("| Col A | Col B |", 80, lipgloss.NewStyle(), false, -1, true)
	if len(noSpans) != 0 || strings.Contains(ansi.Strip(partialNoDelim), "┌") {
		t.Errorf("header without delimiter should stay plain prose: %q spans=%+v", partialNoDelim, noSpans)
	}
	// Once delimiter arrives -> live table even with 0 body rows
	partialWithDelim, liveSpans := renderMarkdownWithTables("| Col A | Col B |\n|---|---|\n", 80, lipgloss.NewStyle(), false, -1, true)
	if len(liveSpans) != 1 || !strings.Contains(ansi.Strip(partialWithDelim), "┌") {
		t.Errorf("header+delimiter should render live table: %q spans=%+v", partialWithDelim, liveSpans)
	}
}

func TestMarkdownTablesClippingSelectedBorderAndASCII(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	src := strings.Join([]string{
		"| Service | Region | Latency P50 | Latency P99 | Status |",
		"|---|---|---:|---:|---|",
		"| api-gateway | us-east-1 | 12ms | 84ms | healthy |",
		"| worker-pool | eu-west-1 | 19ms | 112ms | degraded |",
	}, "\n")

	wrapW := 30
	gotUnselected, _ := renderMarkdownWithTables(src, wrapW, lipgloss.NewStyle(), false, -1, true)
	for i, row := range strings.Split(gotUnselected, "\n") {
		w := ansi.StringWidth(row)
		if w > wrapW {
			t.Errorf("unselected clipped row %d width = %d > %d: %q", i, w, wrapW, ansi.Strip(row))
		}
		if !strings.HasSuffix(ansi.Strip(row), "…") {
			t.Errorf("unselected clipped row %d missing … cue: %q", i, ansi.Strip(row))
		}
	}

	gotSelected, spans := renderMarkdownWithTables(src, wrapW, lipgloss.NewStyle(), false, 0, true)
	wantTeal := lipgloss.NewStyle().Foreground(lipgloss.Color("#5EEAD4")).Render("…")
	if !strings.Contains(gotSelected, wantTeal) {
		t.Errorf("selected table missing #5EEAD4 highlight color (%q)", wantTeal)
	}
	selLines := strings.Split(gotSelected, "\n")
	if len(spans) != 1 || spans[0].Span.End != len(selLines) {
		t.Fatalf("selected table span %+v should include hint row (total lines %d)", spans, len(selLines))
	}
	if !strings.Contains(ansi.Strip(selLines[len(selLines)-1]), "[◀]") || !strings.Contains(ansi.Strip(selLines[len(selLines)-1]), "[▶]") {
		t.Errorf("selected table missing inline pan controls: %q", ansi.Strip(selLines[len(selLines)-1]))
	}
	for i, row := range selLines {
		if w := ansi.StringWidth(row); w > wrapW {
			t.Errorf("selected row %d width = %d > %d: %q", i, w, wrapW, ansi.Strip(row))
		}
	}

	// ASCII fallback
	setTranscriptTestColorProfile(t, termenv.Ascii)
	gotASCII, _ := renderMarkdownWithTables(src, wrapW, lipgloss.NewStyle(), false, 0, true)
	if strings.Contains(gotASCII, "\x1b[") || strings.Contains(gotASCII, "┌") || strings.Contains(gotASCII, "…") {
		t.Errorf("ASCII table retained ANSI or Unicode box/ellipsis: %q", gotASCII)
	}
	if !strings.Contains(gotASCII, "+---") || !strings.Contains(gotASCII, "|") {
		t.Errorf("ASCII table missing +/-/| borders: %q", gotASCII)
	}
	for i, row := range strings.Split(gotASCII, "\n") {
		if w := ansi.StringWidth(row); w > wrapW {
			t.Errorf("ASCII clipped row %d width = %d > %d: %q", i, w, wrapW, row)
		}
	}
}

func TestTableSubwidgetIDAndExtractMarkdownTable(t *testing.T) {
	id := TableSubwidgetID("assistant:turn-1:0", 2)
	if id != "table:assistant:turn-1:0:2" {
		t.Fatalf("TableSubwidgetID = %q", id)
	}
	itemID, idx, ok := ParseTableSubwidgetID(id)
	if !ok || itemID != "assistant:turn-1:0" || idx != 2 {
		t.Fatalf("ParseTableSubwidgetID(%q) = (%q, %d, %v)", id, itemID, idx, ok)
	}
	if _, _, ok := ParseTableSubwidgetID("not-a-table"); ok {
		t.Fatal("expected ParseTableSubwidgetID to reject non-table ID")
	}

	md := "```\n| fake | table |\n|---|---|\n| 1 | 2 |\n```\n\n| Real | Val |\n|---|---:|\n| x | 10 |\n"
	if count := CountMarkdownTables(md); count != 1 {
		t.Fatalf("CountMarkdownTables = %d, want 1", count)
	}
	tbl, ok := ExtractMarkdownTable(md, 0)
	if !ok || len(tbl.Headers) != 2 || tbl.Headers[0] != "Real" || len(tbl.Rows) != 1 || tbl.Rows[0][1] != "10" {
		t.Fatalf("ExtractMarkdownTable = %+v, ok=%v", tbl, ok)
	}
	if _, ok := ExtractMarkdownTable(md, 1); ok {
		t.Fatal("expected ExtractMarkdownTable out-of-range to return false")
	}
}
