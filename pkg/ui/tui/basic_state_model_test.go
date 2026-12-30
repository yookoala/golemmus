package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type testAgentClient struct {
	requests         []*agent.Request
	events           []*agent.Event
	sendErr          error
	terminated       int
	subscribed       int
	canceled         int
	background       int
	backgroundResult bool
}

type commandListingTestClient struct {
	*testAgentClient
	commands []agent.CommandInfo
}

type activeSubagentsTestClient struct {
	*testAgentClient
	active bool
}

func (client *activeSubagentsTestClient) HasActiveSubagents() bool { return client.active }

func (client *commandListingTestClient) Commands() []agent.CommandInfo {
	return client.commands
}

func (a *testAgentClient) Send(request *agent.Request) error {
	a.requests = append(a.requests, request)
	return a.sendErr
}

func (a *testAgentClient) Subscribe() (<-chan *agent.Event, func()) {
	a.subscribed++
	events := make(chan *agent.Event, len(a.events))
	for _, event := range a.events {
		events <- event
	}
	return events, func() { a.canceled++ }
}

func (a *testAgentClient) Terminate() {
	a.terminated++
}

func (a *testAgentClient) BackgroundSubagents() bool {
	a.background++
	return a.backgroundResult
}

type alternateTestState struct {
	GlobalState
	HandledMessages int
}

type returnToBasicTestMsg struct{}

func TestSettingsPaletteSizingIncludesPadding(t *testing.T) {
	model := NewBasicStateModel()
	model.ViewWidth = 120
	model.ViewHeight = 20
	model.refreshSettingsPalette()
	if model.SettingsPalette.Width != 56 || model.SettingsPalette.Height != 7 {
		t.Fatalf("expected refreshed settings palette size 56x7, got %dx%d", model.SettingsPalette.Width, model.SettingsPalette.Height)
	}

	model.resize(120, 8)
	if model.SettingsPalette.Width != 56 || model.SettingsPalette.Height != 4 {
		t.Fatalf("expected resized settings palette size 56x4 (inline cap at height 8), got %dx%d", model.SettingsPalette.Width, model.SettingsPalette.Height)
	}

	model.resize(40, 8)
	if model.SettingsPalette.Width != 40 || model.SettingsPalette.Height != 4 {
		t.Fatalf("expected resized settings palette size 40x4, got %dx%d", model.SettingsPalette.Width, model.SettingsPalette.Height)
	}
}

func (m alternateTestState) Init() tea.Cmd {
	return tea.Batch(m.GlobalState.InitCommands()...)
}

func (m alternateTestState) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	effect := (&m.GlobalState).Update(msg)
	if effect.Handled {
		m.HandledMessages++
		return m, effect.Command
	}
	if _, ok := msg.(returnToBasicTestMsg); ok {
		model := NewBasicStateModelFromGlobalState(m.GlobalState)
		return model, model.InputBox.Focus()
	}
	return m, nil
}

func (m alternateTestState) View() string { return "alternate" }

func TestNewBasicStateModel(t *testing.T) {
	m := NewBasicStateModel()
	if m.Focus != FocusInputBox {
		t.Fatalf("expected FocusInputBox, got %v", m.Focus)
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("expected empty input, got %q", m.InputBox.Value())
	}
	if m.View() != "Starting..." {
		t.Fatalf("expected 'Starting...', got %q", m.View())
	}

	initialText := "hello from test"
	m2 := NewBasicStateModel(initialText)
	if m2.InputBox.Value() != initialText {
		t.Fatalf("expected %q, got %q", initialText, m2.InputBox.Value())
	}
}

func TestBasicStateModelUsesConfiguredEnterKeyMode(t *testing.T) {
	SetDefaultEnterKeyMode(string(component.EnterKeyModeNewline))
	t.Cleanup(func() { SetDefaultEnterKeyMode(string(component.EnterKeyModeSubmit)) })

	model := NewBasicStateModel()
	if model.EnterKeyMode != component.EnterKeyModeNewline || model.InputBox.EnterKeyMode != component.EnterKeyModeNewline {
		t.Fatalf("configured default enter mode = %q input=%q", model.EnterKeyMode, model.InputBox.EnterKeyMode)
	}
}

func TestBasicStateModelLoadsAndSizesCommandPalette(t *testing.T) {
	client := &commandListingTestClient{
		testAgentClient: &testAgentClient{},
		commands:        paletteTestCommands(),
	}
	model := NewBasicStateModel()
	model.Agent = client
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	wantCommands := append(append([]agent.CommandInfo(nil), client.commands...),
		agent.CommandInfo{Name: "sessions", Description: "List, resume, view, or delete conversation sessions"},
		agent.CommandInfo{Name: "settings", Description: "Open the settings popup"},
		agent.CommandInfo{Name: "executors", Description: "Switch or setup the tool execution environment"},
		agent.CommandInfo{Name: "rewind", Description: "Rewind conversation history to an earlier prompt"},
		agent.CommandInfo{Name: "fast-forward", Description: "Fast-forward conversation history after a rewind"},
		agent.CommandInfo{Name: "rename", Description: "Rename the current conversation session"},
		agent.CommandInfo{Name: "pair", Description: "Pair Web UI clients (approve, deny, pending, devices, revoke)"},
		agent.CommandInfo{Name: "context", Description: "Visualize current context window usage"},
		agent.CommandInfo{Name: "skills", Description: "Inspect loaded skills for this session"},
		agent.CommandInfo{Name: "tools", Description: "Inspect available tools for this session"},
		agent.CommandInfo{Name: "pause", Description: "Opportunistically pause the session at the next safe checkpoint (safe for sleep)"},
		agent.CommandInfo{Name: "unpause", Description: "Resume a paused session"},
		agent.CommandInfo{Name: "chdir", Description: "Browse and change the working directory"},
		agent.CommandInfo{Name: "queue", Description: "List, edit, reorder, discard, and pause the instruction queue"},
		agent.CommandInfo{Name: "queue_pause", Description: "Pause instruction auto-advance"},
		agent.CommandInfo{Name: "queue_unpause", Description: "Resume instruction auto-advance"},
		agent.CommandInfo{Name: "users", Description: "List users currently attached to this session"},
		agent.CommandInfo{Name: "status", Description: "Inspect current session information"},
	)
	if !model.CommandsLoaded || !reflect.DeepEqual(model.InputBox.Commands, wantCommands) {
		t.Fatalf("initial command listing = %+v, loaded=%t", model.InputBox.Commands, model.CommandsLoaded)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteRows() != 5 || !strings.Contains(model.View(), "/models") {
		t.Fatalf("slash command palette did not open: rows=%d view=%q", model.InputBox.PaletteRows(), model.View())
	}
	if model.InputBox.Commands[len(model.InputBox.Commands)-5].Name != "queue" ||
		model.InputBox.Commands[len(model.InputBox.Commands)-4].Name != "queue_pause" ||
		model.InputBox.Commands[len(model.InputBox.Commands)-3].Name != "queue_unpause" ||
		model.InputBox.Commands[len(model.InputBox.Commands)-2].Name != "users" ||
		model.InputBox.Commands[len(model.InputBox.Commands)-1].Name != "status" {
		t.Fatalf("TUI commands are not last in palette listing in the expected order: %+v", model.InputBox.Commands)
	}
	availableHeight := 30 - model.footerBarHeight()
	baseHeight := dynamicInputBoxHeight(availableHeight, 1)
	outputHeight := availableHeight - model.InputBox.Height
	wantOutputHeight := max(1, outputHeight-2-basicOutputMargin(outputHeight))
	if model.InputBox.Height != baseHeight+5 || model.OutputBox.Height != wantOutputHeight {
		t.Fatalf("palette sizing input=%d output=%d, want input=%d output=%d", model.InputBox.Height, model.OutputBox.Height, baseHeight+5, wantOutputHeight)
	}
}

func TestBasicStateModelPaletteSubmitsThroughCommandPath(t *testing.T) {
	client := &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	model := NewBasicStateModel()
	model.Agent = client
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	model = updated.(BasicStateModel)
	updated, submit := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submit == nil {
		t.Fatal("palette Enter returned no submit command")
	}
	updatedModel, send := model.Update(submit())
	model = updatedModel.(BasicStateModel)
	if send == nil {
		t.Fatal("submitted command did not produce an agent send")
	}
	_ = send()
	if len(client.requests) != 1 || client.requests[0].Kind != agent.RequestKindCommand || client.requests[0].Command == nil || client.requests[0].Command.Name != agent.CommandModel {
		t.Fatalf("palette selection did not reach command path: %+v", client.requests)
	}
}

func TestBasicStateModelPaletteNavigationDoesNotChangeHistory(t *testing.T) {
	client := &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	model := NewBasicStateModel("/")
	model.Agent = client
	model.PromptHistory = []db.PromptHistory{{ID: 1, Content: "previous prompt"}}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.InputBox.CursorToInputStart()
	for _, keyType := range []tea.KeyType{tea.KeyUp, tea.KeyDown} {
		updated, _ = model.Update(tea.KeyMsg{Type: keyType})
		model = updated.(BasicStateModel)
		if model.InputBox.Value() != "/" || model.PromptHistoryIndex != -1 {
			t.Fatalf("palette navigation changed draft/history: draft=%q index=%d", model.InputBox.Value(), model.PromptHistoryIndex)
		}
	}
}

func TestBasicStateModelCommandPaletteKeepsSmallTerminalLayout(t *testing.T) {
	model := NewBasicStateModel()
	model.Agent = &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 9})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	model = updated.(BasicStateModel)
	wantHeight := min(9-1, max(3, 9/4))
	if model.InputBox.PaletteRows() != 0 || model.InputBox.Height != wantHeight {
		t.Fatalf("small terminal palette rows=%d input height=%d, want 0 and %d", model.InputBox.PaletteRows(), model.InputBox.Height, wantHeight)
	}
	baseline := component.NewInputBoxModel("/")
	baseline.Model, baseline.Provider = model.InputBox.Model, model.InputBox.Provider
	baseline.SetSize(model.InputBox.Width, wantHeight)
	if model.InputBox.View() != baseline.View() {
		t.Fatalf("small terminal input rendering changed while the palette was closed:\nactual=%q\nbaseline=%q", model.InputBox.View(), baseline.View())
	}
}

func TestBasicStateModelCtrlPOpensCommandPalette(t *testing.T) {
	model := NewBasicStateModel()
	model.Agent = &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "/" || model.InputBox.PaletteMatchCount() == 0 || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("Ctrl+P did not open command palette: value=%q matches=%d focus=%v focused=%t", model.InputBox.Value(), model.InputBox.PaletteMatchCount(), model.Focus, model.InputBox.Focused)
	}
}

func TestBasicStateModelCtrlPSubmissionRestoresDraft(t *testing.T) {
	client := &commandListingTestClient{testAgentClient: &testAgentClient{sendErr: errors.New("commands are unavailable in simulation mode")}, commands: paletteTestCommands()}
	model := NewBasicStateModel("hello")
	model.Agent = client
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
	model = updated.(BasicStateModel)
	updated, submit := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submit == nil {
		t.Fatal("palette Enter returned no submit command")
	}
	updated, send := model.Update(submit())
	model = updated.(BasicStateModel)
	if send == nil {
		t.Fatal("submitted agent command did not produce a send command")
	}
	updated, _ = model.Update(send())
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "hello" || model.PromptDraft != model.InputBox.Value() {
		t.Fatalf("Ctrl+P submission did not restore saved draft: input=%q prompt=%q", model.InputBox.Value(), model.PromptDraft)
	}
	if !strings.Contains(model.OutputBox.Content, "commands are unavailable in simulation mode") {
		t.Fatalf("mock command error was not shown: %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelSettingsSubmitIsHandledByTUI(t *testing.T) {
	client := &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	model := NewBasicStateModel()
	model.Agent = client
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/settings"})
	model = updated.(BasicStateModel)
	if !model.SettingsPaletteVisible || model.Focus != FocusSettingsPalette || model.InputBox.Value() != "" || model.PromptDraft != "" || model.InputBox.Focused {
		t.Fatalf("/settings did not open settings with a cleared input: visible=%t focus=%v input=%q prompt=%q focused=%t", model.SettingsPaletteVisible, model.Focus, model.InputBox.Value(), model.PromptDraft, model.InputBox.Focused)
	}
	if cmd != nil || len(client.requests) != 0 || len(model.Conversation.Transcript.Snapshot().Items) != 0 {
		t.Fatalf("/settings reached the agent or changed conversation: cmd=%t requests=%+v items=%+v", cmd != nil, client.requests, model.Conversation.Transcript.Snapshot().Items)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	if model.SettingsPaletteVisible || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("Ctrl+P did not close the settings popup: visible=%t focus=%v focused=%t", model.SettingsPaletteVisible, model.Focus, model.InputBox.Focused)
	}

	typed := NewBasicStateModel()
	updated, _ = typed.Update(component.InputSubmitMsg{Value: "/settings "})
	typed = updated.(BasicStateModel)
	if !typed.SettingsPaletteVisible || typed.InputBox.Value() != "" {
		t.Fatalf("typed /settings with trailing whitespace was not intercepted: visible=%t input=%q", typed.SettingsPaletteVisible, typed.InputBox.Value())
	}
}

func TestBasicStateModelSettingsPaletteSelectionRestoresCtrlPDraft(t *testing.T) {
	model := NewBasicStateModel("hello")
	model.Agent = &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	for i := 0; i < 5; i++ {
		updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
		model = updated.(BasicStateModel)
	}
	updated, submit := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submit == nil {
		t.Fatal("settings palette selection returned no submit command")
	}
	updated, cmd := model.Update(submit())
	model = updated.(BasicStateModel)
	if !model.SettingsPaletteVisible || model.InputBox.Value() != "hello" || model.PromptDraft != "hello" || cmd != nil {
		t.Fatalf("settings selection did not restore saved draft: visible=%t input=%q prompt=%q cmd=%t", model.SettingsPaletteVisible, model.InputBox.Value(), model.PromptDraft, cmd != nil)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.SettingsPaletteVisible || model.InputBox.Value() != "hello" {
		t.Fatalf("closing settings changed restored draft: visible=%t input=%q", model.SettingsPaletteVisible, model.InputBox.Value())
	}
}

func TestBasicStateModelExecutorsCommandOpensPopupAndRestoresCtrlPDraft(t *testing.T) {
	model := NewBasicStateModel("saved draft")
	model.Agent = NewSimAgentClient(SimAgentConfig{})
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(component.InputSubmitMsg{Value: "/executors"})
	model = updated.(BasicStateModel)
	if !model.ExecutorsPopupVisible || model.Focus != FocusExecutorsPopup || model.InputBox.Value() != "saved draft" || model.PromptDraft != "saved draft" {
		t.Fatalf("executors command state = visible:%t focus:%v input:%q draft:%q", model.ExecutorsPopupVisible, model.Focus, model.InputBox.Value(), model.PromptDraft)
	}
	updated, _ = model.Update(component.ExecutorsPopupCloseMsg{})
	model = updated.(BasicStateModel)
	if model.ExecutorsPopupVisible || model.Focus != FocusInputBox || model.InputBox.Value() != "saved draft" {
		t.Fatalf("closing executors popup lost focus or draft: visible=%t focus=%v input=%q", model.ExecutorsPopupVisible, model.Focus, model.InputBox.Value())
	}
}

func TestBasicStateModelExecutorsPaletteSelectionOpensPopup(t *testing.T) {
	model := NewBasicStateModel("saved draft")
	model.Agent = &browserFlowTestClient{}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	updated, submit := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submit == nil {
		t.Fatal("executors palette selection returned no command")
	}
	updated, _ = model.Update(submit())
	model = updated.(BasicStateModel)
	if !model.ExecutorsPopupVisible || model.Focus != FocusExecutorsPopup || model.InputBox.Value() != "saved draft" {
		t.Fatalf("palette selection did not open executors popup and restore draft: visible=%t focus=%v draft=%q", model.ExecutorsPopupVisible, model.Focus, model.InputBox.Value())
	}
}

func TestBasicStateModelExecutorsCommandBlockedWhenSubagentRunning(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(*BasicStateModel)
	}{
		{name: "TUI subagent", setup: func(model *BasicStateModel) {
			model.Subagents = []*SubagentTabState{{ID: "running-child", Status: agent.SubagentStatusRunning}}
		}},
		{name: "agent reports active subagents", setup: func(model *BasicStateModel) {
			model.Agent = &activeSubagentsTestClient{testAgentClient: &testAgentClient{}, active: true}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := NewBasicStateModel()
			test.setup(&model)
			updated, _ := model.Update(component.InputSubmitMsg{Value: "/executors"})
			model = updated.(BasicStateModel)
			if model.ExecutorsPopupVisible || model.SessionError != "Cannot switch executor while subagents are running" {
				t.Fatalf("blocked executor popup state = visible:%t error:%q", model.ExecutorsPopupVisible, model.SessionError)
			}
			if !strings.Contains(model.OutputBox.Content, "cannot switch executor while subagents are running") {
				t.Fatalf("warning not appended to conversation output: %q", model.OutputBox.Content)
			}
		})
	}
}

func TestBasicStateModelIgnoresStaleExecutorDirectorySuggestions(t *testing.T) {
	model := NewBasicStateModel()
	model.ExecutorsPopupVisible = true
	model.executorFlow = &executorFlowState{token: "current"}
	model.ExecutorsPopup.Mode = component.ExecutorsModeWorkDir
	model.ExecutorsPopup.WorkDir = "/new-prefix"
	model.ExecutorsPopup.Directories = []string{"/new-prefix/current"}
	updated, _ := model.Update(executorDirectoriesResultMsg{
		token: "current", prefix: "/old-prefix", directories: []string{"/old-prefix/stale"}, exact: false,
	})
	model = updated.(BasicStateModel)
	if got := model.ExecutorsPopup.Directories; len(got) != 1 || got[0] != "/new-prefix/current" {
		t.Fatalf("stale directory suggestions replaced current results: %v", got)
	}
}

func TestBasicStateModelExecutorsSetupWorkDirCreateAndAutoReattachFlow(t *testing.T) {
	client := NewSimAgentClient(SimAgentConfig{})
	model := NewBasicStateModel()
	model.Agent = client

	updated, _ := model.Update(component.InputSubmitMsg{Value: "/executors"})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeSetup {
		t.Fatalf("setup action mode = %v", model.ExecutorsPopup.Mode)
	}
	updated, connectCmd := model.Update(component.ExecutorsPopupStartSetupConnectMsg{Host: "mock-host", User: "deploy", Nickname: "test executor"})
	model = updated.(BasicStateModel)
	if connectCmd == nil {
		t.Fatal("setup did not start connection")
	}
	updated, queryCmd := model.Update(connectCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeWorkDir || queryCmd == nil {
		t.Fatalf("initial workdir state = mode:%v query:%t", model.ExecutorsPopup.Mode, queryCmd != nil)
	}
	updated, _ = model.Update(queryCmd())
	model = updated.(BasicStateModel)
	model.ExecutorsPopup.WorkDir = "~/newdir"
	model.ExecutorsPopup.SetDirectories(nil, false)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeConfirmCreateDir {
		t.Fatalf("nonexistent workdir did not require confirmation: mode=%v", model.ExecutorsPopup.Mode)
	}
	updated, confirmCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if confirmCmd == nil {
		t.Fatal("confirming directory creation emitted no selection")
	}
	updated, createCmd := model.Update(confirmCmd())
	model = updated.(BasicStateModel)
	if createCmd == nil {
		t.Fatal("choosing create directory started no remote operation")
	}
	updated, switchCmd := model.Update(createCmd())
	model = updated.(BasicStateModel)
	if switchCmd == nil {
		t.Fatal("created remote session was not switched into")
	}
	updated, _ = model.Update(switchCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorID == "local" || model.ExecutorLabel != "test executor (deploy@mock-host)" || model.ExecutorsPopupVisible {
		t.Fatalf("remote executor switch = id:%q label:%q popup:%t", model.ExecutorID, model.ExecutorLabel, model.ExecutorsPopupVisible)
	}
	if !strings.Contains(model.formatSessionStatusNotice(), "test executor (deploy@mock-host)") {
		t.Fatalf("/status did not display remote executor: %q", model.formatSessionStatusNotice())
	}
	firstProfileID := model.ExecutorID

	// Switch back to local.
	updated, _ = model.Update(component.InputSubmitMsg{Value: "/executors"})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	updated, localCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	updated, switchCmd = model.Update(localCmd())
	model = updated.(BasicStateModel)
	if switchCmd == nil {
		t.Fatal("local selection emitted no switch command")
	}
	updated, _ = model.Update(switchCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorID != "local" || model.ExecutorLabel != "local" {
		t.Fatalf("switching local failed: executor=%q label=%q", model.ExecutorID, model.ExecutorLabel)
	}

	// Reconnect the saved profile.
	updated, _ = model.Update(component.InputSubmitMsg{Value: "/executors"})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	updated, profileCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	updated, connectCmd = model.Update(profileCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeConnecting || connectCmd == nil {
		t.Fatalf("saved remote profile did not begin connecting: mode=%v cmd=%t", model.ExecutorsPopup.Mode, connectCmd != nil)
	}
	updated, switchCmd = model.Update(connectCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeConnecting || switchCmd == nil {
		t.Fatalf("reconnecting saved profile did not proceed to switch: mode=%v cmd=%t", model.ExecutorsPopup.Mode, switchCmd != nil)
	}
	switchResult, ok := switchCmd().(executorHubSwitchResultMsg)
	if !ok || switchResult.err != nil {
		t.Fatalf("reattach switch result = %#v", switchResult)
	}
	updated, _ = model.Update(switchResult)
	model = updated.(BasicStateModel)
	if model.ExecutorID != firstProfileID || model.ExecutorLabel != "test executor (deploy@mock-host)" {
		t.Fatalf("remote executor did not reattach: id=%q want=%q label=%q", model.ExecutorID, firstProfileID, model.ExecutorLabel)
	}
}

func TestBasicStateModelCtrlPRearmsDismissedSlashPalette(t *testing.T) {
	model := NewBasicStateModel("/")
	model.Agent = &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteMatchCount() != 0 {
		t.Fatal("Esc did not dismiss slash palette")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "/" || model.InputBox.PaletteMatchCount() == 0 {
		t.Fatalf("Ctrl+P did not re-arm dismissed slash palette: value=%q matches=%d", model.InputBox.Value(), model.InputBox.PaletteMatchCount())
	}
}

func TestBasicStateModelCtrlPRestoresDraftBeforeFullScreenRoundTrip(t *testing.T) {
	model := NewBasicStateModel("hello")
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	full, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+F returned %T, want FullScreenOutputStateModel", updated)
	}
	returned := full.returnToBasic(nil)
	if returned.InputBox.Value() != "hello" || returned.PromptDraft != returned.InputBox.Value() {
		t.Fatalf("Ctrl+F round-trip lost saved draft: input=%q prompt=%q", returned.InputBox.Value(), returned.PromptDraft)
	}
}

func TestBasicStateModelCtrlPRestoresDraftAfterSmallTerminalHistoryNavigation(t *testing.T) {
	model := NewBasicStateModel("hello")
	model.Agent = &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	model.PromptHistory = []db.PromptHistory{{ID: 1, Content: "previous prompt"}}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 9})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteRows() != 0 {
		t.Fatalf("small terminal has %d palette rows, want 0", model.InputBox.PaletteRows())
	}
	model.InputBox.CursorToInputStart()
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "hello" || model.PromptDraft != "hello" || model.paletteSaveActive {
		t.Fatalf("history navigation did not restore and end Ctrl+P session: input=%q prompt=%q active=%t", model.InputBox.Value(), model.PromptDraft, model.paletteSaveActive)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() == "hello" {
		t.Fatal("stale Ctrl+P draft was resurrected after history navigation")
	}
}

func paletteTestCommands() []agent.CommandInfo {
	return []agent.CommandInfo{
		{Name: agent.CommandModel, Description: "Show or switch the active model"},
		{Name: agent.CommandCompact, Description: "Compact the conversation to free context"},
		{Name: agent.CommandCompactFlush, Description: "Flush the cached model context size"},
		{Name: agent.CommandAgents, Description: "Switch the active agent"},
	}
}

func TestBasicStateModelWithRestoredConversationAcceptsNewTurn(t *testing.T) {
	const turnID = "018f4e3a-7b2c-7a11-8c31-5d6e7f8091a2"
	const generationID = "018f4e3a-7b2c-7a11-8c31-5d6e7f8091a3"
	snapshot := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns:   []transcript.Turn{{ID: transcript.TurnID(turnID), State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{
			ID: transcript.GenerationID(generationID), TurnID: transcript.TurnID(turnID), State: transcript.StateSucceeded,
		}},
		Items: []transcript.Item{
			{ID: "018f4e3a-7b2c-7a11-8c31-5d6e7f8091a4", TurnID: transcript.TurnID(turnID), Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "Earlier question"},
			{ID: "018f4e3a-7b2c-7a11-8c31-5d6e7f8091a5", TurnID: transcript.TurnID(turnID), GenerationID: transcript.GenerationID(generationID), Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "Earlier answer"},
		},
	}
	normalized, err := transcript.NormalizeInterrupted(snapshot)
	if err != nil {
		t.Fatalf("normalize transcript snapshot: %v", err)
	}
	conversation, err := component.RestoreConversationModel(normalized)
	if err != nil {
		t.Fatalf("restore conversation model: %v", err)
	}
	model := newBasicStateModelWithConversation(nil, conversation, "")
	model.OutputBox.Refresh()
	if got := model.Conversation.Transcript.Snapshot().Items; len(got) != 2 || got[0].Text != "Earlier question" || got[1].Text != "Earlier answer" {
		t.Fatalf("restored conversation items = %+v", got)
	}
	if !strings.Contains(model.OutputBox.Content, "Earlier question") || !strings.Contains(model.OutputBox.Content, "Earlier answer") {
		t.Fatalf("output does not render restored conversation: %q", model.OutputBox.Content)
	}

	client := &testAgentClient{}
	model.Agent = client
	model.ModelID, model.ProviderName = "model-a", "provider-a"
	updated, send := model.Update(component.InputSubmitMsg{Value: "A new question"})
	model = updated.(BasicStateModel)
	if send == nil {
		t.Fatal("sending a new prompt returned no command")
	}
	if !strings.Contains(ansi.Strip(model.OutputBox.Content), "A new question") {
		t.Fatalf("normal submitted prompt was not rendered before the agent command: %q", ansi.Strip(model.OutputBox.Content))
	}
	executeSessionRestoreTestCommand(send)
	if len(client.requests) != 1 || client.requests[0].Content != "A new question" {
		t.Fatalf("sent requests = %+v", client.requests)
	}
	final := model.Conversation.Transcript.Snapshot()
	if len(final.Items) != 3 || len(final.Turns) != 2 {
		t.Fatalf("snapshot after new turn has %d items and %d turns, want 3 items and 2 turns", len(final.Items), len(final.Turns))
	}
	if final.Items[2].Kind != transcript.KindUserMessage || final.Items[2].Text != "A new question" || string(final.Items[2].TurnID) == turnID {
		t.Fatalf("new item does not start a fresh turn: %+v", final.Items[2])
	}
	if final.Items[2].Model != "model-a" || final.Items[2].Provider != "provider-a" {
		t.Fatalf("new item model/provider = %q/%q", final.Items[2].Model, final.Items[2].Provider)
	}
	if _, err := uuid.Parse(string(final.Items[2].TurnID)); err != nil {
		t.Fatalf("new turn ID %q is not a UUID: %v", final.Items[2].TurnID, err)
	}
	if model.SessionError != "" {
		t.Fatalf("new turn reported an ID error: %q", model.SessionError)
	}
}

func TestFirstPromptSetsFallbackTitleSynchronously(t *testing.T) {
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	prompt := strings.Repeat("a", 85)
	updated, send := model.Update(component.InputSubmitMsg{Value: prompt})
	model = updated.(BasicStateModel)
	if send == nil || !model.Receiving || model.OutputBox.Title != prompt[:80] {
		t.Fatalf("synchronous fallback title=%q receiving=%t send=%t", model.OutputBox.Title, model.Receiving, send != nil)
	}
	items := model.Conversation.Transcript.Snapshot().Items
	if len(items) != 1 || items[0].Text != prompt {
		t.Fatalf("prompt was not submitted immediately: %+v", items)
	}
	_ = send()
	if len(client.requests) != 1 || client.requests[0].Content != prompt {
		t.Fatalf("requests = %+v", client.requests)
	}
}

func TestFallbackTitleRunsOnlyForFirstPromptOfFreshUntitledSession(t *testing.T) {
	t.Run("non-empty conversation", func(t *testing.T) {
		conversation := component.NewConversationModel()
		conversation.AppendUserMessage("previous prompt", "", "")
		client := &testAgentClient{}
		model := newBasicStateModelWithConversation(nil, conversation, "")
		model.Agent = client
		updated, command := model.Update(component.InputSubmitMsg{Value: "next prompt"})
		model = updated.(BasicStateModel)
		if command == nil || model.OutputBox.Title != "" {
			t.Fatalf("resume title=%q command=%t", model.OutputBox.Title, command != nil)
		}
		_ = command()
	})

	t.Run("second message", func(t *testing.T) {
		client := &testAgentClient{}
		model := newBasicStateModelWithConversation(nil, nil, "")
		model.Agent = client
		updated, first := model.Update(component.InputSubmitMsg{Value: "first"})
		model = updated.(BasicStateModel)
		_ = first()
		model.Receiving = false
		updated, second := model.Update(component.InputSubmitMsg{Value: "second"})
		model = updated.(BasicStateModel)
		if second == nil || model.OutputBox.Title != "first" {
			t.Fatalf("second prompt title=%q command=%t", model.OutputBox.Title, second != nil)
		}
		_ = second()
	})

	t.Run("pre-set title", func(t *testing.T) {
		client := &testAgentClient{}
		model := newBasicStateModelWithConversation(nil, nil, "")
		model.Agent = client
		model.setInitialSessionTitle("Injected title")
		updated, command := model.Update(component.InputSubmitMsg{Value: "first"})
		model = updated.(BasicStateModel)
		if command == nil || model.OutputBox.Title != "Injected title" {
			t.Fatalf("pre-set title=%q command=%t", model.OutputBox.Title, command != nil)
		}
		_ = command()
	})
}

func TestCommandDoesNotConsumeFirstPromptFallbackTitle(t *testing.T) {
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	updated, command := model.Update(component.InputSubmitMsg{Value: "/compact"})
	model = updated.(BasicStateModel)
	if command == nil || model.OutputBox.Title != "" {
		t.Fatalf("command request=%t title=%q", command != nil, model.OutputBox.Title)
	}
	_ = command()
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Message: "command completed",
		},
	}})
	model = updated.(BasicStateModel)
	if len(model.Conversation.Transcript.Snapshot().Items) == 0 {
		t.Fatal("command event did not add its output to the transcript")
	}
	model.Receiving = false
	updated, send := model.Update(component.InputSubmitMsg{Value: "first user prompt"})
	model = updated.(BasicStateModel)
	if send == nil || !model.Receiving || model.OutputBox.Title != "first user prompt" {
		t.Fatalf("resolved title=%q send=%t receiving=%t", model.OutputBox.Title, send != nil, model.Receiving)
	}
	_ = send()
}

func TestBasicStateModelPreservesSettingsWhenReconstructingComponents(t *testing.T) {
	t.Run("from global state", func(t *testing.T) {
		global := GlobalState{
			Conversation:       component.NewConversationModel(),
			EnterKeyMode:       component.EnterKeyModeNewline,
			ReasoningCollapsed: true,
			TokenPeekVisible:   true,
		}
		model := NewBasicStateModelFromGlobalState(global)
		if model.InputBox.EnterKeyMode != component.EnterKeyModeNewline || !model.OutputBox.ReasoningCollapsed {
			t.Fatalf("reconstructed component settings: enter=%q reasoningCollapsed=%t", model.InputBox.EnterKeyMode, model.OutputBox.ReasoningCollapsed)
		}
	})
}

func TestBasicStateModel_Update(t *testing.T) {
	m := NewBasicStateModel("initial prompt")

	// Test WindowSizeMsg (first resize emits the session welcome banner print cmd)
	sizeMsg := tea.WindowSizeMsg{Width: 100, Height: 40}
	updated, cmd := m.Update(sizeMsg)
	if cmd == nil {
		t.Fatalf("expected welcome banner cmd on initial WindowSizeMsg, got nil")
	}

	model, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("expected BasicStateModel, got %T", updated)
	}

	if !model.Initialized {
		t.Fatalf("expected Initialized to be true")
	}
	if model.GlobalState.ViewWidth != 100 || model.GlobalState.ViewHeight != 40 {
		t.Fatalf("expected dimensions 100x40, got %dx%d", model.GlobalState.ViewWidth, model.GlobalState.ViewHeight)
	}

	view := model.View()
	if view == "" || view == "Starting..." {
		t.Fatalf("expected rendered UI view, got %q", view)
	}

	// Test Ctrl+C clears non-empty input first, then double Ctrl+C returns Quit command.
	ctrlCMsg := tea.KeyMsg{Type: tea.KeyCtrlC}
	updated, clearCmd := model.Update(ctrlCMsg)
	model = updated.(BasicStateModel)
	if clearCmd != nil || model.InputBox.Value() != "" {
		t.Fatalf("expected first ctrl+c to clear non-empty input, got cmd=%v value=%q", clearCmd, model.InputBox.Value())
	}
	updated, armCmd := model.Update(ctrlCMsg)
	model = updated.(BasicStateModel)
	if armCmd == nil || !model.quitConfirmActive(model.now()) {
		t.Fatalf("expected second ctrl+c on empty input to arm quit confirm, got cmd=%v shortcut=%q", armCmd, model.quitConfirmShortcut)
	}
	_, quitCmd := model.Update(ctrlCMsg)
	if quitCmd == nil {
		t.Fatalf("expected quitCmd on confirmed ctrl+c, got nil")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg on confirmed ctrl+c, got %T", quitCmd())
	}
}

func TestOutputBoxFillsAllocationWithConditionalMargin(t *testing.T) {
	// 1-line Footer Bar is always shown when height >= 2, reducing output allocation by 1 row.
	// Compact InputBox is 3 rows for 1-line input (top pad + text + bottom half-block).
	for _, size := range []struct{ width, height, outputRows int }{{162, 38, 33}, {100, 40, 35}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBasicStateModel()
			updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			model = updated.(BasicStateModel)
			assertFilled := func(state string) {
				rows := len(strings.Split(model.OutputBox.View(), "\n"))
				if rows != size.outputRows {
					t.Fatalf("%s: output box renders %d rows, want %d to fill the allocation", state, rows, size.outputRows)
				}
			}
			assertFilled("without title")
			model.SessionTitle = "first prompt"
			updated, _ = model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			model = updated.(BasicStateModel)
			assertFilled("with title")
		})
	}
}

