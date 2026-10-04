package main

import (
	"sync/atomic"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
)

func TestFormatTerminalPhase(t *testing.T) {
	tests := []struct {
		phase  agent.TurnPhase
		detail string
		want   string
	}{
		{agent.TurnPhaseNoRecentActivity, "10s", "[No activity for 10s]"},
		{agent.TurnPhaseCheckingProvider, "", "[Checking provider reachability]"},
		{agent.TurnPhaseProviderReachable, "", "[Provider reachable; active stream may still be stalled]"},
		{agent.TurnPhaseProviderUnavailable, "connection refused", "[Provider unavailable: connection refused]"},
		{agent.TurnPhaseCanceled, "context canceled", "[Turn canceled: context canceled]"},
		{agent.TurnPhaseFailed, "bad response", "[Turn failed: bad response]"},
		{agent.TurnPhaseStreamingText, "", ""},
	}
	for _, test := range tests {
		if got := formatTerminalPhase(&agent.Event{Phase: test.phase, Detail: test.detail}); got != test.want {
			t.Errorf("phase %s: got %q, want %q", test.phase, got, test.want)
		}
	}
}

func TestTerminalReceivingEndsOnlyOnEndEvent(t *testing.T) {
	var receiving atomic.Bool
	receiving.Store(true)
	if finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseProviderUnavailable}) {
		t.Fatal("non-terminal ping diagnostic ended the turn")
	}
	if !receiving.Load() {
		t.Fatal("non-terminal ping diagnostic released the prompt")
	}
	if !finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseFailed, End: true}) {
		t.Fatal("terminal failure did not end the turn")
	}
	if receiving.Load() {
		t.Fatal("terminal failure did not release the prompt")
	}
}
