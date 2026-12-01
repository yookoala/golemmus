package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	sasha "github.com/sashabaranov/go-openai"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
	"gorm.io/gorm"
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

type executorSwitchTestClient struct {
	*testAgentClient
	localKey string
	current  executor.Executor
	switches int
}

func (client *executorSwitchTestClient) LocalSessionKey() string { return client.localKey }
func (client *executorSwitchTestClient) SwitchExecutor(next executor.Executor) error {
	client.current = next
	client.switches++
	return nil
}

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
	model.ViewHeight = 6
	model.refreshSettingsPalette()
	if model.SettingsPalette.Width != 52 || model.SettingsPalette.Height != 6 {
		t.Fatalf("expected refreshed settings palette size 52x6, got %dx%d", model.SettingsPalette.Width, model.SettingsPalette.Height)
	}

	model.resize(120, 4)
	if model.SettingsPalette.Width != 52 || model.SettingsPalette.Height != 4 {
		t.Fatalf("expected resized settings palette width to cap at 52, got %dx%d", model.SettingsPalette.Width, model.SettingsPalette.Height)
	}

	model.resize(40, 4)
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
	wantCommands := append(append([]agent.CommandInfo(nil), client.commands...), agent.CommandInfo{Name: "settings", Description: "Open the settings popup"}, agent.CommandInfo{Name: "executors", Description: "Switch or setup the tool execution environment"})
	if !model.CommandsLoaded || !reflect.DeepEqual(model.InputBox.Commands, wantCommands) {
		t.Fatalf("initial command listing = %+v, loaded=%t", model.InputBox.Commands, model.CommandsLoaded)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteRows() != 5 || !strings.Contains(model.View(), "/models") {
		t.Fatalf("slash command palette did not open: rows=%d view=%q", model.InputBox.PaletteRows(), model.View())
	}
	if model.InputBox.Commands[len(model.InputBox.Commands)-2].Name != "settings" || model.InputBox.Commands[len(model.InputBox.Commands)-1].Name != "executors" {
		t.Fatalf("TUI commands are not last in palette listing in the expected order: %+v", model.InputBox.Commands)
	}
	baseHeight := dynamicInputBoxHeight(30, 1)
	outputHeight := 30 - model.InputBox.Height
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
	wantHeight := min(9-1, max(5, 9/4))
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
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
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
	database, err := db.InitDB(filepath.Join(t.TempDir(), "executors.db"))
	if err != nil {
		t.Fatal(err)
	}
	underlying, err := database.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = underlying.Close() })

	connector := newMockRemoteConnector()
	t.Cleanup(func() { _ = connector.Close() })
	client := &executorSwitchTestClient{testAgentClient: &testAgentClient{}, localKey: "local-session-key"}
	model := NewBasicStateModelWithDB(database)
	model.Agent = client
	model.RemoteConnector = connector
	updated, _ := model.Update(component.InputSubmitMsg{Value: "/executors"})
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
		t.Fatal("setup did not start connector")
	}
	updated, queryCmd := model.Update(connectCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeWorkDir || queryCmd == nil {
		t.Fatalf("initial workdir state = mode:%v query:%t", model.ExecutorsPopup.Mode, queryCmd != nil)
	}
	updated, _ = model.Update(queryCmd())
	model = updated.(BasicStateModel)
	newDirectory := filepath.Join(model.executorFlow.connection.DefaultWorkDir(), "newdir")
	model.ExecutorsPopup.WorkDir = newDirectory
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
	result, err := client.current.ExecuteTool(context.Background(), executor.ToolRequest{
		ToolName: "bash",
		Input:    `{"command":"printf bridge-alive"}`,
	})
	if err != nil || result.Status != "success" || !strings.Contains(result.Stdout, "bridge-alive") {
		t.Fatalf("remote tool after executor switch = %#v, %v", result, err)
	}
	if !strings.Contains(model.Sidebar.View(), "EXECUTOR") || !strings.Contains(model.Sidebar.View(), "test executor (deploy@mock-host)") {
		t.Fatalf("sidebar did not display remote executor: %q", model.Sidebar.View())
	}
	if info, err := os.Stat(newDirectory); err != nil || !info.IsDir() {
		t.Fatalf("remote directory was not created: info=%v err=%v", info, err)
	}
	profiles, err := database.ListRemoteExecutorProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Label() != model.ExecutorLabel {
		t.Fatalf("saved profiles = %+v, err=%v", profiles, err)
	}
	credential, err := database.GetExecutorSessionCredential(client.localKey, profiles[0].ID)
	if err != nil || credential == nil || len(credential.Password) != 32 || credential.WorkDir != newDirectory {
		t.Fatalf("saved session credential = %+v, err=%v", credential, err)
	}
	firstSessionID := credential.RemoteSessionID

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
	if model.ExecutorID != "local" || client.current != nil {
		t.Fatalf("switching local failed: executor=%q client current=%v", model.ExecutorID, client.current)
	}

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
	updated, attachCmd := model.Update(connectCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeConnecting || attachCmd == nil {
		t.Fatalf("saved remote profile did not attempt auto-attach: mode=%v cmd=%t", model.ExecutorsPopup.Mode, attachCmd != nil)
	}
	updated, switchCmd = model.Update(attachCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorsPopup.Mode != component.ExecutorsModeConnecting || switchCmd == nil {
		t.Fatalf("attaching saved session did not proceed to switch: mode=%v cmd=%t", model.ExecutorsPopup.Mode, switchCmd != nil)
	}
	switchResult, ok := switchCmd().(executorSwitchResultMsg)
	if !ok || switchResult.err != nil {
		t.Fatalf("reattach switch result = %#v", switchResult)
	}
	updated, _ = model.Update(switchResult)
	model = updated.(BasicStateModel)
	reattached, err := database.GetExecutorSessionCredential(client.localKey, profiles[0].ID)
	if err != nil || reattached == nil || reattached.RemoteSessionID != firstSessionID || model.ExecutorID != profiles[0].ID {
		t.Fatalf("remote executor did not auto-reattach: credential=%+v executor=%q err=%v", reattached, model.ExecutorID, err)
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

func TestBasicStateModelSessionRestoreReloadsCommandPalette(t *testing.T) {
	model, _, _, handoff := newSessionRestoreViewFixture(t)
	model.Initialized = true
	model.ViewWidth, model.ViewHeight = 100, 30
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	if !model.CommandsLoaded || len(model.InputBox.Commands) == 0 {
		t.Fatal("initial command list was not loaded before restore")
	}
	leased := handoff.Session()
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff}})
	model = updated.(BasicStateModel)
	wantCommands := append(append([]agent.CommandInfo(nil), model.Agent.(interface{ Commands() []agent.CommandInfo }).Commands()...), agent.CommandInfo{Name: "settings", Description: "Open the settings popup"}, agent.CommandInfo{Name: "executors", Description: "Switch or setup the tool execution environment"})
	if !reflect.DeepEqual(model.InputBox.Commands, wantCommands) {
		t.Fatalf("restored input box lost command listing: %+v", model.InputBox.Commands)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteRows() == 0 || !strings.Contains(model.InputBox.View(), "/models") {
		t.Fatalf("palette did not reopen after restore: rows=%d view=%q", model.InputBox.PaletteRows(), model.InputBox.View())
	}
}

func paletteTestCommands() []agent.CommandInfo {
	return []agent.CommandInfo{
		{Name: agent.CommandModel, Description: "Show or switch the active model"},
		{Name: agent.CommandSessions, Description: "List, resume, or delete conversation sessions"},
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

func TestFirstPromptTitleSummaryHoldsAndReleasesOriginalPrompt(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	SetTitleSummarizer(func(prompt string) (string, error) {
		if prompt != "A first question" {
			t.Errorf("summarizer prompt = %q", prompt)
		}
		close(entered)
		<-release
		return "First question", nil
	})
	t.Cleanup(func() { SetTitleSummarizer(nil) })

	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	model.ModelID, model.ProviderName = "qwen3-coder", "llama-remote"
	updated, summarize := model.Update(component.InputSubmitMsg{Value: "A first question"})
	model = updated.(BasicStateModel)
	items := model.Conversation.Transcript.Snapshot().Items
	if summarize == nil || !model.Receiving || len(client.requests) != 0 || len(items) != 1 || items[0].Text != "A first question" {
		t.Fatalf("first prompt was not visible during title summary: receiving=%t requests=%d transcript=%+v", model.Receiving, len(client.requests), items)
	}
	if items[0].Model != "qwen3-coder" || items[0].Provider != "llama-remote" || !strings.Contains(ansi.Strip(model.OutputBox.Content), "A first question") {
		t.Fatalf("submitted prompt metadata/render missing before agent event: item=%+v content=%q", items[0], ansi.Strip(model.OutputBox.Content))
	}

	result := make(chan tea.Msg, 1)
	go func() { result <- summarize() }()
	<-entered
	if len(client.requests) != 0 {
		t.Fatal("agent request was sent before title summary completed")
	}
	close(release)
	updated, send := model.Update(<-result)
	model = updated.(BasicStateModel)
	if model.OutputBox.Title != "First question" || send == nil {
		t.Fatalf("resolved title=%q send command=%t", model.OutputBox.Title, send != nil)
	}
	if msg := send(); msg == nil {
		t.Fatal("released agent request returned no result")
	}
	if len(client.requests) != 1 || client.requests[0].Content != "A first question" {
		t.Fatalf("released requests = %+v", client.requests)
	}
	if items = model.Conversation.Transcript.Snapshot().Items; len(items) != 1 || client.requests[0].TurnID != string(items[0].TurnID) {
		t.Fatalf("title release duplicated or changed prompt turn: items=%+v request=%+v", items, client.requests[0])
	}
}

func TestFirstPromptTitleSummaryReleasesIntoRestoredConversation(t *testing.T) {
	SetTitleSummarizer(func(string) (string, error) { return "Restored session prompt", nil })
	t.Cleanup(func() { SetTitleSummarizer(nil) })
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	model.ModelID, model.ProviderName = "model-a", "provider-a"
	updated, summarize := model.Update(component.InputSubmitMsg{Value: "first prompt"})
	model = updated.(BasicStateModel)
	originalConversation := model.Conversation
	originalItems := originalConversation.Transcript.Snapshot().Items
	if summarize == nil || len(originalItems) != 1 {
		t.Fatalf("initial prompt was not appended before summary: command=%t items=%+v", summarize != nil, originalItems)
	}

	restoredConversation := component.NewConversationModel()
	model.Conversation = restoredConversation
	updated, send := model.Update(summarize())
	model = updated.(BasicStateModel)
	if send == nil {
		t.Fatal("restored prompt release returned no agent command")
	}
	items := model.Conversation.Transcript.Snapshot().Items
	if len(items) != 1 || items[0].Text != "first prompt" || items[0].Model != "model-a" || items[0].Provider != "provider-a" {
		t.Fatalf("prompt did not land in restored conversation: %+v", items)
	}
	if items[0].TurnID == originalItems[0].TurnID {
		t.Fatalf("restored prompt reused old turn ID %q", items[0].TurnID)
	}
	if got := originalConversation.Transcript.Snapshot().Items; len(got) != 1 {
		t.Fatalf("original conversation prompt was duplicated: %+v", got)
	}
	_ = send()
	if len(client.requests) != 1 || client.requests[0].TurnID != string(items[0].TurnID) {
		t.Fatalf("restored prompt request = %+v, item = %+v", client.requests, items[0])
	}
}

func TestFirstPromptTitleSummaryPreservesInputTypedDuringPrePhase(t *testing.T) {
	SetTitleSummarizer(func(string) (string, error) { return "Pre phase", nil })
	t.Cleanup(func() { SetTitleSummarizer(nil) })
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	updated, summarize := model.Update(component.InputSubmitMsg{Value: "first prompt"})
	model = updated.(BasicStateModel)
	if summarize == nil {
		t.Fatal("first prompt was not held during title summary")
	}
	model.SetInput("typed during pre-phase")
	updated, send := model.Update(summarize())
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "typed during pre-phase" || model.PromptDraft != "typed during pre-phase" {
		t.Fatalf("input typed during pre-phase lost on release: box=%q draft=%q", model.InputBox.Value(), model.PromptDraft)
	}
	if model.OutputBox.Title != "Pre phase" || send == nil {
		t.Fatalf("title=%q send=%t", model.OutputBox.Title, send != nil)
	}
	if msg := send(); msg == nil {
		t.Fatal("released agent request returned no result")
	}
	if len(client.requests) != 1 || client.requests[0].Content != "first prompt" {
		t.Fatalf("released requests = %+v", client.requests)
	}
}

func TestFirstPromptTitleSummaryPreservesEscapedSlashMessage(t *testing.T) {
	SetTitleSummarizer(func(prompt string) (string, error) {
		if prompt != "/literal" {
			t.Errorf("summarizer prompt = %q, want %q", prompt, "/literal")
		}
		return "Literal slash", nil
	})
	t.Cleanup(func() { SetTitleSummarizer(nil) })
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	updated, summarize := model.Update(component.InputSubmitMsg{Value: "//literal"})
	model = updated.(BasicStateModel)
	updated, send := model.Update(summarize())
	model = updated.(BasicStateModel)
	if send == nil {
		t.Fatal("released escaped-slash message returned no command")
	}
	_ = send()
	if len(client.requests) != 1 {
		t.Fatalf("released escaped-slash request count = %d", len(client.requests))
	}
	if client.requests[0].Kind == agent.RequestKindCommand || client.requests[0].Content != "/literal" {
		t.Fatalf("released escaped-slash request = %+v", *client.requests[0])
	}
}

func TestFirstPromptTitleSummaryFailureUsesFallback(t *testing.T) {
	for _, test := range []struct {
		name  string
		title string
		err   error
	}{
		{name: "error", err: errors.New("summary failed")},
		{name: "empty result"},
	} {
		t.Run(test.name, func(t *testing.T) {
			SetTitleSummarizer(func(string) (string, error) { return test.title, test.err })
			t.Cleanup(func() { SetTitleSummarizer(nil) })
			client := &testAgentClient{}
			model := newBasicStateModelWithConversation(nil, nil, "")
			model.Agent = client
			updated, summarize := model.Update(component.InputSubmitMsg{Value: "A prompt whose summary fails"})
			model = updated.(BasicStateModel)
			if summarize == nil {
				t.Fatal("title summary command is nil")
			}
			updated, send := model.Update(summarize())
			model = updated.(BasicStateModel)
			if model.OutputBox.Title != "A prompt whose summary fails" || send == nil {
				t.Fatalf("fallback title=%q send command=%t", model.OutputBox.Title, send != nil)
			}
			_ = send()
			if len(client.requests) != 1 || client.requests[0].Content != "A prompt whose summary fails" {
				t.Fatalf("fallback requests = %+v", client.requests)
			}
		})
	}
}

func TestFirstPromptWithoutSummarizerSetsFallbackSynchronously(t *testing.T) {
	SetTitleSummarizer(nil)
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

func TestTitleSummaryRunsOnlyForFirstPromptOfFreshUntitledSession(t *testing.T) {
	t.Run("non-empty conversation", func(t *testing.T) {
		calls := 0
		SetTitleSummarizer(func(string) (string, error) { calls++; return "unused", nil })
		t.Cleanup(func() { SetTitleSummarizer(nil) })
		conversation := component.NewConversationModel()
		conversation.AppendUserMessage("previous prompt", "", "")
		client := &testAgentClient{}
		model := newBasicStateModelWithConversation(nil, conversation, "")
		model.Agent = client
		updated, command := model.Update(component.InputSubmitMsg{Value: "next prompt"})
		model = updated.(BasicStateModel)
		if calls != 0 || command == nil {
			t.Fatalf("resume summary calls=%d command=%t", calls, command != nil)
		}
		_ = command()
	})

	t.Run("second message", func(t *testing.T) {
		calls := 0
		SetTitleSummarizer(func(string) (string, error) { calls++; return "first", nil })
		t.Cleanup(func() { SetTitleSummarizer(nil) })
		client := &testAgentClient{}
		model := newBasicStateModelWithConversation(nil, nil, "")
		model.Agent = client
		updated, first := model.Update(component.InputSubmitMsg{Value: "first"})
		model = updated.(BasicStateModel)
		updated, send := model.Update(first())
		model = updated.(BasicStateModel)
		_ = send()
		model.Receiving = false
		updated, second := model.Update(component.InputSubmitMsg{Value: "second"})
		model = updated.(BasicStateModel)
		if calls != 1 || second == nil {
			t.Fatalf("second prompt summary calls=%d command=%t", calls, second != nil)
		}
		_ = second()
	})

	t.Run("pre-set title", func(t *testing.T) {
		calls := 0
		SetTitleSummarizer(func(string) (string, error) { calls++; return "unused", nil })
		t.Cleanup(func() { SetTitleSummarizer(nil) })
		client := &testAgentClient{}
		model := newBasicStateModelWithConversation(nil, nil, "")
		model.Agent = client
		model.setInitialSessionTitle("Injected title")
		updated, command := model.Update(component.InputSubmitMsg{Value: "first"})
		model = updated.(BasicStateModel)
		if calls != 0 || command == nil || model.OutputBox.Title != "Injected title" {
			t.Fatalf("pre-set title=%q summary calls=%d command=%t", model.OutputBox.Title, calls, command != nil)
		}
		_ = command()
	})
}

func TestCommandDoesNotConsumeFirstPromptTitleSummary(t *testing.T) {
	calls := 0
	SetTitleSummarizer(func(string) (string, error) { calls++; return "First prompt", nil })
	t.Cleanup(func() { SetTitleSummarizer(nil) })
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	updated, command := model.Update(component.InputSubmitMsg{Value: "/compact"})
	model = updated.(BasicStateModel)
	if command == nil || calls != 0 {
		t.Fatalf("command request=%t summary calls=%d", command != nil, calls)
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
	updated, summary := model.Update(component.InputSubmitMsg{Value: "first user prompt"})
	model = updated.(BasicStateModel)
	if summary == nil || calls != 0 || !model.Receiving {
		t.Fatalf("first user prompt summary command=%t calls=%d receiving=%t", summary != nil, calls, model.Receiving)
	}
	updated, send := model.Update(summary())
	model = updated.(BasicStateModel)
	if calls != 1 || model.OutputBox.Title != "First prompt" || send == nil {
		t.Fatalf("resolved title=%q calls=%d send=%t", model.OutputBox.Title, calls, send != nil)
	}
	_ = send()
}

func TestBasicStateModelPreservesSettingsWhenReconstructingComponents(t *testing.T) {
	t.Run("from global state", func(t *testing.T) {
		global := GlobalState{
			Conversation:       component.NewConversationModel(),
			EnterKeyMode:       component.EnterKeyModeNewline,
			ReasoningCollapsed: true,
			SidebarVisible:     true,
			TokenPeekVisible:   true,
		}
		model := NewBasicStateModelFromGlobalState(global)
		if model.InputBox.EnterKeyMode != component.EnterKeyModeNewline || !model.OutputBox.ReasoningCollapsed {
			t.Fatalf("reconstructed component settings: enter=%q reasoningCollapsed=%t", model.InputBox.EnterKeyMode, model.OutputBox.ReasoningCollapsed)
		}
	})

	t.Run("after session restore", func(t *testing.T) {
		model, _, _, handoff := newSessionRestoreViewFixture(t)
		model.EnterKeyMode = component.EnterKeyModeNewline
		model.InputBox.SetEnterKeyMode(component.EnterKeyModeNewline)
		model.ReasoningCollapsed = true
		model.OutputBox.SetReasoningCollapsed(true)
		model.Initialized = true
		model.ViewWidth, model.ViewHeight = 100, 30

		leased := handoff.Session()
		updated, _ := model.Update(agentEventMsg{event: &agent.Event{
			Kind: agent.EventKindSession, Session: &leased,
			SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff,
		}})
		model = updated.(BasicStateModel)
		if model.InputBox.EnterKeyMode != component.EnterKeyModeNewline || !model.OutputBox.ReasoningCollapsed {
			t.Fatalf("restored component settings: enter=%q reasoningCollapsed=%t", model.InputBox.EnterKeyMode, model.OutputBox.ReasoningCollapsed)
		}
	})
}

func TestBasicStateModel_Update(t *testing.T) {
	m := NewBasicStateModel("initial prompt")

	// Test WindowSizeMsg
	sizeMsg := tea.WindowSizeMsg{Width: 100, Height: 40}
	updated, cmd := m.Update(sizeMsg)
	if cmd != nil {
		t.Fatalf("expected nil cmd for WindowSizeMsg, got %v", cmd)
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

	// Test Ctrl+C returns Quit command
	ctrlCMsg := tea.KeyMsg{Type: tea.KeyCtrlC}
	_, quitCmd := model.Update(ctrlCMsg)
	if quitCmd == nil {
		t.Fatalf("expected quitCmd on ctrl+c, got nil")
	}
}

func TestOutputBoxFillsAllocationWithConditionalMargin(t *testing.T) {
	for _, size := range []struct{ width, height, outputRows int }{{162, 38, 32}, {100, 40, 34}} {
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
	}{{100, 24, 19, 18, true}, {100, 9, 4, 3, true}, {100, 8, 3, 3, false}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBasicStateModel()
			updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			model = updated.(BasicStateModel)

			outputRows := strings.Split(model.OutputBox.View(), "\n")
			if len(outputRows) != size.outputRows {
				t.Fatalf("output box renders %d rows, want %d", len(outputRows), size.outputRows)
			}
			viewRows := strings.Split(model.View(), "\n")
			if len(viewRows) != size.height {
				t.Fatalf("layout renders %d rows, want terminal height %d", len(viewRows), size.height)
			}
			mainWidth, _, _ := basicPaneWidths(size.width, model.SidebarVisible)
			inputStart := size.outputRows
			if size.margin {
				margin := ansi.Strip(ansi.Truncate(viewRows[inputStart], mainWidth, ""))
				if strings.TrimSpace(ansi.Strip(margin)) != "" {
					t.Fatalf("output/input margin row is not blank: %q", margin)
				}
				inputStart++
			}
			layoutInput := ansi.Strip(ansi.Truncate(viewRows[inputStart], mainWidth, ""))
			if layoutInput != ansi.Strip(strings.Split(model.InputBox.View(), "\n")[0]) {
				t.Fatalf("input box starts at row %d, got %q", inputStart, viewRows[inputStart])
			}
		})
	}
}

func TestBasicOutputMarginIsOutsideOutputMouseBounds(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	model = updated.(BasicStateModel)
	model.MouseMode = true
	model.OutputBox.AppendUserMessage(strings.Repeat("scrollable output line\n", 80), "", "")
	model.OutputBox.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1",
		Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning,
		Content: strings.Repeat("reasoning row\n", 40),
	})
	model.OutputBox.Viewport.SetYOffset(0)
	before := model.OutputBox.Viewport.YOffset
	marginY := model.OutputBox.Viewport.Height

	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: marginY, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.OutputBox.SelectedItemID != "" {
		t.Fatalf("click on output/input margin selected item %q", model.OutputBox.SelectedItemID)
	}
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: marginY, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	model = updated.(BasicStateModel)
	if model.OutputBox.Viewport.YOffset != before {
		t.Fatalf("wheel on output/input margin changed output scroll offset from %d to %d", before, model.OutputBox.Viewport.YOffset)
	}
}

func TestBasicStateSidebarUsesOuterAllocation(t *testing.T) {
	for _, size := range []struct{ width, height, sidebarWidth int }{{100, 40, 25}, {160, 45, 32}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBasicStateModel()
			updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			model = updated.(BasicStateModel)
			mainWidth := size.width - size.sidebarWidth - 1
			inputHeight := 5
			outputHeight := size.height - inputHeight
			if model.Sidebar.Width != size.sidebarWidth || model.Sidebar.Height != size.height {
				t.Fatalf("sidebar outer size = %dx%d, want %dx%d", model.Sidebar.Width, model.Sidebar.Height, size.sidebarWidth, size.height)
			}
			if model.InputBox.Width != mainWidth || model.OutputBox.Width != mainWidth-2 || model.InputBox.Height != inputHeight || model.OutputBox.Height != outputHeight-2-1 {
				t.Fatalf("main-panel dimensions changed: input=%dx%d output=%dx%d", model.InputBox.Width, model.InputBox.Height, model.OutputBox.Width, model.OutputBox.Height)
			}
			for _, row := range strings.Split(model.View(), "\n") {
				if got := ansi.StringWidth(row); got > size.width {
					t.Fatalf("joined layout row is %d cells wide, terminal width is %d: %q", got, size.width, row)
				}
			}

			model.Sidebar.AgentName = "subagent-researcher"
			model.Sidebar.SubagentSummary = "1 running · 2 done"
			updated, _ = model.Update(component.SettingsPaletteToggleMsg{Key: component.SettingKeySidebarVisible})
			model = updated.(BasicStateModel)
			if model.SidebarVisible || model.InputBox.Width != size.width || model.OutputBox.Width != size.width-2 {
				t.Fatal("hiding the sidebar did not restore the full main-panel allocation")
			}
			if model.Sidebar.Width != 0 || model.Sidebar.Height != size.height {
				t.Fatalf("hidden sidebar allocation = %dx%d, want reserved size 0x%d", model.Sidebar.Width, model.Sidebar.Height, size.height)
			}
			updated, _ = model.Update(component.SettingsPaletteToggleMsg{Key: component.SettingKeySidebarVisible})
			model = updated.(BasicStateModel)
			if !model.SidebarVisible || model.Sidebar.AgentName != "subagent-researcher" || model.Sidebar.SubagentSummary != "1 running · 2 done" {
				t.Fatalf("showing sidebar lost visibility or subagent details: visible=%t agent=%q summary=%q", model.SidebarVisible, model.Sidebar.AgentName, model.Sidebar.SubagentSummary)
			}
			if model.Sidebar.Width != size.sidebarWidth || model.Sidebar.Height != size.height {
				t.Fatalf("restored sidebar size = %dx%d, want %dx%d", model.Sidebar.Width, model.Sidebar.Height, size.sidebarWidth, size.height)
			}
		})
	}
}

func TestBasicInputAllocationTracksDraftAndSmallTerminalFormula(t *testing.T) {
	tests := []struct {
		name       string
		height     int
		tabs       bool
		draftLines int
		wantInput  int
	}{
		{name: "compact on tall terminal", height: 40, draftLines: 1, wantInput: 5},
		{name: "dynamic threshold cap", height: 10, draftLines: 2, wantInput: 5},
		{name: "half-cap still compact", height: 11, draftLines: 2, wantInput: 5},
		{name: "first growable height", height: 12, draftLines: 2, wantInput: 6},
		{name: "dynamic threshold cap with tabs", height: 11, tabs: true, draftLines: 2, wantInput: 5},
		{name: "half-cap compact with tabs", height: 12, tabs: true, draftLines: 2, wantInput: 5},
		{name: "first growable height with tabs", height: 13, tabs: true, draftLines: 2, wantInput: 6},
		{name: "one row per draft line", height: 40, draftLines: 6, wantInput: 10},
		{name: "cap boundary", height: 40, draftLines: 16, wantInput: 20},
		{name: "one past cap boundary", height: 40, draftLines: 17, wantInput: 20},
		{name: "tab bar available height", height: 41, tabs: true, draftLines: 16, wantInput: 20},
		{name: "tab bar odd-height cap rounds down", height: 40, tabs: true, draftLines: 20, wantInput: 19},
	}
	for height := 1; height <= 9; height++ {
		for _, tabs := range []bool{false, true} {
			wantInput := min(height-1, max(5, height/4))
			if height == 1 {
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
				model.Subagents = []*SubagentTabState{{ID: "subagent"}}
			}
			model.InputBox.SetValue(strings.TrimSuffix(strings.Repeat("x\n", test.draftLines), "\n"))
			updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: test.height})
			model = updated.(BasicStateModel)
			if model.InputBox.Height != test.wantInput {
				t.Fatalf("input height = %d, want %d", model.InputBox.Height, test.wantInput)
			}

			tabBarHeight := 0
			if test.tabs {
				tabBarHeight = 1
			}
			outputHeight := max(0, test.height-test.wantInput-tabBarHeight)
			wantOutput := max(1, outputHeight-2-basicOutputMargin(outputHeight))
			if model.OutputBox.Height != wantOutput {
				t.Fatalf("output height = %d, want %d from output allocation %d", model.OutputBox.Height, wantOutput, outputHeight)
			}
		})
	}
}