func TestBasicOutputMarginFillsOneRowOnlyWhenPaneCanSpareIt(t *testing.T) {
	for _, size := range []struct {
		width, height, outputHeight, outputRows int
		margin                                  bool
	}{{100, 24, 20, 19, true}, {100, 10, 6, 5, true}, {100, 9, 5, 4, true}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBasicStateModel()
			updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			model = updated.(BasicStateModel)

			outputRows := strings.Split(model.OutputBox.View(), "\n")
			if len(outputRows) != size.outputRows {
				t.Fatalf("output box renders %d rows, want %d", len(outputRows), size.outputRows)
			}
			// Main-buffer inline View() renders only active tail + chrome (never padding
			// empty rows to fill terminal height) and strictly respects <= size.height.
			viewRows := strings.Split(model.View(), "\n")
			if len(viewRows) > size.height {
				t.Fatalf("layout renders %d rows, want at most terminal height %d", len(viewRows), size.height)
			}
			layoutInput := ansi.Strip(ansi.Truncate(viewRows[0], size.width, ""))
			if layoutInput != ansi.Strip(strings.Split(model.InputBox.View(), "\n")[0]) {
				t.Fatalf("idle main-buffer view should start with InputBox at row 0, got %q", viewRows[0])
			}
		})
	}
}

func TestBasicStateUsesFullWidthWithCompactFooterAndStatusChrome(t *testing.T) {
	for _, size := range []struct{ width, height int }{{100, 40}, {160, 45}, {18, 12}, {5, 12}, {1, 12}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBasicStateModel()
			model.ModelID = "gpt-5"
			model.ProviderName = "openai"
			model.ExecutorLabel = "local"
			updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			model = updated.(BasicStateModel)

			if model.InputBox.Width != size.width || model.OutputBox.Width != max(1, size.width-2) {
				t.Fatalf("main-panel did not use full width %d: input=%d output=%d", size.width, model.InputBox.Width, model.OutputBox.Width)
			}
			view := model.View()
			if strings.Contains(ansi.Strip(view), "STATUS / API") {
				t.Fatalf("retired sidebar content appeared in Main UI:\n%s", ansi.Strip(view))
			}
			for _, row := range strings.Split(view, "\n") {
				if got := ansi.StringWidth(row); got > size.width {
					t.Fatalf("row width %d exceeds terminal width %d: %q", got, size.width, row)
				}
			}
			if size.width >= 100 {
				footer := ansi.Strip(model.footerBarView(size.width))
				if strings.TrimSpace(footer) != "gpt-5" {
					t.Fatalf("footer bar = %q, want %q", strings.TrimSpace(footer), "gpt-5")
				}
				for _, unwanted := range []string{"(openai)", "local", "Ready", "? help", "Ctrl+F Focus", "Ctrl+A Bg"} {
					if strings.Contains(footer, unwanted) {
						t.Fatalf("footer bar should not contain %q: %q", unwanted, footer)
					}
				}
			}
		})
	}
}

func TestBasicInputAllocationTracksDraftAndSmallTerminalFormula(t *testing.T) {
	// Compact 1-line Footer Bar reserves 1 row whenever height >= 2 (and includes bg summary,
	// so having running subagents does not take an extra row when the drawer is closed).
	tests := []struct {
		name       string
		height     int
		tabs       bool
		draftLines int
		wantInput  int
	}{
		{name: "compact on tall terminal", height: 40, draftLines: 1, wantInput: 3},
		{name: "dynamic threshold cap", height: 11, draftLines: 2, wantInput: 4},
		{name: "half-cap still compact", height: 12, draftLines: 2, wantInput: 4},
		{name: "first growable height", height: 13, draftLines: 2, wantInput: 4},
		{name: "dynamic threshold cap with tabs", height: 11, tabs: true, draftLines: 2, wantInput: 4},
		{name: "half-cap compact with tabs", height: 12, tabs: true, draftLines: 2, wantInput: 4},
		{name: "first growable height with tabs", height: 13, tabs: true, draftLines: 2, wantInput: 4},
		{name: "one row per draft line", height: 40, draftLines: 6, wantInput: 8},
		{name: "cap boundary", height: 41, draftLines: 18, wantInput: 20},
		{name: "one past cap boundary", height: 41, draftLines: 19, wantInput: 20},
		{name: "footer odd-height cap rounds down", height: 40, tabs: true, draftLines: 20, wantInput: 19},
	}
	for height := 1; height <= 9; height++ {
		for _, tabs := range []bool{false, true} {
			avail := height
			if height >= 2 {
				avail = height - 1 // 1-line Footer Bar
			}
			wantInput := min(avail-1, max(3, avail/4))
			if avail <= 1 {
				wantInput = 1
			}
			name := fmt.Sprintf("small height %d tabs %t", height, tabs)
			tests = append(tests, struct {
				name       string
				height     int
				tabs       bool
				draftLines int
				wantInput  int
			}{name: name, height: height, tabs: tabs, draftLines: 4, wantInput: wantInput})
		}
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := NewBasicStateModel()
			if test.tabs {
				model.Subagents = []*SubagentTabState{{ID: "subagent", Status: agent.SubagentStatusRunning}}
			}
			model.InputBox.SetValue(strings.TrimSuffix(strings.Repeat("x\n", test.draftLines), "\n"))
			updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: test.height})
			model = updated.(BasicStateModel)
			if model.InputBox.Height != test.wantInput {
				t.Fatalf("input height = %d, want %d", model.InputBox.Height, test.wantInput)
			}

			footerHeight := model.footerBarHeight()
			outputHeight := max(0, test.height-footerHeight-test.wantInput)
			wantOutput := max(1, outputHeight-2-basicOutputMargin(outputHeight))
			if model.OutputBox.Height != wantOutput {
				t.Fatalf("output height = %d, want %d from output allocation %d", model.OutputBox.Height, wantOutput, outputHeight)
			}
		})
	}
}

func TestBasicInputBoxGrowsShrinksCapsAndClearsWithDraft(t *testing.T) {
	model := NewBasicStateModel()
	// Height 21 reserves 1 row for Footer Bar, leaving 20 rows (cap = 10).
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 21})
	model = updated.(BasicStateModel)
	model.InputBox.SetEnterKeyMode(component.EnterKeyModeNewline)

	update := func(msg tea.Msg) {
		t.Helper()
		updated, _ := model.Update(msg)
		model = updated.(BasicStateModel)
	}
	assertAllocation := func(wantLines, wantInput int) {
		t.Helper()
		if got := strings.Count(model.InputBox.Value(), "\n") + 1; got != wantLines {
			t.Fatalf("draft lines = %d, want %d; draft = %q", got, wantLines, model.InputBox.Value())
		}
		if model.InputBox.Height != wantInput {
			t.Fatalf("input height = %d, want %d for %d draft lines", model.InputBox.Height, wantInput, wantLines)
		}
		outputHeight := 21 - model.footerBarHeight() - model.activeStatusBarHeight() - wantInput
		wantOutput := max(1, outputHeight-2-basicOutputMargin(outputHeight))
		if model.OutputBox.Height != wantOutput {
			t.Fatalf("output height = %d, want %d at input height %d", model.OutputBox.Height, wantOutput, wantInput)
		}
		wantViewport := wantInput - 2
		if model.InputBox.TextArea.Height() != wantViewport {
			t.Fatalf("textarea height = %d, want %d at input height %d", model.InputBox.TextArea.Height(), wantViewport, wantInput)
		}
	}

	update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	assertAllocation(1, 3)
	for lines := 2; lines <= 10; lines++ {
		update(tea.KeyMsg{Type: tea.KeyEnter})
		assertAllocation(lines, min(10, lines+2))
		if lines <= 8 {
			rows := strings.Split(ansi.Strip(model.InputBox.View()), "\n")
			visibleTypeArea := strings.Join(rows[1:1+model.InputBox.TextArea.Height()], "\n")
			if !strings.Contains(visibleTypeArea, "a") {
				t.Fatalf("previously typed line is not visible after growing to %d lines: %q", lines, visibleTypeArea)
			}
		}
		if lines <= 8 && model.OutputBox.Height != 14-(lines-1) {
			t.Fatalf("output height = %d after growing to %d lines, want %d", model.OutputBox.Height, lines, 14-(lines-1))
		}
	}
	assertAllocation(10, 10)
	for lines := 9; lines >= 1; lines-- {
		update(tea.KeyMsg{Type: tea.KeyBackspace})
		assertAllocation(lines, min(10, lines+2))
	}

	for model.InputBox.Value() != "" {
		update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	assertAllocation(1, 3)
	model.SetInput("a\nb\nc\nd\ne\nf\ng\nh")
	if model.InputBox.Height != 10 {
		t.Fatalf("SetInput did not resize to capped height: got %d, want 10", model.InputBox.Height)
	}
	model.Agent = &testAgentClient{}
	updated, _ = model.Update(component.InputSubmitMsg{Value: model.InputBox.Value()})
	model = updated.(BasicStateModel)
	assertAllocation(1, 3)
}

func TestBasicInputBoxNewlineAtCapKeepsCursorVisible(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 21})
	model = updated.(BasicStateModel)
	model.InputBox.SetEnterKeyMode(component.EnterKeyModeNewline)
	model.SetInput("one\ntwo\nthree\nfour\nfive\nsix\nseven\neight")

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)

	if model.InputBox.Height != 10 {
		t.Fatalf("input height = %d, want capped height 10", model.InputBox.Height)
	}
	if model.InputBox.TextArea.Line() != 8 {
		t.Fatalf("cursor line = %d, want new line 8", model.InputBox.TextArea.Line())
	}
	rows := strings.Split(ansi.Strip(model.InputBox.View()), "\n")
	for index, line := range []string{"two", "three", "four", "five", "six", "seven", "eight"} {
		if !strings.Contains(rows[index+1], line) {
			t.Fatalf("visible type row %d = %q, want line %q; view:\n%s", index, rows[index+1], line, strings.Join(rows, "\n"))
		}
	}
	if strings.TrimSpace(rows[model.InputBox.Height-2]) != "" {
		t.Fatalf("new line should occupy the last visible type row, got %q; view:\n%s", rows[model.InputBox.Height-2], strings.Join(rows, "\n"))
	}
}

func TestBasicInputBoxKeepsPreviousLineVisibleWhenGrowing(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 13})
	model = updated.(BasicStateModel)
	model.InputBox.SetEnterKeyMode(component.EnterKeyModeNewline)
	model.SetInput("hello")

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)

	if model.InputBox.Height != 4 {
		t.Fatalf("input height = %d, want 4 after newline", model.InputBox.Height)
	}
	if model.InputBox.TextArea.Line() != 1 {
		t.Fatalf("cursor line = %d, want 1 after newline", model.InputBox.TextArea.Line())
	}
	rows := strings.Split(ansi.Strip(model.InputBox.View()), "\n")
	if len(rows) < 2 || !strings.Contains(rows[1], "hello") {
		t.Fatalf("first visible type row should retain the previous line, got view:\n%s", strings.Join(rows, "\n"))
	}
}

func TestBasicStatePromptFooterUsesSubmissionIdentity(t *testing.T) {
	if got := ansi.Strip(NewBasicStateModel().footerBarView(100)); !strings.Contains(got, "-") {
		t.Fatalf("startup footer bar missing fallback identity: %q", got)
	}

	model := NewBasicStateModelFromGlobalState(GlobalState{
		ModelID: "main-model", ProviderName: "main-provider",
	})
	model.resize(100, 30)
	if got := strings.TrimSpace(ansi.Strip(model.footerBarView(100))); got != "main-model" {
		t.Fatalf("initial footer bar does not use submission model identity: %q", got)
	}
	if got := ansi.Strip(model.InputBox.View()); strings.Contains(got, "main-model · main-provider") {
		t.Fatalf("compact InputBox should not duplicate model/provider footer: %q", got)
	}

	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind:       agent.EventKindModelState,
		ModelState: &agent.ModelState{ModelID: "updated-model", ProviderName: "updated-provider"},
	}})
	model = updated.(BasicStateModel)
	if model.InputBox.Model != "updated-model" || model.InputBox.Provider != "updated-provider" {
		t.Fatalf("model/provider update did not sync InputBox identity: model=%q provider=%q", model.InputBox.Model, model.InputBox.Provider)
	}
	if got := strings.TrimSpace(ansi.Strip(model.footerBarView(100))); got != "updated-model" {
		t.Fatalf("compact footer bar did not refresh model: %q", got)
	}
}

func TestBasicStateModelMonitorsAndSwitchesSubagentTabsWithoutMixingTranscripts(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	primary := model.Conversation
	primary.AppendUserMessage("primary transcript", "", "")
	model.Agent = nil // ctrl+b should navigate tabs rather than detach a foreground subagent.

	updated, activityCommand := model.Update(agentEventMsg{event: &agent.Event{
		Kind:       agent.EventKindSubagent,
		SubagentID: "child-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "child-1", ParentID: "parent-1", Name: "researcher",
			ProviderName: "provider-child", ModelID: "model-child", Status: agent.SubagentStatusRunning,
		},
	}})
	model = updated.(BasicStateModel)
	if len(model.Subagents) != 1 {
		t.Fatalf("subagent tabs = %d, want one", len(model.Subagents))
	}
	child := model.Subagents[0]
	if child.Name != "researcher" || child.ParentID != "parent-1" || !child.Receiving {
		t.Fatalf("subagent lifecycle state = %+v", child)
	}
	if activityCommand == nil {
		t.Fatal("running subagent did not schedule an activity tick")
	}
	updated, nextActivityCommand := model.Update(activityTickMsg(time.Now()))
	model = updated.(BasicStateModel)
	if nextActivityCommand == nil {
		t.Fatal("activity tick stopped while the subagent was still receiving")
	}
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseStreamingReasoning
	model.LatestToken = "primary token"
	primaryTurn := model.TurnState

	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn",
		Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "child response",
	}})
	model = updated.(BasicStateModel)
	if got := primary.Transcript.Snapshot().Items; len(got) != 1 || got[0].Text != "primary transcript" {
		t.Fatalf("primary transcript received subagent content: %+v", got)
	}
	if got := child.Conversation.Transcript.Snapshot().Items; len(got) != 1 || got[0].Text != "child response" {
		t.Fatalf("subagent transcript = %+v, want child response only", got)
	}
	if model.TurnState != primaryTurn {
		t.Fatalf("child turn changed primary TurnState: got=%+v want=%+v", model.TurnState, primaryTurn)
	}
	if model.LatestToken != "child response" {
		t.Fatalf("foreground child token did not forward to primary LatestToken: got=%q want=%q", model.LatestToken, "child response")
	}

	// Ctrl+N on Primary enters unified Focus Mode viewing the subagent (hiding InputBox & Sidebar).
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+N to subagent returned %T, want FullScreenOutputStateModel (Focus Mode)", updated)
	}
	if fs.ActiveTabID != child.ID || fs.OutputBox.Conversation != child.Conversation {
		t.Fatalf("next tab = %q, conversation bound to child: %t", fs.ActiveTabID, fs.OutputBox.Conversation == child.Conversation)
	}
	view := ansi.Strip(fs.View())
	if !strings.Contains(view, "Subagent: researcher [running") || strings.Contains(view, "STATUS / API") {
		t.Fatalf("subagent Focus Mode bar missing or sidebar leaked: %q", view)
	}

	updated, _ = fs.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn",
		Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: " continued",
	}})
	fs = updated.(FullScreenOutputStateModel)
	if !strings.Contains(fs.OutputBox.Content, "child response") || !strings.Contains(fs.OutputBox.Content, "continued") {
		t.Fatalf("active subagent transcript not refreshed: %q", fs.OutputBox.Content)
	}

	// Esc exits Focus Mode back to Primary BasicStateModel.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.ActiveTabID != "" || model.OutputBox.Conversation != primary {
		t.Fatalf("Esc from subagent Focus Mode did not return to primary: active=%q primary-bound=%t", model.ActiveTabID, model.OutputBox.Conversation == primary)
	}
	if strings.Contains(model.OutputBox.Content, "child response") || !strings.Contains(model.OutputBox.Content, "primary transcript") {
		t.Fatalf("primary output mixed in child transcript: %q", model.OutputBox.Content)
	}
	// Ctrl+A opens background drawer in Main UI (mouse is retired in Main UI),
	// and pressing Enter on the first subagent row enters Focus Mode.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	model = updated.(BasicStateModel)
	if !model.BackgroundDrawerOpen {
		t.Fatalf("Ctrl+A did not open background drawer")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs, ok = updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("drawer Enter returned %T, want FullScreenOutputStateModel (Focus Mode)", updated)
	}
	if fs.ActiveTabID != child.ID || fs.OutputBox.Conversation != child.Conversation {
		t.Fatalf("drawer Enter did not select subagent: active=%q", fs.ActiveTabID)
	}
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent,
		Subagent: &agent.SubagentEvent{
			SubagentID: child.ID, Name: child.Name, Status: agent.SubagentStatusWaitingForSubagent,
		},
	}})
	model = updated.(BasicStateModel)
	if !child.Receiving || child.TurnPhase != agent.TurnPhaseWaitingForSubagent {
		t.Fatalf("waiting subagent state = receiving:%t phase:%q", child.Receiving, child.TurnPhase)
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent,
		Subagent: &agent.SubagentEvent{
			SubagentID: child.ID, Name: child.Name, Status: agent.SubagentStatusSucceeded,
		},
	}})
	model = updated.(BasicStateModel)
	if child.Receiving || child.TurnPhase != agent.TurnPhaseCompleted {
		t.Fatalf("successful subagent terminal state = receiving:%t phase:%q", child.Receiving, child.TurnPhase)
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent,
		Subagent: &agent.SubagentEvent{
			SubagentID: "child-2", Name: "reviewer", Status: agent.SubagentStatusFailed,
			Result: &agent.SubagentResult{Error: "provider failed"},
		},
	}})
	model = updated.(BasicStateModel)
	if len(model.Subagents) != 2 || model.Subagents[1].Error != "provider failed" || model.Subagents[1].TurnPhase != agent.TurnPhaseFailed {
		t.Fatalf("failed subagent state = %+v", model.Subagents)
	}
	if model.SubagentSummary() != "1 done · 1 failed" {
		t.Fatalf("terminal subagent summary = %q", model.SubagentSummary())
	}
}

func TestSubagentTabStreamsStampedGenerationAndToolCallsWithoutErrors(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)

	events := []*agent.Event{
		{Kind: agent.EventKindSubagent, SubagentID: "child-1", Subagent: &agent.SubagentEvent{SubagentID: "child-1", Name: "worker", Status: agent.SubagentStatusRunning}},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-uuid-1", GenerationState: agent.GenerationStateStarted},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-uuid-1", Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "checking "},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-uuid-1", Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: "files"},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-uuid-1", Type: agent.EventTypeToolCallRequest, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read", Arguments: `{"path":"main.go"}`, Intent: "Read main.go", State: agent.ToolCallStateStarted}},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-uuid-1", Type: agent.EventTypeToolCallResponse, ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read", Result: "ok", State: agent.ToolCallStateSucceeded}},
		{Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn-1", GenerationID: "gen-uuid-1", GenerationState: agent.GenerationStateSucceeded},
	}
	for _, ev := range events {
		updated, _ = model.Update(agentEventMsg{event: ev})
		model = updated.(BasicStateModel)
	}
	if len(model.Subagents) != 1 {
		t.Fatalf("subagents = %d, want 1", len(model.Subagents))
	}
	items := model.Subagents[0].Conversation.Transcript.Snapshot().Items
	for _, item := range items {
		if strings.Contains(item.Text, "[Error:") {
			t.Fatalf("unexpected error item in subagent transcript: %+v", items)
		}
	}
	if len(items) != 2 || items[0].Text != "checking files" || items[1].Kind != transcript.KindToolInvocation || items[1].State != transcript.StateSucceeded {
		t.Fatalf("subagent items = %+v, want assistant text + succeeded tool", items)
	}
}

func TestGlobalStateExecutorSwitchFiltersSubagentTabsAndSummary(t *testing.T) {
	state := GlobalState{
		Conversation:  component.NewConversationModel(),
		ExecutorID:    "executor-b",
		ExecutorLabel: "beta",
		ActiveTabID:   "child-b",
		Subagents: []*SubagentTabState{
			{ID: "child-a", ExecutorID: "executor-a", Status: agent.SubagentStatusSucceeded},
			{ID: "child-b", ExecutorID: "executor-b", Status: agent.SubagentStatusFailed},
		},
	}
	if got := state.SubagentSummary(); got != "1 failed" {
		t.Fatalf("executor-b summary = %q, want 1 failed", got)
	}

	effect := state.Update(agentEventMsg{event: &agent.Event{
		Kind:          agent.EventKindExecutorState,
		ExecutorState: &agent.ExecutorState{ID: "executor-a", Label: "alpha"},
	}})
	if state.ExecutorID != "executor-a" || state.ExecutorLabel != "alpha" {
		t.Fatalf("executor state = %q (%q), want executor-a (alpha)", state.ExecutorID, state.ExecutorLabel)
	}
	if state.ActiveTabID != "" || !effect.RefreshConversation {
		t.Fatalf("detached active tab state = %q, refresh=%t; want primary tab and refresh", state.ActiveTabID, effect.RefreshConversation)
	}
	visible := state.VisibleSubagents()
	if len(visible) != 1 || visible[0].ID != "child-a" {
		t.Fatalf("visible executor-a tabs = %+v, want child-a", visible)
	}
	if got := state.SubagentSummary(); got != "1 done" {
		t.Fatalf("executor-a summary = %q, want 1 done", got)
	}
	if !state.SelectTab("child-a") {
		t.Fatal("could not select visible executor-a tab")
	}
	if state.SelectTab("child-b") {
		t.Fatal("selected a detached executor-b tab")
	}
	if !state.CycleTab(1) || state.ActiveTabID != "" {
		t.Fatalf("first cycle with one visible subagent = %q, want primary tab", state.ActiveTabID)
	}
	if !state.CycleTab(1) || state.ActiveTabID != "child-a" {
		t.Fatalf("second cycle with one visible subagent = %q, want child-a", state.ActiveTabID)
	}

	state.Update(agentEventMsg{event: &agent.Event{
		Kind:          agent.EventKindExecutorState,
		ExecutorState: &agent.ExecutorState{ID: "executor-b", Label: "beta"},
	}})
	if got := state.SubagentSummary(); got != "1 failed" {
		t.Fatalf("executor-b summary = %q, want 1 failed", got)
	}
	if visible := state.VisibleSubagents(); len(visible) != 1 || visible[0].ID != "child-b" {
		t.Fatalf("visible executor-b tabs = %+v, want child-b", visible)
	}
}

func TestGlobalStateSubagentEventCapturesExecutorID(t *testing.T) {
	state := GlobalState{ExecutorID: "executor-active"}
	state.Update(agentEventMsg{event: &agent.Event{
		Kind:     agent.EventKindSubagent,
		Subagent: &agent.SubagentEvent{SubagentID: "child", ExecutorID: "executor-origin", Status: agent.SubagentStatusSucceeded},
	}})
	if got := state.Subagents[0].ExecutorID; got != "executor-origin" {
		t.Fatalf("subagent executor ID = %q, want executor-origin", got)
	}
	state.Update(agentEventMsg{event: &agent.Event{
		Kind:     agent.EventKindSubagent,
		Subagent: &agent.SubagentEvent{SubagentID: "child-local", Status: agent.SubagentStatusSucceeded},
	}})
	if got := state.Subagents[1].ExecutorID; got != "executor-active" {
		t.Fatalf("subagent fallback executor ID = %q, want executor-active", got)
	}
}

