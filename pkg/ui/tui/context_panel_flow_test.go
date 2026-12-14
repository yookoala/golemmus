package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type stubContextUsageClient struct {
	usage agent.ContextUsageSnapshot
	sent  []*agent.Request
}

func (s *stubContextUsageClient) Send(req *agent.Request) error {
	s.sent = append(s.sent, req)
	return nil
}

func (s *stubContextUsageClient) Subscribe() (<-chan *agent.Event, func()) {
	ch := make(chan *agent.Event)
	return ch, func() {}
}

func (s *stubContextUsageClient) Terminate() {}

func (s *stubContextUsageClient) ContextUsage(_ context.Context) (agent.ContextUsageSnapshot, error) {
	return s.usage, nil
}

func TestContextCommandFlowAndInlineLayout(t *testing.T) {
	stub := &stubContextUsageClient{
		usage: agent.ContextUsageSnapshot{
			ProviderName:     "openai",
			ModelID:          "gpt-5",
			ContextSize:      200000,
			TriggerTokens:    160000,
			TotalTokens:      84600,
			SystemTokens:     12400,
			ToolSchemaTokens: 18200,
			UserTokens:       6800,
			AssistantTokens:  21400,
			ToolIOTokens:     25800,
			MessageCount:     24,
			UserCount:        9,
			AssistantCount:   10,
			ToolCallCount:    31,
			ToolSchemaCount:  20,
			Estimated:        true,
		},
	}

	model := NewBasicStateModel()
	model.Agent = stub
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	model = updated.(BasicStateModel)

	// 1. /context is registered in `/` autosuggestions.
	model.InputBox.SetValue("/con")
	if model.InputBox.PaletteMatchCount() == 0 {
		t.Fatal("expected /context to match '/' autosuggestions for '/con'")
	}

	// 2. Open SettingsPalette first, then invoke /context -> mutually dismisses SettingsPalette.
	model, _ = model.openSettingsPalette()
	if !model.SettingsPaletteVisible {
		t.Fatal("expected SettingsPaletteVisible = true")
	}

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/context"})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("submitting /context returned nil cmd")
	}
	loadedMsg := cmd()
	updated, _ = model.Update(loadedMsg)
	model = updated.(BasicStateModel)

	if !model.ContextPanelVisible || model.Focus != FocusContextPanel {
		t.Fatalf("ContextPanel did not open: visible=%t focus=%v", model.ContextPanelVisible, model.Focus)
	}
	if model.SettingsPaletteVisible {
		t.Fatal("opening /context did not dismiss SettingsPalette")
	}

	// 3. View renders ContextPanel inline below InputBox and respects height cap.
	view := ansi.Strip(model.View())
	if !strings.Contains(view, "Context Usage · openai/gpt-5") {
		t.Fatalf("BasicStateModel.View() missing Context Usage panel:\n%s", view)
	}
	for _, h := range []int{6, 8, 10, 12, 24} {
		for _, w := range []int{30, 80, 100} {
			m2 := model
			res, _ := m2.Update(tea.WindowSizeMsg{Width: w, Height: h})
			m2 = res.(BasicStateModel)
			v := m2.View()
			rows := strings.Split(v, "\n")
			if len(rows) > h {
				t.Fatalf("width=%d height=%d BasicStateModel.View() has %d rows > %d", w, h, len(rows), h)
			}
			for i, r := range rows {
				if rw := ansi.StringWidth(r); rw > w {
					t.Fatalf("width=%d height=%d row %d width=%d > %d: %q", w, h, i, rw, w, r)
				}
			}
		}
	}

	// 4. Esc closes ContextPanel and restores InputBox focus.
	updated, closeCmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if closeCmd != nil {
		updated, _ = model.Update(closeCmd())
		model = updated.(BasicStateModel)
	}
	if model.ContextPanelVisible || model.Focus != FocusInputBox {
		t.Fatalf("Esc did not close ContextPanel: visible=%t focus=%v", model.ContextPanelVisible, model.Focus)
	}

	// 5. Opening /context while idle and pressing 'c' closes panel and submits /compact.
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/context"})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	updated, compactCmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	model = updated.(BasicStateModel)
	if compactCmd == nil {
		t.Fatal("pressing 'c' in ContextPanel returned nil cmd")
	}
	updated, sendCmd := model.Update(compactCmd())
	model = updated.(BasicStateModel)
	if model.ContextPanelVisible {
		t.Fatal("pressing 'c' did not close ContextPanel")
	}
	if sendCmd != nil {
		if batch, ok := sendCmd().(tea.BatchMsg); ok {
			for _, sub := range batch {
				if sub != nil {
					sub()
				}
			}
		}
	}
	foundCompact := false
	for _, req := range stub.sent {
		if req != nil && req.Kind == agent.RequestKindCommand && req.Command != nil && req.Command.Name == agent.CommandCompact {
			foundCompact = true
			break
		}
	}
	if !foundCompact {
		t.Fatalf("pressing 'c' did not submit /compact command; sent=%+v", stub.sent)
	}

	// 6. Opening /context while Receiving==true works and disables CanCompact.
	model.Receiving = true
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/context"})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if !model.ContextPanelVisible || model.ContextPanel.CanCompact {
		t.Fatalf("while busy: visible=%t canCompact=%t, want true/false", model.ContextPanelVisible, model.ContextPanel.CanCompact)
	}

	// 7. Mutual dismissal: opening SettingsPalette closes ContextPanel.
	model, _ = model.openSettingsPalette()
	if model.ContextPanelVisible {
		t.Fatal("opening SettingsPalette did not dismiss ContextPanel")
	}
}