func TestBasicInputBoxGrowsShrinksCapsAndClearsWithDraft(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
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
		outputHeight := 20 - wantInput
		wantOutput := max(1, outputHeight-2-basicOutputMargin(outputHeight))
		if model.OutputBox.Height != wantOutput {
			t.Fatalf("output height = %d, want %d at input height %d", model.OutputBox.Height, wantOutput, wantInput)
		}
		wantViewport := wantInput - 4
		if model.InputBox.TextArea.Height() != wantViewport {
			t.Fatalf("textarea height = %d, want %d at input height %d", model.InputBox.TextArea.Height(), wantViewport, wantInput)
		}
	}

	update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	assertAllocation(1, 5)
	for lines := 2; lines <= 8; lines++ {
		update(tea.KeyMsg{Type: tea.KeyEnter})
		assertAllocation(lines, min(10, lines+4))
		if lines <= 6 {
			rows := strings.Split(ansi.Strip(model.InputBox.View()), "\n")
			visibleTypeArea := strings.Join(rows[1:1+model.InputBox.TextArea.Height()], "\n")
			if !strings.Contains(visibleTypeArea, "a") {
				t.Fatalf("previously typed line is not visible after growing to %d lines: %q", lines, visibleTypeArea)
			}
		}
		if lines <= 6 && model.OutputBox.Height != 12-(lines-1) {
			t.Fatalf("output height = %d after growing to %d lines, want %d", model.OutputBox.Height, lines, 12-(lines-1))
		}
	}
	assertAllocation(8, 10)
	for lines := 7; lines >= 1; lines-- {
		update(tea.KeyMsg{Type: tea.KeyBackspace})
		assertAllocation(lines, min(10, lines+4))
	}

	for model.InputBox.Value() != "" {
		update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	assertAllocation(1, 5)
	model.SetInput("a\nb\nc\nd\ne\nf")
	if model.InputBox.Height != 10 {
		t.Fatalf("SetInput did not resize to capped height: got %d, want 10", model.InputBox.Height)
	}
	model.Agent = &testAgentClient{}
	updated, _ = model.Update(component.InputSubmitMsg{Value: model.InputBox.Value()})
	model = updated.(BasicStateModel)
	assertAllocation(1, 5)
}

