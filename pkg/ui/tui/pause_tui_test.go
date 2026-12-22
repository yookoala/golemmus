package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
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
	for _, msg := range collectBatchMsgs(cmd) {
		updated, _ = model.Update(msg)
		model = updated.(BasicStateModel)
	}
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

func TestPauseStatusBarSpinnerPauseIconAndTokenRateFreeze(t *testing.T) {
	origProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(origProfile)

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m := NewBasicStateModel()
	m.nowFunc = func() time.Time { return now }
	m.Receiving = true
	m.RateTracker.RecordChunk("gen-1", strings.Repeat("a", 80), now)
	now = now.Add(500 * time.Millisecond)
	m.RateTracker.RecordChunk("gen-1", strings.Repeat("b", 80), now)
	m.updateTurnStatus(now)

	// Active: shows live tok/s and normal spinner.
	activeBar := ansi.Strip(m.activeStatusBarView(120))
	if !strings.Contains(activeBar, "tok/s") {
		t.Fatalf("active status bar missing live tok/s: %q", activeBar)
	}

	// Pausing: spinner still advances and uses yellow warning style.
	m.PauseState = agent.PauseStatePausing
	m.PauseBlockers = []string{"streaming response"}
	m.updateTurnStatus(now)
	beforeFrame := m.statusSpinner.View()
	m.advanceStatusSpinner()
	if m.statusSpinner.View() == beforeFrame {
		t.Fatal("expected spinner to advance while pausing")
	}
	pausingRaw := m.activeStatusBarView(120)
	if !strings.Contains(pausingRaw, "38;2;245;158;11") {
		t.Fatalf("expected yellow warning color (#F59E0B) on pausing spinner: %q", pausingRaw)
	}

	// Paused: shows ⏸ icon, hides live tok/s, stops advancing spinner, freezes RateTracker.
	updated, _ := m.Update(hubSessionStatusMsg{PauseState: string(agent.PauseStatePaused)})
	model := updated.(BasicStateModel)
	model.updateTurnStatus(now)

	pausedBar := ansi.Strip(model.activeStatusBarView(120))
	if !strings.Contains(pausedBar, "⏸") {
		t.Fatalf("paused status bar missing ⏸ icon: %q", pausedBar)
	}
	if strings.Contains(pausedBar, "tok/s") {
		t.Fatalf("paused status bar should hide live tok/s: %q", pausedBar)
	}

	frameWhenPaused := model.statusSpinner.View()
	model.advanceStatusSpinner()
	if model.statusSpinner.View() != frameWhenPaused {
		t.Fatalf("spinner advanced while paused: before=%q after=%q", frameWhenPaused, model.statusSpinner.View())
	}
	if cmd := model.ensureSpinnerTick(); cmd != nil {
		t.Fatal("expected ensureSpinnerTick() == nil while paused")
	}

	// Sleeping for 1 hour must not affect frozen AvgTPS or re-enable LiveTPS.
	avgBeforeSleep, ok := model.RateTracker.AvgTPS()
	if !ok || avgBeforeSleep <= 0 {
		t.Fatalf("expected positive frozen AvgTPS before sleep, got %v (ok=%v)", avgBeforeSleep, ok)
	}
	now = now.Add(time.Hour)
	if _, live := model.RateTracker.LiveTPS(now); live {
		t.Fatal("expected LiveTPS to remain inactive during pause/sleep")
	}
	avgAfterSleep, _ := model.RateTracker.AvgTPS()
	if avgAfterSleep != avgBeforeSleep {
		t.Fatalf("AvgTPS changed during sleep: before=%v after=%v", avgBeforeSleep, avgAfterSleep)
	}
}

func TestBackgroundDrawerPauseIcons(t *testing.T) {
	m := NewBasicStateModel()
	m.BackgroundDrawerOpen = true
	m.BackgroundDrawerTab = bgDrawerTabSubagents
	tab, _ := m.ensureSubagentTab("sub-1")
	tab.Name = "reviewer"
	tab.Status = agent.SubagentStatusRunning
	tab.Background = true
	tab.PauseState = agent.PauseStatePaused

	view := ansi.Strip(m.backgroundDrawerView(100))
	if !strings.Contains(view, "⏸ reviewer") {
		t.Fatalf("paused subagent drawer row missing ⏸ icon: %q", view)
	}

	// Bash tab reflects session pause state.
	m.BackgroundDrawerTab = bgDrawerTabBash
	m.PauseState = agent.PauseStatePaused
	m.BashJobs = map[string]*BashJobViewState{
		"job-1": {
			JobID:       "job-1",
			CallID:      "call-1",
			Description: "build project",
			State:       "running",
			Background:  true,
		},
	}
	bashView := ansi.Strip(m.backgroundDrawerView(100))
	if !strings.Contains(bashView, "⏸ build project") {
		t.Fatalf("paused bash drawer row missing ⏸ icon: %q", bashView)
	}
}

func TestFocusModePauseStatusAndHubSessionStatusUnpauseTick(t *testing.T) {
	m := NewBasicStateModel()
	m.Receiving = true
	m.PauseState = agent.PauseStatePaused

	// Focus Mode shows ⏸ and "Paused" while paused.
	fs := NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox)
	pausedSeg := ansi.Strip(fs.statusSegment(40))
	if !strings.Contains(pausedSeg, "⏸") || !strings.Contains(pausedSeg, "Paused") {
		t.Fatalf("Focus Mode paused statusSegment = %q, want ⏸ and Paused", pausedSeg)
	}

	// Focus Mode shows "Pausing" while pausing.
	fs.PauseState = agent.PauseStatePausing
	pausingSeg := ansi.Strip(fs.statusSegment(40))
	if !strings.Contains(pausingSeg, "Pausing") {
		t.Fatalf("Focus Mode pausing statusSegment = %q, want Pausing", pausingSeg)
	}

	// hubSessionStatusMsg transitioning paused -> active while Receiving restarts spinner tick.
	m.ensureRuntime().spinnerTickScheduled = false
	_, cmd := m.Update(hubSessionStatusMsg{PauseState: string(agent.PauseStateActive)})
	if cmd == nil {
		t.Fatal("expected spinner tick cmd when transitioning paused -> active via hubSessionStatusMsg while Receiving")
	}
}
