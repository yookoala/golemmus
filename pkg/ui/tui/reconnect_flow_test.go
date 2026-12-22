package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type reconnectFlowTestClient struct {
	browserFlowTestClient
	attachBusy     bool
	takeoverCalls  []string
	viewCalls      []string
	attachResult   wire.SessionsAttachResult
	takeoverResult wire.SessionsAttachResult
	viewResult     wire.SessionsAttachResult
	tailWindow     wire.Window
	recentDirs     wire.HubRecentDirsResult
	hubDirs        wire.HubDirsResult
	recentCalls    int
	dirsCalls      int
	watchCalls     []wire.SessionsAttachResult
	commandsCalls  int
}

func (c *reconnectFlowTestClient) AttachSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.attachCalls = append(c.attachCalls, sessionID)
	if c.attachBusy {
		return wire.SessionsAttachResult{}, errors.New("session_busy: another controller holds this session")
	}
	return c.attachResult, nil
}

func (c *reconnectFlowTestClient) TakeoverSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.takeoverCalls = append(c.takeoverCalls, sessionID)
	return c.takeoverResult, nil
}

func (c *reconnectFlowTestClient) ViewSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.viewCalls = append(c.viewCalls, sessionID)
	return c.viewResult, nil
}

func (c *reconnectFlowTestClient) TranscriptWindow(sessionID string, limit int, beforeItemID string) (wire.TranscriptTailResult, error) {
	c.tailCalls = append(c.tailCalls, sessionID)
	return wire.TranscriptTailResult{
		Window: c.tailWindow,
	}, nil
}

func (c *reconnectFlowTestClient) WatchSession(attach wire.SessionsAttachResult) (wire.EventsSubscribeResult, error) {
	c.watchCalls = append(c.watchCalls, attach)
	c.watchedFor = attach.SessionID
	return wire.EventsSubscribeResult{AttachSeq: attach.AttachSeq}, nil
}

func (c *reconnectFlowTestClient) HubRecentDirs() (wire.HubRecentDirsResult, error) {
	c.recentCalls++
	return c.recentDirs, nil
}

func (c *reconnectFlowTestClient) HubDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	c.dirsCalls++
	return c.hubDirs, nil
}

func (c *reconnectFlowTestClient) Commands() []agent.CommandInfo {
	c.commandsCalls++
	return nil
}

