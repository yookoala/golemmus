package tui

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type reconnectFlowTestClient struct {
	browserFlowTestClient
	attachBusy     bool
	attachErrors   []error
	watchErrors    []error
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
	if len(c.attachErrors) > 0 {
		err := c.attachErrors[0]
		c.attachErrors = c.attachErrors[1:]
		if err != nil {
			return wire.SessionsAttachResult{}, err
		}
	}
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
	if len(c.watchErrors) > 0 {
		err := c.watchErrors[0]
		c.watchErrors = c.watchErrors[1:]
		if err != nil {
			return wire.EventsSubscribeResult{}, err
		}
	}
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

func TestBasicStateModel_TransientReattachErrorRetriesUntilSuccess(t *testing.T) {
	oldBase := hubReattachBaseBackoff
	oldMax := hubReattachMaxBackoff
	hubReattachBaseBackoff = 5 * time.Millisecond
	hubReattachMaxBackoff = 10 * time.Millisecond
	t.Cleanup(func() {
		hubReattachBaseBackoff = oldBase
		hubReattachMaxBackoff = oldMax
	})

	startAt := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
	summary := wire.SessionSummary{ID: "sess-retry-1", Directory: "/srv/app", Title: "Retry test"}
	client := &reconnectFlowTestClient{
		attachErrors: []error{errors.New("session_restoring: please retry")},
		attachResult: wire.SessionsAttachResult{
			SessionID: "sess-retry-1",
			Role:      "controller",
			AttachSeq: 9,
			Session:   &summary,
		},
		tailWindow: browserFlowWindow("turn-1", [2]string{"i1", "i2"}, [2]string{"hi", "ok"}),
	}

	m := NewBasicStateModelFromGlobalState(GlobalState{
		Agent:            client,
		SessionID:        "sess-retry-1",
		SessionDirectory: "/srv/app",
		SessionRole:      "controller",
		nowFunc:          func() time.Time { return startAt },
	})

	// Enter reconnecting to seed HubReconnectStartedAt.
	updated, _ := m.Update(hubReconnectMsg{State: HubConnReconnecting, Attempt: 1})
	m = updated.(BasicStateModel)
	if !m.HubReconnectStartedAt.Equal(startAt) {
		t.Fatalf("HubReconnectStartedAt = %v, want %v", m.HubReconnectStartedAt, startAt)
	}

	// Transport reconnects -> first reattach fails transiently.
	updated, cmd := m.Update(hubReconnectMsg{State: HubConnReconnected, Attempt: 1})
	m = updated.(BasicStateModel)
	var firstRes hubReattachResultMsg
	for _, msg := range executeBatchCmds(cmd) {
		if r, ok := msg.(hubReattachResultMsg); ok {
			firstRes = r
		}
	}
	if firstRes.Err == nil {
		t.Fatal("expected first reattach attempt to fail transiently")
	}

	// Handling transient error keeps HubReconnecting=true, preserves HubReconnectStartedAt,
	// does NOT report permanent failure, and schedules hubReattachRetryMsg.
	updated, retryCmd := m.Update(firstRes)
	m = updated.(BasicStateModel)
	if !m.HubReconnecting {
		t.Fatal("expected HubReconnecting=true after transient reattach error")
	}
	if !m.HubReconnectStartedAt.Equal(startAt) {
		t.Fatalf("HubReconnectStartedAt lost on transient reattach error: got %v, want %v", m.HubReconnectStartedAt, startAt)
	}
	if strings.Contains(strings.ToLower(m.SessionError), "failed") {
		t.Fatalf("transient reattach error should not report permanent failure: %q", m.SessionError)
	}

	var retryMsg hubReattachRetryMsg
	var foundRetry bool
	for _, msg := range executeBatchCmds(retryCmd) {
		if rm, ok := msg.(hubReattachRetryMsg); ok {
			retryMsg = rm
			foundRetry = true
		}
	}
	if !foundRetry {
		t.Fatal("expected hubReattachRetryMsg scheduled after transient reattach error")
	}

	// A stale retry for a different generation must be ignored.
	stale := retryMsg
	stale.Gen = retryMsg.Gen + 99
	updated, staleCmd := m.Update(stale)
	m = updated.(BasicStateModel)
	if staleCmd != nil {
		t.Fatal("expected stale hubReattachRetryMsg to be ignored")
	}

	// Delivering the real retryMsg executes the second attach, which succeeds!
	updated, secondAttachCmd := m.Update(retryMsg)
	m = updated.(BasicStateModel)
	if secondAttachCmd == nil {
		t.Fatal("expected second reattach cmd from hubReattachRetryMsg")
	}
	secondRes := secondAttachCmd().(hubReattachResultMsg)
	if secondRes.Err != nil {
		t.Fatalf("second reattach err = %v", secondRes.Err)
	}

	updated, _ = m.Update(secondRes)
	m = updated.(BasicStateModel)
	if m.HubReconnecting || !m.HubReconnectStartedAt.IsZero() {
		t.Fatalf("expected HubReconnecting cleared after successful retry, got reconnecting=%v startedAt=%v", m.HubReconnecting, m.HubReconnectStartedAt)
	}
	if m.SessionError != "" {
		t.Fatalf("expected SessionError cleared after successful retry, got %q", m.SessionError)
	}
	if len(client.attachCalls) != 2 {
		t.Fatalf("attachCalls = %d, want 2", len(client.attachCalls))
	}
}

func TestBasicStateModel_PermanentReattachErrorSurfacesCleanly(t *testing.T) {
	client := &reconnectFlowTestClient{
		attachErrors: []error{errors.New("session not found")},
	}
	m := NewBasicStateModelFromGlobalState(GlobalState{
		Agent:            client,
		SessionID:        "sess-deleted",
		SessionDirectory: "/srv/app",
		SessionRole:      "controller",
	})
	updated, _ := m.Update(hubReconnectMsg{State: HubConnReconnecting, Attempt: 1})
	m = updated.(BasicStateModel)
	updated, cmd := m.Update(hubReconnectMsg{State: HubConnReconnected, Attempt: 1})
	m = updated.(BasicStateModel)

	var res hubReattachResultMsg
	for _, msg := range executeBatchCmds(cmd) {
		if r, ok := msg.(hubReattachResultMsg); ok {
			res = r
		}
	}
	updated, retryCmd := m.Update(res)
	m = updated.(BasicStateModel)
	if m.HubReconnecting {
		t.Fatal("expected HubReconnecting=false on permanent session-not-found error")
	}
	if retryCmd != nil {
		t.Fatal("expected no retry cmd on permanent session-not-found error")
	}
	if !strings.Contains(m.SessionError, "no longer available") {
		t.Fatalf("unexpected SessionError for deleted session: %q", m.SessionError)
	}
}

func TestBasicStateModel_TransientWatchSessionErrorRetriesInsteadOfFailing(t *testing.T) {
	oldDelay := hubWatchRetryDelay
	hubWatchRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() { hubWatchRetryDelay = oldDelay })

	client := &reconnectFlowTestClient{
		watchErrors: []error{io.EOF},
	}
	m := NewBasicStateModelFromGlobalState(GlobalState{
		Agent:     client,
		SessionID: "sess-watch-1",
	})

	attach := wire.SessionsAttachResult{SessionID: "sess-watch-1", AttachSeq: 12}
	watchCmd := m.watchSessionCmd(attach)
	firstRes := watchCmd().(hubWatchSessionResultMsg)
	if firstRes.Err == nil {
		t.Fatal("expected first WatchSession call to fail with EOF")
	}

	// Handling transient EOF suppresses "Session event stream failed" and schedules retry.
	updated, retryCmd := m.Update(firstRes)
	m = updated.(BasicStateModel)
	if strings.Contains(m.SessionError, "Session event stream failed") {
		t.Fatalf("transient WatchSession EOF should not set permanent error: %q", m.SessionError)
	}
	if retryCmd == nil {
		t.Fatal("expected hubWatchRetryMsg cmd after transient WatchSession error")
	}
	var retryMsg hubWatchRetryMsg
	var foundRetry bool
	for _, msg := range executeBatchCmds(retryCmd) {
		if rm, ok := msg.(hubWatchRetryMsg); ok {
			retryMsg = rm
			foundRetry = true
		}
	}
	if !foundRetry {
		t.Fatal("expected hubWatchRetryMsg in retry batch")
	}

	// Delivering retryMsg retries WatchSession and succeeds.
	updated, secondWatchCmd := m.Update(retryMsg)
	m = updated.(BasicStateModel)
	var secondRes hubWatchSessionResultMsg
	var foundSecond bool
	for _, msg := range executeBatchCmds(secondWatchCmd) {
		if sr, ok := msg.(hubWatchSessionResultMsg); ok {
			secondRes = sr
			foundSecond = true
		}
	}
	if !foundSecond {
		t.Fatal("expected hubWatchSessionResultMsg from retry")
	}
	if secondRes.Err != nil {
		t.Fatalf("second WatchSession call err = %v", secondRes.Err)
	}
	updated, _ = m.Update(secondRes)
	m = updated.(BasicStateModel)
	if m.SessionError != "" {
		t.Fatalf("unexpected SessionError after WatchSession retry succeeded: %q", m.SessionError)
	}
	if len(client.watchCalls) != 2 {
		t.Fatalf("watchCalls = %d, want 2", len(client.watchCalls))
	}

	// ErrHubDisconnected on WatchSession is suppressed cleanly without retrying.
	updated, discCmd := m.Update(hubWatchSessionResultMsg{
		SessionID: "sess-watch-1",
		Attach:    attach,
		Err:       ErrHubDisconnected,
	})
	m = updated.(BasicStateModel)
	if discCmd != nil || m.SessionError != "" {
		t.Fatalf("expected ErrHubDisconnected suppressed cleanly, got cmd=%v err=%q", discCmd != nil, m.SessionError)
	}
}