func TestBasicInputBoxNewlineAtCapKeepsCursorVisible(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	model = updated.(BasicStateModel)
	model.InputBox.SetEnterKeyMode(component.EnterKeyModeNewline)
	model.SetInput("one\ntwo\nthree\nfour\nfive\nsix")

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)

	if model.InputBox.Height != 10 {
		t.Fatalf("input height = %d, want capped height 10", model.InputBox.Height)
	}
	if model.InputBox.TextArea.Line() != 6 {
		t.Fatalf("cursor line = %d, want new line 6", model.InputBox.TextArea.Line())
	}
	rows := strings.Split(ansi.Strip(model.InputBox.View()), "\n")
	for index, line := range []string{"two", "three", "four", "five", "six"} {
		if !strings.Contains(rows[index+1], line) {
			t.Fatalf("visible type row %d = %q, want line %q; view:\n%s", index, rows[index+1], line, strings.Join(rows, "\n"))
		}
	}
	if strings.TrimSpace(rows[model.InputBox.Height-4]) != "" {
		t.Fatalf("new line should occupy the last visible type row, got %q; view:\n%s", rows[model.InputBox.Height-4], strings.Join(rows, "\n"))
	}
}

func TestBasicInputBoxKeepsPreviousLineVisibleWhenGrowing(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 12})
	model = updated.(BasicStateModel)
	model.InputBox.SetEnterKeyMode(component.EnterKeyModeNewline)
	model.SetInput("hello")

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)

	if model.InputBox.Height != 6 {
		t.Fatalf("input height = %d, want 6 after newline", model.InputBox.Height)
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
	if got := ansi.Strip(NewBasicStateModel().InputBox.View()); !strings.Contains(got, "- · -") {
		t.Fatalf("startup footer missing fallback identity: %q", got)
	}

	model := NewBasicStateModelFromGlobalState(GlobalState{
		ModelID: "main-model", ProviderName: "main-provider", SidebarVisible: true,
	})
	model.resize(100, 30)
	if got := ansi.Strip(model.InputBox.View()); !strings.Contains(got, "main-model · main-provider") {
		t.Fatalf("initial prompt footer does not use submission identity: %q", got)
	}

	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind:       agent.EventKindModelState,
		ModelState: &agent.ModelState{ModelID: "updated-model", ProviderName: "updated-provider"},
	}})
	model = updated.(BasicStateModel)
	if got := ansi.Strip(model.InputBox.View()); !strings.Contains(got, "updated-model · updated-provider") {
		t.Fatalf("model/provider update did not refresh prompt footer: %q", got)
	}

	child := &SubagentTabState{
		ID: "child", Name: "researcher", ModelID: "child-model", ProviderName: "child-provider",
		Conversation: component.NewConversationModel(),
	}
	model.Subagents = []*SubagentTabState{child}
	model.ActiveTabID = child.ID
	model.syncViewedTab(time.Now())
	if got := ansi.Strip(model.InputBox.View()); !strings.Contains(got, "updated-model · updated-provider") || strings.Contains(got, "child-model · child-provider") {
		t.Fatalf("viewing a subagent changed the submitting session footer: %q", got)
	}
	if model.Sidebar.Model != "child-model" || model.Sidebar.Provider != "child-provider" {
		t.Fatalf("sidebar no longer follows the viewed subagent: model=%q provider=%q", model.Sidebar.Model, model.Sidebar.Provider)
	}

	restored, _, _, handoff := newSessionRestoreViewFixture(t)
	restored.ModelID, restored.ProviderName = "restored-model", "restored-provider"
	restored.ViewWidth, restored.ViewHeight = 100, 30
	leased := handoff.Session()
	updated, _ = restored.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSession, Session: &leased,
		SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff,
	}})
	restored = updated.(BasicStateModel)
	restored.InputBox.SetSize(100, 10)
	if got := ansi.Strip(restored.InputBox.View()); !strings.Contains(got, "restored-model · restored-provider") {
		t.Fatalf("restored prompt lost submission identity: %q", got)
	}
}

func TestBasicStateMainPanelsHaveConditionalSidebarGutter(t *testing.T) {
	for _, width := range []int{100, 160} {
		model := NewBasicStateModel()
		updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 40})
		model = updated.(BasicStateModel)
		mainWidth, sidebarWidth, gutterWidth := width-model.Sidebar.Width-1, model.Sidebar.Width, 1
		if model.InputBox.Width != mainWidth || model.OutputBox.Width+2 != mainWidth || sidebarWidth+mainWidth+gutterWidth != width {
			t.Fatalf("visible pane allocation = input %d output %d sidebar %d gutter %d, want main %d + 1 + sidebar = %d", model.InputBox.Width, model.OutputBox.Width+2, sidebarWidth, gutterWidth, mainWidth, width)
		}
		assertMainSidebarGap(t, model.View(), mainWidth, width)

		model.Subagents = []*SubagentTabState{{ID: "child", Name: "researcher"}}
		model.resize(width, 40)
		assertMainSidebarGap(t, model.View(), mainWidth, width)

		model.MouseMode = true
		model.OutputBox.AppendUserMessage(strings.Repeat("scrollable output line\n", 80), "", "")
		model.OutputBox.Viewport.SetYOffset(10)
		before := model.OutputBox.Viewport.YOffset
		updated, _ = model.Update(tea.MouseMsg{X: mainWidth, Y: 0, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
		model = updated.(BasicStateModel)
		if model.ActiveTabID != "" {
			t.Fatalf("gutter click selected a tab: %q", model.ActiveTabID)
		}
		updated, _ = model.Update(tea.MouseMsg{X: mainWidth, Y: 3, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
		model = updated.(BasicStateModel)
		if model.OutputBox.Viewport.YOffset != before {
			t.Fatalf("gutter wheel changed output scroll offset from %d to %d", before, model.OutputBox.Viewport.YOffset)
		}

		updated, _ = model.Update(component.SettingsPaletteToggleMsg{Key: component.SettingKeySidebarVisible})
		model = updated.(BasicStateModel)
		if model.SidebarVisible || model.InputBox.Width != width || model.OutputBox.Width+2 != width {
			t.Fatalf("hidden sidebar did not reclaim gutter: visible=%t input=%d output=%d width=%d", model.SidebarVisible, model.InputBox.Width, model.OutputBox.Width+2, width)
		}
		for _, row := range strings.Split(model.View(), "\n") {
			if got := ansi.StringWidth(row); got > width {
				t.Fatalf("hidden-sidebar row width %d exceeds %d: %q", got, width, row)
			}
		}
	}

	resized := NewBasicStateModel()
	updated, _ := resized.Update(tea.WindowSizeMsg{Width: 100, Height: 35})
	resized = updated.(BasicStateModel)
	updated, _ = resized.Update(tea.WindowSizeMsg{Width: 80, Height: 32})
	resized = updated.(BasicStateModel)
	mainWidth, sidebarWidth, _ := basicPaneWidths(80, true)
	if resized.InputBox.Width != mainWidth || resized.OutputBox.Width+2 != mainWidth || resized.Sidebar.Width != sidebarWidth {
		t.Fatalf("runtime resize did not recompute panes: input=%d output=%d sidebar=%d, want %d/%d/%d", resized.InputBox.Width, resized.OutputBox.Width+2, resized.Sidebar.Width, mainWidth, mainWidth, sidebarWidth)
	}
	assertMainSidebarGap(t, resized.View(), mainWidth, 80)

	for _, width := range []int{1, 2, 3, 4, 5, 6, 18} {
		model := NewBasicStateModel()
		updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 12})
		model = updated.(BasicStateModel)
		if width < 3 && model.Sidebar.Width != 0 {
			t.Fatalf("width %d allocated a sidebar despite lacking room for both panels and a gutter: %d", width, model.Sidebar.Width)
		}
		if width >= 3 && model.Sidebar.Width+model.InputBox.Width+1 != width {
			t.Fatalf("width %d panes do not retain one main cell and a gutter: main=%d gutter=1 sidebar=%d", width, model.InputBox.Width, model.Sidebar.Width)
		}
		for _, row := range strings.Split(model.View(), "\n") {
			if got := ansi.StringWidth(row); got > width {
				t.Fatalf("degenerate width %d rendered %d cells: %q", width, got, row)
			}
		}
	}
}