func TestBasicStateModelExecutorSwitchDetachesAndReattachesIdleSubagentTabs(t *testing.T) {
	model := NewBasicStateModel()
	model.Agent = NewSimAgentClient(SimAgentConfig{})
	model.ExecutorID, model.ExecutorLabel = "executor-a", "alpha"
	model.Subagents = []*SubagentTabState{{ID: "child-a", Name: "researcher", ExecutorID: "executor-a", Status: agent.SubagentStatusSucceeded}}
	model.ActiveTabID = "child-a"
	model.ExecutorsPopupVisible = true
	updated, switchCmd := model.Update(component.ExecutorsPopupSelectLocalMsg{})
	model = updated.(BasicStateModel)
	for _, msg := range collectBatchMsgs(switchCmd) {
		updated, _ = model.Update(msg)
		model = updated.(BasicStateModel)
	}
	if model.ExecutorID != "local" || model.ActiveTabID != "" || len(model.VisibleSubagents()) != 0 || model.SubagentSummary() != "-" {
		t.Fatalf("subagent tab remained visible after switching away: executor=%q active=%q visible=%d summary=%q", model.ExecutorID, model.ActiveTabID, len(model.VisibleSubagents()), model.SubagentSummary())
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind:          agent.EventKindExecutorState,
		ExecutorState: &agent.ExecutorState{ID: "executor-a", Label: "alpha"},
	}})
	model = updated.(BasicStateModel)
	if len(model.VisibleSubagents()) != 1 || model.SubagentSummary() != "1 done" || model.SelectTab("child-a") != true {
		t.Fatalf("subagent tab did not reattach after switching back: visible=%d summary=%q", len(model.VisibleSubagents()), model.SubagentSummary())
	}
}

func TestBasicStateModelIgnoresClicksOutsideVisibleTabBar(t *testing.T) {
	model := NewBasicStateModel()
	model.MouseMode = true
	model.OutputBox.SetSize(20, 10)
	model.Subagents = []*SubagentTabState{
		{ID: "child-1", Name: "one"},
		{ID: "child-2", Name: "two"},
	}
	updated, _ := model.Update(tea.MouseMsg{X: 30, Y: 0, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.ActiveTabID != "" {
		t.Fatalf("click outside visible tab bar selected hidden tab %q", model.ActiveTabID)
	}
}

func TestGlobalStateTracksSubagentWakeupTurn(t *testing.T) {
	state := GlobalState{
		Conversation: component.NewConversationModel(),
		TurnState:    TurnState{CancelRequested: true},
	}
	const turnID = "subagent-wakeup-turn"
	const notice = "[Subagent child-1 completed (succeeded)]"
	effect := state.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: turnID, Type: agent.EventTypeOperation,
		Phase: agent.TurnPhaseConnecting, Content: notice,
	}})
	if !effect.Handled || !state.Receiving || state.ActiveTurnID != turnID || state.CancelRequested {
		t.Fatalf("wakeup start state = receiving:%t turn:%q cancel:%t; want receiving, tracked turn, and cleared cancellation", state.Receiving, state.ActiveTurnID, state.CancelRequested)
	}
	items := state.Conversation.Transcript.Snapshot().Items
	if len(items) != 1 || items[0].Text != notice {
		t.Fatalf("wakeup transcript items = %+v, want visible notice %q", items, notice)
	}

	state.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: turnID, Type: agent.EventTypeText,
		Phase: agent.TurnPhaseCompleted, End: true,
	}})
	if state.Receiving || state.ActiveTurnID != "" {
		t.Fatalf("wakeup completion state = receiving:%t turn:%q; want idle", state.Receiving, state.ActiveTurnID)
	}
}

func TestGlobalStateSurvivesAlternateViewDuringStreaming(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.InitialMessage = "startup prompt"
	model.GlobalState.Initialized = true
	model.GlobalState.ViewWidth = 100
	model.GlobalState.ViewHeight = 30
	model.SetInput("unsent draft")
	model.PromptHistory = []db.PromptHistory{{ID: 7, Content: "previous prompt"}}
	model.PromptHistoryVersion = 3
	model.PromptHistoryIndex = 0
	model.PromptHistoryDraft = "local navigation draft"
	model.StopConfirmationUntil = time.Now().Add(time.Minute)
	model.MouseMode = true
	model.ProviderName = "provider-a"
	model.ModelID = "model-a"
	model.Receiving = true
	model.ActiveTurnID = "turn-1"
	model.TurnPhase = agent.TurnPhaseStreamingText
	if err := model.Conversation.AppendUserMessageForTurn("user-1", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.Conversation.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted}); err != nil {
		t.Fatal(err)
	}

	initCommands := model.GlobalState.InitCommands()
	if client.subscribed != 1 || len(initCommands) != 2 {
		t.Fatalf("session initialization = subscriptions:%d commands:%d; want one subscription and stream/startup commands", client.subscribed, len(initCommands))
	}
	if message, ok := initCommands[1]().(initialPromptMsg); !ok || message.content != "startup prompt" {
		t.Fatalf("initial prompt command = %#v", initCommands[1]())
	}
	if commands := model.GlobalState.InitCommands(); len(commands) != 0 {
		t.Fatalf("repeated initialization returned %d session commands", len(commands))
	}

	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeText,
		Phase: agent.TurnPhaseStreamingText, Content: "first ",
	}})
	model = updated.(BasicStateModel)
	alternate := alternateTestState{GlobalState: model.GlobalState}
	updatedAlternate, _ := alternate.Update(agentEventMsg{event: &agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeText,
		Phase: agent.TurnPhaseStreamingText, Content: "second",
	}})
	alternate = updatedAlternate.(alternateTestState)
	updatedAlternate, _ = alternate.Update(promptHistoryRecordMsg{prompt: db.PromptHistory{ID: 8, Content: "new prompt"}})
	alternate = updatedAlternate.(alternateTestState)
	updatedAlternate, _ = alternate.Update(promptHistoryLoadMsg{
		prompts: []db.PromptHistory{{ID: 6, Content: "late prompt"}},
		version: 2,
	})
	alternate = updatedAlternate.(alternateTestState)
	if alternate.HandledMessages != 3 || !alternate.Receiving || alternate.ActiveTurnID != "turn-1" {
		t.Fatalf("alternate view did not preserve and process active turn: %+v", alternate.TurnState)
	}
	if !alternate.runtime.activityTickScheduled {
		t.Fatal("active turn lost its shared activity tick while another view was active")
	}

	returnedModel, entryCommand := alternate.Update(returnToBasicTestMsg{})
	returned, ok := returnedModel.(BasicStateModel)
	if !ok || entryCommand == nil {
		t.Fatalf("view entry = %T command:%t; want BasicStateModel and local focus command", returnedModel, entryCommand != nil)
	}
	if returned.PromptHistoryIndex != -1 || returned.PromptHistoryDraft != "" || !returned.StopConfirmationUntil.IsZero() || returned.Focus != FocusInputBox {
		t.Fatal("view entry retained local navigation, stop confirmation, or focus")
	}
	if returned.View() == "Starting..." || returned.View() == "" {
		t.Fatal("view entry required Init or a fresh window-size message")
	}
	if !returned.Initialized || returned.ViewWidth != 100 || returned.ViewHeight != 30 {
		t.Fatalf("window state was not restored: initialized=%t dimensions=%dx%d", returned.Initialized, returned.ViewWidth, returned.ViewHeight)
	}
	if returned.InputBox.Value() != "unsent draft" || returned.PromptDraft != "unsent draft" {
		t.Fatalf("prompt draft was not restored: widget=%q shared=%q", returned.InputBox.Value(), returned.PromptDraft)
	}
	if len(returned.PromptHistory) != 3 || returned.PromptHistoryVersion != 4 {
		t.Fatalf("prompt history was not restored: %+v", returned.PromptHistoryState)
	}
	for _, id := range []uint{6, 7, 8} {
		found := false
		for _, prompt := range returned.PromptHistory {
			found = found || prompt.ID == id
		}
		if !found {
			t.Fatalf("late prompt history load lost ID %d: %+v", id, returned.PromptHistory)
		}
	}
	if returned.Agent != client || !returned.MouseMode || returned.ProviderName != "provider-a" || returned.ModelID != "model-a" {
		t.Fatalf("session dependencies or identity were not restored: agent=%t mouse=%t provider=%q model=%q", returned.Agent == client, returned.MouseMode, returned.ProviderName, returned.ModelID)
	}
	items := returned.Conversation.Transcript.Snapshot().Items
	if len(items) != 2 || items[1].Text != "first second" || !strings.Contains(returned.OutputBox.Content, "first second") {
		t.Fatalf("conversation did not survive view replacement: items=%+v output=%q", items, returned.OutputBox.Content)
	}
	if client.subscribed != 1 {
		t.Fatalf("view reconstruction created another agent subscription: %d", client.subscribed)
	}
	returned.GlobalState.Close()
	if client.canceled != 1 {
		t.Fatalf("session cleanup canceled subscription %d times", client.canceled)
	}
}

func TestAlternateViewTerminalOutcomes(t *testing.T) {
	tests := []struct {
		name   string
		msg    tea.Msg
		phase  agent.TurnPhase
		status string
		detail string
	}{
		{"completion", agentEventMsg{event: &agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseCompleted, End: true}}, agent.TurnPhaseCompleted, "Ready", "-"},
		{"send failure", agentSendResultMsg{turnID: "turn-1", err: errors.New("send failed")}, agent.TurnPhaseFailed, "Failed", "Request could not be sent"},
		{"channel closure", agentEventMsg{err: errors.New("agent event stream closed")}, agent.TurnPhaseFailed, "Failed", "Agent event channel failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := NewBasicStateModel()
			model.Receiving = true
			model.ActiveTurnID = "turn-1"
			model.CancelRequested = true
			model.TurnPhase = agent.TurnPhaseStreamingText
			if err := model.Conversation.AppendUserMessageForTurn("user-1", "turn-1", "question", "", ""); err != nil {
				t.Fatal(err)
			}
			alternate := alternateTestState{GlobalState: model.GlobalState}
			updated, _ := alternate.Update(test.msg)
			alternate = updated.(alternateTestState)
			if alternate.Receiving || alternate.ActiveTurnID != "" || alternate.CancelRequested || alternate.TurnPhase != test.phase {
				t.Fatalf("hidden terminal outcome = %+v", alternate.TurnState)
			}
			if alternate.ensureActivityTick() != nil {
				t.Fatal("ended turn scheduled another activity tick")
			}
			updated, command := alternate.Update(activityTickMsg(time.Now()))
			alternate = updated.(alternateTestState)
			if command != nil || alternate.runtime.activityTickScheduled {
				t.Fatal("late activity tick restarted an ended turn")
			}
			updated, _ = alternate.Update(returnToBasicTestMsg{})
			returned := updated.(BasicStateModel)
			if returned.StatusText != test.status || returned.APIStatusText != test.detail {
				t.Fatalf("returned status = %q / %q", returned.StatusText, returned.APIStatusText)
			}
			items := returned.Conversation.Transcript.Snapshot().Items
			if test.phase == agent.TurnPhaseFailed && (len(items) != 2 || items[1].State != transcript.StateFailed) {
				t.Fatalf("hidden failure was not rendered: %+v", items)
			}
		})
	}
}

func TestAlternateViewToolAssemblyAndSessionUpdates(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	model.ActiveTurnID = "turn-1"
	if err := model.Conversation.AppendUserMessageForTurn("user-1", "turn-1", "question", "", ""); err != nil {
		t.Fatal(err)
	}
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Phase: agent.TurnPhaseExecutingTool,
		GenerationState: agent.GenerationStateStarted,
		ToolCall:        &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", State: agent.ToolCallStateStarted},
	}})
	model = updated.(BasicStateModel)
	alternate := alternateTestState{GlobalState: model.GlobalState}
	if alternate.ensureActivityTick() != nil {
		t.Fatal("view transition scheduled a duplicate tick")
	}
	updated, _ = alternate.Update(agentEventMsg{event: &agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Phase: agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read_file", State: agent.ToolCallStateSucceeded, Result: "file contents"},
	}})
	alternate = updated.(alternateTestState)
	updated, mouseCommand := alternate.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	alternate = updated.(alternateTestState)
	if mouseCommand != nil || !alternate.MouseMode {
		t.Fatalf("Ctrl+E in alternate/main state should toggle MouseMode setting without enabling main-UI mouse tracking: mouseMode=%t cmd=%v", alternate.MouseMode, mouseCommand != nil)
	}
	updated, _ = alternate.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindModelState, ModelState: &agent.ModelState{ProviderName: "provider-b", ModelID: "model-b"},
	}})
	alternate = updated.(alternateTestState)
	updated, _ = alternate.Update(tea.WindowSizeMsg{Width: 90, Height: 25})
	alternate = updated.(alternateTestState)
	updated, tickCommand := alternate.Update(activityTickMsg(time.Now()))
	alternate = updated.(alternateTestState)
	if tickCommand == nil || alternate.ensureActivityTick() != nil {
		t.Fatal("hidden activity tick did not schedule exactly one successor")
	}
	updated, _ = alternate.Update(returnToBasicTestMsg{})
	returned := updated.(BasicStateModel)
	items := returned.Conversation.Transcript.Snapshot().Items
	if len(items) != 2 || items[1].Kind != transcript.KindToolInvocation || items[1].State != transcript.StateSucceeded || !strings.Contains(returned.OutputBox.Content, "read_file") {
		t.Fatalf("tool outcome lost correlation on return: %+v", items)
	}
	if !returned.MouseMode || returned.ProviderName != "provider-b" || returned.ModelID != "model-b" || returned.ViewWidth != 90 || returned.ViewHeight != 25 {
		t.Fatalf("hidden session updates were not restored: %+v", returned.GlobalState)
	}
}

func TestCancellationIntentSurvivesAlternateViewUntilActiveTurnEnds(t *testing.T) {
	for _, key := range []tea.KeyMsg{{Type: tea.KeyCtrlC}, {Type: tea.KeyEsc}} {
		name := key.String()
		t.Run(name, func(t *testing.T) {
			client := &testAgentClient{}
			model := NewBasicStateModel()
			model.Agent = client
			model.Receiving = true
			model.ActiveTurnID = "turn-1"
			model.TurnPhase = agent.TurnPhaseStreamingText
			if err := model.Conversation.AppendUserMessageForTurn("user-1", "turn-1", "question", "", ""); err != nil {
				t.Fatal(err)
			}
			if key.Type == tea.KeyEsc {
				model.StopConfirmationUntil = time.Now().Add(time.Minute)
			}
			updated, _ := model.Update(key)
			model = updated.(BasicStateModel)
			if !model.CancelRequested || client.terminated != 1 || model.StatusText != "Canceling" {
				t.Fatalf("cancellation intent = %t terminated=%d status=%q", model.CancelRequested, client.terminated, model.StatusText)
			}
			updated, _ = model.Update(agentEventMsg{event: &agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseStreamingText, Content: "still streaming"}})
			model = updated.(BasicStateModel)
			if !model.CancelRequested || model.StatusText != "Canceling" {
				t.Fatalf("active intermediate event overwrote cancellation: %+v", model.TurnState)
			}

			alternate := alternateTestState{GlobalState: model.GlobalState}
			updated, _ = alternate.Update(activityTickMsg(time.Now()))
			alternate = updated.(alternateTestState)
			updated, _ = alternate.Update(agentEventMsg{event: &agent.Event{TurnID: "other-turn", Phase: agent.TurnPhaseCompleted, End: true}})
			alternate = updated.(alternateTestState)
			if !alternate.Receiving || !alternate.CancelRequested {
				t.Fatal("unrelated terminal event cleared active cancellation intent")
			}
			returned, _ := alternate.Update(returnToBasicTestMsg{})
			model = returned.(BasicStateModel)
			if model.StatusText != "Canceling" || model.APIStatusText != "Stopping current response" {
				t.Fatalf("canceling state did not survive view return: %q / %q", model.StatusText, model.APIStatusText)
			}

			updated, _ = model.Update(agentEventMsg{event: &agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseCanceled, End: true}})
			model = updated.(BasicStateModel)
			if model.CancelRequested || model.Receiving || model.StatusText != "Canceled" {
				t.Fatalf("terminal event did not clear cancellation: %+v", model.TurnState)
			}
		})
	}
}

func TestStartupPromptIsSubmittedOnceAfterBusyTurnInAlternateView(t *testing.T) {
	client := &testAgentClient{}
	database := newTestPromptDatabase(t)
	model := NewBasicStateModel("startup prompt")
	model.Data = database
	model.InitialMessage = "startup prompt"
	model.SetInput("unrelated draft")
	model.Receiving = true
	model.ActiveTurnID = "busy-turn"
	if err := model.Conversation.AppendUserMessageForTurn("user-busy", "busy-turn", "current question", "", ""); err != nil {
		t.Fatal(err)
	}
	initCommands := model.GlobalState.InitCommands()
	var startupMsg initialPromptMsg
	for _, initCommand := range initCommands {
		if msg, ok := initCommand().(initialPromptMsg); ok {
			startupMsg = msg
			break
		}
	}
	if startupMsg.content == "" {
		t.Fatal("initialization did not return a startup message")
	}
	model.Agent = client
	alternate := alternateTestState{GlobalState: model.GlobalState}
	updated, command := alternate.Update(startupMsg)
	alternate = updated.(alternateTestState)
	if command != nil || len(client.requests) != 0 || !alternate.runtime.hasPendingInitialMessage {
		t.Fatal("busy session should retain startup input without submitting it")
	}

	closedEvents := make(chan *agent.Event)
	close(closedEvents)
	alternate.runtime.activityTickScheduled = true
	updated, command = alternate.Update(agentEventMsg{events: closedEvents, event: &agent.Event{
		TurnID: "busy-turn", Phase: agent.TurnPhaseCompleted, End: true,
	}})
	alternate = updated.(alternateTestState)
	if command == nil || !alternate.Receiving || alternate.ActiveTurnID == "busy-turn" || !alternate.runtime.initialMessageConsumed || alternate.runtime.hasPendingInitialMessage {
		t.Fatalf("startup should start a new turn when the active turn ends: command=%t receiving=%t consumed=%t pending=%t active=%q", command != nil, alternate.Receiving, alternate.runtime.initialMessageConsumed, alternate.runtime.hasPendingInitialMessage, alternate.ActiveTurnID)
	}
	batch, ok := command().(tea.BatchMsg)
	if !ok {
		t.Fatalf("turn completion command = %T, want batch", command())
	}
	var sendResult agentSendResultMsg
	commands := []tea.Cmd(batch)
	for len(commands) > 0 {
		batchCommand := commands[0]
		commands = commands[1:]
		if batchCommand == nil {
			continue
		}
		result := batchCommand()
		if nested, ok := result.(tea.BatchMsg); ok {
			commands = append(commands, nested...)
			continue
		}
		if result, ok := result.(agentSendResultMsg); ok {
			sendResult = result
			continue
		}
		if _, ok := result.(promptHistoryRecordMsg); ok {
			updated, _ = alternate.Update(result)
			alternate = updated.(alternateTestState)
		}
	}
	if sendResult.err != nil || len(client.requests) != 1 || client.requests[0].Content != "startup prompt" {
		t.Fatalf("startup request = %#v result=%+v", client.requests, sendResult)
	}
	items := alternate.Conversation.Transcript.Snapshot().Items
	if len(items) < 2 || items[len(items)-1].Text != "startup prompt" {
		t.Fatalf("startup prompt was not added to the shared conversation: %+v", items)
	}
	if len(alternate.PromptHistory) != 1 || alternate.PromptHistory[0].Content != "startup prompt" {
		t.Fatalf("startup prompt was not merged into history: %+v", alternate.PromptHistory)
	}
	stored, err := database.ListPrompts()
	if err != nil || len(stored) != 1 || stored[0].Content != "startup prompt" {
		t.Fatalf("startup prompt was not persisted: prompts=%+v err=%v", stored, err)
	}
	if alternate.PromptDraft != "unrelated draft" {
		t.Fatalf("startup submission discarded the unrelated draft: %q", alternate.PromptDraft)
	}
	updated, duplicateCommand := alternate.Update(startupMsg)
	alternate = updated.(alternateTestState)
	if duplicateCommand != nil || len(client.requests) != 1 {
		t.Fatal("duplicate startup delivery submitted a second request")
	}
	returned, _ := alternate.Update(returnToBasicTestMsg{})
	model = returned.(BasicStateModel)
	if model.InputBox.Value() != "unrelated draft" || model.PromptDraft != "unrelated draft" {
		t.Fatalf("view return did not preserve unrelated draft: widget=%q shared=%q", model.InputBox.Value(), model.PromptDraft)
	}
}

func TestStartupPromptErrorsAreVisibleAndNotRetried(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
		agent   AgentClient
	}{
		{name: "invalid input", content: "/unknown"},
		{name: "missing agent", content: "startup prompt"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := NewBasicStateModel()
			model.Agent = test.agent
			alternate := alternateTestState{GlobalState: model.GlobalState}
			updated, _ := alternate.Update(initialPromptMsg{content: test.content})
			alternate = updated.(alternateTestState)
			if !alternate.runtime.initialMessageConsumed || alternate.runtime.hasPendingInitialMessage {
				t.Fatal("invalid startup was not consumed after reporting its error")
			}
			items := alternate.Conversation.Transcript.Snapshot().Items
			if len(items) == 0 || items[len(items)-1].State != transcript.StateFailed {
				t.Fatalf("startup error was not recorded in shared conversation: %+v", items)
			}
			updated, command := alternate.Update(initialPromptMsg{content: test.content})
			alternate = updated.(alternateTestState)
			if command != nil || alternate.Conversation.Transcript.Snapshot().Items[len(items)-1].ID != items[len(items)-1].ID {
				t.Fatal("repeated startup delivery was not ignored")
			}
		})
	}
}

func TestStartupSendFailureIsVisibleAndNotRetried(t *testing.T) {
	client := &testAgentClient{sendErr: errors.New("send failed")}
	model := NewBasicStateModel()
	model.Agent = client
	alternate := alternateTestState{GlobalState: model.GlobalState}
	updated, command := alternate.Update(initialPromptMsg{content: "startup prompt"})
	alternate = updated.(alternateTestState)
	if command == nil {
		t.Fatal("startup should return a request command")
	}
	result, ok := command().(agentSendResultMsg)
	if !ok || result.err == nil {
		t.Fatalf("startup send result = %#v", result)
	}
	updated, _ = alternate.Update(result)
	alternate = updated.(alternateTestState)
	if alternate.Receiving || !alternate.runtime.initialMessageConsumed || alternate.runtime.hasPendingInitialMessage {
		t.Fatal("failed startup send should remain consumed and close its turn")
	}
	items := alternate.Conversation.Transcript.Snapshot().Items
	if len(items) < 2 || items[len(items)-1].State != transcript.StateFailed || !strings.Contains(items[len(items)-1].Text, "send failed") {
		t.Fatalf("startup send failure was not visible: %+v", items)
	}
	updated, duplicateCommand := alternate.Update(initialPromptMsg{content: "startup prompt"})
	alternate = updated.(alternateTestState)
	if duplicateCommand != nil || len(client.requests) != 1 {
		t.Fatal("failed startup request was automatically retried")
	}
}

func TestBasicStateModelPgUpPgDnScrollOutputWhileKeepingInputFocus(t *testing.T) {
	model := NewBasicStateModel()
	model.OutputBox.SetSize(40, 5)
	model.OutputBox.AppendEvent(&agent.Event{
		Type:    agent.EventTypeText,
		Content: strings.Repeat("line\n", 20),
	})
	bottomOffset := model.OutputBox.Viewport.YOffset
	if bottomOffset == 0 {
		t.Fatal("test output did not overflow viewport")
	}

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatal("Tab should keep focus in the input")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	model = updated.(BasicStateModel)
	if model.OutputBox.Viewport.YOffset >= bottomOffset || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("PgUp did not scroll output while preserving input focus: offset=%d focus=%v inputFocused=%t", model.OutputBox.Viewport.YOffset, model.Focus, model.InputBox.Focused)
	}
	model.OutputBox.Viewport.SetYOffset(0)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	model = updated.(BasicStateModel)
	if model.OutputBox.Viewport.YOffset <= 0 || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("PgDn did not scroll down while preserving input focus: offset=%d focus=%v inputFocused=%t", model.OutputBox.Viewport.YOffset, model.Focus, model.InputBox.Focused)
	}

	model.InputBox.SetValue("draft")
	model.InputBox.CursorToInputStart()
	model.PromptHistory = []db.PromptHistory{{ID: 1, Content: "previous"}}
	offset := model.OutputBox.Viewport.YOffset
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "previous" || model.OutputBox.Viewport.YOffset != offset {
		t.Fatalf("Up did not navigate input history independently: input=%q offset=%d", model.InputBox.Value(), model.OutputBox.Viewport.YOffset)
	}
	model.InputBox.CursorToLineEnd()
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "draft" || model.OutputBox.Viewport.YOffset != offset {
		t.Fatalf("Down did not return input history draft independently: input=%q offset=%d", model.InputBox.Value(), model.OutputBox.Viewport.YOffset)
	}
}

func TestBasicStateModelCtrlETogglesMouseModeAndEnterStillSubmits(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.InputBox.SetValue("draft")
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "/" || model.InputBox.PaletteMatchCount() == 0 || model.Focus != FocusInputBox {
		t.Fatalf("Ctrl+P did not open command palette: value=%q matches=%d focus=%v", model.InputBox.Value(), model.InputBox.PaletteMatchCount(), model.Focus)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteMatchCount() != 0 || model.InputBox.Value() != "draft" || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("Esc did not dismiss palette and restore draft/focus: value=%q matches=%d focus=%v focused=%t", model.InputBox.Value(), model.InputBox.PaletteMatchCount(), model.Focus, model.InputBox.Focused)
	}
	// Ctrl+E toggles MouseMode setting for Focus Mode WITHOUT enabling terminal mouse tracking in Main UI.
	updated, enableCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	model = updated.(BasicStateModel)
	if !model.MouseMode || enableCmd != nil {
		t.Fatalf("Ctrl+E in Main UI should toggle MouseMode without enabling mouse tracking: mode=%t cmd=%v", model.MouseMode, enableCmd)
	}
	if model.InputBox.Value() != "draft" {
		t.Fatalf("toggle changed prompt draft to %q", model.InputBox.Value())
	}
	// Entering Focus Mode with MouseMode=true emits EnableMouseAllMotion; exiting emits DisableMouse.
	updated, enterCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs, ok := updated.(FullScreenOutputStateModel)
	if !ok || enterCmd == nil {
		t.Fatalf("Ctrl+F with MouseMode=true did not enter Focus Mode with mouse command: %T cmd=%v", updated, enterCmd)
	}
	updated, exitCmd := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model, ok = updated.(BasicStateModel)
	if !ok || exitCmd == nil {
		t.Fatalf("Esc from Focus Mode did not return to BasicStateModel with DisableMouse: %T cmd=%v", updated, exitCmd)
	}
	updated, disableCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	model = updated.(BasicStateModel)
	if model.MouseMode || disableCmd != nil {
		t.Fatalf("Ctrl+E did not disable mouse mode cleanly: mode=%t cmd=%v", model.MouseMode, disableCmd)
	}
	updated, submitCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submitCmd == nil {
		t.Fatal("Enter stopped submitting after mouse-mode toggle")
	}
	if submitted, ok := submitCmd().(component.InputSubmitMsg); !ok || submitted.Value != "draft" {
		t.Fatalf("Enter result = %#v; want draft submission", submitCmd())
	}
}

