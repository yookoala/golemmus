package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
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
		{Name: CommandCompact, Description: "Compact the conversation to free context"},
		{Name: CommandCompactFlush, Description: "Flush the cached model context size"},
		{Name: CommandAgents, Description: "Switch the active agent"},
		{Name: CommandMCP, Description: "List or reconnect MCP servers"},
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
	if !strings.HasPrefix(messages[0].Parts[0].(session.TextPart).Text, "Plan safely.") {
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
	if a.spec.SecurityContext() != nil || a.spec.AgentState().Name != "default" || !strings.HasPrefix(a.sess.Messages()[0].Parts[0].(session.TextPart).Text, "You are a helpful assistant.") {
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

func TestPrepareSessionRestoreHandoff(t *testing.T) {
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	dir := t.TempDir()
	a := newCommandTestAgent(WithDB(database), WithSessionDirectory(dir))
	a.InitializeHistory()
	history, err := a.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	canonicalDir, err := db.CanonicalDirectory(dir)
	if err != nil {
		t.Fatalf("canonical dir: %v", err)
	}
	saved, err := database.CreateConversationSession(canonicalDir, db.SessionSnapshot{
		Preview:    "saved prompt",
		History:    history,
		Transcript: json.RawMessage(`{"version":1}`),
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := database.ReleaseConversationSessionLease(saved.ID, saved.LeaseToken); err != nil {
		t.Fatalf("release lease: %v", err)
	}

	handoff, err := a.PrepareSessionRestore(saved.ID)
	if err != nil {
		t.Fatalf("PrepareSessionRestore: %v", err)
	}
	if _, busyErr := a.PrepareSessionRestore(saved.ID); busyErr != ErrSessionRestoreBusy {
		t.Fatalf("concurrent PrepareSessionRestore error = %v, want ErrSessionRestoreBusy", busyErr)
	}
	if err := handoff.Commit(func() error { return nil }); err != nil {
		t.Fatalf("handoff.Commit: %v", err)
	}
	if err := database.ReleaseConversationSessionLease(saved.ID, handoff.LeaseToken()); err != nil {
		t.Fatalf("release restored lease: %v", err)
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
	a.sess.InstallRestored([]session.Message{
		session.TextMessage(session.RoleSystem, "system"),
		session.TextMessage(session.RoleUser, "older prompt"),
		session.TextMessage(session.RoleAssistant, "older answer"),
		session.TextMessage(session.RoleUser, "latest prompt"),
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
	a.sess.InstallRestored([]session.Message{
		session.TextMessage(session.RoleSystem, "system"),
		session.TextMessage(session.RoleUser, "older prompt"),
		session.TextMessage(session.RoleAssistant, "older answer"),
		session.TextMessage(session.RoleUser, "latest prompt"),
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

func TestModelCommandGroupsByProviderAndSortsByModelName(t *testing.T) {
	database, err := db.InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	// Seed heavy usage for Zeta / z-model so usage counts would otherwise pull it first.
	for range 5 {
		if err := database.RecordChoice("model", "z-model", "zeta"); err != nil {
			t.Fatalf("RecordChoice: %v", err)
		}
	}

	appConfig := &config.Config{
		DefaultProvider: "zeta",
		Providers: map[string]provider.ProviderConfig{
			"zeta":  {Name: "Zeta", Model: "z-model", Models: []string{"z-model", "a-model"}},
			"alpha": {Name: "Alpha", Model: "beta-2", Models: []string{"beta-2", "Alpha-1", "alpha-2"}},
			"bare":  {Name: "", Model: "m2", Models: []string{"m2", "m1"}},
		},
	}
	a := NewAgent(WithAppConfig(appConfig), WithDB(database))
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	a.handleUserCommand(&Request{ID: "sorted-models", Command: &UserCommand{Name: CommandModel}})
	selectionEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == "sorted-models"
	})

	type pair struct {
		label       string
		description string
	}
	got := make([]pair, 0, len(selectionEvent.Selection.Options))
	for _, option := range selectionEvent.Selection.Options {
		got = append(got, pair{label: option.Label, description: option.Description})
	}
	want := []pair{
		{label: "Alpha-1", description: "Alpha"},
		{label: "alpha-2", description: "Alpha"},
		{label: "beta-2", description: "Alpha"},
		{label: "m1", description: "bare"},
		{label: "m2", description: "bare"},
		{label: "a-model", description: "Zeta"},
		{label: "z-model", description: "Zeta"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("model options order = %+v, want %+v", got, want)
	}
}

func TestModelCommandEnrichesOptionLabelsAndDescriptions(t *testing.T) {
	cat := fakeAgentCatalog{entries: map[string]modelcatalog.Entry{
		"unsloth/qwen4-35b-a3b": {
			ID:   "unsloth/qwen4-35b-a3b",
			Name: "Qwen4 35B A3B",
		},
	}}
	rules := []config.MatchRule{{
		Model: "unsloth/Qwen4-35B-A3B-GGUF:*",
		Ref:   "unsloth/qwen4-35b-a3b",
		Tags:  map[string]string{"uncensored": "true"},
	}}
	resolver := modelcatalog.NewResolver(cat, rules, true, nil)

	appConfig := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]provider.ProviderConfig{
			"local": {
				Name:   "local",
				Type:   "llama-server",
				Model:  "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
				Models: []string{"unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS"},
			},
		},
	}
	a := NewAgent(WithAppConfig(appConfig), WithModelResolver(resolver))
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()

	a.handleUserCommand(&Request{ID: "enriched-models", Command: &UserCommand{Name: CommandModel}})
	selectionEvent := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == "enriched-models"
	})

	if len(selectionEvent.Selection.Options) != 1 {
		t.Fatalf("len(Options) = %d, want 1", len(selectionEvent.Selection.Options))
	}
	opt := selectionEvent.Selection.Options[0]
	if opt.ID == "" || opt.ID == opt.ModelID {
		t.Fatalf("expected opaque continuation option ID, got %q", opt.ID)
	}
	if opt.ModelID != "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS" {
		t.Fatalf("ModelID = %q", opt.ModelID)
	}
	if opt.Label != "Qwen4 35B A3B [UD_IQ3_XXS]" {
		t.Fatalf("Label = %q, want %q", opt.Label, "Qwen4 35B A3B [UD_IQ3_XXS]")
	}
	if opt.Description != "local · UD_IQ3_XXS · unsloth · uncensored" {
		t.Fatalf("Description = %q, want %q", opt.Description, "local · UD_IQ3_XXS · unsloth · uncensored")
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

func TestFormatModelSwitchMessageRecordsFromAndTo(t *testing.T) {
	got := formatModelSwitchMessage(
		ModelState{ProviderKey: "openai", ProviderName: "OpenAI", ModelID: "gpt-4o"},
		ModelState{ProviderKey: "openrouter", ProviderName: "OpenRouter", ModelID: "anthropic/claude-sonnet-4"},
	)
	want := "Model switched: gpt-4o (OpenAI) → anthropic/claude-sonnet-4 (OpenRouter)"
	if got != want {
		t.Fatalf("formatModelSwitchMessage = %q, want %q", got, want)
	}

	gotInitial := formatModelSwitchMessage(
		ModelState{},
		ModelState{ProviderKey: "openai", ProviderName: "OpenAI", ModelID: "gpt-4o"},
	)
	if wantInitial := "Model switched to gpt-4o (OpenAI)"; gotInitial != wantInitial {
		t.Fatalf("formatModelSwitchMessage(empty prev) = %q, want %q", gotInitial, wantInitial)
	}
}