func assertMainSidebarGap(t *testing.T, view string, mainWidth, totalWidth int) {
	t.Helper()
	for index, row := range strings.Split(view, "\n") {
		plain := []rune(ansi.Strip(row))
		if got := ansi.StringWidth(row); got > totalWidth {
			t.Fatalf("row %d width %d exceeds terminal %d: %q", index, got, totalWidth, row)
		}
		if len(plain) <= mainWidth+3 || !strings.Contains(string(plain[mainWidth+3:]), "STATUS / API") {
			continue
		}
		if plain[mainWidth] != ' ' {
			t.Fatalf("main/sidebar gutter at cell %d is not whitespace: %q", mainWidth, row)
		}
		if mainWidth > 0 && plain[mainWidth-1] != ' ' {
			t.Fatalf("output right margin before gutter is not whitespace: %q", row)
		}
		return
	}
	t.Fatalf("could not find sidebar content after expected gutter at main width %d: %q", mainWidth, view)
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
	primaryTurn, primaryToken := model.TurnState, model.LatestToken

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
	if model.TurnState != primaryTurn || model.LatestToken != primaryToken {
		t.Fatalf("child turn changed primary state: turn=%+v token=%q", model.TurnState, model.LatestToken)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	model = updated.(BasicStateModel)
	if model.ActiveTabID != child.ID || model.OutputBox.Conversation != child.Conversation {
		t.Fatalf("next tab = %q, conversation bound to child: %t", model.ActiveTabID, model.OutputBox.Conversation == child.Conversation)
	}
	view := model.View()
	if !strings.Contains(view, "[#1 researcher") || !strings.Contains(view, "SUBAGENTS") || !strings.Contains(view, "1 running") {
		t.Fatalf("subagent tab/sidebar summary missing from view: %q", view)
	}
	if model.Sidebar.AgentName != "researcher" || model.Sidebar.Provider != "provider-child" || model.Sidebar.Model != "model-child" {
		t.Fatalf("sidebar does not describe selected subagent: %+v", model.Sidebar)
	}

	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, SubagentID: "child-1", TurnID: "child-turn",
		Phase: agent.TurnPhaseStreamingText, Type: agent.EventTypeText, Content: " continued",
	}})
	model = updated.(BasicStateModel)
	if !strings.Contains(model.OutputBox.Content, "child response") || !strings.Contains(model.OutputBox.Content, "continued") {
		t.Fatalf("active subagent transcript not refreshed: %q", model.OutputBox.Content)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	model = updated.(BasicStateModel)
	if model.ActiveTabID != "" || model.OutputBox.Conversation != primary {
		t.Fatalf("previous tab did not return to primary: active=%q primary-bound=%t", model.ActiveTabID, model.OutputBox.Conversation == primary)
	}
	if strings.Contains(model.OutputBox.Content, "child response") || !strings.Contains(model.OutputBox.Content, "primary transcript") {
		t.Fatalf("primary output mixed in child transcript: %q", model.OutputBox.Content)
	}
	model.MouseMode = true
	updated, _ = model.Update(tea.MouseMsg{X: 10, Y: 0, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.ActiveTabID != child.ID || model.OutputBox.Conversation != child.Conversation {
		t.Fatalf("tab-bar click did not select subagent: active=%q", model.ActiveTabID)
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindSubagent,
		Subagent: &agent.SubagentEvent{
			SubagentID: child.ID, Name: child.Name, Status: agent.SubagentStatusWaitingForSubagent,
		},
	}})
	model = updated.(BasicStateModel)
	if !child.Receiving || child.TurnPhase != agent.TurnPhaseWaitingForSubagent || model.Sidebar.Status != "Waiting for subagent" {
		t.Fatalf("waiting subagent state = receiving:%t phase:%q sidebar:%q", child.Receiving, child.TurnPhase, model.Sidebar.Status)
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
	if model.Sidebar.SubagentSummary != "1 done · 1 failed" {
		t.Fatalf("terminal subagent summary = %q", model.Sidebar.SubagentSummary)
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
	model.ExecutorID, model.ExecutorLabel = "executor-a", "alpha"
	model.Subagents = []*SubagentTabState{{ID: "child-a", Name: "researcher", ExecutorID: "executor-a", Status: agent.SubagentStatusSucceeded}}
	model.ActiveTabID = "child-a"
	model.ExecutorsPopupVisible = true
	updated, switchCmd := model.Update(component.ExecutorsPopupSelectLocalMsg{})
	model = updated.(BasicStateModel)
	updated, _ = model.Update(switchCmd())
	model = updated.(BasicStateModel)
	if model.ExecutorID != "local" || model.ActiveTabID != "" || len(model.tabBarEntries()) != 1 || model.SubagentSummary() != "-" {
		t.Fatalf("subagent tab remained visible after switching away: executor=%q active=%q tabs=%+v summary=%q", model.ExecutorID, model.ActiveTabID, model.tabBarEntries(), model.SubagentSummary())
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind:          agent.EventKindExecutorState,
		ExecutorState: &agent.ExecutorState{ID: "executor-a", Label: "alpha"},
	}})
	model = updated.(BasicStateModel)
	if len(model.tabBarEntries()) != 2 || model.SubagentSummary() != "1 done" || model.SelectTab("child-a") != true {
		t.Fatalf("subagent tab did not reattach after switching back: tabs=%+v summary=%q", model.tabBarEntries(), model.SubagentSummary())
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
	if returned.Agent != client || !returned.MouseMode || !returned.Sidebar.MouseMode || returned.Sidebar.Provider != "provider-a" || returned.Sidebar.Model != "model-a" {
		t.Fatalf("session dependencies or sidebar identity were not restored: agent=%t mouse=%t sidebar=%+v", returned.Agent == client, returned.MouseMode, returned.Sidebar)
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
			if returned.Sidebar.Status != test.status || returned.Sidebar.APIStatus != test.detail {
				t.Fatalf("returned sidebar = %+v", returned.Sidebar)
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
	if mouseCommand == nil || !alternate.MouseMode {
		t.Fatal("hidden view did not enable mouse tracking")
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
	if !returned.Sidebar.MouseMode || returned.Sidebar.Provider != "provider-b" || returned.Sidebar.Model != "model-b" || returned.ViewWidth != 90 || returned.ViewHeight != 25 {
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
			if !model.CancelRequested || client.terminated != 1 || model.Sidebar.Status != "Canceling" {
				t.Fatalf("cancellation intent = %t terminated=%d status=%q", model.CancelRequested, client.terminated, model.Sidebar.Status)
			}
			updated, _ = model.Update(agentEventMsg{event: &agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseStreamingText, Content: "still streaming"}})
			model = updated.(BasicStateModel)
			if !model.CancelRequested || model.Sidebar.Status != "Canceling" {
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
			if model.Sidebar.Status != "Canceling" || model.Sidebar.APIStatus != "Stopping current response" {
				t.Fatalf("canceling state did not survive view return: %+v", model.Sidebar)
			}

			updated, _ = model.Update(agentEventMsg{event: &agent.Event{TurnID: "turn-1", Phase: agent.TurnPhaseCanceled, End: true}})
			model = updated.(BasicStateModel)
			if model.CancelRequested || model.Receiving || model.Sidebar.Status != "Canceled" {
				t.Fatalf("terminal event did not clear cancellation: %+v", model.TurnState)
			}
		})
	}
}

func TestStartupPromptIsSubmittedOnceAfterBusyTurnInAlternateView(t *testing.T) {
	client := &testAgentClient{}
	database := newTestPromptDatabase(t)
	model := NewBasicStateModel("startup prompt")
	model.Database = database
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
	model.InputBox.SetValue("draft")
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	model = updated.(BasicStateModel)
	if model.InputBox.Value() != "/" || model.InputBox.PaletteMatchCount() == 0 || model.Focus != FocusInputBox {
		t.Fatalf("Ctrl+P did not open command palette: value=%q matches=%d focus=%v", model.InputBox.Value(), model.InputBox.PaletteMatchCount(), model.Focus)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if model.InputBox.PaletteMatchCount() != 0 || model.InputBox.Value() != "draft" || model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("Esc did not dismiss palette and restore draft/focus: value=%q matches=%d focus=%v focused=%t", model.InputBox.Value(), model.InputBox.PaletteMatchCount(), model.Focus, model.InputBox.Focused)
	}
	updated, enableCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	model = updated.(BasicStateModel)
	if !model.MouseMode || !model.Sidebar.MouseMode || enableCmd == nil || enableCmd() == nil {
		t.Fatalf("Ctrl+E did not enable mouse mode: mode=%t sidebar=%t cmd=%v", model.MouseMode, model.Sidebar.MouseMode, enableCmd)
	}
	if model.InputBox.Value() != "draft" {
		t.Fatalf("toggle changed prompt draft to %q", model.InputBox.Value())
	}
	updated, disableCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	model = updated.(BasicStateModel)
	if model.MouseMode || model.Sidebar.MouseMode || disableCmd == nil || disableCmd() == nil {
		t.Fatalf("Ctrl+E did not disable mouse mode: mode=%t sidebar=%t cmd=%v", model.MouseMode, model.Sidebar.MouseMode, disableCmd)
	}
	updated, enableCmd = model.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	model = updated.(BasicStateModel)
	if !model.MouseMode || enableCmd == nil || enableCmd() == nil {
		t.Fatal("Ctrl+E should toggle mouse mode while input has focus")
	}
	updated, disableCmd = model.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
	model = updated.(BasicStateModel)
	if model.MouseMode || disableCmd == nil || disableCmd() == nil {
		t.Fatal("Ctrl+E should disable mouse mode while input has focus")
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
	instance1 := NewBasicStateModelWithDB(database)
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
	if view := ansi.Strip(instance1.View()); !strings.Contains(view, "STATUS / API") {
		t.Fatalf("settings overlay did not preserve the underlying view: %q", view)
	}

	wantValues := map[string]string{
		component.SettingKeyEnterMode:       "Enter newline (Ctrl+S submits)",
		component.SettingKeyReasoningOutput: "Collapsed",
		component.SettingKeySidebarVisible:  "Hidden",
	}
	for _, key := range []string{component.SettingKeyEnterMode, component.SettingKeyReasoningOutput, component.SettingKeySidebarVisible} {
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
	if instance1.SidebarVisible || strings.Contains(ansi.Strip(instance1.View()), "STATUS / API") || !instance1.OutputBox.ReasoningCollapsed {
		t.Fatalf("settings not applied to first instance: sidebar=%t reasoningCollapsed=%t view=%q", instance1.SidebarVisible, instance1.OutputBox.ReasoningCollapsed, instance1.View())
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
	if settings[component.SettingKeyEnterMode] != "newline" || settings[component.SettingKeyReasoningOutput] != "collapsed" || settings[component.SettingKeySidebarVisible] != "false" || settings[component.SettingKeyTokenPeek] != "false" || settings[component.SettingKeyMouseMode] != "false" {
		t.Fatalf("persisted settings = %#v", settings)
	}

	instance2 := NewBasicStateModelWithDB(database)
	var loaded bool
	for _, command := range instance2.GlobalState.InitCommands() {
		if msg, ok := command().(tuiSettingsLoadMsg); ok {
			updated, _ = instance2.Update(msg)
			instance2 = updated.(BasicStateModel)
			loaded = true
			break
		}
	}
	if !loaded {
		t.Fatal("InitCommands did not load persisted TUI settings")
	}
	if instance2.InputBox.EnterKeyMode != component.EnterKeyModeNewline || !instance2.ReasoningCollapsed || instance2.SidebarVisible || instance2.TokenPeekVisible || instance2.MouseMode {
		t.Fatalf("second instance did not load settings: enter=%q collapsed=%t sidebar=%t tokenPeek=%t mouse=%t", instance2.InputBox.EnterKeyMode, instance2.ReasoningCollapsed, instance2.SidebarVisible, instance2.TokenPeekVisible, instance2.MouseMode)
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

func TestBasicStateModelMouseRoutesOnlyToOutputViewport(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.SessionTitle = "Session title"
	model.syncSessionTitle()
	model.OutputBox.AppendUserMessageForTurn("prompt", "turn-1", "question", "", "")
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "thinking"})
	model.OutputBox.AppendEvent(&agent.Event{
		TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeToolCallResponse,
		ToolCall: &agent.ToolCallEvent{CallID: "call-1", Name: "read", Arguments: `{"path":"a.txt"}`, Intent: "Read file", State: agent.ToolCallStateStarted},
	})
	model.MouseMode = true
	model.Sidebar.MouseMode = true
	model.OutputBox.Viewport.SetYOffset(0)
	var reasoningID string
	for _, item := range model.OutputBox.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning {
			reasoningID = string(item.ID)
			break
		}
	}
	if reasoningID == "" {
		t.Fatal("reasoning item missing")
	}
	span := model.OutputBox.ItemRows[reasoningID]
	row := span.Start + 1
	click := tea.MouseMsg{X: 2, Y: row, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft}
	updated, _ = model.Update(click)
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox || !model.InputBox.Focused || model.OutputBox.SelectedItemID != reasoningID {
		t.Fatalf("output click did not preserve input focus and select item: focus=%v selected=%q", model.Focus, model.OutputBox.SelectedItemID)
	}
	updated, _ = model.Update(click)
	model = updated.(BasicStateModel)
	if !model.OutputBox.CollapsedItems[reasoningID] {
		t.Fatal("second click on selected reasoning item did not collapse it")
	}

	model.Focus = FocusInputBox
	model.InputBox.Focused = true
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: 0, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox || !model.InputBox.Focused || model.OutputBox.SelectedItemID != reasoningID {
		t.Fatal("clicking the output title should preserve input focus without changing selection")
	}
	var toolID string
	for _, item := range model.OutputBox.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindToolInvocation {
			toolID = string(item.ID)
			break
		}
	}
	if toolID == "" {
		t.Fatal("tool item missing")
	}
	toolSpan := model.OutputBox.ItemRows[toolID]
	toolClick := tea.MouseMsg{X: 2, Y: toolSpan.Start - model.OutputBox.Viewport.YOffset + 1, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft}
	updated, _ = model.Update(toolClick)
	model = updated.(BasicStateModel)
	updated, _ = model.Update(toolClick)
	model = updated.(BasicStateModel)
	if model.OutputBox.SelectedItemID != toolID || !model.OutputBox.ExpandedItems[toolID] {
		t.Fatal("repeated click on tool row did not select and expand it")
	}

	model.Focus = FocusInputBox
	model.InputBox.Focused = true
	updated, _ = model.Update(tea.MouseMsg{X: model.OutputBox.Width + 2, Y: row, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox {
		t.Fatal("click outside output panel changed focus")
	}
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: model.OutputBox.Viewport.Height + 1, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.OutputBox.SelectedItemID != toolID {
		t.Fatal("click below output box changed selection")
	}
	model.MouseMode = false
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: toolClick.Y, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.Focus != FocusInputBox || model.OutputBox.SelectedItemID != toolID {
		t.Fatal("mouse event changed output while mouse mode was off")
	}
}

func TestBasicStateModelMouseRoutesUntitledOutputFromFirstRow(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "thinking"})
	model.MouseMode = true
	model.Sidebar.MouseMode = true

	var reasoningID string
	for _, item := range model.OutputBox.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning {
			reasoningID = string(item.ID)
			break
		}
	}
	if reasoningID == "" {
		t.Fatal("reasoning item missing")
	}
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: model.OutputBox.ItemRows[reasoningID].Start, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.OutputBox.SelectedItemID != reasoningID {
		t.Fatalf("first output row click selected %q, want %q", model.OutputBox.SelectedItemID, reasoningID)
	}
}

func TestBasicStateModelMouseWheelScrollsOutput(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.OutputBox.AppendUserMessage(strings.Repeat("scroll line\n", 40), "", "")
	model.MouseMode = true
	model.Sidebar.MouseMode = true
	before := model.OutputBox.Viewport.YOffset
	if before == 0 {
		t.Fatal("test output did not overflow viewport")
	}
	updated, _ = model.Update(tea.MouseMsg{X: 4, Y: 3, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	model = updated.(BasicStateModel)
	if model.OutputBox.Viewport.YOffset >= before {
		t.Fatalf("wheel up offset = %d, want less than %d", model.OutputBox.Viewport.YOffset, before)
	}
	if model.Focus != FocusInputBox || !model.InputBox.Focused {
		t.Fatalf("wheel scrolling changed keyboard focus: focus=%v inputFocused=%t", model.Focus, model.InputBox.Focused)
	}
}

func TestBasicStateModelMouseHitTestingAfterScrollAndResize(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	model = updated.(BasicStateModel)
	model.OutputBox.AppendUserMessageForTurn("prompt", "turn-1", strings.Repeat("long transcript ", 300), "", "")
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", GenerationState: agent.GenerationStateStarted})
	model.OutputBox.AppendEvent(&agent.Event{TurnID: "turn-1", GenerationID: "generation-1", Type: agent.EventTypeReasoning, Phase: agent.TurnPhaseStreamingReasoning, Content: "inspect this item"})
	model.MouseMode = true
	model.Sidebar.MouseMode = true
	var reasoningID string
	for _, item := range model.OutputBox.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning {
			reasoningID = string(item.ID)
			break
		}
	}
	if reasoningID == "" {
		t.Fatal("reasoning item missing")
	}
	model.OutputBox.Viewport.SetYOffset(model.OutputBox.ItemRows[reasoningID].Start)
	span := model.OutputBox.ItemRows[reasoningID]
	visibleRow := span.Start - model.OutputBox.Viewport.YOffset
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: visibleRow, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.OutputBox.SelectedItemID != reasoningID {
		t.Fatal("scrolled viewport click did not select reasoning row")
	}

	updated, _ = model.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	model = updated.(BasicStateModel)
	span = model.OutputBox.ItemRows[reasoningID]
	visibleRow = span.Start - model.OutputBox.Viewport.YOffset
	if visibleRow < 0 || visibleRow >= model.OutputBox.Viewport.Height {
		t.Fatalf("selected reasoning row not visible after resize: row=%d viewport=%+v", visibleRow, model.OutputBox.Viewport)
	}
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: visibleRow, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if !model.OutputBox.CollapsedItems[reasoningID] {
		t.Fatal("resized viewport click did not toggle selected reasoning row")
	}
	updated, _ = model.Update(tea.WindowSizeMsg{Width: 30, Height: 18})
	model = updated.(BasicStateModel)
	span = model.OutputBox.ItemRows[reasoningID]
	visibleRow = span.Start - model.OutputBox.Viewport.YOffset
	if visibleRow < 0 || visibleRow >= model.OutputBox.Viewport.Height {
		t.Fatalf("selected reasoning row not visible at narrow size: row=%d viewport=%+v", visibleRow, model.OutputBox.Viewport)
	}
	updated, _ = model.Update(tea.MouseMsg{X: 2, Y: visibleRow, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	model = updated.(BasicStateModel)
	if model.OutputBox.CollapsedItems[reasoningID] {
		t.Fatal("narrow viewport click did not toggle selected reasoning row")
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
	if model.Receiving || model.Sidebar.Status != "Ready" {
		t.Fatal("End event should clear the active generation state")
	}
	if receiveCmd == nil {
		t.Fatal("expected the event handler to keep receiving agent events")
	}
	if !strings.Contains(model.OutputBox.Content, "done") {
		t.Fatalf("expected agent event in output, got %q", model.OutputBox.Content)
	}
}

func TestOutputFocusEnterDoesNotSubmitPrompt(t *testing.T) {
	client := &testAgentClient{}
	model := NewBasicStateModel()
	model.Agent = client
	model.Focus = FocusOutputBox
	model.OutputBox.Focused = true
	model.OutputBox.AppendUserMessage("existing transcript", "", "")
	before := model.OutputBox.Transcript.Snapshot()

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(BasicStateModel)
	if cmd != nil || len(client.requests) != 0 {
		t.Fatalf("Enter in output focus submitted a prompt: cmd=%v requests=%+v", cmd, client.requests)
	}
	if !reflect.DeepEqual(model.OutputBox.Transcript.Snapshot(), before) {
		t.Fatal("output-focused Enter changed the transcript")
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
	if !model.Receiving || model.ActiveTurnID != requestID || !model.Sidebar.Active || model.TurnPhase != agent.TurnPhaseCompacting {
		t.Fatalf("accepted compaction did not start a UI operation turn: receiving=%t turn=%q sidebar=%+v phase=%q", model.Receiving, model.ActiveTurnID, model.Sidebar, model.TurnPhase)
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindTurn, TurnID: requestID, Phase: agent.TurnPhaseCompacted, End: true,
	}})
	model = updated.(BasicStateModel)
	if model.Receiving || model.ActiveTurnID != "" || model.Sidebar.Active {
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
	if !model.Receiving || model.ActiveTurnID != "compact-turn" || model.CancelRequested || model.Sidebar.Status == "Canceling" {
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
	if model.Sidebar.Status != "Compacting prior context" {
		t.Fatalf("prior phase status = %q", model.Sidebar.Status)
	}
	model.TurnDetail = string(session.CompactionStageRecentWork)
	model.updateTurnStatus(time.Now())
	if model.Sidebar.Status != "Compacting recent work" {
		t.Fatalf("recent phase status = %q", model.Sidebar.Status)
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
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatal("idle Ctrl+C should return a quit command")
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
	if model.StopConfirmationUntil.IsZero() || model.Sidebar.Status != "Press again to stop the current response" {
		t.Fatalf("first Escape should show confirmation, got deadline %v and status %q", model.StopConfirmationUntil, model.Sidebar.Status)
	}

	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(BasicStateModel)
	if cmd != nil || client.terminated != 1 {
		t.Fatal("second Escape within the window should interrupt the response")
	}
	if !model.StopConfirmationUntil.IsZero() || model.Sidebar.Status != "Canceling" {
		t.Fatalf("confirmed cancellation state = deadline %v, status %q", model.StopConfirmationUntil, model.Sidebar.Status)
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
	model.Sidebar.Status = "Generating"

	updated, _ := model.Update(agentEventMsg{err: errors.New("agent stopped")})
	model = updated.(BasicStateModel)
	if model.Receiving || model.Sidebar.Status != "Failed" {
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
	if model.Sidebar.Status != "Streaming" || model.Sidebar.APIStatus != "Active · 2s" {
		t.Fatalf("stream status = %q / %q", model.Sidebar.Status, model.Sidebar.APIStatus)
	}
	updated, tick := model.Update(activityTickMsg(model.LastActivity.Add(17 * time.Second)))
	model = updated.(BasicStateModel)
	if tick == nil || model.Sidebar.APIStatus != "Active · 17s" {
		t.Fatalf("tick did not refresh elapsed activity: %q", model.Sidebar.APIStatus)
	}
	model.TurnPhase = agent.TurnPhaseNoRecentActivity
	model.updateTurnStatus(model.LastActivity.Add(18 * time.Second))
	if !strings.Contains(model.Sidebar.Status, "No activity") || model.Sidebar.APIStatus != "No activity observed" {
		t.Fatalf("idle status = %q / %q", model.Sidebar.Status, model.Sidebar.APIStatus)
	}
}

func TestTurnPhaseSidebarMapping(t *testing.T) {
	tests := []struct {
		phase     agent.TurnPhase
		detail    string
		status    string
		apiStatus string
	}{
		{agent.TurnPhaseConnecting, "", "Connecting", "Active · 0s"},
		{agent.TurnPhaseStreamingText, "", "Streaming", "Active · 0s"},
		{agent.TurnPhaseStreamingReasoning, "", "Streaming", "Active · 0s"},
		{agent.TurnPhaseStreamingToolCall, "", "Receiving tool call", "Active · 0s"},
		{agent.TurnPhaseExecutingTool, "read_file", "Running read_file", "Active · 0s"},
		{agent.TurnPhaseWaitingForModel, "", "Waiting for model", "Active · 0s"},
		{agent.TurnPhaseCheckingProvider, "", "Waiting for model", "Checking provider"},
		{agent.TurnPhaseProviderReachable, "", "Waiting for model", "Provider reachable"},
		{agent.TurnPhaseProviderUnavailable, "", "Waiting for model", "Provider unavailable"},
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
		if model.Sidebar.Status != test.status || model.Sidebar.APIStatus != test.apiStatus {
			t.Errorf("phase %s: got %q / %q, want %q / %q", test.phase, model.Sidebar.Status, model.Sidebar.APIStatus, test.status, test.apiStatus)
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
	if !model.Receiving || model.Sidebar.APIStatus != "Provider unavailable" {
		t.Fatalf("ping diagnostic ended turn or was hidden: receiving=%t api=%q", model.Receiving, model.Sidebar.APIStatus)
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
	if model.Sidebar.Status != "Streaming" || model.Sidebar.APIStatus != "Active · 0s" || !model.LastActivity.Equal(streamAt) {
		t.Fatalf("streaming did not recover status: %+v", model.Sidebar)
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
	if !model.Sidebar.Active || !strings.Contains(model.Sidebar.View(), "first") {
		t.Fatalf("streaming event did not activate sidebar or update peek: %q", model.Sidebar.View())
	}
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{
		Phase:      agent.TurnPhaseStreamingToolCall,
		Content:    "hidden arguments",
		OccurredAt: streamedAt.Add(time.Second),
	}})
	model = updated.(BasicStateModel)
	if !strings.Contains(model.Sidebar.View(), "hidden arguments") {
		t.Fatalf("tool arguments did not update sidebar peek: %q", model.Sidebar.View())
	}
	updated, _ = model.Update(activityTickMsg(streamedAt.Add(2 * time.Second)))
	model = updated.(BasicStateModel)
	if !model.Sidebar.Active {
		t.Fatal("activity tick should keep sidebar spinner active during a turn")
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
		if model.Receiving || model.Sidebar.Status != test.want {
			t.Errorf("phase %s produced receiving=%t status=%q", test.phase, model.Receiving, model.Sidebar.Status)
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
	if model.ModelSelectorVisible || model.InputBox.Value() != "" || model.OutputBox.Content != "" {
		t.Fatal("TUI should wait for an agent selection event without showing local model data")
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

type sessionsScopeTestClient struct {
	*testAgentClient
	scope  string
	cycles []int
}

func (client *sessionsScopeTestClient) SessionsScope() string { return client.scope }

func (client *sessionsScopeTestClient) CycleSessionsScope(delta int) string {
	client.cycles = append(client.cycles, delta)
	return "cycled-scope"
}

func runSelectionCycleCommand(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("scope cycle returned no command")
	}
	result := cmd()
	batch, ok := result.(tea.BatchMsg)
	if !ok {
		t.Fatalf("scope cycle command = %T, expected batched commands", result)
	}
	for _, command := range batch {
		if command != nil {
			command()
		}
	}
}

func TestSessionsSelectionScopeSelector(t *testing.T) {
	sessionsSelection := &agent.SelectionRequest{
		Name: agent.CommandSessions, Interaction: "session_manager", CommandID: "sessions-1",
		Title:        "Conversation sessions",
		Options:      []agent.SelectionOption{{ID: "session-a", Label: "2026-11-30 12:00:00", Description: "local session"}},
		Continuation: json.RawMessage(`{"version":1,"command":"sessions","correlation":"sessions-1","state":"token"}`),
		Cancellable:  true,
	}

	client := &sessionsScopeTestClient{testAgentClient: &testAgentClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: sessionsSelection}})
	model = updated.(BasicStateModel)
	if !model.ModelSelectorVisible || model.Selection == nil || model.Selection.Interaction != "session_manager" {
		t.Fatalf("sessions selection did not open the selection view: visible=%t selection=%+v", model.ModelSelectorVisible, model.Selection)
	}

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	model = updated.(BasicStateModel)
	if model.ModelSelectorVisible || model.Selection != nil {
		t.Fatal("scope cycle should cancel the current selection locally")
	}
	if len(client.cycles) != 1 || client.cycles[0] != 1 {
		t.Fatalf("recorded scope cycles = %v; want [+1]", client.cycles)
	}
	runSelectionCycleCommand(t, cmd)
	if len(client.requests) != 1 || client.requests[0].Kind != agent.RequestKindCommand || client.requests[0].Command == nil || client.requests[0].Command.Name != agent.CommandSessions || client.requests[0].Command.Result != nil {
		t.Fatalf("scope cycle did not re-send the sessions command: %#v", client.requests)
	}

	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: sessionsSelection}})
	model = updated.(BasicStateModel)
	if !model.ModelSelectorVisible {
		t.Fatal("re-emitted selection did not reopen the selection view")
	}
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'['}})
	model = updated.(BasicStateModel)
	if len(client.cycles) != 2 || client.cycles[1] != -1 {
		t.Fatalf("recorded scope cycles = %v; want [+1, -1]", client.cycles)
	}
	runSelectionCycleCommand(t, cmd)
	if len(client.requests) != 2 || client.requests[1].Command.Name != agent.CommandSessions {
		t.Fatalf("reverse scope cycle did not re-send the sessions command: %#v", client.requests)
	}

	plain := &testAgentClient{}
	model.Agent = plain
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: sessionsSelection}})
	model = updated.(BasicStateModel)
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	model = updated.(BasicStateModel)
	if !model.ModelSelectorVisible || model.Selection == nil || model.Selection.Interaction != "session_manager" {
		t.Fatal("scope keys without the seam must leave the selection untouched")
	}
	if cmd != nil {
		cmd()
	}
	if len(plain.requests) != 0 {
		t.Fatalf("scope keys without the seam submitted %v; want nothing", plain.requests)
	}

	plain2 := &testAgentClient{}
	model.Agent = plain2
	updated, _ = model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSelection, Selection: &agent.SelectionRequest{
		Name: agent.CommandModel, Interaction: "model_selector", CommandID: "models-1",
		Title: "Select model", Options: []agent.SelectionOption{{ID: "model-a", Label: "model-a"}},
		Continuation: json.RawMessage(`{"version":1,"command":"models","correlation":"models-1"}`), Cancellable: true,
	}}})
	model = updated.(BasicStateModel)
	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	model = updated.(BasicStateModel)
	if !model.ModelSelectorVisible || model.Selection == nil || model.Selection.Interaction != "model_selector" {
		t.Fatal("scope keys must not affect non-session_manager selections")
	}
	if cmd != nil {
		cmd()
	}
	if len(plain2.requests) != 0 {
		t.Fatalf("scope keys on another selection submitted %v; want nothing", plain2.requests)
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
	if promptCmd != nil || len(client.requests) != 1 || !model.Receiving {
		t.Fatal("ordinary prompt should remain blocked while receiving")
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

func TestBasicStateModelModelStateEventSetsSidebarMetadata(t *testing.T) {
	models := []BasicStateModel{NewBasicStateModel(), NewBasicStateModel()}
	message := agentEventMsg{event: &agent.Event{
		Kind:       agent.EventKindModelState,
		ModelState: &agent.ModelState{ModelID: "startup-model", ProviderName: "Startup Provider"},
	}}
	for index := range models {
		updated, _ := models[index].Update(message)
		models[index] = updated.(BasicStateModel)
		if models[index].Sidebar.Provider != "Startup Provider" || models[index].Sidebar.Model != "startup-model" {
			t.Fatalf("UI %d did not reconcile model state: %q/%q", index, models[index].Sidebar.Provider, models[index].Sidebar.Model)
		}
	}
}

func TestBasicStateModelAgentStateEventUpdatesSidebar(t *testing.T) {
	model := NewBasicStateModel()
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{
		Kind: agent.EventKindAgentState, AgentState: &agent.AgentState{Name: "planner", Description: "Read-only planner"},
	}})
	model = updated.(BasicStateModel)
	if model.AgentName != "planner" || model.AgentDescription != "Read-only planner" || model.Sidebar.AgentName != "planner" {
		t.Fatalf("agent state was not propagated: global=%+v sidebar=%+v", model.GlobalState, model.Sidebar)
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

	model := NewBasicStateModelWithDB(database)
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
	model := NewBasicStateModelWithDB(database)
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
		model := NewBasicStateModelWithDB(database)
		model.Agent = test.agent
		model.Receiving = test.receiving
		_, cmd := model.Update(component.InputSubmitMsg{Value: test.content})
		if test.content == "/models" && cmd != nil {
			if _, ok := cmd().(agentSendResultMsg); !ok {
				t.Fatal("/models should send a typed agent command")
			}
		} else if cmd != nil {
			t.Fatalf("rejected prompt %q unexpectedly returned a command", test.content)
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

	model := NewBasicStateModelWithDB(database)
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
	model := NewBasicStateModelWithDB(database)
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

type sessionRestoreTestClient struct {
	*agent.Agent
	requests []*agent.Request
}

func (client *sessionRestoreTestClient) Send(request *agent.Request) error {
	client.requests = append(client.requests, request)
	return nil
}

func newSessionRestoreViewFixture(t *testing.T) (BasicStateModel, *sessionRestoreTestClient, db.ConversationSession, *session.SessionRestoreHandoff) {
	t.Helper()
	database := newTestPromptDatabase(t)
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve startup directory: %v", err)
	}
	client := &sessionRestoreTestClient{Agent: agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(directory))}
	client.InitializeHistory()
	t.Cleanup(func() { _ = client.Exit() })
	model := NewBasicStateModelWithDB(database)
	model.Agent = client
	previous, err := NewSessionCoordinator(database, directory, client, model.Conversation)
	if err != nil {
		t.Fatalf("create active coordinator: %v", err)
	}
	model.Session = previous
	targetHistory, err := session.EncodeHistory([]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "saved system prompt"), llms.TextParts(llms.ChatMessageTypeHuman, "saved user prompt")}, 1)
	if err != nil {
		t.Fatalf("encode target history: %v", err)
	}
	targetConversation := component.NewConversationModel()
	if err := targetConversation.AppendUserMessageForTurn("saved-user", "saved-turn", "saved user prompt", "", ""); err != nil {
		t.Fatalf("create target transcript: %v", err)
	}
	transcriptData, err := json.Marshal(targetConversation.Transcript.Snapshot())
	if err != nil {
		t.Fatalf("encode target transcript: %v", err)
	}
	target, err := database.CreateConversationSession(directory, db.SessionSnapshot{History: targetHistory, Transcript: transcriptData, Preview: "saved target", Title: "Saved target title"})
	if err != nil {
		t.Fatalf("create restore target: %v", err)
	}
	handoff, err := client.PrepareSessionRestore(target.ID)
	if err != nil {
		t.Fatalf("prepare restore: %v", err)
	}
	t.Cleanup(func() { handoff.Reject(errors.New("test cleanup")) })
	return model, client, target, handoff
}

func TestSessionRestoreClearsPendingCtrlPPaletteDraft(t *testing.T) {
	model, _, _, handoff := newSessionRestoreViewFixture(t)
	model.SetInput("stale draft")
	model.paletteSavedDraft = "saved palette draft"
	model.paletteSaveActive = true
	leased := handoff.Session()
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff}})
	model = updated.(BasicStateModel)
	if model.paletteSaveActive || model.paletteSavedDraft != "" {
		t.Fatalf("session restore retained pending palette draft: active=%t saved=%q", model.paletteSaveActive, model.paletteSavedDraft)
	}
	if model.InputBox.Value() != "" || model.PromptDraft != "" {
		t.Fatalf("session restore did not keep restored draft intact: input=%q prompt=%q", model.InputBox.Value(), model.PromptDraft)
	}
}

