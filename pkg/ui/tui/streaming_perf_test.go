package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestWaitForAgentEventStreamCoalescing(t *testing.T) {
	t.Run("single buffered delta returns agentEventMsg", func(t *testing.T) {
		ch := make(chan *agent.Event, 4)
		ev := &agent.Event{
			Kind:    agent.EventKindTurn,
			TurnID:  "t1",
			Type:    agent.EventTypeText,
			Phase:   agent.TurnPhaseStreamingText,
			Content: "hello",
		}
		ch <- ev
		msg := waitForAgentEventStream(ch)()
		single, ok := msg.(agentEventMsg)
		if !ok {
			t.Fatalf("got %T, want agentEventMsg", msg)
		}
		if single.err != nil || single.event != ev {
			t.Fatalf("unexpected agentEventMsg: %+v", single)
		}
	})

	t.Run("multiple buffered deltas coalesce in FIFO order", func(t *testing.T) {
		ch := make(chan *agent.Event, 8)
		want := []string{"a", "b", "c", "d"}
		for i, tok := range want {
			phase := agent.TurnPhaseStreamingText
			evType := agent.EventTypeText
			if i == 0 {
				phase = agent.TurnPhaseStreamingReasoning
				evType = agent.EventTypeReasoning
			}
			ch <- &agent.Event{
				Kind:    agent.EventKindTurn,
				TurnID:  "t1",
				Type:    evType,
				Phase:   phase,
				Content: tok,
			}
		}
		msg := waitForAgentEventStream(ch)()
		batch, ok := msg.(agentEventBatchMsg)
		if !ok {
			t.Fatalf("got %T, want agentEventBatchMsg", msg)
		}
		if batch.closed {
			t.Fatal("expected closed=false")
		}
		if len(batch.batch) != len(want) {
			t.Fatalf("batch len = %d, want %d", len(batch.batch), len(want))
		}
		for i, tok := range want {
			if batch.batch[i].Content != tok {
				t.Fatalf("batch[%d].Content = %q, want %q", i, batch.batch[i].Content, tok)
			}
		}
	})

	t.Run("respects maxAgentEventBatchSize cap", func(t *testing.T) {
		total := maxAgentEventBatchSize + 6
		ch := make(chan *agent.Event, total)
		for i := 0; i < total; i++ {
			ch <- &agent.Event{
				Kind:    agent.EventKindTurn,
				TurnID:  "t1",
				Type:    agent.EventTypeText,
				Phase:   agent.TurnPhaseStreamingText,
				Content: "x",
			}
		}
		msg1 := waitForAgentEventStream(ch)()
		b1, ok := msg1.(agentEventBatchMsg)
		if !ok || len(b1.batch) != maxAgentEventBatchSize {
			t.Fatalf("first batch = %T len=%d, want agentEventBatchMsg len=%d", msg1, len(b1.batch), maxAgentEventBatchSize)
		}
		msg2 := waitForAgentEventStream(ch)()
		b2, ok := msg2.(agentEventBatchMsg)
		if !ok || len(b2.batch) != 6 {
			t.Fatalf("second batch = %T len=%d, want agentEventBatchMsg len=6", msg2, len(b2.batch))
		}
	})

	t.Run("stops at non-delta End or ToolCall boundary", func(t *testing.T) {
		ch := make(chan *agent.Event, 8)
		ch <- &agent.Event{Kind: agent.EventKindTurn, TurnID: "t1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "tok1"}
		ch <- &agent.Event{Kind: agent.EventKindTurn, TurnID: "t1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "tok2"}
		ch <- &agent.Event{Kind: agent.EventKindTurn, TurnID: "t1", Phase: agent.TurnPhaseCompleted, End: true}
		ch <- &agent.Event{Kind: agent.EventKindTurn, TurnID: "t2", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "next-turn"}

		msg1 := waitForAgentEventStream(ch)()
		b1, ok := msg1.(agentEventBatchMsg)
		if !ok {
			t.Fatalf("got %T, want agentEventBatchMsg", msg1)
		}
		if len(b1.batch) != 3 || !b1.batch[2].End {
			t.Fatalf("expected 3 events ending with End=true, got %+v", b1.batch)
		}
		if len(ch) != 1 {
			t.Fatalf("expected 1 remaining event in channel after End boundary, got %d", len(ch))
		}
	})

	t.Run("stops on channel close after buffered deltas", func(t *testing.T) {
		ch := make(chan *agent.Event, 4)
		ch <- &agent.Event{Kind: agent.EventKindTurn, TurnID: "t1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "tok1"}
		close(ch)

		msg := waitForAgentEventStream(ch)()
		batch, ok := msg.(agentEventBatchMsg)
		if !ok {
			t.Fatalf("got %T, want agentEventBatchMsg", msg)
		}
		if !batch.closed || len(batch.batch) != 1 || batch.batch[0].Content != "tok1" {
			t.Fatalf("unexpected closed batch: %+v", batch)
		}
	})

	t.Run("non-delta first event returns agentEventMsg immediately", func(t *testing.T) {
		ch := make(chan *agent.Event, 4)
		first := &agent.Event{Kind: agent.EventKindModelState, ModelState: &agent.ModelState{ModelID: "m1"}}
		ch <- first
		ch <- &agent.Event{Kind: agent.EventKindTurn, TurnID: "t1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "tok"}

		msg := waitForAgentEventStream(ch)()
		single, ok := msg.(agentEventMsg)
		if !ok || single.event != first {
			t.Fatalf("got %T (%+v), want single agentEventMsg for first", msg, msg)
		}
		if len(ch) != 1 {
			t.Fatalf("expected second event to remain buffered, len(ch)=%d", len(ch))
		}
	})

	t.Run("closed empty channel returns error agentEventMsg", func(t *testing.T) {
		ch := make(chan *agent.Event)
		close(ch)
		msg := waitForAgentEventStream(ch)()
		single, ok := msg.(agentEventMsg)
		if !ok || single.err == nil {
			t.Fatalf("got %T (%+v), want agentEventMsg with err", msg, msg)
		}
	})
}

func TestAgentEventBatchMsgUpdateAndSingleReader(t *testing.T) {
	ch := make(chan *agent.Event, 4)
	sentinel := &agent.Event{Kind: agent.EventKindModelState, ModelState: &agent.ModelState{ModelID: "after-batch"}}
	ch <- sentinel

	m := NewBasicStateModel()
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.Initialized = true
	m.Receiving = true
	m.ActiveTurnID = "turn-1"
	m.StopConfirmationUntil = time.Now().Add(5 * time.Second)
	m.ensureRuntime().events = ch

	stats := &agent.SpeedStats{LiveTPS: 45.2, LastTPS: 40.0, AvgTPS: 42.0, Generations: 1}
	batchMsg := agentEventBatchMsg{
		events: ch,
		batch: []*agent.Event{
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "Hello "},
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "world!", SpeedStats: stats},
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Phase: agent.TurnPhaseCompleted, End: true},
		},
	}

	updated, cmd := m.Update(batchMsg)
	bm := updated.(BasicStateModel)

	if bm.Receiving {
		t.Fatal("expected Receiving=false after batch ending with End=true")
	}
	if !bm.StopConfirmationUntil.IsZero() {
		t.Fatal("expected StopConfirmationUntil cleared on batch with End=true")
	}
	if bm.LatestToken != "world!" {
		t.Fatalf("LatestToken = %q, want %q", bm.LatestToken, "world!")
	}
	if bm.HubSpeedStats == nil || bm.HubSpeedStats.LiveTPS != 0 || bm.HubSpeedStats.AvgTPS != 42.0 {
		t.Fatalf("unexpected HubSpeedStats: %+v", bm.HubSpeedStats)
	}
	snap := bm.Conversation.Transcript.Snapshot()
	var combined strings.Builder
	for _, item := range snap.Items {
		combined.WriteString(item.Text)
	}
	if !strings.Contains(combined.String(), "Hello world!") {
		t.Fatalf("transcript missing coalesced tokens in order: %q", combined.String())
	}

	// Verify waitForNextEvent was scheduled exactly once (consuming sentinel once).
	if cmd == nil {
		t.Fatal("expected non-nil command scheduling waitForNextEvent")
	}
	var waitMsgs int
	var collect func(tea.Cmd)
	collect = func(c tea.Cmd) {
		if c == nil {
			return
		}
		res := c()
		switch v := res.(type) {
		case tea.BatchMsg:
			for _, sub := range v {
				collect(sub)
			}
		case agentEventMsg:
			if v.event == sentinel {
				waitMsgs++
			}
		}
	}
	collect(cmd)
	if waitMsgs != 1 {
		t.Fatalf("expected exactly 1 waitForAgentEventStream read, got %d", waitMsgs)
	}
}

func TestAgentEventBatchMsgClosedHandlesStreamErrorWithoutReArming(t *testing.T) {
	ch := make(chan *agent.Event)
	close(ch)

	m := NewBasicStateModel()
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.Initialized = true
	m.Receiving = true
	m.ActiveTurnID = "turn-1"
	m.StopConfirmationUntil = time.Now().Add(5 * time.Second)

	batchMsg := agentEventBatchMsg{
		events: ch,
		closed: true,
		batch: []*agent.Event{
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "partial"},
		},
	}

	updated, cmd := m.Update(batchMsg)
	bm := updated.(BasicStateModel)

	if bm.Receiving {
		t.Fatal("expected Receiving=false on closed batch")
	}
	if !bm.StopConfirmationUntil.IsZero() {
		t.Fatal("expected StopConfirmationUntil cleared on closed batch")
	}
	if bm.SessionError != "Agent event channel failed" {
		t.Fatalf("SessionError = %q, want %q", bm.SessionError, "Agent event channel failed")
	}
	// Ensure no waitForAgentEventStream was scheduled (which would immediately
	// produce another agentEventMsg error from the closed channel).
	var checkNoReader func(tea.Cmd)
	checkNoReader = func(c tea.Cmd) {
		if c == nil {
			return
		}
		res := c()
		switch v := res.(type) {
		case tea.BatchMsg:
			for _, sub := range v {
				checkNoReader(sub)
			}
		case agentEventMsg:
			t.Fatalf("closed batch must not re-arm waitForAgentEventStream, got %+v", v)
		}
	}
	checkNoReader(cmd)
}

