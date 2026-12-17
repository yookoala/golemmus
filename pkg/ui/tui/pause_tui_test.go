package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestRemoteAgentClientPauseAndUnpauseRPC(t *testing.T) {
	fake, client := newFakeHub(t)
	defer fake.close()
	defer client.Close()

	pauseDone := make(chan agent.PauseStatus, 1)
	pauseErr := make(chan error, 1)
	go func() {
		st, err := client.Pause()
		if err != nil {
			pauseErr <- err
			return
		}
		pauseDone <- st
	}()

	req := <-fake.requests
	if req.Method != wire.MethodPause {
		t.Fatalf("method = %q, want %q", req.Method, wire.MethodPause)
	}
	fake.respond(wire.Response{
		ID:     req.ID,
		Result: mustJSON(t, agent.PauseStatus{State: agent.PauseStatePausing, Blockers: []string{"streaming response"}}),
	})

	select {
	case err := <-pauseErr:
		t.Fatalf("Pause() error: %v", err)
	case st := <-pauseDone:
		if st.State != agent.PauseStatePausing || len(st.Blockers) != 1 || st.Blockers[0] != "streaming response" {
			t.Fatalf("Pause() = %+v, want pausing with streaming response blocker", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Pause() response")
	}

	unpauseDone := make(chan agent.PauseStatus, 1)
	unpauseErr := make(chan error, 1)
	go func() {
		st, err := client.Unpause()
		if err != nil {
			unpauseErr <- err
			return
		}
		unpauseDone <- st
	}()

	req = <-fake.requests
	if req.Method != wire.MethodUnpause {
		t.Fatalf("method = %q, want %q", req.Method, wire.MethodUnpause)
	}
	fake.respond(wire.Response{
		ID:     req.ID,
		Result: mustJSON(t, agent.PauseStatus{State: agent.PauseStateActive}),
	})

	select {
	case err := <-unpauseErr:
		t.Fatalf("Unpause() error: %v", err)
	case st := <-unpauseDone:
		if st.State != agent.PauseStateActive {
			t.Fatalf("Unpause() = %+v, want active", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Unpause() response")
	}
}

func TestBasicStateModelPauseSlashCommandsAndStatusRendering(t *testing.T) {
	sim := NewSimAgentClient(SimAgentConfig{})
	m := NewBasicStateModel()
	m.Agent = sim
	m.SessionRole = "controller"

	// /pause dispatches async cmd returning hubPauseResultMsg.
	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/pause"})
	if cmd == nil {
		t.Fatal("expected async cmd for /pause")
	}
	model := updated.(BasicStateModel)
	msg := cmd()
	updated, _ = model.Update(msg)
	model = updated.(BasicStateModel)
	if model.PauseState != agent.PauseStatePaused {
		t.Fatalf("PauseState = %q, want paused", model.PauseState)
	}
	if !strings.Contains(model.StatusText, "Paused — safe to sleep") {
		t.Fatalf("StatusText = %q, want 'Paused — safe to sleep'", model.StatusText)
	}

	// Pausing status via hubSessionStatusMsg renders blockers.
	updated, _ = model.Update(hubSessionStatusMsg{
		PauseState:    string(agent.PauseStatePausing),
		PauseBlockers: []string{"streaming response"},
	})
	model = updated.(BasicStateModel)
	model.updateTurnStatus(time.Now())
	if !strings.Contains(model.StatusText, "Pausing...") || !strings.Contains(model.StatusText, "streaming response") {
		t.Fatalf("StatusText = %q, want Pausing... with blocker", model.StatusText)
	}

	// /unpause returns to active.
	updated, cmd = model.Update(component.InputSubmitMsg{Value: "/unpause"})
	if cmd == nil {
		t.Fatal("expected async cmd for /unpause")
	}
	model = updated.(BasicStateModel)
	updated, _ = model.Update(cmd())
	model = updated.(BasicStateModel)
	if model.PauseState != agent.PauseStateActive {
		t.Fatalf("PauseState after /unpause = %q, want active", model.PauseState)
	}

	// Viewer cannot run /pause.
	model.SessionRole = "viewer"
	_, cmd = model.Update(component.InputSubmitMsg{Value: "/pause"})
	if cmd != nil {
		t.Fatal("expected nil cmd when viewer invokes /pause")
	}
}
