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

type stubModelInfoClient struct {
	details map[string]agent.ModelDetails
}

func (s *stubModelInfoClient) Send(*agent.Request) error { return nil }
func (s *stubModelInfoClient) Subscribe() (<-chan *agent.Event, func()) {
	return make(chan *agent.Event), func() {}
}
func (s *stubModelInfoClient) Terminate() {}

func (s *stubModelInfoClient) ModelInfo(_ context.Context, providerKey, modelID string) (agent.ModelDetails, error) {
	if d, ok := s.details[providerKey+"/"+modelID]; ok {
		return d, nil
	}
	return agent.ModelDetails{ProviderKey: providerKey, ModelID: modelID, Error: "not found"}, nil
}

func TestModelSelectorInspectFlowAndStaleResponseGuard(t *testing.T) {
	client := &stubModelInfoClient{
		details: map[string]agent.ModelDetails{
			"llama/model-a": {
				ProviderKey:  "llama",
				ProviderName: "Local Router",
				ProviderType: "llama-server",
				ModelID:      "model-a",
				ContextSize:  1048576,
				Attributes:   map[string]any{"status": "loaded"},
			},
			"llama/model-b": {
				ProviderKey:  "llama",
				ProviderName: "Local Router",
				ProviderType: "llama-server",
				ModelID:      "model-b",
				ContextSize:  262144,
				Attributes:   map[string]any{"status": "unloaded"},
			},
		},
	}

	model := NewBasicStateModel()
	model.Agent = client
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	model = updated.(BasicStateModel)

	model.openModelSelector(&agent.SelectionRequest{
		Name:        agent.CommandModel,
		Title:       "Select model",
		Cancellable: true,
		Options: []agent.SelectionOption{
			{ID: "opt-a", Label: "model-a", Description: "Local Router", ProviderKey: "llama", ModelID: "model-a", Selected: true},
			{ID: "opt-b", Label: "model-b", Description: "Local Router", ProviderKey: "llama", ModelID: "model-b"},
		},
	})
	if !model.ModelSelector.InspectEnabled || model.ModelSelector.Width != 120 {
		t.Fatalf("ModelSelector inspect=%t width=%d, want true / 120", model.ModelSelector.InspectEnabled, model.ModelSelector.Width)
	}

	// 1. Press -> on model-a -> triggers async fetch #1 (capture stale msg without delivering yet).
	updated, cmdA := model.Update(tea.KeyMsg{Type: tea.KeyRight})
	model = updated.(BasicStateModel)
	inspectMsgA := cmdA()
	updated, fetchCmdA := model.Update(inspectMsgA)
	model = updated.(BasicStateModel)
	staleRespA := fetchCmdA()

	// 2. Press <- back, move down to model-b, press -> -> triggers async fetch #2.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyLeft})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	updated, cmdB := model.Update(tea.KeyMsg{Type: tea.KeyRight})
	model = updated.(BasicStateModel)
	updated, fetchCmdB := model.Update(cmdB())
	model = updated.(BasicStateModel)
	freshRespB := fetchCmdB()

	// 3. Deliver fresh response B, then late stale response A -> stale A must be ignored!
	updated, _ = model.Update(freshRespB)
	model = updated.(BasicStateModel)
	updated, _ = model.Update(staleRespA)
	model = updated.(BasicStateModel)

	view := ansi.Strip(model.ModelSelector.View())
	if !strings.Contains(view, "Model: model-b") || !strings.Contains(view, "262,144 tokens (262.1k)") {
		t.Fatalf("expected model-b details to remain intact after stale response A:\n%s", view)
	}
	if strings.Contains(view, "1,048,576") {
		t.Fatalf("stale response A overwrote model-b details:\n%s", view)
	}

	// 4. Closing selector via cancel ignores any further late response.
	updated, _ = model.Update(component.ModelSelectorCanceledMsg{})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(freshRespB)
	model = updated.(BasicStateModel)
	if model.ModelSelectorVisible {
		t.Fatal("stale response re-opened closed ModelSelector")
	}
}
