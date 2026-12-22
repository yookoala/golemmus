package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// runHubFlowCommands executes one model command (expanding a bubbletea batch
// one level) and feeds each message it produced back, returning the settled
// model. Hub-path commands do their RPC work when executed, so a batch must be
// run rather than merely fed back.
func runHubFlowCommands(t *testing.T, m BasicStateModel, cmd tea.Cmd) BasicStateModel {
	t.Helper()
	if cmd == nil {
		return m
	}
	produced := cmd()
	if produced == nil {
		return m
	}
	batch, isBatch := produced.(tea.BatchMsg)
	if !isBatch {
		updated, _ := m.Update(produced)
		model, isModel := updated.(BasicStateModel)
		if !isModel {
			t.Fatalf("hub flow produced %T, want BasicStateModel", updated)
		}
		return model
	}
	for _, nested := range batch {
		if nested == nil {
			continue
		}
		msg := nested()
		if msg == nil {
			continue
		}
		updated, _ := m.Update(msg)
		model, isModel := updated.(BasicStateModel)
		if !isModel {
			t.Fatalf("hub flow produced %T, want BasicStateModel", updated)
		}
		m = model
	}
	return m
}

// TestHubPathTitleUsesFallbackUntilHubStatusArrives pins that the TUI sets a
// local fallback title synchronously on the first prompt, sends the prompt
// immediately over RPC, and updates the title when a hubSessionStatusMsg
// carrying the daemon-generated title arrives.
func TestHubPathTitleUsesFallbackUntilHubStatusArrives(t *testing.T) {
	hub := newScriptedExecutorHub(t)

	model := NewBasicStateModel("")
	model.Agent = hub.client

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "hello world prompt"})
	model = runHubFlowCommands(t, updated.(BasicStateModel), cmd)

	if want := fallbackSessionTitle("hello world prompt"); model.SessionTitle != want {
		t.Fatalf("hub path session title = %q, want the local fallback %q until hub titles arrive", model.SessionTitle, want)
	}
	sent := false
	for _, method := range hub.servedCalls() {
		if method == wire.MethodSend {
			sent = true
		}
	}
	if !sent {
		t.Fatalf("the hub path never sent the prompt over RPC: %v", hub.servedCalls())
	}

	updated, _ = model.Update(hubSessionStatusMsg{Title: "Hub Summarized Title"})
	model = updated.(BasicStateModel)
	if model.SessionTitle != "Hub Summarized Title" || model.OutputBox.Title != "Hub Summarized Title" {
		t.Fatalf("title after hubSessionStatusMsg = %q / output=%q", model.SessionTitle, model.OutputBox.Title)
	}
}

// viewerSeedTestClient extends the browser-flow fake client with the optional
// subagents_state capability a real hub client carries.
type viewerSeedTestClient struct {
	*browserFlowTestClient
	statesAsked []string
}

func (c *viewerSeedTestClient) SubagentsState(sessionID string) (wire.SubagentsStateResult, error) {
	c.statesAsked = append(c.statesAsked, sessionID)
	return wire.SubagentsStateResult{Subagents: []wire.SubagentSummary{
		{ID: "sub-1", ParentID: sessionID, Description: "collect artifacts", ModelLabel: "test-model", State: string(agent.SubagentStatusRunning), ElapsedSeconds: 2},
		{ID: "sub-2", ParentID: sessionID, Description: "audit config", ModelLabel: "test-model", State: string(agent.SubagentStatusSucceeded), ElapsedSeconds: 9, Background: true},
	}}, nil
}

