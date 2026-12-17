package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type resumeParityTestClient struct {
	*browserFlowTestClient
	initialAttach   *AttachedSession
	subagentStates  []wire.SubagentSummary
	bashJobs        []wire.BashJobState
	subagentAsked   []string
	bashJobsAsked   []string
	inspectCalls    []string
	inspectWindow   wire.Window
	sessionStates   map[string]wire.SessionStateParams
	sessionID       string
	sessionDir      string
}

func (c *resumeParityTestClient) Subscribe() (<-chan *agent.Event, func()) {
	ch := make(chan *agent.Event)
	close(ch)
	return ch, func() {}
}

func (c *resumeParityTestClient) SessionID() string {
	return c.sessionID
}

func (c *resumeParityTestClient) SessionDirectory() string {
	if c.sessionDir != "" {
		return c.sessionDir
	}
	return c.browserFlowTestClient.SessionDirectory()
}

func (c *resumeParityTestClient) InitialAttach() (AttachedSession, bool) {
	if c.initialAttach == nil {
		return AttachedSession{}, false
	}
	return *c.initialAttach, true
}

func (c *resumeParityTestClient) SessionState(sessionID string) (wire.SessionStateParams, bool) {
	if c.sessionStates == nil {
		return wire.SessionStateParams{}, false
	}
	st, ok := c.sessionStates[sessionID]
	return st, ok
}

func (c *resumeParityTestClient) SubagentsState(sessionID string) (wire.SubagentsStateResult, error) {
	c.subagentAsked = append(c.subagentAsked, sessionID)
	return wire.SubagentsStateResult{Subagents: c.subagentStates}, nil
}

func (c *resumeParityTestClient) BashJobsState(sessionID string) (wire.BashJobsStateResult, error) {
	c.bashJobsAsked = append(c.bashJobsAsked, sessionID)
	return wire.BashJobsStateResult{Jobs: c.bashJobs}, nil
}

func (c *resumeParityTestClient) SubagentInspect(subagentID string, _ int, _ string) (wire.SubagentInspectResult, error) {
	c.inspectCalls = append(c.inspectCalls, subagentID)
	return wire.SubagentInspectResult{
		SubagentID: subagentID,
		Window:     c.inspectWindow,
	}, nil
}

func collectBatchMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	raw := cmd()
	if raw == nil {
		return nil
	}
	batch, isBatch := raw.(tea.BatchMsg)
	if !isBatch {
		return []tea.Msg{raw}
	}
	var out []tea.Msg
	for _, nested := range batch {
		if nested == nil {
			continue
		}
		out = append(out, collectBatchMsgs(nested)...)
	}
	return out
}

