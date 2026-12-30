package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestMinimalFooterBarStates(t *testing.T) {
	baseTime := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	now := baseTime

	m := NewBasicStateModelFromGlobalState(GlobalState{
		ModelID:          "gpt-5",
		ProviderName:     "openai",
		ExecutorLabel:    "remote (prod)",
		HubSpeedStats:    &agent.SpeedStats{AvgTPS: 42.5, Generations: 2},
		SessionParticipants: []wire.SessionParticipant{
			{UserID: "u1", DisplayName: "Alice", Role: "controller"},
			{UserID: "u2", DisplayName: "Bob", Role: "viewer"},
		},
		nowFunc: func() time.Time { return now },
	})
	m.StatusText = "Ready"
	m.APIStatusText = "200 OK"
	m.resize(120, 30)

	// 1. Idle & connected: only model name.
	got := strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5" {
		t.Fatalf("idle footer = %q, want %q", got, "gpt-5")
	}

	// 2. Running background jobs when connected.
	m.Subagents = []*SubagentTabState{
		{ID: "sub-1", Status: agent.SubagentStatusRunning},
	}
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · 1 subagent" {
		t.Fatalf("1 subagent footer = %q, want %q", got, "gpt-5 · 1 subagent")
	}

	m.Subagents = append(m.Subagents, &SubagentTabState{ID: "sub-2", Status: agent.SubagentStatusRunning})
	m.BashJobs = map[string]*BashJobViewState{
		"bash-1": {JobID: "bash-1", Background: true, State: "running"},
	}
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · 2 subagents, 1 bash" {
		t.Fatalf("bg jobs footer = %q, want %q", got, "gpt-5 · 2 subagents, 1 bash")
	}

	// 3. Reconnecting overrides background jobs and tracks elapsed duration across attempts.
	updated, cmd := m.handleHubReconnect(HubReconnectEvent{State: HubConnReconnecting, Attempt: 1})
	m = updated
	if cmd == nil {
		t.Fatal("expected activityTick cmd when entering HubConnReconnecting")
	}
	if !m.HubReconnecting || m.HubDisconnected {
		t.Fatalf("HubReconnecting=%v HubDisconnected=%v, want true/false", m.HubReconnecting, m.HubDisconnected)
	}
	if !m.HubReconnectStartedAt.Equal(baseTime) {
		t.Fatalf("HubReconnectStartedAt = %v, want %v", m.HubReconnectStartedAt, baseTime)
	}
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · reconnecting" {
		t.Fatalf("<1s reconnecting footer = %q, want %q", got, "gpt-5 · reconnecting")
	}

	// Advance clock by 12s and receive attempt 2: HubReconnectStartedAt must be preserved.
	now = baseTime.Add(12 * time.Second)
	m, _ = m.handleHubReconnect(HubReconnectEvent{State: HubConnReconnecting, Attempt: 2})
	if !m.HubReconnectStartedAt.Equal(baseTime) {
		t.Fatalf("HubReconnectStartedAt changed on attempt 2: got %v, want %v", m.HubReconnectStartedAt, baseTime)
	}
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · reconnecting (12s)" {
		t.Fatalf("12s reconnecting footer = %q, want %q", got, "gpt-5 · reconnecting (12s)")
	}

	// activityTickMsg re-arms itself while HubReconnecting is true (even when not Receiving).
	nextModel, tickCmd := m.Update(activityTickMsg(now))
	m = nextModel.(BasicStateModel)
	if tickCmd == nil || !m.runtime.activityTickScheduled {
		t.Fatalf("expected activityTick to re-arm while HubReconnecting (cmd=%v scheduled=%v)", tickCmd != nil, m.runtime.activityTickScheduled)
	}

	// Advance to 1m05s.
	now = baseTime.Add(65 * time.Second)
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · reconnecting (1m05s)" {
		t.Fatalf("65s reconnecting footer = %q, want %q", got, "gpt-5 · reconnecting (1m05s)")
	}

	// 4. Disconnected state.
	m, _ = m.handleHubReconnect(HubReconnectEvent{State: HubConnDisconnected})
	if m.HubReconnecting || !m.HubDisconnected || !m.HubReconnectStartedAt.IsZero() {
		t.Fatalf("disconnected state mismatch: reconnecting=%v disconnected=%v startedAt=%v",
			m.HubReconnecting, m.HubDisconnected, m.HubReconnectStartedAt)
	}
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · disconnected" {
		t.Fatalf("disconnected footer = %q, want %q", got, "gpt-5 · disconnected")
	}

	// 5. Reconnected clears disconnected & reconnect start time.
	m, _ = m.handleHubReconnect(HubReconnectEvent{State: HubConnReconnected})
	if m.HubReconnecting || m.HubDisconnected || !m.HubReconnectStartedAt.IsZero() {
		t.Fatalf("reconnected state mismatch: reconnecting=%v disconnected=%v startedAt=%v",
			m.HubReconnecting, m.HubDisconnected, m.HubReconnectStartedAt)
	}
	got = strings.TrimSpace(ansi.Strip(m.footerBarView(120)))
	if got != "gpt-5 · 2 subagents, 1 bash" {
		t.Fatalf("restored footer = %q, want %q", got, "gpt-5 · 2 subagents, 1 bash")
	}
}

