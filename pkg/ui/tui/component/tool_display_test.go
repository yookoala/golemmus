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

func TestPhase2ToolRenderersAll13Tools(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)

	cases := []struct {
		name           string
		toolName       string
		args           string
		result         string
		wantCollapsed  string
		wantExpanded   []string
		forbidExpanded []string
	}{
		{
			name:          "grep with matches",
			toolName:      "grep",
			args:          `{"args":["-rn","TODO","pkg/"]}`,
			result:        `{"status":"success","stdout":"pkg/a.go:12:// TODO fix\npkg/a.go:30:// TODO clean\npkg/b.go:5:// TODO test\n"}`,
			wantCollapsed: `Grep "TODO" pkg/ (3 matches in 2 files)`,
			wantExpanded:  []string{"pkg/a.go", "12:", "// TODO fix", "pkg/b.go", "5:"},
		},
		{
			name:          "grep zero matches",
			toolName:      "grep",
			args:          `{"args":["needle","src/"]}`,
			result:        `{"status":"success","stdout":""}`,
			wantCollapsed: `Grep "needle" src/ (No matches)`,
			wantExpanded:  []string{"No matches"},
		},
		{
			name:          "find paths",
			toolName:      "find",
			args:          `{"args":[".","-name","*.go"]}`,
			result:        `{"status":"success","stdout":"./main.go\n./pkg/app.go\n"}`,
			wantCollapsed: `Find . -name *.go (2 paths)`,
			wantExpanded:  []string{"./main.go", "./pkg/app.go"},
		},
		{
			name:          "find empty",
			toolName:      "find",
			args:          `{"args":[".","-name","*.xyz"]}`,
			result:        `{"status":"success","stdout":""}`,
			wantCollapsed: `Find . -name *.xyz (0 paths)`,
			wantExpanded:  []string{"No files found"},
		},
		{
			name:          "glob_search",
			toolName:      "glob_search",
			args:          `{"pattern":"pkg/**/*.go"}`,
			result:        "pkg/a.go\npkg/b.go\n",
			wantCollapsed: `Glob pkg/**/*.go (2 files)`,
			wantExpanded:  []string{"pkg/a.go", "pkg/b.go"},
		},
		{
			name:          "git status",
			toolName:      "git",
			args:          `{"args":["status","--short"]}`,
			result:        `{"status":"success","stdout":" M pkg/a.go\n?? pkg/new.go\n D pkg/old.go\n"}`,
			wantCollapsed: `Git status --short`,
			wantExpanded:  []string{"M", "pkg/a.go", "??", "pkg/new.go", "D", "pkg/old.go"},
		},
		{
			name:          "git diff",
			toolName:      "git",
			args:          `{"args":["diff","pkg/a.go"]}`,
			result:        `{"status":"success","stdout":"diff --git a/pkg/a.go b/pkg/a.go\n@@ -1,2 +1,2 @@\n-old\n+new\n"}`,
			wantCollapsed: `Git diff pkg/a.go`,
			wantExpanded:  []string{"diff --git", "@@ -1,2 +1,2 @@", "-old", "+new"},
		},
		{
			name:          "git log",
			toolName:      "git",
			args:          `{"args":["log","-n","2","--oneline"]}`,
			result:        `{"status":"success","stdout":"abc1234 feat: add feature\ndef5678 fix: bug\n"}`,
			wantCollapsed: `Git log -n 2 --oneline`,
			wantExpanded:  []string{"abc1234", "feat: add feature"},
		},
		{
			name:           "bash_inspect",
			toolName:       "bash_inspect",
			args:           `{"job_id":"job-42"}`,
			result:         `{"status":"success","job_id":"job-42","state":"succeeded","exit_code":0,"stream":"mixed","truncated":true,"output":"line one\nline two\n"}`,
			wantCollapsed:  `Inspect bash job-42 (succeeded, exit 0)`,
			wantExpanded:   []string{"Job: job-42", "State: succeeded", "Exit: 0", "[truncated]", "line one", "line two"},
			forbidExpanded: []string{`\n`},
		},
		{
			name:           "inspect_bash_legacy",
			toolName:       "inspect_bash",
			args:           `{"job_id":"job-42"}`,
			result:         `{"status":"success","job_id":"job-42","state":"succeeded","exit_code":0,"stream":"mixed","truncated":true,"output":"line one\nline two\n"}`,
			wantCollapsed:  `Inspect bash job-42 (succeeded, exit 0)`,
			wantExpanded:   []string{"Job: job-42", "State: succeeded", "Exit: 0", "[truncated]", "line one", "line two"},
			forbidExpanded: []string{`\n`},
		},
		{
			name:          "bash_terminate",
			toolName:      "bash_terminate",
			args:          `{"job_id":"job-42","reason":"timed out"}`,
			result:        `{"status":"success","job_id":"job-42","state":"terminated","message":"Terminated bash job job-42: timed out"}`,
			wantCollapsed: `Terminate bash job-42`,
			wantExpanded:  []string{"Terminated bash job job-42: timed out"},
		},
		{
			name:          "terminate_bash_legacy",
			toolName:      "terminate_bash",
			args:          `{"job_id":"job-42","reason":"timed out"}`,
			result:        `{"status":"success","job_id":"job-42","state":"terminated","message":"Terminated bash job job-42: timed out"}`,
			wantCollapsed: `Terminate bash job-42`,
			wantExpanded:  []string{"Terminated bash job job-42: timed out"},
		},
		{
			name:          "subagent_send_foreground",
			toolName:      "subagent_send",
			args:          `{"subagent_id":"sub-7","description":"verify fix","prompt":"Re-run the failing test"}`,
			result:        `{"subagent_id":"sub-7","status":"success","output":"All tests pass"}`,
			wantCollapsed: `Send to subagent sub-7: verify fix`,
			wantExpanded:  []string{"Subagent: sub-7", "Status: success", "Prompt:", "Re-run the failing test", "Result:", "All tests pass"},
		},
		{
			name:          "subagent_send_background",
			toolName:      "subagent_send",
			args:          `{"subagent_id":"sub-7","description":"audit logs","prompt":"Scan stderr","background":true}`,
			result:        `{"subagent_id":"sub-7","status":"sent","background":true,"message":"Follow-up sent to subagent in background; you will be notified automatically when it completes."}`,
			wantCollapsed: `Send to subagent sub-7: audit logs (background)`,
			wantExpanded:  []string{"Subagent: sub-7", "Status: sent", "Mode: background", "Prompt:", "Scan stderr"},
		},
		{
			name:          "subagent_inspect",
			toolName:      "subagent_inspect",
			args:          `{"subagent_id":"sub-7"}`,
			result:        `{"subagent_id":"sub-7","name":"research","status":"running","phase":"executing_tool","recent_messages":["assistant: checking files","tool: read main.go"]}`,
			wantCollapsed: `Inspect subagent sub-7 (running, 2 turns)`,
			wantExpanded:  []string{"Subagent: sub-7", "Status: running", "Profile: research", "[assistant]", "checking files"},
		},
		{
			name:          "inspect_subagent_legacy",
			toolName:      "inspect_subagent",
			args:          `{"subagent_id":"sub-7"}`,
			result:        `{"subagent_id":"sub-7","name":"research","status":"running","phase":"executing_tool","recent_messages":["assistant: checking files","tool: read main.go"]}`,
			wantCollapsed: `Inspect subagent sub-7 (running, 2 turns)`,
			wantExpanded:  []string{"Subagent: sub-7", "Status: running", "Profile: research", "[assistant]", "checking files"},
		},
		{
			name:          "subagent_terminate",
			toolName:      "subagent_terminate",
			args:          `{"subagent_id":"sub-7","reason":"no longer needed"}`,
			result:        `{"subagent_id":"sub-7","status":"canceled"}`,
			wantCollapsed: `Terminate subagent sub-7`,
			wantExpanded:  []string{"Terminated subagent sub-7 (canceled)", "Reason: no longer needed"},
		},
		{
			name:          "terminate_subagent_legacy",
			toolName:      "terminate_subagent",
			args:          `{"subagent_id":"sub-7","reason":"no longer needed"}`,
			result:        `{"subagent_id":"sub-7","status":"canceled"}`,
			wantCollapsed: `Terminate subagent sub-7`,
			wantExpanded:  []string{"Terminated subagent sub-7 (canceled)", "Reason: no longer needed"},
		},
		{
			name:          "list_skills",
			toolName:      "list_skills",
			args:          `{}`,
			result:        "Available skills:\n- pdf: Read PDF files\n- git-ops: Git helpers\n",
			wantCollapsed: `List skills (2 available)`,
			wantExpanded:  []string{"pdf", "Read PDF files", "git-ops"},
		},
		{
			name:          "skill markdown",
			toolName:      "skill",
			args:          `{"name":"pdf"}`,
			result:        "# PDF Skill\n\nUse **pdftotext** to extract text.",
			wantCollapsed: `Load skill "pdf"`,
			wantExpanded:  []string{"PDF Skill", "pdftotext"},
		},
		{
			name:          "golemmus_models",
			toolName:      "golemmus_models",
			args:          `{}`,
			result:        `[{"model":"openai/gpt-5","provider":"OpenAI","active":true},{"model":"anthropic/claude","provider":"Anthropic","active":false}]`,
			wantCollapsed: `List models (2 configured)`,
			wantExpanded:  []string{"OpenAI", "● openai/gpt-5", "Anthropic", "anthropic/claude"},
		},
		{
			name:          "golemmus_agents list",
			toolName:      "golemmus_agents",
			args:          `{}`,
			result:        `[{"name":"default","model":"openai/gpt-5","active":true},{"name":"reviewer","description":"Reviews code","model":"anthropic/claude","active":false}]`,
			wantCollapsed: `List agent profiles (2)`,
			wantExpanded:  []string{"● default", "reviewer", "Reviews code"},
		},
		{
			name:          "golemmus_agents inspect",
			toolName:      "golemmus_agents",
			args:          `{"name":"reviewer"}`,
			result:        `{"name":"reviewer","description":"Reviews code","model":"anthropic/claude","permissions":[{"action":"read","resource":"*","effect":"allow"}],"prompt":"# Reviewer\n\nBe thorough."}`,
			wantCollapsed: `Inspect agent "reviewer"`,
			wantExpanded:  []string{"Name: reviewer", "Model: anthropic/claude", "Permissions: allow read(*)", "Be thorough."},
		},
		{
			name:          "golemmus_agents_md present",
			toolName:      "golemmus_agents_md",
			args:          `{}`,
			result:        "# Project Rules\n\n1. Run tests.",
			wantCollapsed: `Read local AGENTS.md`,
			wantExpanded:  []string{"Project Rules", "Run tests."},
		},
		{
			name:          "golemmus_agents_md missing",
			toolName:      "golemmus_agents_md",
			args:          `{}`,
			result:        "No local AGENTS.md found.",
			wantCollapsed: `Read local AGENTS.md`,
			wantExpanded:  []string{"No local AGENTS.md found."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := makeToolSnapshot(tc.toolName, tc.args, tc.result, "", transcript.StateSucceeded, nil)

			collapsed, err := renderTranscriptWithState(snap, 90, "", nil, nil)
			if err != nil {
				t.Fatalf("render collapsed: %v", err)
			}
			assertLinesFitWidth(t, collapsed.Content, 90)
			if plain := ansi.Strip(collapsed.Content); !strings.Contains(plain, tc.wantCollapsed) {
				t.Errorf("collapsed = %q, want substring %q", plain, tc.wantCollapsed)
			}

			expanded, err := renderTranscriptWithState(snap, 90, "", map[string]bool{"tool-1": true}, nil)
			if err != nil {
				t.Fatalf("render expanded: %v", err)
			}
			assertLinesFitWidth(t, expanded.Content, 90)
			expPlain := ansi.Strip(expanded.Content)
			for _, want := range tc.wantExpanded {
				if !strings.Contains(expPlain, want) {
					t.Errorf("expanded missing %q:\n%s", want, expPlain)
				}
			}
			for _, forbid := range tc.forbidExpanded {
				if strings.Contains(expPlain, forbid) {
					t.Errorf("expanded should not contain %q:\n%s", forbid, expPlain)
				}
			}
		})
	}
}

