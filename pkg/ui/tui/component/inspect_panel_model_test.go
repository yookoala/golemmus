package component

import (
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestInspectPanelModel_SkillsViewAndFilter(t *testing.T) {
	home := "/home/alice"
	workDir := "/home/alice/work/app"
	snap := agent.SkillsSnapshot{
		Directory: workDir,
		Home:      home,
		SearchedDirs: []string{
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(workDir, ".golemmus", "skills"),
		},
		Skills: []agent.SkillInspectionEntry{
			{
				Name:        "alpha-skill",
				Description: "Global helper skill",
				Path:        filepath.Join(home, ".agents", "skills", "alpha-skill", "SKILL.md"),
				Scope:       "global",
			},
			{
				Name:        "beta-skill",
				Description: "Project workflow skill",
				Path:        filepath.Join(workDir, ".golemmus", "skills", "beta-skill", "SKILL.md"),
				Scope:       "project",
			},
		},
	}

	m := NewSkillsPanelModel(snap)
	m.SetSize(90, 12)

	view := m.View()
	if !strings.Contains(view, "Skills (2)") {
		t.Fatalf("header missing skill count:\n%s", view)
	}
	if !strings.Contains(view, "~/work/app") {
		t.Fatalf("header missing shortened workdir:\n%s", view)
	}
	if !strings.Contains(view, "[global]") || !strings.Contains(view, "[project]") {
		t.Fatalf("rows missing scope badges:\n%s", view)
	}
	if !strings.Contains(view, "~/.agents/skills/alpha-skill/SKILL.md") {
		t.Fatalf("detail line missing shortened skill path:\n%s", view)
	}

	// Move down with j (filter empty) selects beta-skill.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if m.Selected != 1 {
		t.Fatalf("Selected after j = %d, want 1", m.Selected)
	}
	if !strings.Contains(m.View(), "~/work/app/.golemmus/skills/beta-skill/SKILL.md") {
		t.Fatalf("detail line did not update on selection:\n%s", m.View())
	}

	// Type filter "proj" -> filters by scope/description to beta-skill only.
	for _, r := range "proj" {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if got := len(m.FilteredItems()); got != 1 || m.FilteredItems()[0].Name != "beta-skill" {
		t.Fatalf("FilteredItems(%q) = %+v, want [beta-skill]", m.Filter, m.FilteredItems())
	}

	// First Esc clears filter rather than closing.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.Filter != "" {
		t.Fatalf("Filter after first Esc = %q, want empty", m.Filter)
	}
	if cmd != nil {
		t.Fatalf("first Esc emitted cmd %v, want nil", cmd)
	}

	// Second Esc emits InspectPanelCloseMsg.
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("second Esc did not emit close cmd")
	}
	if _, ok := cmd().(InspectPanelCloseMsg); !ok {
		t.Fatalf("second Esc cmd msg = %T, want InspectPanelCloseMsg", cmd())
	}
}

func TestInspectPanelModel_SkillsEmptyState(t *testing.T) {
	home := "/home/alice"
	workDir := "/home/alice/work/app"
	snap := agent.SkillsSnapshot{
		Directory: workDir,
		Home:      home,
		SearchedDirs: []string{
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(workDir, ".golemmus", "skills"),
		},
		Skills: nil,
	}

	m := NewSkillsPanelModel(snap)
	m.SetSize(80, 12)
	view := m.View()
	if !strings.Contains(view, "No skills loaded.") {
		t.Fatalf("empty skills view missing empty-state message:\n%s", view)
	}
	if !strings.Contains(view, "~/.agents/skills") || !strings.Contains(view, "~/work/app/.golemmus/skills") {
		t.Fatalf("empty skills view missing searched directories:\n%s", view)
	}
}

func TestInspectPanelModel_ToolsViewAndCloseWithQ(t *testing.T) {
	snap := agent.ToolsSnapshot{
		AgentProfile: "reviewer",
		Executor:     "local",
		Tools: []agent.ToolInspectionEntry{
			{Name: "grep", Description: "Search file contents"},
			{Name: "read", Description: "Read files"},
		},
	}

	m := NewToolsPanelModel(snap)
	m.SetSize(80, 10)
	view := m.View()
	if !strings.Contains(view, "Tools (2)") || !strings.Contains(view, "profile: reviewer") || !strings.Contains(view, "executor: local") {
		t.Fatalf("tools header unexpected:\n%s", view)
	}
	if m.Height() > 10 {
		t.Fatalf("Height() = %d, exceeds MaxHeight 10", m.Height())
	}

	// q closes when filter is empty.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil {
		t.Fatal("q with empty filter did not emit close cmd")
	}
	if _, ok := cmd().(InspectPanelCloseMsg); !ok {
		t.Fatalf("q cmd msg = %T, want InspectPanelCloseMsg", cmd())
	}
}
