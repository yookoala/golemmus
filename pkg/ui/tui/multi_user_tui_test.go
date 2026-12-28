package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestMultiUserTUIUserPromptEventIdempotencyAndTicks(t *testing.T) {
	m := NewBasicStateModel("")
	m.ViewWidth = 100
	m.ViewHeight = 30

	ev := &agent.Event{
		Seq:        5,
		Kind:       agent.EventKindUserPrompt,
		TurnID:     "turn-alice-1",
		AuthorID:   "alice",
		AuthorName: "Alice",
		Content:    "please check the tests",
		ModelState: &agent.ModelState{ModelID: "m1", ProviderName: "prov"},
	}

	effect, needActivityTick, needSpinnerTick := m.handleAgentEvent(ev)
	if !effect.RefreshConversation || !needActivityTick || !needSpinnerTick {
		t.Fatalf("handleAgentEvent(UserPrompt) = (refresh=%v, act=%v, spin=%v), want all true",
			effect.RefreshConversation, needActivityTick, needSpinnerTick)
	}
	if !m.Receiving || m.ActiveTurnID != "turn-alice-1" {
		t.Fatalf("state after remote user prompt = (receiving=%v, activeTurn=%q), want (true, turn-alice-1)",
			m.Receiving, m.ActiveTurnID)
	}

	// Re-applying the same EventKindUserPrompt must be idempotent (no duplicate).
	_, _, _ = m.handleAgentEvent(ev)
	snap := m.Conversation.Snapshot()
	count := 0
	for _, item := range snap.Items {
		if item.ID == "user:turn-alice-1" {
			count++
			if item.AuthorID != "alice" || item.AuthorName != "Alice" {
				t.Fatalf("item author = (%q, %q), want (alice, Alice)", item.AuthorID, item.AuthorName)
			}
		}
	}
	if count != 1 {
		t.Fatalf("user:turn-alice-1 count = %d, want 1", count)
	}
}

func TestMultiUserTUIConcurrentSendCollisionRollback(t *testing.T) {
	m := NewBasicStateModel("")
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.ensureConversation()

	turnID := "turn-optimistic-1"
	if err := m.Conversation.AppendUserMessageForTurnWithAuthor("user:"+turnID, turnID, "bob race prompt", "m1", "prov", "bob", "Bob"); err != nil {
		t.Fatalf("append optimistic user message: %v", err)
	}
	m.ActiveTurnID = turnID
	m.Receiving = true

	// Hub reports the send was diverted to the queue due to a concurrent turn.
	effect := m.GlobalState.Update(agentSendResultMsg{turnID: turnID, queued: true})
	if !effect.Handled || !effect.RefreshConversation {
		t.Fatalf("agentSendResultMsg(queued) effect = %+v, want Handled=true RefreshConversation=true", effect)
	}
	if m.ActiveTurnID != "" || m.Receiving || m.CancelRequested {
		t.Fatalf("state after collision rollback = (activeTurn=%q, receiving=%v, cancel=%v), want ('', false, false)",
			m.ActiveTurnID, m.Receiving, m.CancelRequested)
	}

	snap := m.Conversation.Snapshot()
	hasNotice := false
	for _, item := range snap.Items {
		if item.ID == transcript.ItemID("user:"+turnID) {
			t.Fatalf("optimistic user bubble %q was not rolled back", item.ID)
		}
		if item.Kind == transcript.KindNotice && strings.Contains(item.Text, "queued") {
			hasNotice = true
		}
	}
	if !hasNotice {
		t.Fatal("expected busy-queued notice after collision rollback")
	}
}