func TestBasicStateModelCtrlPOpensSettingsAndPersistsAcrossInstances(t *testing.T) {
	database := newTestPromptDatabase(t)
	instance1 := NewBasicStateModelWithData(database)
	instance1.Agent = &commandListingTestClient{testAgentClient: &testAgentClient{}, commands: paletteTestCommands()}
	updated, _ := instance1.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	instance1 = updated.(BasicStateModel)
	updated, _ = instance1.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	instance1 = updated.(BasicStateModel)
	for i := 0; i < 5; i++ {
		updated, _ = instance1.Update(tea.KeyMsg{Type: tea.KeyDown})
		instance1 = updated.(BasicStateModel)
	}
	updated, submitCommand := instance1.Update(tea.KeyMsg{Type: tea.KeyEnter})
	instance1 = updated.(BasicStateModel)
	if submitCommand == nil {
		t.Fatal("selecting settings did not return a submit command")
	}
	updated, loadCommand := instance1.Update(submitCommand())
	instance1 = updated.(BasicStateModel)
	if !instance1.SettingsPaletteVisible || instance1.Focus != FocusSettingsPalette || loadCommand == nil {
		t.Fatalf("selecting settings did not open and load settings: visible=%t focus=%v cmd=%t", instance1.SettingsPaletteVisible, instance1.Focus, loadCommand != nil)
	}
	loadMsg, ok := loadCommand().(tuiSettingsLoadMsg)
	if !ok {
		t.Fatalf("settings load command message = %T", loadCommand())
	}
	updated, _ = instance1.Update(loadMsg)
	instance1 = updated.(BasicStateModel)
	if instance1.InputBox.Value() != "" {
		t.Fatalf("settings selection should preserve the initially empty draft, got %q", instance1.InputBox.Value())
	}
	if view := ansi.Strip(instance1.View()); !strings.HasSuffix(strings.TrimRight(view, " "), "-") {
		t.Fatalf("settings overlay did not preserve the underlying compact footer view: %q", view)
	}

	wantValues := map[string]string{
		component.SettingKeyEnterMode:       "Enter newline (Ctrl+S submits)",
		component.SettingKeyReasoningOutput: "Collapsed",
	}
	for _, key := range []string{component.SettingKeyEnterMode, component.SettingKeyReasoningOutput} {
		updated, saveCommand := instance1.Update(component.SettingsPaletteToggleMsg{Key: key})
		instance1 = updated.(BasicStateModel)
		if saveCommand == nil {
			t.Fatalf("toggle %q did not schedule persistence", key)
		}
		saveMsg, ok := saveCommand().(tuiSettingSaveMsg)
		if !ok {
			t.Fatalf("toggle %q save command message = %T", key, saveMsg)
		}
		if saveMsg.err != nil {
			t.Fatalf("save setting %q: %v", key, saveMsg.err)
		}
		updated, _ = instance1.Update(saveMsg)
		instance1 = updated.(BasicStateModel)
		if got := settingsPaletteValue(instance1.SettingsPalette.Items, key); got != wantValues[key] {
			t.Fatalf("palette value for %q = %q, want %q", key, got, wantValues[key])
		}
	}
	if !instance1.OutputBox.ReasoningCollapsed {
		t.Fatalf("reasoningCollapsed not applied to first instance")
	}
	for _, setting := range []struct {
		key   string
		value string
	}{
		{component.SettingKeyTokenPeek, "Off"},
		{component.SettingKeyMouseMode, "On"},
	} {
		updated, saveCommand := instance1.Update(component.SettingsPaletteToggleMsg{Key: setting.key})
		instance1 = updated.(BasicStateModel)
		for _, command := range commandList(t, saveCommand) {
			if saveMsg, ok := command().(tuiSettingSaveMsg); ok {
				if saveMsg.err != nil {
					t.Fatalf("save setting %q: %v", setting.key, saveMsg.err)
				}
				updated, _ = instance1.Update(saveMsg)
				instance1 = updated.(BasicStateModel)
			}
		}
		if got := settingsPaletteValue(instance1.SettingsPalette.Items, setting.key); got != setting.value {
			t.Fatalf("palette value for %q = %q, want %q", setting.key, got, setting.value)
		}
	}
	updated, ctrlECmd := instance1.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	instance1 = updated.(BasicStateModel)
	for _, command := range commandList(t, ctrlECmd) {
		if saveMsg, ok := command().(tuiSettingSaveMsg); ok {
			if saveMsg.err != nil {
				t.Fatalf("Ctrl+E save: %v", saveMsg.err)
			}
			updated, _ = instance1.Update(saveMsg)
			instance1 = updated.(BasicStateModel)
		}
	}
	settings, err := database.GetTUISettings()
	if err != nil {
		t.Fatal(err)
	}
	if settings[component.SettingKeyEnterMode] != "newline" || settings[component.SettingKeyReasoningOutput] != "collapsed" || settings[component.SettingKeyTokenPeek] != "false" || settings[component.SettingKeyMouseMode] != "false" {
		t.Fatalf("persisted settings = %#v", settings)
	}

	instance2 := NewBasicStateModelWithData(database)
	var loaded bool
	for _, command := range instance2.GlobalState.InitCommands() {
		if msg, ok := command().(tuiSettingsLoadMsg); ok {
			var loadMouseCmd tea.Cmd
			updated, loadMouseCmd = instance2.Update(msg)
			instance2 = updated.(BasicStateModel)
			if loadMouseCmd != nil {
				t.Fatalf("loading persisted settings in Main UI should not emit mouse tracking command")
			}
			loaded = true
			break
		}
	}
	if !loaded {
		t.Fatal("InitCommands did not load persisted TUI settings")
	}
	if instance2.InputBox.EnterKeyMode != component.EnterKeyModeNewline || !instance2.ReasoningCollapsed || instance2.TokenPeekVisible || instance2.MouseMode {
		t.Fatalf("second instance did not load settings: enter=%q collapsed=%t tokenPeek=%t mouse=%t", instance2.InputBox.EnterKeyMode, instance2.ReasoningCollapsed, instance2.TokenPeekVisible, instance2.MouseMode)
	}
}

func settingsPaletteValue(items []component.SettingsPaletteItem, key string) string {
	for _, item := range items {
		if item.Key == key {
			return item.Value
		}
	}
	return ""
}

func commandList(t *testing.T, command tea.Cmd) tea.BatchMsg {
	t.Helper()
	if command == nil {
		t.Fatal("expected command")
	}
	message := command()
	if batch, ok := message.(tea.BatchMsg); ok {
		return batch
	}
	return tea.BatchMsg{func() tea.Msg { return message }}
}

func TestBasicStateModelIgnoresMouseEventsInMainUI(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.MouseMode = true
	model.OutputBox.AppendUserMessage(strings.Repeat("scroll line\n", 40), "", "")
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "thinking"})
	beforeOffset := model.OutputBox.Viewport.YOffset

	// Mouse clicks, wheel, and motion are ignored in Main UI (MouseMode applies only to Focus Mode).
	for _, msg := range []tea.MouseMsg{
		{X: 4, Y: 3, Action: tea.MouseActionMotion},
		{X: 4, Y: 3, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft},
		{X: 4, Y: 3, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp},
	} {
		updated, cmd := model.Update(msg)
		model = updated.(BasicStateModel)
		if cmd != nil {
			t.Fatalf("Main UI mouse event %+v returned unexpected cmd", msg)
		}
	}
	if model.OutputBox.Hovered || model.OutputBox.Viewport.YOffset != beforeOffset || model.Focus != FocusInputBox {
		t.Fatalf("Main UI mouse events mutated state: hovered=%v offset=%d (want %d) focus=%v", model.OutputBox.Hovered, model.OutputBox.Viewport.YOffset, beforeOffset, model.Focus)
	}
}

func TestBasicStateModelSubmitAndEndEvent(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.InputBox.SetValue("  hello agent  ")

	updated, submitCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if submitCmd == nil {
		t.Fatal("expected Enter to emit a submit message")
	}
	submitMsg, ok := submitCmd().(component.InputSubmitMsg)
	if !ok {
		t.Fatal("expected Enter command to return InputSubmitMsg")
	}
	updated, sendCmd := model.Update(submitMsg)
	model = updated.(BasicStateModel)
	if sendCmd == nil {
		t.Fatal("expected a command to send the request")
	}
	if _, ok := sendCmd().(agentSendResultMsg); !ok {
		t.Fatal("expected the request command to return agentSendResultMsg")
	}
	if len(client.requests) != 1 || client.requests[0].Content != "  hello agent  " {
		t.Fatalf("expected submitted request, got %#v", client.requests)
	}
	if client.requests[0].TurnID == "" {
		t.Fatal("submitted request must carry the transcript turn ID")
	}
	items := model.OutputBox.Transcript.Snapshot().Items
	if len(items) != 1 || string(items[0].TurnID) != client.requests[0].TurnID || items[0].Text != "  hello agent  " {
		t.Fatalf("submitted prompt and request turn do not correlate: request=%+v items=%+v", client.requests[0], items)
	}
	if model.InputBox.Value() != "" || !model.Receiving {
		t.Fatal("accepted submission should clear input and mark generation active")
	}

	eventStream := make(chan *agent.Event)
	updated, receiveCmd := model.Update(agentEventMsg{events: eventStream, event: &agent.Event{
		Type:    agent.EventTypeText,
		Content: "done",
		End:     true,
	}})
	model = updated.(BasicStateModel)
	if model.Receiving || model.StatusText != "Ready" {
		t.Fatal("End event should clear the active generation state")
	}
	if receiveCmd == nil {
		t.Fatal("expected the event handler to keep receiving agent events")
	}
	if !strings.Contains(model.OutputBox.Content, "done") {
		t.Fatalf("expected agent event in output, got %q", model.OutputBox.Content)
	}
}

func TestCtrlOIsRetiredInMainUI(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.OutputBox.AppendUserMessage("existing transcript", "", "")

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox || model.OutputBox.Focused {
		t.Fatalf("retired Ctrl+O should keep focus in InputBox: focus=%v outputFocused=%v", model.Focus, model.OutputBox.Focused)
	}
}

func TestBasicStateModelCompactCommandRoutesWithoutChangingTurnState(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	model.ActiveTurnID = "active-turn"
	model.OutputBox.AppendUserMessage("previous prompt", "", "")
	priorItems := model.OutputBox.Transcript.Snapshot().Items
	updated, cmd := model.Update(component.InputSubmitMsg{Value: " /compact "})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected compact command request")
	}
	result, ok := cmd().(agentSendResultMsg)
	if !ok || result.err != nil {
		t.Fatalf("compact command send result = %#v", result)
	}
	if len(client.requests) != 1 || client.requests[0].Kind != agent.RequestKindCommand || client.requests[0].Command.Name != agent.CommandCompact {
		t.Fatalf("compact command sent wrong request: %#v", client.requests)
	}
	if !model.Receiving || model.ActiveTurnID != "active-turn" || model.InputBox.Value() != "" {
		t.Fatalf("command changed active turn state: receiving=%t turn=%q input=%q", model.Receiving, model.ActiveTurnID, model.InputBox.Value())
	}
	if !reflect.DeepEqual(model.OutputBox.Transcript.Snapshot().Items, priorItems) {
		t.Fatal("command payload was added to the conversation transcript")
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{Status: agent.CommandStatusRejected, Code: "busy", Message: "busy"}}})
	model = updated.(BasicStateModel)
	if !model.Receiving || model.ActiveTurnID != "active-turn" {
		t.Fatalf("busy command result changed active state: receiving=%t turn=%q", model.Receiving, model.ActiveTurnID)
	}
	if !strings.Contains(model.OutputBox.Content, "busy") {
		t.Fatalf("busy command should be surfaced as a notice: %q", model.OutputBox.Content)
	}
}

func TestAcceptedCompactCommandStartsItsOwnUITurn(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	updated, sendCmd := model.Update(component.InputSubmitMsg{Value: "/compact"})
	model = updated.(BasicStateModel)
	sendCmd()
	if len(client.requests) != 1 || client.requests[0].ID == "" {
		t.Fatal("compact command must carry a correlation ID")
	}
	requestID := client.requests[0].ID
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: requestID, Name: agent.CommandCompact, Status: agent.CommandStatusAccepted, Message: "compaction started",
		},
	}})
	model = updated.(BasicStateModel)
	if !model.Receiving || model.ActiveTurnID != requestID || !model.statusActive || model.TurnPhase != agent.TurnPhaseCompacting {
		t.Fatalf("accepted compaction did not start a UI operation turn: receiving=%t turn=%q active=%t phase=%q", model.Receiving, model.ActiveTurnID, model.statusActive, model.TurnPhase)
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: requestID, Phase: agent.TurnPhaseCompacted, End: true,
	}})
	model = updated.(BasicStateModel)
	if model.Receiving || model.ActiveTurnID != "" || model.statusActive {
		t.Fatal("compaction terminal event did not close its UI operation turn")
	}
}

func TestStandaloneCompactFlushNoticeClosesSyntheticTranscriptTurn(t *testing.T) {
	model := NewBasicStateModel()
	model.Conversation = component.NewConversationModel()
	model.handleCommandEvent(&agent.CommandEvent{
		Name: agent.CommandCompactFlush, Status: agent.CommandStatusSucceeded,
		Message: "model context size cache flushed",
	})
	snapshot := model.Conversation.Transcript.Snapshot()
	if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != transcript.StateSucceeded {
		t.Fatalf("standalone command notice left an open synthetic turn: %+v", snapshot.Turns)
	}
}

func TestAcceptedCompactCommandClearsPriorCancellationIntent(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	model.ActiveTurnID = "active-turn"
	model.CancelRequested = true
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: "compact-turn", Name: agent.CommandCompact, Status: agent.CommandStatusAccepted,
		},
	}})
	model = updated.(BasicStateModel)
	if !model.Receiving || model.ActiveTurnID != "compact-turn" || model.CancelRequested || model.StatusText == "Canceling" {
		t.Fatalf("accepted compaction retained prior cancellation state: %+v", model.TurnState)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	model = updated.(BasicStateModel)
	if !model.CancelRequested || client.terminated != 1 {
		t.Fatalf("compaction turn could not be canceled: %+v terminated=%d", model.TurnState, client.terminated)
	}
}

func TestBasicStateModelCompactingPhaseStatus(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseCompacting
	model.TurnDetail = string(session.CompactionStagePriorContext)
	model.updateTurnStatus(time.Now())
	if model.StatusText != "Compacting prior context" {
		t.Fatalf("prior phase status = %q", model.StatusText)
	}
	model.TurnDetail = string(session.CompactionStageRecentWork)
	model.updateTurnStatus(time.Now())
	if model.StatusText != "Compacting recent work" {
		t.Fatalf("recent phase status = %q", model.StatusText)
	}
}

func TestBasicStateModelCtrlCInterruptsOrQuits(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd != nil {
		t.Fatalf("active Ctrl+C should not quit, got command %v", cmd)
	}
	if client.terminated != 1 {
		t.Fatalf("expected one generation interrupt, got %d", client.terminated)
	}
	if _, ok := updated.(BasicStateModel); !ok {
		t.Fatalf("expected BasicStateModel, got %T", updated)
	}

	model.Receiving = false
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	model = updated.(BasicStateModel)
	if cmd == nil || !model.quitConfirmActive(model.now()) {
		t.Fatal("first idle Ctrl+C should arm quit confirmation")
	}
	if got := ansi.Strip(model.footerBarView(80)); !strings.Contains(got, "Press Ctrl+C again to exit") {
		t.Fatalf("footer during quit confirm = %q, want Press Ctrl+C again to exit", got)
	}
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatal("second idle Ctrl+C should return a quit command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", cmd())
	}
}

func TestBasicStateModelEscapeRequiresConfirmationToInterrupt(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd != nil || client.terminated != 0 {
		t.Fatal("first Escape should only request cancellation confirmation")
	}
	if model.StopConfirmationUntil.IsZero() || model.StatusText != "Press again to stop the current response" {
		t.Fatalf("first Escape should show confirmation, got deadline %v and status %q", model.StopConfirmationUntil, model.StatusText)
	}

	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd != nil || client.terminated != 1 {
		t.Fatal("second Escape within the window should interrupt the response")
	}
	if !model.StopConfirmationUntil.IsZero() || model.StatusText != "Canceling" {
		t.Fatalf("confirmed cancellation state = deadline %v, status %q", model.StopConfirmationUntil, model.StatusText)
	}
}

func TestBasicStateModelEscapeConfirmationExpires(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	model.StopConfirmationUntil = time.Now().Add(-time.Second)

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if client.terminated != 0 || model.StopConfirmationUntil.Before(time.Now()) {
		t.Fatal("expired confirmation should require another Escape")
	}
}

func TestBasicStateModelReceiveErrorClearsGeneration(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	model.StatusText = "Generating"

	updated, _ := model.Update(agentEventMsg{err: errors.New("agent stopped")})
	model = updated.(BasicStateModel)
	if model.Receiving || model.StatusText != "Failed" {
		t.Fatal("receive error should clear the active generation state as a failure")
	}
	if !strings.Contains(model.OutputBox.Content, "agent stopped") {
		t.Fatalf("expected receive error in output, got %q", model.OutputBox.Content)
	}
}

func TestTurnPhaseStatusAndInactivityTick(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	model.LastActivity = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	model.TurnPhase = agent.TurnPhaseStreamingText
	model.updateTurnStatus(model.LastActivity.Add(2 * time.Second))
	if model.StatusText != "Streaming" || model.APIStatusText != "Active · 2s" {
		t.Fatalf("stream status = %q / %q", model.StatusText, model.APIStatusText)
	}
	updated, tick := model.Update(activityTickMsg(model.LastActivity.Add(17 * time.Second)))
	model = updated.(BasicStateModel)
	if tick == nil || model.APIStatusText != "Active · 17s" {
		t.Fatalf("tick did not refresh elapsed activity: %q", model.APIStatusText)
	}
	model.TurnPhase = agent.TurnPhaseNoRecentActivity
	model.updateTurnStatus(model.LastActivity.Add(18 * time.Second))
	if !strings.Contains(model.StatusText, "No activity") || model.APIStatusText != "No activity observed" {
		t.Fatalf("idle status = %q / %q", model.StatusText, model.APIStatusText)
	}
}

func TestEnsureActivityTickArmsActivityAndSpinnerClocks(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	if model.GlobalState.ensureActivityTick() == nil {
		t.Fatal("receiving turn scheduled no turn clock")
	}
	if !model.runtime.activityTickScheduled || !model.runtime.spinnerTickScheduled {
		t.Fatalf("turn clocks: activity=%t spinner=%t; want both armed", model.runtime.activityTickScheduled, model.runtime.spinnerTickScheduled)
	}
	if model.GlobalState.ensureActivityTick() != nil {
		t.Fatal("pending turn clocks scheduled a duplicate")
	}
}

func TestSpinnerTickAnimatesSpinnersOnItsOwnFastClock(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	model.TurnPhase = agent.TurnPhaseStreamingText
	model.syncViewedTab(time.Now())
	if !model.statusActive {
		t.Fatal("receiving turn did not activate the status bar spinner")
	}
	before := model.activeStatusBarView(80)

	updated, activityTick := model.Update(activityTickMsg(time.Now()))
	model = updated.(BasicStateModel)
	if model.activeStatusBarView(80) != before {
		t.Fatal("the 1 Hz activity tick should not advance spinner frames")
	}
	if activityTick == nil || !model.runtime.activityTickScheduled {
		t.Fatal("activity tick lost its successor")
	}

	updated, tick := model.Update(spinnerTickMsg(time.Now()))
	model = updated.(BasicStateModel)
	if tick == nil || !model.runtime.spinnerTickScheduled {
		t.Fatalf("spinner tick did not schedule its successor: cmd=%t", tick != nil)
	}
	if model.activeStatusBarView(80) == before {
		t.Fatal("spinner tick did not advance the status bar spinner frame")
	}

	model.Receiving = false
	model.TurnPhase = agent.TurnPhaseCompleted
	updated, _ = model.Update(spinnerTickMsg(time.Now()))
	model = updated.(BasicStateModel)
	if model.runtime.spinnerTickScheduled {
		t.Fatal("late spinner tick restarted the clock after the turn ended")
	}
}

func TestTurnPhaseStatusMapping(t *testing.T) {
	tests := []struct {
		phase     agent.TurnPhase
		detail    string
		status    string
		apiStatus string
	}{
		{agent.TurnPhaseConnecting, "", "Connecting", "Active · 0s"},
		{agent.TurnPhaseSendingRequest, "prompt (12 KB)", "Sending prompt (12 KB)", "Active · 0s"},
		{agent.TurnPhaseEvaluatingContext, "12k tok", "Evaluating context", "12k tok · 0s"},
		{agent.TurnPhaseStreamingText, "", "Streaming", "Active · 0s"},
		{agent.TurnPhaseStreamingReasoning, "", "Streaming", "Active · 0s"},
		{agent.TurnPhaseStreamingToolCall, "", "Receiving tool call", "Active · 0s"},
		{agent.TurnPhaseStreamingToolCall, "write_file", "Preparing write_file", "Active · 0s"},
		{agent.TurnPhaseExecutingTool, "read_file", "Running read_file", "Active · 0s"},
		{agent.TurnPhaseWaitingForModel, "", "Waiting for model", "Active · 0s"},
		{agent.TurnPhaseCheckingProvider, "", "Waiting for model", "Checking provider · 0s"},
		{agent.TurnPhaseProviderReachable, "", "Waiting for model", "Provider reachable · 0s"},
		{agent.TurnPhaseProviderUnavailable, "", "Waiting for model", "Provider unavailable · 0s"},
		{agent.TurnPhaseCompleted, "", "Ready", "-"},
		{agent.TurnPhaseCanceled, "", "Canceled", "-"},
		{agent.TurnPhaseFailed, "", "Failed", "Request failed"},
	}
	for _, test := range tests {
		model := NewBasicStateModel()
		model.Receiving = true
		model.TurnPhase = test.phase
		model.TurnDetail = test.detail
		model.LastActivity = time.Now()
		model.updateTurnStatus(model.LastActivity)
		if model.StatusText != test.status || model.APIStatusText != test.apiStatus {
			t.Errorf("phase %s: got %q / %q, want %q / %q", test.phase, model.StatusText, model.APIStatusText, test.status, test.apiStatus)
		}
	}
}

func TestProviderPingDiagnosticDoesNotUnlockTurnAndStreamingRecoversStatus(t *testing.T) {
	model := NewBasicStateModel()
	model.Agent = &testAgentClient{}
	model.Receiving = true
	model.LastActivity = time.Now().Add(-20 * time.Second)
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Phase:      agent.TurnPhaseProviderUnavailable,
		Detail:     "connection refused",
		OccurredAt: time.Now(),
	}})
	model = updated.(BasicStateModel)
	if !model.Receiving || !strings.HasPrefix(model.APIStatusText, "Provider unavailable · ") {
		t.Fatalf("ping diagnostic ended turn or was hidden: receiving=%t api=%q", model.Receiving, model.APIStatusText)
	}
	updated, cmd := model.Update(component.InputSubmitMsg{Value: "/models"})
	model = updated.(BasicStateModel)
	if cmd == nil || model.ModelSelectorVisible || !model.Receiving {
		t.Fatal("model command should route while preserving the active turn")
	}
	if _, ok := cmd().(agentSendResultMsg); !ok {
		t.Fatal("model command should send a typed request")
	}
	streamAt := time.Now()
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Phase:      agent.TurnPhaseStreamingText,
		OccurredAt: streamAt,
		Content:    "response",
	}})
	model = updated.(BasicStateModel)
	if model.StatusText != "Streaming" || model.APIStatusText != "Active · 0s" || model.LastActivity.Before(streamAt) {
		t.Fatalf("streaming did not recover status: %q / %q", model.StatusText, model.APIStatusText)
	}
}

func TestStreamingEventsUpdateTokenPeekIncludingToolArguments(t *testing.T) {
	model := NewBasicStateModel()
	model.Receiving = true
	streamedAt := time.Now()
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Phase:      agent.TurnPhaseStreamingText,
		Content:    "first",
		OccurredAt: streamedAt,
	}})
	model = updated.(BasicStateModel)
	if !model.statusActive || !strings.Contains(ansi.Strip(model.activeStatusBarView(100)), "first") {
		t.Fatalf("streaming event did not activate status bar or update peek: %q", ansi.Strip(model.activeStatusBarView(100)))
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Phase:      agent.TurnPhaseStreamingToolCall,
		Content:    "hidden arguments",
		OccurredAt: streamedAt.Add(time.Second),
	}})
	model = updated.(BasicStateModel)
	if !strings.Contains(ansi.Strip(model.activeStatusBarView(100)), "hidden arguments") {
		t.Fatalf("tool arguments did not update status bar peek: %q", ansi.Strip(model.activeStatusBarView(100)))
	}
	// Turning TokenPeekVisible off hides the token peek from the Active Status Bar.
	model.TokenPeekVisible = false
	if strings.Contains(ansi.Strip(model.activeStatusBarView(100)), "hidden arguments") {
		t.Fatalf("status bar should hide token peek when TokenPeekVisible=false: %q", ansi.Strip(model.activeStatusBarView(100)))
	}
	updated, _ = model.Update(activityTickMsg(streamedAt.Add(2 * time.Second)))
	model = updated.(BasicStateModel)
	if !model.statusActive {
		t.Fatal("activity tick should keep status bar spinner active during a turn")
	}
}

func TestTurnFailureAndCancellationHaveDistinctTerminalStatuses(t *testing.T) {
	for _, test := range []struct {
		phase agent.TurnPhase
		want  string
	}{
		{agent.TurnPhaseFailed, "Failed"},
		{agent.TurnPhaseCanceled, "Canceled"},
	} {
		model := NewBasicStateModel()
		model.Receiving = true
		updated, _ := model.Update(agentEventMsg{event: &agent.Event{Phase: test.phase, End: true}})
		model = updated.(BasicStateModel)
		if model.Receiving || model.StatusText != test.want {
			t.Errorf("phase %s produced receiving=%t status=%q", test.phase, model.Receiving, model.StatusText)
		}
	}
}

func TestBasicStateModelRoutesModelCommandToAgent(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	updated, cmd := model.Update(component.InputSubmitMsg{Value: "  /models  "})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected /models to return a command request")
	}
	result, ok := cmd().(agentSendResultMsg)
	if !ok || result.err != nil {
		t.Fatalf("model command send result = %#v", result)
	}
	if len(client.requests) != 1 || client.requests[0].Kind != agent.RequestKindCommand || client.requests[0].Command.Name != agent.CommandModel {
		t.Fatalf("/models was not routed as an agent command: %#v", client.requests)
	}
	if model.ModelSelectorVisible || model.InputBox.Value() != "" {
		t.Fatal("TUI should wait for an agent selection event without showing local model data")
	}
	items := model.OutputBox.Transcript.Snapshot().Items
	if len(items) != 1 || items[0].Kind != transcript.KindNotice || !items[0].Stateful || items[0].State != transcript.StateRunning || !strings.Contains(items[0].Text, "Fetching models") {
		t.Fatalf("expected only a running fetching-models notice, got %#v", items)
	}
}

func TestBasicStateModelModelFetchNoticeClosesOnResolution(t *testing.T) {
	for _, tc := range []struct {
		name      string
		event     *agent.Event
		wantError string // expected "[Error: ...]" line; empty means none
		wantEmpty bool   // transcript should be empty after resolution
	}{
		{
			name:  "selection popup opens",
			event: &agent.Event{Kind: agent.EventKindSelection, Selection: &agent.SelectionRequest{Name: agent.CommandModel, CommandID: "request-1", Title: "Select model", Options: []agent.SelectionOption{{ID: "opaque-option", Label: "model-a", Description: "Provider A"}}}},
		},
		{
			name:  "model change starts",
			event: &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Message: "model change started"}},
		},
		{
			name:      "selection canceled",
			event:     &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{Name: agent.CommandModel, Status: agent.CommandStatusCanceled, Message: "model selection canceled"}},
			wantEmpty: true,
		},
		{
			name:      "discovery fails",
			event:     &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{Name: agent.CommandModel, Status: agent.CommandStatusFailed, Code: "no_models", Message: "no models are available"}},
			wantError: "[Error: no models are available]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &testAgentClient{}
			model := NewBasicStateModel()
			model.Agent = client
			updated, _ := model.Update(component.InputSubmitMsg{Value: "/models"})
			model = updated.(BasicStateModel)

			// While the fetch is pending, the fetching line is visible.
			if notice, ok := findStatefulNotice(model); !ok || notice.State != transcript.StateRunning || !strings.Contains(notice.Text, "Fetching models") {
				t.Fatalf("expected a running fetching-models notice, got %+v", notice)
			}

			updated, _ = model.Update(agentEventMsg{event: tc.event})
			model = updated.(BasicStateModel)

			// Resolution: the fetch line leaves no trace of its own.
			for _, item := range model.OutputBox.Transcript.Snapshot().Items {
				if item.Kind == transcript.KindNotice && strings.Contains(item.Text, "Fetching models") {
					t.Fatalf("fetching-models notice survived resolution: %#v", model.OutputBox.Transcript.Snapshot().Items)
				}
			}
			if tc.wantEmpty {
				if items := model.OutputBox.Transcript.Snapshot().Items; len(items) != 0 {
					t.Fatalf("resolution left transcript items: %#v", items)
				}
				return
			}
			foundError := false
			for _, item := range model.OutputBox.Transcript.Snapshot().Items {
				if item.Kind != transcript.KindNotice || item.State != transcript.StateFailed {
					continue
				}
				foundError = true
				if tc.wantError == "" {
					t.Fatalf("unexpected error line %q", item.Text)
				}
				if item.Text != tc.wantError {
					t.Fatalf("error line = %q, want %q", item.Text, tc.wantError)
				}
			}
			if tc.wantError != "" && !foundError {
				t.Fatalf("expected error line %q, items: %#v", tc.wantError, model.OutputBox.Transcript.Snapshot().Items)
			}
		})
	}
}

func findStatefulNotice(model BasicStateModel) (transcript.Item, bool) {
	for _, item := range model.OutputBox.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindNotice && item.Stateful {
			return item, true
		}
	}
	return transcript.Item{}, false
}

func TestBasicStateModelAgentSelectionCanceledLeavesNoLine(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	updated, _ := model.Update(component.InputSubmitMsg{Value: "/agents"})
	model = updated.(BasicStateModel)

	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
		Name: agent.CommandAgents, Status: agent.CommandStatusCanceled, Message: "agent selection canceled",
	}}})
	model = updated.(BasicStateModel)

	if items := model.OutputBox.Transcript.Snapshot().Items; len(items) != 0 {
		t.Fatalf("canceled agent selection left transcript items: %#v", items)
	}
}

