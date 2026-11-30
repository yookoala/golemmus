package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/transcript"
	"gorm.io/gorm"
)

func TestParseUserInput(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantText    string
		wantCommand *UserCommand
		wantErr     bool
		wantErrMsg  string
	}{
		{name: "ordinary text", input: "hello /models", wantText: "hello /models"},
		{name: "preserves prompt whitespace", input: "  hello  ", wantText: "  hello  "},
		{name: "model command", input: "  /models  ", wantCommand: &UserCommand{Name: CommandModel}},
		{name: "model arguments", input: "/models local model-a", wantCommand: &UserCommand{Name: CommandModel, Arguments: []string{"local", "model-a"}}},
		{name: "compact command", input: "/compact", wantCommand: &UserCommand{Name: CommandCompact}},
		{name: "compact flush command", input: "/compact:flush", wantCommand: &UserCommand{Name: CommandCompactFlush}},
		{name: "agents command", input: "/agents", wantCommand: &UserCommand{Name: CommandAgents}},
		{name: "agent argument", input: "/agents planner", wantCommand: &UserCommand{Name: CommandAgents, Arguments: []string{"planner"}}},
		{name: "agents rejects extra arguments", input: "/agents planner extra", wantErr: true, wantErrMsg: "usage: /agents [name]"},
		{name: "escaped command", input: "  //models  ", wantText: "  /models  "},
		{name: "unknown command", input: "/unknown", wantErr: true},
		{name: "legacy model command is unknown", input: "/model", wantErr: true, wantErrMsg: `unknown command "/model"`},
		{name: "invalid model arguments", input: "/models local", wantErr: true, wantErrMsg: "usage: /models [provider model]"},
		{name: "compact rejects arguments", input: "/compact now", wantErr: true},
		{name: "compact flush rejects arguments", input: "/compact:flush now", wantErr: true, wantErrMsg: "usage: /compact:flush"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseUserInput(test.input)
			if (err != nil) != test.wantErr {
				t.Fatalf("ParseUserInput error = %v, wantErr %t", err, test.wantErr)
			}
			if err != nil {
				if test.wantErrMsg != "" && err.Error() != test.wantErrMsg {
					t.Fatalf("ParseUserInput error = %q, want %q", err, test.wantErrMsg)
				}
				return
			}
			if got.Text != test.wantText || !reflect.DeepEqual(got.Command, test.wantCommand) {
				t.Fatalf("ParseUserInput = %#v, want text %q command %#v", got, test.wantText, test.wantCommand)
			}
		})
	}
}

func TestAgentCommandsListsRegisteredHandlersInOrder(t *testing.T) {
	a := newCommandTestAgent()
	want := []CommandInfo{
		{Name: CommandModel, Description: "Show or switch the active model"},
		{Name: CommandSessions, Description: "List, resume, or delete conversation sessions"},
		{Name: CommandCompact, Description: "Compact the conversation to free context"},
		{Name: CommandCompactFlush, Description: "Flush the cached model context size"},
		{Name: CommandAgents, Description: "Switch the active agent"},
	}
	if got := a.Commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Commands() = %#v, want %#v", got, want)
	}
}

func TestAgentRegisterCommand(t *testing.T) {
	a := newCommandTestAgent()
	handler := testCommandHandler{name: "external", description: "An external command"}
	if err := a.RegisterCommand(handler); err != nil {
		t.Fatalf("RegisterCommand() error = %v", err)
	}
	commands := a.Commands()
	if got := commands[len(commands)-1]; got != (CommandInfo{Name: "external", Description: "An external command"}) {
		t.Fatalf("registered command = %+v", got)
	}

	for _, test := range []struct {
		name    string
		handler CommandHandler
	}{
		{name: "empty name", handler: testCommandHandler{description: "Missing name"}},
		{name: "built-in duplicate", handler: testCommandHandler{name: CommandModel, description: "Duplicate"}},
		{name: "registered duplicate", handler: handler},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := a.RegisterCommand(test.handler); err == nil {
				t.Fatal("RegisterCommand() accepted an invalid name")
			}
		})
	}
}

type testCommandHandler struct {
	name        CommandName
	description string
}

func (h testCommandHandler) Name() CommandName   { return h.name }
func (h testCommandHandler) Description() string { return h.description }
func (testCommandHandler) Handle(*Request)       {}

func TestAgentSubscriptionPublishesInitialAgentState(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindAgentState })
	if event.AgentState == nil || event.AgentState.Name != "default" {
		t.Fatalf("initial agent state = %#v", event.AgentState)
	}
}

func TestAgentsCommandSwitchesProfilePromptAndSecurity(t *testing.T) {
	dir := t.TempDir()
	profileText := "---\ndescription: Read-only planner\nmodel: provider-b/model-b\npermissions:\n  - action: '*'\n    resource: '*'\n    effect: deny\n  - action: read\n    resource: '**'\n    effect: allow\n---\nPlan safely.\n"
	if err := os.WriteFile(filepath.Join(dir, "planner.md"), []byte(profileText), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newCommandTestAgent()
	a.spec.SetAgentDirs([]string{dir})
	a.InitializeHistory()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	_ = receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindAgentState && event.AgentState != nil && event.AgentState.Name == "default"
	})
	a.handleUserCommand(&Request{ID: "switch-planner", Command: &UserCommand{Name: CommandAgents, Arguments: []string{"planner"}}})
	stateEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindAgentState && event.AgentState != nil && event.AgentState.Name == "planner"
	})
	if stateEvent.AgentState.Description != "Read-only planner" {
		t.Fatalf("agent state = %+v", stateEvent.AgentState)
	}
	commandEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "switch-planner"
	})
	if commandEvent.Command.Status != CommandStatusSucceeded {
		t.Fatalf("agent switch event = %+v", commandEvent.Command)
	}
	messages := a.sess.Messages()
	if !strings.HasPrefix(messages[0].Parts[0].(llms.TextContent).Text, "Plan safely.") {
		t.Fatalf("system prompt = %#v", messages[0].Parts)
	}
	security := a.spec.SecurityContext()
	if security == nil || security.AgentName != "planner" || len(security.Rules) != 2 || security.Rules[1].Effect != tool.EffectAllow {
		t.Fatalf("security context = %#v", security)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-b" || state.ModelID != "model-b" {
		t.Fatalf("profile model state = %+v", state)
	}
	a.handleUserCommand(&Request{ID: "switch-default", Command: &UserCommand{Name: CommandAgents, Arguments: []string{"default"}}})
	_ = receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "switch-default"
	})
	if a.spec.SecurityContext() != nil || a.spec.AgentState().Name != "default" || !strings.HasPrefix(a.sess.Messages()[0].Parts[0].(llms.TextContent).Text, "You are a helpful assistant.") {
		t.Fatalf("default agent did not restore built-in profile")
	}
}

func TestAgentsCommandShowsMalformedProfileAndHotReloadsOnBack(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.md"), []byte("---\nunknown: true\n---\nprompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newCommandTestAgent()
	a.spec.SetAgentDirs([]string{dir})
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.handleUserCommand(&Request{ID: "agents-list", Command: &UserCommand{Name: CommandAgents}})
	selectionEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "agent_selection"
	})
	var broken bool
	for _, option := range selectionEvent.Selection.Options {
		if option.ID == "broken" && option.Label == "! broken" && !option.Disabled {
			broken = true
		}
	}
	if !broken {
		t.Fatalf("malformed profile missing or disabled: %+v", selectionEvent.Selection.Options)
	}
	a.handleUserCommand(&Request{ID: selectionEvent.Selection.CommandID, Command: &UserCommand{
		Name: CommandAgents, Continuation: selectionEvent.Selection.Continuation, Result: &CommandUIResult{OptionID: "broken"},
	}})
	diagnosticEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "agent_error"
	})
	if diagnosticEvent.Selection.Title != "Malformed Agent Config (broken)" || !strings.Contains(diagnosticEvent.Selection.Description, "2 | unknown: true") || !strings.Contains(diagnosticEvent.Selection.Description, "^") || len(diagnosticEvent.Selection.Options) != 1 || diagnosticEvent.Selection.Options[0].ID != "back" {
		t.Fatalf("diagnostic selection = %+v", diagnosticEvent.Selection)
	}
	if err := os.WriteFile(filepath.Join(dir, "reviewer.md"), []byte("---\ndescription: Review\n---\nReview carefully."), 0o600); err != nil {
		t.Fatal(err)
	}
	a.handleUserCommand(&Request{ID: diagnosticEvent.Selection.CommandID, Command: &UserCommand{
		Name: CommandAgents, Continuation: diagnosticEvent.Selection.Continuation, Result: &CommandUIResult{OptionID: "back"},
	}})
	reopened := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "agent_selection"
	})
	for _, option := range reopened.Selection.Options {
		if option.ID == "reviewer" {
			return
		}
	}
	t.Fatalf("hot-loaded reviewer profile missing: %+v", reopened.Selection.Options)
}

