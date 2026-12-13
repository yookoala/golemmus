package component

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func makeToolSnapshot(name, args, result, errMsg string, state transcript.State, display *transcript.ToolDisplay) transcript.Snapshot {
	return transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{{
			ID:           "tool-1",
			TurnID:       "turn-1",
			GenerationID: "gen-1",
			Kind:         transcript.KindToolInvocation,
			State:        state,
			Tool: &transcript.ToolInvocation{
				CallID:    "call-1",
				Name:      name,
				Arguments: args,
				Result:    result,
				Error:     errMsg,
				Display:   display,
			},
		}},
	}
}

func assertLinesFitWidth(t *testing.T, content string, maxWidth int) {
	t.Helper()
	for i, line := range strings.Split(content, "\n") {
		if w := ansi.StringWidth(line); w > maxWidth {
			t.Errorf("line %d exceeds width %d (got %d): %q", i, maxWidth, w, ansi.Strip(line))
		}
	}
}

func TestDiffRendererSideBySideAndUnifiedWidthSafety(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	disp := &transcript.ToolDisplay{
		Kind: "diff",
		Diff: &transcript.ToolDiffDisplay{
			Path:          "pkg/example/long_file.go",
			Operation:     "edit",
			OldStartLine:  12,
			NewStartLine:  12,
			BeforeContext: []string{"func demo() {"},
			AfterContext:  []string{"}"},
			OldText:       "\tvalue := computeSomethingOld(alpha, beta, gamma, delta)\n",
			NewText:       "\tvalue := computeSomethingNew(alpha, beta, gamma, delta)\n",
			LinesAdded:    1,
			LinesRemoved:  1,
		},
	}
	snap := makeToolSnapshot("edit_file", `{"filename":"pkg/example/long_file.go"}`, `{"status":"success","message":"file edited"}`, "", transcript.StateSucceeded, disp)

	// Wide (>= 100): side-by-side layout with vertical divider │
	wide, err := renderTranscriptWithState(snap, 120, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertLinesFitWidth(t, wide.Content, 120)
	widePlain := ansi.Strip(wide.Content)
	if !strings.Contains(widePlain, "Edit pkg/example/long_file.go (+1 -1)") {
		t.Fatalf("missing edit summary in wide output:\n%s", widePlain)
	}
	if !strings.Contains(widePlain, " │ ") {
		t.Fatalf("expected side-by-side divider │ at width 120:\n%s", widePlain)
	}

	// Narrow (< 100): unified layout without side-by-side divider
	narrow, err := renderTranscriptWithState(snap, 72, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertLinesFitWidth(t, narrow.Content, 72)
	narrowPlain := ansi.Strip(narrow.Content)
	if !strings.Contains(narrowPlain, "12    - ") || !strings.Contains(narrowPlain, "   12 + ") {
		t.Fatalf("expected unified numbered diff lines at width 72:\n%s", narrowPlain)
	}
}

func TestDiffRendererASCIIFallback(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.Ascii)
	disp := &transcript.ToolDisplay{
		Kind: "diff",
		Diff: &transcript.ToolDiffDisplay{
			Path:         "foo.txt",
			Operation:    "edit",
			OldStartLine: 1,
			NewStartLine: 1,
			OldText:      "hello old\n",
			NewText:      "hello new\n",
			LinesAdded:   1,
			LinesRemoved: 1,
		},
	}
	snap := makeToolSnapshot("edit_file", `{}`, `{"status":"success"}`, "", transcript.StateSucceeded, disp)
	rendered, err := renderTranscriptWithState(snap, 110, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered.Content, "\x1b[") {
		t.Fatalf("ASCII color profile emitted ANSI escape codes: %q", rendered.Content)
	}
	assertLinesFitWidth(t, rendered.Content, 110)
	if !strings.Contains(rendered.Content, " | ") {
		t.Fatalf("expected ASCII divider | in side-by-side diff:\n%s", rendered.Content)
	}
}

func TestDiffRendererLegacyFallbackWithoutDisplay(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.Ascii)
	snap := makeToolSnapshot("edit_file", `{"filename":"legacy.go","old_text":"foo","new_text":"bar"}`, `{"status":"success","message":"file edited"}`, "", transcript.StateSucceeded, nil)
	rendered, err := renderTranscriptWithState(snap, 80, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered.Content, "Edit legacy.go (+1 -1)") || !strings.Contains(rendered.Content, "- foo") || !strings.Contains(rendered.Content, "+ bar") {
		t.Fatalf("legacy fallback diff missing expected lines:\n%s", rendered.Content)
	}
}

func TestReadFileRendererAndHeightCap(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	var sb strings.Builder
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&sb, "line number %d\n", i)
	}
	disp := &transcript.ToolDisplay{
		Kind: "file",
		File: &transcript.ToolFileDisplay{
			Path:       "big.go",
			StartLine:  10,
			EndLine:    159,
			TotalLines: 300,
			SizeBytes:  2048,
		},
	}
	snap := makeToolSnapshot("read", `{"filename":"big.go","start_line":10,"end_line":159}`, sb.String(), "", transcript.StateSucceeded, disp)
	rendered, err := renderTranscriptWithState(snap, 80, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertLinesFitWidth(t, rendered.Content, 80)
	plain := ansi.Strip(rendered.Content)
	if !strings.Contains(plain, "Read big.go:10-159 (150 / 300 lines)") {
		t.Fatalf("missing read range header:\n%s", plain)
	}
	if !strings.Contains(plain, "10 │ line number 1") {
		t.Fatalf("missing line-numbered body:\n%s", plain)
	}
	if !strings.Contains(plain, "truncated, 30 more lines") {
		t.Fatalf("missing height-cap truncation footer:\n%s", plain)
	}
}

func TestRenderCacheInvalidatesWhenDisplayPopulated(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.Ascii)
	snap := makeToolSnapshot("read", `{"filename":"a.go"}`, "hello\n", "", transcript.StateSucceeded, nil)
	cache := &transcriptRenderCache{}

	first, err := renderTranscriptWithCache(snap, 80, "", nil, nil, cache)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(first.Content, "(1 line)") {
		t.Fatalf("did not expect line count before Display arrived: %s", first.Content)
	}

	snap.Items[0].Tool.Display = &transcript.ToolDisplay{
		Kind: "file",
		File: &transcript.ToolFileDisplay{Path: "a.go", StartLine: 1, EndLine: 1, TotalLines: 1, SizeBytes: 6},
	}
	second, err := renderTranscriptWithCache(snap, 80, "", nil, nil, cache)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(second.Content, "Read a.go (1 line)") {
		t.Fatalf("cache did not invalidate when Display was populated: %s", second.Content)
	}
}

func TestErrorResponseUnwrapping(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.Ascii)
	errJSON := `{"status":"error","error":"permission denied","stderr":"fatal: access blocked","stdout":"partial out"}`
	snap := makeToolSnapshot("edit_file", `{"filename":"secret.txt"}`, errJSON, "permission denied", transcript.StateFailed, nil)
	rendered, err := renderTranscriptWithState(snap, 80, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered.Content, `{"status":"error"`) {
		t.Fatalf("raw JSON ErrorResponse was not unwrapped:\n%s", rendered.Content)
	}
	if !strings.Contains(rendered.Content, "permission denied") || !strings.Contains(rendered.Content, "Stderr:") || !strings.Contains(rendered.Content, "fatal: access blocked") || !strings.Contains(rendered.Content, "Stdout:") {
		t.Fatalf("missing unwrapped error sections:\n%s", rendered.Content)
	}
}
