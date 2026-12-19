package hub

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

// streamingMockServer serves one OpenAI-style completion streaming the
// given text, matching the agent llm test fixture style.
func streamingMockServer(t *testing.T, text string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})
		fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", encoded)
	}))
}

func mockAgentConfig(serverURL string) *config.Config {
	return &config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
		"test": {BaseURL: serverURL, APIKey: "dummy", Model: "test-model"},
	}}
}

func TestHubServeConnRoundTrip(t *testing.T) {
	server := streamingMockServer(t, "Hi there")
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	hubSide, clientSide := net.Pipe()
	go h.ServeConn(hubSide)
	client := tui.NewRemoteAgentClient(clientSide)
	defer client.Close()

	if _, err := client.AttachSession(rt.SessionID()); err != nil {
		t.Fatalf("attach session: %v", err)
	}
	events, cancel := client.Subscribe()
	defer cancel()

	if err := client.Send(&agent.Request{Content: "hello hub", TurnID: "turn-abc"}); err != nil {
		t.Fatalf("send: %v", err)
	}

	deadline := time.After(15 * time.Second)
	var (
		turnEvents   []*agent.Event
		observedSeqs []uint64
		assistant    strings.Builder
		lastSeq      uint64
		sawState     = map[agent.EventKind]bool{}
		completed    bool
	)
	for !completed {
		select {
		case event := <-events:
			if event == nil {
				t.Fatal("subscription closed before the turn completed")
			}
			if event.Seq <= lastSeq {
				t.Fatalf("event seq %d did not exceed previous seq %d", event.Seq, lastSeq)
			}
			lastSeq = event.Seq
			observedSeqs = append(observedSeqs, event.Seq)
			switch event.Kind {
			case agent.EventKindModelState, agent.EventKindAgentState, agent.EventKindExecutorState:
				sawState[event.Kind] = true
			case agent.EventKindTurn:
				turnEvents = append(turnEvents, event)
				assistant.WriteString(event.Content)
				if event.End {
					completed = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn completion after %d events", len(turnEvents))
		}
	}

	if !sawState[agent.EventKindModelState] || !sawState[agent.EventKindAgentState] {
		t.Fatalf("subscribe-state frames missing: %v", sawState)
	}
	if assistant.String() != "Hi there" {
		t.Errorf("streamed content = %q, want %q", assistant.String(), "Hi there")
	}
	for _, event := range turnEvents {
		if event.TurnID != "turn-abc" {
			t.Fatalf("turn event %d carries turn ID %q, want turn-abc", event.Seq, event.TurnID)
		}
	}

	// Hub-side capabilities surface through RPC.
	commands := client.Commands()
	var haveModel bool
	for _, command := range commands {
		if command.Name == agent.CommandModel {
			haveModel = true
		}
	}
	if !haveModel {
		t.Fatalf("commands_list = %v, want the models command", commands)
	}
	if client.BackgroundSubagents() {
		t.Fatalf("background_subagents reported active subagents without any spawn")
	}
	client.Terminate()

	// The hub projector mirrored the TUI's transcript: the user message
	// committed under user:turn-abc at send time, then the assistant text.
	snapshot := rt.Projector.Snapshot()
	model := a.ActiveModelState()
	var sawUser, sawAssistant bool
	for _, item := range snapshot.Items {
		switch item.Kind {
		case transcript.KindUserMessage:
			if item.ID == "user:turn-abc" && item.Text == "hello hub" && item.Model == model.ModelID && item.Provider == model.ProviderName {
				sawUser = true
			}
		case transcript.KindAssistantText:
			if item.Text == "Hi there" {
				sawAssistant = true
			}
		}
	}
	if !sawUser {
		t.Fatalf("projector items = %#v, want the user:turn-abc message", snapshot.Items)
	}
	if !sawAssistant {
		t.Fatalf("projector items = %#v, want the assistant text", snapshot.Items)
	}

	// The journal carries every sequenced frame the client observed, in the
	// same order.
	if last := rt.Journal.lastSeq(); last != lastSeq {
		t.Fatalf("journal last seq = %d, client last seq = %d", last, lastSeq)
	}
	_, replayed, _, oldest := rt.Journal.subscribe(0, nil)
	if oldest != 0 {
		t.Fatalf("oldest = %d, want 0", oldest)
	}
	if len(replayed) < len(observedSeqs) {
		t.Fatalf("journal replay = %d frames, want at least the %d observed frames", len(replayed), len(observedSeqs))
	}
	for index, seq := range observedSeqs {
		if replayed[index].Seq != seq {
			t.Fatalf("journal frame %d has seq %d, client observed %d", index, replayed[index].Seq, seq)
		}
	}
}

// trackedCloser records whether its Close was called, so tests can pin that
// ServeConn closes the hub end of the stream on exit (net.Pipe close on the
// client end would otherwise mask a leaked hub-side handle).
type trackedCloser struct {
	net.Conn
	closed atomic.Bool
}

func (c *trackedCloser) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// TestHubServeConnClosesHubSideOnExit pins the daemon-mirror close: when the
// client end goes away, ServeConn returns and closes its own end.
func TestHubServeConnClosesHubSideOnExit(t *testing.T) {
	server := streamingMockServer(t, "noop")
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	hubSide, clientSide := net.Pipe()
	tracked := &trackedCloser{Conn: hubSide}
	done := make(chan struct{})
	go func() {
		h.ServeConn(tracked)
		close(done)
	}()
	if err := clientSide.Close(); err != nil {
		t.Fatalf("close client end: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ServeConn did not return after the client end closed")
	}
	if !tracked.closed.Load() {
		t.Fatal("ServeConn exited without closing the hub end of the stream")
	}
}

// TestHubEventsSubscribeStateSnapshots verifies that events_subscribe with
// FromSeq == AttachSeq delivers cached ModelState, AgentState, and
// ExecutorState snapshots with Seq == 0 without changing AttachSeq, while
// FromSeq == 0 replays the sequenced frames without duplicating them.
func TestHubEventsSubscribeStateSnapshots(t *testing.T) {
	server := streamingMockServer(t, "noop")
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	// Wait until the runtime has journaled its initial ModelState, AgentState,
	// and ExecutorState frames.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, replayed, _, _ := rt.Journal.subscribe(0, nil)
		seen := make(map[agent.EventKind]bool)
		for _, frame := range replayed {
			seen[frame.Kind] = true
		}
		if seen[agent.EventKindModelState] && seen[agent.EventKindAgentState] && seen[agent.EventKindExecutorState] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for initial state frames, saw %v", seen)
		}
		time.Sleep(10 * time.Millisecond)
	}
	attachSeq := rt.Journal.lastSeq()
	if attachSeq == 0 {
		t.Fatal("expected non-zero attachSeq after initial state events")
	}

	// Subscribe with FromSeq == attachSeq over the wire and verify Seq == 0
	// state snapshots arrive right after EventsSubscribeResult.
	t.Run("from_attach_seq", func(t *testing.T) {
		hubSide, clientSide := net.Pipe()
		go h.ServeConn(hubSide)
		defer clientSide.Close()

		client := tui.NewRemoteAgentClient(clientSide)
		defer client.Close()
		attach, err := client.AttachSession(rt.SessionID())
		if err != nil {
			t.Fatalf("attach session: %v", err)
		}
		if attach.AttachSeq < attachSeq {
			t.Fatalf("AttachSeq = %d, want >= %d", attach.AttachSeq, attachSeq)
		}
		client.SetInitialAttach(tui.AttachedSession{Attach: attach})
		events, cancel := client.Subscribe()
		defer cancel()

		got := make(map[agent.EventKind]*agent.Event)
		waitDeadline := time.After(5 * time.Second)
		for len(got) < 3 {
			select {
			case ev := <-events:
				if ev.Kind == agent.EventKindModelState || ev.Kind == agent.EventKindAgentState || ev.Kind == agent.EventKindExecutorState {
					if ev.Seq != 0 {
						t.Fatalf("expected Seq == 0 for state snapshot %s, got %d", ev.Kind, ev.Seq)
					}
					got[ev.Kind] = ev
				}
			case <-waitDeadline:
				t.Fatalf("timed out waiting for state snapshots; got %v", got)
			}
		}
		if got[agent.EventKindModelState].ModelState == nil || got[agent.EventKindModelState].ModelState.ModelID == "" {
			t.Fatalf("model_state snapshot missing ModelID: %+v", got[agent.EventKindModelState])
		}
		if got[agent.EventKindAgentState].AgentState == nil {
			t.Fatalf("agent_state snapshot missing payload: %+v", got[agent.EventKindAgentState])
		}
		if got[agent.EventKindExecutorState].ExecutorState == nil {
			t.Fatalf("executor_state snapshot missing payload: %+v", got[agent.EventKindExecutorState])
		}
	})

	// Subscribe with FromSeq == 0 and verify state frames are replayed once
	// with their original non-zero Seq (no duplicate Seq == 0 snapshots).
	t.Run("from_zero_no_duplicates", func(t *testing.T) {
		hubSide, clientSide := net.Pipe()
		go h.ServeConn(hubSide)
		defer clientSide.Close()

		client := tui.NewRemoteAgentClient(clientSide)
		defer client.Close()
		if _, err := client.ViewSession(rt.SessionID()); err != nil {
			t.Fatalf("view session: %v", err)
		}
		events, cancel := client.Subscribe()
		defer cancel()

		counts := make(map[agent.EventKind]int)
		waitDeadline := time.After(5 * time.Second)
		for counts[agent.EventKindModelState] == 0 || counts[agent.EventKindAgentState] == 0 || counts[agent.EventKindExecutorState] == 0 {
			select {
			case ev := <-events:
				if ev.Kind == agent.EventKindModelState || ev.Kind == agent.EventKindAgentState || ev.Kind == agent.EventKindExecutorState {
					if ev.Seq == 0 {
						t.Fatalf("unexpected Seq == 0 duplicate snapshot for %s when FromSeq == 0", ev.Kind)
					}
					counts[ev.Kind]++
				}
			case <-waitDeadline:
				t.Fatalf("timed out waiting for replayed state frames; counts=%v", counts)
			}
		}
		// Drain briefly to ensure no extra duplicate state frames were queued.
		drain := time.After(50 * time.Millisecond)
		for {
			select {
			case ev := <-events:
				if ev.Kind == agent.EventKindModelState || ev.Kind == agent.EventKindAgentState || ev.Kind == agent.EventKindExecutorState {
					counts[ev.Kind]++
				}
			case <-drain:
				for _, kind := range []agent.EventKind{agent.EventKindModelState, agent.EventKindAgentState, agent.EventKindExecutorState} {
					if counts[kind] != 1 {
						t.Fatalf("count[%s] = %d, want 1 (no duplicates)", kind, counts[kind])
					}
				}
				return
			}
		}
	})
}