func TestAgentsCommandDirectMalformedSelectionReturnsDiagnostic(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.md"), []byte("---\nunknown: true\n---\nprompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newCommandTestAgent()
	a.spec.SetAgentDirs([]string{dir})
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.handleUserCommand(&Request{ID: "direct-broken", Command: &UserCommand{Name: CommandAgents, Arguments: []string{"broken"}}})
	commandEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "direct-broken"
	})
	if commandEvent.Command.Status != CommandStatusFailed || commandEvent.Command.Code != "malformed_agent" || !strings.Contains(commandEvent.Command.Message, "2 | unknown: true") || !strings.Contains(commandEvent.Command.Message, "^") {
		t.Fatalf("malformed profile response = %+v", commandEvent.Command)
	}
}

func TestModelCommandRejectsInvalidArgumentCountWithPluralUsage(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.handleUserCommand(&Request{ID: "invalid-model-arguments", Command: &UserCommand{
		Name: CommandModel, Arguments: []string{"local"},
	}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "invalid_arguments" || event.Command.Message != "usage: /models [provider model]" {
		t.Fatalf("invalid model argument response = %+v", event.Command)
	}
}

func TestCommandContinuationJSONRoundTripAndValidation(t *testing.T) {
	state := json.RawMessage(`{"models":[{"id":"m1"},{"id":"m2"}],"step":{"index":2}}`)
	continuation := CommandContinuation{
		Version:     CommandContinuationVersion,
		Command:     CommandModel,
		Correlation: "selection-1",
		State:       state,
	}
	encoded, err := continuation.Marshal()
	if err != nil {
		t.Fatalf("marshal continuation: %v", err)
	}
	got, err := ParseCommandContinuation(encoded, CommandModel)
	if err != nil {
		t.Fatalf("parse continuation: %v", err)
	}
	if got.Correlation != continuation.Correlation || !jsonEqual(got.State, state) {
		t.Fatalf("round-trip continuation = %#v, want %#v", got, continuation)
	}

	for _, test := range []struct {
		name string
		data json.RawMessage
		cmd  CommandName
	}{
		{name: "malformed json", data: json.RawMessage(`{`), cmd: CommandModel},
		{name: "wrong command", data: encoded, cmd: CommandCompact},
		{name: "empty", data: nil, cmd: CommandModel},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ParseCommandContinuation(test.data, test.cmd); err == nil {
				t.Fatal("expected invalid continuation to be rejected")
			}
		})
	}

	oversized := CommandContinuation{Version: CommandContinuationVersion, Command: CommandModel, Correlation: "id", State: json.RawMessage(`"` + strings.Repeat("x", (1<<20)+1) + `"`)}
	if err := oversized.Validate(CommandModel); err == nil {
		t.Fatal("expected oversized continuation state to be rejected")
	}
}

func TestCommandUIResultValidation(t *testing.T) {
	for _, test := range []struct {
		name  string
		value CommandUIResult
		valid bool
	}{
		{name: "selected", value: CommandUIResult{OptionID: "option-1"}, valid: true},
		{name: "canceled", value: CommandUIResult{Cancelled: true}, valid: true},
		{name: "missing result", value: CommandUIResult{}},
		{name: "selection and cancel", value: CommandUIResult{OptionID: "option-1", Cancelled: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := test.value.Validate()
			if (err == nil) != test.valid {
				t.Fatalf("Validate() error = %v, valid = %t", err, test.valid)
			}
		})
	}
}

func jsonEqual(left, right json.RawMessage) bool {
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

func newCommandTestAgent(options ...AgentOption) *Agent {
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a", Models: []string{"model-a"}},
			"provider-b": {Name: "Provider B", Model: "model-b", Models: []string{"model-b"}},
		},
	}
	options = append(options, WithAppConfig(appConfig))
	return NewAgent(options...)
}

func receiveEvent(t *testing.T, events <-chan *Event, match func(*Event) bool) *Event {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case event := <-events:
			if match(event) {
				return event
			}
		case <-timer.C:
			t.Fatal("timed out waiting for expected agent event")
		}
	}
}

func TestModelCommandSelectionContinuationRoundTrip(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	firstEvents, unsubscribeFirst := a.Subscribe()
	defer unsubscribeFirst()
	a.handleUserCommand(&Request{ID: "selection-1", Command: &UserCommand{Name: CommandModel}})
	selectionEvent := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindSelection })
	secondSelection := receiveEvent(t, firstEvents, func(event *Event) bool { return event.Kind == EventKindSelection })
	selection := selectionEvent.Selection
	if selection == nil || selection.Name != CommandModel || selection.CommandID != "selection-1" || len(selection.Options) != 2 {
		t.Fatalf("unexpected selection request: %+v", selection)
	}
	if secondSelection.Selection == nil || secondSelection.Selection.CommandID != selection.CommandID {
		t.Fatalf("second subscriber missed selection event: %+v", secondSelection)
	}
	continuation, err := ParseCommandContinuation(selection.Continuation, CommandModel)
	if err != nil || continuation.Correlation != "selection-1" {
		t.Fatalf("selection continuation = %+v, err=%v", continuation, err)
	}
	optionID := ""
	for _, option := range selection.Options {
		if option.Label == "model-b" {
			optionID = option.ID
		}
	}
	if optionID == "" {
		t.Fatal("model-b option was not offered")
	}
	a.handleUserCommand(&Request{
		ID:   "selection-1",
		Kind: RequestKindCommand,
		Command: &UserCommand{
			Name: CommandModel, Continuation: selection.Continuation,
			Result: &CommandUIResult{OptionID: optionID},
		},
	})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindModelState && event.ModelState != nil && event.ModelState.ModelID == "model-b"
	})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.Status == CommandStatusSucceeded
	})
	stateEvent := receiveEvent(t, firstEvents, func(event *Event) bool {
		return event.Kind == EventKindModelState && event.ModelState != nil && event.ModelState.ModelID == "model-b"
	})
	if stateEvent.ModelState.ProviderKey != "provider-b" {
		t.Fatalf("model-state event was not broadcast to the second subscriber: %+v", stateEvent.ModelState)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-b" || state.ModelID != "model-b" {
		t.Fatalf("selected model was not applied: %+v", state)
	}
}