func TestFullScreenOutputStateModelHandlesAgentEventBatchMsg(t *testing.T) {
	m := NewBasicStateModel()
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.Initialized = true
	m.Receiving = true
	m.ActiveTurnID = "turn-1"
	fs := NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox)

	batchMsg := agentEventBatchMsg{
		batch: []*agent.Event{
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "Focus "},
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "mode!"},
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Phase: agent.TurnPhaseCompleted, End: true},
		},
	}

	updated, _ := fs.Update(batchMsg)
	fsOut := updated.(FullScreenOutputStateModel)
	if fsOut.Receiving {
		t.Fatal("expected FullScreenOutputStateModel Receiving=false after End=true batch")
	}
	if !fsOut.peekActive || fsOut.LatestToken != "mode!" {
		t.Fatalf("expected peekActive=true and LatestToken='mode!', got peekActive=%v LatestToken=%q", fsOut.peekActive, fsOut.LatestToken)
	}
	snap := fsOut.Conversation.Transcript.Snapshot()
	var combined strings.Builder
	for _, item := range snap.Items {
		combined.WriteString(item.Text)
	}
	if !strings.Contains(combined.String(), "Focus mode!") {
		t.Fatalf("Focus Mode transcript missing batched tokens: %q", combined.String())
	}
}

