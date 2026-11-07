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