func TestRunWithHubInitialAttachSeedsAndOpensSubagentFocus(t *testing.T) {
	resumedWindow := wire.Window{
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{ID: "item-1", TurnID: "turn-1", Kind: transcript.KindUserMessage, Text: "Investigate bug", State: transcript.StateSucceeded},
			{
				ID: "item-2", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindToolInvocation, State: transcript.StateSucceeded,
				Tool: &transcript.ToolInvocation{
					CallID:    "call-sub-1",
					Name:      "spawn_subagent",
					Arguments: `{"description":"resumed researcher"}`,
					Result:    `{"subagent_id":"sub-resumed-1","description":"resumed researcher"}`,
				},
			},
		},
	}
	subWindow := wire.Window{
		Turns:       []transcript.Turn{{ID: "sub-turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "sub-gen-1", TurnID: "sub-turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{ID: "sub-item-1", TurnID: "sub-turn-1", GenerationID: "sub-gen-1", Kind: transcript.KindAssistantText, Text: "Subagent root-cause findings", State: transcript.StateSucceeded},
		},
	}
	client := &resumeParityTestClient{
		browserFlowTestClient: &browserFlowTestClient{},
		sessionID:             "sess-resumed",
		sessionDir:            "/work/resumed",
		initialAttach: &AttachedSession{
			Attach: wire.SessionsAttachResult{
				SessionID:     "sess-resumed",
				Role:          "controller",
				AttachSeq:     12,
				PauseState:    string(agent.PauseStatePaused),
				PauseBlockers: []string{"approval pending"},
				Session: &wire.SessionSummary{
					ID:        "sess-resumed",
					Directory: "/work/resumed",
					Title:     "Resumed Investigation",
				},
			},
			Window:  resumedWindow,
			HasMore: true,
		},
		subagentStates: []wire.SubagentSummary{
			{
				ID:          "sub-resumed-1",
				ParentID:    "sess-resumed",
				Description: "resumed researcher",
				ModelLabel:  "test-model",
				State:       string(agent.SubagentStatusSucceeded),
				Setup:       &agent.SubagentSetup{SessionID: "sub-resumed-1", ProfileName: "researcher", Prompt: "Find root cause"},
			},
		},
		bashJobs: []wire.BashJobState{
			{
				JobID:      "bash-1",
				CallID:     "call-bash-1",
				Command:    "go test ./...",
				Background: true,
				State:      "succeeded",
			},
		},
		inspectWindow: subWindow,
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	if m.SessionID != "sess-resumed" {
		t.Fatalf("SessionID = %q, want sess-resumed", m.SessionID)
	}
	if m.SessionDirectory != "/work/resumed" {
		t.Fatalf("SessionDirectory = %q, want /work/resumed", m.SessionDirectory)
	}
	if m.SessionTitle != "Resumed Investigation" || m.OutputBox.Title != "Resumed Investigation" {
		t.Fatalf("SessionTitle/OutputBox.Title = %q / %q, want Resumed Investigation", m.SessionTitle, m.OutputBox.Title)
	}
	if m.SessionRole != "controller" {
		t.Fatalf("SessionRole = %q, want controller", m.SessionRole)
	}
	if m.PauseState != agent.PauseStatePaused || len(m.PauseBlockers) != 1 || m.PauseBlockers[0] != "approval pending" {
		t.Fatalf("PauseState/Blockers = %q / %v", m.PauseState, m.PauseBlockers)
	}
	if m.tailPaging == nil || m.tailPaging.sessionID != "sess-resumed" || !m.tailPaging.hasMore {
		t.Fatalf("tailPaging = %+v, want sessionID=sess-resumed hasMore=true", m.tailPaging)
	}
	if m.runtime == nil || !m.runtime.titleResolved || m.runtime.titleEligible {
		t.Fatalf("titled resumed session should preserve titleResolved=true titleEligible=false, got %+v", m.runtime)
	}

	// Size the viewport and execute Init() commands (simulating tea.Program startup).
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	initMsgs := collectBatchMsgs(m.Init())
	sawSubagentSeed := false
	sawBashSeed := false
	for _, msg := range initMsgs {
		switch msg.(type) {
		case subagentSeedMsg:
			sawSubagentSeed = true
		case bashJobsSeedMsg:
			sawBashSeed = true
		default:
			continue
		}
		updated, _ = m.Update(msg)
		m = updated.(BasicStateModel)
	}
	if !sawSubagentSeed {
		t.Fatal("Init() did not produce subagentSeedMsg for resumed session")
	}
	if !sawBashSeed {
		t.Fatal("Init() did not produce bashJobsSeedMsg for resumed session")
	}
	if len(client.subagentAsked) != 1 || client.subagentAsked[0] != "sess-resumed" {
		t.Fatalf("SubagentsState calls = %v, want [sess-resumed]", client.subagentAsked)
	}
	if len(client.bashJobsAsked) != 1 || client.bashJobsAsked[0] != "sess-resumed" {
		t.Fatalf("BashJobsState calls = %v, want [sess-resumed]", client.bashJobsAsked)
	}
	if len(m.Subagents) != 1 || m.Subagents[0].ID != "sub-resumed-1" {
		t.Fatalf("Subagents = %+v, want [sub-resumed-1]", m.Subagents)
	}
	if len(m.BashJobs) != 1 || m.BashJobs["bash-1"] == nil {
		t.Fatalf("BashJobs = %+v, want bash-1", m.BashJobs)
	}

	// Open the resumed subagent via OpenSubagentFocusMsg and confirm SubagentInspect hydrates it.
	updated, openCmd := m.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-resumed-1"})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("OpenSubagentFocusMsg returned %T (SessionError=%q), want FullScreenOutputStateModel", updated, m.SessionError)
	}
	if fs.ActiveTabID != "sub-resumed-1" {
		t.Fatalf("ActiveTabID = %q, want sub-resumed-1", fs.ActiveTabID)
	}
	var transcriptMsg subagentTranscriptMsg
	foundTranscript := false
	for _, msg := range collectBatchMsgs(openCmd) {
		if tm, ok := msg.(subagentTranscriptMsg); ok {
			transcriptMsg = tm
			foundTranscript = true
		}
	}
	if !foundTranscript {
		t.Fatal("OpenSubagentFocusMsg did not emit subagentTranscriptMsg via SubagentInspect")
	}
	if len(client.inspectCalls) != 1 || client.inspectCalls[0] != "sub-resumed-1" {
		t.Fatalf("SubagentInspect calls = %v, want [sub-resumed-1]", client.inspectCalls)
	}
	updated, _ = fs.Update(transcriptMsg)
	fs = updated.(FullScreenOutputStateModel)
	if visible := ansi.Strip(fs.OutputBox.Content); !strings.Contains(visible, "Subagent root-cause findings") {
		t.Fatalf("Focus Mode subagent transcript missing hydrated text, got:\n%s", visible)
	}
}