func TestPureStreamingToolCallDeltaSkipsRefreshConversation(t *testing.T) {
	g := &GlobalState{}
	g.Receiving = true
	g.ActiveTurnID = "turn-1"
	g.ensureConversation()

	stats := &agent.SpeedStats{LiveTPS: 55.0}
	eff := g.Update(agentEventMsg{
		event: &agent.Event{
			Kind:         agent.EventKindTurn,
			TurnID:       "turn-1",
			GenerationID: "gen-1",
			Type:         agent.EventTypeToolCallRequest,
			Phase:        agent.TurnPhaseStreamingToolCall,
			Detail:       "read_file",
			Content:      `{"path":"`,
			SpeedStats:   stats,
		},
	})
	if eff.RefreshConversation {
		t.Fatal("pure TurnPhaseStreamingToolCall byte delta must not set RefreshConversation=true")
	}
	if g.ToolCallBytes != len(`{"path":"`) {
		t.Fatalf("ToolCallBytes = %d, want %d", g.ToolCallBytes, len(`{"path":"`))
	}
	if g.LatestToken != `{"path":"` || eff.TokenPeek != `{"path":"` {
		t.Fatalf("LatestToken=%q TokenPeek=%q, want %q", g.LatestToken, eff.TokenPeek, `{"path":"`)
	}
	if g.HubSpeedStats == nil || g.HubSpeedStats.LiveTPS != 55.0 {
		t.Fatalf("HubSpeedStats = %+v, want LiveTPS=55.0", g.HubSpeedStats)
	}

	// Batched pure tool-call deltas also keep RefreshConversation=false and accumulate ToolCallBytes.
	batchEff := g.Update(agentEventBatchMsg{
		batch: []*agent.Event{
			{
				Kind:         agent.EventKindTurn,
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Type:         agent.EventTypeToolCallRequest,
				Phase:        agent.TurnPhaseStreamingToolCall,
				Detail:       "read_file",
				Content:      `main.go`,
			},
			{
				Kind:         agent.EventKindTurn,
				TurnID:       "turn-1",
				GenerationID: "gen-1",
				Type:         agent.EventTypeToolCallRequest,
				Phase:        agent.TurnPhaseStreamingToolCall,
				Detail:       "read_file",
				Content:      `"}`,
			},
		},
	})
	if batchEff.RefreshConversation {
		t.Fatal("batch of pure TurnPhaseStreamingToolCall byte deltas must not set RefreshConversation=true")
	}
	wantBytes := len(`{"path":"main.go"}`)
	if g.ToolCallBytes != wantBytes {
		t.Fatalf("ToolCallBytes = %d, want %d", g.ToolCallBytes, wantBytes)
	}

	// Structured ToolCall event (ToolCall != nil) MUST still set RefreshConversation=true.
	toolStartEff := g.Update(agentEventMsg{
		event: &agent.Event{
			Kind:         agent.EventKindTurn,
			TurnID:       "turn-1",
			GenerationID: "gen-1",
			Type:         agent.EventTypeToolCallRequest,
			Phase:        agent.TurnPhaseExecutingTool,
			ToolCall: &agent.ToolCallEvent{
				CallID:    "call-1",
				Name:      "read_file",
				Arguments: `{"path":"main.go"}`,
				State:     agent.ToolCallStateStarted,
			},
		},
	})
	if !toolStartEff.RefreshConversation {
		t.Fatal("structured ToolCall event must set RefreshConversation=true")
	}
}
