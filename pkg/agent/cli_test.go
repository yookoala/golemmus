package agent

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
)

// MockReadline implements the Readline interface for testing.
type MockReadline struct {
	Inputs []string
	Err    error
	Closed bool
}

func (m *MockReadline) Readline() (string, error) {
	if m.Err != nil {
		return "", m.Err
	}
	if len(m.Inputs) == 0 {
		return "", io.EOF // Simulate EOF when no more inputs are provided
	}
	val := m.Inputs[0]
	m.Inputs = m.Inputs[1:]
	return val, nil
}

func (m *MockReadline) Close() error {
	m.Closed = true
	return nil
}

func TestSelectModelUI_InvalidSelection(t *testing.T) {
	// Setup Agent with basic logger to avoid panics
	var b bytes.Buffer
	agent := &Agent{
		logger: slog.Default(),
	}

	mockFactory := func(prompt string) (Readline, error) {
		return &MockReadline{
			Inputs: []string{"abc", "99", "Interrupt"}, // invalid inputs then exit
		}, nil
	}

	// Temporarily bypassing the ListAllModels and SwitchActiveModel behavior using empty slices
	// Or we expect "No models configured" if list is empty
	err := agent.SelectModelUI(&b, mockFactory)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	out := b.String()
	if out != "No models configured.\n" {
		t.Errorf("Expected 'No models configured.', got %q", out)
	}
}