func TestBasicStateModelSelectionReturnsContinuationResult(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	continuation := json.RawMessage(`{"version":1,"command":"models","correlation":"request-1","state":{}}`)
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
		Name: agent.CommandModel, Status: agent.CommandStatusAccepted, Code: "selection_required", Message: "choose a model",
	}}})
	model = updated.(BasicStateModel)
	if len(model.OutputBox.Transcript.Snapshot().Items) != 0 {
		t.Fatal("model-selection acknowledgement was projected into the conversation transcript")
	}
	selection := &agent.SelectionRequest{
		Name: agent.CommandModel, CommandID: "request-1", Title: "Select model",
		Description:  "diagnostic details",
		Options:      []agent.SelectionOption{{ID: "opaque-option", Label: "model-a", Description: "Provider A"}},
		Continuation: continuation, Cancellable: true,
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: selection}})
	model = updated.(BasicStateModel)
	if !model.ModelSelectorVisible || model.Selection == nil || model.ModelSelector.Title != "Select model" || model.ModelSelector.Description != "diagnostic details" {
		t.Fatal("selection event should display the generic selector")
	}
	updated, cmd := model.Update(component.ModelSelectorSelectedMsg{OptionID: "opaque-option"})
	model = updated.(BasicStateModel)
	if cmd == nil || model.ModelSelectorVisible || model.Selection != nil {
		t.Fatal("selection should close the selector and return the result")
	}
	result := cmd()
	batch, ok := result.(tea.BatchMsg)
	if ok {
		for _, command := range batch {
			if command != nil {
				command()
			}
		}
	} else if result != nil {
		t.Fatalf("selection command returned %T, expected batched commands", result)
	}
	if len(client.requests) != 1 {
		t.Fatalf("expected one selection continuation request, got %#v", client.requests)
	}
	request := client.requests[0]
	if request.Kind != agent.RequestKindCommand || request.ID != "request-1" || request.Command.Name != agent.CommandModel || request.Command.Result.OptionID != "opaque-option" {
		t.Fatalf("selection result was not correlated and typed: %#v", request)
	}
	if !reflect.DeepEqual(request.Command.Continuation, continuation) {
		t.Fatalf("selection continuation changed: got %s want %s", request.Command.Continuation, continuation)
	}
}

func TestBasicStateModelModelSelectorOverlaysExistingUI(t *testing.T) {
	model := NewBasicStateModel("draft prompt text")
	model.OutputBox.AppendUserMessage("existing transcript message", "", "")
	model.ModelID = "gpt-4o"
	model.ProviderName = "OpenAI"
	model.syncPromptIdentity()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	model = updated.(BasicStateModel)

	selection := &agent.SelectionRequest{
		Name:      agent.CommandModel,
		CommandID: "overlay-1",
		Title:     "Select model",
		Options: []agent.SelectionOption{
			{ID: "1", Label: "claude-sonnet-4", Description: "Anthropic"},
			{ID: "2", Label: "gpt-4o", Description: "OpenAI", Selected: true},
		},
		Cancellable: true,
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: selection}})
	model = updated.(BasicStateModel)

	view := ansi.Strip(model.View())
	if !strings.Contains(ansi.Strip(model.OutputBox.Content), "existing transcript message") {
		t.Fatalf("expected existing transcript message preserved in OutputBox for Focus Mode")
	}
	for _, expected := range []string{
		"Select model",
		"claude-sonnet-4",
		"gpt-4o *",
		"Anthropic",
		"OpenAI",
		"draft prompt text",
		"gpt-4o",
	} {
		if !strings.Contains(view, expected) {
			t.Errorf("expected overlaid view to contain %q, got:\n%s", expected, view)
		}
	}
}

func TestBasicStateModelOpenModelSelectorSortsModelsByProviderAndModelName(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 28})
	model = updated.(BasicStateModel)

	modelSelection := &agent.SelectionRequest{
		Name:      agent.CommandModel,
		CommandID: "sort-models",
		Title:     "Select model",
		Options: []agent.SelectionOption{
			{ID: "z2", Label: "z-model", Description: "Zeta"},
			{ID: "a2", Label: "beta-model", Description: "Alpha"},
			{ID: "z1", Label: "a-model", Description: "Zeta"},
			{ID: "a1", Label: "alpha-model", Description: "Alpha"},
		},
		Cancellable: true,
	}
	model.openModelSelector(modelSelection)

	gotIDs := make([]string, 0, len(model.ModelSelector.Options))
	for _, opt := range model.ModelSelector.Options {
		gotIDs = append(gotIDs, opt.ID)
	}
	wantIDs := []string{"a1", "a2", "z1", "z2"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("/models options order = %v, want %v", gotIDs, wantIDs)
	}

	// Non-/models selections (e.g. /agents) must preserve their incoming order.
	agentSelection := &agent.SelectionRequest{
		Name:      agent.CommandAgents,
		CommandID: "agents-order",
		Title:     "Select agent",
		Options: []agent.SelectionOption{
			{ID: "default", Label: "default", Description: "Built-in"},
			{ID: "alpha", Label: "alpha", Description: "Alpha agent"},
		},
		Cancellable: true,
	}
	model.openModelSelector(agentSelection)
	gotAgentIDs := []string{model.ModelSelector.Options[0].ID, model.ModelSelector.Options[1].ID}
	wantAgentIDs := []string{"default", "alpha"}
	if !reflect.DeepEqual(gotAgentIDs, wantAgentIDs) {
		t.Fatalf("/agents options order = %v, want %v", gotAgentIDs, wantAgentIDs)
	}
}

func TestBasicStateModelSelectionCancelReturnsTypedResult(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Selection = &agent.SelectionRequest{Name: agent.CommandModel, CommandID: "request-2", Continuation: json.RawMessage(`{"version":1,"command":"models","correlation":"request-2"}`)}
	model.ModelSelectorVisible = true
	model.Focus = FocusModelSelector
	updated, cmd := model.Update(component.ModelSelectorCanceledMsg{})
	model = updated.(BasicStateModel)
	if cmd == nil || len(client.requests) != 0 {
		t.Fatal("cancel should be sent through the returned command")
	}
	result := cmd()
	if batch, ok := result.(tea.BatchMsg); ok {
		for _, command := range batch {
			if command != nil {
				command()
			}
		}
	}
	if len(client.requests) != 1 || !client.requests[0].Command.Result.Cancelled || client.requests[0].Command.Result.OptionID != "" {
		t.Fatalf("cancel did not return a typed cancellation result: %#v", client.requests)
	}
}

func TestPickerEscCancelsSelectionWithoutStoppingActiveTurn(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	model.ActiveTurnID = "active-turn"
	model.Selection = &agent.SelectionRequest{
		Name: agent.CommandModel, CommandID: "picker-1",
		Continuation: json.RawMessage(`{"version":1,"command":"models","correlation":"picker-1"}`),
		Cancellable:  true,
	}
	model.ModelSelectorVisible = true
	model.Focus = FocusModelSelector
	model.ModelSelector = component.NewModelSelectorModel([]agent.SelectionOption{{ID: "one", Label: "One"}})
	updated, cancelPicker := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cancelPicker == nil {
		t.Fatal("Esc should cancel the visible picker")
	}
	canceled, ok := cancelPicker().(component.ModelSelectorCanceledMsg)
	if !ok {
		t.Fatalf("Esc returned %T, want picker cancellation", cancelPicker())
	}
	updated, sendResult := model.Update(canceled)
	model = updated.(BasicStateModel)
	if sendResult == nil || !model.Receiving || model.ActiveTurnID != "active-turn" {
		t.Fatal("picker cancellation changed active-turn state")
	}
	result := sendResult()
	if batch, ok := result.(tea.BatchMsg); ok {
		for _, command := range batch {
			if command != nil {
				command()
			}
		}
	}
	if len(client.requests) != 1 || !client.requests[0].Command.Result.Cancelled {
		t.Fatalf("picker cancellation was not returned to the agent: %#v", client.requests)
	}
}

func TestBasicStateModelRoutesCommandsWhileReceiving(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "  /models  "})
	model = updated.(BasicStateModel)
	if cmd == nil || len(client.requests) != 0 {
		t.Fatal("/models should be accepted asynchronously while receiving")
	}
	cmd()
	if len(client.requests) != 1 || !model.Receiving || model.ModelSelectorVisible {
		t.Fatal("/models request changed the active turn or opened a local selector")
	}
	updated, promptCmd := model.Update(component.InputSubmitMsg{Value: "new prompt"})
	model = updated.(BasicStateModel)
	// Plan §6: an ordinary prompt while receiving is offered to the queue
	// (hub-only), not blocked and not sent to the agent: the command exists
	// but produces no agent request, and the conversation stays receiving.
	if promptCmd == nil || len(client.requests) != 1 || !model.Receiving {
		t.Fatal("ordinary prompt should be offered to the queue while receiving, never sent to the agent")
	}
	// testAgentClient has no hub surface, so the offer must error through
	// agentSendResultMsg (surfaced as a user-visible notice by sessionUpdate,
	// with Receiving and the active turn left untouched) — not fall back to a
	// direct agent send.
	msg, ok := promptCmd().(agentSendResultMsg)
	if !ok || msg.err == nil || !msg.offer {
		t.Fatalf("queue offer against a hub-less client should surface a marked queue-offer error, got %#v", msg)
	}
	if !model.Receiving {
		t.Fatal("the failed queue offer must not end receiving")
	}
	if len(client.requests) != 1 {
		t.Fatal("the queue offer must not send the prompt to the agent")
	}
}

func TestBasicStateModelBackgroundsSubagentsWithCtrlBWhileReceiving(t *testing.T) {
	client := &testAgentClient{}
	client.backgroundResult = true
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true

	updated, command := model.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	if command != nil || client.background != 1 {
		t.Fatalf("ctrl+b while receiving: background calls=%d command=%t, want one call and no command", client.background, command != nil)
	}
	if !updated.(BasicStateModel).Receiving {
		t.Fatal("backgrounding subagents should not directly alter the active turn state")
	}
}

func TestBasicStateModelCtrlBCyclesWhenBackgroundingIsDeclined(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Receiving = true
	child := &SubagentTabState{ID: "child-1", Conversation: component.NewConversationModel()}
	model.Subagents = []*SubagentTabState{child}
	model.ActiveTabID = child.ID
	model.OutputBox.Conversation = child.Conversation
	model.OutputBox.Transcript = child.Conversation.Transcript

	updated, command := model.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	model = updated.(BasicStateModel)
	if command != nil || client.background != 1 || model.ActiveTabID != "" || model.OutputBox.Conversation != model.Conversation {
		t.Fatalf("ctrl+b fallback: calls=%d active=%q primary-bound=%t command=%t", client.background, model.ActiveTabID, model.OutputBox.Conversation == model.Conversation, command != nil)
	}
}

func TestBasicStateModelModelCommandWithoutAgentShowsError(t *testing.T) {
	model := NewBasicStateModel()
	updated, cmd := model.Update(component.InputSubmitMsg{Value: " /models "})
	model = updated.(BasicStateModel)
	if cmd != nil || model.ModelSelectorVisible {
		t.Fatal("/models without an agent should not open the selector or start a command")
	}
	if !strings.Contains(model.OutputBox.Content, "agent is not configured") {
		t.Fatalf("expected missing-agent error, got %q", model.OutputBox.Content)
	}
}

func TestBasicStateModelModelStateEventSetsFooterMetadata(t *testing.T) {
	models := []BasicStateModel{NewBasicStateModel(), NewBasicStateModel()}
	message := agentEventMsg{event: &agent.Event{
		Kind:       agent.EventKindModelState,
		ModelState: &agent.ModelState{ModelID: "startup-model", ProviderName: "Startup Provider"},
	}}
	for index := range models {
		updated, _ := models[index].Update(message)
		models[index] = updated.(BasicStateModel)
		if models[index].ProviderName != "Startup Provider" || models[index].ModelID != "startup-model" {
			t.Fatalf("UI %d did not reconcile model state: %q/%q", index, models[index].ProviderName, models[index].ModelID)
		}
		footer := strings.TrimSpace(ansi.Strip(models[index].footerBarView(120)))
		if footer != "startup-model" {
			t.Fatalf("UI %d footer = %q, want %q", index, footer, "startup-model")
		}
	}
}

func TestBasicStateModelAgentStateEventUpdatesGlobalState(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindAgentState, AgentState: &agent.AgentState{Name: "planner", Description: "Read-only planner"},
	}})
	model = updated.(BasicStateModel)
	if model.AgentName != "planner" || model.AgentDescription != "Read-only planner" {
		t.Fatalf("agent state was not propagated: global=%+v", model.GlobalState)
	}
}

func TestBasicStateModelAgentsSelectionSubmitsWithoutAction(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	continuation := json.RawMessage(`{"version":1,"command":"agents","correlation":"agents-1","state":{"interaction":"agent_selection","names":["default","planner"]}}`)
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
		Name: agent.CommandAgents, Status: agent.CommandStatusAccepted, Code: "selection_required", Message: "choose an agent",
	}}})
	model = updated.(BasicStateModel)
	if len(model.OutputBox.Transcript.Snapshot().Items) != 0 {
		t.Fatal("agent-selection acknowledgement was projected into the conversation transcript")
	}
	selection := &agent.SelectionRequest{
		Name: agent.CommandAgents, Interaction: "agent_selection", CommandID: "agents-1", Title: "Select agent",
		Options:      []agent.SelectionOption{{ID: "planner", Label: "planner", Description: "Planner"}},
		Continuation: continuation, Cancellable: true,
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: selection}})
	model = updated.(BasicStateModel)
	updated, cmd := model.Update(component.ModelSelectorSelectedMsg{OptionID: "planner"})
	model = updated.(BasicStateModel)
	if cmd == nil || model.ModelSelectorVisible {
		t.Fatal("agent selection should close the selector and return a command")
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, command := range batch {
			if command != nil {
				command()
			}
		}
	}
	if len(client.requests) != 1 || client.requests[0].Command == nil || client.requests[0].Command.Result == nil {
		t.Fatalf("expected one agent selection continuation request, got %#v", client.requests)
	}
	if client.requests[0].Command.Result.OptionID != "planner" || client.requests[0].Command.Result.Action != "" {
		t.Fatalf("agent selection result = %+v, want OptionID=planner Action=\"\"", client.requests[0].Command.Result)
	}
}

func TestPromptHistoryNavigationAndDraftRestoration(t *testing.T) {
	model := NewBasicStateModel()
	model.PromptHistory = []db.PromptHistory{{ID: 2, Content: "newest"}, {ID: 1, Content: "older"}}
	model.SetInput("unsent draft")
	model.InputBox.TextArea.CursorStart()

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "newest" || model.PromptHistoryIndex != 0 || model.PromptHistoryDraft != "unsent draft" {
		t.Fatalf("first Up did not recall newest prompt and retain draft: value=%q index=%d draft=%q", model.InputBox.Value(), model.PromptHistoryIndex, model.PromptHistoryDraft)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "older" || model.PromptHistoryIndex != 1 {
		t.Fatalf("second Up did not recall older prompt: value=%q index=%d", model.InputBox.Value(), model.PromptHistoryIndex)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "older" || model.PromptHistoryIndex != 1 {
		t.Fatal("Up should clamp at the oldest prompt")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "older" || model.PromptHistoryIndex != 1 || !model.InputBox.CursorAtInputEnd() {
		t.Fatal("Down on the last line should first move the cursor to the end")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "newest" || model.PromptHistoryIndex != 0 || !model.InputBox.CursorAtInputEnd() {
		t.Fatal("Down at the end should move toward newer prompts")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "unsent draft" || model.PromptHistoryIndex != -1 || model.PromptHistoryDraft != "" {
		t.Fatal("Down past newest should restore the original draft and stop browsing")
	}
}

func TestPromptHistoryArrowsNavigateMultilineInputAtBoundaries(t *testing.T) {
	model := NewBasicStateModel()
	model.PromptHistory = []db.PromptHistory{{ID: 2, Content: "newest\nprompt"}, {ID: 1, Content: "older\nprompt"}}
	model.SetInput("first\nsecond\nthird")

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.TextArea.Line() != 1 || model.PromptHistoryIndex != -1 {
		t.Fatalf("Up inside multiline input should move the cursor, got line=%d history index=%d", model.InputBox.TextArea.Line(), model.PromptHistoryIndex)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.TextArea.Line() != 0 || model.PromptHistoryIndex != -1 {
		t.Fatalf("Up should reach the first line before snapping to its start, got line=%d history index=%d", model.InputBox.TextArea.Line(), model.PromptHistoryIndex)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if !model.InputBox.CursorAtInputStart() || model.PromptHistoryIndex != -1 {
		t.Fatalf("Up on the first line should snap to the first character, got line=%d at start=%t", model.InputBox.TextArea.Line(), model.InputBox.CursorAtInputStart())
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "newest\nprompt" || model.PromptHistoryIndex != 0 || !model.InputBox.CursorAtInputStart() {
		t.Fatalf("Up at the start should browse history and put the cursor at the beginning, got value=%q history index=%d", model.InputBox.Value(), model.PromptHistoryIndex)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "older\nprompt" || model.PromptHistoryIndex != 1 || !model.InputBox.CursorAtInputStart() {
		t.Fatalf("Up at the start should browse to the older prompt, got value=%q history index=%d", model.InputBox.Value(), model.PromptHistoryIndex)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if model.InputBox.TextArea.Line() != 1 || model.InputBox.Value() != "older\nprompt" || model.PromptHistoryIndex != 1 {
		t.Fatalf("Down inside recalled multiline input should move the cursor, got line=%d value=%q history index=%d", model.InputBox.TextArea.Line(), model.InputBox.Value(), model.PromptHistoryIndex)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if !model.InputBox.CursorAtInputEnd() || model.InputBox.Value() != "older\nprompt" || model.PromptHistoryIndex != 1 {
		t.Fatalf("Down on the last line should snap to the last character, got value=%q history index=%d", model.InputBox.Value(), model.PromptHistoryIndex)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "newest\nprompt" || model.PromptHistoryIndex != 0 || !model.InputBox.CursorAtInputEnd() {
		t.Fatalf("Down at the end should browse to the newer prompt and put the cursor at the end, got value=%q history index=%d", model.InputBox.Value(), model.PromptHistoryIndex)
	}
}

func TestPromptHistoryLoadCommand(t *testing.T) {
	database := newTestPromptDatabase(t)
	if err := database.RecordPrompt("older"); err != nil {
		t.Fatal(err)
	}
	if err := database.RecordPrompt("newer"); err != nil {
		t.Fatal(err)
	}

	model := NewBasicStateModelWithData(database)
	result := loadPromptHistory(database, 0)().(promptHistoryLoadMsg)
	if result.err != nil {
		t.Fatalf("history load failed: %v", result.err)
	}
	updated, _ := model.Update(result)
	model = updated.(BasicStateModel)
	if len(model.PromptHistory) != 2 || model.PromptHistory[0].Content != "newer" || model.PromptHistory[1].Content != "older" {
		t.Fatalf("loaded history is not newest-first: %#v", model.PromptHistory)
	}
}

func TestAcceptedPromptIsStoredAndImmediatelyRecallable(t *testing.T) {
	database := newTestPromptDatabase(t)
	client := &testAgentClient{}
	model := NewBasicStateModelWithData(database)
	model.Agent = client

	updated, cmd := model.Update(component.InputSubmitMsg{Value: "  multiline\nprompt  "})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("expected accepted prompt commands")
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected send and record commands in a batch, got %T", cmd())
	}
	for _, command := range batch {
		updated, _ = model.Update(command())
		model = updated.(BasicStateModel)
	}
	if len(client.requests) != 1 || client.requests[0].Content != "  multiline\nprompt  " {
		t.Fatalf("accepted prompt was not sent unchanged: %#v", client.requests)
	}
	if len(model.PromptHistory) != 1 || model.PromptHistory[0].Content != "  multiline\nprompt  " {
		t.Fatalf("accepted prompt was not immediately added to history: %#v", model.PromptHistory)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "  multiline\nprompt  " {
		t.Fatalf("Up did not recall the newly recorded prompt: %q", model.InputBox.Value())
	}

	stored, err := database.ListPrompts()
	if err != nil || len(stored) != 1 || stored[0].Content != "  multiline\nprompt  " {
		t.Fatalf("prompt was not persisted exactly: prompts=%#v err=%v", stored, err)
	}
}

func TestPromptHistoryDoesNotRecordRejectedOrLocalSubmissions(t *testing.T) {
	database := newTestPromptDatabase(t)
	client := &testAgentClient{}
	for _, test := range []struct {
		content   string
		receiving bool
		agent     AgentClient
	}{
		{content: "  "},
		{content: "/models", agent: client},
		{content: "busy", receiving: true, agent: client},
		{content: "missing agent"},
	} {
		model := NewBasicStateModelWithData(database)
		model.Agent = test.agent
		model.Receiving = test.receiving
		_, cmd := model.Update(component.InputSubmitMsg{Value: test.content})
		if test.content == "/models" && cmd != nil {
			if _, ok := cmd().(agentSendResultMsg); !ok {
				t.Fatal("/models should send a typed agent command")
			}
		} else if cmd != nil {
			// Plan §6: a prompt typed while receiving is now offered to the
			// hub's queue (hub-only) instead of being rejected silently; with
			// no hub surface the offer errors (surfaced as a user-visible
			// notice, leaving Receiving untouched) and records nothing — the
			// "no history pollution" invariant this test guards still holds.
			if test.receiving && test.content == "busy" {
				msg, ok := cmd().(agentSendResultMsg)
				if !ok || msg.err == nil || !msg.offer {
					t.Fatalf("busy-state prompt %q should surface a marked hub-less offer error", test.content)
				}
				if model.Receiving != test.receiving {
					t.Fatalf("failed busy-state offer must not change Receiving: %t", model.Receiving)
				}
			} else {
				t.Fatalf("rejected prompt %q unexpectedly returned a command", test.content)
			}
		}
	}
	stored, err := database.ListPrompts()
	if err != nil || len(stored) != 0 {
		t.Fatalf("rejected or local input polluted history: prompts=%#v err=%v", stored, err)
	}
}

func TestPromptHistoryDatabaseErrorsAreNonFatal(t *testing.T) {
	database := newTestPromptDatabase(t)
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	model := NewBasicStateModelWithData(database)
	loadResult := loadPromptHistory(database, 0)().(promptHistoryLoadMsg)
	updated, _ := model.Update(loadResult)
	model = updated.(BasicStateModel)
	if loadResult.err == nil || len(model.PromptHistory) != 0 || !strings.Contains(model.OutputBox.Content, loadResult.err.Error()) {
		t.Fatal("history load failure should be visible and leave history empty")
	}

	client := &testAgentClient{}
	model.Agent = client
	updated, sendCmd := model.Update(component.InputSubmitMsg{Value: "still send this"})
	model = updated.(BasicStateModel)
	if sendCmd == nil {
		t.Fatal("database failure should not prevent request dispatch")
	}
	batch, ok := sendCmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected send and record command batch, got %T", sendCmd())
	}
	var writeErr error
	for _, command := range batch {
		result := command()
		if historyResult, ok := result.(promptHistoryRecordMsg); ok {
			writeErr = historyResult.err
		}
		updated, _ = model.Update(result)
		model = updated.(BasicStateModel)
	}
	if writeErr == nil || !strings.Contains(model.OutputBox.Content, writeErr.Error()) {
		t.Fatal("database write failure should be visible in the output")
	}
	if len(client.requests) != 1 || !model.Receiving || !strings.Contains(model.OutputBox.Content, "still send this") {
		t.Fatal("database write failure should not prevent or roll back the accepted request")
	}
}

func TestPromptHistoryMergePreservesConcurrentRecord(t *testing.T) {
	database := newTestPromptDatabase(t)
	if err := database.RecordPrompt("existing"); err != nil {
		t.Fatal(err)
	}
	model := NewBasicStateModelWithData(database)
	staleLoad := loadPromptHistory(database, model.PromptHistoryVersion)()
	recordResult := recordPrompt(database, "submitted")()
	updated, _ := model.Update(recordResult)
	model = updated.(BasicStateModel)
	updated, _ = model.Update(staleLoad)
	model = updated.(BasicStateModel)
	if len(model.PromptHistory) != 2 || model.PromptHistory[0].Content != "submitted" || model.PromptHistory[1].Content != "existing" {
		t.Fatalf("late history load lost or duplicated a concurrent prompt: %#v", model.PromptHistory)
	}

	loadIncludingRecord := loadPromptHistory(database, 0)()
	updated, _ = model.Update(loadIncludingRecord)
	model = updated.(BasicStateModel)
	if len(model.PromptHistory) != 2 {
		t.Fatalf("load containing the recorded row duplicated it: %#v", model.PromptHistory)
	}
}

func executeSessionRestoreTestCommand(command tea.Cmd) {
	if command == nil {
		return
	}
	if batch, ok := command().(tea.BatchMsg); ok {
		for _, nested := range batch {
			executeSessionRestoreTestCommand(nested)
		}
	}
}

// newTestPromptDatabase opens the sqlite database the prompt-history and
// settings tests drive the DataClient seam through.
func newTestPromptDatabase(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize test database: %v", err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get test database connection: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return database
}

func TestHubSessionStatusWarningPlumbing(t *testing.T) {
	model := newBasicStateModelWithConversation(nil, nil, "")
	updated, _ := model.Update(hubSessionStatusMsg{Error: "save write failed"})
	current, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("updated model = %T, want BasicStateModel", updated)
	}
	if current.SessionError != "Conversation autosave failed" {
		t.Fatalf("SessionError = %q, want the autosave warning text", current.SessionError)
	}
	if warning := persistenceWarningText(current.SessionError); warning != "Autosave failed" {
		t.Fatalf("warning badge = %q, want Autosave failed", warning)
	}

	updated, _ = current.Update(hubSessionStatusMsg{Error: "lease renewal rejected", OwnershipLost: true})
	current, ok = updated.(BasicStateModel)
	if !ok {
		t.Fatalf("updated model = %T, want BasicStateModel", updated)
	}
	if current.SessionError != "Conversation session lease ownership lost" {
		t.Fatalf("SessionError = %q, want the lease-lost warning text", current.SessionError)
	}
	if warning := persistenceWarningText(current.SessionError); warning != "Lease lost" {
		t.Fatalf("warning badge = %q, want Lease lost", warning)
	}
}

func TestActiveStatusBarUsesStatusPulseBarAndRightAlignedClock(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	fixedNow := time.Date(2026, 12, 19, 14, 37, 0, 0, time.Local)
	wantClock := component.FormatPromptTimeLabel(fixedNow, fixedNow)

	m := NewBasicStateModel()
	m.nowFunc = func() time.Time { return fixedNow }
	m.statusActive = true
	m.StatusText = "Streaming"

	const width = 80
	bar := m.activeStatusBarView(width)
	plain := ansi.Strip(bar)
	if !strings.Contains(plain, component.StatusPulseBar.Frames[0]) {
		t.Fatalf("activeStatusBarView missing StatusPulseBar frame %q: %q", component.StatusPulseBar.Frames[0], plain)
	}
	for _, dot := range component.ClockwiseDot.Frames {
		if strings.Contains(plain, strings.TrimSpace(dot)) {
			t.Fatalf("activeStatusBarView should not use ClockwiseDot frame %q: %q", dot, plain)
		}
	}
	if !strings.HasSuffix(strings.TrimRight(plain, " "), wantClock) {
		t.Fatalf("activeStatusBarView missing right-aligned clock %q: %q", wantClock, plain)
	}
	// Verify grey color #4B5563 (75;85;99) is applied to the clock.
	if !strings.Contains(bar, "38;2;75;85;99") {
		t.Fatalf("activeStatusBarView clock missing #4B5563 grey styling: %q", bar)
	}
	// Verify flush right-alignment within innerWidth.
	innerWidth := width - activeStatusBarStyle.GetHorizontalFrameSize()
	trimmedLeft := strings.TrimPrefix(plain, " ")
	if ansi.StringWidth(trimmedLeft) < innerWidth-1 {
		t.Fatalf("clock not right-aligned across innerWidth %d: %q (width=%d)", innerWidth, trimmedLeft, ansi.StringWidth(trimmedLeft))
	}

	// Narrow width truncates left status while keeping the right-aligned clock visible.
	narrow := ansi.Strip(m.activeStatusBarView(20))
	if !strings.Contains(narrow, wantClock) || !strings.Contains(narrow, "…") {
		t.Fatalf("narrow activeStatusBarView should truncate left and keep clock %q: %q", wantClock, narrow)
	}

	// Very narrow width (<= clockWidth) falls back cleanly without panicking.
	tiny := ansi.Strip(m.activeStatusBarView(6))
	if ansi.StringWidth(tiny) > 6 {
		t.Fatalf("tiny activeStatusBarView exceeded width 6: %q", tiny)
	}

	// Subagent drawer keeps ClockwiseDot (not StatusPulseBar).
	subTab := &SubagentTabState{ID: "sub-1", Name: "researcher", Status: agent.SubagentStatusRunning}
	subTab.Receiving = true
	m.Subagents = []*SubagentTabState{subTab}
	m.BackgroundDrawerOpen = true
	drawerPlain := ansi.Strip(m.backgroundDrawerView(80))
	if strings.Contains(drawerPlain, component.StatusPulseBar.Frames[0]) {
		t.Fatalf("subagent drawer should keep ClockwiseDot, not StatusPulseBar: %q", drawerPlain)
	}
	if !strings.Contains(drawerPlain, strings.TrimSpace(component.ClockwiseDot.Frames[0])) {
		t.Fatalf("subagent drawer missing ClockwiseDot spinner: %q", drawerPlain)
	}
}

// browserFlowTestClient is the hub client surface the session browser drives:
// a closed foreign-directory row attachable through the restore handshake,
// with a baseline window and one older transcript page behind it.
type browserFlowTestClient struct {
	attachCalls        []string
	attachActiveTurnID string
	createCalls        []string
	createErr          error
	tailCalls          []string
	watchedFor         string
	commits            []string
	detachCalls        []string
	deleteCalls        []string
	deleteErr          error
	deletedIDs         map[string]bool
	viewRoleSeen       bool
	sessionDir         string
}

func (c *browserFlowTestClient) Send(*agent.Request) error { return nil }

func (c *browserFlowTestClient) Subscribe() (<-chan *agent.Event, func()) {
	stream := make(chan *agent.Event)
	return stream, func() { close(stream) }
}

func (c *browserFlowTestClient) Terminate() {}

func (c *browserFlowTestClient) SessionDirectory() string {
	if c.sessionDir != "" {
		return c.sessionDir
	}
	return "/work/a"
}

func (c *browserFlowTestClient) CreateSession(directory string) (wire.SessionsAttachResult, error) {
	c.createCalls = append(c.createCalls, directory)
	if c.createErr != nil {
		return wire.SessionsAttachResult{}, c.createErr
	}
	summary := wire.SessionSummary{ID: "new-session", Directory: directory}
	return wire.SessionsAttachResult{
		SessionID: "new-session", Role: "controller", AttachSeq: 11,
		Session: &summary,
	}, nil
}

func (c *browserFlowTestClient) SessionsDirectories() ([]string, error) {
	return []string{"/work/a", "/work/b"}, nil
}

func (c *browserFlowTestClient) HubDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	return wire.HubDirsResult{
		Path:   "/work/a",
		Parent: "/work",
		Home:   "/work",
	}, nil
}

func (c *browserFlowTestClient) HubRecentDirs() (wire.HubRecentDirsResult, error) {
	return wire.HubRecentDirsResult{Home: "/work"}, nil
}

func (c *browserFlowTestClient) HubMkdir(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
	return wire.HubMkdirResult{Path: filepath.Join(params.Parent, params.Name)}, nil
}

func browserFlowRow(id, directory, title, state string, live bool) component.SessionBrowserRow {
	return component.SessionBrowserRow{
		ID: id, Directory: directory, Title: title, Preview: "preview " + title,
		State: state, Live: live, UpdatedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
	}
}

func (c *browserFlowTestClient) SessionsList(directory string) ([]component.SessionBrowserRow, error) {
	home := browserFlowRow("row-a", "/work/a", "home row", "attached", true)
	foreign := browserFlowRow("foreign-row", "/work/b", "foreign row", "idle", false)
	filter := func(rows ...component.SessionBrowserRow) []component.SessionBrowserRow {
		out := make([]component.SessionBrowserRow, 0, len(rows))
		for _, row := range rows {
			if c.deletedIDs[row.ID] {
				continue
			}
			out = append(out, row)
		}
		return out
	}
	switch directory {
	case "", "*":
		return filter(home, foreign), nil
	case "/work/a":
		return filter(home), nil
	case "/work/b":
		return filter(foreign), nil
	}
	return nil, nil
}

func (c *browserFlowTestClient) DeleteSession(sessionID string) error {
	c.deleteCalls = append(c.deleteCalls, sessionID)
	if c.deleteErr != nil {
		return c.deleteErr
	}
	if c.deletedIDs == nil {
		c.deletedIDs = make(map[string]bool)
	}
	c.deletedIDs[sessionID] = true
	return nil
}

func (c *browserFlowTestClient) AttachSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.attachCalls = append(c.attachCalls, sessionID)
	summary := wire.SessionSummary{ID: sessionID, Directory: "/work/b", Title: "foreign row"}
	return wire.SessionsAttachResult{
		SessionID: sessionID, Role: "controller", AttachSeq: 9,
		AttachID: "flow-attach", Session: &summary,
		ActiveTurnID: c.attachActiveTurnID,
	}, nil
}

func (c *browserFlowTestClient) ViewSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.viewRoleSeen = true
	return wire.SessionsAttachResult{SessionID: sessionID, Role: "viewer", AttachSeq: 4}, nil
}

func (c *browserFlowTestClient) DetachSession(sessionID string) error {
	c.detachCalls = append(c.detachCalls, sessionID)
	return nil
}

func (c *browserFlowTestClient) WatchSession(attach wire.SessionsAttachResult) (wire.EventsSubscribeResult, error) {
	c.watchedFor = attach.SessionID
	return wire.EventsSubscribeResult{AttachSeq: attach.AttachSeq}, nil
}

func (c *browserFlowTestClient) CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error) {
	c.commits = append(c.commits, attachID)
	return wire.PrepareRestoreResult{
		AttachID:   attachID,
		Session:    wire.SessionSummary{ID: "foreign-row", Directory: "/work/b", Title: "foreign row"},
		Window:     browserFlowWindow("turn-new", [2]string{"item-new-1", "item-new-2"}, [2]string{"newest prompt", "newest answer"}),
		TotalItems: 4,
		AttachSeq:  9,
	}, nil
}

func (c *browserFlowTestClient) TranscriptWindow(sessionID string, limit int, beforeItemID string) (wire.TranscriptTailResult, error) {
	c.tailCalls = append(c.tailCalls, beforeItemID)
	if beforeItemID == "" {
		return wire.TranscriptTailResult{
			Window:       browserFlowWindow("turn-new", [2]string{"item-new-1", "item-new-2"}, [2]string{"newest prompt", "newest answer"}),
			OldestItemID: "item-new-1",
			HasMore:      true,
			TotalItems:   4,
		}, nil
	}
	return wire.TranscriptTailResult{
		Window:     browserFlowWindow("turn-old", [2]string{"item-old-1", "item-old-2"}, [2]string{"older prompt", "older answer"}),
		TotalItems: 4,
	}, nil
}

func (c *browserFlowTestClient) ExecutorsList() (wire.ExecutorsListResult, error) {
	return wire.ExecutorsListResult{}, nil
}

func (c *browserFlowTestClient) ExecutorsConnect(string) (wire.ExecutorsOpResult, error) {
	return wire.ExecutorsOpResult{}, nil
}

func (c *browserFlowTestClient) ExecutorsCreate(wire.ExecutorsCreateParams) (wire.ExecutorsOpResult, error) {
	return wire.ExecutorsOpResult{}, nil
}

func (c *browserFlowTestClient) ExecutorsDelete(string) error { return nil }

func (c *browserFlowTestClient) ExecutorsDirs(wire.ExecutorsDirsParams) (wire.ExecutorsDirsResult, error) {
	return wire.ExecutorsDirsResult{}, nil
}

func (c *browserFlowTestClient) ExecutorSwitch(string) (wire.ExecutorSwitchResult, error) {
	return wire.ExecutorSwitchResult{}, nil
}
func (c *browserFlowTestClient) SandboxProfileCreate(wire.SandboxProfileCreateParams) (wire.SandboxProfileInfo, error) {
	return wire.SandboxProfileInfo{}, nil
}
func (c *browserFlowTestClient) SandboxProfileDelete(string) error { return nil }
func (c *browserFlowTestClient) SandboxLocalPaths(wire.SandboxLocalPathsParams) (wire.SandboxLocalPathsResult, error) {
	return wire.SandboxLocalPathsResult{}, nil
}
func (c *browserFlowTestClient) SandboxValidatePath(wire.SandboxValidatePathParams) (wire.SandboxValidatePathResult, error) {
	return wire.SandboxValidatePathResult{}, nil
}
func (c *browserFlowTestClient) SandboxStart(wire.SandboxStartParams) (wire.SandboxStartResult, error) {
	return wire.SandboxStartResult{}, nil
}
func (c *browserFlowTestClient) SandboxCancel() error { return nil }

func (c *browserFlowTestClient) SubagentsState(string) (wire.SubagentsStateResult, error) {
	return wire.SubagentsStateResult{}, nil
}

func (c *browserFlowTestClient) BashJobsState(string) (wire.BashJobsStateResult, error) {
	return wire.BashJobsStateResult{}, nil
}

func (c *browserFlowTestClient) BashJobInspect(string, string) (wire.BashJobInspectResult, error) {
	return wire.BashJobInspectResult{}, nil
}

func (c *browserFlowTestClient) BashJobTerminate(string, string) error {
	return nil
}

func (c *browserFlowTestClient) TerminateSubagent(string, string) error {
	return nil
}

func (c *browserFlowTestClient) BackgroundSubagent(string) (bool, error) {
	return false, nil
}

func (c *browserFlowTestClient) BackgroundBash() bool {
	return false
}

var _ HubClient = (*browserFlowTestClient)(nil)

// browserFlowWindow builds one two-item transcript window for the paging test.
func browserFlowWindow(turnID string, itemIDs [2]string, texts [2]string) wire.Window {
	turn := transcript.Turn{ID: transcript.TurnID(turnID), State: transcript.StateSucceeded}
	generation := transcript.Generation{ID: transcript.GenerationID(turnID + "-gen"), TurnID: turn.ID, State: transcript.StateSucceeded}
	kinds := [2]transcript.Kind{transcript.KindUserMessage, transcript.KindAssistantText}
	items := make([]transcript.Item, 0, 2)
	for index := range itemIDs {
		item := transcript.Item{
			ID: transcript.ItemID(itemIDs[index]), TurnID: turn.ID, Kind: kinds[index],
			State: transcript.StateSucceeded, Text: texts[index],
		}
		if kinds[index] == transcript.KindAssistantText {
			item.GenerationID = generation.ID
		}
		items = append(items, item)
	}
	return wire.Window{
		Items:       items,
		Turns:       []transcript.Turn{turn},
		Generations: []transcript.Generation{generation},
	}
}

// feedBrowserListing runs one browser listing command and feeds its reply.
func feedBrowserListing(t *testing.T, m BasicStateModel, cmd tea.Cmd) BasicStateModel {
	t.Helper()
	if cmd == nil {
		t.Fatal("the browser produced no listing command")
	}
	raw := cmd()
	var msg component.SessionBrowserRowsMsg
	var ok bool
	if batch, isBatch := raw.(tea.BatchMsg); isBatch {
		for _, sub := range batch {
			if sub == nil {
				continue
			}
			if rows, match := sub().(component.SessionBrowserRowsMsg); match {
				msg = rows
				ok = true
				break
			}
		}
	} else {
		msg, ok = raw.(component.SessionBrowserRowsMsg)
	}
	if !ok {
		t.Fatalf("browser listing produced %T, want SessionBrowserRowsMsg", raw)
	}
	updated, _ := m.Update(msg)
	return updated.(BasicStateModel)
}

// runBrowserModelCmd runs one model command and feeds its message back,
// returning the model and the command that message produced.
func runBrowserModelCmd(t *testing.T, m BasicStateModel, cmd tea.Cmd) (BasicStateModel, tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("the model produced no command")
	}
	raw := cmd()
	if batch, isBatch := raw.(tea.BatchMsg); isBatch {
		var lastNext tea.Cmd
		model := m
		for _, sub := range batch {
			if sub == nil {
				continue
			}
			updated, next := model.Update(sub())
			var ok bool
			model, ok = updated.(BasicStateModel)
			if !ok {
				t.Fatalf("browser flow produced %T, want BasicStateModel", updated)
			}
			if next != nil {
				lastNext = next
			}
		}
		return model, lastNext
	}
	updated, next := m.Update(raw)
	model, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("browser flow produced %T, want BasicStateModel", updated)
	}
	return model, next
}

func browserModelKey(t *testing.T, m BasicStateModel, msg tea.KeyMsg) (BasicStateModel, tea.Cmd) {
	t.Helper()
	updated, cmd := m.Update(msg)
	model, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("key %s produced %T, want BasicStateModel", msg.String(), updated)
	}
	return model, cmd
}

// TestSessionBrowserFlowSwitchesConversationView drives the full Phase 4
// client path: ctrl+g opens the browser, the directory selector reaches the
// closed foreign-directory row, confirming it runs the restore handshake and
// swaps the conversation view to the committed baseline, and `[`/`]` page the
// transcript older and back.
func TestSessionBrowserFlowSwitchesConversationView(t *testing.T) {
	client := &browserFlowTestClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40

	m, cmd := browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	if !m.SessionBrowserVisible {
		t.Fatal("ctrl+g did not open the session browser")
	}
	m = feedBrowserListing(t, m, cmd)
	if len(m.SessionBrowser.Rows) != 1 || m.SessionBrowser.Rows[0].ID != "row-a" {
		t.Fatalf("current-scope listing = %+v, want only the home-directory row", m.SessionBrowser.Rows)
	}

	for m.SessionBrowser.ScopeDirectory() != component.SessionBrowserScopeAll {
		m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyTab})
		m = feedBrowserListing(t, m, cmd)
	}
	selected := -1
	for index := range m.SessionBrowser.Rows {
		if m.SessionBrowser.Rows[index].ID == "foreign-row" {
			selected = index
		}
	}
	if selected < 0 {
		t.Fatalf("all-scope listing omits the foreign row: %+v", m.SessionBrowser.Rows)
	}
	m.SessionBrowser.Selected = selected + 1 // the create strip occupies row 0

	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	m, cmd = runBrowserModelCmd(t, m, cmd) // SessionBrowserAttachMsg -> attach RPC command
	m, cmd = runBrowserModelCmd(t, m, cmd) // attach result -> view swap
	if m.Focus != FocusInputBox || !m.InputBox.Focused {
		t.Fatal("the view swap left the prompt bar unfocused")
	}
	if cmd == nil {
		t.Fatal("the refocused prompt bar produced no focus command")
	}
	if m.SessionBrowserVisible {
		t.Fatal("the browser stayed open after a confirmed attach")
	}
	if len(client.attachCalls) != 1 || client.attachCalls[0] != "foreign-row" {
		t.Fatalf("attach calls = %v, want the foreign row", client.attachCalls)
	}
	if len(client.commits) != 1 || client.commits[0] != "flow-attach" {
		t.Fatalf("restore commits = %v, want the attach handoff committed", client.commits)
	}
	if client.watchedFor != "" {
		t.Fatalf("WatchSession ran before post-attach cmd: %q", client.watchedFor)
	}
	for _, postMsg := range collectBatchMsgs(cmd) {
		updated, _ := m.Update(postMsg)
		m = updated.(BasicStateModel)
	}
	if client.watchedFor != "foreign-row" {
		t.Fatalf("event watch = %q, want the attached session", client.watchedFor)
	}
	baselineIDs := []string{"item-new-1", "item-new-2"}
	if ids := conversationItemIDs(m.Conversation); !reflect.DeepEqual(ids, baselineIDs) {
		t.Fatalf("view after attach = %v, want the committed baseline %v", ids, baselineIDs)
	}
	if m.SessionTitle != "foreign row" || m.SessionRole != "controller" {
		t.Fatalf("view identity = %q/%q, want the attached session as controller", m.SessionTitle, m.SessionRole)
	}

	// `[` pages older items into the conversation.
	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("[")})
	m, _ = runBrowserModelCmd(t, m, cmd)
	mergedIDs := []string{"item-old-1", "item-old-2", "item-new-1", "item-new-2"}
	if ids := conversationItemIDs(m.Conversation); !reflect.DeepEqual(ids, mergedIDs) {
		t.Fatalf("view after [ = %v, want the older page prepended %v", ids, mergedIDs)
	}

	// The transcript head is reached: another `[` reports it and fetches nothing.
	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("[")})
	if cmd != nil {
		t.Fatal("paging past the transcript head issued a fetch")
	}
	if m.SessionError != "No older transcript pages" {
		t.Fatalf("head status = %q, want the no-older-pages report", m.SessionError)
	}

	// `]` drops the older page again.
	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("]")})
	if cmd != nil {
		t.Fatal("stepping newer issued a fetch")
	}
	if ids := conversationItemIDs(m.Conversation); !reflect.DeepEqual(ids, baselineIDs) {
		t.Fatalf("view after ] = %v, want the baseline %v", ids, baselineIDs)
	}
}