func TestMultiUserTUIPresenceFooterAndUsersCommand(t *testing.T) {
	m := NewBasicStateModel("")
	m.ViewWidth = 120
	m.ViewHeight = 30
	m.SessionID = "sess-1"

	// Single user: no multi-user summary in footer.
	updated, _ := m.Update(hubSessionPresenceMsg{
		SessionID: "sess-1",
		Participants: []wire.SessionParticipant{
			{UserID: "alice", DisplayName: "Alice", ClientID: "c1", ClientKind: "tui", Role: "controller"},
		},
	})
	m = updated.(BasicStateModel)
	if s := m.footerParticipantSummary(); s != "" {
		t.Fatalf("single-user footerParticipantSummary = %q, want empty", s)
	}

	// Two users: compact participant summary appears in footer.
	updated, _ = m.Update(hubSessionPresenceMsg{
		SessionID: "sess-1",
		Participants: []wire.SessionParticipant{
			{UserID: "alice", DisplayName: "Alice", ClientID: "c1", ClientKind: "tui", Role: "controller"},
			{UserID: "bob", DisplayName: "Bob", ClientID: "c2", ClientKind: "web", Role: "controller"},
		},
	})
	m = updated.(BasicStateModel)
	if s := m.footerParticipantSummary(); s != "2 users: Alice, Bob" {
		t.Fatalf("footerParticipantSummary = %q, want %q", s, "2 users: Alice, Bob")
	}

	// /users slash command appends an inline notice listing participants.
	updated, _ = m.Update(component.InputSubmitMsg{Value: "/users"})
	m = updated.(BasicStateModel)
	snap := m.Conversation.Snapshot()
	found := false
	for _, item := range snap.Items {
		if item.Kind == transcript.KindNotice && strings.Contains(item.Text, "Alice (controller, tui)") && strings.Contains(item.Text, "Bob (controller, web)") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("/users notice not found in transcript items: %+v", snap.Items)
	}
}