func TestAll18ToolsGracefulOnMalformedAndErrorInputs(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.Ascii)
	tools := []string{
		"read", "edit_file", "write_file", "append_file", "delete_file",
		"grep", "find", "glob_search", "git",
		"bash_inspect", "bash_terminate", "subagent_send", "subagent_inspect", "subagent_terminate",
		"inspect_bash", "terminate_bash", "inspect_subagent", "terminate_subagent",
		"list_skills", "skill", "golemmus_models", "golemmus_agents", "golemmus_agents_md",
	}
	for _, name := range tools {
		t.Run(name+"_malformed", func(t *testing.T) {
			snap := makeToolSnapshot(name, `{bad json`, `{also bad json`, "", transcript.StateSucceeded, nil)
			rendered, err := renderTranscriptWithState(snap, 60, "", map[string]bool{"tool-1": true}, nil)
			if err != nil {
				t.Fatalf("render failed: %v", err)
			}
			assertLinesFitWidth(t, rendered.Content, 60)
		})
		t.Run(name+"_error", func(t *testing.T) {
			snap := makeToolSnapshot(name, `{}`, `{"status":"error","error":"boom","stderr":"trace"}`, "boom", transcript.StateFailed, nil)
			rendered, err := renderTranscriptWithState(snap, 60, "", map[string]bool{"tool-1": true}, nil)
			if err != nil {
				t.Fatalf("render failed: %v", err)
			}
			assertLinesFitWidth(t, rendered.Content, 60)
			if !strings.Contains(rendered.Content, "boom") {
				t.Errorf("expected error text in output:\n%s", rendered.Content)
			}
		})
	}
}