func TestModelContinuationRejectsWrongCorrelation(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: "original",
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	a.handleUserCommand(&Request{ID: "different", Command: &UserCommand{
		Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{Cancelled: true},
	}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "invalid_continuation" {
		t.Fatalf("wrong correlation was not rejected: %+v", event.Command)
	}
}

func TestModelContinuationCancellationDoesNotSwitch(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: "cancelled-selection",
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	a.handleUserCommand(&Request{ID: "cancelled-selection", Command: &UserCommand{
		Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{Cancelled: true},
	}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusCanceled || a.ActiveModelState().ModelID != "model-a" {
		t.Fatalf("canceled model selection changed state or status: command=%+v model=%+v", event.Command, a.ActiveModelState())
	}
}

func TestModelContinuationRevalidatesCurrentAvailability(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	state, err := json.Marshal(modelSelectionState{Targets: []modelSelectionTarget{{
		OptionID: "stale-option", Model: ModelInfo{ProviderKey: "provider-b", ID: "removed-model"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: "stale-selection", State: state,
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	a.handleUserCommand(&Request{ID: "stale-selection", Command: &UserCommand{
		Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: "stale-option"},
	}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "model_unavailable" {
		t.Fatalf("stale model option was not rejected: %+v", event.Command)
	}
}

func TestModelContinuationRejectsDisabledOption(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	state, err := json.Marshal(modelSelectionState{Targets: []modelSelectionTarget{{
		OptionID: "disabled-option", Model: ModelInfo{ProviderKey: "provider-b", ID: "model-b"}, Disabled: true,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: "disabled-selection", State: state,
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	a.handleUserCommand(&Request{ID: "disabled-selection", Command: &UserCommand{
		Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: "disabled-option"},
	}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "disabled_option" {
		t.Fatalf("disabled model option was not rejected: %+v", event.Command)
	}
}

func TestSessionDeleteRequiresIssuedSingleUseConfirmation(t *testing.T) {
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	a := newCommandTestAgent(WithDB(database))
	a.InitializeHistory()
	history, err := a.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	transcriptData, err := json.Marshal(transcript.New().Snapshot())
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}
	session, err := database.CreateConversationSession(".", db.SessionSnapshot{History: history, Transcript: transcriptData, Preview: "delete target"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	issueList := func(requestID string) *SelectionRequest {
		a.handleUserCommand(&Request{ID: requestID, Command: &UserCommand{Name: CommandSessions}})
		return receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == requestID
		}).Selection
	}
	list := issueList("list-direct-confirm")
	a.handleUserCommand(&Request{ID: list.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: list.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "confirm_delete"}}})
	rejected := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == list.CommandID
	})
	if rejected.Command.Code != "invalid_action" {
		t.Fatalf("direct list confirmation = %+v, want invalid_action", rejected.Command)
	}
	if _, err := database.GetConversationSession(session.ID, "."); err != nil {
		t.Fatalf("direct confirmation deleted session: %v", err)
	}

	list = issueList("list-request-delete")
	a.handleUserCommand(&Request{ID: list.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: list.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "request_delete"}}})
	confirmation := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "confirm_delete"
	}).Selection
	a.handleUserCommand(&Request{ID: confirmation.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: confirmation.Continuation, Result: &CommandUIResult{Cancelled: true}}})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == confirmation.CommandID && event.Command.Status == CommandStatusCanceled
	})
	a.handleUserCommand(&Request{ID: confirmation.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: confirmation.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "confirm_delete"}}})
	replay := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == confirmation.CommandID
	})
	if replay.Command.Code != "invalid_continuation" {
		t.Fatalf("replayed confirmation = %+v, want invalid_continuation", replay.Command)
	}
	if _, err := database.GetConversationSession(session.ID, "."); err != nil {
		t.Fatalf("replayed confirmation deleted session: %v", err)
	}

	list = issueList("list-replaced-confirmation")
	a.handleUserCommand(&Request{ID: list.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: list.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "request_delete"}}})
	confirmation = receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "confirm_delete"
	}).Selection
	if !strings.Contains(confirmation.Description, session.ID) || !strings.Contains(confirmation.Options[0].Label, session.ID) {
		t.Fatalf("confirmation does not identify its session: %+v", confirmation)
	}
	_ = issueList("replacement-list")
	a.handleUserCommand(&Request{ID: confirmation.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: confirmation.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "confirm_delete"}}})
	replaced := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == confirmation.CommandID
	})
	if replaced.Command.Code != "invalid_continuation" {
		t.Fatalf("replaced confirmation = %+v, want invalid_continuation", replaced.Command)
	}

	list = issueList("list-unknown-action")
	a.handleUserCommand(&Request{ID: list.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: list.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "erase_everything"}}})
	unknownAction := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == list.CommandID
	})
	if unknownAction.Command.Status != CommandStatusRejected {
		t.Fatalf("unknown action = %+v, want rejection", unknownAction.Command)
	}

	list = issueList("list-confirm-delete")
	a.handleUserCommand(&Request{ID: list.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: list.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "request_delete"}}})
	confirmation = receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "confirm_delete"
	}).Selection
	a.handleUserCommand(&Request{ID: confirmation.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: confirmation.Continuation, Result: &CommandUIResult{OptionID: session.ID, Action: "confirm_delete"}}})
	deleted := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == confirmation.CommandID
	})
	if deleted.Command.Status != CommandStatusSucceeded {
		t.Fatalf("confirmed deletion = %+v, want success", deleted.Command)
	}
	if _, err := database.GetConversationSession(session.ID, "."); !errors.Is(err, db.ErrSessionNotFound) {
		t.Fatalf("confirmed deletion did not remove session: %v", err)
	}
}

func TestSessionCommandsKeepStartupDirectoryAfterWorkingDirectoryChange(t *testing.T) {
	startup := t.TempDir()
	other := t.TempDir()
	t.Chdir(startup)
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	a := newCommandTestAgent(WithDB(database))
	a.InitializeHistory()
	history, err := a.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	transcriptData, err := json.Marshal(transcript.New().Snapshot())
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}
	initial, err := database.CreateConversationSession(startup, db.SessionSnapshot{History: history, Transcript: transcriptData, Preview: "startup session"})
	if err != nil {
		t.Fatalf("create startup session: %v", err)
	}
	if _, err := database.CreateConversationSession(other, db.SessionSnapshot{History: history, Transcript: transcriptData, Preview: "other session"}); err != nil {
		t.Fatalf("create other session: %v", err)
	}
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	t.Chdir(other)
	a.handleUserCommand(&Request{ID: "startup-list", Command: &UserCommand{Name: CommandSessions}})
	selection := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil
	}).Selection
	if len(selection.Options) != 1 || selection.Options[0].ID != initial.ID {
		t.Fatalf("list after working-directory change = %+v, want only startup session %s", selection.Options, initial.ID)
	}
}

type sessionCommandFixture struct {
	client    *Agent
	database  *db.DB
	directory string
	snapshot  db.SessionSnapshot
	events    <-chan *Event
}

func newSessionCommandFixture(t *testing.T, options ...AgentOption) sessionCommandFixture {
	t.Helper()
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve startup directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatalf("get SQL database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	options = append([]AgentOption{WithDB(database), WithSessionDirectory(directory)}, options...)
	client := newCommandTestAgent(options...)
	client.InitializeHistory()
	history, err := client.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	transcriptData, err := json.Marshal(transcript.New().Snapshot())
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}
	events, unsubscribe := client.Subscribe()
	t.Cleanup(unsubscribe)
	return sessionCommandFixture{client: client, database: database, directory: directory, snapshot: db.SessionSnapshot{History: history, Transcript: transcriptData}, events: events}
}

func (fixture sessionCommandFixture) create(t *testing.T, directory, preview string) db.ConversationSession {
	t.Helper()
	snapshot := fixture.snapshot
	snapshot.Preview = preview
	session, err := fixture.database.CreateConversationSession(directory, snapshot)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return session
}

func (fixture sessionCommandFixture) list(t *testing.T, correlation string) *SelectionRequest {
	t.Helper()
	fixture.client.handleUserCommand(&Request{ID: correlation, Command: &UserCommand{Name: CommandSessions}})
	return receiveEvent(t, fixture.events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == correlation
	}).Selection
}

func (fixture sessionCommandFixture) reply(t *testing.T, selection *SelectionRequest, result CommandUIResult) *CommandEvent {
	t.Helper()
	fixture.client.handleUserCommand(&Request{ID: selection.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: selection.Continuation, Result: &result}})
	return receiveEvent(t, fixture.events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == selection.CommandID
	}).Command
}

func (fixture sessionCommandFixture) requestDelete(t *testing.T, selection *SelectionRequest, id string) *SelectionRequest {
	t.Helper()
	fixture.client.handleUserCommand(&Request{ID: selection.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: selection.Continuation, Result: &CommandUIResult{OptionID: id, Action: "request_delete"}}})
	return receiveEvent(t, fixture.events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.Interaction == "confirm_delete"
	}).Selection
}

