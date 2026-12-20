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
// newQueueRewindTestRuntime builds the shared rig for the queue-rewind
// integration tests: a persisted runtime, a raw controller connection, and a
// sendAndWait helper that submits a user turn and waits for its end frame.
func newQueueRewindTestRuntime(t *testing.T) (*Runtime, *rawWireClient, func(agent.Request)) {
	t.Helper()
	server := streamingMockServer(t, "mock reply")
	t.Cleanup(server.Close)
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	ag := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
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
	t.Cleanup(h.Close)

	ctrl := dialRawHub(t, h)
	t.Cleanup(func() { ctrl.conn.Close() })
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
	return rt, ctrl, sendAndWait
}

// rewindToEntry rewinds to a timeline entry's checkpoint and returns the
// decoded result.
func rewindToEntry(t *testing.T, ctrl *rawWireClient, entry wire.RewindEntry) wire.RewindExecuteResult {
	t.Helper()
	resp := rawCall(t, ctrl, wire.MethodRewindExecute, wire.RewindExecuteParams{TargetID: entry.ID, Mode: "rewind"})
	if resp.Error != "" {
		t.Fatalf("rewind_execute to %q: %s", entry.ID, resp.Error)
	}
	var result wire.RewindExecuteResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("decode rewind_execute: %v", err)
	}
	return result
}

// rewindTimelineResult fetches the timeline result over the wire.
func rewindTimelineResult(t *testing.T, ctrl *rawWireClient) wire.RewindTimelineResult {
	t.Helper()
	resp := rawCall(t, ctrl, wire.MethodRewindTimeline, nil)
	if resp.Error != "" {
		t.Fatalf("rewind_timeline: %s", resp.Error)
	}
	var tl wire.RewindTimelineResult
	if err := json.Unmarshal(resp.Result, &tl); err != nil {
		t.Fatalf("decode rewind_timeline: %v", err)
	}
	return tl
}

// TestRewindExecuteDemotesDoingItemBySentTurn: rewinding to the checkpoint
// whose turn sent a doing queue item demotes it to todo (ActionRewindDemote),
// resetting the auto-attempt counter. A plain todo item is untouched, and
// queued items ride in the timeline result's separate Queued section — never
// as checkpoints.
func TestRewindExecuteDemotesDoingItemBySentTurn(t *testing.T) {
	rt, ctrl, sendAndWait := newQueueRewindTestRuntime(t)
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-1", Content: "first prompt"})
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-2", Content: "second prompt"})

	// Item A is doing, bound to turn-1 (what a manual send would bind).
	if _, err := rt.Queue.Add("instruction A"); err != nil {
		t.Fatalf("queue add: %v", err)
	}
	if _, err := rt.Queue.MarkSending("q-0", "user:turn-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}
	// Item B is a plain todo (untouched by any rewind).
	if _, err := rt.Queue.Add("instruction B"); err != nil {
		t.Fatalf("queue add B: %v", err)
	}

	tl := rewindTimelineResult(t, ctrl)
	if len(tl.Queued) != 2 {
		t.Fatalf("queued section = %+v, want both items", tl.Queued)
	}
	for _, entry := range tl.Entries {
		if entry.Kind == wire.RewindEntryKindQueued {
			t.Fatalf("queued item leaked into checkpoints: %+v", entry)
		}
	}
	// cp-1 is the state right before turn-1: the rewind undoes turn-1.
	rewindToEntry(t, ctrl, tl.Entries[0])

	if got := itemState(t, rt.Queue, "q-0"); got != wire.ItemStateTodo {
		t.Fatalf("doing item bound to the rewound turn = %v, want todo", got)
	}
	rt.Queue.mu.Lock()
	attempts := -1
	for i := range rt.Queue.items {
		if rt.Queue.items[i].ID == "q-0" {
			attempts = rt.Queue.items[i].AutoCount
		}
	}
	rt.Queue.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("demoted item auto count = %d, want reset to 0", attempts)
	}
	if got := itemState(t, rt.Queue, "q-1"); got != wire.ItemStateTodo {
		t.Fatalf("untouched todo item = %v, want todo", got)
	}
}