// TestSessionBrowserCreateSwitchesConversationView drives the full create
// path: the create key creates a fresh session in the folder being browsed,
// the hub claims it as controller, and the conversation view swaps onto the
// new, untitled session.
func TestSessionBrowserCreateSwitchesConversationView(t *testing.T) {
	client := &browserFlowTestClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40

	m, cmd := browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	m = feedBrowserListing(t, m, cmd)

	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m, cmd = runBrowserModelCmd(t, m, cmd) // SessionBrowserCreateMsg -> create RPC
	m, cmd = runBrowserModelCmd(t, m, cmd) // create result -> view swap

	if m.SessionBrowserVisible {
		t.Fatal("the browser stayed open after a create")
	}
	if len(client.createCalls) != 1 || client.createCalls[0] != "/work/a" {
		t.Fatalf("create calls = %v, want the browsed folder", client.createCalls)
	}
	if len(client.tailCalls) != 0 {
		t.Fatalf("TranscriptWindow calls during create = %v, want 0 (brand-new session skips redundant TranscriptWindow RPC)", client.tailCalls)
	}
	if client.watchedFor != "" {
		t.Fatalf("WatchSession ran before post-attach cmd: %q", client.watchedFor)
	}
	for _, postMsg := range collectBatchMsgs(cmd) {
		updated, _ := m.Update(postMsg)
		m = updated.(BasicStateModel)
	}
	if client.watchedFor != "new-session" {
		t.Fatalf("event watch = %q, want the new session", client.watchedFor)
	}
	if m.SessionRole != "controller" || m.SessionDirectory != "/work/a" {
		t.Fatalf("view identity = %q/%q, want controller on /work/a", m.SessionRole, m.SessionDirectory)
	}
	if m.SessionTitle != "" {
		t.Fatalf("view title = %q, want the fresh session untitled", m.SessionTitle)
	}
	if ids := conversationItemIDs(m.Conversation); len(ids) != 0 {
		t.Fatalf("view after create = %+v, want empty transcript for brand-new session", ids)
	}
}

// TestSessionBrowserCreateUsesBrowsedDirectory pins that the create targets
// the folder the current scope lists, not just the attached session's.
func TestSessionBrowserCreateUsesBrowsedDirectory(t *testing.T) {
	client := &browserFlowTestClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40

	m, cmd := browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	m = feedBrowserListing(t, m, cmd)
	for m.SessionBrowser.ScopeDirectory() != "/work/b" {
		m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyTab})
		m = feedBrowserListing(t, m, cmd)
	}

	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m, cmd = runBrowserModelCmd(t, m, cmd)
	m, cmd = runBrowserModelCmd(t, m, cmd)

	if len(client.createCalls) != 1 || client.createCalls[0] != "/work/b" {
		t.Fatalf("create calls = %v, want the browsed /work/b", client.createCalls)
	}
}

// TestSessionBrowserCreateAndSwitchWhileReceiving pins that creating or
// switching sessions while the current turn is streaming succeeds cleanly,
// resets local streaming state, keeps hub-wide RunningSessions accurate for
// mode-aware quit confirmation, and syncs Receiving when joining a live running
// session.
func TestSessionBrowserCreateAndSwitchWhileReceiving(t *testing.T) {
	client := &browserFlowTestClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40
	m.SessionID = "session-running-orig"
	m.Receiving = true
	m.LatestToken = "streaming token"
	m.HubMode = config.HubModeSemiPersistent

	// 1. Create a brand-new session while current session is receiving.
	m, cmd := browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	m = feedBrowserListing(t, m, cmd)
	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m, cmd = runBrowserModelCmd(t, m, cmd) // SessionBrowserCreateMsg -> createBrowserSession
	m, cmd = runBrowserModelCmd(t, m, cmd) // create RPC -> sessionBrowserCreateResultMsg

	if m.SessionBrowserVisible {
		t.Fatal("expected browser to close after creating session while receiving")
	}
	if len(client.createCalls) != 1 {
		t.Fatalf("create calls = %v, want 1", client.createCalls)
	}
	if m.Receiving {
		t.Fatal("expected m.Receiving reset to false on newly created idle session")
	}
	if m.LatestToken != "" {
		t.Fatalf("expected LatestToken cleared on session switch, got %q", m.LatestToken)
	}
	if !m.RunningSessions["session-running-orig"] {
		t.Fatalf("RunningSessions = %+v, want outgoing running session tracked", m.RunningSessions)
	}
	if !m.hasRunningSession() {
		t.Fatal("hasRunningSession() = false after detaching from running session, want true")
	}

	// Mode-aware quit confirmation triggers even though the newly created session is idle.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.quitConfirmActive(m.now()) {
		t.Fatal("expected Ctrl+C to arm quit confirmation when another hub session is still running")
	}
	if view := ansi.Strip(m.View()); !strings.Contains(view, "will continue in background") {
		t.Fatalf("semi-persistent quit hint missing background notice:\n%s", view)
	}

	// Switching HubMode to ephemeral changes the quit hint to termination warning.
	m.clearQuitConfirm()
	m.HubMode = config.HubModeEphemeral
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if view := ansi.Strip(m.View()); !strings.Contains(view, "will be terminated") {
		t.Fatalf("ephemeral quit hint missing termination warning:\n%s", view)
	}
	m.clearQuitConfirm()

	// Once the background session finishes via hub session_state, RunningSessions clears.
	updated, _ = m.Update(hubSessionStateMsg{SessionID: "session-running-orig", State: wire.SessionStateIdle, Unread: true})
	m = updated.(BasicStateModel)
	if m.hasRunningSession() {
		t.Fatalf("hasRunningSession() = true after background session went idle: RunningSessions=%+v", m.RunningSessions)
	}

	// 2. Attach to another session while receiving, including joining a "running" row
	// with a live active LLM turn.
	client.attachActiveTurnID = "turn-live-running"
	m.Receiving = true
	m.SessionID = "new-session"
	runningTarget := component.SessionBrowserRow{
		ID:        "row-live-running",
		Directory: "/work/a",
		Title:     "live running target",
		State:     wire.SessionStateRunning,
		Live:      true,
	}
	m, cmd = m.attachBrowserRow(runningTarget, false)
	if cmd == nil {
		t.Fatal("attachBrowserRow while receiving returned nil cmd")
	}
	m, _ = runBrowserModelCmd(t, m, cmd)
	if !m.Receiving || m.ActiveTurnID != "turn-live-running" || m.SessionState != wire.SessionStateRunning {
		t.Fatalf("attaching to running row gave Receiving=%v ActiveTurnID=%q SessionState=%q, want true / %q / %q",
			m.Receiving, m.ActiveTurnID, m.SessionState, "turn-live-running", wire.SessionStateRunning)
	}
	if !m.RunningSessions["new-session"] {
		t.Fatalf("RunningSessions = %+v, want detached 'new-session' tracked", m.RunningSessions)
	}
}

func TestApplyAttachedSessionSandboxInitDoesNotStickWaitingForModel(t *testing.T) {
	m := NewBasicStateModel("")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Reproduce exact bug: session reports public state "running" solely because
	// default Light Sandbox startup is in flight (SandboxInitiating=true, ActiveTurnID="").
	_, err := m.applyAttachedSession(
		wire.SessionsAttachResult{
			SessionID:         "sess-sandbox",
			Role:              "controller",
			AttachSeq:         2,
			ActiveTurnID:      "",
			SandboxInitiating: true,
			SandboxInitID:     "init-1",
		},
		wire.Window{},
		false,
		component.SessionBrowserRow{
			ID:    "sess-sandbox",
			State: wire.SessionStateRunning,
			Live:  true,
		},
	)
	if err != nil {
		t.Fatalf("applyAttachedSession: %v", err)
	}
	if m.Receiving {
		t.Fatal("expected Receiving == false when ActiveTurnID is empty even if SessionState == running")
	}
	if !m.GlobalState.isSandboxInitiating() {
		t.Fatal("expected isSandboxInitiating() == true from attach snapshot")
	}
	if m.SessionState != wire.SessionStateRunning {
		t.Fatalf("SessionState = %q, want %q", m.SessionState, wire.SessionStateRunning)
	}
	if m.StatusText != "Starting sandbox" {
		t.Fatalf("StatusText = %q, want %q", m.StatusText, "Starting sandbox")
	}

	// Sandbox finishes starting and session_state transitions to "attached".
	updated, _ = m.Update(agentEventMsg{
		event: &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    "init-1",
				Label: "Default Devcontainer (Light Sandbox)",
				State: agent.SandboxStateSucceeded,
				Text:  "Sandbox ready",
			},
		},
	})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(hubSessionStateMsg{
		SessionID: "sess-sandbox",
		State:     wire.SessionStateAttached,
	})
	m = updated.(BasicStateModel)

	if m.GlobalState.isSandboxInitiating() {
		t.Fatal("expected isSandboxInitiating() == false after SandboxStateSucceeded")
	}
	if m.Receiving {
		t.Fatal("expected Receiving == false after SandboxStateSucceeded (must not stick on Waiting for model)")
	}
	if m.SessionState != wire.SessionStateAttached {
		t.Fatalf("SessionState = %q, want %q", m.SessionState, wire.SessionStateAttached)
	}
	if m.StatusText != "Ready" {
		t.Fatalf("StatusText = %q, want %q", m.StatusText, "Ready")
	}
}

func TestApplyAttachedSessionWithActiveTurnSetsReceiving(t *testing.T) {
	m := NewBasicStateModel("")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	_, err := m.applyAttachedSession(
		wire.SessionsAttachResult{
			SessionID:    "sess-live-turn",
			Role:         "controller",
			AttachSeq:    5,
			ActiveTurnID: "turn-live-42",
		},
		wire.Window{},
		false,
		component.SessionBrowserRow{
			ID:    "sess-live-turn",
			State: wire.SessionStateRunning,
			Live:  true,
		},
	)
	if err != nil {
		t.Fatalf("applyAttachedSession: %v", err)
	}
	if !m.Receiving || m.ActiveTurnID != "turn-live-42" {
		t.Fatalf("Receiving=%v ActiveTurnID=%q, want true / %q", m.Receiving, m.ActiveTurnID, "turn-live-42")
	}
	if m.StatusText != "Waiting for model" {
		t.Fatalf("StatusText = %q, want %q", m.StatusText, "Waiting for model")
	}

	// Terminal TurnEnd clears Receiving and transitions status to Ready.
	updated, _ = m.Update(agentEventMsg{
		event: &agent.Event{
			Kind:   agent.EventKindTurn,
			TurnID: "turn-live-42",
			End:    true,
			Phase:  agent.TurnPhaseCompleted,
		},
	})
	m = updated.(BasicStateModel)
	if m.Receiving || m.ActiveTurnID != "" {
		t.Fatalf("after TurnEnd: Receiving=%v ActiveTurnID=%q, want false / empty", m.Receiving, m.ActiveTurnID)
	}
	if m.StatusText != "Ready" {
		t.Fatalf("StatusText = %q, want %q", m.StatusText, "Ready")
	}
}

func TestHubSessionStateTransitionClearsOrphanReceiving(t *testing.T) {
	m := NewBasicStateModel("")
	m.SessionID = "sess-orphan"
	m.SessionState = wire.SessionStateRunning
	m.Receiving = true
	m.ActiveTurnID = ""

	updated, _ := m.Update(hubSessionStateMsg{
		SessionID: "sess-orphan",
		State:     wire.SessionStateAttached,
	})
	m = updated.(BasicStateModel)
	if m.Receiving {
		t.Fatal("expected hubSessionStateMsg(attached) to clear orphan Receiving when ActiveTurnID is empty")
	}
	if m.SessionState != wire.SessionStateAttached {
		t.Fatalf("SessionState = %q, want %q", m.SessionState, wire.SessionStateAttached)
	}
}

// TestSessionBrowserCreateFailureReopensBrowser pins that a failed create
// surfaces in the browser status and reopens the popup instead of swapping the
// view onto a half-created session.
func TestSessionBrowserCreateFailureReopensBrowser(t *testing.T) {
	client := &browserFlowTestClient{createErr: errors.New("hub busy")}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40

	m, cmd := browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	m = feedBrowserListing(t, m, cmd)
	m, cmd = browserModelKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m, cmd = runBrowserModelCmd(t, m, cmd) // SessionBrowserCreateMsg -> create RPC
	m, cmd = runBrowserModelCmd(t, m, cmd) // create failure -> reopen

	if !m.SessionBrowserVisible {
		t.Fatal("create failure did not reopen the browser")
	}
	if m.Focus != FocusSessionBrowser {
		t.Fatalf("focus after create failure = %v, want the browser", m.Focus)
	}
	if !strings.Contains(m.SessionBrowser.Status, "create failed") {
		t.Fatalf("status after create failure = %q, want create failed", m.SessionBrowser.Status)
	}
	if len(client.createCalls) != 1 {
		t.Fatalf("create calls = %v, want one attempt", client.createCalls)
	}
}

func conversationItemIDs(conversation *component.ConversationModel) []string {
	if conversation == nil {
		return nil
	}
	snapshot := conversation.Snapshot()
	ids := make([]string, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		ids = append(ids, string(item.ID))
	}
	return ids
}

