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
	var haveSessions bool
	for _, command := range commands {
		if command.Name == agent.CommandSessions {
			haveSessions = true
		}
	}
	if !haveSessions {
		t.Fatalf("commands_list = %v, want the sessions command", commands)
	}
	if scope := client.SessionsScope(); scope != agent.SessionsScopeAll {
		t.Fatalf("sessions scope = %q, want %q for an agent without a session directory", scope, agent.SessionsScopeAll)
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
	_, replayed, oldest := rt.Journal.subscribe(0, nil)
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
