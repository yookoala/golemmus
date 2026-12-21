package hub

// Branch-out tests (plan 2026-12-16.001 phase 2 deliverable B): the
// minimal-context call's response is control plane only (never enters
// history/transcript/checkpoints), and the bounded-timeout path demotes the
// item to pending_user with a notice rather than retrying.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// branchOutStubCall records the requests it received and answers with
// scripted outcomes, standing in for the LLM.
type branchOutStubCall struct {
	mu       sync.Mutex
	requests []BranchOutRequest
	tools    []string
	calls    []branchOutStubResult
	index    int
}

type branchOutStubResult struct {
	outcome BranchOutOutcome
	err    error
}

func (s *branchOutStubCall) call(ctx context.Context, req BranchOutRequest, tool agent.QueueStatusTool) (BranchOutOutcome, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.tools = append(s.tools, tool.Info().Function.Name)
	var outcome BranchOutOutcome
	var err error
	if s.index < len(s.calls) {
		result := s.calls[s.index]
		outcome, err = result.outcome, result.err
	}
	s.index++
	s.mu.Unlock()
	return outcome, err
}

// newBranchOutTestRuntime builds a bare in-memory runtime (no database, so no
// coordinator save path interferes) with a doing item prepared.
func newBranchOutTestRuntime(t *testing.T) (*Runtime, string) {
	t.Helper()
	rt := NewRuntime(agent.NewAgent())
	rt.Queue.SetPaused(false)
	itemID, err := rt.Queue.Add("refactor the parser")
	if err != nil {
		t.Fatalf("queue add: %v", err)
	}
	if _, err := rt.Queue.MarkSending(itemID, "msg-1", "turn-1"); err != nil {
		t.Fatalf("mark sending: %v", err)
	}
	return rt, itemID
}

func itemState(t *testing.T, q *Queue, id string) wire.ItemState {
	t.Helper()
	for _, item := range q.List() {
		if item.ID == id {
			return item.State
		}
	}
	t.Fatalf("item %q not in queue", id)
	return ""
}

// TestBranchOutAppliesToolOutcomeAndKeepsHistoryUntouched: a successful
// branch-out flips the doing item and leaves the session history, the
// canonical transcript, and the rewind timeline exactly as they were — the
// response is control plane only.
func TestBranchOutAppliesToolOutcomeAndKeepsHistoryUntouched(t *testing.T) {
	rt, itemID := newBranchOutTestRuntime(t)
	_, err := appendTestHistory(rt.Agent, "earlier work", "earlier answer")
	if err != nil {
		t.Fatalf("install history: %v", err)
	}
	historyBefore, err := rt.Agent.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	rt.projMu.Lock()
	transcriptBefore, _ := json.Marshal(rt.Projector.Snapshot())
	rt.projMu.Unlock()
	timelineBefore, _, _ := rt.currentTimeline().Entries()

	stub := &branchOutStubCall{}
	stub.calls = []branchOutStubResult{{outcome: BranchOutOutcome{ItemID: itemID, Result: agent.QueueStatusDone}}}

	outcome, callErr := rt.runBranchOut(claimDoneItem(t, rt.Queue, itemID), 5*time.Second, stub.call)
	if callErr != nil {
		t.Fatalf("runBranchOut: %v", callErr)
	}
	if outcome.Result != agent.QueueStatusDone {
		t.Fatalf("outcome = %+v, want done", outcome)
	}
	if got := itemState(t, rt.Queue, itemID); got != wire.ItemStateDone {
		t.Fatalf("item state = %v, want done", got)
	}

	stub.mu.Lock()
	requests := stub.requests
	tools := stub.tools
	stub.mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("branch-out call count = %d, want 1", len(requests))
	}
	if tools[0] != "queue_status" {
		t.Fatalf("branch-out tool = %q, want queue_status", tools[0])
	}
	// The request history must carry the conversation tail, and the item's
	// text must appear in the final human message — never the branch-out
	// system instruction or response.
	if !strings.Contains(requests[0].Text, "refactor the parser") {
		t.Fatalf("request text = %q", requests[0].Text)
	}
	historyAfter, err := rt.Agent.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history after: %v", err)
	}
	if string(historyAfter) != string(historyBefore) {
		t.Fatal("branch-out must not append to conversation history")
	}
	rt.projMu.Lock()
	transcriptAfter, _ := json.Marshal(rt.Projector.Snapshot())
	rt.projMu.Unlock()
	if string(transcriptAfter) != string(transcriptBefore) {
		t.Fatal("branch-out must not touch the canonical transcript")
	}
	timelineAfter, _, _ := rt.currentTimeline().Entries()
	if len(timelineAfter) != len(timelineBefore) {
		t.Fatalf("branch-out must not record checkpoints: %d before, %d after", len(timelineBefore), len(timelineAfter))
	}
}

