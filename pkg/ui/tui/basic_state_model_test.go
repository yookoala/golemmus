package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type testAgentClient struct {
	requests   []*agent.Request
	events     []*agent.Event
	terminated int
	models     []agent.ModelInfo
	listCalls  int
	switchErr  error
	switched   []agent.ModelInfo
}

func (a *testAgentClient) Send(request *agent.Request) error {
	a.requests = append(a.requests, request)
	return nil
}

func (a *testAgentClient) Receive() (*agent.Event, error) {
	if len(a.events) == 0 {
		return nil, nil
	}
	event := a.events[0]
	a.events = a.events[1:]
	return event, nil
}

func (a *testAgentClient) Terminate() {
	a.terminated++
}

func (a *testAgentClient) ListAllModels() []agent.ModelInfo {
	a.listCalls++
	return append([]agent.ModelInfo(nil), a.models...)
}

func (a *testAgentClient) SwitchActiveModel(providerKey, modelID string) error {
	a.switched = append(a.switched, agent.ModelInfo{ProviderKey: providerKey, ID: modelID})
	return a.switchErr
}

func TestNewBasicStateModel(t *testing.T) {
	m := NewBasicStateModel()
	if m.Focus != FocusInputBox {
		t.Fatalf("expected FocusInputBox, got %v", m.Focus)
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("expected empty input, got %q", m.InputBox.Value())
	}
	if m.View() != "Starting..." {
		t.Fatalf("expected 'Starting...', got %q", m.View())
	}

	initialText := "hello from test"
	m2 := NewBasicStateModel(initialText)
	if m2.InputBox.Value() != initialText {
		t.Fatalf("expected %q, got %q", initialText, m2.InputBox.Value())
	}
}

func TestBasicStateModel_Update(t *testing.T) {
	m := NewBasicStateModel("initial prompt")

	// Test WindowSizeMsg
	sizeMsg := tea.WindowSizeMsg{Width: 100, Height: 40}
	updated, cmd := m.Update(sizeMsg)
	if cmd != nil {
		t.Fatalf("expected nil cmd for WindowSizeMsg, got %v", cmd)
	}

	model, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("expected BasicStateModel, got %T", updated)
	}

	if !model.Initialized {
		t.Fatalf("expected Initialized to be true")
	}
	if model.GlobalState.ViewWidth != 100 || model.GlobalState.ViewHeight != 40 {
		t.Fatalf("expected dimensions 100x40, got %dx%d", model.GlobalState.ViewWidth, model.GlobalState.ViewHeight)
	}

	view := model.View()
	if view == "" || view == "Starting..." {
		t.Fatalf("expected rendered UI view, got %q", view)
	}

	// Test Ctrl+C returns Quit command
	ctrlCMsg := tea.KeyMsg{Type: tea.KeyCtrlC}
	_, quitCmd := model.Update(ctrlCMsg)
	if quitCmd == nil {
		t.Fatalf("expected quitCmd on ctrl+c, got nil")
	}
}