// TestViewerAttachSeedsSubagentTabs pins the attach-time seeding: a completed
// hub attach asks the hub for the subagent snapshot, pre-populates the
// subagent tabs from it, and a later streamed lifecycle event for the same
// subagent id updates the seeded tab instead of duplicating it.
func TestViewerAttachSeedsSubagentTabs(t *testing.T) {
	client := &viewerSeedTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true
	model.ViewWidth, model.ViewHeight = 120, 40

	row := browserFlowRow("foreign-row", "/work/b", "foreign row", "idle", false)
	attached, attachCmd := model.attachBrowserRow(row, false)
	model = attached
	if attachCmd == nil {
		t.Fatal("the browser attach emitted no command")
	}
	var attachResultMsg tea.Msg
	for _, msg := range collectBatchMsgs(attachCmd) {
		if _, ok := msg.(sessionBrowserAttachResultMsg); ok {
			attachResultMsg = msg
			break
		}
	}
	if attachResultMsg == nil {
		t.Fatal("the browser attach batch did not emit sessionBrowserAttachResultMsg")
	}
	applied, followUp := model.Update(attachResultMsg)
	model, isModel := applied.(BasicStateModel)
	if !isModel {
		t.Fatalf("the attach result produced %T, want BasicStateModel", applied)
	}
	if followUp == nil {
		t.Fatal("the completed attach emitted no follow-up command")
	}

	// The completed attach batches the prompt-bar focus back with the
	// subagents_state fetch; run the batch and apply the seed it produced.
	produced := followUp()
	batch, isBatch := produced.(tea.BatchMsg)
	if !isBatch {
		batch = tea.BatchMsg{followUp}
	}
	seeds := 0
	for _, nested := range batch {
		if nested == nil {
			continue
		}
		seed, isSeed := nested().(subagentSeedMsg)
		if !isSeed {
			continue
		}
		seeds++
		seeded, _ := model.Update(seed)
		nextModel, isModel := seeded.(BasicStateModel)
		if !isModel {
			t.Fatalf("the seed message produced %T, want BasicStateModel", seeded)
		}
		model = nextModel
	}
	if seeds != 1 {
		t.Fatalf("attach produced %d subagent seed messages, want exactly 1", seeds)
	}

	if len(client.statesAsked) != 1 || client.statesAsked[0] != "foreign-row" {
		t.Fatalf("subagents_state calls = %v, want exactly one for foreign-row", client.statesAsked)
	}
	if len(model.Subagents) != 2 {
		t.Fatalf("seeded subagent tabs = %+v, want the two snapshot children", model.Subagents)
	}
	byID := map[string]*SubagentTabState{}
	for _, tab := range model.Subagents {
		byID[tab.ID] = tab
	}
	if byID["sub-1"] == nil || byID["sub-1"].Name != "collect artifacts" || byID["sub-1"].ModelID != "test-model" {
		t.Fatalf("seeded tab sub-1 = %+v", byID["sub-1"])
	}
	if byID["sub-1"].Status != agent.SubagentStatusRunning || !byID["sub-1"].Receiving {
		t.Fatalf("seeded tab sub-1 state = %q receiving=%t, want running", byID["sub-1"].Status, byID["sub-1"].Receiving)
	}
	if byID["sub-2"] == nil || byID["sub-2"].Status != agent.SubagentStatusSucceeded {
		t.Fatalf("seeded tab sub-2 = %+v", byID["sub-2"])
	}
	if model.SessionRole == "" {
		t.Fatal("the completed attach did not record the session role")
	}

	// Dedupe: the streamed lifecycle event for the same subagent id updates
	// the seeded tab instead of adding another one.
	later, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-1",
		Subagent: &agent.SubagentEvent{SubagentID: "sub-1", Name: "collect artifacts", Status: agent.SubagentStatusSucceeded},
	}})
	deduped, isModel := later.(BasicStateModel)
	if !isModel {
		t.Fatalf("the lifecycle event produced %T, want BasicStateModel", later)
	}
	model = deduped
	if len(model.Subagents) != 2 {
		t.Fatalf("a streamed lifecycle event duplicated a seeded tab: %d tabs", len(model.Subagents))
	}
	for _, tab := range model.Subagents {
		if tab.ID == "sub-1" && tab.Status != agent.SubagentStatusSucceeded {
			t.Fatalf("seeded tab sub-1 was not updated by the lifecycle event: %+v", tab)
		}
	}
}

// TestSimPathDoesNotSeedSubagentTabs pins that the sim client returns an empty
// subagent snapshot (producing no subagentSeedMsg) while streamed lifecycle
// events still populate subagent tabs.
func TestSimPathDoesNotSeedSubagentTabs(t *testing.T) {
	model := NewBasicStateModel()
	client := NewSimAgentClient(SimAgentConfig{})
	model.Agent = client

	if cmd := model.seedSubagentTabs("some-session"); cmd != nil {
		if msg := cmd(); msg != nil {
			t.Fatalf("the sim client produced unexpected subagent seed message: %#v", msg)
		}
	}
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "streamed-sub",
		Subagent: &agent.SubagentEvent{SubagentID: "streamed-sub", Name: "streamed child", Status: agent.SubagentStatusRunning},
	}})
	model = updated.(BasicStateModel)
	if len(model.Subagents) != 1 || model.Subagents[0].ID != "streamed-sub" {
		t.Fatalf("streamed subagent tabs = %+v, want the lifecycle tab", model.Subagents)
	}
}
