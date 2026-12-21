package component

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestDirBrowserNavigationFilterHiddenHomeAndSelect(t *testing.T) {
	m := NewDirBrowserModel("", false)
	m.Width = 72
	m.Height = 9

	loadCmd := m.LoadCmd("")
	if loadCmd == nil {
		t.Fatal("LoadCmd returned nil")
	}
	loadMsg, ok := loadCmd().(DirBrowserLoadMsg)
	if !ok || loadMsg.Path != "" || loadMsg.ShowHidden {
		t.Fatalf("initial loadMsg = %+v", loadMsg)
	}

	m, _ = m.Update(DirBrowserLoadedMsg{
		Request: loadMsg.Request,
		Path:    "/home/alice",
		Parent:  "/home",
		Home:    "/home/alice",
		Entries: []DirBrowserEntry{
			{Name: "alpha", Path: "/home/alice/alpha"},
			{Name: "notes", Path: "/home/alice/notes"},
			{Name: "Workspace", Path: "/home/alice/Workspace"},
		},
	})

	view := ansi.Strip(m.View())
	if !strings.Contains(view, "✓ Use this directory") || !strings.Contains(view, "+ New directory") || !strings.Contains(view, "..") || !strings.Contains(view, "Workspace/") {
		t.Fatalf("unexpected initial view:\n%s", view)
	}

	// Enter on row 0 selects current directory.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	selMsg, ok := cmd().(DirBrowserSelectMsg)
	if !ok || selMsg.Directory != "/home/alice" {
		t.Fatalf("row 0 select = %#v, want /home/alice", selMsg)
	}

	// Row 1 is "+ New directory", row 2 is "..". Down twice -> "..", Enter navigates to parent.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	parentLoad, ok := cmd().(DirBrowserLoadMsg)
	if !ok || parentLoad.Path != "/home" {
		t.Fatalf("parent load = %#v, want /home", parentLoad)
	}

	// Reset selection to Workspace/ (row 5: Use, New, .., alpha, notes, Workspace) and press Right to descend.
	m.Selected = 5
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	subLoad, ok := cmd().(DirBrowserLoadMsg)
	if !ok || subLoad.Path != "/home/alice/Workspace" {
		t.Fatalf("right descend = %#v, want /home/alice/Workspace", subLoad)
	}

	// '.' toggles ShowHidden and reloads.
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'.'}})
	hiddenLoad, ok := cmd().(DirBrowserLoadMsg)
	if !ok || !hiddenLoad.ShowHidden || !m.ShowHidden {
		t.Fatalf("hidden toggle load = %#v ShowHidden=%v", hiddenLoad, m.ShowHidden)
	}

	// '~' jumps to Home.
	m.Path = "/srv/other"
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'~'}})
	homeLoad, ok := cmd().(DirBrowserLoadMsg)
	if !ok || homeLoad.Path != "/home/alice" {
		t.Fatalf("home jump = %#v, want /home/alice", homeLoad)
	}

	// Printable 'n' must filter subdirectories (NOT trigger mkdir).
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if m.CreatingDir || m.Filter != "n" {
		t.Fatalf("printable 'n' should filter, got CreatingDir=%v Filter=%q", m.CreatingDir, m.Filter)
	}
	// Rows: Use current + New directory + notes/
	if len(m.visibleRows()) != 3 {
		t.Fatalf("filter='n' rows=%+v, want 3", m.visibleRows())
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEscape})

	// Typing filters subdirectories; Esc clears filter first instead of closing.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("work")})
	if m.Filter != "work" || len(m.visibleRows()) != 3 { // Use current + New dir + Workspace/
		t.Fatalf("filter='work' rows=%+v", m.visibleRows())
	}
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEscape})
	if cmd != nil || m.Filter != "" {
		t.Fatalf("Esc with filter should clear filter without closing: cmd=%v filter=%q", cmd, m.Filter)
	}

	// Typing direct path starting with '/' + Enter jumps directly.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/srv/repo")})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	jumpLoad, ok := cmd().(DirBrowserLoadMsg)
	if !ok || jumpLoad.Path != "/srv/repo" || m.Filter != "" {
		t.Fatalf("direct path jump = %#v filter=%q", jumpLoad, m.Filter)
	}
}