func TestSessionsCommandOpensBrowserAndDeletesClosedRow(t *testing.T) {
	client := &browserFlowTestClient{sessionDir: "/work/b"}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40

	// /switch is no longer a local browser command.
	updated, _ := m.Update(component.InputSubmitMsg{Value: "/switch"})
	m = updated.(BasicStateModel)
	if m.SessionBrowserVisible {
		t.Fatal("/switch should no longer open the session browser")
	}

	// /sessions opens the hub-backed session browser in the current directory scope.
	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/sessions"})
	m = updated.(BasicStateModel)
	if !m.SessionBrowserVisible {
		t.Fatal("/sessions did not open the session browser")
	}
	m = feedBrowserListing(t, m, cmd)
	if len(m.SessionBrowser.Rows) != 1 || m.SessionBrowser.Rows[0].ID != "foreign-row" {
		t.Fatalf("current-scope rows = %+v, want only foreign-row in /work/b", m.SessionBrowser.Rows)
	}

	// Press d then y to confirm deletion -> calls DeleteSession and refreshes the list.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	m = updated.(BasicStateModel)
	if m.SessionBrowser.ConfirmDelete == nil || m.SessionBrowser.ConfirmDelete.ID != "foreign-row" {
		t.Fatalf("ConfirmDelete = %+v, want foreign-row", m.SessionBrowser.ConfirmDelete)
	}
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = updated.(BasicStateModel)
	m, cmd = runBrowserModelCmd(t, m, cmd) // SessionBrowserDeleteMsg -> delete RPC cmd
	m, cmd = runBrowserModelCmd(t, m, cmd) // sessionBrowserDeleteResultMsg -> refresh cmd
	m = feedBrowserListing(t, m, cmd)
	if len(client.deleteCalls) != 1 || client.deleteCalls[0] != "foreign-row" {
		t.Fatalf("delete calls = %v, want [foreign-row]", client.deleteCalls)
	}
	if len(m.SessionBrowser.Rows) != 0 {
		t.Fatalf("rows after delete refresh = %+v, want empty", m.SessionBrowser.Rows)
	}

	// Delete error surfaces in m.SessionBrowser.Status without closing the browser.
	client.deleteErr = errors.New("session_busy: cannot delete")
	m.SessionBrowser.Rows = []component.SessionBrowserRow{browserFlowRow("err-row", "/work/b", "err row", "idle", false)}
	m.SessionBrowser.Selected = 1 // the create strip occupies row 0
	updated, cmd = m.Update(component.SessionBrowserDeleteMsg{Row: m.SessionBrowser.Rows[0]})
	m = updated.(BasicStateModel)
	m, _ = runBrowserModelCmd(t, m, cmd)
	if !strings.Contains(m.SessionBrowser.Status, "delete failed") || !strings.Contains(m.SessionBrowser.Status, "session_busy") {
		t.Fatalf("status after delete failure = %q, want delete failed with session_busy", m.SessionBrowser.Status)
	}
}

func TestViewerOpensSessionsBrowserWithCurrentDirectoryScope(t *testing.T) {
	client := &browserFlowTestClient{sessionDir: "/work/a"}
	m := NewBasicStateModel()
	m.Agent = client
	m.SessionRole = "viewer"
	m.SessionDirectory = "/work/a"
	m.CommandsLoaded = true
	m.ViewWidth, m.ViewHeight = 120, 40

	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/sessions"})
	m = updated.(BasicStateModel)
	if !m.SessionBrowserVisible {
		t.Fatal("viewer /sessions did not open the session browser")
	}
	if m.SessionBrowser.CurrentDirectory != "/work/a" {
		t.Fatalf("viewer browser CurrentDirectory = %q, want /work/a", m.SessionBrowser.CurrentDirectory)
	}
	m = feedBrowserListing(t, m, cmd)
	if len(m.SessionBrowser.Rows) != 1 || m.SessionBrowser.Rows[0].ID != "row-a" {
		t.Fatalf("viewer current-scope rows = %+v, want [row-a]", m.SessionBrowser.Rows)
	}
}

func TestBasicStateModelSandboxStatusGatesPromptsAndEscCancels(t *testing.T) {
	cancelCalled := false
	client := &sandboxCancelSpyClient{onCancel: func() { cancelCalled = true }}
	m := NewBasicStateModel()
	m.Agent = client

	// Receiving running EventKindSandboxStatus gates prompts and updates sidebar status
	updated, _ := m.Update(agentEventMsg{
		event: &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    "init-1",
				Label: "Go Dev (Light Sandbox)",
				State: agent.SandboxStateRunning,
				Text:  "Starting sandbox Go Dev...",
			},
		},
	})
	m = updated.(BasicStateModel)
	if !m.GlobalState.isSandboxInitiating() {
		t.Fatal("expected isSandboxInitiating() == true while running")
	}
	if m.StatusText != "Starting sandbox" {
		t.Fatalf("StatusText = %q, want Starting sandbox", m.StatusText)
	}

	// Prompt submission is gated while initiating
	updated, submitCmd := m.Update(component.InputSubmitMsg{Value: "hello"})
	m = updated.(BasicStateModel)
	if submitCmd != nil || m.Receiving {
		t.Fatalf("expected prompt gated while sandbox initiating, got cmd=%v receiving=%v", submitCmd != nil, m.Receiving)
	}

	// Pressing Esc invokes HubClient.SandboxCancel()
	updated, escCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if escCmd == nil {
		t.Fatal("expected Esc to return sandbox cancel cmd")
	}
	_ = escCmd()
	if !cancelCalled {
		t.Fatal("expected Esc to call HubClient.SandboxCancel()")
	}

	// Terminal SandboxStateCanceled unlocks prompt submission
	updated, _ = m.Update(agentEventMsg{
		event: &agent.Event{
			Kind: agent.EventKindSandboxStatus,
			SandboxStatus: &agent.SandboxStatusEvent{
				ID:    "init-1",
				Label: "Go Dev (Light Sandbox)",
				State: agent.SandboxStateCanceled,
				Text:  "Sandbox initiation canceled",
			},
		},
	})
	m = updated.(BasicStateModel)
	if m.GlobalState.isSandboxInitiating() {
		t.Fatal("expected isSandboxInitiating() == false after canceled")
	}
}

type sandboxCancelSpyClient struct {
	browserFlowTestClient
	onCancel func()
}

func (c *sandboxCancelSpyClient) SandboxCancel() error {
	if c.onCancel != nil {
		c.onCancel()
	}
	return nil
}

func TestBasicStateModelCursorBlinkAndTitleSyncDoNotFlickerOutputBottom(t *testing.T) {
	m := NewBasicStateModel("")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	m = updated.(BasicStateModel)

	var sb strings.Builder
	for i := 1; i <= 30; i++ {
		sb.WriteString("streaming line\n")
	}
	sb.WriteString("LAST-STREAM-LINE")
	if err := m.OutputBox.BeginTurn("turn-1"); err != nil {
		t.Fatalf("begin turn: %v", err)
	}
	if err := m.OutputBox.AppendEvent(&agent.Event{
		TurnID:  "turn-1",
		Type:    agent.EventTypeText,
		Phase:   agent.TurnPhaseStreamingText,
		Content: sb.String(),
	}); err != nil {
		t.Fatalf("append event: %v", err)
	}

	initialOffset := m.OutputBox.Viewport.YOffset

	// Send a non-layout message (mirrors cursor.BlinkMsg falling through to FocusInputBox).
	type dummyBlinkMsg struct{}
	updated, _ = m.Update(dummyBlinkMsg{})
	m = updated.(BasicStateModel)

	if m.OutputBox.Viewport.YOffset != initialOffset {
		t.Fatalf("YOffset changed on non-layout message: got %d, want %d", m.OutputBox.Viewport.YOffset, initialOffset)
	}
	viewLines := strings.Split(ansi.Strip(m.OutputBox.View()), "\n")
	if len(viewLines) < 2 || strings.TrimSpace(viewLines[len(viewLines)-1]) != "" || strings.TrimSpace(viewLines[len(viewLines)-2]) != "LAST-STREAM-LINE" {
		t.Fatalf("last two output rows after blink = %q / %q, want %q / %q", viewLines[len(viewLines)-2], viewLines[len(viewLines)-1], "LAST-STREAM-LINE", "")
	}

	// Trigger title arrival via hubSessionStatusMsg and confirm bottom stays pinned.
	updated, _ = m.Update(hubSessionStatusMsg{Title: "Generated Title"})
	m = updated.(BasicStateModel)
	if !m.OutputBox.Viewport.AtBottom() {
		t.Fatal("expected viewport to remain at bottom after hubSessionStatusMsg sets title")
	}
	viewLines = strings.Split(ansi.Strip(m.OutputBox.View()), "\n")
	if len(viewLines) < 2 || strings.TrimSpace(viewLines[len(viewLines)-1]) != "" || strings.TrimSpace(viewLines[len(viewLines)-2]) != "LAST-STREAM-LINE" {
		t.Fatalf("last two output rows after title update = %q / %q, want %q / %q", viewLines[len(viewLines)-2], viewLines[len(viewLines)-1], "LAST-STREAM-LINE", "")
	}
}

func TestBasicStateModelInputBoxAutoGrowsOnSoftWrapAndShrinksBack(t *testing.T) {
	m := NewBasicStateModel("")
	// Width 60 with sidebar gives a narrow main pane so typing wraps quickly; Height 30 gives cap available/2 = 15.
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	m = updated.(BasicStateModel)
	initialHeight := m.InputBox.Height
	if initialHeight != 3 {
		t.Fatalf("initial InputBox.Height = %d, want 3", initialHeight)
	}

	// Type a long single-line prompt (no \n / Ctrl+J) that wraps across multiple visual rows.
	longText := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma tau"
	for _, r := range longText {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(BasicStateModel)
	}
	if strings.Contains(m.InputBox.Value(), "\n") {
		t.Fatalf("unexpected newline in typed draft: %q", m.InputBox.Value())
	}
	if m.InputBox.Height <= initialHeight {
		t.Fatalf("InputBox.Height did not auto-grow on soft-wrap: got %d, initial %d", m.InputBox.Height, initialHeight)
	}
	grownView := ansi.Strip(m.InputBox.View())
	if !strings.Contains(grownView, "alpha") || !strings.Contains(grownView, "tau") {
		t.Fatalf("soft-wrapped input box hid first or last wrapped line:\n%s", grownView)
	}
	grownHeight := m.InputBox.Height

	// Widening the terminal should shrink the input box as wrapped lines unwrap.
	updated, _ = m.Update(tea.WindowSizeMsg{Width: 180, Height: 30})
	m = updated.(BasicStateModel)
	if m.InputBox.Height >= grownHeight {
		t.Fatalf("InputBox.Height did not shrink after widening terminal: got %d, was %d", m.InputBox.Height, grownHeight)
	}

	// Narrow back, then delete text via SetInput("") / backspace and verify it shrinks back to initial height.
	updated, _ = m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	m = updated.(BasicStateModel)
	for range len(longText) {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
		m = updated.(BasicStateModel)
	}
	if m.InputBox.Height != initialHeight {
		t.Fatalf("InputBox.Height after deleting wrapped text = %d, want %d", m.InputBox.Height, initialHeight)
	}
}

func TestBasicStateModelProviderWaitingStatusMorphsAndDisappears(t *testing.T) {
	m := NewBasicStateModel("")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	start := time.Date(2026, 12, 5, 10, 30, 0, 0, time.Local)
	now := start
	m.nowFunc = func() time.Time { return now }
	m.Receiving = true
	m.ActiveTurnID = "turn-1"
	m.TurnPhase = agent.TurnPhaseConnecting
	m.LastActivity = start
	m.updateTurnStatus(start.Add(2 * time.Second))
	if m.OutputBox.LiveStatus != "Connecting..." {
		t.Fatalf("LiveStatus at 2s = %q, want %q", m.OutputBox.LiveStatus, "Connecting...")
	}

	// Activity tick at +5s morphs to include elapsed duration.
	updated, _ = m.Update(activityTickMsg(start.Add(5 * time.Second)))
	m = updated.(BasicStateModel)
	if m.OutputBox.LiveStatus != "Connecting... 5s" {
		t.Fatalf("LiveStatus at 5s = %q, want %q", m.OutputBox.LiveStatus, "Connecting... 5s")
	}

	// Sending prompt shows upload size.
	now = start.Add(6 * time.Second)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeOperation,
		Phase:      agent.TurnPhaseSendingRequest,
		Detail:     "prompt (18 KB)",
		OccurredAt: start.Add(6 * time.Second),
	}})
	m = updated.(BasicStateModel)
	if m.OutputBox.LiveStatus != "↑ Sending prompt (18 KB)..." {
		t.Fatalf("LiveStatus while sending = %q", m.OutputBox.LiveStatus)
	}

	// Evaluating context shows token estimate and elapsed seconds.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeOperation,
		Phase:      agent.TurnPhaseEvaluatingContext,
		Detail:     "12k tok",
		OccurredAt: start.Add(6 * time.Second),
	}})
	m = updated.(BasicStateModel)
	m.updateTurnStatus(start.Add(9 * time.Second))
	if m.OutputBox.LiveStatus != "◌ Evaluating context (12k tok)... 3s" {
		t.Fatalf("LiveStatus while evaluating context = %q", m.OutputBox.LiveStatus)
	}

	// TurnPhaseNoRecentActivity at +10s after last activity morphs without adding a persisted notice.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeOperation,
		Phase:      agent.TurnPhaseNoRecentActivity,
		Detail:     "10s",
		OccurredAt: start.Add(16 * time.Second),
	}})
	m = updated.(BasicStateModel)
	m.updateTurnStatus(start.Add(16 * time.Second))
	if m.OutputBox.LiveStatus != "⚠ Waiting for provider... 10s" {
		t.Fatalf("LiveStatus at 10s = %q, want %q", m.OutputBox.LiveStatus, "⚠ Waiting for provider... 10s")
	}

	// Checking reachability keeps the elapsed timer visible.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeOperation,
		Phase:      agent.TurnPhaseCheckingProvider,
		OccurredAt: start.Add(17 * time.Second),
	}})
	m = updated.(BasicStateModel)
	m.updateTurnStatus(start.Add(17 * time.Second))
	if m.OutputBox.LiveStatus != "⚠ Waiting for provider (checking reachability)... 11s" {
		t.Fatalf("LiveStatus while checking = %q", m.OutputBox.LiveStatus)
	}

	// Provider reachable shows local HH:MM timestamp AND elapsed timer.
	reachableAt := time.Date(2026, 12, 5, 10, 30, 18, 0, time.Local)
	now = reachableAt
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeOperation,
		Phase:      agent.TurnPhaseProviderReachable,
		OccurredAt: reachableAt,
	}})
	m = updated.(BasicStateModel)
	m.updateTurnStatus(start.Add(18 * time.Second))
	wantReachable := "⚠ Waiting for provider (reachable at 10:30)... 12s"
	if m.OutputBox.LiveStatus != wantReachable {
		t.Fatalf("LiveStatus when reachable = %q, want %q", m.OutputBox.LiveStatus, wantReachable)
	}

	// Streaming tool call shows tool name immediately and accumulates argument bytes,
	// preserving name across empty-detail deltas and resetting when switching tools.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeToolCallRequest,
		Phase:      agent.TurnPhaseStreamingToolCall,
		Detail:     "write_file",
		OccurredAt: start.Add(19 * time.Second),
	}})
	m = updated.(BasicStateModel)
	if m.OutputBox.LiveStatus != "↓ Preparing write_file..." {
		t.Fatalf("LiveStatus on first tool delta = %q", m.OutputBox.LiveStatus)
	}
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:     "turn-1",
		Type:       agent.EventTypeToolCallRequest,
		Phase:      agent.TurnPhaseStreamingToolCall,
		Content:    strings.Repeat("a", 2048),
		OccurredAt: start.Add(20 * time.Second),
	}})
	m = updated.(BasicStateModel)
	if m.OutputBox.LiveStatus != "↓ Preparing write_file... 2.0 KB" {
		t.Fatalf("LiveStatus while streaming tool args = %q", m.OutputBox.LiveStatus)
	}

	// Verify none of the waiting/sending/evaluating messages were persisted into the transcript.
	if items := m.OutputBox.Transcript.Snapshot().Items; len(items) != 0 {
		t.Fatalf("expected 0 persisted transcript items for live status phases, got %+v", items)
	}

	// Once reasoning starts, the ephemeral live status widget disappears (Option B)
	// because reasoning has its own persistent widget in the output box.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		TurnID:       "turn-1",
		GenerationID: "gen-1",
		Type:         agent.EventTypeReasoning,
		Phase:        agent.TurnPhaseStreamingReasoning,
		Content:      "analyzing",
		OccurredAt:   start.Add(21 * time.Second),
	}})
	m = updated.(BasicStateModel)
	if m.OutputBox.LiveStatus != "" || m.ToolCallBytes != 0 {
		t.Fatalf("LiveStatus during reasoning = %q bytes=%d, want empty/0", m.OutputBox.LiveStatus, m.ToolCallBytes)
	}
	if !m.ProviderReachableAt.IsZero() {
		t.Fatalf("ProviderReachableAt should reset once streaming resumes, got %v", m.ProviderReachableAt)
	}
	if visible := ansi.Strip(m.OutputBox.Content); strings.Contains(visible, "Waiting for provider") || !strings.Contains(visible, "Thinking...") {
		t.Fatalf("output should show Thinking widget without Waiting for provider: %q", visible)
	}
}

func TestBasicStateModelModelSwitchMorphsSingleWidgetAndDropsUserCancel(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Start model switch -> opens a single running stateful notice.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: "req-switch-1",
			Name:      agent.CommandModel,
			Status:    agent.CommandStatusAccepted,
			Message:   "model change started",
		},
	}})
	m = updated.(BasicStateModel)
	items := m.OutputBox.Transcript.Snapshot().Items
	if len(items) != 1 || !items[0].Stateful || items[0].State != transcript.StateRunning || items[0].Text != "model change started" {
		t.Fatalf("items after start = %+v, want 1 running stateful notice", items)
	}

	// Complete model switch -> morphs the same notice in-place with from -> to record.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: "req-switch-1",
			Name:      agent.CommandModel,
			Status:    agent.CommandStatusSucceeded,
			Message:   "Model switched: gpt-4o (OpenAI) → claude-sonnet-4 (Anthropic)",
		},
	}})
	m = updated.(BasicStateModel)
	items = m.OutputBox.Transcript.Snapshot().Items
	if len(items) != 1 {
		t.Fatalf("items after switch = %d, want 1 morphed item: %+v", len(items), items)
	}
	if !items[0].Stateful || items[0].State != transcript.StateSucceeded || items[0].Text != "Model switched: gpt-4o (OpenAI) → claude-sonnet-4 (Anthropic)" {
		t.Fatalf("morphed item = %+v", items[0])
	}
	if visible := ansi.Strip(m.OutputBox.Content); !strings.Contains(visible, "● Model switched: gpt-4o (OpenAI) → claude-sonnet-4 (Anthropic)") || strings.Contains(visible, "model change started") {
		t.Fatalf("output did not morph cleanly: %q", visible)
	}

	// User-initiated cancel leaves no record in the transcript.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: "req-cancel-1",
			Name:      agent.CommandModel,
			Status:    agent.CommandStatusPending,
			Message:   "model change will apply after the current operation",
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindCommand,
		Command: &agent.CommandEvent{
			RequestID: "req-cancel-1",
			Name:      agent.CommandModel,
			Status:    agent.CommandStatusCanceled,
			Message:   "model selection canceled",
		},
	}})
	m = updated.(BasicStateModel)
	if items := m.OutputBox.Transcript.Snapshot().Items; len(items) != 1 {
		t.Fatalf("user-canceled model switch should leave no extra transcript item, got %+v", items)
	}
}

type subagentControlTestClient struct {
	*browserFlowTestClient
	terminatedID     string
	terminatedReason string
	backgroundedID   string
}

func (c *subagentControlTestClient) TerminateSubagent(subagentID, reason string) error {
	c.terminatedID = subagentID
	c.terminatedReason = reason
	return nil
}

func (c *subagentControlTestClient) BackgroundSubagent(subagentID string) (bool, error) {
	c.backgroundedID = subagentID
	return true, nil
}

func TestBackgroundStatusLineAndDrawerNavigation(t *testing.T) {
	client := &subagentControlTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = updated.(BasicStateModel)

	// No subagents or background bash -> status bar hidden.
	if m.backgroundBarHeight() != 0 {
		t.Fatalf("backgroundBarHeight with no items = %d, want 0", m.backgroundBarHeight())
	}

	// Add 2 subagents (1 running, 1 done) and 1 background bash job (running).
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-1",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-1", Name: "researcher", Status: agent.SubagentStatusRunning, Background: false,
			Setup: &agent.SubagentSetup{
				ProfileName: "researcher", ModelID: "gpt-5", ProviderName: "OpenAI",
				TaskDescription: "Inspect repo", Prompt: "Check pkg/hub", AllowedTools: []string{"read"},
			},
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-2",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-2", Name: "reviewer", Status: agent.SubagentStatusSucceeded, Background: true,
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID: "bash-1", CallID: "call-bash-1", Command: "sleep 60",
			Description: "Long build", State: "running", Background: true,
			StartedAt: time.Now(),
		},
	}})
	m = updated.(BasicStateModel)

	view := ansi.Strip(m.View())
	if !strings.Contains(view, "1 subagent, 1 bash") {
		t.Fatalf("expected compact footer background summary in view:\n%s", view)
	}
	if strings.Contains(view, "? help") || strings.Contains(view, "Ctrl+A Bg") || strings.Contains(view, "Ctrl+F Focus") {
		t.Fatalf("footer should not contain removed shortcut hints:\n%s", view)
	}
	if strings.Contains(view, "2 subagents") || strings.Contains(view, "[#1 researcher") {
		t.Fatalf("status line should show only running counts and no top tab bar:\n%s", view)
	}

	// Pressing Down from empty input box opens the drawer on Subagents tab (active-only by default).
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	if !m.BackgroundDrawerOpen || m.Focus != FocusBackgroundDrawer || m.BackgroundDrawerIndex != 0 || m.BackgroundDrawerTab != bgDrawerTabSubagents || m.BackgroundDrawerShowEnded {
		t.Fatalf("Down from empty input did not open drawer on Subagents tab: open=%t focus=%v idx=%d tab=%v showEnded=%t",
			m.BackgroundDrawerOpen, m.Focus, m.BackgroundDrawerIndex, m.BackgroundDrawerTab, m.BackgroundDrawerShowEnded)
	}
	drawerView := ansi.Strip(m.View())
	if !strings.Contains(drawerView, "[Subagents (1)]") || !strings.Contains(drawerView, "Bash (1)") || !strings.Contains(drawerView, "researcher") || strings.Contains(drawerView, "reviewer") {
		t.Fatalf("Subagents tab active-only drawer view mismatch:\n%s", drawerView)
	}

	// Ctrl+A appends ended subagents BELOW active ones without hiding active ones.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = updated.(BasicStateModel)
	if !m.BackgroundDrawerShowEnded {
		t.Fatal("Ctrl+A did not enable BackgroundDrawerShowEnded")
	}
	items := m.backgroundDrawerItems()
	if len(items) != 2 || items[0].SubagentID != "sub-1" || items[1].SubagentID != "sub-2" {
		t.Fatalf("Ctrl+A items = %+v, want active sub-1 first then ended sub-2 below", items)
	}
	// Ctrl+A again hides ended items.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerShowEnded || len(m.backgroundDrawerItems()) != 1 {
		t.Fatalf("second Ctrl+A did not hide ended items: showEnded=%t len=%d", m.BackgroundDrawerShowEnded, len(m.backgroundDrawerItems()))
	}

	// Up from index 0 closes drawer and returns focus to InputBox.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerOpen || m.Focus != FocusInputBox {
		t.Fatalf("Up at index 0 did not return to InputBox: open=%t focus=%v", m.BackgroundDrawerOpen, m.Focus)
	}

	// Multi-line unsent prompt: Down from line 0 moves to line 1 (does NOT open drawer yet);
	// Down from last line opens drawer.
	m.InputBox.SetValue("line one\nline two")
	m.InputBox.CursorToInputStart()
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerOpen {
		t.Fatal("Down from first line of multi-line prompt should move cursor, not open drawer")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	if !m.BackgroundDrawerOpen || m.Focus != FocusBackgroundDrawer {
		t.Fatalf("Down from last line of multi-line prompt did not open drawer: open=%t focus=%v", m.BackgroundDrawerOpen, m.Focus)
	}

	// Esc closes drawer and returns to InputBox.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerOpen || m.Focus != FocusInputBox {
		t.Fatalf("Esc did not close drawer: open=%t focus=%v", m.BackgroundDrawerOpen, m.Focus)
	}

	// Prompt history navigation (PromptHistoryIndex >= 0) must NOT be hijacked by drawer.
	m.PromptHistory = []db.PromptHistory{{ID: 1, Content: "first prompt"}, {ID: 2, Content: "second prompt"}}
	m.InputBox.SetValue("")
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(BasicStateModel)
	if m.PromptHistoryIndex < 0 {
		t.Fatalf("Up did not enter prompt history: idx=%d", m.PromptHistoryIndex)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerOpen {
		t.Fatal("Down while navigating prompt history hijacked into background drawer")
	}

	// Slash palette open must NOT be hijacked by drawer.
	m.syncAgentCommands()
	m.InputBox.SetValue("/")
	m.resize(m.ViewWidth, m.ViewHeight)
	if m.InputBox.PaletteRows() == 0 {
		t.Fatal("expected slash palette to be open")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerOpen {
		t.Fatal("Down while slash palette open hijacked into background drawer")
	}

	// Open drawer, switch to Bash tab with Right arrow, press Enter to open BashModal.
	m.resetPromptHistoryNavigation()
	m.InputBox.SetValue("")
	m.resize(m.ViewWidth, m.ViewHeight)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}) // open drawer (Subagents tab)
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight}) // switch to Bash tab
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerTab != bgDrawerTabBash {
		t.Fatalf("Right arrow did not switch to Bash tab: tab=%v", m.BackgroundDrawerTab)
	}
	if bashView := ansi.Strip(m.View()); !strings.Contains(bashView, "[Bash (1)]") || !strings.Contains(bashView, "Long build") {
		t.Fatalf("Bash tab view mismatch:\n%s", bashView)
	}
	// Enter on bash item opens Focus Mode focused on the bash widget.
	fsModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs, ok := fsModel.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Enter on bash item returned %T, want FullScreenOutputStateModel", fsModel)
	}
	if fs.ActiveTabID != "" {
		t.Fatalf("Enter on bash item switched away from primary tab: %q", fs.ActiveTabID)
	}
	// Esc returns from Focus Mode to BasicStateModel.
	backModel, _ := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m, ok = backModel.(BasicStateModel)
	if !ok {
		t.Fatalf("Esc from Focus Mode returned %T, want BasicStateModel", backModel)
	}

	// Reopen drawer, press Ctrl+A to show ended, select finished subagent (idx 1 = sub-2), press 'd' to dismiss it.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	m = updated.(BasicStateModel)
	if len(m.VisibleSubagents()) != 1 || m.VisibleSubagents()[0].ID != "sub-1" {
		t.Fatalf("d in drawer did not dismiss finished subagent: visible=%+v", m.VisibleSubagents())
	}

	// Open subagent view with Enter on index 0 (sub-1) -> enters unified Focus Mode.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs, ok = updated.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Enter on subagent returned %T, want FullScreenOutputStateModel (Focus Mode)", updated)
	}
	if fs.ActiveTabID != "sub-1" || !fs.OutputBox.ShowFocusIndicator {
		t.Fatalf("Enter on subagent did not open Focus Mode: active=%q showFocus=%t", fs.ActiveTabID, fs.OutputBox.ShowFocusIndicator)
	}
}

func TestBackgroundDrawerZeroRunningHiddenStatusLineAndCtrlAEnded(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Only ended subagent and ended background bash exist (0 running).
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-done",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-done", Name: "researcher", Status: agent.SubagentStatusSucceeded, Background: true,
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID: "bash-done", CallID: "call-bash-done", Command: "echo ok",
			Description: "Finished build", State: "succeeded", Background: true,
			StartedAt: time.Now(),
		},
	}})
	m = updated.(BasicStateModel)

	// Background summary in footer is empty when 0 are running, and drawer height is 0 when closed.
	if m.backgroundBarHeight() != 0 || m.footerBackgroundSummary() != "" {
		t.Fatalf("expected hidden background summary when 0 running: height=%d summary=%q", m.backgroundBarHeight(), m.footerBackgroundSummary())
	}

	// Pressing Down still opens the drawer showing empty-state + Ctrl+A hint.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	if !m.BackgroundDrawerOpen || m.Focus != FocusBackgroundDrawer {
		t.Fatalf("Down with 0 running did not open drawer: open=%t focus=%v", m.BackgroundDrawerOpen, m.Focus)
	}
	emptyView := ansi.Strip(m.View())
	if !strings.Contains(emptyView, "No active subagents — press Ctrl+A to show ended (1)") {
		t.Fatalf("expected empty-state Ctrl+A hint:\n%s", emptyView)
	}

	// Up from empty active list closes drawer and returns focus to InputBox.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerOpen || m.Focus != FocusInputBox {
		t.Fatalf("Up from empty active list did not return to InputBox: open=%t focus=%v", m.BackgroundDrawerOpen, m.Focus)
	}

	// Reopen, press Ctrl+A to reveal ended subagent, switch to Bash tab with Left to see ended bash.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = updated.(BasicStateModel)
	if items := m.backgroundDrawerItems(); len(items) != 1 || items[0].SubagentID != "sub-done" {
		t.Fatalf("Ctrl+A on Subagents tab items = %+v, want sub-done", items)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = updated.(BasicStateModel)
	if m.BackgroundDrawerTab != bgDrawerTabBash {
		t.Fatalf("Left did not switch to Bash tab: tab=%v", m.BackgroundDrawerTab)
	}
	if items := m.backgroundDrawerItems(); len(items) != 1 || items[0].JobID != "bash-done" {
		t.Fatalf("Bash tab with Ctrl+A items = %+v, want bash-done", items)
	}
}