func TestRunWithHubFreshSessionDoesNotSeed(t *testing.T) {
	client := &resumeParityTestClient{
		browserFlowTestClient: &browserFlowTestClient{},
		sessionID:             "sess-fresh",
		sessionDir:            "/work/fresh",
		subagentStates: []wire.SubagentSummary{
			{ID: "should-not-load", State: string(agent.SubagentStatusSucceeded)},
		},
		bashJobs: []wire.BashJobState{
			{JobID: "should-not-load-bash", State: "succeeded"},
		},
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	if m.SessionTitle != "" {
		t.Fatalf("fresh SessionTitle = %q, want empty", m.SessionTitle)
	}
	if m.tailPaging != nil {
		t.Fatalf("fresh tailPaging = %+v, want nil", m.tailPaging)
	}
	for _, msg := range collectBatchMsgs(m.Init()) {
		switch msg.(type) {
		case subagentSeedMsg, bashJobsSeedMsg:
			t.Fatalf("fresh session Init() emitted unexpected seed message %T", msg)
		}
	}
	if len(client.subagentAsked) != 0 || len(client.bashJobsAsked) != 0 {
		t.Fatalf("fresh session unexpectedly called seed RPCs: subagents=%v bash=%v", client.subagentAsked, client.bashJobsAsked)
	}
}

func TestFullScreenOutputAppliesLateSubagentAndBashSeeds(t *testing.T) {
	client := &resumeParityTestClient{
		browserFlowTestClient: &browserFlowTestClient{},
		sessionID:             "sess-race",
		sessionDir:            "/work/race",
		initialAttach: &AttachedSession{
			Attach: wire.SessionsAttachResult{
				SessionID: "sess-race",
				Role:      "controller",
				Session:   &wire.SessionSummary{ID: "sess-race", Directory: "/work/race", Title: "Race Check"},
			},
			Window: wire.Window{},
		},
		subagentStates: []wire.SubagentSummary{
			{
				ID:          "sub-late-1",
				ParentID:    "sess-race",
				Description: "late seed child",
				State:       string(agent.SubagentStatusSucceeded),
			},
		},
		bashJobs: []wire.BashJobState{
			{
				JobID:      "bash-late-1",
				CallID:     "call-bash-late-1",
				Command:    "sleep 1",
				Background: true,
				State:      "running",
			},
		},
		inspectWindow: wire.Window{
			Turns:       []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
			Generations: []transcript.Generation{{ID: "g1", TurnID: "t1", State: transcript.StateSucceeded}},
			Items:       []transcript.Item{{ID: "i1", TurnID: "t1", GenerationID: "g1", Kind: transcript.KindAssistantText, Text: "late subagent output", State: transcript.StateSucceeded}},
		},
	}

	m, err := newHubBasicStateModel("", client, nil)
	if err != nil {
		t.Fatalf("newHubBasicStateModel: %v", err)
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Capture Init() commands before entering Focus Mode, simulating in-flight RPCs.
	initCmd := m.Init()

	// User presses Ctrl+F immediately before seed RPCs complete.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+F returned %T, want FullScreenOutputStateModel", updated)
	}

	// Now deliver the in-flight seed messages while already in Focus Mode.
	for _, msg := range collectBatchMsgs(initCmd) {
		switch msg.(type) {
		case subagentSeedMsg, bashJobsSeedMsg:
			updated, _ = fs.Update(msg)
			fs = updated.(FullScreenOutputStateModel)
		}
	}

	if len(fs.Subagents) != 1 || fs.Subagents[0].ID != "sub-late-1" {
		t.Fatalf("Focus Mode Subagents after late seed = %+v, want [sub-late-1]", fs.Subagents)
	}
	if _, ok := fs.OutputBox.SubagentInfos["sub-late-1"]; !ok {
		t.Fatalf("Focus Mode OutputBox.SubagentInfos missing sub-late-1: %+v", fs.OutputBox.SubagentInfos)
	}
	if fs.BashJobs["bash-late-1"] == nil {
		t.Fatalf("Focus Mode BashJobs missing bash-late-1: %+v", fs.BashJobs)
	}
	if _, ok := fs.OutputBox.BashStates["call-bash-late-1"]; !ok {
		t.Fatalf("Focus Mode OutputBox.BashStates missing call-bash-late-1: %+v", fs.OutputBox.BashStates)
	}

	// Opening the seeded subagent from Focus Mode must now succeed and trigger SubagentInspect.
	updated, openCmd := fs.Update(component.OpenSubagentFocusMsg{SubagentID: "sub-late-1"})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-late-1" || fs.SessionError != "" {
		t.Fatalf("Focus Mode OpenSubagentFocusMsg failed: active=%q err=%q", fs.ActiveTabID, fs.SessionError)
	}
	_ = collectBatchMsgs(openCmd)
	if len(client.inspectCalls) != 1 || client.inspectCalls[0] != "sub-late-1" {
		t.Fatalf("SubagentInspect calls = %v, want [sub-late-1]", client.inspectCalls)
	}
}