func TestSessionSelectorDisablesIneligibleEntriesAndRejectsActions(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	eligible := fixture.create(t, fixture.directory, "eligible")
	invalid := make(map[string]db.ConversationSession)
	for _, reason := range []string{"history", "transcript", "version", "live_lease"} {
		session := fixture.create(t, fixture.directory, reason)
		changes := make(map[string]any)
		switch reason {
		case "history":
			changes["history"] = []byte(`{"invalid":true}`)
		case "transcript":
			changes["transcript"] = []byte(`{"invalid":true}`)
		case "version":
			changes["version"] = db.ConversationSessionVersion + 1
		case "live_lease":
			changes["lease_token"], changes["lease_expires_at"] = "active-owner", time.Now().Add(time.Hour)
		}
		if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", session.ID).UpdateColumns(changes).Error; err != nil {
			t.Fatal(err)
		}
		current, err := fixture.database.GetConversationSession(session.ID, fixture.directory)
		if err != nil {
			t.Fatal(err)
		}
		invalid[session.ID] = current
	}
	selection := fixture.list(t, "disabled-entries")
	if len(selection.Options) != len(invalid)+1 {
		t.Fatalf("selector entries = %+v", selection.Options)
	}
	for _, option := range selection.Options {
		if option.ID == eligible.ID {
			if option.Disabled {
				t.Fatal("eligible entry was disabled")
			}
			continue
		}
		session, exists := invalid[option.ID]
		if !exists || !option.Disabled || !strings.HasPrefix(option.Description, session.Preview+" (") || !strings.HasSuffix(option.Description, ")") {
			t.Fatalf("ineligible entry lacked a disabled action and explanation: %+v", option)
		}
	}
	for id, before := range invalid {
		for _, action := range []string{"resume", "request_delete", "confirm_delete"} {
			selection := fixture.list(t, "disabled-"+action)
			result := fixture.reply(t, selection, CommandUIResult{OptionID: id, Action: action})
			if result.Status == CommandStatusAccepted || result.Status == CommandStatusSucceeded || result.Code == "" {
				t.Fatalf("ineligible %s action was not rejected: %+v", action, result)
			}
			after, err := fixture.database.GetConversationSession(id, fixture.directory)
			if err != nil || after.Version != before.Version || after.LeaseToken != before.LeaseToken || !after.UpdatedAt.Equal(before.UpdatedAt) || string(after.History) != string(before.History) || string(after.Transcript) != string(before.Transcript) {
				t.Fatalf("ineligible %s action mutated a session: %+v, %v", action, after, err)
			}
		}
	}
}

func TestSessionsCommandAllDirectoriesView(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	local := fixture.create(t, fixture.directory, "local session")
	foreignDirectory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("resolve foreign directory: %v", err)
	}
	foreign := fixture.create(t, foreignDirectory, "foreign session")
	incompatible := fixture.create(t, foreignDirectory, "incompatible foreign")
	if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", incompatible.ID).Update("version", db.ConversationSessionVersion+1).Error; err != nil {
		t.Fatalf("bump incompatible session version: %v", err)
	}

	scoped := fixture.list(t, "scoped-default")
	if len(scoped.Options) != 1 || scoped.Options[0].ID != local.ID {
		t.Fatalf("default scoped listing = %+v, want only local session %s", scoped.Options, local.ID)
	}
	if scoped.Description != "" {
		t.Fatalf("default scoped listing gained a description: %q", scoped.Description)
	}
	if scopedState, ok := fixture.client.manager.PeekSelection("scoped-default"); !ok || scopedState.Directory != fixture.directory {
		t.Fatalf("scoped selection state = %+v, %v; want directory %q", scopedState, ok, fixture.directory)
	}

	fixture.client.SetSessionsScope(SessionsScopeAll)
	all := fixture.list(t, "all-directories")
	options := make(map[string]SelectionOption, len(all.Options))
	for _, option := range all.Options {
		options[option.ID] = option
	}
	foreignOption, present := options[foreign.ID]
	if !present || !foreignOption.Disabled {
		t.Fatalf("foreign session option = %+v (present=%t); want a disabled option", foreignOption, present)
	}
	if !strings.Contains(foreignOption.Description, foreignDirectory) {
		t.Fatalf("foreign option lacks the foreign directory in its description: %+v", foreignOption)
	}
	if option, present := options[incompatible.ID]; !present || !option.Disabled {
		t.Fatalf("incompatible foreign option = %+v (present=%t); want disabled", option, present)
	}
	if option, present := options[local.ID]; !present || option.Disabled {
		t.Fatalf("local option in all-directories view = %+v (present=%t); want enabled", option, present)
	}
	if all.Description == "" {
		t.Fatal("all-directories listing lacks a scope description")
	}
	if allState, ok := fixture.client.manager.PeekSelection("all-directories"); !ok || allState.Directory != "" {
		t.Fatalf("all-directories selection state = %+v, %v; want an empty directory", allState, ok)
	}

	rejected := fixture.reply(t, all, CommandUIResult{OptionID: foreign.ID, Action: "resume"})
	if rejected.Status != CommandStatusRejected || rejected.Code != "session_unavailable" {
		t.Fatalf("forced foreign resume = %+v; want rejected session_unavailable", rejected)
	}

	if scope := fixture.client.CycleSessionsScope(1); scope != fixture.directory {
		t.Fatalf("cycle from all scope = %q; want manager directory %q", scope, fixture.directory)
	}
	rescoped := fixture.list(t, "after-cycle")
	if len(rescoped.Options) != 1 || rescoped.Options[0].ID != local.ID {
		t.Fatalf("listing after cycling scope = %+v, want only local session %s", rescoped.Options, local.ID)
	}

	stale := fixture.reply(t, all, CommandUIResult{OptionID: foreign.ID, Action: "resume"})
	if stale.Status != CommandStatusRejected || stale.Code != "invalid_continuation" {
		t.Fatalf("replayed all-directories token = %+v; want rejected invalid_continuation", stale)
	}
}

func TestSessionRestorePreservesHistoryUntilHandoffAcknowledgment(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	archived := newCommandTestAgent()
	archived.InitializeHistory()
	archived.appendUserPrompt("saved target prompt")
	targetHistory, err := archived.EncodeHistory()
	if err != nil {
		t.Fatalf("encode target history: %v", err)
	}
	snapshot := fixture.snapshot
	snapshot.History = targetHistory
	target, err := fixture.database.CreateConversationSession(fixture.directory, snapshot)
	if err != nil {
		t.Fatalf("create target session: %v", err)
	}
	original, err := fixture.client.EncodeHistory()
	if err != nil {
		t.Fatalf("encode original history: %v", err)
	}
	var mutations []session.HistoryMutation
	defer fixture.client.SubscribeHistory(func(mutation session.HistoryMutation) { mutations = append(mutations, mutation) })()
	selection := fixture.list(t, "restore-handoff")
	finished := make(chan struct{})
	var handoff *session.SessionRestoreHandoff
	go func() {
		defer close(finished)
		fixture.client.handleUserCommand(&Request{ID: selection.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: selection.Continuation, Result: &CommandUIResult{OptionID: target.ID, Action: "resume"}}})
	}()
	t.Cleanup(func() {
		_ = fixture.client.Exit()
		if handoff != nil {
			_ = handoff.Wait()
		}
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("restore handler did not stop")
		}
	})
	event := receiveEvent(t, fixture.events, func(event *Event) bool {
		return event.Kind == EventKindSession && event.Session != nil
	})
	handoff = event.SessionHandoff
	current, err := fixture.client.EncodeHistory()
	if err != nil || string(current) != string(original) {
		t.Fatalf("restore changed history before UI acknowledgment: %s, %v; want %s", current, err, original)
	}
	if len(mutations) != 1 || string(mutations[0].Data) != string(original) {
		t.Fatal("restore published target history before acknowledgment")
	}
	if err := handoff.Commit(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(mutations) != 2 || mutations[1].Err != nil || string(mutations[1].Data) != string(targetHistory) {
		t.Fatalf("acknowledged restore did not publish target history: %+v", mutations)
	}
}

func TestSessionRestoreRejectsBusyOperation(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "target")
	selection := fixture.list(t, "busy-restore")
	if !fixture.client.tryBeginCommandOperation() {
		t.Fatal("establish active operation")
	}
	defer fixture.client.finishOperation()
	rejected := fixture.reply(t, selection, CommandUIResult{OptionID: target.ID, Action: "resume"})
	if rejected.Status != CommandStatusRejected || rejected.Code != "busy" {
		t.Fatalf("busy restore = %+v, want rejection", rejected)
	}
	if handoff, err := fixture.client.PrepareSessionRestore(target.ID); handoff != nil || !errors.Is(err, ErrSessionRestoreBusy) {
		t.Fatalf("busy startup restore = %+v, %v", handoff, err)
	}
	got, err := fixture.database.GetConversationSession(target.ID, fixture.directory)
	if err != nil || got.LeaseToken != "" {
		t.Fatalf("busy rejection acquired a target lease: %+v, %v", got, err)
	}
}