// claimDoneItem re-claims a doing item for the run (the queue keeps one doing
// item; runBranchOut reads it fresh).
func claimDoneItem(t *testing.T, q *Queue, id string) QueueItem {
	t.Helper()
	item, ok := q.DoingItem()
	if !ok {
		t.Fatalf("item %q is not doing", id)
	}
	return item
}

// TestBranchOutFailureDemotesWithNotice: a failed branch-out (provider error)
// demotes the item to pending_user and emits a notice instead of retrying —
// exactly one LLM call is made.
func TestBranchOutFailureDemotesWithNotice(t *testing.T) {
	rt, itemID := newBranchOutTestRuntime(t)
	stub := &branchOutStubCall{}
	stub.calls = []branchOutStubResult{{err: errors.New("provider exploded")}}

	var notices []string
	var noticeMu sync.Mutex
	rt.noticeSink = func(text string) {
		noticeMu.Lock()
		notices = append(notices, text)
		noticeMu.Unlock()
	}

	outcome, callErr := rt.runBranchOut(claimDoneItem(t, rt.Queue, itemID), 5*time.Second, stub.call)
	if callErr == nil {
		t.Fatal("failure should surface as an error")
	}
	if outcome.Result != "" {
		t.Fatalf("failed outcome = %+v, want zero", outcome)
	}
	if got := itemState(t, rt.Queue, itemID); got != wire.ItemStatePendingUser {
		t.Fatalf("failed branch-out state = %v, want pending_user", got)
	}
	stub.mu.Lock()
	calls := len(stub.requests)
	stub.mu.Unlock()
	if calls != 1 {
		t.Fatalf("LLM calls = %d, want exactly 1 (no retry)", calls)
	}
	if len(notices) != 1 {
		t.Fatalf("notices = %v, want one", notices)
	}
	if !strings.Contains(notices[0], itemID) || !strings.Contains(notices[0], "provider exploded") {
		t.Fatalf("notice = %q", notices[0])
	}
}

// TestBranchOutTimeoutDemotesWithNotice: the bounded timeout path — a hanging
// provider must demote the item to pending_user with a "timed out" notice
// within the timeout, never retry.
func TestBranchOutTimeoutDemotesWithNotice(t *testing.T) {
	rt, itemID := newBranchOutTestRuntime(t)
	hanging := func(ctx context.Context, _ BranchOutRequest, _ agent.QueueStatusTool) (BranchOutOutcome, error) {
		<-ctx.Done()
		return BranchOutOutcome{}, ctx.Err()
	}
	start := time.Now()
	_, callErr := rt.runBranchOut(claimDoneItem(t, rt.Queue, itemID), 300*time.Millisecond, hanging)
	if !errors.Is(callErr, context.DeadlineExceeded) {
		t.Fatalf("callErr = %v, want context.DeadlineExceeded", callErr)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("bounded timeout did not bound the call: %v", elapsed)
	}
	if got := itemState(t, rt.Queue, itemID); got != wire.ItemStatePendingUser {
		t.Fatalf("timed-out item state = %v, want pending_user", got)
	}
	rt.projMu.Lock()
	snapshot, _ := json.Marshal(rt.Projector.Snapshot())
	rt.projMu.Unlock()
	if !strings.Contains(string(snapshot), "timed out") {
		t.Fatalf("transcript lacks the timeout notice: %s", snapshot)
	}
}