func TestSubagentViewInputlessShortcutsAndControls(t *testing.T) {
	client := &subagentControlTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = updated.(BasicStateModel)

	// Spawn foreground running subagent with setup block, and a second finished subagent.
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-run",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-run", Name: "researcher", Status: agent.SubagentStatusRunning, Background: false,
			Setup: &agent.SubagentSetup{
				ProfileName: "researcher", ModelID: "gpt-5", ProviderName: "OpenAI",
				ContextSize: 128000, Prompt: "Audit pkg/hub", AllowedTools: []string{"glob", "read"},
			},
		},
	}})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-done",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-done", Name: "reviewer", Status: agent.SubagentStatusSucceeded, Background: true,
		},
	}})
	m = updated.(BasicStateModel)

	// Ctrl+N on Primary routes directly into Focus Mode viewing sub-run.
	fsModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs, ok := fsModel.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+N on Primary returned %T, want FullScreenOutputStateModel", fsModel)
	}
	if fs.ActiveTabID != "sub-run" || !fs.OutputBox.Focused {
		t.Fatalf("subagent Focus Mode did not focus sub-run OutputBox: tab=%q outFocused=%t", fs.ActiveTabID, fs.OutputBox.Focused)
	}
	view := ansi.Strip(fs.View())
	for _, want := range []string{
		"Subagent: researcher [running fg]",
		"● Subagent Setup",
		"Audit pkg/hub",
		"[x] Stop",
		"[b] Background",
		"[Esc] Back",
		"[←/→] Switch",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("subagent Focus Mode view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Type a message") {
		t.Fatalf("subagent Focus Mode should hide InputBox:\n%s", view)
	}

	// Enter on Line 0 of Subagent Setup toggles the collapsible Subagent Setup block.
	fs.OutputBox.FocusFirstRow()
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs = updated.(FullScreenOutputStateModel)
	if collapsed := ansi.Strip(fs.OutputBox.Content); !strings.Contains(collapsed, "● Subagent Audit pkg/hub") || strings.Contains(collapsed, "128k ctx") {
		t.Fatalf("Enter in subagent Focus Mode did not collapse setup block:\n%s", collapsed)
	}

	// 'b' calls BackgroundSubagent.
	updated, bgCmd := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}})
	fs = updated.(FullScreenOutputStateModel)
	if bgCmd == nil {
		t.Fatal("'b' on foreground running subagent returned nil cmd")
	}
	updated, _ = fs.Update(bgCmd())
	fs = updated.(FullScreenOutputStateModel)
	if client.backgroundedID != "sub-run" {
		t.Fatalf("BackgroundSubagent called with %q, want sub-run", client.backgroundedID)
	}
	if strings.Contains(ansi.Strip(fs.View()), "[b] Background") {
		t.Fatalf("already-backgrounded subagent should hide [b] Background shortcut")
	}

	// First 'x' arms 2s confirmation; second 'x' invokes TerminateSubagent.
	updated, stopCmd := fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	fs = updated.(FullScreenOutputStateModel)
	if stopCmd != nil || client.terminatedID != "" {
		t.Fatal("first 'x' should only arm confirmation, not terminate immediately")
	}
	if !strings.Contains(ansi.Strip(fs.View()), "Press [x] again to stop researcher") {
		t.Fatalf("confirmation prompt missing after first 'x':\n%s", ansi.Strip(fs.View()))
	}
	updated, stopCmd = fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	fs = updated.(FullScreenOutputStateModel)
	if stopCmd == nil {
		t.Fatal("second 'x' did not return terminate cmd")
	}
	updated, _ = fs.Update(stopCmd())
	fs = updated.(FullScreenOutputStateModel)
	if client.terminatedID != "sub-run" {
		t.Fatalf("TerminateSubagent called with %q, want sub-run", client.terminatedID)
	}

	// Right arrow switches to sub-done (finished subagent).
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRight})
	fs = updated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-done" {
		t.Fatalf("Right arrow did not switch to sub-done: active=%q", fs.ActiveTabID)
	}
	doneView := ansi.Strip(fs.View())
	if !strings.Contains(doneView, "[d] Dismiss") || strings.Contains(doneView, "[x] Stop") {
		t.Fatalf("finished subagent action bar mismatch:\n%s", doneView)
	}

	// 'd' dismisses finished subagent and returns to Primary BasicStateModel with InputBox focused.
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	back, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("'d' returned %T, want BasicStateModel", updated)
	}
	if back.ActiveTabID != "" || back.Focus != FocusInputBox || back.OutputBox.Focused {
		t.Fatalf("d did not return to Primary with InputBox focus: active=%q focus=%v outFocused=%t", back.ActiveTabID, back.Focus, back.OutputBox.Focused)
	}
	if len(back.VisibleSubagents()) != 1 {
		t.Fatalf("VisibleSubagents after dismiss = %d, want 1", len(back.VisibleSubagents()))
	}

	// Re-enter sub-run via Ctrl+N and press Esc -> returns to Primary BasicStateModel with InputBox focused.
	fsModel, _ = back.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs = fsModel.(FullScreenOutputStateModel)
	updated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	back = updated.(BasicStateModel)
	if back.ActiveTabID != "" || back.Focus != FocusInputBox || back.OutputBox.Focused {
		t.Fatalf("Esc did not return to Primary with InputBox focus: active=%q focus=%v outFocused=%t", back.ActiveTabID, back.Focus, back.OutputBox.Focused)
	}

	// Viewer role hides mutating [x] Stop and [b] Background shortcuts in Focus Mode.
	back.SessionRole = "viewer"
	back.Subagents[0].Background = false
	fsModel, _ = back.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs = fsModel.(FullScreenOutputStateModel)
	viewerView := ansi.Strip(fs.View())
	if strings.Contains(viewerView, "[x] Stop") || strings.Contains(viewerView, "[b] Background") {
		t.Fatalf("viewer subagent view should hide Stop/Background shortcuts:\n%s", viewerView)
	}
}

func TestSubagentFullScreenRoundTripPreservesFocusAndTitle(t *testing.T) {
	m := NewBasicStateModel()
	m.SessionTitle = "Primary Session"
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = updated.(BasicStateModel)

	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-fs",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-fs", Name: "researcher", Status: agent.SubagentStatusRunning,
		},
	}})
	m = updated.(BasicStateModel)

	// Ctrl+N on Primary enters FullScreenOutputStateModel directly on sub-fs with subagent title.
	fsModel, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs, ok := fsModel.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Ctrl+N returned %T, want FullScreenOutputStateModel", fsModel)
	}
	if fs.OutputBox.Title != "Subagent: researcher [running]" {
		t.Fatalf("full-screen subagent title = %q, want Subagent: researcher [running]", fs.OutputBox.Title)
	}
	// Tick in full-screen must not overwrite subagent title with SessionTitle.
	fsUpdated, _ := fs.Update(activityTickMsg(time.Now()))
	fs = fsUpdated.(FullScreenOutputStateModel)
	if fs.OutputBox.Title != "Subagent: researcher [running]" {
		t.Fatalf("full-screen title after tick = %q, want Subagent: researcher [running]", fs.OutputBox.Title)
	}

	// Esc from subagent Focus Mode returns to Primary BasicStateModel with InputBox focused.
	backModel, _ := fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	back, ok := backModel.(BasicStateModel)
	if !ok {
		t.Fatalf("Esc from full-screen returned %T, want BasicStateModel", backModel)
	}
	if back.ActiveTabID != "" || back.Focus != FocusInputBox || back.OutputBox.Focused || back.OutputBox.Title != "Primary Session" {
		t.Fatalf("round-trip primary state = tab:%q focus:%v outFocused:%t title:%q", back.ActiveTabID, back.Focus, back.OutputBox.Focused, back.OutputBox.Title)
	}

	// Re-enter Focus Mode from primary, cycle to subagent and back to primary with Ctrl+N, then Esc back to BasicStateModel.
	fsModel, _ = back.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	fs = fsModel.(FullScreenOutputStateModel)
	fsUpdated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs = fsUpdated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "sub-fs" || fs.OutputBox.Title != "Subagent: researcher [running]" {
		t.Fatalf("full-screen cycle to subagent = tab:%q title:%q", fs.ActiveTabID, fs.OutputBox.Title)
	}
	fsUpdated, _ = fs.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	fs = fsUpdated.(FullScreenOutputStateModel)
	if fs.ActiveTabID != "" || fs.OutputBox.Title != "Primary Session" {
		t.Fatalf("full-screen cycle to primary = tab:%q title:%q", fs.ActiveTabID, fs.OutputBox.Title)
	}
	backModel, _ = fs.Update(tea.KeyMsg{Type: tea.KeyEsc})
	back = backModel.(BasicStateModel)
	if back.ActiveTabID != "" || back.Focus != FocusInputBox || back.OutputBox.Focused || back.OutputBox.Title != "Primary Session" {
		t.Fatalf("round-trip primary state = tab:%q focus:%v outFocused:%t title:%q", back.ActiveTabID, back.Focus, back.OutputBox.Focused, back.OutputBox.Title)
	}
}

func TestCompactChromeAndDrawerNarrowTruncationFitsWidth(t *testing.T) {
	m := NewBasicStateModel()
	m.ModelID = "very-long-model-identifier-for-truncation"
	m.ProviderName = "Very Long Provider Name"
	m.ExecutorLabel = "container-sandbox"
	m.Receiving = true
	m.statusActive = true
	m.StatusText = "Streaming a very long status message"
	m.APIStatusText = "Active · 12s"
	m.peekToken = "a very long streamed token preview that should truncate cleanly"
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: 24})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-narrow",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-narrow", Name: "very-long-subagent-profile-name", Status: agent.SubagentStatusRunning,
			Setup: &agent.SubagentSetup{TaskDescription: "An extraordinarily verbose task description for truncation testing"},
		},
	}})
	m = updated.(BasicStateModel)

	const narrow = 24
	for name, rendered := range map[string]string{
		"activeStatus": m.activeStatusBarView(narrow),
		"footerBar":    m.footerBarView(narrow),
		"drawer":       m.backgroundDrawerView(narrow),
	} {
		lines := strings.Split(rendered, "\n")
		if (name == "activeStatus" || name == "footerBar") && len(lines) != 1 {
			t.Fatalf("%s wrapped onto %d lines: %q", name, len(lines), ansi.Strip(rendered))
		}
		for _, line := range lines {
			if w := ansi.StringWidth(line); w > narrow {
				t.Fatalf("%s line width = %d > %d: %q", name, w, narrow, ansi.Strip(line))
			}
		}
	}
}

func TestCtrlADrawerOpensBgBashDirectlyInFocusMode(t *testing.T) {
	m := NewBasicStateModel()
	m.MouseMode = true
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = updated.(BasicStateModel)

	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindBash,
		Bash: &agent.BashEvent{
			JobID: "job-bg-1", CallID: "call-bg-1", Command: "tail -f /tmp/log",
			Description: "Follow logs", State: "running", Background: true,
			StartedAt: time.Now(),
		},
	}})
	m = updated.(BasicStateModel)
	if err := m.Conversation.AppendUserMessageForTurn("u1", "turn-bg", "run logs", "", ""); err != nil {
		t.Fatal(err)
	}
	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind:            agent.EventKindTurn,
		TurnID:          "turn-bg",
		GenerationID:    "gen-bg",
		GenerationState: agent.GenerationStateStarted,
		Phase:           agent.TurnPhaseExecutingTool,
		ToolCall: &agent.ToolCallEvent{
			CallID:    "call-bg-1",
			Name:      "bash",
			Arguments: `{"command":"tail -f /tmp/log"}`,
			State:     agent.ToolCallStateStarted,
		},
	}})
	m = updated.(BasicStateModel)

	// Ctrl+A opens the background drawer directly; with only a running bash job it defaults to Bash tab.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = updated.(BasicStateModel)
	if !m.BackgroundDrawerOpen || m.Focus != FocusBackgroundDrawer {
		t.Fatalf("Ctrl+A did not open background drawer: open=%t focus=%v", m.BackgroundDrawerOpen, m.Focus)
	}
	if m.BackgroundDrawerTab != bgDrawerTabBash {
		t.Fatalf("expected Bash tab by default when only bash is running, got %v", m.BackgroundDrawerTab)
	}
	fsModel, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	fs, ok := fsModel.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("Enter on background bash item returned %T, want FullScreenOutputStateModel", fsModel)
	}
	if cmd == nil {
		t.Fatal("expected Focus Mode mouse-enable command when MouseMode=true")
	}
	if fs.ActiveTabID != "" {
		t.Fatalf("background bash Focus Mode should stay on primary tab, got %q", fs.ActiveTabID)
	}
	if !strings.Contains(ansi.Strip(fs.View()), "tail -f /tmp/log") {
		t.Fatalf("Focus Mode view missing focused bash command:\n%s", ansi.Strip(fs.View()))
	}
}

func TestCompleteBrowserAttachResetsDrawerAndSubagentTransientState(t *testing.T) {
	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	m.BackgroundDrawerOpen = true
	m.BackgroundDrawerIndex = 2
	m.BackgroundDrawerTab = bgDrawerTabBash
	m.BackgroundDrawerShowEnded = true
	m.OutputBox.Focused = true
	m.Focus = FocusBackgroundDrawer

	m, _ = m.completeBrowserAttach(sessionBrowserAttachResultMsg{
		Row:    component.SessionBrowserRow{ID: "sess-new", Title: "Fresh Session"},
		Attach: wire.SessionsAttachResult{SessionID: "sess-new", Role: "controller"},
		Window: wire.Window{},
	})
	if m.BackgroundDrawerOpen || m.BackgroundDrawerIndex != 0 || m.BackgroundDrawerTab != bgDrawerTabSubagents || m.BackgroundDrawerShowEnded || m.OutputBox.Focused || m.Focus != FocusInputBox {
		t.Fatalf("session switch leaked transient state: open=%t idx=%d tab=%v showEnded=%t outFocused=%t focus=%v",
			m.BackgroundDrawerOpen, m.BackgroundDrawerIndex, m.BackgroundDrawerTab, m.BackgroundDrawerShowEnded, m.OutputBox.Focused, m.Focus)
	}
}

func TestSubagentControlErrorSurfacesOnActiveSubagentTab(t *testing.T) {
	m := NewBasicStateModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = updated.(BasicStateModel)

	updated, _ = m.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent, SubagentID: "sub-err",
		Subagent: &agent.SubagentEvent{
			SubagentID: "sub-err", Name: "researcher", Status: agent.SubagentStatusRunning,
		},
	}})
	m = updated.(BasicStateModel)
	m.SelectTab("sub-err")
	m.activateCurrentTab()

	updated, _ = m.Update(subagentControlResultMsg{
		subagentID: "sub-err",
		action:     "terminate",
		err:        errors.New("permission denied"),
	})
	m = updated.(BasicStateModel)
	if m.Subagents[0].Error != "permission denied" {
		t.Fatalf("tab.Error = %q, want permission denied", m.Subagents[0].Error)
	}
	if m.StatusText != "Failed" {
		t.Fatalf("StatusText = %q, want Failed when subagent control error is set", m.StatusText)
	}
}

func TestRewindPreviewFocusModeEmitsMouseCmd(t *testing.T) {
	conv := component.NewConversationModel()
	if err := conv.AppendUserMessageForTurn("user-1", "turn-1", "hello", "", ""); err != nil {
		t.Fatal(err)
	}
	rawSnap, err := json.Marshal(conv.Transcript.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	for _, mouseMode := range []bool{true, false} {
		t.Run(fmt.Sprintf("mouseMode=%t", mouseMode), func(t *testing.T) {
			m := NewBasicStateModel()
			m.MouseMode = mouseMode
			updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
			m = updated.(BasicStateModel)
			m.RewindPickerVisible = true

			nextModel, cmd := m.Update(rewindPreviewLoadedMsg{
				entry:   component.RewindPickerEntry{ItemID: "user-1", Prompt: "hello"},
				preview: wire.RewindPreviewResult{Transcript: rawSnap},
			})
			if _, ok := nextModel.(FullScreenOutputStateModel); !ok {
				t.Fatalf("rewindPreviewLoadedMsg returned %T, want FullScreenOutputStateModel", nextModel)
			}
			if mouseMode && cmd == nil {
				t.Fatal("expected enterFocusModeCmd (non-nil) when entering rewind preview with MouseMode=true")
			}
			if !mouseMode && cmd != nil {
				t.Fatal("expected nil command when entering rewind preview with MouseMode=false")
			}
		})
	}
}

func TestCompactChromeFlattensNewlinesToSingleLine(t *testing.T) {
	m := NewBasicStateModel()
	m.ModelID = "gpt-5\npreview"
	m.ProviderName = "OpenAI\r\nInc"
	m.ExecutorLabel = "local\nbox"
	m.statusActive = true
	m.StatusText = "Streaming\nline two"
	m.APIStatusText = "save error:\r\ndisk full\ndetails"
	m.peekToken = "tok1\ntok2"
	m.TokenPeekVisible = true

	for name, rendered := range map[string]string{
		"activeStatus": m.activeStatusBarView(120),
		"footerBar":    m.footerBarView(120),
	} {
		if strings.ContainsAny(rendered, "\r\n") {
			t.Fatalf("%s must flatten newlines to 1 line, got: %q", name, ansi.Strip(rendered))
		}
	}
}

func TestBasicStateModelDoubleCtrlCDQuitAndSingleCtrlCClearInput(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m := NewBasicStateModel("draft line 1\ndraft line 2")
	m.nowFunc = func() time.Time { return now }
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)
	m.paletteSaveActive = true
	m.paletteSavedDraft = "saved"

	// 1. Single Ctrl+C when idle with non-empty InputBox clears InputBox without arming quit.
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if cmd != nil {
		t.Fatalf("single Ctrl+C on non-empty input should return nil cmd, got %v", cmd)
	}
	if m.InputBox.Value() != "" || m.PromptDraft != "" || m.paletteSaveActive {
		t.Fatalf("single Ctrl+C did not clear InputBox/palette state: val=%q draft=%q palette=%v", m.InputBox.Value(), m.PromptDraft, m.paletteSaveActive)
	}
	if m.quitConfirmActive(now) {
		t.Fatal("single Ctrl+C clearing input should not arm quit confirmation")
	}
	if m.InputBox.Height != 3 {
		t.Fatalf("clearing multiline draft did not shrink InputBox back to 3, got %d", m.InputBox.Height)
	}

	// 2. First Ctrl+C on empty InputBox arms Ctrl+C quit confirmation and updates footer.
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if cmd == nil || !m.quitConfirmActive(now) || m.quitConfirmShortcut != "Ctrl+C" {
		t.Fatalf("first Ctrl+C on empty input did not arm Ctrl+C confirm: cmd=%v shortcut=%q", cmd, m.quitConfirmShortcut)
	}
	if got := ansi.Strip(m.footerBarView(100)); !strings.Contains(got, "Press Ctrl+C again to exit") {
		t.Fatalf("footer bar = %q, want Press Ctrl+C again to exit", got)
	}

	// 3. Pressing any other key clears pending quit confirmation and restores footer.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = updated.(BasicStateModel)
	if m.quitConfirmActive(now) || strings.Contains(ansi.Strip(m.footerBarView(100)), "again to exit") {
		t.Fatalf("typing another key did not clear quit confirm: shortcut=%q footer=%q", m.quitConfirmShortcut, ansi.Strip(m.footerBarView(100)))
	}

	// Clear 'x', arm Ctrl+C, then expire via quitConfirmExpiredMsg after 2s.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	now = now.Add(quitConfirmWindow + time.Millisecond)
	updated, _ = m.Update(quitConfirmExpiredMsg{})
	m = updated.(BasicStateModel)
	if m.quitConfirmActive(now) || m.quitConfirmShortcut != "" {
		t.Fatalf("quitConfirmExpiredMsg did not clear expired confirmation: shortcut=%q", m.quitConfirmShortcut)
	}

	// 4. Arm Ctrl+C, then press Ctrl+D -> switches to Ctrl+D confirmation without quitting.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	m = updated.(BasicStateModel)
	if cmd == nil || m.quitConfirmShortcut != "Ctrl+D" {
		t.Fatalf("Ctrl+D after Ctrl+C should arm Ctrl+D, got cmd=%v shortcut=%q", cmd, m.quitConfirmShortcut)
	}
	if got := ansi.Strip(m.footerBarView(100)); !strings.Contains(got, "Press Ctrl+D again to exit") {
		t.Fatalf("footer bar = %q, want Press Ctrl+D again to exit", got)
	}

	// 5. Second Ctrl+D within window quits.
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	if cmd == nil {
		t.Fatal("second Ctrl+D within window should return tea.Quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg on second Ctrl+D, got %T", cmd())
	}
}

type asyncTerminateTestClient struct {
	testAgentClient
	termErr     error
	forceClosed int32
}

func (c *asyncTerminateTestClient) TerminateWithError() error {
	c.terminated++
	return c.termErr
}

func (c *asyncTerminateTestClient) ForceClose() error {
	return nil
}

func TestForceQuitPromptOnStuckCancelOverlaySandboxAndError(t *testing.T) {
	t.Cleanup(ResetForceQuit)

	// 1. Async TerminateWithError failure clears CancelRequested and surfaces SessionError (not masked by "Canceling").
	client := &asyncTerminateTestClient{termErr: errors.New("terminate timed out")}
	m := NewBasicStateModel()
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 100, 30
	m.Agent = client
	m.Receiving = true

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.CancelRequested || cmd == nil {
		t.Fatalf("expected async terminate cmd and CancelRequested=true, got cancel=%v cmd=%v", m.CancelRequested, cmd)
	}
	// While still canceling, pressing Ctrl+C opens Force-Quit [ Yes ] / [ No ] prompt with reason.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.ForceQuitPromptVisible || !m.ForceQuitSelectedYes || !strings.Contains(m.ForceQuitPromptReason, "Cancellation") {
		t.Fatalf("expected ForceQuitPrompt on stuck cancel: visible=%v yes=%v reason=%q", m.ForceQuitPromptVisible, m.ForceQuitSelectedYes, m.ForceQuitPromptReason)
	}
	bar := ansi.Strip(m.footerBarView(100))
	if !strings.Contains(bar, "[ Yes ]") || !strings.Contains(bar, "[ No ]") || !strings.Contains(bar, "Cancellation") {
		t.Fatalf("force-quit footer bar = %q", bar)
	}
	// Toggle to No and press Enter -> dismisses prompt without quitting.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = updated.(BasicStateModel)
	if m.ForceQuitSelectedYes {
		t.Fatal("expected Right to toggle ForceQuitSelectedYes to false")
	}
	updated, quitCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	if m.ForceQuitPromptVisible || quitCmd != nil {
		t.Fatalf("selecting No should dismiss prompt without quitting: visible=%v cmd=%v", m.ForceQuitPromptVisible, quitCmd)
	}

	// Delivering terminateResultMsg{err} clears CancelRequested and shows "Failed" (not "Canceling").
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)
	if m.CancelRequested || m.SessionError == "" || m.StatusText != "Failed" {
		t.Fatalf("after failed terminate: cancel=%v err=%q status=%q", m.CancelRequested, m.SessionError, m.StatusText)
	}

	// 2. Ctrl+C while SessionBrowserVisible reaches top-level gate and opens Force-Quit prompt.
	m.SessionError = ""
	m.Receiving = false
	m.SessionBrowserVisible = true
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	if !m.ForceQuitPromptVisible || !strings.Contains(m.ForceQuitPromptReason, "Waiting for hub response") {
		t.Fatalf("Ctrl+C in SessionBrowser did not open Force-Quit prompt: visible=%v reason=%q", m.ForceQuitPromptVisible, m.ForceQuitPromptReason)
	}

	// Repeated Ctrl+C inside Force-Quit prompt immediately forces quit.
	ResetForceQuit()
	_, quitCmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if quitCmd == nil {
		t.Fatal("repeated Ctrl+C inside Force-Quit prompt must return tea.Quit")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", quitCmd())
	}
	if !WasForceQuit() {
		t.Fatal("expected WasForceQuit() == true after confirmed force quit")
	}

	// 3. hub_disconnected clears CancelRequested so "Canceling" never masks disconnect.
	m.Receiving = true
	m.CancelRequested = true
	m.HubExternal = true
	updated, _ = m.Update(hubSessionStatusMsg{Error: "hub_disconnected"})
	m = updated.(BasicStateModel)
	if m.CancelRequested || m.Receiving || m.StatusText != "Failed" {
		t.Fatalf("hub_disconnected left cancel=%v receiving=%v status=%q", m.CancelRequested, m.Receiving, m.StatusText)
	}

	// 4. Force-Quit [ Yes ] / [ No ] bar is visible in View() when RewindPickerVisible is true.
	m.closeForceQuitPrompt()
	m.SessionBrowserVisible = false
	m.SessionError = ""
	m.RewindPickerVisible = true
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	rewindView := ansi.Strip(m.View())
	if !strings.Contains(rewindView, "[ Yes ]") || !strings.Contains(rewindView, "[ No ]") || !strings.Contains(rewindView, "Waiting for hub response") {
		t.Fatalf("RewindPicker View() missing Force-Quit prompt:\n%s", rewindView)
	}
	m.RewindPickerVisible = false
	m.closeForceQuitPrompt()

	// 5. Force-Quit [ Yes ] / [ No ] bar is reachable and visible in View() when ExecutorsPopupVisible is true during sandbox init.
	m.ExecutorsPopupVisible = true
	m.ensureRuntime().sandboxInitiating = true
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(BasicStateModel)
	execView := ansi.Strip(m.View())
	if !m.ForceQuitPromptVisible || !strings.Contains(execView, "[ Yes ]") || !strings.Contains(execView, "[ No ]") || !strings.Contains(execView, "Sandbox is still starting") {
		t.Fatalf("ExecutorsPopup View() missing Force-Quit prompt (visible=%v):\n%s", m.ForceQuitPromptVisible, execView)
	}
}

func TestPostAttachWatchSessionGapReconciliation(t *testing.T) {
	client := &browserFlowTestClient{}
	m := NewBasicStateModel()
	m.Agent = client
	m.CommandsLoaded = true
	m.Initialized = true
	m.ViewWidth, m.ViewHeight = 120, 40

	// 1. completeBrowserAttach hydrates Receiving=true and sandboxInitiating=true
	// BEFORE WatchSession runs.
	m, postCmd := m.completeBrowserAttach(sessionBrowserAttachResultMsg{
		Row: component.SessionBrowserRow{ID: "sess-gap", Directory: "/work/a", State: wire.SessionStateRunning},
		Attach: wire.SessionsAttachResult{
			SessionID:         "sess-gap",
			Role:              "controller",
			AttachSeq:         5,
			ActiveTurnID:      "turn-1",
			SandboxInitiating: true,
			SandboxInitID:     "sb-1",
		},
	})
	if client.watchedFor != "" {
		t.Fatalf("WatchSession ran before post-attach cmd: %q", client.watchedFor)
	}
	if !m.Receiving || m.ActiveTurnID != "turn-1" || !m.isSandboxInitiating() {
		t.Fatalf("hydrated state mismatch: receiving=%v turn=%q sandbox=%v", m.Receiving, m.ActiveTurnID, m.isSandboxInitiating())
	}
	if postCmd == nil {
		t.Fatal("completeBrowserAttach returned nil postCmd")
	}

	// 2. A hubWatchSessionResultMsg reporting a ring-buffer eviction gap
	// (OldestSeq=20 > FromSeq=5) reconciles both Receiving and sandboxInitiating
	// from the fresh subscribe snapshot.
	updated, _ := m.Update(hubWatchSessionResultMsg{
		SessionID: "sess-gap",
		FromSeq:   5,
		Result: wire.EventsSubscribeResult{
			AttachSeq:         30,
			OldestSeq:         20,
			ActiveTurnID:      "",
			SandboxInitiating: false,
			SandboxInitID:     "",
		},
	})
	m = updated.(BasicStateModel)
	if m.Receiving || m.ActiveTurnID != "" || m.isSandboxInitiating() {
		t.Fatalf("after gap reconciliation: receiving=%v turn=%q sandbox=%v, want all cleared", m.Receiving, m.ActiveTurnID, m.isSandboxInitiating())
	}

	// 3. If a newer live turn event (Seq=31 > AttachSeq=30) already landed
	// before hubWatchSessionResultMsg, gap reconciliation must NOT clobber it.
	evCh := make(chan *agent.Event, 1)
	updated, _ = m.Update(agentEventMsg{
		events: evCh,
		event: &agent.Event{
			Seq:    31,
			Kind:   agent.EventKindTurn,
			TurnID: "turn-live-2",
		},
	})
	m = updated.(BasicStateModel)
	if !m.Receiving || m.ActiveTurnID != "turn-live-2" {
		t.Fatalf("live turn event not applied: receiving=%v turn=%q", m.Receiving, m.ActiveTurnID)
	}
	updated, _ = m.Update(hubWatchSessionResultMsg{
		SessionID: "sess-gap",
		FromSeq:   5,
		Result: wire.EventsSubscribeResult{
			AttachSeq:    30,
			OldestSeq:    20,
			ActiveTurnID: "",
		},
	})
	m = updated.(BasicStateModel)
	if !m.Receiving || m.ActiveTurnID != "turn-live-2" {
		t.Fatalf("stale gap reconciliation clobbered newer live turn: receiving=%v turn=%q", m.Receiving, m.ActiveTurnID)
	}
}