func TestSessionRestoreFailuresPreserveHistoryAndLeases(t *testing.T) {
	for _, boundary := range []string{"acquisition", "history", "transcript", "normalization", "version", "adoption", "ownership", "expired", "directory", "context", "shutdown"} {
		t.Run(boundary, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fixture := newSessionCommandFixture(t, WithContext(ctx))
			previous := fixture.create(t, fixture.directory, "previous")
			if _, err := fixture.database.LeaseConversationSession(previous.ID, fixture.directory, "previous-owner", time.Hour); err != nil {
				t.Fatalf("lease previous session: %v", err)
			}
			original, err := fixture.client.EncodeHistory()
			if err != nil {
				t.Fatalf("encode original history: %v", err)
			}
			target := fixture.create(t, fixture.directory, "target")
			changes := make(map[string]any)
			switch boundary {
			case "acquisition":
				if _, err := fixture.database.LeaseConversationSession(target.ID, fixture.directory, "other-owner", time.Hour); err != nil {
					t.Fatalf("lease competing target: %v", err)
				}
			case "history", "transcript":
				changes[boundary] = []byte("corrupt")
			case "normalization":
				changes["transcript"] = []byte("{}")
			case "version":
				changes["version"] = db.ConversationSessionVersion + 1
			}
			if len(changes) != 0 {
				if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumns(changes).Error; err != nil {
					t.Fatalf("inject preparation failure: %v", err)
				}
			}
			handoff, restoreErr := fixture.client.PrepareSessionRestore(target.ID)
			if handoff != nil {
				t.Cleanup(func() { handoff.Reject(errors.New("test cleanup")) })
				install := func() error { return nil }
				switch boundary {
				case "adoption":
					install = func() error { return errors.New("injected adoption failure") }
				case "ownership":
					if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumn("lease_token", "other-owner").Error; err != nil {
						t.Fatalf("replace target lease: %v", err)
					}
				case "expired":
					if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumn("lease_expires_at", time.Now().Add(-time.Second)).Error; err != nil {
						t.Fatalf("expire target lease: %v", err)
					}
				case "directory":
					if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumn("directory", t.TempDir()).Error; err != nil {
						t.Fatalf("move target session: %v", err)
					}
				case "context":
					cancel()
				case "shutdown":
					_ = fixture.client.Exit()
				default:
					t.Fatal("invalid aggregate was prepared successfully")
				}
				restoreErr = handoff.Commit(install)
				if err := handoff.Wait(); err == nil {
					t.Fatal("failed handoff was acknowledged successfully")
				}
			}
			if restoreErr == nil {
				t.Fatal("injected restore failure was accepted")
			}
			current, err := fixture.client.EncodeHistory()
			if err != nil || string(current) != string(original) {
				t.Fatalf("failed restore changed original history: %s, %v", current, err)
			}
			old, err := fixture.database.GetConversationSession(previous.ID, fixture.directory)
			if err != nil || old.LeaseToken != "previous-owner" {
				t.Fatalf("failed restore released previous lease: %+v, %v", old, err)
			}
			var got db.ConversationSession
			if err := fixture.database.Where("id = ?", target.ID).First(&got).Error; err != nil {
				t.Fatalf("get target after failure: %v", err)
			}
			expectedOwner := ""
			if boundary == "acquisition" || boundary == "ownership" {
				expectedOwner = "other-owner"
			}
			if got.LeaseToken != expectedOwner {
				t.Fatalf("target owner after failure = %q, want %q", got.LeaseToken, expectedOwner)
			}
			if !fixture.client.tryBeginCommandOperation() {
				t.Fatal("failed restore retained idle-operation boundary")
			}
			fixture.client.finishOperation()
		})
	}
}

func TestSessionRestoreInstallsAcquiredAggregateAndHoldsIdleBoundary(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "listed snapshot")
	selection := fixture.list(t, "acquired-restore")
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "acquired system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "acquired prompt"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: "partial response"}, llms.ToolCall{ID: "saved-tool", Type: "function", FunctionCall: &llms.FunctionCall{Name: "must-not-restart", Arguments: "{}"}}}},
	}
	history, err := session.EncodeHistory(messages, 1)
	if err != nil {
		t.Fatalf("encode acquired history: %v", err)
	}
	partial := transcript.New()
	if err := partial.AddUserMessage("saved-user", "saved-turn", "acquired prompt", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := partial.StartGeneration("saved-turn", "saved-generation"); err != nil {
		t.Fatal(err)
	}
	if err := partial.StartTextRun("saved-text", "saved-turn", "saved-generation", transcript.KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := partial.AppendText("saved-text", "partial acquired text"); err != nil {
		t.Fatal(err)
	}
	transcriptData, err := json.Marshal(partial.Snapshot())
	if err != nil {
		t.Fatalf("encode acquired transcript: %v", err)
	}
	queries := 0
	if err := fixture.database.Callback().Query().Before("gorm:query").Register("test:replace_acquired_aggregate", func(tx *gorm.DB) {
		if tx.Statement.Table != "conversation_sessions" {
			return
		}
		queries++
		if queries == 2 {
			if err := tx.Session(&gorm.Session{NewDB: true}).Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumns(map[string]any{"history": history, "transcript": transcriptData, "preview": "acquired snapshot"}).Error; err != nil {
				tx.AddError(err)
			}
		}
	}); err != nil {
		t.Fatalf("register acquisition barrier: %v", err)
	}
	fixture.client.handleUserCommand(&Request{ID: selection.CommandID, Command: &UserCommand{Name: CommandSessions, Continuation: selection.Continuation, Result: &CommandUIResult{OptionID: target.ID, Action: "resume"}}})
	event := receiveEvent(t, fixture.events, func(event *Event) bool {
		return event.Kind == EventKindSession && event.SessionHandoff != nil
	})
	handoff := event.SessionHandoff
	t.Cleanup(func() { handoff.Reject(errors.New("test cleanup")) })
	if fixture.client.tryBeginCommandOperation() {
		fixture.client.finishOperation()
		t.Fatal("restore released idle boundary before acknowledgment")
	}
	acquired := handoff.Session()
	if string(acquired.History) != string(history) || acquired.Preview != "acquired snapshot" {
		t.Fatalf("restore prepared listing instead of acquired aggregate: %+v", acquired)
	}
	normalized := handoff.Transcript()
	if normalized.Turns[0].State != transcript.StateIncomplete || normalized.Generations[0].State != transcript.StateIncomplete || len(normalized.Items) != 3 || normalized.Items[2].Text != "[Session interrupted]" {
		t.Fatalf("acquired transcript was not normalized: %+v", normalized)
	}
	if err := handoff.Commit(func() error {
		if fixture.client.tryBeginCommandOperation() {
			fixture.client.finishOperation()
			t.Error("idle boundary released during adoption")
		}
		return nil
	}); err != nil {
		t.Fatalf("commit acquired aggregate: %v", err)
	}
	if err := handoff.Wait(); err != nil {
		t.Fatalf("wait for acquired handoff: %v", err)
	}
	current, err := fixture.client.EncodeHistory()
	if err != nil || string(current) != string(history) {
		t.Fatalf("history installed from wrong aggregate: %s, %v", current, err)
	}
	completed := receiveEvent(t, fixture.events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.Status == CommandStatusSucceeded
	})
	if completed.Command.RequestID != selection.CommandID {
		t.Fatalf("acknowledged wrong restore request: %+v", completed.Command)
	}
	if err := handoff.Commit(func() error { t.Error("replayed handoff called installer"); return nil }); err == nil {
		t.Fatal("replayed restore handoff was accepted")
	}
	if !fixture.client.tryBeginCommandOperation() {
		t.Fatal("successful restore retained idle boundary")
	}
	fixture.client.finishOperation()
}