func TestStatusSlashCommandRendersSessionInfoNotice(t *testing.T) {
	m := NewBasicStateModelFromGlobalState(GlobalState{
		SessionID:        "sess-42",
		SessionTitle:     "Refactor Glob",
		SessionDirectory: "/workspace/golemmus",
		ModelID:          "gpt-5",
		ProviderName:     "openai",
		AgentName:        "coder",
		ExecutorLabel:    "remote (devbox)",
		HubMode:          "persistent",
		HubSpeedStats:    &agent.SpeedStats{AvgTPS: 38.4, Generations: 3},
		Subagents: []*SubagentTabState{
			{ID: "sub-1", Status: agent.SubagentStatusRunning},
		},
		BashJobs: map[string]*BashJobViewState{
			"bash-1": {JobID: "bash-1", Background: true, State: "running"},
		},
		SessionParticipants: []wire.SessionParticipant{
			{UserID: "u1", DisplayName: "Alice", Role: "controller"},
			{UserID: "u2", DisplayName: "Bob", Role: "viewer"},
		},
	})
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)
	m.StatusText = "Save warning"
	m.APIStatusText = "retrying autosave"

	// Verify /status is registered in slash autocomplete commands.
	foundStatusCmd := false
	for _, cmd := range m.InputBox.Commands {
		if cmd.Name == tuiStatusCommand {
			foundStatusCmd = true
			break
		}
	}
	if !foundStatusCmd {
		t.Fatalf("/status command not found in InputBox.Commands: %+v", m.InputBox.Commands)
	}

	// Submit /status and verify transcript notice content.
	updated, _ = m.Update(component.InputSubmitMsg{Value: "/status"})
	m = updated.(BasicStateModel)

	items := m.Conversation.Snapshot().Items
	var noticeText string
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Kind == transcript.KindNotice {
			noticeText = items[i].Text
			break
		}
	}
	if noticeText == "" {
		t.Fatalf("expected /status notice item in transcript, got %+v", items)
	}
	for _, want := range []string{
		"Session: Refactor Glob (sess-42)",
		"Directory: /workspace/golemmus",
		"Model: gpt-5 (openai) · 38.4 tok/s avg",
		"Agent: coder · Executor: remote (devbox)",
		"Hub: connected (mode: persistent)",
		"Background jobs: 1 subagent, 1 bash",
		"Participants: 2 users: Alice, Bob",
		"Status: Save warning: retrying autosave",
	} {
		if !strings.Contains(noticeText, want) {
			t.Errorf("/status notice missing %q:\n%s", want, noticeText)
		}
	}
}