// TestRewindExecuteRevertsDoneItemAndLeavesUnrelated: rewinding to the
// checkpoint whose turn sent a done queue item reverts it to todo
// (ActionRewindRevertDone); a doing item bound to a surviving turn and an
// unbound todo item are untouched.
func TestRewindExecuteRevertsDoneItemAndLeavesUnrelated(t *testing.T) {
	rt, ctrl, sendAndWait := newQueueRewindTestRuntime(t)
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-1", Content: "first prompt"})
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-2", Content: "second prompt"})

	// Item B was sent with turn-2 and reported done; rewinding to turn-2's
	// checkpoint undoes turn-2, so B must revert to todo. Claim it first and
	// mark it done BEFORE claiming A: the one-Doing invariant would otherwise
	// repair A to todo when B claims. (B is added first, so B is q-0.)
	if _, err := rt.Queue.Add("instruction B"); err != nil {
		t.Fatalf("queue add B: %v", err)
	}
	if _, err := rt.Queue.MarkSending("q-0", "user:turn-2", "turn-2"); err != nil {
		t.Fatalf("mark sending B: %v", err)
	}
	if err := rt.Queue.MarkDone("q-0"); err != nil {
		t.Fatalf("mark done B: %v", err)
	}
	// Item A is now doing, bound to turn-1; the rewind below targets
	// turn-2's checkpoint, so A must survive untouched.
	if _, err := rt.Queue.Add("instruction A"); err != nil {
		t.Fatalf("queue add: %v", err)
	}
	if _, err := rt.Queue.MarkSending("q-1", "user:turn-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}

	tl := rewindTimelineResult(t, ctrl)
	// Entries: cp-1 before turn-1, cp-2 before turn-2. Rewind to cp-2.
	rewindToEntry(t, ctrl, tl.Entries[1])

	if got := itemState(t, rt.Queue, "q-0"); got != wire.ItemStateTodo {
		t.Fatalf("done item of the rewound turn = %v, want todo", got)
	}
	if got := itemState(t, rt.Queue, "q-1"); got != wire.ItemStateDoing {
		t.Fatalf("doing item bound to a surviving turn = %v, want doing (untouched)", got)
	}
}

// TestRewindExecuteMultiTurnRevertsAllUndoneQueueItems verifies B8: rewinding
// past multiple turns (T1 normal, T2 done queue item, T3 doing queue item)
// reverts EVERY queue item bound to any turn in entries[targetIdx:prevPos].
func TestRewindExecuteMultiTurnRevertsAllUndoneQueueItems(t *testing.T) {
	rt, ctrl, sendAndWait := newQueueRewindTestRuntime(t)
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-1", Content: "T1 normal prompt"})
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-2", Content: "T2 queued done"})
	sendAndWait(agent.Request{Kind: agent.RequestKindUser, TurnID: "turn-3", Content: "T3 queued doing"})

	id2, err := rt.Queue.Add("item for T2")
	if err != nil {
		t.Fatalf("add T2: %v", err)
	}
	if _, err := rt.Queue.MarkSending(id2, "user:turn-2", "turn-2"); err != nil {
		t.Fatalf("claim T2: %v", err)
	}
	if err := rt.Queue.MarkDone(id2); err != nil {
		t.Fatalf("done T2: %v", err)
	}

	id3, err := rt.Queue.Add("item for T3")
	if err != nil {
		t.Fatalf("add T3: %v", err)
	}
	if _, err := rt.Queue.MarkSending(id3, "user:turn-3", "turn-3"); err != nil {
		t.Fatalf("claim T3: %v", err)
	}

	tl := rewindTimelineResult(t, ctrl)
	if len(tl.Entries) < 3 {
		t.Fatalf("timeline entries = %d, want >= 3", len(tl.Entries))
	}
	// Rewind all the way back to T1 (Entries[0]), undoing T1, T2, and T3.
	rewindToEntry(t, ctrl, tl.Entries[0])

	if got := itemState(t, rt.Queue, id2); got != wire.ItemStateTodo {
		t.Fatalf("T2 done item after multi-turn rewind to T1 = %v, want todo", got)
	}
	if got := itemState(t, rt.Queue, id3); got != wire.ItemStateTodo {
		t.Fatalf("T3 doing item after multi-turn rewind to T1 = %v, want todo", got)
	}
}