func TestSessionRestoreDoesNotRestartSavedProviderOrToolWork(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	history, err := session.EncodeHistory([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "saved system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "saved prompt"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: "partial saved response"}, llms.ToolCall{ID: "unfinished-tool", Type: "function", FunctionCall: &llms.FunctionCall{Name: "must-not-restart", Arguments: "{}"}}}},
	}, 1)
	if err != nil {
		t.Fatalf("encode unfinished history: %v", err)
	}
	snapshot := fixture.snapshot
	snapshot.History = history
	target, err := fixture.database.CreateConversationSession(fixture.directory, snapshot)
	if err != nil {
		t.Fatalf("create unfinished target: %v", err)
	}
	handoff, err := fixture.client.PrepareSessionRestore(target.ID)
	if err != nil {
		t.Fatalf("prepare unfinished target: %v", err)
	}
	t.Cleanup(func() { handoff.Reject(errors.New("test cleanup")) })
	if err := handoff.Commit(func() error { return nil }); err != nil {
		t.Fatalf("commit unfinished target: %v", err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		fixture.client.Run()
	}()
	t.Cleanup(func() {
		fixture.client.Terminate()
		_ = fixture.client.Exit()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("restored agent did not stop")
		}
	})
	if err := fixture.client.Send(&Request{Kind: RequestKindCommand, ID: "restored-startup-barrier", Command: &UserCommand{Name: CommandSessions}}); err != nil {
		t.Fatalf("send startup barrier: %v", err)
	}
	deadline := time.After(time.Second)
	for {
		select {
		case event := <-fixture.events:
			if event.Kind == EventKindTurn || event.ToolCall != nil || event.GenerationState != "" {
				t.Fatalf("saved work restarted after restore: %+v", event)
			}
			if event.Kind == EventKindSelection {
				current, err := fixture.client.EncodeHistory()
				if err != nil || string(current) != string(history) {
					t.Fatalf("startup mutated saved history: %s, %v", current, err)
				}
				return
			}
		case <-deadline:
			t.Fatal("restored agent did not process the startup barrier")
		}
	}
}

func TestSessionSelectionReplacementRejectsReusedCorrelation(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "target")
	original := fixture.list(t, "reused-correlation")
	replacement := fixture.list(t, original.CommandID)
	rejected := fixture.reply(t, original, CommandUIResult{OptionID: target.ID, Action: "resume"})
	if rejected.Status != CommandStatusRejected || rejected.Code != "invalid_continuation" {
		t.Fatalf("replaced selection with reused correlation = %+v, want invalid_continuation", rejected)
	}
	if canceled := fixture.reply(t, replacement, CommandUIResult{Cancelled: true}); canceled.Status != CommandStatusCanceled {
		t.Fatalf("old replay consumed the replacement selection: %+v", canceled)
	}
}

func TestSessionSelectionRejectsSubstitutedAuthority(t *testing.T) {
	for _, test := range []struct {
		name         string
		confirmation bool
		code         string
	}{
		{name: "outside_list_id", code: "unknown_option"},
		{name: "new_list_id", code: "unknown_option"},
		{name: "confirmation_id", confirmation: true, code: "unknown_option"},
		{name: "directory_state", code: "invalid_continuation"},
		{name: "pending_directory", code: "invalid_continuation"},
		{name: "correlation", code: "invalid_continuation"},
		{name: "token", code: "invalid_continuation"},
		{name: "original_list_token", confirmation: true, code: "invalid_continuation"},
		{name: "confirm_from_list", code: "invalid_action"},
		{name: "resume_from_confirmation", confirmation: true, code: "invalid_action"},
		{name: "unknown_list_action", code: "invalid_continuation"},
		{name: "unknown_confirmation_action", confirmation: true, code: "invalid_continuation"},
		{name: "empty_action", code: "invalid_action"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSessionCommandFixture(t)
			target := fixture.create(t, fixture.directory, "target")
			other := fixture.create(t, fixture.directory, "other")
			selection := fixture.list(t, "authority-list")
			original := selection
			result := CommandUIResult{OptionID: target.ID, Action: "request_delete"}
			if test.confirmation {
				selection = fixture.requestDelete(t, selection, target.ID)
				result.Action = "confirm_delete"
			}
			continuation, err := ParseCommandContinuation(selection.Continuation, CommandSessions)
			if err != nil {
				t.Fatalf("parse selection continuation: %v", err)
			}
			switch test.name {
			case "outside_list_id":
				result.OptionID = fixture.create(t, t.TempDir(), "outside").ID
			case "new_list_id":
				result.OptionID = fixture.create(t, fixture.directory, "not offered").ID
			case "confirmation_id":
				result.OptionID = other.ID
			case "directory_state":
				continuation.State, err = json.Marshal(map[string]string{"directory": t.TempDir(), "action": "confirm_delete"})
			case "pending_directory":
				var pendingToken string
				if err := json.Unmarshal(continuation.State, &pendingToken); err != nil {
					t.Fatalf("decode pending selection token: %v", err)
				}
				state, ok := fixture.client.manager.TakeSelection(selection.CommandID, pendingToken)
				if !ok {
					t.Fatal("session selection is not pending")
				}
				state.Directory = t.TempDir()
				fixture.client.manager.StoreSelection(selection.CommandID, state)
			case "correlation":
				continuation.Correlation = "substituted-correlation"
			case "token":
				continuation.State, err = json.Marshal("substituted-token")
			case "original_list_token":
				issued, parseErr := ParseCommandContinuation(original.Continuation, CommandSessions)
				if parseErr != nil {
					t.Fatalf("parse original list: %v", parseErr)
				}
				continuation.State = issued.State
			case "confirm_from_list":
				result.Action = "confirm_delete"
			case "resume_from_confirmation":
				result.Action = "resume"
			case "unknown_list_action", "unknown_confirmation_action":
				result.Action = "erase_everything"
			case "empty_action":
				result.Action = ""
			}
			if err != nil {
				t.Fatalf("marshal substituted state: %v", err)
			}
			selection.Continuation, err = continuation.Marshal()
			if err != nil {
				t.Fatalf("marshal substituted continuation: %v", err)
			}
			rejected := fixture.reply(t, selection, result)
			if rejected.Status != CommandStatusRejected || rejected.Code != test.code {
				t.Fatalf("substituted selection = %+v, want rejection with %s", rejected, test.code)
			}
			for _, expected := range []db.ConversationSession{target, other} {
				got, err := fixture.database.GetConversationSession(expected.ID, fixture.directory)
				if err != nil || got.LeaseToken != "" {
					t.Fatalf("rejected action modified a session: %+v, %v", got, err)
				}
			}
		})
	}
}

func TestSessionSelectionRechecksEligibilityAtActionBoundaries(t *testing.T) {
	for _, boundary := range []string{"request_delete", "confirm_delete", "resume"} {
		for _, mutation := range []string{"directory", "lease", "history", "transcript", "version"} {
			t.Run(boundary+"/"+mutation, func(t *testing.T) {
				fixture := newSessionCommandFixture(t)
				target := fixture.create(t, fixture.directory, "target")
				selection := fixture.list(t, "eligibility-list")
				if boundary == "confirm_delete" {
					selection = fixture.requestDelete(t, selection, target.ID)
				}
				changes := make(map[string]any)
				switch mutation {
				case "directory":
					changes["directory"] = t.TempDir()
				case "lease":
					if _, err := fixture.database.LeaseConversationSession(target.ID, fixture.directory, "other-owner", time.Hour); err != nil {
						t.Fatalf("acquire competing lease: %v", err)
					}
				case "history", "transcript":
					changes[mutation] = []byte("corrupt")
				case "version":
					changes["version"] = db.ConversationSessionVersion + 1
				}
				if len(changes) != 0 {
					if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).UpdateColumns(changes).Error; err != nil {
						t.Fatalf("change session eligibility: %v", err)
					}
				}
				rejected := fixture.reply(t, selection, CommandUIResult{OptionID: target.ID, Action: boundary})
				if rejected.Status != CommandStatusRejected || rejected.Code != "session_unavailable" {
					t.Fatalf("changed session eligibility = %+v, want session_unavailable", rejected)
				}
				var remaining int64
				if err := fixture.database.Model(&db.ConversationSession{}).Where("id = ?", target.ID).Count(&remaining).Error; err != nil || remaining != 1 {
					t.Fatalf("ineligible session was deleted: remaining = %d, err = %v", remaining, err)
				}
			})
		}
	}
}

