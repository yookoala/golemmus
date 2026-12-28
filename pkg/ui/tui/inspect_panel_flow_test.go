package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type stubInspectClient struct {
	skills agent.SkillsSnapshot
	tools  agent.ToolsSnapshot
}

func (s *stubInspectClient) Send(*agent.Request) error { return nil }

func (s *stubInspectClient) Subscribe() (<-chan *agent.Event, func()) {
	ch := make(chan *agent.Event)
	return ch, func() {}
}

func (s *stubInspectClient) Terminate() {}

func (s *stubInspectClient) SessionSkills(_ context.Context) (agent.SkillsSnapshot, error) {
	return s.skills, nil
}

func (s *stubInspectClient) SessionTools(_ context.Context) (agent.ToolsSnapshot, error) {
	return s.tools, nil
}

func TestSkillsAndToolsInspectFlow(t *testing.T) {
	home := "/home/alice"
	workDir := "/home/alice/work/app"
	stub := &stubInspectClient{
		skills: agent.SkillsSnapshot{
			Directory: workDir,
			Home:      home,
			SearchedDirs: []string{
				filepath.Join(home, ".agents", "skills"),
				filepath.Join(workDir, ".golemmus", "skills"),
			},
			Skills: []agent.SkillInspectionEntry{
				{
					Name:        "alpha",
					Description: "Global helper [v1]",
					Path:        filepath.Join(home, ".agents", "skills", "alpha", "SKILL.md"),
					Scope:       "global",
				},
				{
					Name:        "beta",
					Description: "Project build skill",
					Path:        filepath.Join(workDir, ".golemmus", "skills", "beta", "SKILL.md"),
					Scope:       "project",
				},
			},
		},
		tools: agent.ToolsSnapshot{
			AgentProfile: "reviewer",
			Executor:     "local",
			Tools: []agent.ToolInspectionEntry{
				{Name: "grep", Description: "Search file contents"},
				{Name: "read", Description: "Read files"},
			},
		},
	}

	model := NewBasicStateModel()
	model.Agent = stub
	// Attach a non-nil tailPaging state to verify '[' and ']' are NOT hijacked
	// by transcript paging while InspectPanel is open.
	model.tailPaging = &tailPagingState{}

	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	model = updated.(BasicStateModel)

	// 1. /skills and /tools appear in slash autosuggestions.
	model.InputBox.SetValue("/sk")
	if model.InputBox.PaletteMatchCount() == 0 {
		t.Fatal("expected /skills to match '/sk'")
	}
	model.InputBox.SetValue("/to")
	if model.InputBox.PaletteMatchCount() == 0 {
		t.Fatal("expected /tools to match '/to'")
	}

	// 2. Open SettingsPalette first, then invoke /skills -> dismisses SettingsPalette.
	model, _ = model.openSettingsPalette()
	if !model.SettingsPaletteVisible {
		t.Fatal("expected SettingsPaletteVisible = true")
	}

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/skills"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("submitting /skills returned nil cmd")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)

	if !model.InspectPanelVisible || model.Focus != FocusInspectPanel {
		t.Fatalf("InspectPanel did not open: visible=%t focus=%v", model.InspectPanelVisible, model.Focus)
	}
	if model.SettingsPaletteVisible {
		t.Fatal("opening /skills did not dismiss SettingsPalette")
	}

	// 3. View renders inline below InputBox and respects terminal dimensions.
	view := ansi.Strip(model.View())
	if !strings.Contains(view, "Skills (2)") || !strings.Contains(view, "[project]") {
		t.Fatalf("View missing Skills panel:\n%s", view)
	}
	for _, h := range []int{6, 10, 24} {
		for _, w := range []int{40, 100} {
			m2 := model
			res, _ := m2.Update(tea.WindowSizeMsg{Width: w, Height: h})
			m2 = res.(BasicStateModel)
			v := m2.View()
			rows := strings.Split(v, "\n")
			if len(rows) > h {
				t.Fatalf("width=%d height=%d rows=%d > %d", w, h, len(rows), h)
			}
		}
	}

	// 4. Live filtering with '[' and ']' is NOT hijacked by tailPaging.
	for _, r := range "[v1]" {
		updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		model = updated.(BasicStateModel)
	}
	if model.InspectPanel.Filter != "[v1]" {
		t.Fatalf("InspectPanel.Filter = %q, want %q (tailPaging must not hijack [ or ])", model.InspectPanel.Filter, "[v1]")
	}
	if got := len(model.InspectPanel.FilteredItems()); got != 1 || model.InspectPanel.FilteredItems()[0].Name != "alpha" {
		t.Fatalf("FilteredItems = %+v, want [alpha]", model.InspectPanel.FilteredItems())
	}

	// 5. First Esc clears filter; second Esc closes panel and restores FocusInputBox.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if !model.InspectPanelVisible || model.InspectPanel.Filter != "" {
		t.Fatalf("first Esc should clear filter only: visible=%t filter=%q", model.InspectPanelVisible, model.InspectPanel.Filter)
	}
	updated, closeCmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if closeCmd != nil {
		updated, _ = model.Update(closeCmd())
		model = updated.(BasicStateModel)
	}
	if model.InspectPanelVisible || model.Focus != FocusInputBox {
		t.Fatalf("second Esc did not close panel: visible=%t focus=%v", model.InspectPanelVisible, model.Focus)
	}

	// 6. Submitting /tools opens Tools panel and Ctrl+C is NOT blocked by quitBlockerReason.
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/tools"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("submitting /tools returned nil cmd")
	}
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if !model.InspectPanelVisible || model.Focus != FocusInspectPanel {
		t.Fatalf("Tools panel did not open: visible=%t focus=%v", model.InspectPanelVisible, model.Focus)
	}
	toolsView := ansi.Strip(model.View())
	if !strings.Contains(toolsView, "Tools (2)") || !strings.Contains(toolsView, "profile: reviewer") || !strings.Contains(toolsView, "executor: local") {
		t.Fatalf("Tools view unexpected:\n%s", toolsView)
	}
	if reason := model.quitBlockerReason(); reason != "" {
		t.Fatalf("quitBlockerReason() = %q while InspectPanelVisible, want empty", reason)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	model = updated.(BasicStateModel)
	if model.ForceQuitPromptVisible {
		t.Fatal("Ctrl+C opened ForceQuitPrompt while InspectPanelVisible, want normal quit confirmation")
	}
	if model.quitConfirmShortcut != "Ctrl+C" {
		t.Fatalf("quitConfirmShortcut = %q, want %q", model.quitConfirmShortcut, "Ctrl+C")
	}
}