// TestBranchOutFailureNoticeGuardedOnDemote: the "could not be classified"
// notice is guarded on the pending_user write landing. An item discarded
// mid-flight cannot be parked, so no notice fires — the user is not told to
// await a reply on an item that no longer exists.
func TestBranchOutFailureNoticeGuardedOnDemote(t *testing.T) {
	rt, itemID := newBranchOutTestRuntime(t)
	stub := &branchOutStubCall{calls: []branchOutStubResult{{err: errors.New("provider exploded")}}}

	var notices []string
	var noticeMu sync.Mutex
	rt.noticeSink = func(text string) {
		noticeMu.Lock()
		notices = append(notices, text)
		noticeMu.Unlock()
	}

	// Discard the doing item mid-flight (the harness's claim is a copy; the
	// discard goes through the real queue).
	if err := rt.Queue.Remove(itemID); err != nil {
		t.Fatalf("discard item: %v", err)
	}
	item, ok := rt.Queue.DoingItem()
	if ok {
		t.Fatalf("discarded item still reported doing: %+v", item)
	}
	// Run the branch-out on the discarded item's snapshot, as a fired
	// branch-out would.
	outcome, callErr := rt.runBranchOut(QueueItem{ID: itemID, Text: "gone"}, time.Second, stub.call)
	if callErr == nil {
		t.Fatal("failure should surface as an error")
	}
	_ = outcome

	if len(notices) != 0 {
		t.Fatalf("notices = %v, want none for a discarded item", notices)
	}
}

// TestBranchOutLLMCallParsesToolResponse exercises the production LLM call
// against a stub HTTP server returning a queue_status tool call (the same
// provider client the production path builds), verifying the request shape:
// system instruction first, tools carry queue_status, the item text arrives.
func TestBranchOutLLMCallParsesToolResponse(t *testing.T) {
	var sawTool bool
	var sawSystemPrompt bool
	var sawItemText bool
	var sawMaxTokens bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			MaxCompletionTokens *int  `json:"max_completion_tokens"`
			Messages            []struct {
				Role     string `json:"role"`
				Content  string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		for _, tool := range payload.Tools {
			if tool.Function.Name == "queue_status" {
				sawTool = true
			}
		}
		if len(payload.Messages) > 0 && payload.Messages[0].Role == "system" && strings.Contains(payload.Messages[0].Content, "control-plane") {
			sawSystemPrompt = true
		}
		for _, message := range payload.Messages {
			if strings.Contains(message.Content, "refactor the parser") {
				sawItemText = true
			}
		}
		sawMaxTokens = payload.MaxCompletionTokens != nil && *payload.MaxCompletionTokens > 0
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"queue_status","arguments":"{\"item_id\":\"q-1\",\"result\":\"pending_user\"}"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	defer server.Close()

	call := branchOutLLMCall(provider.NewCustomOpenAILLM("dummy", server.URL, "test-model"))
	outcome, err := call(context.Background(), BranchOutRequest{ItemID: "q-1", Text: "refactor the parser"}, agent.NewQueueStatusTool("q-1", nil))
	if err != nil {
		t.Fatalf("branch-out call: %v", err)
	}
	if outcome.Result != agent.QueueStatusPendingUser || outcome.ItemID != "q-1" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if !sawTool {
		t.Fatal("expected the request to carry the queue_status tool")
	}
	if !sawSystemPrompt {
		t.Fatal("expected the branch-out system instruction")
	}
	if !sawItemText {
		t.Fatal("expected the doing item's text in the request")
	}
	if !sawMaxTokens {
		t.Fatal("expected a bounded max-tokens option")
	}
}

// TestBranchOutLLMCallRejectsProse: a model answering with text instead of
// the queue_status tool call is a failure (the item demotes, never silently
// vanishes).
func TestBranchOutLLMCallRejectsProse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"looks done to me"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	call := branchOutLLMCall(provider.NewCustomOpenAILLM("dummy", server.URL, "test-model"))
	if _, err := call(context.Background(), BranchOutRequest{ItemID: "q-1"}, agent.NewQueueStatusTool("q-1", nil)); err == nil {
		t.Fatal("prose answer should fail the branch-out call")
	}
}