func TestSessionSelectionCancellationAndReplay(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "target")
	selection := fixture.list(t, "cancel-list")
	if canceled := fixture.reply(t, selection, CommandUIResult{Cancelled: true}); canceled.Status != CommandStatusCanceled {
		t.Fatalf("list cancellation = %+v, want canceled", canceled)
	}
	if replay := fixture.reply(t, selection, CommandUIResult{OptionID: target.ID, Action: "resume"}); replay.Code != "invalid_continuation" {
		t.Fatalf("canceled list replay = %+v, want invalid_continuation", replay)
	}
}

func TestSessionSelectionDeleteAfterWorkingDirectoryChanges(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "startup target")
	otherDirectory := t.TempDir()
	other := fixture.create(t, otherDirectory, "other directory target")
	selection := fixture.list(t, "startup-delete")
	t.Chdir(otherDirectory)
	confirmation := fixture.requestDelete(t, selection, target.ID)
	if !strings.Contains(confirmation.Description, target.ID) || !strings.Contains(confirmation.Description, target.Preview) || !strings.Contains(confirmation.Description, target.UpdatedAt.Local().Format(time.DateTime)) {
		t.Fatalf("confirmation does not identify its session: %+v", confirmation)
	}
	if original := fixture.reply(t, selection, CommandUIResult{OptionID: target.ID, Action: "confirm_delete"}); original.Code != "invalid_continuation" {
		t.Fatalf("original list authorized confirmation: %+v", original)
	}
	t.Chdir(t.TempDir())
	if deleted := fixture.reply(t, confirmation, CommandUIResult{OptionID: target.ID, Action: "confirm_delete"}); deleted.Status != CommandStatusSucceeded {
		t.Fatalf("delete after cwd changes = %+v, want success", deleted)
	}
	if replay := fixture.reply(t, confirmation, CommandUIResult{OptionID: target.ID, Action: "confirm_delete"}); replay.Code != "invalid_continuation" {
		t.Fatalf("successful confirmation was reusable: %+v", replay)
	}
	if _, err := fixture.database.GetConversationSession(target.ID, fixture.directory); !errors.Is(err, db.ErrSessionNotFound) {
		t.Fatalf("confirmed startup session was not deleted: %v", err)
	}
	if _, err := fixture.database.GetConversationSession(other.ID, otherDirectory); err != nil {
		t.Fatalf("deletion affected the new working directory: %v", err)
	}
}

func TestSessionCommandsUseCanonicalStartupAlias(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "startup target")
	alias := filepath.Join(t.TempDir(), "startup-alias")
	if err := os.Symlink(fixture.directory, alias); err != nil {
		t.Fatalf("create startup alias: %v", err)
	}
	canonical, err := db.CanonicalDirectory(alias)
	if err != nil {
		t.Fatalf("resolve startup alias: %v", err)
	}
	fixture.client = newCommandTestAgent(WithDB(fixture.database), WithSessionDirectory(canonical))
	events, unsubscribe := fixture.client.Subscribe()
	fixture.events = events
	t.Cleanup(unsubscribe)
	otherDirectory := t.TempDir()
	_ = fixture.create(t, otherDirectory, "other target")
	if err := os.Remove(alias); err != nil {
		t.Fatalf("remove original startup alias: %v", err)
	}
	if err := os.Symlink(otherDirectory, alias); err != nil {
		t.Fatalf("redirect startup alias: %v", err)
	}
	t.Chdir(alias)
	selection := fixture.list(t, "canonical-alias-list")
	if len(selection.Options) != 1 || selection.Options[0].ID != target.ID {
		t.Fatalf("redirected alias changed startup scope: %+v", selection.Options)
	}
}

func TestCompactCommandRejectsWhileOperationIsActive(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	if !a.tryBeginCommandOperation() {
		t.Fatal("failed to establish active operation")
	}
	a.handleUserCommand(&Request{ID: "compact-1", Command: &UserCommand{Name: CommandCompact}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "busy" || event.End {
		t.Fatalf("busy compaction event = %+v", event)
	}
	a.finishOperation()
}

func TestCompactFlushCommandFlushesCacheAndRejectsInvalidOrBusyRequests(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.modelRegistry.contextSizeCache["provider\x00model"] = cachedContextSize{contextSize: 4096}
	a.handleUserCommand(&Request{ID: "flush", Command: &UserCommand{Name: CommandCompactFlush}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand && event.Command != nil })
	if event.Command.Status != CommandStatusSucceeded || event.Command.Code != "" || event.Command.Message != "model context size cache flushed" {
		t.Fatalf("flush result = %+v", event.Command)
	}
	if len(a.modelRegistry.contextSizeCache) != 0 {
		t.Fatalf("cache not empty after flush: %#v", a.modelRegistry.contextSizeCache)
	}
	a.handleUserCommand(&Request{ID: "flush-invalid", Command: &UserCommand{Name: CommandCompactFlush, Arguments: []string{"extra"}}})
	event = receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "flush-invalid"
	})
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "invalid_arguments" || event.Command.Message != "usage: /compact:flush" {
		t.Fatalf("invalid flush result = %+v", event.Command)
	}
	for _, tc := range []struct {
		name    string
		command *UserCommand
	}{
		{"continuation", &UserCommand{Name: CommandCompactFlush, Continuation: json.RawMessage(`{}`)}},
		{"result", &UserCommand{Name: CommandCompactFlush, Result: &CommandUIResult{}}},
	} {
		a.modelRegistry.contextSizeCache["provider\x00model"] = cachedContextSize{contextSize: 4096}
		requestID := "flush-invalid-" + tc.name
		a.handleUserCommand(&Request{ID: requestID, Command: tc.command})
		event = receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == requestID
		})
		if event.Command.Status != CommandStatusRejected || event.Command.Code != "invalid_arguments" || len(a.modelRegistry.contextSizeCache) != 1 {
			t.Fatalf("invalid flush %s result/cache = %+v/%#v", tc.name, event.Command, a.modelRegistry.contextSizeCache)
		}
	}
	if !a.tryBeginCommandOperation() {
		t.Fatal("failed to establish active operation")
	}
	a.handleUserCommand(&Request{ID: "flush-busy", Command: &UserCommand{Name: CommandCompactFlush}})
	event = receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "flush-busy"
	})
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "busy" || event.Command.Message != "/compact:flush is unavailable while the agent is busy" {
		t.Fatalf("busy flush result = %+v", event.Command)
	}
	a.finishOperation()
}

func TestPendingModelSwitchUsesLatestAcceptedSelection(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	if !a.tryBeginCommandOperation() {
		t.Fatal("failed to establish active operation")
	}
	a.commands.modelCmd.queueModelSwitch("first", ModelInfo{ProviderKey: "provider-a", ID: "model-a"})
	a.commands.modelCmd.queueModelSwitch("second", ModelInfo{ProviderKey: "provider-b", ID: "model-b"})
	a.finishOperation()
	if state := a.ActiveModelState(); state.ProviderKey != "provider-b" || state.ModelID != "model-b" {
		t.Fatalf("latest pending switch did not win: %+v", state)
	}
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "first" && event.Command.Status == CommandStatusSuperseded
	})
}

func TestFinalizedPickersApplyInAgentAcceptanceOrder(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.commands.modelCmd.discoverModelsForCommand(&Request{ID: "older-picker", Command: &UserCommand{Name: CommandModel}})
	older := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == "older-picker"
	}).Selection
	a.commands.modelCmd.discoverModelsForCommand(&Request{ID: "newer-picker", Command: &UserCommand{Name: CommandModel}})
	newer := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == "newer-picker"
	}).Selection
	optionID := func(selection *SelectionRequest, modelID string) string {
		for _, option := range selection.Options {
			if option.Label == modelID {
				return option.ID
			}
		}
		return ""
	}
	submitSelection := func(selection *SelectionRequest, modelID string) {
		a.handleUserCommand(&Request{
			ID: selection.CommandID,
			Command: &UserCommand{
				Name: CommandModel, Continuation: selection.Continuation,
				Result: &CommandUIResult{OptionID: optionID(selection, modelID)},
			},
		})
	}
	submitSelection(older, "model-b")
	submitSelection(newer, "model-a")
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "newer-picker" && event.Command.Status == CommandStatusSucceeded
	})
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a" {
		t.Fatalf("finalized selections did not follow acceptance order: %+v", state)
	}
}