func TestMultiUserTUIAuthorLabelVisibility(t *testing.T) {
	m := NewBasicStateModel("")
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.ensureConversation()
	if err := m.Conversation.AppendUserMessageForTurnWithAuthor("user:t1", "t1", "named prompt", "m1", "prov", "alice", "Alice"); err != nil {
		t.Fatalf("append alice prompt: %v", err)
	}
	if err := m.Conversation.AppendUserMessageForTurnWithAuthor("user:t2", "t2", "local prompt", "m1", "prov", "local", "local"); err != nil {
		t.Fatalf("append local prompt: %v", err)
	}
	m.bindActiveConversation(true)
	m.resize(100, 30)
	rendered := m.OutputBox.View()
	_ = time.Now
	if !strings.Contains(rendered, "Alice") {
		t.Fatalf("expected named author 'Alice' in rendered transcript, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "(local") {
		t.Fatalf("expected 'local' author to be omitted from prompt metadata, got:\n%s", rendered)
	}
}

type fakeTailAgentClient struct {
	tail wire.TranscriptTailResult
}

func (f *fakeTailAgentClient) Send(*agent.Request) error                 { return nil }
func (f *fakeTailAgentClient) Subscribe() (<-chan *agent.Event, func())  { return nil, func() {} }
func (f *fakeTailAgentClient) Terminate()                                {}
func (f *fakeTailAgentClient) TranscriptTail(int, string) (wire.TranscriptTailResult, error) {
	return f.tail, nil
}

func TestMultiUserTUICoDriverTranscriptResetResync(t *testing.T) {
	m := NewBasicStateModel("")
	m.SessionRole = "controller"
	m.Receiving = true
	m.ActiveTurnID = "turn-old"
	m.Agent = &fakeTailAgentClient{
		tail: wire.TranscriptTailResult{
			Window: wire.Window{},
		},
	}

	updated, cmd := m.Update(hubTranscriptResetMsg{SessionID: "sess-1", Reason: "rewind"})
	if cmd == nil {
		t.Fatal("expected TranscriptTail reload cmd for co-driver on hubTranscriptResetMsg")
	}
	msg := cmd()
	updated, _ = updated.(BasicStateModel).Update(msg)
	resynced := updated.(BasicStateModel)
	if resynced.Receiving || resynced.ActiveTurnID != "" {
		t.Fatalf("expected Receiving=false and ActiveTurnID='' after resync, got (%v, %q)", resynced.Receiving, resynced.ActiveTurnID)
	}
	_ = tea.Batch
}

func TestMultiUserTUIConcurrentSendRemotePromptArrivesBeforeQueuedRollback(t *testing.T) {
	m := NewBasicStateModel("")
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.ensureConversation()

	// Bob optimistically submits turn-bob-2 while idle.
	if err := m.Conversation.AppendUserMessageForTurnWithAuthor("user:turn-bob-2", "turn-bob-2", "bob prompt", "m1", "prov", "bob", "Bob"); err != nil {
		t.Fatalf("append optimistic user message: %v", err)
	}
	m.ActiveTurnID = "turn-bob-2"
	m.Receiving = true

	// Alice's winning EventKindUserPrompt arrives BEFORE Bob's {queued: true} RPC reply.
	_, _, _ = m.handleAgentEvent(&agent.Event{
		Seq:        1,
		Kind:       agent.EventKindUserPrompt,
		TurnID:     "turn-alice-1",
		AuthorID:   "alice",
		AuthorName: "Alice",
		Content:    "alice prompt",
		ModelState: &agent.ModelState{ModelID: "m1", ProviderName: "prov"},
	})
	if !m.Receiving || m.ActiveTurnID != "turn-alice-1" {
		t.Fatalf("after remote user prompt: (receiving=%v, activeTurn=%q), want (true, turn-alice-1)", m.Receiving, m.ActiveTurnID)
	}

	// Now Bob's {queued: true} reply arrives: it must roll back user:turn-bob-2
	// WITHOUT clobbering Alice's active turn or Receiving state.
	_ = m.GlobalState.Update(agentSendResultMsg{turnID: "turn-bob-2", queued: true})
	if !m.Receiving || m.ActiveTurnID != "turn-alice-1" {
		t.Fatalf("after queued rollback: (receiving=%v, activeTurn=%q), want (true, turn-alice-1)", m.Receiving, m.ActiveTurnID)
	}
	var userIDs []string
	for _, item := range m.Conversation.Snapshot().Items {
		if item.Kind == transcript.KindUserMessage {
			userIDs = append(userIDs, string(item.ID))
		}
	}
	if len(userIDs) != 1 || userIDs[0] != "user:turn-alice-1" {
		t.Fatalf("user items = %v, want [user:turn-alice-1]", userIDs)
	}
}

func TestMultiUserTUIDelayedOptimisticPromptReorderedToCanonicalJournalOrder(t *testing.T) {
	m := NewBasicStateModel("")
	m.ViewWidth = 100
	m.ViewHeight = 30
	m.ensureConversation()

	// Bob optimistically submits turn-bob-2 before Alice's turn-alice-1 arrives.
	if err := m.Conversation.AppendUserMessageForTurnWithAuthor("user:turn-bob-2", "turn-bob-2", "bob prompt", "m1", "prov", "bob", "Bob"); err != nil {
		t.Fatalf("append optimistic user message: %v", err)
	}
	m.ActiveTurnID = "turn-bob-2"
	m.Receiving = true

	// Alice's turn-alice-1 runs and finishes before Bob's Send reaches handleSend.
	_, _, _ = m.handleAgentEvent(&agent.Event{
		Seq:        1,
		Kind:       agent.EventKindUserPrompt,
		TurnID:     "turn-alice-1",
		AuthorID:   "alice",
		AuthorName: "Alice",
		Content:    "alice prompt",
	})
	_, _, _ = m.handleAgentEvent(&agent.Event{
		Seq:    2,
		Kind:   agent.EventKindTurn,
		TurnID: "turn-alice-1",
		End:    true,
	})

	// Bob's Send is then accepted as the second turn and emits EventKindUserPrompt(turn-bob-2).
	_, _, _ = m.handleAgentEvent(&agent.Event{
		Seq:        3,
		Kind:       agent.EventKindUserPrompt,
		TurnID:     "turn-bob-2",
		AuthorID:   "bob",
		AuthorName: "Bob",
		Content:    "bob prompt",
	})

	var userIDs []string
	for _, item := range m.Conversation.Snapshot().Items {
		if item.Kind == transcript.KindUserMessage {
			userIDs = append(userIDs, string(item.ID))
		}
	}
	if len(userIDs) != 2 || userIDs[0] != "user:turn-alice-1" || userIDs[1] != "user:turn-bob-2" {
		t.Fatalf("user items = %v, want [user:turn-alice-1 user:turn-bob-2]", userIDs)
	}
}