func TestSkillsInspectFlow_EmptyState(t *testing.T) {
	home := "/home/alice"
	workDir := "/home/alice/work/empty"
	stub := &stubInspectClient{
		skills: agent.SkillsSnapshot{
			Directory: workDir,
			Home:      home,
			SearchedDirs: []string{
				filepath.Join(home, ".agents", "skills"),
				filepath.Join(workDir, ".golemmus", "skills"),
			},
			Skills: nil,
		},
	}

	model := NewBasicStateModel()
	model.Agent = stub
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	model = updated.(BasicStateModel)

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/skills"})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)

	view := ansi.Strip(model.View())
	if !strings.Contains(view, "No skills loaded.") || !strings.Contains(view, "~/work/empty/.golemmus/skills") {
		t.Fatalf("empty /skills view missing expected text:\n%s", view)
	}
}

func TestBasicStateModel_SyncSessionSkillsPopulatesInputBoxAndIgnoresStale(t *testing.T) {
	stub := &stubInspectClient{
		skills: agent.SkillsSnapshot{
			Skills: []agent.SkillInspectionEntry{
				{Name: "alpha", Description: "Alpha skill", Scope: "project"},
				{Name: "beta", Description: "Beta skill", Scope: "global"},
			},
		},
	}

	model := NewBasicStateModel()
	model.Agent = stub
	model.SessionID = "sess-1"

	updated, _ := model.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	model = updated.(BasicStateModel)

	if !model.SkillsLoaded {
		t.Fatal("expected SkillsLoaded = true after first Update")
	}
	if len(model.InputBox.Skills) != 2 || model.InputBox.Skills[0].Name != "alpha" {
		t.Fatalf("InputBox.Skills = %+v, want [alpha beta]", model.InputBox.Skills)
	}

	// Stale sequence number or mismatched session ID must be ignored.
	model.skillsLoadSeq = 5
	updated, _ = model.Update(inputSkillsLoadedMsg{
		sessionID: "sess-1",
		seq:       4,
		skills:    []agent.SkillInspectionEntry{{Name: "stale"}},
	})
	model = updated.(BasicStateModel)
	if len(model.InputBox.Skills) != 2 || model.InputBox.Skills[0].Name != "alpha" {
		t.Fatalf("stale seq overwrote InputBox.Skills: %+v", model.InputBox.Skills)
	}

	updated, _ = model.Update(inputSkillsLoadedMsg{
		sessionID: "other-session",
		seq:       5,
		skills:    []agent.SkillInspectionEntry{{Name: "wrong-session"}},
	})
	model = updated.(BasicStateModel)
	if len(model.InputBox.Skills) != 2 || model.InputBox.Skills[0].Name != "alpha" {
		t.Fatalf("mismatched sessionID overwrote InputBox.Skills: %+v", model.InputBox.Skills)
	}
}

func TestBasicStateModel_TabAcceptsSkillCompletionAndUpdatesPromptDraft(t *testing.T) {
	stub := &stubInspectClient{
		skills: agent.SkillsSnapshot{
			Skills: []agent.SkillInspectionEntry{
				{Name: "alpha", Description: "Alpha skill", Scope: "project"},
				{Name: "beta", Description: "Beta skill", Scope: "global"},
			},
		},
	}

	model := NewBasicStateModel()
	model.Agent = stub
	model.SessionID = "sess-1"

	updated, _ := model.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	model = updated.(BasicStateModel)

	model.SetInput("Run @al")
	if !model.InputBox.SkillPaletteOpen() {
		t.Fatal("expected SkillPaletteOpen() = true for 'Run @al'")
	}

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if cmd != nil {
		t.Fatalf("Tab accepting @ skill should not submit, got cmd=%v", cmd)
	}
	if model.InputBox.Value() != "Run @alpha " {
		t.Fatalf("InputBox.Value() = %q, want %q", model.InputBox.Value(), "Run @alpha ")
	}
	if model.PromptDraft != "Run @alpha " {
		t.Fatalf("PromptDraft = %q, want %q", model.PromptDraft, "Run @alpha ")
	}
	if model.InputBox.SkillPaletteOpen() {
		t.Fatal("expected SkillPaletteOpen() = false after Tab completion")
	}

	// Tab when skill palette is closed remains swallowed (does not insert tab char).
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "Run @alpha " {
		t.Fatalf("Tab with closed palette mutated input: %q", model.InputBox.Value())
	}
}
