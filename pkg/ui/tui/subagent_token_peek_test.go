package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func TestForegroundSubagentTokenPeekForwarding(t *testing.T) {
	primaryID := uuid.New()
	subA := uuid.New().String()
	subB := uuid.New().String()
	subC := uuid.New().String()
	subSibling := uuid.New().String()

	newState := func() *GlobalState {
		return &GlobalState{
			Conversation:     component.NewConversationModel(),
			TokenPeekVisible: true,
			TurnState:        TurnState{Receiving: true},
		}
	}

	t.Run("direct foreground subagent updates primary TokenPeek and LatestToken without RefreshConversation", func(t *testing.T) {
		g := newState()
		// Register foreground subagent A under primary.
		g.Update(agentEventMsg{
			event: &agent.Event{
				Kind:          agent.EventKindSubagent,
				SubagentID:    subA,
				ParentActorID: primaryID,
				Subagent: &agent.SubagentEvent{
					SubagentID: subA,
					ParentID:   primaryID.String(),
					Name:       "researcher",
					Status:     agent.SubagentStatusRunning,
					Background: false,
				},
			},
		})

		eff := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:        "sub-turn-1",
				SubagentID:    subA,
				ParentActorID: primaryID,
				Phase:         agent.TurnPhaseStreamingText,
				Content:       "fg-chunk",
			},
		})
		if eff.TokenPeek != "fg-chunk" {
			t.Fatalf("effect.TokenPeek = %q, want %q", eff.TokenPeek, "fg-chunk")
		}
		if eff.RefreshConversation {
			t.Fatalf("effect.RefreshConversation = true, want false when forwarding to primary view")
		}
		if g.LatestToken != "fg-chunk" {
			t.Fatalf("g.LatestToken = %q, want %q", g.LatestToken, "fg-chunk")
		}
		if tab := g.findSubagentTab(subA); tab == nil || tab.LatestToken != "fg-chunk" {
			t.Fatalf("subagent tab LatestToken = %v, want %q", tab, "fg-chunk")
		}
	})

	t.Run("out-of-order streaming chunk before EventKindSubagent populates ParentID and forwards", func(t *testing.T) {
		g := newState()
		eff := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:        "sub-turn-early",
				SubagentID:    subA,
				ParentActorID: primaryID,
				Phase:         agent.TurnPhaseStreamingReasoning,
				Content:       "early-tok",
			},
		})
		if eff.TokenPeek != "early-tok" || eff.RefreshConversation || g.LatestToken != "early-tok" {
			t.Fatalf("unexpected effect/state: peek=%q refresh=%t latest=%q", eff.TokenPeek, eff.RefreshConversation, g.LatestToken)
		}
		if tab := g.findSubagentTab(subA); tab == nil || tab.ParentID != primaryID.String() {
			t.Fatalf("tab.ParentID = %v, want %q", tab, primaryID.String())
		}
	})

	t.Run("background subagent does not update primary TokenPeek or LatestToken", func(t *testing.T) {
		g := newState()
		g.LatestToken = "primary-tok"
		g.Update(agentEventMsg{
			event: &agent.Event{
				Kind:          agent.EventKindSubagent,
				SubagentID:    subA,
				ParentActorID: primaryID,
				Subagent: &agent.SubagentEvent{
					SubagentID: subA,
					ParentID:   primaryID.String(),
					Name:       "bg-worker",
					Status:     agent.SubagentStatusRunning,
					Background: true,
				},
			},
		})
		eff := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:        "bg-turn-1",
				SubagentID:    subA,
				ParentActorID: primaryID,
				Phase:         agent.TurnPhaseStreamingText,
				Content:       "bg-secret",
			},
		})
		if eff.TokenPeek != "" {
			t.Fatalf("background subagent leaked TokenPeek = %q", eff.TokenPeek)
		}
		if eff.RefreshConversation {
			t.Fatalf("background subagent set RefreshConversation = true")
		}
		if g.LatestToken != "primary-tok" {
			t.Fatalf("background subagent overwrote g.LatestToken = %q", g.LatestToken)
		}
	})

	t.Run("nested foreground chain updates primary and ancestor subagent tab without leaking to sibling", func(t *testing.T) {
		g := newState()
		g.Subagents = []*SubagentTabState{
			{ID: subA, ParentID: primaryID.String(), Background: false, Conversation: component.NewConversationModel()},
			{ID: subB, ParentID: subA, Background: false, Conversation: component.NewConversationModel()},
			{ID: subSibling, ParentID: primaryID.String(), Background: false, Conversation: component.NewConversationModel()},
		}

		// Primary view receives nested fg B token.
		effPrimary := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "b-turn-1",
				SubagentID: subB,
				Phase:      agent.TurnPhaseStreamingToolCall,
				Content:    "nested-1",
			},
		})
		if effPrimary.TokenPeek != "nested-1" || effPrimary.RefreshConversation || g.LatestToken != "nested-1" {
			t.Fatalf("primary nested fg: peek=%q refresh=%t latest=%q", effPrimary.TokenPeek, effPrimary.RefreshConversation, g.LatestToken)
		}

		// Viewing ancestor tab A receives nested fg B token and updates A.LatestToken.
		g.ActiveTabID = subA
		effA := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "b-turn-1",
				SubagentID: subB,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "nested-2",
			},
		})
		if effA.TokenPeek != "nested-2" || effA.RefreshConversation {
			t.Fatalf("ancestor tab A nested fg: peek=%q refresh=%t", effA.TokenPeek, effA.RefreshConversation)
		}
		if tabA := g.findSubagentTab(subA); tabA.LatestToken != "nested-2" {
			t.Fatalf("tabA.LatestToken = %q, want %q", tabA.LatestToken, "nested-2")
		}

		// Viewing unrelated sibling tab does NOT receive B's token.
		g.ActiveTabID = subSibling
		effSib := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "b-turn-1",
				SubagentID: subB,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "nested-3",
			},
		})
		if effSib.TokenPeek != "" || effSib.RefreshConversation {
			t.Fatalf("sibling tab leaked TokenPeek=%q refresh=%t", effSib.TokenPeek, effSib.RefreshConversation)
		}
	})

	t.Run("mixed foreground/background chains do not leak to primary", func(t *testing.T) {
		// Case 1: Primary -> fg A -> bg C
		g1 := newState()
		g1.Subagents = []*SubagentTabState{
			{ID: subA, ParentID: primaryID.String(), Background: false, Conversation: component.NewConversationModel()},
			{ID: subC, ParentID: subA, Background: true, Conversation: component.NewConversationModel()},
		}
		eff1 := g1.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "c-turn-1",
				SubagentID: subC,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "bg-leaf",
			},
		})
		if eff1.TokenPeek != "" || g1.LatestToken != "" {
			t.Fatalf("fg->bg leaked to primary: peek=%q latest=%q", eff1.TokenPeek, g1.LatestToken)
		}
		// Viewing fg A also should not receive bg C's tokens.
		g1.ActiveTabID = subA
		eff1A := g1.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "c-turn-1",
				SubagentID: subC,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "bg-leaf-2",
			},
		})
		if eff1A.TokenPeek != "" {
			t.Fatalf("fg->bg leaked to ancestor A: peek=%q", eff1A.TokenPeek)
		}

		// Case 2: Primary -> bg A -> fg C
		g2 := newState()
		g2.Subagents = []*SubagentTabState{
			{ID: subA, ParentID: primaryID.String(), Background: true, Conversation: component.NewConversationModel()},
			{ID: subC, ParentID: subA, Background: false, Conversation: component.NewConversationModel()},
		}
		eff2 := g2.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "c-turn-2",
				SubagentID: subC,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "fg-under-bg",
			},
		})
		if eff2.TokenPeek != "" || g2.LatestToken != "" {
			t.Fatalf("bg->fg leaked to primary: peek=%q latest=%q", eff2.TokenPeek, g2.LatestToken)
		}
	})

	t.Run("mid-flight backgrounding immediately stops forwarding tokens to primary", func(t *testing.T) {
		g := newState()
		g.Update(agentEventMsg{
			event: &agent.Event{
				Kind:          agent.EventKindSubagent,
				SubagentID:    subA,
				ParentActorID: primaryID,
				Subagent: &agent.SubagentEvent{
					SubagentID: subA,
					ParentID:   primaryID.String(),
					Name:       "worker",
					Status:     agent.SubagentStatusRunning,
					Background: false,
				},
			},
		})
		effBefore := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "turn-1",
				SubagentID: subA,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "before-bg",
			},
		})
		if effBefore.TokenPeek != "before-bg" || g.LatestToken != "before-bg" {
			t.Fatalf("before backgrounding: peek=%q latest=%q", effBefore.TokenPeek, g.LatestToken)
		}

		// Flip to background mid-flight.
		g.Update(agentEventMsg{
			event: &agent.Event{
				Kind:          agent.EventKindSubagent,
				SubagentID:    subA,
				ParentActorID: primaryID,
				Subagent: &agent.SubagentEvent{
					SubagentID: subA,
					ParentID:   primaryID.String(),
					Name:       "worker",
					Status:     agent.SubagentStatusRunning,
					Background: true,
				},
			},
		})
		effAfter := g.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:     "turn-1",
				SubagentID: subA,
				Phase:      agent.TurnPhaseStreamingText,
				Content:    "after-bg",
			},
		})
		if effAfter.TokenPeek != "" || g.LatestToken != "before-bg" {
			t.Fatalf("after backgrounding: peek=%q latest=%q, want empty peek and unchanged latest", effAfter.TokenPeek, g.LatestToken)
		}
	})

	t.Run("cycle in ParentID chain terminates safely", func(t *testing.T) {
		g := newState()
		tabA := &SubagentTabState{ID: subA, ParentID: subB, Background: false}
		tabB := &SubagentTabState{ID: subB, ParentID: subA, Background: false}
		g.Subagents = []*SubagentTabState{tabA, tabB}
		if g.isForegroundDescendantOf(tabA, "") {
			t.Fatal("cyclic ParentID chain should return false")
		}
	})

	t.Run("Main UI and Focus Mode display forwarded foreground subagent token", func(t *testing.T) {
		basic := NewBasicStateModel()
		basic.Initialized = true
		basic.ViewWidth = 100
		basic.ViewHeight = 30
		basic.TokenPeekVisible = true
		basic.Receiving = true
		basic.Subagents = []*SubagentTabState{
			{ID: subA, ParentID: primaryID.String(), Background: false, Status: agent.SubagentStatusRunning, Conversation: component.NewConversationModel()},
		}

		updated, _ := basic.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:        "sub-turn-ui",
				SubagentID:    subA,
				ParentActorID: primaryID,
				Phase:         agent.TurnPhaseStreamingText,
				Content:       "\x1b[31msub-tok\x1b[0m",
			},
		})
		basic = updated.(BasicStateModel)
		if got := ansi.Strip(basic.activeStatusBarView(100)); !strings.Contains(got, "sub-tok") {
			t.Fatalf("BasicStateModel status bar missing forwarded token: %q", got)
		}

		fs := NewFullScreenOutputStateModel(basic.GlobalState, basic.OutputBox)
		initialFrame := fs.peekFrame
		initialColor := fs.peekColorIndex
		fsUpdated, _ := fs.Update(agentEventMsg{
			event: &agent.Event{
				TurnID:        "sub-turn-ui",
				SubagentID:    subA,
				ParentActorID: primaryID,
				Phase:         agent.TurnPhaseStreamingText,
				Content:       "focus-tok",
			},
		})
		fs = fsUpdated.(FullScreenOutputStateModel)
		if !fs.peekActive || fs.peekFrame == initialFrame || fs.peekColorIndex == initialColor || fs.LatestToken != "focus-tok" {
			t.Fatalf("FullScreenOutputStateModel did not advance token peek: active=%t frame=%d color=%d latest=%q", fs.peekActive, fs.peekFrame, fs.peekColorIndex, fs.LatestToken)
		}
	})
}