func TestAcceptedModelSelectionResolvesBeforeNextOperation(t *testing.T) {
	lookupStarted := make(chan struct{})
	releaseLookup := make(chan struct{})
	var lookupStartedOnce sync.Once
	provider.Index.Register(&MockProvider{
		id: "blocking-selection-validation",
		modelsFunc: func(_ *provider.ProviderConfig) ([]string, error) {
			lookupStartedOnce.Do(func() { close(lookupStarted) })
			<-releaseLookup
			return []string{"old", "next"}, nil
		},
	})
	a := NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {Type: "blocking-selection-validation", Model: "old", ModelSelfManagement: true},
		},
	}))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	if !a.tryBeginCommandOperation() {
		t.Fatal("failed to establish active operation")
	}
	go a.runCommandLoop()
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: "selection-1",
		State: json.RawMessage(`{"targets":[{"option_id":"next-option","Model":{"ProviderKey":"managed","ID":"next"}}]}`),
	}).Marshal()
	if err != nil {
		t.Fatalf("marshal continuation: %v", err)
	}
	if err := a.Send(&Request{Kind: RequestKindCommand, ID: "selection-1", Command: &UserCommand{
		Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: "next-option"},
	}}); err != nil {
		t.Fatalf("send finalized selection: %v", err)
	}
	validationTimer := time.NewTimer(time.Second)
	defer validationTimer.Stop()
	for {
		select {
		case <-lookupStarted:
			goto validationStarted
		case event := <-events:
			if event.Kind == EventKindCommand {
				t.Fatalf("model validation did not start; received command event: %+v", event.Command)
			}
		case <-validationTimer.C:
			t.Fatal("model validation did not start")
		}
	}

validationStarted:
	operationFinished := make(chan struct{})
	go func() {
		a.finishOperation()
		close(operationFinished)
	}()
	nextOperationStarted := make(chan bool, 1)
	go func() { nextOperationStarted <- a.beginOperation() }()
	select {
	case <-nextOperationStarted:
		t.Fatal("next operation started before finalized selection validation")
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseLookup)
	select {
	case started := <-nextOperationStarted:
		if !started {
			t.Fatal("next operation did not start after selection completed")
		}
	case <-time.After(time.Second):
		t.Fatal("next operation remained blocked after model validation")
	}
	if state := a.ActiveModelState(); state.ModelID != "next" {
		t.Fatalf("next operation started before model switch completed: %+v", state)
	}
	a.finishOperation()
	select {
	case <-operationFinished:
	case <-time.After(time.Second):
		t.Fatal("prior operation did not finish")
	}
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "selection-1" && event.Command.Status == CommandStatusSucceeded
	})
}

func TestExecutingModelSwitchIsNotInterruptedByNewSelection(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	releaseLoad := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	defer releaseLoad()
	provider.Index.Register(&MockProvider{
		id: "blocking-switch",
		loadFunc: func(_ *provider.ProviderConfig, model string) error {
			if model == "first" {
				close(started)
				<-release
			}
			return nil
		},
	})
	a := NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {Type: "blocking-switch", Model: "old", Models: []string{"old", "first", "last"}, ModelSelfManagement: true},
		},
	}))
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.commands.modelCmd.queueModelSwitch("first", ModelInfo{ProviderKey: "managed", ID: "first"})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first switch did not begin")
	}
	a.commands.modelCmd.queueModelSwitch("last", ModelInfo{ProviderKey: "managed", ID: "last"})
	releaseLoad()
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "first" && event.Command.Status == CommandStatusSucceeded
	})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "last" && event.Command.Status == CommandStatusSucceeded
	})
	if state := a.ActiveModelState(); state.ModelID != "last" {
		t.Fatalf("new selection interrupted or lost behind executing switch: %+v", state)
	}
}

func TestCommandIntakeAndDiscoveryWorkersAreBounded(t *testing.T) {
	a := newCommandTestAgent()
	for index := 0; index < cap(a.commands.chCommands); index++ {
		if err := a.Send(&Request{Kind: RequestKindCommand, Command: &UserCommand{Name: CommandModel}}); err != nil {
			t.Fatalf("fill command intake at %d: %v", index, err)
		}
	}
	if err := a.Send(&Request{Kind: RequestKindCommand, Command: &UserCommand{Name: CommandModel}}); err == nil {
		t.Fatal("command intake accepted a request beyond its configured capacity")
	}

	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	for index := 0; index < cap(a.commands.commandWorkers); index++ {
		a.commands.commandWorkers <- struct{}{}
	}
	a.commands.modelCmd.startModelDiscovery(&Request{ID: "discovery-overflow", Command: &UserCommand{Name: CommandModel}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "busy" {
		t.Fatalf("full discovery worker pool response = %+v", event.Command)
	}
}

type blockingCompactor struct {
	started chan struct{}
}

func (compactor *blockingCompactor) Compact(ctx context.Context, _ session.CompactionInput) (session.CompactionResult, error) {
	close(compactor.started)
	<-ctx.Done()
	return session.CompactionResult{}, ctx.Err()
}

type gatedCompactor struct {
	started chan struct{}
	release chan struct{}
}

func (compactor *gatedCompactor) Compact(context.Context, session.CompactionInput) (session.CompactionResult, error) {
	close(compactor.started)
	<-compactor.release
	return session.CompactionResult{PriorContext: "summary"}, nil
}

func TestCompactCommandCancellationReleasesOperation(t *testing.T) {
	compactor := &blockingCompactor{started: make(chan struct{})}
	a := newCommandTestAgent(WithConversationCompactor(compactor))
	a.sess.InstallRestored([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}, 3)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.handleUserCommand(&Request{ID: "compact-cancel", Command: &UserCommand{Name: CommandCompact}})
	select {
	case <-compactor.started:
	case <-time.After(time.Second):
		t.Fatal("compactor did not start")
	}
	operationDone := a.gate.OperationDone()
	a.Terminate()
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindTurn && event.End })
	if event.Phase != TurnPhaseCanceled {
		t.Fatalf("canceled compaction event = %+v", event)
	}
	select {
	case <-operationDone:
	case <-time.After(time.Second):
		t.Fatal("canceled command retained operation ownership")
	}
	if a.gate.IsOperationActive() {
		t.Fatal("operation remained active after cancellation")
	}
}

func TestModelSwitchWaitsUntilCompactionCompletes(t *testing.T) {
	compactor := &gatedCompactor{started: make(chan struct{}), release: make(chan struct{})}
	releaseCompaction := func() {
		select {
		case <-compactor.release:
		default:
			close(compactor.release)
		}
	}
	defer releaseCompaction()
	a := newCommandTestAgent(WithConversationCompactor(compactor))
	a.sess.InstallRestored([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}, 3)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.handleUserCommand(&Request{ID: "compact-safe-point", Command: &UserCommand{Name: CommandCompact}})
	select {
	case <-compactor.started:
	case <-time.After(time.Second):
		t.Fatal("compaction did not start")
	}
	a.handleUserCommand(&Request{
		ID: "model-after-compact", Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-b", "model-b"}},
	})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "model-after-compact" && event.Command.Status == CommandStatusPending
	})
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a" {
		t.Fatalf("model changed during compaction: %+v", state)
	}
	releaseCompaction()
	turnEnded := false
	modelChanged := false
	for !turnEnded || !modelChanged {
		select {
		case event := <-events:
			if event.Kind == EventKindTurn && event.End {
				turnEnded = true
			}
			if event.Kind == EventKindModelState && event.ModelState != nil && event.ModelState.ModelID == "model-b" {
				modelChanged = true
				if !turnEnded {
					t.Fatal("model changed before compaction ended")
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("compaction/switch did not finish: turnEnded=%t modelChanged=%t", turnEnded, modelChanged)
		}
	}
}

func TestAgentExitClosesEventSubscriptions(t *testing.T) {
	a := NewAgent()
	events, unsubscribe := a.Subscribe()
	<-events // initial agent state
	<-events // initial executor state
	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	if _, open := <-events; open {
		t.Fatal("event stream remained open after agent shutdown")
	}
}