// TestBranchOutRequestTailIsCapped verifies H6: branchOutRequest strips
// leading system messages so branchOutSystemPrompt is the sole system message
// sent to the LLM, and caps the non-system history tail to branchOutHistoryTail.
func TestBranchOutRequestTailIsCapped(t *testing.T) {
	rt := NewRuntime(agent.NewAgent())
	rt.Agent.InitializeHistory()
	messages := []session.Message{
		session.TextMessage(session.RoleSystem, "session system prompt"),
	}
	for i := 0; i < branchOutHistoryTail+10; i++ {
		if i%2 == 0 {
			messages = append(messages, session.TextMessage(session.RoleUser, "human turn"))
		} else {
			messages = append(messages, session.Message{
				Role: session.RoleAssistant,
				Parts: []session.Part{
					session.ReasoningPart{Text: "private branchout reasoning", Provider: "p", Model: "m"},
					session.TextPart{Text: "ai turn"},
				},
			})
		}
	}
	encoded, err := session.EncodeHistory(messages, len(messages)-2)
	if err != nil {
		t.Fatalf("EncodeHistory: %v", err)
	}
	if err := rt.Agent.RestoreHistory(encoded); err != nil {
		t.Fatalf("RestoreHistory: %v", err)
	}

	request := rt.branchOutRequest(QueueItem{ID: "q-x", Text: "review"})
	if len(request.History) != branchOutHistoryTail {
		t.Fatalf("history tail = %d, want %d", len(request.History), branchOutHistoryTail)
	}
	for i, msg := range request.History {
		if msg.Role == session.RoleSystem {
			t.Fatalf("request.History[%d] unexpectedly has system role", i)
		}
		for _, part := range msg.Parts {
			if _, ok := part.(session.ReasoningPart); ok {
				t.Fatalf("request.History[%d] unexpectedly retained reasoning part", i)
			}
		}
	}

	// Verify the outbound LLM request carries exactly 1 system message.
	var systemCount int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		var payload struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		for _, m := range payload.Messages {
			if m.Role == "system" {
				systemCount++
			}
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"queue_status","arguments":"{\"item_id\":\"q-x\",\"result\":\"done\"}"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	defer server.Close()

	call := branchOutLLMCall(provider.NewCustomOpenAILLM("dummy", server.URL, "test-model"))
	if _, err := call(context.Background(), request, agent.NewQueueStatusTool("q-x", nil)); err != nil {
		t.Fatalf("branchOutLLMCall: %v", err)
	}
	if systemCount != 1 {
		t.Fatalf("outbound branch-out system message count = %d, want 1", systemCount)
	}
}

// TestBranchOutStaleCheckDiscardsOutcome verifies B1 at the branch-out level:
// when isStale returns true after the LLM call completes, the outcome is
// discarded without mutating the queue or emitting a notice.
func TestBranchOutStaleCheckDiscardsOutcome(t *testing.T) {
	rt, itemID := newBranchOutTestRuntime(t)
	stub := &branchOutStubCall{
		calls: []branchOutStubResult{{outcome: BranchOutOutcome{ItemID: itemID, Result: agent.QueueStatusDone}}},
	}
	_, appliedDone, err := rt.runBranchOutWithStaleCheck(claimDoneItem(t, rt.Queue, itemID), time.Second, stub.call, func() bool {
		return true
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if appliedDone {
		t.Fatal("stale branch-out must not report appliedDone=true")
	}
	if got := itemState(t, rt.Queue, itemID); got != wire.ItemStateDoing {
		t.Fatalf("stale branch-out mutated item to %v, want doing", got)
	}
}

// appendTestHistory installs a system+prompt+answer history into the agent
// (through the exported RestoreHistory surface, the same route a cold attach
// takes) and returns the messages.
func appendTestHistory(a *agent.Agent, prompt, answer string) ([]session.Message, error) {
	messages := []session.Message{
		session.TextMessage(session.RoleSystem, "test system prompt"),
		session.TextMessage(session.RoleUser, prompt),
		session.TextMessage(session.RoleAssistant, answer),
	}
	encoded, err := session.EncodeHistory(messages, 1)
	if err != nil {
		return nil, err
	}
	if err := a.RestoreHistory(encoded); err != nil {
		return nil, err
	}
	return a.GetHistory()
}