func TestBasicStateModelFocusRoutesScrollingOnlyToOutput(t *testing.T) {
	model := NewBasicStateModel()
	model.OutputBox.SetSize(40, 5)
	model.OutputBox.AppendEvent(&agent.Event{
		Type:    agent.EventTypeText,
		Content: strings.Repeat("line\n", 20),
	})
	bottomOffset := model.OutputBox.Viewport.YOffset

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	model = updated.(BasicStateModel)
	if model.OutputBox.Viewport.YOffset != bottomOffset {
		t.Fatal("output should not scroll while input has focus")
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if model.Focus != FocusOutputBox || model.InputBox.Focused {
		t.Fatal("Tab should move focus from input to output")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	model = updated.(BasicStateModel)
	if model.OutputBox.Viewport.YOffset >= bottomOffset {
		t.Fatal("output should scroll up while output has focus")
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatal("Tab should return focus to input")
	}
}

func TestBasicStateModelSubmitAndEndEvent(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.InputBox.SetValue("  hello agent  ")

	updated, submitCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submitCmd == nil {
		t.Fatal("expected Enter to emit a submit message")
	}
	submitMsg, ok := submitCmd().(component.InputSubmitMsg)
	if !ok {
		t.Fatal("expected Enter command to return InputSubmitMsg")
	}
	updated, sendCmd := model.Update(submitMsg)
	model = updated.(BasicStateModel)
	if sendCmd == nil {
		t.Fatal("expected a command to send the request")
	}
	if _, ok := sendCmd().(agentSendResultMsg); !ok {
		t.Fatal("expected the request command to return agentSendResultMsg")
	}
	if len(client.requests) != 1 || client.requests[0].Content != "  hello agent  " {
		t.Fatalf("expected submitted request, got %#v", client.requests)
	}
	if model.InputBox.Value() != "" || !model.Receiving {
		t.Fatal("accepted submission should clear input and mark generation active")
	}

	updated, receiveCmd := model.Update(agentEventMsg{event: &agent.Event{
		Type:    agent.EventTypeText,
		Content: "done",
		End:     true,
	}})
	model = updated.(BasicStateModel)
	if model.Receiving || model.Sidebar.Status != "Ready" {
		t.Fatal("End event should clear the active generation state")
	}
	if receiveCmd == nil {
		t.Fatal("expected the event handler to keep receiving agent events")
	}
	if !strings.Contains(model.OutputBox.Content, "done") {
		t.Fatalf("expected agent event in output, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelCtrlCInterruptsOrQuits(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd != nil {
		t.Fatalf("active Ctrl+C should not quit, got command %v", cmd)
	}
	if client.terminated != 1 {
		t.Fatalf("expected one generation interrupt, got %d", client.terminated)
	}
	if _, ok := updated.(BasicStateModel); !ok {
		t.Fatalf("expected BasicStateModel, got %T", updated)
	}

	model.Receiving = false
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatal("idle Ctrl+C should return a quit command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", cmd())
	}
}

func TestBasicStateModelReceiveErrorClearsGeneration(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	model.Sidebar.Status = "Generating"

	updated, _ := model.Update(agentEventMsg{err: errors.New("agent stopped")})
	model = updated.(BasicStateModel)
	if model.Receiving || model.Sidebar.Status != "Ready" {
		t.Fatal("receive error should clear the active generation state")
	}
	if !strings.Contains(model.OutputBox.Content, "agent stopped") {
		t.Fatalf("expected receive error in output, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelModelCommandDiscoversAsynchronously(t *testing.T) {
	client := &testAgentClient{models: []agent.ModelInfo{{
		ID: "model-a", ProviderKey: "provider-a", ProviderName: "Provider A", IsActive: true,
	}}}
	model := NewBasicStateModel()
	model.Agent = client
	model.InputBox.SetValue("  /model  ")

	updated, cmd := model.Update(component.InputSubmitMsg{Value: model.InputBox.Value()})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected /model to return a discovery command")
	}
	if !model.ModelSelectorVisible || !model.ModelSelectorLoading || model.Focus != FocusModelSelector {
		t.Fatal("/model should open the loading selector and move focus to it")
	}
	if client.listCalls != 0 {
		t.Fatal("model discovery should not run inside Update")
	}
	if model.InputBox.Value() != "" || len(client.requests) != 0 || model.OutputBox.Content != "" {
		t.Fatal("/model should clear input without sending a request or adding transcript content")
	}

	result := cmd()
	msg, ok := result.(modelDiscoveryMsg)
	if !ok {
		t.Fatalf("expected discovery command to return modelDiscoveryMsg, got %T", result)
	}
	if !msg.forSelector || len(msg.models) != 1 || msg.models[0].ID != "model-a" {
		t.Fatalf("expected selector discovery result for model-a, got %#v", msg)
	}
	if client.listCalls != 1 {
		t.Fatalf("expected one model discovery call from the command, got %d", client.listCalls)
	}
	if len(client.requests) != 0 || model.OutputBox.Content != "" {
		t.Fatal("running discovery should not send a request or add transcript content")
	}
}

func TestBasicStateModelModelDiscoveryEmptyRestoresFocusWithError(t *testing.T) {
	model := NewBasicStateModel()
	model.ModelSelectorVisible = true
	model.ModelSelectorLoading = true
	model.Focus = FocusModelSelector

	updated, _ := model.Update(modelDiscoveryMsg{forSelector: true})
	model = updated.(BasicStateModel)
	if model.ModelSelectorVisible || model.ModelSelectorLoading || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatal("empty discovery should close the selector and restore input focus")
	}
	if !strings.Contains(model.OutputBox.Content, "no models are available") {
		t.Fatalf("expected a useful empty-discovery error, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelModelSwitchSuccess(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Sidebar.Provider = "Previous Provider"
	model.Sidebar.Model = "previous-model"
	model.ModelSelectorVisible = true
	model.ModelSelectorLoading = false
	model.Focus = FocusModelSelector
	selected := agent.ModelInfo{ID: "model-b", ProviderKey: "provider-b", ProviderName: "Provider B"}

	updated, cmd := model.Update(component.ModelSelectorSelectedMsg{Model: selected})
	model = updated.(BasicStateModel)
	if cmd == nil || len(client.switched) != 0 {
		t.Fatal("selecting a model should defer the switch to the returned command")
	}
	result := cmd()
	if _, ok := result.(modelSwitchResultMsg); !ok {
		t.Fatalf("switch command should return modelSwitchResultMsg, got %T", result)
	}
	if len(client.switched) != 1 || client.switched[0].ProviderKey != "provider-b" || client.switched[0].ID != "model-b" {
		t.Fatalf("expected switch to provider-b/model-b, got %#v", client.switched)
	}

	switchResult, ok := result.(modelSwitchResultMsg)
	if !ok || switchResult.err != nil {
		t.Fatalf("expected successful modelSwitchResultMsg, got %#v", result)
	}
	updated, _ = model.Update(switchResult)
	model = updated.(BasicStateModel)
	if model.Sidebar.Provider != "Provider B" || model.Sidebar.Model != "model-b" {
		t.Fatalf("expected sidebar to show selected model, got %q/%q", model.Sidebar.Provider, model.Sidebar.Model)
	}
	if model.ModelSelectorVisible || model.ModelSelectorLoading || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatal("successful switch should close the selector and restore input focus")
	}
	if !strings.Contains(model.OutputBox.Content, "Switched to model-b (Provider B)") {
		t.Fatalf("expected switch status in output, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelModelSwitchFailureRetainsSidebar(t *testing.T) {
	client := &testAgentClient{switchErr: errors.New("switch failed")}
	model := NewBasicStateModel()
	model.Agent = client
	model.Sidebar.Provider = "Current Provider"
	model.Sidebar.Model = "current-model"
	model.ModelSelectorVisible = true
	model.Focus = FocusModelSelector
	selected := agent.ModelInfo{ID: "model-b", ProviderKey: "provider-b", ProviderName: "Provider B"}

	updated, cmd := model.Update(component.ModelSelectorSelectedMsg{Model: selected})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("selecting a model should return a switch command")
	}
	result, ok := cmd().(modelSwitchResultMsg)
	if !ok || result.err == nil || result.err.Error() != "switch failed" {
		t.Fatalf("expected failed modelSwitchResultMsg, got %#v", result)
	}
	if len(client.switched) != 1 || client.switched[0].ProviderKey != "provider-b" || client.switched[0].ID != "model-b" {
		t.Fatalf("expected switch to provider-b/model-b, got %#v", client.switched)
	}
	updated, _ = model.Update(result)
	model = updated.(BasicStateModel)
	if model.Sidebar.Provider != "Current Provider" || model.Sidebar.Model != "current-model" {
		t.Fatalf("failed switch should retain sidebar metadata, got %q/%q", model.Sidebar.Provider, model.Sidebar.Model)
	}
	if model.ModelSelectorVisible || model.ModelSelectorLoading || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatal("failed switch should close the selector and restore input focus")
	}
	if !strings.Contains(model.OutputBox.Content, "switch failed") {
		t.Fatalf("expected switch error in output, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelModelSelectionCancelRestoresFocus(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.ModelSelectorVisible = true
	model.Focus = FocusModelSelector

	updated, _ := model.Update(component.ModelSelectorCanceledMsg{})
	model = updated.(BasicStateModel)
	if model.ModelSelectorVisible || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatal("canceling selection should close the selector and restore input focus")
	}
	if len(client.switched) != 0 {
		t.Fatalf("canceling selection should not switch models, got %#v", client.switched)
	}
}

func TestBasicStateModelRejectsModelCommandWhileReceiving(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	model.InputBox.SetValue("  /model  ")

	updated, cmd := model.Update(component.InputSubmitMsg{Value: model.InputBox.Value()})
	model = updated.(BasicStateModel)
	if cmd != nil || model.ModelSelectorVisible || model.InputBox.Value() != "  /model  " {
		t.Fatal("/model should be rejected without changing input while receiving")
	}
	if len(client.requests) != 0 || model.OutputBox.Content != "" {
		t.Fatal("rejected /model should not send a request or add transcript content")
	}
}

func TestBasicStateModelModelCommandWithoutAgentShowsError(t *testing.T) {
	model := NewBasicStateModel()
	updated, cmd := model.Update(component.InputSubmitMsg{Value: " /model "})
	model = updated.(BasicStateModel)
	if cmd != nil || model.ModelSelectorVisible {
		t.Fatal("/model without an agent should not open the selector or start a command")
	}
	if !strings.Contains(model.OutputBox.Content, "agent is not configured") {
		t.Fatalf("expected missing-agent error, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelStartupDiscoverySetsSidebarMetadata(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(modelDiscoveryMsg{
		models: []agent.ModelInfo{{
			ID: "startup-model", ProviderName: "Startup Provider", IsActive: true,
		}},
	})
	model = updated.(BasicStateModel)
	if model.Sidebar.Provider != "Startup Provider" || model.Sidebar.Model != "startup-model" {
		t.Fatalf("expected startup discovery to populate sidebar metadata, got %q/%q", model.Sidebar.Provider, model.Sidebar.Model)
	}
}