func TestSessionRestoreAcknowledgesHistoryAndResetsBasicView(t *testing.T) {
	model, client, target, handoff := newSessionRestoreViewFixture(t)
	previous := model.Session
	model.SetInput("stale draft")
	model.ModelSelectorVisible = true
	model.Selection = &agent.SelectionRequest{CommandID: "stale selection"}
	model.Receiving = true
	model.CancelRequested = true
	model.ActiveTurnID = "stale turn"
	model.TurnPhase = agent.TurnPhaseExecutingTool
	model.TurnDetail = "stale tool"
	model.LastActivity = time.Now()
	model.LatestToken = "stale token"
	model.Sidebar.SetTokenPeek("stale token")
	model.StopConfirmationUntil = time.Now().Add(time.Hour)
	model.PromptHistoryIndex = 1
	model.PromptHistoryDraft = "stale history draft"
	model.Subagents = []*SubagentTabState{{ID: "stale-child", Conversation: component.NewConversationModel()}}
	model.ActiveTabID = "stale-child"
	model.Initialized = true
	model.ViewWidth = 100
	model.ViewHeight = 30
	leased := handoff.Session()
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff}})
	model = updated.(BasicStateModel)
	current, err := client.EncodeHistory()
	if err != nil || string(current) != string(target.History) {
		t.Fatalf("view did not acknowledge target history: %s, %v", current, err)
	}
	if model.Session.ID() != target.ID || model.OutputBox.Title != "Saved target title" || model.OutputBox.Conversation != model.Conversation || model.TurnState != (TurnState{}) || model.LatestToken != "" || len(model.Subagents) != 0 || model.ActiveTabID != "" || model.PromptDraft != "" || model.InputBox.Value() != "" || model.ModelSelectorVisible || model.Selection != nil || !model.StopConfirmationUntil.IsZero() || model.PromptHistoryIndex != -1 || model.PromptHistoryDraft != "" || model.Focus != FocusInputBox {
		t.Fatalf("restore did not install and reset the basic view: %+v", model.GlobalState)
	}
	old, err := model.Database.GetConversationSession(previous.ID(), target.Directory)
	if err != nil || old.LeaseToken != "" {
		t.Fatalf("previous lease was not released after acknowledgment: %+v, %v", old, err)
	}
	if strings.Count(model.OutputBox.Content, "[Session interrupted]") != 1 {
		t.Fatalf("normalized transcript was not installed exactly once: %q", model.OutputBox.Content)
	}
}