func executeBatchCmds(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			out = append(out, executeBatchCmds(sub)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

func TestBasicStateModel_ReconnectActiveSessionWithTakeoverFallback(t *testing.T) {
	speed := &agent.SpeedStats{
		LiveTPS: 42.5,
		AvgTPS:  38.0,
	}
	summary := wire.SessionSummary{
		ID:        "sess-live-1",
		Directory: "/srv/app",
		Title:     "Remote work",
	}
	client := &reconnectFlowTestClient{
		attachBusy: true,
		takeoverResult: wire.SessionsAttachResult{
			SessionID:    "sess-live-1",
			Role:         "controller",
			AttachSeq:    17,
			Session:      &summary,
			ActiveTurnID: "turn-running-2",
			SpeedStats:   speed,
		},
		tailWindow: browserFlowWindow(
			"turn-running-2",
			[2]string{"item-1", "item-2"},
			[2]string{"keep working while laptop sleeps", "working on it..."},
		),
	}

	m := NewBasicStateModel()
	m.Agent = client
	m.SessionID = "sess-live-1"
	m.SessionDirectory = "/srv/app"
	m.SessionRole = "controller"
	m.Receiving = true
	m.CancelRequested = true
	m.ActiveTurnID = "turn-running-2"
	m.SetInput("unsent follow-up draft")

	// 1. Transport drops -> HubConnReconnecting preserves draft + session identity,
	// clears live spinners, and sets non-destructive SessionError.
	updated, _ := m.Update(hubReconnectMsg{
		State:   HubConnReconnecting,
		Attempt: 2,
		Err:     errors.New("eof"),
	})
	m = updated.(BasicStateModel)
	if !m.HubReconnecting || m.HubReconnectAttempt != 2 {
		t.Fatalf("HubReconnecting=%v attempt=%d, want true/2", m.HubReconnecting, m.HubReconnectAttempt)
	}
	if m.Receiving || m.CancelRequested {
		t.Fatalf("expected Receiving and CancelRequested cleared during reconnect, got %v/%v", m.Receiving, m.CancelRequested)
	}
	if m.InputBox.Value() != "unsent follow-up draft" {
		t.Fatalf("InputBox draft lost on disconnect: %q", m.InputBox.Value())
	}
	if m.SessionID != "sess-live-1" || m.SessionDirectory != "/srv/app" {
		t.Fatalf("session identity changed: id=%q dir=%q", m.SessionID, m.SessionDirectory)
	}
	if !strings.Contains(m.SessionError, "Reconnecting to remote hub (attempt 2)") {
		t.Fatalf("unexpected SessionError: %q", m.SessionError)
	}

	// 2. Transport reconnects -> dispatches reattachAfterReconnectCmd, which hits
	// session_busy on AttachSession and falls back to TakeoverSession.
	updated, cmd := m.Update(hubReconnectMsg{
		State:   HubConnReconnected,
		Attempt: 2,
	})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected reattach cmd on HubConnReconnected")
	}
	var res hubReattachResultMsg
	var foundReattach bool
	for _, msg := range executeBatchCmds(cmd) {
		if r, ok := msg.(hubReattachResultMsg); ok {
			res = r
			foundReattach = true
			break
		}
	}
	if !foundReattach {
		t.Fatal("expected hubReattachResultMsg in HubConnReconnected batch")
	}
	if res.Err != nil {
		t.Fatalf("reattach err = %v", res.Err)
	}
	if !res.TookOver {
		t.Fatal("expected TookOver=true after session_busy fallback")
	}
	if len(client.attachCalls) != 1 || len(client.takeoverCalls) != 1 {
		t.Fatalf("attachCalls=%v takeoverCalls=%v, want 1 each", client.attachCalls, client.takeoverCalls)
	}

	// 3. Apply hubReattachResultMsg -> restores transcript, live Receiving,
	// HubSpeedStats, preserves InputBox draft, and schedules WatchSession + syncAgentCommandsCmd.
	updated, postCmd := m.Update(res)
	m = updated.(BasicStateModel)
	if m.HubReconnecting {
		t.Fatal("expected HubReconnecting=false after reattach result")
	}
	if m.SessionError != "" {
		t.Fatalf("expected SessionError cleared after reattach, got %q", m.SessionError)
	}
	if !m.Receiving || m.ActiveTurnID != "turn-running-2" {
		t.Fatalf("expected Receiving=true ActiveTurnID=turn-running-2, got %v/%q", m.Receiving, m.ActiveTurnID)
	}
	if m.HubSpeedStats == nil || m.HubSpeedStats.LiveTPS != 42.5 {
		t.Fatalf("HubSpeedStats = %+v, want LiveTPS=42.5", m.HubSpeedStats)
	}
	if m.InputBox.Value() != "unsent follow-up draft" {
		t.Fatalf("InputBox draft lost after reattach: %q", m.InputBox.Value())
	}
	snap := m.Conversation.Snapshot()
	if len(snap.Items) != 2 {
		t.Fatalf("restored transcript item count = %d, want 2", len(snap.Items))
	}

	// Execute post-attach batch commands and verify WatchSession ran.
	_ = executeBatchCmds(postCmd)
	if len(client.watchCalls) != 1 || client.watchCalls[0].SessionID != "sess-live-1" || client.watchCalls[0].AttachSeq != 17 {
		t.Fatalf("watchCalls = %+v, want 1 call for sess-live-1@17", client.watchCalls)
	}
}

func TestBasicStateModel_ReconnectViewerStaysViewer(t *testing.T) {
	summary := wire.SessionSummary{ID: "sess-view-1", Directory: "/srv/app"}
	client := &reconnectFlowTestClient{
		viewResult: wire.SessionsAttachResult{
			SessionID: "sess-view-1",
			Role:      "viewer",
			AttachSeq: 5,
			Session:   &summary,
		},
		tailWindow: browserFlowWindow("turn-1", [2]string{"i1", "i2"}, [2]string{"hi", "hello"}),
	}

	m := NewBasicStateModel()
	m.Agent = client
	m.SessionID = "sess-view-1"
	m.SessionDirectory = "/srv/app"
	m.SessionRole = "viewer"

	updated, cmd := m.Update(hubReconnectMsg{State: HubConnReconnected, Attempt: 1})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected reattach cmd for viewer")
	}
	var res hubReattachResultMsg
	var foundReattach bool
	for _, msg := range executeBatchCmds(cmd) {
		if r, ok := msg.(hubReattachResultMsg); ok {
			res = r
			foundReattach = true
			break
		}
	}
	if !foundReattach {
		t.Fatal("expected hubReattachResultMsg for viewer")
	}
	if res.Err != nil {
		t.Fatalf("viewer reattach err = %v", res.Err)
	}
	if len(client.viewCalls) != 1 || len(client.attachCalls) != 0 || len(client.takeoverCalls) != 0 {
		t.Fatalf("viewer reconnect calls: view=%v attach=%v takeover=%v", client.viewCalls, client.attachCalls, client.takeoverCalls)
	}
}

func TestBasicStateModel_ReconnectInDirBrowserRefreshesDirectories(t *testing.T) {
	client := &reconnectFlowTestClient{
		recentDirs: wire.HubRecentDirsResult{
			Directories: []wire.HubRecentDir{{Path: "/srv/app"}},
		},
		hubDirs: wire.HubDirsResult{
			Path: "/srv",
		},
	}

	m := NewBasicStateModel()
	m.Agent = client
	m.DirBrowser = component.NewDirBrowserModel("/srv", true)
	m.DirBrowserVisible = true
	m.Focus = FocusDirBrowser

	updated, _ := m.Update(hubReconnectMsg{State: HubConnReconnecting, Attempt: 1})
	m = updated.(BasicStateModel)
	if !m.HubReconnecting {
		t.Fatal("expected HubReconnecting=true")
	}

	updated, cmd := m.Update(hubReconnectMsg{State: HubConnReconnected, Attempt: 1})
	m = updated.(BasicStateModel)
	if m.HubReconnecting {
		t.Fatal("expected HubReconnecting=false after reconnect in DirBrowser")
	}
	if m.SessionError != "" {
		t.Fatalf("expected SessionError cleared, got %q", m.SessionError)
	}
	if cmd == nil {
		t.Fatal("expected DirBrowser refresh cmds on reconnect")
	}
	_ = executeBatchCmds(cmd)
	if client.recentCalls != 1 || client.dirsCalls != 1 {
		t.Fatalf("expected HubRecentDirs and HubDirs called once each, got recent=%d dirs=%d", client.recentCalls, client.dirsCalls)
	}
}