func TestSideBySideWideCharsAlignmentNoLeakAndASCIIEllipsis(t *testing.T) {
	// CJK line long enough to trigger truncation inside a 50-col pane, with a
	// changed ASCII suffix "Z" that must NOT leak after wide-char truncation.
	cjkPrefix := strings.Repeat("漢", 30)
	disp := &transcript.ToolDiffDisplay{
		Path:         "i18n.txt",
		Operation:    "edit",
		OldStartLine: 1,
		NewStartLine: 1,
		OldText:      cjkPrefix + "OLD_LEAK_TOKEN\n" + "short\n",
		NewText:      cjkPrefix + "NEW_LEAK_TOKEN\n" + "short\n",
		LinesAdded:   1,
		LinesRemoved: 1,
	}

	t.Run("TrueColor CJK alignment and no intraline leak", func(t *testing.T) {
		setTranscriptTestColorProfile(t, termenv.TrueColor)
		lines := renderDiffDisplay(disp, false, 100)
		if len(lines) != 2 {
			t.Fatalf("expected 2 side-by-side rows, got %d", len(lines))
		}
		divCols := make([]int, len(lines))
		for i, line := range lines {
			if w := ansi.StringWidth(line); w != 100 {
				t.Errorf("row %d width = %d, want exact 100: %q", i, w, ansi.Strip(line))
			}
			plain := ansi.Strip(line)
			idx := strings.Index(plain, " │ ")
			if idx < 0 {
				t.Fatalf("row %d missing divider: %q", i, plain)
			}
			divCols[i] = ansi.StringWidth(plain[:idx])
			if strings.Contains(plain, "OLD_LEAK_TOKEN") || strings.Contains(plain, "NEW_LEAK_TOKEN") || strings.Contains(plain, "O │") {
				t.Errorf("row %d leaked truncated intraline segment: %q", i, plain)
			}
		}
		if divCols[0] != divCols[1] {
			t.Errorf("side-by-side divider misaligned across rows: %v", divCols)
		}
	})

	t.Run("ASCII uses ASCII ellipsis and aligns divider", func(t *testing.T) {
		setTranscriptTestColorProfile(t, termenv.Ascii)
		lines := renderDiffDisplay(disp, false, 100)
		for i, line := range lines {
			if strings.Contains(line, "\x1b[") {
				t.Errorf("row %d emitted ANSI in ASCII mode: %q", i, line)
			}
			if strings.Contains(line, "…") {
				t.Errorf("row %d emitted Unicode ellipsis in ASCII mode: %q", i, line)
			}
			if w := ansi.StringWidth(line); w != 100 {
				t.Errorf("row %d width = %d, want exact 100: %q", i, w, line)
			}
		}
		if !strings.Contains(lines[0], "...") {
			t.Errorf("expected ASCII '...' ellipsis on truncated row: %q", lines[0])
		}
	})
}

