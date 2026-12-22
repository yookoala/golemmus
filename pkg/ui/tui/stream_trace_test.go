package tui

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestStreamTraceDisabledIsNoOp(t *testing.T) {
	restore := setStreamTraceWriterForTest(nil)
	t.Cleanup(restore)

	if streamTraceEnabled() {
		t.Fatal("expected streamTraceEnabled() == false when disabled")
	}
	streamTraceRecv(1, string(agent.TurnPhaseStreamingText), agent.EventTypeText.String(), 5)
	streamTraceUpdate(1, true, true, time.Millisecond)
	streamTraceView(time.Millisecond, 10)
}

func TestStreamTraceEmitsValidJSONL(t *testing.T) {
	buf := &syncBuffer{}
	restore := setStreamTraceWriterForTest(buf)
	t.Cleanup(restore)

	if !streamTraceEnabled() {
		t.Fatal("expected streamTraceEnabled() == true when writer is set")
	}

	// 1. Exercise recv hook via RemoteAgentClient.dispatchNotification.
	client := &RemoteAgentClient{
		eventSubs: make(map[chan *agent.Event]struct{}),
	}
	ev := &agent.Event{
		Kind:         agent.EventKindTurn,
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeText,
		Phase:        agent.TurnPhaseStreamingText,
		Content:      "hello",
	}
	frame := wire.EventFrameOf(ev)
	frame.Seq = 42
	rawFrame, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	client.dispatchNotification(wire.NotifyEvent, rawFrame)

	// 2. Exercise update & view hooks via BasicStateModel.
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// View while idle (Receiving=false) must NOT emit a view entry.
	_ = m.View()

	m.Receiving = true
	m.ActiveTurnID = "turn-1"
	updated, _ = m.Update(agentEventMsg{event: ev})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventBatchMsg{
		batch: []*agent.Event{
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: " world"},
			{Kind: agent.EventKindTurn, TurnID: "turn-1", GenerationID: "gen-1", Type: agent.EventTypeText, Phase: agent.TurnPhaseStreamingText, Content: "!"},
		},
	})
	m = updated.(BasicStateModel)
	_ = m.View()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 JSONL trace lines (1 recv, 2 update, 1 view), got %d:\n%s", len(lines), buf.String())
	}

	var recvEntry streamTraceRecvEntry
	if err := json.Unmarshal([]byte(lines[0]), &recvEntry); err != nil {
		t.Fatalf("unmarshal recv line: %v (%s)", err, lines[0])
	}
	if recvEntry.Kind != "recv" || recvEntry.Seq != 42 || recvEntry.Bytes != 5 || recvEntry.Phase != string(agent.TurnPhaseStreamingText) {
		t.Fatalf("unexpected recv entry: %+v", recvEntry)
	}

	var update1 streamTraceUpdateEntry
	if err := json.Unmarshal([]byte(lines[1]), &update1); err != nil {
		t.Fatalf("unmarshal update1 line: %v (%s)", err, lines[1])
	}
	if update1.Kind != "update" || update1.Batch != 1 || update1.PureDelta || !update1.Refresh {
		t.Fatalf("unexpected update1 entry: %+v", update1)
	}

	var update2 streamTraceUpdateEntry
	if err := json.Unmarshal([]byte(lines[2]), &update2); err != nil {
		t.Fatalf("unmarshal update2 line: %v (%s)", err, lines[2])
	}
	if update2.Kind != "update" || update2.Batch != 2 || !update2.PureDelta || !update2.Refresh {
		t.Fatalf("unexpected update2 entry: %+v", update2)
	}

	var viewEntry streamTraceViewEntry
	if err := json.Unmarshal([]byte(lines[3]), &viewEntry); err != nil {
		t.Fatalf("unmarshal view line: %v (%s)", err, lines[3])
	}
	if viewEntry.Kind != "view" || viewEntry.Lines <= 0 {
		t.Fatalf("unexpected view entry: %+v", viewEntry)
	}
}

func TestStreamTraceConcurrentSafety(t *testing.T) {
	buf := &syncBuffer{}
	restore := setStreamTraceWriterForTest(buf)
	t.Cleanup(restore)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				streamTraceRecv(uint64(id*100+i), string(agent.TurnPhaseStreamingText), agent.EventTypeText.String(), 4)
				streamTraceUpdate(2, true, true, 50*time.Microsecond)
				streamTraceView(30*time.Microsecond, 20)
			}
		}(g)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4*25*3 {
		t.Fatalf("expected %d lines, got %d", 4*25*3, len(lines))
	}
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("line %d invalid JSON: %v (%q)", i, err, line)
		}
	}
}