func TestDirBrowserRecentTabAutoSelectSwitchFilterAndDirectJump(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	m := NewDirBrowserModel("", false)
	m.Width = 80
	m.Height = 10
	m.CurrentDirectory = "/home/alice/proj-b"
	m.Now = func() time.Time { return now }

	// Deliver recent dirs -> auto-switches to Recent tab.
	m, _ = m.Update(DirBrowserRecentLoadedMsg{
		Request: m.Request,
		Home:    "/home/alice",
		Entries: []DirBrowserRecentEntry{
			{
				Path:         "/home/alice/proj-a",
				SessionCount: 3,
				ActiveCount:  1,
				RunningCount: 1,
				LastUsedAt:   now.Add(-5 * time.Minute),
				LatestTitle:  "Fix auth bug",
			},
			{
				Path:         "/home/alice/proj-b",
				SessionCount: 1,
				LastUsedAt:   now.Add(-2 * time.Hour),
				LatestTitle:  "Refactor parser",
			},
		},
	})
	if m.Tab != DirBrowserTabRecent {
		t.Fatalf("expected auto-switch to DirBrowserTabRecent, got %v", m.Tab)
	}

	view := ansi.Strip(m.View())
	for _, want := range []string{
		"Working Directory  [Recent]  Browse",
		"~/proj-a",
		"● running",
		"3 sessions",
		"5m ago",
		"~/proj-b (current)",
		"1 session",
		"2h ago",
		"Browse filesystem…",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("Recent view missing %q:\n%s", want, view)
		}
	}

	// Enter on row 0 selects /home/alice/proj-a.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	sel, ok := cmd().(DirBrowserSelectMsg)
	if !ok || sel.Directory != "/home/alice/proj-a" {
		t.Fatalf("Enter on recent row 0 = %#v, want /home/alice/proj-a", sel)
	}

	// Filter by title ("parser") narrows to proj-b + Browse filesystem….
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("parser")})
	if len(m.visibleRows()) != 2 {
		t.Fatalf("filtered recent rows = %+v, want 2", m.visibleRows())
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEscape})
	if m.Filter != "" {
		t.Fatalf("Esc did not clear filter: %q", m.Filter)
	}

	// Selecting pinned "Browse filesystem…" switches to Browse tab.
	m.Selected = 2
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.Tab != DirBrowserTabBrowse {
		t.Fatalf("Enter on Browse filesystem… did not switch to Browse: tab=%v", m.Tab)
	}
	if !strings.Contains(ansi.Strip(m.View()), "Working Directory  Recent  [Browse]") {
		t.Fatalf("Browse header missing tab indicator:\n%s", ansi.Strip(m.View()))
	}

	// Tab switches back to Recent, and Tab again switches to Browse.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.Tab != DirBrowserTabRecent {
		t.Fatalf("Tab from Browse did not switch to Recent: tab=%v", m.Tab)
	}
	// Typing direct path /srv/code + Enter in Recent jumps to Browse and loads it.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/srv/code")})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.Tab != DirBrowserTabBrowse {
		t.Fatalf("direct jump from Recent should switch to Browse: tab=%v", m.Tab)
	}
	loadMsg, ok := cmd().(DirBrowserLoadMsg)
	if !ok || loadMsg.Path != "/srv/code" {
		t.Fatalf("direct jump load = %#v, want /srv/code", loadMsg)
	}

	// Empty recent dirs keeps browser on Browse tab.
	empty := NewDirBrowserModel("", true)
	empty, _ = empty.Update(DirBrowserRecentLoadedMsg{Request: empty.Request, Home: "/home/alice"})
	if empty.Tab != DirBrowserTabBrowse {
		t.Fatalf("empty recent dirs should stay on Browse, got %v", empty.Tab)
	}
}

func TestDirBrowserMkdirFlowValidationCancelAndSuccess(t *testing.T) {
	m := NewDirBrowserModel("/home/alice", true)
	m.Width = 76
	m.Height = 10
	m, _ = m.Update(DirBrowserLoadedMsg{
		Request: m.Request,
		Path:    "/home/alice",
		Parent:  "/home",
		Home:    "/home/alice",
		Entries: []DirBrowserEntry{{Name: "existing", Path: "/home/alice/existing"}},
	})

	// Ctrl+N enters CreatingDir mode.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	if !m.CreatingDir {
		t.Fatal("Ctrl+N did not enter CreatingDir mode")
	}
	if !strings.Contains(ansi.Strip(m.View()), "New directory in ~/.") && !strings.Contains(ansi.Strip(m.View()), "New directory in ~/:") {
		t.Fatalf("CreatingDir prompt missing in view:\n%s", ansi.Strip(m.View()))
	}

	// Esc in CreatingDir cancels creation WITHOUT triggering Required warning.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEscape})
	if m.CreatingDir || cmd != nil || m.Warning != "" {
		t.Fatalf("Esc in CreatingDir: creating=%v cmd=%v warning=%q", m.CreatingDir, cmd, m.Warning)
	}

	// Selecting row 1 ("+ New directory") + Enter also opens CreatingDir mode.
	m.Selected = 1
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !m.CreatingDir {
		t.Fatal("Enter on + New directory did not enter CreatingDir mode")
	}

	// Validation rejects empty, ".", "..", and path separators.
	for _, bad := range []string{"", ".", "..", "a/b", "a\\b"} {
		m.NewDirName = bad
		m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if cmd != nil || !m.CreatingDir || m.Warning == "" {
			t.Fatalf("bad name %q: cmd=%v creating=%v warning=%q", bad, cmd, m.CreatingDir, m.Warning)
		}
	}

	// Valid name + Enter emits DirBrowserMkdirMsg.
	m.NewDirName = ""
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("new-app")})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("valid mkdir Enter emitted nil cmd")
	}
	mkdirMsg, ok := cmd().(DirBrowserMkdirMsg)
	if !ok || mkdirMsg.Parent != "/home/alice" || mkdirMsg.Name != "new-app" {
		t.Fatalf("mkdirMsg = %#v, want parent=/home/alice name=new-app", mkdirMsg)
	}

	// Error response keeps CreatingDir open with warning.
	m, cmd = m.Update(DirBrowserMkdirResultMsg{Request: mkdirMsg.Request, Err: errors.New("already exists")})
	if cmd != nil || !m.CreatingDir || !strings.Contains(m.Warning, "already exists") {
		t.Fatalf("mkdir error state: cmd=%v creating=%v warning=%q", cmd, m.CreatingDir, m.Warning)
	}

	// Success response closes CreatingDir and emits DirBrowserLoadMsg for the new dir.
	m, cmd = m.Update(DirBrowserMkdirResultMsg{Request: mkdirMsg.Request, Path: "/home/alice/new-app"})
	if m.CreatingDir || m.NewDirName != "" {
		t.Fatalf("mkdir success did not clear creating state: creating=%v name=%q", m.CreatingDir, m.NewDirName)
	}
	if cmd == nil {
		t.Fatal("mkdir success did not emit LoadCmd")
	}
	loadNew, ok := cmd().(DirBrowserLoadMsg)
	if !ok || loadNew.Path != "/home/alice/new-app" {
		t.Fatalf("mkdir success load = %#v, want /home/alice/new-app", loadNew)
	}
}

