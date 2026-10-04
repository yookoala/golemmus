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
	model.InputBox.SetValue("hello agent")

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
	if len(client.requests) != 1 || client.requests[0].Content != "hello agent" {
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