func TestNarrowWidthSafetyAcrossRenderers(t *testing.T) {
	for _, profile := range []termenv.Profile{termenv.TrueColor, termenv.Ascii} {
		setTranscriptTestColorProfile(t, profile)
		for _, w := range []int{1, 2, 3, 4, 5, 8} {
			// read
			readSnap := makeToolSnapshot("read", `{"filename":"a.go"}`, "package main\nfunc main() {}\n", "", transcript.StateSucceeded, &transcript.ToolDisplay{
				Kind: "file",
				File: &transcript.ToolFileDisplay{Path: "a.go", StartLine: 1, EndLine: 2, TotalLines: 2},
			})
			if r, err := renderTranscriptWithState(readSnap, w, "", map[string]bool{"tool-1": true}, nil); err != nil {
				t.Fatalf("read width=%d profile=%v: %v", w, profile, err)
			} else {
				assertLinesFitWidth(t, r.Content, w)
			}

			// unified diff
			diffSnap := makeToolSnapshot("edit_file", `{"filename":"a.go"}`, `{"status":"success"}`, "", transcript.StateSucceeded, &transcript.ToolDisplay{
				Kind: "diff",
				Diff: &transcript.ToolDiffDisplay{Path: "a.go", Operation: "edit", OldStartLine: 1, NewStartLine: 1, OldText: "old line\n", NewText: "new line\n", LinesAdded: 1, LinesRemoved: 1},
			})
			if r, err := renderTranscriptWithState(diffSnap, w, "", map[string]bool{"tool-1": true}, nil); err != nil {
				t.Fatalf("diff width=%d profile=%v: %v", w, profile, err)
			} else {
				assertLinesFitWidth(t, r.Content, w)
			}

			// grep
			grepSnap := makeToolSnapshot("grep", `{"args":["foo","a.go"]}`, `{"status":"success","stdout":"a.go:12345:matching line text\n"}`, "", transcript.StateSucceeded, nil)
			if r, err := renderTranscriptWithState(grepSnap, w, "", map[string]bool{"tool-1": true}, nil); err != nil {
				t.Fatalf("grep width=%d profile=%v: %v", w, profile, err)
			} else {
				assertLinesFitWidth(t, r.Content, w)
			}

			// git status (including multi-byte UTF-8 line)
			gitSnap := makeToolSnapshot("git", `{"args":["status","--short"]}`, `{"status":"success","stdout":" M a.go\n日本語.txt\n"}`, "", transcript.StateSucceeded, nil)
			if r, err := renderTranscriptWithState(gitSnap, w, "", map[string]bool{"tool-1": true}, nil); err != nil {
				t.Fatalf("git status width=%d profile=%v: %v", w, profile, err)
			} else {
				assertLinesFitWidth(t, r.Content, w)
			}
		}
	}
}

func TestGrepMultiFileTruncationCountAccuracy(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.Ascii)
	var sb strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&sb, "pkg/file_%03d.go:10:match %d\n", i, i)
	}
	result := fmt.Sprintf(`{"status":"success","stdout":%q}`, sb.String())
	snap := makeToolSnapshot("grep", `{"args":["match","pkg/"]}`, result, "", transcript.StateSucceeded, nil)

	rendered, err := renderTranscriptWithState(snap, 80, "", map[string]bool{"tool-1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertLinesFitWidth(t, rendered.Content, 80)
	// 100 files × (1 header + 1 match) = 200 lines; maxOutputDisplayLines = 120 -> 60 files (60 matches) shown, 40 remaining.
	if !strings.Contains(rendered.Content, "+40 more matches") {
		t.Fatalf("expected '+40 more matches' footer, got:\n%s", rendered.Content)
	}
}