func TestDirBrowserRequiredEscGuardAndNonRequiredClose(t *testing.T) {
	// Required=true: Esc must NOT close and must display notification.
	req := NewDirBrowserModel("", true)
	req.Width = 80
	req.Height = 6
	req, cmd := req.Update(tea.KeyMsg{Type: tea.KeyEscape})
	if cmd != nil {
		t.Fatalf("Esc when Required=true emitted cmd %T, want nil", cmd())
	}
	if req.Warning != DirBrowserRequiredNotice {
		t.Fatalf("Warning = %q, want %q", req.Warning, DirBrowserRequiredNotice)
	}
	if !strings.Contains(ansi.Strip(req.View()), "working directory") {
		t.Fatalf("Required Esc warning not shown in View():\n%s", ansi.Strip(req.View()))
	}

	// Required=false: Esc emits DirBrowserCloseMsg.
	opt := NewDirBrowserModel("/work/a", false)
	opt, cmd = opt.Update(tea.KeyMsg{Type: tea.KeyEscape})
	if cmd == nil {
		t.Fatal("Esc when Required=false emitted nil cmd")
	}
	if _, ok := cmd().(DirBrowserCloseMsg); !ok {
		t.Fatalf("Esc when Required=false emitted %T, want DirBrowserCloseMsg", cmd())
	}
}

func TestDirBrowserStrictWidthAndHeightCapsAndErrorDisplay(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	m := NewDirBrowserModel("/home/alice", false)
	m.Now = func() time.Time { return now }
	m.Entries = []DirBrowserEntry{
		{Name: "very-long-directory-name-that-should-truncate-cleanly", Path: "/home/alice/long"},
		{Name: "dir2", Path: "/home/alice/dir2"},
		{Name: "dir3", Path: "/home/alice/dir3"},
		{Name: "dir4", Path: "/home/alice/dir4"},
	}
	m.Recent = []DirBrowserRecentEntry{
		{Path: "/home/alice/very-long-project-path-that-must-truncate", SessionCount: 4, RunningCount: 1, ActiveCount: 1, LastUsedAt: now.Add(-10 * time.Minute)},
		{Path: "/home/alice/short", SessionCount: 1, LastUsedAt: now.Add(-3 * time.Hour)},
	}
	m, _ = m.Update(DirBrowserLoadedMsg{Request: m.Request, Err: errors.New("permission denied")})
	if !strings.Contains(m.Warning, "permission denied") {
		t.Fatalf("expected permission denied warning, got %q", m.Warning)
	}

	modes := []struct {
		name     string
		tab      DirBrowserTab
		creating bool
	}{
		{name: "browse", tab: DirBrowserTabBrowse, creating: false},
		{name: "browse_creating", tab: DirBrowserTabBrowse, creating: true},
		{name: "recent", tab: DirBrowserTabRecent, creating: false},
	}
	for _, mode := range modes {
		m.Tab = mode.tab
		m.CreatingDir = mode.creating
		m.NewDirName = "very-long-new-directory-name-being-typed"
		for _, w := range []int{24, 40, 80} {
			for _, h := range []int{1, 2, 3, 5} {
				m.Width = w
				m.Height = h
				view := m.View()
				lines := strings.Split(view, "\n")
				if len(lines) > h {
					t.Fatalf("mode=%s w=%d h=%d emitted %d lines > %d", mode.name, w, h, len(lines), h)
				}
				for i, line := range lines {
					if sw := ansi.StringWidth(line); sw > w {
						t.Fatalf("mode=%s w=%d h=%d line %d width %d > %d: %q", mode.name, w, h, i, sw, w, ansi.Strip(line))
					}
				}
			}
		}
	}
}