func TestSessionRestoreAcknowledgesHistoryAndResetsFullScreenView(t *testing.T) {
	model, client, target, handoff := newSessionRestoreViewFixture(t)
	model.EnterKeyMode = component.EnterKeyModeNewline
	model.ReasoningCollapsed = true
	model.OutputBox.SetReasoningCollapsed(true)
	model.Initialized = true
	model.ViewWidth = 100
	model.ViewHeight = 30
	model.PromptDraft = "stale draft"
	model.Receiving = true
	model.CancelRequested = true
	model.ActiveTurnID = "stale turn"
	model.LatestToken = "stale token"
	full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	full.HelpVisible = true
	full.peekActive = true
	full.peekFrame = 1
	full.peekColorIndex = 2
	leased := handoff.Session()
	updated, _ := full.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff}})
	full = updated.(FullScreenOutputStateModel)
	current, err := client.EncodeHistory()
	if err != nil || string(current) != string(target.History) || full.Session.ID() != target.ID || full.OutputBox.Title != "Saved target title" || full.OutputBox.Conversation != full.Conversation {
		t.Fatalf("full-screen view did not install acquired aggregate: %s, %v", current, err)
	}
	if full.TurnState != (TurnState{}) || full.LatestToken != "" || full.PromptDraft != "" || full.HelpVisible || full.peekActive || full.peekFrame != 0 || full.peekColorIndex != 0 {
		t.Fatalf("full-screen restore retained transient state: %+v", full)
	}
	if !full.ReasoningCollapsed || !full.OutputBox.ReasoningCollapsed || full.EnterKeyMode != component.EnterKeyModeNewline {
		t.Fatalf("full-screen restore lost preferences: global reasoning=%t output reasoning=%t enter=%q", full.ReasoningCollapsed, full.OutputBox.ReasoningCollapsed, full.EnterKeyMode)
	}
	returned := full.returnToBasic(nil)
	if returned.InputBox.Value() != "" || returned.ModelSelectorVisible || returned.Selection != nil || returned.InputBox.EnterKeyMode != component.EnterKeyModeNewline || !returned.OutputBox.ReasoningCollapsed {
		t.Fatal("returning to basic view revived transient restore state")
	}
	if strings.Count(full.OutputBox.Content, "[Session interrupted]") != 1 {
		t.Fatalf("full-screen transcript normalization count changed: %q", full.OutputBox.Content)
	}
}

func TestSessionRestoreViewFailuresPreserveCurrentAggregate(t *testing.T) {
	for _, fullScreen := range []bool{false, true} {
		for _, boundary := range []string{"history_client", "directory", "lease", "renewal", "previous_save", "rejection"} {
			name := "basic/" + boundary
			if fullScreen {
				name = "full_screen/" + boundary
			}
			t.Run(name, func(t *testing.T) {
				model, client, target, handoff := newSessionRestoreViewFixture(t)
				original, err := client.EncodeHistory()
				if err != nil {
					t.Fatalf("encode original history: %v", err)
				}
				previous := model.Session
				conversation := model.Conversation
				model.PromptDraft = "preserve draft"
				model.ActiveTurnID = "preserve turn"
				model.LatestToken = "preserve token"
				switch boundary {
				case "history_client":
					model.Agent = &testAgentClient{}
				case "directory":
					model.Session.directory = t.TempDir()
				case "lease":
					if err := model.Database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumn("lease_expires_at", time.Now().Add(-time.Second)).Error; err != nil {
						t.Fatalf("expire prepared lease: %v", err)
					}
				case "renewal":
					failed := false
					if err := model.Database.Callback().Update().Before("gorm:update").Register("test:fail_commit_renewal", func(tx *gorm.DB) {
						if !failed {
							failed = true
							tx.AddError(errors.New("injected renewal failure"))
						}
					}); err != nil {
						t.Fatalf("register renewal failure: %v", err)
					}
				case "previous_save":
					updates := 0
					if err := model.Database.Callback().Update().Before("gorm:update").Register("test:fail_previous_save", func(tx *gorm.DB) {
						updates++
						if updates == 2 {
							tx.AddError(errors.New("injected previous-session save failure"))
						}
					}); err != nil {
						t.Fatal(err)
					}
				case "rejection":
					handoff.Reject(errors.New("handoff canceled before adoption"))
				}
				leased := handoff.Session()
				message := agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff}}
				var global GlobalState
				if fullScreen {
					full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
					updated, _ := full.Update(message)
					global = updated.(FullScreenOutputStateModel).GlobalState
				} else {
					updated, _ := model.Update(message)
					global = updated.(BasicStateModel).GlobalState
				}
				current, err := client.EncodeHistory()
				if err != nil || string(current) != string(original) || global.Session != previous || global.Conversation != conversation || global.PromptDraft != "preserve draft" || global.ActiveTurnID != "preserve turn" || global.LatestToken != "preserve token" {
					t.Fatalf("failed adoption changed current aggregate: %+v, history %s, %v", global, current, err)
				}
				warning := "Conversation session restore failed"
				if boundary == "previous_save" {
					warning = "Conversation autosave failed"
				}
				if global.SessionError != warning {
					t.Fatalf("failed adoption was not visible: %q", global.SessionError)
				}
				old, err := model.Database.GetConversationSession(previous.ID(), target.Directory)
				if err != nil || old.LeaseToken != previous.leaseToken {
					t.Fatalf("failed adoption released original lease: %+v, %v", old, err)
				}
				remaining, err := model.Database.GetConversationSession(target.ID, target.Directory)
				if err != nil || remaining.LeaseToken != "" {
					t.Fatalf("failed adoption retained target lease: %+v, %v", remaining, err)
				}
			})
		}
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

func TestSessionRestoreDispatchesStartupPromptOnceAfterCompletion(t *testing.T) {
	for _, fullScreen := range []bool{false, true} {
		name := "basic"
		if fullScreen {
			name = "full_screen"
		}
		t.Run(name, func(t *testing.T) {
			model, client, target, handoff := newSessionRestoreViewFixture(t)
			model.ensureRuntime().restorePending = true
			model.InitialMessage = "new startup prompt"
			commands := model.GlobalState.InitCommands()
			startup := commands[len(commands)-1]()
			updated, pendingCommand := model.Update(startup)
			model = updated.(BasicStateModel)
			if pendingCommand != nil || len(client.requests) != 0 {
				t.Fatal("startup prompt dispatched before restore completed")
			}
			events := make(chan *agent.Event, 1)
			events <- nil
			leased := handoff.Session()
			message := agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff}, events: events}
			var installed tea.Model
			var dispatch tea.Cmd
			if fullScreen {
				full := NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
				installed, dispatch = full.Update(message)
			} else {
				installed, dispatch = model.Update(message)
			}
			executeSessionRestoreTestCommand(dispatch)
			if len(client.requests) != 1 || client.requests[0].Content != "new startup prompt" {
				t.Fatalf("restore dispatched wrong work: %+v", client.requests)
			}
			installed, duplicate := installed.Update(startup)
			if duplicate != nil {
				t.Fatal("duplicate startup message dispatched work")
			}
			_, _ = installed.Update(message)
			if len(client.requests) != 1 {
				t.Fatal("replayed handoff dispatched the startup prompt again")
			}
			if _, err := model.Database.GetConversationSession(target.ID, target.Directory); err != nil {
				t.Fatalf("startup restore lost its target session: %v", err)
			}
		})
	}
}

func newSessionPersistenceViewFixture(t *testing.T, fullScreen bool) (tea.Model, *sessionRestoreTestClient, *db.DB) {
	t.Helper()
	database := newTestPromptDatabase(t)
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client := &sessionRestoreTestClient{Agent: agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(directory))}
	client.InitializeHistory()
	t.Cleanup(func() { _ = client.Exit() })
	model := NewBasicStateModelWithDB(database)
	model.Agent = client
	model.Session, err = NewSessionCoordinator(database, directory, client, model.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { model.GlobalState.Close() })
	var view tea.Model = model
	if fullScreen {
		view = NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	}
	view, _ = view.Update(tea.WindowSizeMsg{Width: 120, Height: 35})
	return view, client, database
}

func sessionPersistenceTestGlobal(view tea.Model) GlobalState {
	if model, ok := view.(BasicStateModel); ok {
		return model.GlobalState
	}
	return view.(FullScreenOutputStateModel).GlobalState
}

func TestSessionMutationPersistenceWithoutViewEvents(t *testing.T) {
	for _, fullScreen := range []bool{false, true} {
		name := "basic"
		if fullScreen {
			name = "full_screen"
		}
		t.Run(name, func(t *testing.T) {
			view, client, database := newSessionPersistenceViewFixture(t, fullScreen)
			global := sessionPersistenceTestGlobal(view)
			history, err := session.EncodeHistory([]llms.MessageContent{
				llms.TextParts(llms.ChatMessageTypeSystem, "system"),
				llms.TextParts(llms.ChatMessageTypeHuman, "prompt"),
				llms.TextParts(llms.ChatMessageTypeAI, "partial answer"),
			}, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := client.RestoreHistory(history); err != nil {
				t.Fatal(err)
			}
			if err := global.Conversation.AppendUserMessageForTurn("user", "turn", "prompt", "", ""); err != nil {
				t.Fatal(err)
			}
			model := global.Conversation.Transcript
			for _, mutate := range []func() error{
				func() error { return model.StartGeneration("turn", "generation") },
				func() error { return model.StartTextRun("text", "turn", "generation", transcript.KindAssistantText) },
				func() error { return model.AppendText("text", "partial answer") },
				func() error { return model.StartTool("tool", "turn", "generation", "call", "lookup", `{}`) },
				func() error { return model.FinishTool("tool", "result", "", transcript.StateSucceeded) },
				func() error { return model.FinishGeneration("turn", "generation", transcript.StateSucceeded) },
				func() error { return model.FinishTurn("turn", transcript.StateSucceeded) },
			} {
				if err := mutate(); err != nil {
					t.Fatal(err)
				}
				saved, err := database.GetConversationSession(global.Session.ID(), global.Session.directory)
				var persisted transcript.Snapshot
				if err != nil || json.Unmarshal(saved.Transcript, &persisted) != nil || !reflect.DeepEqual(persisted, model.Snapshot()) || string(saved.History) != string(history) {
					t.Fatalf("mutation did not persist a complete aggregate: %+v, %v", saved, err)
				}
			}
			if _, err := client.Pop(); err != nil {
				t.Fatal(err)
			}
			current, _ := client.EncodeHistory()
			global.Session.receiveHistory(session.HistoryMutation{Version: 1, Data: history})
			saved, err := database.GetConversationSession(global.Session.ID(), global.Session.directory)
			if err != nil || string(saved.History) != string(current) || saved.Preview != "prompt" {
				t.Fatalf("edit or stale notification changed the persisted aggregate: %+v, %v", saved, err)
			}
		})
	}
}

func TestSessionPersistenceFailuresRemainNonfatal(t *testing.T) {
	for _, fullScreen := range []bool{false, true} {
		for _, failure := range []string{"write", "ownership"} {
			name := "basic/" + failure
			if fullScreen {
				name = "full_screen/" + failure
			}
			t.Run(name, func(t *testing.T) {
				view, client, database := newSessionPersistenceViewFixture(t, fullScreen)
				global := sessionPersistenceTestGlobal(view)
				if failure == "ownership" {
					if err := database.Model(&db.ConversationSession{}).Where("id = ?", global.Session.ID()).UpdateColumns(map[string]any{
						"lease_token": "new-owner", "lease_expires_at": time.Now().Add(time.Hour),
					}).Error; err != nil {
						t.Fatal(err)
					}
				}
				writes := 0
				if err := database.Callback().Update().Before("gorm:update").Register("test:session_save", func(tx *gorm.DB) {
					writes++
					if failure == "write" {
						tx.AddError(errors.New("injected autosave failure"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				view, _ = view.Update(component.InputSubmitMsg{Value: "prompt"})
				global = sessionPersistenceTestGlobal(view)
				countAfterFailure := writes
				history, err := session.EncodeHistory([]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, "system"), llms.TextParts(llms.ChatMessageTypeHuman, "prompt")}, 1)
				if err != nil || client.RestoreHistory(history) != nil {
					t.Fatalf("history mutation failed: %v", err)
				}
				model := global.Conversation.Transcript
				turn := transcript.TurnID(global.ActiveTurnID)
				if err := model.StartGeneration(turn, "generation"); err != nil {
					t.Fatal(err)
				}
				if err := model.StartTextRun("text", turn, "generation", transcript.KindAssistantText); err != nil {
					t.Fatal(err)
				}
				if err := model.AppendText("text", "partial answer"); err != nil {
					t.Fatal(err)
				}
				view, _ = view.Update(waitForSessionPersistence(global.Session)())
				warning := "Conversation autosave failed"
				visibleWarning := "Autosave failed"
				if failure == "ownership" {
					warning = "Conversation session lease ownership lost"
					visibleWarning = "Lease lost"
				}
				global = sessionPersistenceTestGlobal(view)
				if !global.Receiving || global.SessionError != warning || !strings.Contains(view.View(), visibleWarning) || model.Snapshot().Items[1].Text != "partial answer" || model.Snapshot().Turns[0].State != transcript.StateRunning {
					t.Fatalf("write failure discarded partial state or was not visible: %+v, %+v", global, model.Snapshot())
				}
				view, _ = view.Update(tea.WindowSizeMsg{Width: 120, Height: 35})
				if sessionPersistenceTestGlobal(view).SessionError != warning {
					t.Fatal("ordinary UI update cleared the persistence warning")
				}
				if failure == "ownership" {
					_ = global.Session.Save(global.Conversation)
					_ = global.Session.Heartbeat()
					global.Close()
					if !global.Session.OwnershipLost() || writes != countAfterFailure {
						t.Fatalf("stale coordinator kept writing: writes = %d, want %d", writes, countAfterFailure)
					}
					current, err := database.GetConversationSession(global.Session.ID(), global.Session.directory)
					if err != nil || current.LeaseToken != "new-owner" {
						t.Fatalf("stale shutdown changed replacement ownership: %+v, %v", current, err)
					}
					return
				}
				if err := database.Callback().Update().Remove("test:session_save"); err != nil {
					t.Fatal(err)
				}
				if err := model.AppendText("text", " and more"); err != nil {
					t.Fatal(err)
				}
				view, _ = view.Update(waitForSessionPersistence(global.Session)())
				saved, err := database.GetConversationSession(global.Session.ID(), global.Session.directory)
				var snapshot transcript.Snapshot
				if err != nil || json.Unmarshal(saved.Transcript, &snapshot) != nil || snapshot.Items[1].Text != "partial answer and more" || string(saved.History) != string(history) || sessionPersistenceTestGlobal(view).SessionError != "" {
					t.Fatalf("recovery did not save retained partial content: %+v, %v", saved, err)
				}
			})
		}
	}
}

func TestSessionShutdownUsesFinalCoordinatorAfterSwitch(t *testing.T) {
	for _, fullScreen := range []bool{false, true} {
		name := "basic"
		if fullScreen {
			name = "full_screen"
		}
		t.Run(name, func(t *testing.T) {
			initial, client, target, handoff := newSessionRestoreViewFixture(t)
			originalHistory, err := client.EncodeHistory()
			if err != nil {
				t.Fatal(err)
			}
			old := initial.Session
			var view tea.Model = initial
			if fullScreen {
				view = NewFullScreenOutputStateModel(initial.GlobalState, initial.OutputBox)
			}
			view, _ = view.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, SessionHandoff: handoff}})
			global := sessionPersistenceTestGlobal(view)
			if global.Session.ID() != target.ID {
				t.Fatal("switch did not install target coordinator")
			}
			if err := global.Conversation.AppendUserMessageForTurn("fresh-user", "fresh-turn", "after switch", "", ""); err != nil {
				t.Fatal(err)
			}
			savedHistory, err := client.EncodeHistory()
			if err != nil {
				t.Fatal(err)
			}
			global.Session.mu.Lock()
			global.Session.snapshot.Preview = "final shutdown snapshot"
			global.Session.mu.Unlock()
			closeFinalSessionModel(view, &initial.GlobalState)
			current, err := initial.Database.GetConversationSession(target.ID, target.Directory)
			if err != nil || current.LeaseToken != "" || current.Preview != "final shutdown snapshot" || string(current.History) != string(savedHistory) {
				t.Fatalf("shutdown did not save/release the final coordinator: %+v, %v", current, err)
			}
			previous, err := initial.Database.GetConversationSession(old.ID(), target.Directory)
			if err != nil || previous.LeaseToken != "" || string(previous.History) != string(originalHistory) {
				t.Fatalf("restore publication contaminated the previous session: %+v, %v", previous, err)
			}
			if _, err := client.Pop(); err != nil {
				t.Fatal(err)
			}
			afterClose, err := initial.Database.GetConversationSession(target.ID, target.Directory)
			if err != nil || string(afterClose.History) != string(current.History) {
				t.Fatalf("closed coordinator kept observing mutations: %+v, %v", afterClose, err)
			}
		})
	}
}

type crashRecoveryTool struct {
	calls   atomic.Int32
	started chan struct{}
}

func (stub *crashRecoveryTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{
		Name: "crash_tool", Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
	}}
}

