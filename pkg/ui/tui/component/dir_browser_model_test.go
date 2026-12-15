package component

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestDirBrowserNavigationFilterHiddenHomeAndSelect(t *testing.T) {
	m := NewDirBrowserModel("", false)
	m.Width = 72
	m.Height = 8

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
			{Name: "Workspace", Path: "/home/alice/Workspace"},
		},
	})

	view := ansi.Strip(m.View())
	if !strings.Contains(view, "✓ Use this directory") || !strings.Contains(view, "..") || !strings.Contains(view, "Workspace/") {
		t.Fatalf("unexpected initial view:\n%s", view)
	}

	// Enter on row 0 selects current directory.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	selMsg, ok := cmd().(DirBrowserSelectMsg)
	if !ok || selMsg.Directory != "/home/alice" {
		t.Fatalf("row 0 select = %#v, want /home/alice", selMsg)
	}

	// Down to "..", Enter navigates to parent.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	parentLoad, ok := cmd().(DirBrowserLoadMsg)
	if !ok || parentLoad.Path != "/home" {
		t.Fatalf("parent load = %#v, want /home", parentLoad)
	}

	// Reset selection to Workspace/ and press Right to descend.
	m.Selected = 3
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

	// Typing filters subdirectories; Esc clears filter first instead of closing.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("work")})
	if m.Filter != "work" || len(m.visibleRows()) != 2 { // Use current + Workspace/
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
	m := NewDirBrowserModel("/home/alice", false)
	m.Entries = []DirBrowserEntry{
		{Name: "very-long-directory-name-that-should-truncate-cleanly", Path: "/home/alice/long"},
		{Name: "dir2", Path: "/home/alice/dir2"},
		{Name: "dir3", Path: "/home/alice/dir3"},
		{Name: "dir4", Path: "/home/alice/dir4"},
	}
	m, _ = m.Update(DirBrowserLoadedMsg{Request: m.Request, Err: errors.New("permission denied")})
	if !strings.Contains(m.Warning, "permission denied") {
		t.Fatalf("expected permission denied warning, got %q", m.Warning)
	}

	for _, w := range []int{24, 40, 80} {
		for _, h := range []int{1, 2, 3, 5} {
			m.Width = w
			m.Height = h
			view := m.View()
			lines := strings.Split(view, "\n")
			if len(lines) > h {
				t.Fatalf("w=%d h=%d emitted %d lines > %d", w, h, len(lines), h)
			}
			for i, line := range lines {
				if sw := ansi.StringWidth(line); sw > w {
					t.Fatalf("w=%d h=%d line %d width %d > %d: %q", w, h, i, sw, w, ansi.Strip(line))
				}
			}
		}
	}
}
