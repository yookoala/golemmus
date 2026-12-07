package component

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestGroupTranscriptItemsCategoriesAndBoundaries(t *testing.T) {
	items := []transcript.Item{
		{ID: "t1", TurnID: "turn-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c1", Name: "read", Arguments: `{"filename":"pkg/a.go"}`}},
		{ID: "t2", TurnID: "turn-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c2", Name: "grep", Arguments: `{"pattern":"foo"}`}},
		// Different category starts a new group.
		{ID: "t3", TurnID: "turn-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c3", Name: "edit_file", Arguments: `{"filename":"pkg/a.go"}`}},
		{ID: "t4", TurnID: "turn-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c4", Name: "write_file", Arguments: `{"filename":"pkg/b.go"}`}},
		// Non-tool item breaks consecutive runs.
		{ID: "txt1", TurnID: "turn-1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "done"},
		// Standalone tool call stays ungrouped.
		{ID: "t5", TurnID: "turn-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c5", Name: "bash", Arguments: `{"command":"ls"}`}},
		// Different turn breaks consecutive runs even for same category.
		{ID: "t6", TurnID: "turn-2", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c6", Name: "bash", Arguments: `{"command":"pwd"}`}},
		{ID: "t7", TurnID: "turn-2", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c7", Name: "git", Arguments: `{"args":"status"}`}},
		// Custom tools only group when names match.
		{ID: "t8", TurnID: "turn-2", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c8", Name: "mcp_fetch"}},
		{ID: "t9", TurnID: "turn-2", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c9", Name: "mcp_fetch"}},
		{ID: "t10", TurnID: "turn-2", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c10", Name: "mcp_other"}},
	}

	blocks := groupTranscriptItems(items)
	if len(blocks) != 7 {
		t.Fatalf("got %d blocks, want 7", len(blocks))
	}
	if blocks[0].Group == nil || blocks[0].Group.ID != "group:t1" || blocks[0].Group.Category != toolCategoryExplore || len(blocks[0].Group.Items) != 2 {
		t.Fatalf("block 0 = %+v, want explore group of 2", blocks[0])
	}
	if blocks[1].Group == nil || blocks[1].Group.ID != "group:t3" || blocks[1].Group.Category != toolCategoryEdit || len(blocks[1].Group.Items) != 2 {
		t.Fatalf("block 1 = %+v, want edit group of 2", blocks[1])
	}
	if blocks[2].Item == nil || blocks[2].Item.ID != "txt1" {
		t.Fatalf("block 2 = %+v, want assistant text", blocks[2])
	}
	if blocks[3].Item == nil || blocks[3].Item.ID != "t5" {
		t.Fatalf("block 3 = %+v, want standalone bash t5", blocks[3])
	}
	if blocks[4].Group == nil || blocks[4].Group.ID != "group:t6" || blocks[4].Group.Category != toolCategoryCommand || len(blocks[4].Group.Items) != 2 {
		t.Fatalf("block 4 = %+v, want command group of 2", blocks[4])
	}
	if blocks[5].Group == nil || blocks[5].Group.ID != "group:t8" || blocks[5].Group.Category != toolCategoryOther || blocks[5].Group.ToolName != "mcp_fetch" {
		t.Fatalf("block 5 = %+v, want custom mcp_fetch group", blocks[5])
	}
	if blocks[6].Item == nil || blocks[6].Item.ID != "t10" {
		t.Fatalf("block 6 = %+v, want standalone custom mcp_other", blocks[6])
	}
}

func TestToolGroupSummaryFormattingAndDeduplication(t *testing.T) {
	// 4 distinct files -> truncated with +1 more; malformed JSON ignored gracefully.
	editGroup := toolGroupBlock{
		ID:       "group:e1",
		Category: toolCategoryEdit,
		Items: []transcript.Item{
			{ID: "e1", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "edit_file", Arguments: `{"filename":"dir/a.go"}`}},
			{ID: "e2", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "edit_file", Arguments: `{"filename":"dir/a.go"}`}},
			{ID: "e3", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "write_file", Arguments: `{"path":"dir/b.go"}`}},
			{ID: "e4", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "append_file", Arguments: `{"file_path":"dir/c.go"}`}},
			{ID: "e5", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "delete_file", Arguments: `{"filename":"dir/d.go"}`}},
			{ID: "e6", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "edit_file", Arguments: `{not-json`}},
		},
	}
	got := ansi.Strip(toolGroupSummary(editGroup, "⠋", false))
	want := "● Edited 4 files (6 edits) (a.go, b.go, c.go, +1 more)"
	if got != want {
		t.Fatalf("edit summary = %q, want %q", got, want)
	}

	// Explore group with files + search.
	exploreGroup := toolGroupBlock{
		ID:       "group:r1",
		Category: toolCategoryExplore,
		Items: []transcript.Item{
			{ID: "r1", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "read", Arguments: `{"filename":"x.go"}`}},
			{ID: "r2", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "read", Arguments: `{"filename":"y.go"}`}},
			{ID: "r3", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "grep", Arguments: `{"pattern":"TODO"}`}},
		},
	}
	gotExplore := ansi.Strip(toolGroupSummary(exploreGroup, "⠋", true))
	wantExplore := "● Explored 2 files, 1 search (x.go, y.go)"
	if gotExplore != wantExplore {
		t.Fatalf("explore summary = %q, want %q", gotExplore, wantExplore)
	}

	// Running command group.
	cmdGroup := toolGroupBlock{
		ID:       "group:c1",
		Category: toolCategoryCommand,
		Items: []transcript.Item{
			{ID: "c1", State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{Name: "bash"}},
			{ID: "c2", State: transcript.StateRunning, Tool: &transcript.ToolInvocation{Name: "bash"}},
		},
	}
	gotCmd := ansi.Strip(toolGroupSummary(cmdGroup, "⠙", false))
	wantCmd := "⠙ Running 2 commands..."
	if gotCmd != wantCmd {
		t.Fatalf("running command summary = %q, want %q", gotCmd, wantCmd)
	}
}