func (stub *crashRecoveryTool) Describe(context.Context, string) string {
	return "Crash recovery test tool"
}

func (stub *crashRecoveryTool) Use(ctx context.Context, input string) (any, error) {
	stub.calls.Add(1)
	if stub.started != nil {
		close(stub.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return "unexpected saved tool restart", nil
}

func writeCrashTestStream(writer http.ResponseWriter, delta map[string]any, reason string) error {
	writer.Header().Set("Content-Type", "text/event-stream")
	data, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": reason}}})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(writer, "data: %s\n\n", data)
	return err
}

func TestSessionCrashRecoveryWorker(t *testing.T) {
	mode := os.Getenv("GOLEMMUS_TEST_CRASH_MODE")
	if mode == "" {
		return
	}
	stub := &crashRecoveryTool{started: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if mode == "tool" {
			if err := writeCrashTestStream(writer, map[string]any{"content": "Starting saved tool.", "tool_calls": []any{map[string]any{
				"index": 0, "id": "saved-call", "type": "function", "function": map[string]any{"name": "crash_tool", "arguments": `{}`},
			}}}, "tool_calls"); err != nil {
				t.Error(err)
			}
			_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
			return
		}
		if err := writeCrashTestStream(writer, map[string]any{"content": "Partial text before crash."}, ""); err != nil {
			t.Error(err)
		}
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	database, err := db.InitDB(os.Getenv("GOLEMMUS_TEST_CRASH_DATABASE"))
	if err != nil {
		t.Fatal(err)
	}
	directory := os.Getenv("GOLEMMUS_TEST_CRASH_DIRECTORY")
	client := agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(directory), agent.WithTools(tool.NewRegistry(stub)),
		agent.WithAppConfig(&config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
			"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
		}}))
	client.InitializeHistory()
	model := NewBasicStateModelWithDB(database)
	model.Agent = client
	model.Session, err = NewSessionCoordinator(database, directory, client, model.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	if err := model.Conversation.AppendUserMessageForTurn("crash-user", "crash-turn", "original crash prompt", "", ""); err != nil {
		t.Fatal(err)
	}
	model.ActiveTurnID, model.Receiving = "crash-turn", true
	var view tea.Model = model
	if os.Getenv("GOLEMMUS_TEST_CRASH_VIEW") == "full_screen" {
		view = NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
	}
	events, _ := client.Subscribe()
	go client.Run()
	if err := client.Send(&agent.Request{TurnID: "crash-turn", Content: "original crash prompt"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event := <-events:
			view, _ = view.Update(agentEventMsg{event: event, events: events})
			ready := mode == "text" && event.Phase == agent.TurnPhaseStreamingText && event.Content == "Partial text before crash."
			if mode == "tool" && event.ToolCall != nil && event.ToolCall.State == agent.ToolCallStateStarted {
				select {
				case <-stub.started:
					ready = true
				case <-deadline:
					t.Fatal("tool did not begin execution")
				}
			}
			if ready {
				global := sessionPersistenceTestGlobal(view)
				if err := global.Session.Error(); err != nil {
					t.Fatal(err)
				}
				if err := json.NewEncoder(os.Stdout).Encode(global.Session.ID()); err != nil {
					t.Fatal(err)
				}
				select {}
			}
		case <-deadline:
			t.Fatal("worker did not persist active text or tool execution")
		}
	}
}

func TestSessionCrashRecoveryPreservesPartialStateAndNextPromptContext(t *testing.T) {
	for _, mode := range []string{"text", "tool"} {
		for _, viewName := range []string{"basic", "full_screen"} {
			t.Run(mode+"/"+viewName, func(t *testing.T) {
				directory, err := db.CanonicalDirectory(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(t.TempDir(), "crash.db")
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionCrashRecoveryWorker$", "-test.timeout=15s")
				command.Env = append(os.Environ(), "GOLEMMUS_TEST_CRASH_MODE="+mode, "GOLEMMUS_TEST_CRASH_VIEW="+viewName,
					"GOLEMMUS_TEST_CRASH_DATABASE="+path, "GOLEMMUS_TEST_CRASH_DIRECTORY="+directory)
				var stderr bytes.Buffer
				command.Stderr = &stderr
				stdout, err := command.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				waited := false
				stop := func() {
					if !waited {
						_ = command.Process.Kill()
						_ = command.Wait()
						waited = true
					}
				}
				t.Cleanup(stop)
				var id string
				ready := make(chan error, 1)
				go func() { ready <- json.NewDecoder(stdout).Decode(&id) }()
				select {
				case err := <-ready:
					if err != nil {
						stop()
						t.Fatalf("crash worker failed: %v\n%s", err, stderr.String())
					}
				case <-ctx.Done():
					stop()
					t.Fatalf("crash worker timed out: %s", stderr.String())
				}
				if err := command.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				if err := command.Wait(); err == nil {
					t.Fatal("worker exited cleanly instead of being killed")
				}
				waited = true
				database, err := db.InitDB(path)
				if err != nil {
					t.Fatal(err)
				}
				sqlDB, err := database.DB.DB()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sqlDB.Close() })
				saved, err := database.GetConversationSession(id, directory)
				if err != nil || saved.LeaseToken == "" || saved.LeaseExpiresAt == nil || !saved.LeaseExpiresAt.After(time.Now()) {
					t.Fatalf("killed worker did not retain its live lease and aggregate: %+v, %v", saved, err)
				}
				var before transcript.Snapshot
				if err := json.Unmarshal(saved.Transcript, &before); err != nil || len(before.Turns) != 1 || before.Turns[0].State != transcript.StateRunning {
					t.Fatalf("worker did not die during an active turn: %+v, %v", before, err)
				}
				if _, err := database.LeaseConversationSession(id, directory, "premature-owner", time.Minute); !errors.Is(err, db.ErrSessionLeased) {
					t.Fatalf("crashed lease was reclaimed before expiry: %v", err)
				}
				if err := database.Model(&db.ConversationSession{}).Where("id = ?", id).UpdateColumn("lease_expires_at", time.Now().Add(-time.Second)).Error; err != nil {
					t.Fatal(err)
				}
				requests := make(chan sasha.ChatCompletionRequest, 2)
				var requestCount atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					var body sasha.ChatCompletionRequest
					if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					requestCount.Add(1)
					requests <- body
					pending := make(map[string]bool)
					for _, message := range body.Messages {
						if message.Role == "tool" {
							delete(pending, message.ToolCallID)
							continue
						}
						if len(pending) != 0 {
							writer.Header().Set("Content-Type", "application/json")
							writer.WriteHeader(http.StatusBadRequest)
							_ = json.NewEncoder(writer).Encode(map[string]any{"error": map[string]any{"message": "tool calls require results before the next message"}})
							return
						}
						for _, call := range message.ToolCalls {
							pending[call.ID] = true
						}
					}
					if err := writeCrashTestStream(writer, map[string]any{"content": "Fresh response."}, "stop"); err != nil {
						t.Error(err)
					}
					_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
				}))
				defer server.Close()
				stub := &crashRecoveryTool{}
				client := agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(directory), agent.WithTools(tool.NewRegistry(stub)),
					agent.WithAppConfig(&config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{
						"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test"},
					}}))
				defer func() { client.Terminate(); _ = client.Exit() }()
				var view tea.Model
				for restore := 0; restore < 2; restore++ {
					handoff, err := client.PrepareSessionRestore(id)
					if err != nil {
						t.Fatal(err)
					}
					model := NewBasicStateModelWithDB(database)
					model.Agent = client
					conversation, coordinator, err := prepareSessionHandoff(database, directory, client, handoff)
					if err != nil {
						handoff.Reject(err)
						t.Fatal(err)
					}
					effect := SessionUpdate{RestoreHandoff: handoff, RestoredConversation: conversation, RestoredSession: coordinator}
					model.applySessionRestore(&effect)
					if err := handoff.Wait(); err != nil {
						t.Fatal(err)
					}
					view = model
					if viewName == "full_screen" {
						view = NewFullScreenOutputStateModel(model.GlobalState, model.OutputBox)
					}
					view, _ = view.Update(tea.WindowSizeMsg{Width: 120, Height: 35})
					global := sessionPersistenceTestGlobal(view)
					snapshot := global.Conversation.Transcript.Snapshot()
					if len(snapshot.Turns) != 1 || snapshot.Turns[0].State != transcript.StateIncomplete || strings.Count(view.View(), "[Session interrupted]") != 1 {
						t.Fatalf("repeated restore did not normalize exactly once: %+v\n%s", snapshot, view.View())
					}
					for index, generation := range before.Generations {
						if generation.State == transcript.StateRunning && snapshot.Generations[index].State != transcript.StateIncomplete {
							t.Fatalf("running generation was not marked incomplete: %+v", snapshot.Generations)
						}
					}
					found := false
					for _, item := range snapshot.Items {
						if mode == "text" && item.Kind == transcript.KindAssistantText {
							found = item.State == transcript.StateIncomplete && item.Text == "Partial text before crash."
						}
						if mode == "tool" && item.Kind == transcript.KindToolInvocation {
							found = item.State == transcript.StateIncomplete && item.Tool != nil && item.Tool.CallID == "saved-call" && item.Tool.Name == "crash_tool" && item.Tool.Arguments == `{}`
						}
					}
					current, err := client.EncodeHistory()
					if !found || err != nil || string(current) != string(saved.History) {
						t.Fatalf("crash restore lost partial state or changed saved context: %+v, %v", snapshot, err)
					}
					if restore == 0 {
						global.Close()
					}
				}
				t.Cleanup(func() { global := sessionPersistenceTestGlobal(view); global.Close() })
				events, unsubscribe := client.Subscribe()
				defer unsubscribe()
				done := make(chan struct{})
				go func() { defer close(done); client.Run() }()
				defer func() {
					client.Terminate()
					_ = client.Exit()
					select {
					case <-done:
					case <-time.After(time.Second):
						t.Error("restored agent did not stop")
					}
				}()
				if err := client.Send(&agent.Request{Kind: agent.RequestKindCommand, ID: "crash-startup-barrier", Command: &agent.UserCommand{Name: agent.CommandSessions}}); err != nil {
					t.Fatal(err)
				}
				deadline := time.After(5 * time.Second)
			startup:
				for {
					select {
					case event := <-events:
						if event.Kind == agent.EventKindTurn {
							t.Fatalf("saved work restarted before a fresh prompt: %+v", event)
						}
						if event.Kind == agent.EventKindSelection {
							break startup
						}
					case <-deadline:
						t.Fatal("restored agent did not reach its startup barrier")
					}
				}
				if requestCount.Load() != 0 || stub.calls.Load() != 0 {
					t.Fatal("restore restarted saved provider or tool work")
				}
				if viewName == "full_screen" {
					view, _ = view.Update(tea.KeyMsg{Type: tea.KeyEsc})
				}
				var send tea.Cmd
				view, send = view.Update(component.InputSubmitMsg{Value: "fresh prompt after crash"})
				executeSessionRestoreTestCommand(send)
			completion:
				for {
					select {
					case event := <-events:
						view, _ = view.Update(agentEventMsg{event: event, events: events})
						if event.End {
							if event.Phase != agent.TurnPhaseCompleted {
								t.Fatalf("fresh turn failed: %+v", event)
							}
							break completion
						}
					case <-deadline:
						t.Fatal("fresh prompt after crash did not complete")
					}
				}
				body := <-requests
				history, _, err := session.DecodeHistory(saved.History)
				expectedMessages := len(history) + 1
				if mode == "tool" {
					expectedMessages++
					result := body.Messages[len(history)]
					if result.Role != "tool" || result.ToolCallID != "saved-call" || !strings.Contains(result.Content, "interrupted") {
						t.Fatalf("saved tool was not closed as interrupted: %+v", result)
					}
				}
				if err != nil || len(body.Messages) != expectedMessages || body.Messages[len(body.Messages)-1].Content != "fresh prompt after crash" || requestCount.Load() != 1 || stub.calls.Load() != 0 {
					t.Fatalf("fresh provider request did not use restored context exactly once: %+v, %v", body, err)
				}
				if body.Messages[1].Content != "original crash prompt" {
					t.Fatalf("fresh request lost the original prompt: %+v", body.Messages)
				}
				if mode == "tool" && (len(body.Messages[2].ToolCalls) != 1 || body.Messages[2].ToolCalls[0].ID != "saved-call") {
					t.Fatalf("fresh request lost the saved structured tool context: %+v", body.Messages)
				}
			})
		}
	}
}

