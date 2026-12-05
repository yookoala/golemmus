package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

type stubCompactor struct{}

func (stubCompactor) Compact(_ context.Context, _ session.CompactionInput) (session.CompactionResult, error) {
	return session.CompactionResult{
		PriorContext:   "prior summary",
		PostPromptWork: "recent summary",
	}, nil
}

func rawCall(t *testing.T, client *rawWireClient, method string, params any) rawWireFrame {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		var err error
		raw, err = json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal %s params: %v", method, err)
		}
	}
	reqID := method + "-" + time.Now().Format("150405.000000000")
	if err := client.send(wire.Request{ID: reqID, Method: method, Params: raw}); err != nil {
		t.Fatalf("send %s: %v", method, err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				t.Fatalf("connection closed waiting for %s", method)
			}
			if frame.ID == reqID {
				return frame
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", method)
		}
	}
}

func waitRawNotification(t *testing.T, client *rawWireClient, method string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame, ok := <-client.frames:
			if !ok {
				return false
			}
			if frame.ID == "" && frame.Method == method {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

func TestHubRewindAndFastForwardAcrossCompactionAndResume(t *testing.T) {
	server := streamingMockServer(t, "mock reply")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	ag := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithConversationCompactor(stubCompactor{}),
		agent.WithSystemPrompt("initial sys"),
	)
	go ag.Run()
	rt, err := NewRuntimeWithPersistence(ag, database, directory)
	if err != nil {
		t.Fatalf("NewRuntimeWithPersistence: %v", err)
	}
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	ctrl := dialRawHub(t, h)
	defer ctrl.conn.Close()
	if resp := rawCall(t, ctrl, wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()}); resp.Error != "" {
		t.Fatalf("controller attach: %s", resp.Error)
	}
	if resp := rawCall(t, ctrl, wire.MethodEventsSubscribe, wire.EventsSubscribeParams{}); resp.Error != "" {
		t.Fatalf("subscribe: %s", resp.Error)
	}

	sendAndWait := func(req agent.Request) {
		t.Helper()
		if resp := rawCall(t, ctrl, wire.MethodSend, wire.SendParams{Request: req}); resp.Error != "" {
			t.Fatalf("send %q: %s", req.Content, resp.Error)
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case frame := <-ctrl.frames:
				if frame.Method != wire.NotifyEvent {
					continue
				}
				var ev wire.EventFrame
				if err := json.Unmarshal(frame.Params, &ev); err == nil && ev.End {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn end for %q", req.Content)
			}
		}
	}

	// Send prompt 1, an internal subagent wakeup (must NOT appear in rewind timeline), and prompt 2.
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-1", Content: "prompt one"})
	sendAndWait(agent.Request{Kind: agent.RequestKindSubagentEvent, TurnID: "turn-wake", Content: "[Subagent completed]"})
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-2", Content: "prompt two"})

	// Run /compact.
	sendAndWait(agent.Request{
		Kind:    agent.RequestKindCommand,
		ID:      "cmd-compact",
		Command: &agent.UserCommand{Name: agent.CommandCompact},
	})

	// Send prompt 3 after compaction.
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-3", Content: "prompt three"})

	// Update live system prompt to verify rewind refreshes messages[0].
	ag.SetSystemPrompt("updated live sys")

	// Attach a read-only viewer.
	viewer := dialRawHub(t, h)
	defer viewer.conn.Close()
	if resp := rawCall(t, viewer, wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: rt.SessionID()}); resp.Error != "" {
		t.Fatalf("viewer attach: %s", resp.Error)
	}
	if resp := rawCall(t, viewer, wire.MethodRewindExecute, wire.RewindExecuteParams{TargetID: "cp-1", Mode: "rewind"}); resp.Error == "" {
		t.Fatal("expected viewer rewind_execute to be rejected")
	}

	// Inspect timeline: must contain prompt 1, prompt 2, compaction divider, prompt 3 (no subagent wakeup).
	tlResp := rawCall(t, ctrl, wire.MethodRewindTimeline, nil)
	if tlResp.Error != "" {
		t.Fatalf("rewind_timeline error: %s", tlResp.Error)
	}
	var tl wire.RewindTimelineResult
	if err := json.Unmarshal(tlResp.Result, &tl); err != nil {
		t.Fatalf("decode rewind_timeline: %v", err)
	}
	if len(tl.Entries) != 4 || tl.Position != 4 || tl.HasForward {
		t.Fatalf("timeline = %+v, want 4 entries (p1, p2, compact, p3) at pos 4", tl)
	}
	if tl.Entries[2].Kind != session.CheckpointKindCompaction {
		t.Fatalf("entries[2] = %+v, want compaction divider", tl.Entries[2])
	}

	// Rewind past compaction to prompt 1.
	rwResp := rawCall(t, ctrl, wire.MethodRewindExecute, wire.RewindExecuteParams{TargetID: tl.Entries[0].ID, Mode: "rewind"})
	if rwResp.Error != "" {
		t.Fatalf("rewind_execute error: %s", rwResp.Error)
	}
	var rw wire.RewindExecuteResult
	if err := json.Unmarshal(rwResp.Result, &rw); err != nil {
		t.Fatalf("decode rewind_execute: %v", err)
	}
	if rw.Prompt != "prompt one" || rw.IsHead {
		t.Fatalf("rewind result = %+v, want prompt one / isHead:false", rw)
	}
	if len(rw.Window.Items) != 0 {
		t.Fatalf("rewound window items = %d, want 0", len(rw.Window.Items))
	}

	// Verify live system prompt was refreshed in messages[0].
	histBytes, err := ag.EncodeHistory()
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	msgs, _, err := session.DecodeHistory(histBytes)
	if err != nil {
		t.Fatalf("DecodeHistory: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("rewound history len = %d, want 1 system message", len(msgs))
	}
	sysText, ok := msgs[0].Parts[0].(llms.TextContent)
	if !ok || !strings.Contains(sysText.Text, "updated live sys") {
		t.Fatalf("messages[0] = %#v, want updated live sys", msgs[0])
	}

	// Viewer must receive NotifyTranscriptReset.
	if !waitRawNotification(t, viewer, wire.NotifyTranscriptReset, 2*time.Second) {
		t.Fatal("viewer did not receive transcript_reset notification")
	}

	// Preview transcript while rewound still includes prompt three.
	prevResp := rawCall(t, ctrl, wire.MethodRewindPreview, nil)
	if prevResp.Error != "" {
		t.Fatalf("rewind_preview error: %s", prevResp.Error)
	}
	var prev wire.RewindPreviewResult
	if err := json.Unmarshal(prevResp.Result, &prev); err != nil {
		t.Fatalf("decode rewind_preview: %v", err)
	}
	var snap transcript.Snapshot
	if err := json.Unmarshal(prev.Transcript, &snap); err != nil {
		t.Fatalf("decode preview transcript: %v", err)
	}
	foundPrompt3 := false
	for _, it := range snap.Items {
		if it.Kind == transcript.KindUserMessage && it.Text == "prompt three" {
			foundPrompt3 = true
		}
	}
	if !foundPrompt3 {
		t.Fatalf("preview transcript missing prompt three: %+v", snap.Items)
	}

	// Fast-forward back to head.
	ffResp := rawCall(t, ctrl, wire.MethodRewindExecute, wire.RewindExecuteParams{TargetID: session.RewindHeadTargetID, Mode: "fast-forward"})
	if ffResp.Error != "" {
		t.Fatalf("fast-forward head error: %s", ffResp.Error)
	}
	var ff wire.RewindExecuteResult
	if err := json.Unmarshal(ffResp.Result, &ff); err != nil {
		t.Fatalf("decode fast-forward: %v", err)
	}
	if !ff.IsHead || ff.Prompt != "" || ff.TotalItems == 0 {
		t.Fatalf("fast-forward head = %+v", ff)
	}

	// Close hub A and restore session into hub B: persisted checkpoints must survive resume!
	sessionID := rt.SessionID()
	ctrl.conn.Close()
	viewer.conn.Close()
	h.Close()

	agB := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	go agB.Run()
	rtB, err := NewRuntimeWithPersistence(agB, database, directory)
	if err != nil {
		t.Fatalf("rtB: %v", err)
	}
	hubB, err := New(rtB)
	if err != nil {
		t.Fatalf("hubB: %v", err)
	}
	defer hubB.Close()

	handoff, err := agB.PrepareSessionRestore(sessionID)
	if err != nil {
		t.Fatalf("PrepareSessionRestore: %v", err)
	}
	if err := handoff.Commit(func() error { return rtB.installRestore(handoff) }); err != nil {
		t.Fatalf("handoff.Commit: %v", err)
	}

	entriesB, posB, hasForwardB := rtB.timeline.Entries()
	if len(entriesB) != 4 || posB != 4 || hasForwardB {
		t.Fatalf("restored timeline = len:%d pos:%d hasForward:%t, want 4/4/false", len(entriesB), posB, hasForwardB)
	}
}