func TestSeedMessagesIgnoreStaleSessionID(t *testing.T) {
	m := NewBasicStateModel()
	m.SessionID = "sess-current"
	m.tailPaging = nil // verify guard works via currentSessionID() even without tailPaging

	updated, _ := m.Update(subagentSeedMsg{
		SessionID: "sess-stale",
		Subagents: []wire.SubagentSummary{{ID: "sub-stale", State: string(agent.SubagentStatusSucceeded)}},
	})
	m = updated.(BasicStateModel)
	if len(m.Subagents) != 0 {
		t.Fatalf("BasicStateModel accepted stale subagentSeedMsg: %+v", m.Subagents)
	}

	updated, _ = m.Update(bashJobsSeedMsg{
		SessionID: "sess-stale",
		Jobs:      []wire.BashJobState{{JobID: "bash-stale", CallID: "call-stale", State: "running"}},
	})
	m = updated.(BasicStateModel)
	if len(m.BashJobs) != 0 {
		t.Fatalf("BasicStateModel accepted stale bashJobsSeedMsg: %+v", m.BashJobs)
	}

	// Same guard in FullScreenOutputStateModel.
	fs := NewFullScreenOutputStateModel(m.GlobalState, m.OutputBox)
	updated, _ = fs.Update(subagentSeedMsg{
		SessionID: "sess-stale",
		Subagents: []wire.SubagentSummary{{ID: "sub-stale-fs", State: string(agent.SubagentStatusSucceeded)}},
	})
	fs = updated.(FullScreenOutputStateModel)
	if len(fs.Subagents) != 0 {
		t.Fatalf("FullScreenOutputStateModel accepted stale subagentSeedMsg: %+v", fs.Subagents)
	}
}
