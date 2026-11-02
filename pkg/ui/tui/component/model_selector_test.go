package component

import (
	"bytes"
	"io"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
)

type mockReadline struct {
	inputs []string
	err    error
}

func (m *mockReadline) Readline() (string, error) {
	if m.err != nil {
		return "", m.err
	}
	if len(m.inputs) == 0 {
		return "", io.EOF
	}
	input := m.inputs[0]
	m.inputs = m.inputs[1:]
	return input, nil
}

func (m *mockReadline) Close() error { return nil }

func TestSelectModelUIReturnsSameCommandContinuation(t *testing.T) {
	continuation := []byte(`{"version":1,"command":"models","correlation":"c1","state":{"items":[1]}}`)
	selection := &agent.SelectionRequest{
		Name:         agent.CommandModel,
		CommandID:    "c1",
		Title:        "Select model",
		Continuation: continuation,
		Cancellable:  true,
		Options: []agent.SelectionOption{
			{ID: "option-1", Label: "model-a", Description: "Provider A"},
			{ID: "option-2", Label: "model-b", Description: "Provider B", Selected: true},
		},
	}
	reader := &mockReadline{inputs: []string{"bad", "9", "1"}}
	var output bytes.Buffer
	command, err := SelectModelUI(selection, &output, func(string) (Readline, error) { return reader, nil })
	if err != nil {
		t.Fatalf("SelectModelUI: %v", err)
	}
	if command.Kind != agent.RequestKindCommand || command.ID != selection.CommandID || command.Command == nil || command.Command.Name != agent.CommandModel || command.Command.Result == nil || command.Command.Result.OptionID != "option-1" {
		t.Fatalf("selection command = %#v", command)
	}
	if string(command.Command.Continuation) != string(continuation) {
		t.Fatalf("continuation changed: got %s want %s", command.Command.Continuation, continuation)
	}
	if output.Len() == 0 {
		t.Fatal("expected model options to be rendered")
	}
}

func TestSelectModelUICancellationReturnsContinuation(t *testing.T) {
	selection := &agent.SelectionRequest{
		Name:         agent.CommandModel,
		CommandID:    "cancel-1",
		Continuation: []byte(`{"version":1}`),
		Cancellable:  true,
		Options:      []agent.SelectionOption{{ID: "option-1", Label: "model-a"}},
	}
	reader := &mockReadline{err: io.EOF}
	command, err := SelectModelUI(selection, &bytes.Buffer{}, func(string) (Readline, error) { return reader, nil })
	if err != nil {
		t.Fatalf("SelectModelUI cancellation: %v", err)
	}
	if command.ID != selection.CommandID || command.Command == nil || command.Command.Result == nil || !command.Command.Result.Cancelled || string(command.Command.Continuation) != string(selection.Continuation) {
		t.Fatalf("cancellation command = %#v", command)
	}
}