func TestSessionCoordinatorKeepsCanonicalStartupDirectory(t *testing.T) {
	for _, restore := range []bool{false, true} {
		name := "new"
		if restore {
			name = "restored"
		}
		t.Run(name, func(t *testing.T) {
			database := newTestPromptDatabase(t)
			directory, err := db.CanonicalDirectory(t.TempDir())
			if err != nil {
				t.Fatalf("resolve startup directory: %v", err)
			}
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(directory, alias); err != nil {
				t.Fatalf("create startup alias: %v", err)
			}
			history := agent.NewAgent()
			history.InitializeHistory()
			conversation := component.NewConversationModel()
			var coordinator *SessionCoordinator
			if restore {
				snapshot, err := sessionSnapshot(history, conversation)
				if err != nil {
					t.Fatalf("encode session: %v", err)
				}
				session, err := database.CreateConversationSession(directory, snapshot)
				if err != nil {
					t.Fatalf("create restore target: %v", err)
				}
				coordinator, err = RestoreSessionCoordinator(database, alias, session, history)
				if err != nil {
					t.Fatalf("restore coordinator: %v", err)
				}
			} else {
				coordinator, err = NewSessionCoordinator(database, alias, history, conversation)
				if err != nil {
					t.Fatalf("create coordinator: %v", err)
				}
			}
			defer coordinator.Close()
			if coordinator.directory != directory {
				t.Fatalf("coordinator directory = %q, want %q", coordinator.directory, directory)
			}
			other := t.TempDir()
			if err := os.Remove(alias); err != nil {
				t.Fatalf("remove original alias: %v", err)
			}
			if err := os.Symlink(other, alias); err != nil {
				t.Fatalf("redirect startup alias: %v", err)
			}
			t.Chdir(other)
			if err := coordinator.Save(conversation); err != nil {
				t.Fatalf("save after alias and working-directory change: %v", err)
			}
			session, err := database.GetConversationSession(coordinator.ID(), directory)
			if err != nil || session.Directory != directory {
				t.Fatalf("coordinator changed session directory: %+v, %v", session, err)
			}
			if _, err := AdoptRestoredSessionCoordinator(database, other, session, coordinator.leaseToken, history); err == nil {
				t.Fatal("adopted a session from a substituted directory")
			}
			if adopted, err := AdoptRestoredSessionCoordinator(database, directory, session, coordinator.leaseToken, history); err != nil || adopted.directory != directory {
				t.Fatalf("adopt canonical session = %+v, %v", adopted, err)
			}
		})
	}
}

func TestSessionCoordinatorSetTitlePersistsTitle(t *testing.T) {
	database := newTestPromptDatabase(t)
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve directory: %v", err)
	}
	client := &sessionRestoreTestClient{Agent: agent.NewAgent(agent.WithDB(database), agent.WithSessionDirectory(directory))}
	client.InitializeHistory()
	t.Cleanup(func() { _ = client.Exit() })
	coordinator, err := NewSessionCoordinator(database, directory, client, component.NewConversationModel())
	if err != nil {
		t.Fatalf("create session coordinator: %v", err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })

	coordinator.SetTitle("Persisted title")
	saved, err := database.GetConversationSession(coordinator.ID(), directory)
	if err != nil {
		t.Fatalf("get saved session: %v", err)
	}
	if saved.Title != "Persisted title" {
		t.Fatalf("saved title = %q, want %q", saved.Title, "Persisted title")
	}
}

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

// TestHubSessionStatusWarningPlumbing pins the remote persistence-warning
// path: hub session_status notifications map onto the canonical
// SessionError texts so the existing warning badges render unchanged.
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

// hubRestoreTestClient is a fake AgentClient that also commits hub-held
// restore handoffs (CommitHubRestore) like the remote client does.
type hubRestoreTestClient struct {
	*testAgentClient
	result wire.PrepareRestoreResult
	commit string
}

func (client *hubRestoreTestClient) CommitHubRestore(attachID string) (wire.PrepareRestoreResult, error) {
	client.commit = attachID
	return client.result, nil
}

// TestGlobalStateHubRestoreBranch pins the hub-mode EventKindSession path:
// a frame without a runtime handoff but with an attach id is committed
// through the client and the returned baseline replaces the conversation.
func TestGlobalStateHubRestoreBranch(t *testing.T) {
	baseline := projector.New()
	if err := baseline.AppendUserMessageForTurn("user:turn-hub", "turn-hub", "restored via hub", "test-model", "test"); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}
	baselineSnapshot := baseline.Snapshot()
	client := &hubRestoreTestClient{
		testAgentClient: &testAgentClient{},
		result: wire.PrepareRestoreResult{
			AttachID: "attach-hub",
			Session:  wire.SessionSummary{ID: "session-hub", Title: "Restored thread"},
			Window: wire.Window{
				Items:       baselineSnapshot.Items,
				Turns:       baselineSnapshot.Turns,
				Generations: baselineSnapshot.Generations,
			},
			TotalItems: len(baselineSnapshot.Items),
		},
	}
	model := newBasicStateModelWithConversation(nil, nil, "")
	model.Agent = client
	events := make(chan *agent.Event, 8)
	updated, _ := model.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession, AttachID: "attach-hub"}, events: events})
	current, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("updated model = %T, want BasicStateModel", updated)
	}
	if client.commit != "attach-hub" {
		t.Fatalf("commit attach = %q, want attach-hub", client.commit)
	}
	if current.Conversation == nil {
		t.Fatal("hub restore did not swap in the restored conversation")
	}
	var sawRestored bool
	for _, item := range current.Conversation.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindUserMessage && item.Text == "restored via hub" {
			sawRestored = true
		}
	}
	if !sawRestored {
		t.Fatalf("restored conversation = %#v, want the baseline user message", current.Conversation.Transcript.Snapshot().Items)
	}
	if current.SessionTitle != "Restored thread" {
		t.Fatalf("session title = %q, want Restored thread", current.SessionTitle)
	}

	// A frame with no attach id and no handoff keeps the legacy failure path.
	plain := &hubRestoreTestClient{testAgentClient: &testAgentClient{}}
	fallback := newBasicStateModelWithConversation(nil, nil, "")
	fallback.Agent = plain
	updated, _ = fallback.Update(agentEventMsg{event: &agent.Event{Kind: agent.EventKindSession}, events: events})
	fallbackCurrent, ok := updated.(BasicStateModel)
	if !ok {
		t.Fatalf("fallback model = %T, want BasicStateModel", updated)
	}
	if fallbackCurrent.SessionError != "Conversation session restore failed" {
		t.Fatalf("fallback SessionError = %q, want the restore failure", fallbackCurrent.SessionError)
	}
	if plain.commit != "" {
		t.Fatalf("fallback unexpectedly committed attach %q", plain.commit)
	}
}

// browserFlowTestClient is the hub client surface the session browser drives:
// a closed foreign-directory row attachable through the restore handshake,
// with a baseline window and one older transcript page behind it.
type browserFlowTestClient struct {
	attachCalls  []string
	tailCalls    []string
	watchedFor   string
	commits      []string
	detachCalls  []string
	viewRoleSeen bool
}

func (c *browserFlowTestClient) Send(*agent.Request) error { return nil }

func (c *browserFlowTestClient) Subscribe() (<-chan *agent.Event, func()) {
	stream := make(chan *agent.Event)
	return stream, func() { close(stream) }
}

func (c *browserFlowTestClient) Terminate() {}

func (c *browserFlowTestClient) SessionsScope() string { return "/work/a" }

func (c *browserFlowTestClient) SessionsDirectories() ([]string, error) {
	return []string{"/work/a", "/work/b"}, nil
}

func browserFlowRow(id, directory, title, state string, live bool) component.SessionBrowserRow {
	return component.SessionBrowserRow{
		ID: id, Directory: directory, Title: title, Preview: "preview " + title,
		State: state, Live: live, UpdatedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
	}
}

func (c *browserFlowTestClient) SessionsList(directory string) ([]component.SessionBrowserRow, error) {
	home := browserFlowRow("row-a", "/work/a", "home row", "live", true)
	foreign := browserFlowRow("foreign-row", "/work/b", "foreign row", "closed", false)
	switch directory {
	case "", "*":
		return []component.SessionBrowserRow{home, foreign}, nil
	case "/work/a":
		return []component.SessionBrowserRow{home}, nil
	case "/work/b":
		return []component.SessionBrowserRow{foreign}, nil
	}
	return nil, nil
}

func (c *browserFlowTestClient) AttachSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.attachCalls = append(c.attachCalls, sessionID)
	summary := wire.SessionSummary{ID: sessionID, Directory: "/work/b", Title: "foreign row"}
	return wire.SessionsAttachResult{
		SessionID: sessionID, Role: "controller", AttachSeq: 9,
		AttachID: "flow-attach", Session: &summary,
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

func (c *browserFlowTestClient) WatchSession(attach wire.SessionsAttachResult) error {
	c.watchedFor = attach.SessionID
	return nil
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
	msg, ok := cmd().(component.SessionBrowserRowsMsg)
	if !ok {
		t.Fatalf("browser listing produced %T, want SessionBrowserRowsMsg", cmd())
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
	updated, next := m.Update(cmd())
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
	m.SessionBrowser.Selected = selected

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

// foreignResumeCommandEvent is the attach_foreign hand-off a hub-built agent
// emits when a /sessions selection resumes a foreign-directory row.
func foreignResumeCommandEvent(sessionID string) *agent.Event {
	return &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
		RequestID: "foreign-resume-request", Name: agent.CommandSessions,
		Status: agent.CommandStatusAccepted, Code: "attach_foreign", Message: sessionID,
	}}
}

// TestForeignResumeCommandEventDrivesHubAttach pins the TUI half of the
// foreign-resume routing: the attach_foreign command event drives the existing
// hub attach flow (sessions_attach through the same seam the browser uses),
// and the completed attach binds the viewed conversation to the foreign
// session exactly like a browser attach.
func TestForeignResumeCommandEventDrivesHubAttach(t *testing.T) {
	client := &viewerSeedTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true
	model.ViewWidth, model.ViewHeight = 120, 40

	updated, cmd := model.Update(agentEventMsg{event: foreignResumeCommandEvent("foreign-row")})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("the attach_foreign hand-off emitted no attach command")
	}
	produced := cmd()
	resMsg, isAttach := produced.(sessionBrowserAttachResultMsg)
	if !isAttach {
		t.Fatalf("the attach command produced %T, want the browser-attach result message", produced)
	}
	if resMsg.Attach.SessionID != "foreign-row" || len(client.attachCalls) != 1 || client.attachCalls[0] != "foreign-row" {
		t.Fatalf("attach produced %+v after calls %v, want exactly one sessions_attach for foreign-row", resMsg.Attach, client.attachCalls)
	}
	applied, followUp := model.Update(resMsg)
	model, isModel := applied.(BasicStateModel)
	if !isModel {
		t.Fatalf("the attach result produced %T, want BasicStateModel", applied)
	}
	_ = followUp
	if model.tailPaging == nil || model.tailPaging.sessionID != "foreign-row" {
		t.Fatalf("tail paging = %+v, want the view bound to the foreign session", model.tailPaging)
	}
	if model.SessionRole == "" || model.SessionState != "live" {
		t.Fatalf("session role/state = %q/%q, want the completed controller attach", model.SessionRole, model.SessionState)
	}
}

// busyAttachTestClient answers sessions_attach with the hub's typed
// session_busy refusal.
type busyAttachTestClient struct {
	*browserFlowTestClient
}

func (c *busyAttachTestClient) AttachSession(sessionID string) (wire.SessionsAttachResult, error) {
	c.attachCalls = append(c.attachCalls, sessionID)
	return wire.SessionsAttachResult{}, errors.New("sessions_attach: session_busy: another connection controls this session")
}

// TestForeignResumeBusySurfacesCommandNoticeKeepsSelection pins the busy half
// on the client: a second controller on the target turns the attach into a
// session_busy command notice in the conversation, the view stays on the
// original session, and the /sessions selection state survives.
func TestForeignResumeBusySurfacesCommandNoticeKeepsSelection(t *testing.T) {
	client := &busyAttachTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true
	model.ViewWidth, model.ViewHeight = 120, 40
	model.Selection = &agent.SelectionRequest{Name: agent.CommandSessions, CommandID: "pending-selection"}

	updated, cmd := model.Update(agentEventMsg{event: foreignResumeCommandEvent("foreign-row")})
	model = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("the attach_foreign hand-off emitted no attach command")
	}
	noticeMsg, isEvent := cmd().(agentEventMsg)
	if !isEvent {
		t.Fatalf("the busy attach produced %T, want a command-notice event message", cmd())
	}
	applied, _ := model.Update(noticeMsg)
	model, isModel := applied.(BasicStateModel)
	if !isModel {
		t.Fatalf("the notice produced %T, want BasicStateModel", applied)
	}
	var sawBusy bool
	if model.Conversation != nil {
		for _, item := range model.Conversation.Snapshot().Items {
			if strings.Contains(item.Text, "session_busy") {
				sawBusy = true
			}
		}
	}
	if !sawBusy {
		t.Fatalf("conversation items = %v, want a session_busy command notice", conversationItemIDs(model.Conversation))
	}
	if model.tailPaging != nil {
		t.Fatalf("tail paging = %+v, want the viewed session untouched after a busy attach", model.tailPaging)
	}
	if model.Selection == nil || model.Selection.CommandID != "pending-selection" {
		t.Fatalf("selection = %+v, want the /sessions selection state intact", model.Selection)
	}
}

// TestForeignResumeRejectedCommandStaysPlainNotice pins that the interception
// only reacts to attach_foreign: the old rejection (what sim and local agents
// still produce) flows through as a plain command notice and never drives an
// attach.
func TestForeignResumeRejectedCommandStaysPlainNotice(t *testing.T) {
	client := &viewerSeedTestClient{browserFlowTestClient: &browserFlowTestClient{}}
	model := NewBasicStateModel()
	model.Agent = client
	model.CommandsLoaded = true

	rejected := &agent.Event{Kind: agent.EventKindCommand, Command: &agent.CommandEvent{
		RequestID: "rejected-resume", Name: agent.CommandSessions,
		Status: agent.CommandStatusRejected, Code: "session_unavailable", Message: "selected session belongs to another directory",
	}}
	updated, _ := model.Update(agentEventMsg{event: rejected})
	model = updated.(BasicStateModel)
	if len(client.attachCalls) != 0 {
		t.Fatalf("attach calls = %v, want no hub attach driven by the old rejection", client.attachCalls)
	}
	if model.tailPaging != nil {
		t.Fatalf("tail paging = %+v, want the view untouched", model.tailPaging)
	}
	var sawRejection bool
	if model.Conversation != nil {
		for _, item := range model.Conversation.Snapshot().Items {
			if strings.Contains(item.Text, "belongs to another directory") {
				sawRejection = true
			}
		}
	}
	if !sawRejection {
		t.Fatalf("conversation items = %v, want the rejection notice", conversationItemIDs(model.Conversation))
	}
}