func TestRenderTranscriptWithToolGroupsCollapseExpandCacheAndFailure(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	snapshot := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateRunning}},
		Items: []transcript.Item{
			{ID: "r1", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c1", Name: "read", Arguments: `{"filename":"a.go"}`, Intent: `Read file "a.go"`, Result: "package a"}},
			{ID: "r2", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded, Tool: &transcript.ToolInvocation{CallID: "c2", Name: "read", Arguments: `{"filename":"b.go"}`, Intent: `Read file "b.go"`, Result: "package b"}},
			{ID: "cmd1", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindToolInvocation, State: transcript.StateRunning, Tool: &transcript.ToolInvocation{CallID: "c3", Name: "bash", Intent: `Run "go test"`}},
			{ID: "cmd2", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindToolInvocation, State: transcript.StateRunning, Tool: &transcript.ToolInvocation{CallID: "c4", Name: "bash", Intent: `Run "go vet"`}},
		},
	}

	var cache transcriptRenderCache
	rendered, err := renderTranscriptWithOptions(snapshot, 80, "", nil, nil, &cache, transcriptRenderOptions{
		runner:     "⠋",
		groupTools: true,
	})
	if err != nil {
		t.Fatalf("render grouped transcript: %v", err)
	}
	visible := ansi.Strip(rendered.Content)
	if !strings.Contains(visible, "▎ ● Explored 2 files (a.go, b.go)") {
		t.Fatalf("missing collapsed explore group: %q", visible)
	}
	if !strings.Contains(visible, "▎ ⠋ Running 2 commands...") {
		t.Fatalf("missing running command group: %q", visible)
	}
	if strings.Contains(visible, "▸") || strings.Contains(visible, "▾") {
		t.Fatalf("tool groups should not render chevrons: %q", visible)
	}
	// Two consecutive collapsed tool groups must have 0 blank rows between them.
	if strings.Contains(visible, "Explored 2 files (a.go, b.go)\n\n") {
		t.Fatalf("expected 0 blank rows between consecutive collapsed groups, got: %q", visible)
	}
	if _, ok := rendered.ItemRows["group:r1"]; !ok {
		t.Fatalf("missing ItemRows span for group:r1: %+v", rendered.ItemRows)
	}
	if _, ok := rendered.ItemRows["r1"]; ok {
		t.Fatalf("collapsed child r1 should not appear in ItemRows: %+v", rendered.ItemRows)
	}

	// Advancing spinner frame invalidates only the running command group, not completed explore group.
	exploreKeyBefore := cache.groups["group:r1"].key
	cmdKeyBefore := cache.groups["group:cmd1"].key
	rendered2, err := renderTranscriptWithOptions(snapshot, 80, "", nil, nil, &cache, transcriptRenderOptions{
		runner:     "⠙",
		groupTools: true,
	})
	if err != nil {
		t.Fatalf("re-render grouped transcript: %v", err)
	}
	if cache.groups["group:r1"].key != exploreKeyBefore {
		t.Fatalf("completed group cache key changed on spinner tick")
	}
	if cache.groups["group:cmd1"].key == cmdKeyBefore {
		t.Fatalf("running group cache key did not invalidate on spinner tick")
	}
	if !strings.Contains(ansi.Strip(rendered2.Content), "▎ ⠙ Running 2 commands...") {
		t.Fatalf("running group did not advance spinner frame: %q", ansi.Strip(rendered2.Content))
	}

	// Expanding group:r1 exposes children in ItemRows, and focusing child r1 renders ▌ on its focused row.
	renderedExp, err := renderTranscriptWithOptions(snapshot, 80, "r1", map[string]bool{"group:r1": true, "r1": true}, nil, &cache, transcriptRenderOptions{
		runner:     "⠙",
		groupTools: true,
		focusedRow: 2,
		showFocus:  true,
	})
	if err != nil {
		t.Fatalf("render expanded group: %v", err)
	}
	expVisible := ansi.Strip(renderedExp.Content)
	if !strings.Contains(expVisible, "▎ ● Explored 2 files (a.go, b.go)") {
		t.Fatalf("missing expanded header on group:r1: %q", expVisible)
	}
	if !strings.Contains(expVisible, `█   ● Read file "a.go"`) || !strings.Contains(expVisible, "▌   Arguments:") || !strings.Contains(expVisible, "package a") {
		t.Fatalf("expanded child r1 missing selected focus edge or details:\n%s", expVisible)
	}
	if _, ok := renderedExp.ItemRows["r1"]; !ok {
		t.Fatalf("expected child r1 in ItemRows when group expanded: %+v", renderedExp.ItemRows)
	}
	if _, ok := renderedExp.ItemRows["r2"]; !ok {
		t.Fatalf("expected child r2 in ItemRows when group expanded: %+v", renderedExp.ItemRows)
	}

	// Failed group auto-expands by default, and can be explicitly collapsed via expandedItems[id]=false.
	snapshot.Items[1].State = transcript.StateFailed
	snapshot.Items[1].Tool.Error = "permission denied"
	renderedFail, err := renderTranscriptWithOptions(snapshot, 80, "", nil, nil, &cache, transcriptRenderOptions{
		runner:     "⠙",
		groupTools: true,
	})
	if err != nil {
		t.Fatalf("render failed group: %v", err)
	}
	failVisible := ansi.Strip(renderedFail.Content)
	if !strings.Contains(failVisible, "▎ ● Explored 2 files (1 failed) (a.go, b.go)") || !strings.Contains(failVisible, "permission denied") {
		t.Fatalf("failed group did not auto-expand with failure details:\n%s", failVisible)
	}
	renderedFailCollapsed, err := renderTranscriptWithOptions(snapshot, 80, "", map[string]bool{"group:r1": false}, nil, &cache, transcriptRenderOptions{
		runner:     "⠙",
		groupTools: true,
	})
	if err != nil {
		t.Fatalf("render explicitly collapsed failed group: %v", err)
	}
	if strings.Contains(ansi.Strip(renderedFailCollapsed.Content), "permission denied") {
		t.Fatalf("explicitly collapsed failed group should hide child details:\n%s", ansi.Strip(renderedFailCollapsed.Content))
	}

	// Narrow width (< 3) and ASCII profile do not panic or overflow.
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.Ascii)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })
	if _, err := renderTranscriptWithOptions(snapshot, 2, "", map[string]bool{"group:r1": true}, nil, nil, transcriptRenderOptions{
		runner:     "⠋",
		groupTools: true,
	}); err != nil {
		t.Fatalf("narrow ASCII grouped render failed: %v", err)
	}
}
