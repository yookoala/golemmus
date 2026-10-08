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
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestParseUserInput(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantText    string
		wantCommand *UserCommand
		wantErr     bool
	}{
		{name: "ordinary text", input: "hello /model", wantText: "hello /model"},
		{name: "preserves prompt whitespace", input: "  hello  ", wantText: "  hello  "},
		{name: "model command", input: "  /model  ", wantCommand: &UserCommand{Name: CommandModel}},
		{name: "model arguments", input: "/model local model-a", wantCommand: &UserCommand{Name: CommandModel, Arguments: []string{"local", "model-a"}}},
		{name: "compact command", input: "/compact", wantCommand: &UserCommand{Name: CommandCompact}},
		{name: "escaped command", input: "  //model  ", wantText: "  /model  "},
		{name: "unknown command", input: "/unknown", wantErr: true},
		{name: "invalid model arguments", input: "/model local", wantErr: true},
		{name: "compact rejects arguments", input: "/compact now", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseUserInput(test.input)
			if (err != nil) != test.wantErr {
				t.Fatalf("ParseUserInput error = %v, wantErr %t", err, test.wantErr)
			}
			if err != nil {
				return
			}
			if got.Text != test.wantText || !reflect.DeepEqual(got.Command, test.wantCommand) {
				t.Fatalf("ParseUserInput = %#v, want text %q command %#v", got, test.wantText, test.wantCommand)
			}
		})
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

func newSessionCommandFixture(t *testing.T) sessionCommandFixture {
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
	client := newCommandTestAgent(WithDB(database), WithSessionDirectory(directory))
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
				state := fixture.client.pendingSessionSelections[selection.CommandID]
				state.Directory = t.TempDir()
				fixture.client.pendingSessionSelections[selection.CommandID] = state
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

func TestPendingModelSwitchUsesLatestAcceptedSelection(t *testing.T) {
	a := newCommandTestAgent()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	if !a.tryBeginCommandOperation() {
		t.Fatal("failed to establish active operation")
	}
	a.queueModelSwitch("first", ModelInfo{ProviderKey: "provider-a", ID: "model-a"})
	a.queueModelSwitch("second", ModelInfo{ProviderKey: "provider-b", ID: "model-b"})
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
	a.discoverModelsForCommand(&Request{ID: "older-picker", Command: &UserCommand{Name: CommandModel}})
	older := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindSelection && event.Selection != nil && event.Selection.CommandID == "older-picker"
	}).Selection
	a.discoverModelsForCommand(&Request{ID: "newer-picker", Command: &UserCommand{Name: CommandModel}})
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
	a.queueModelSwitch("first", ModelInfo{ProviderKey: "managed", ID: "first"})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first switch did not begin")
	}
	a.queueModelSwitch("last", ModelInfo{ProviderKey: "managed", ID: "last"})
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
	for index := 0; index < cap(a.chCommands); index++ {
		if err := a.Send(&Request{Kind: RequestKindCommand, Command: &UserCommand{Name: CommandModel}}); err != nil {
			t.Fatalf("fill command intake at %d: %v", index, err)
		}
	}
	if err := a.Send(&Request{Kind: RequestKindCommand, Command: &UserCommand{Name: CommandModel}}); err == nil {
		t.Fatal("command intake accepted a request beyond its configured capacity")
	}

	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	for index := 0; index < cap(a.commandWorkers); index++ {
		a.commandWorkers <- struct{}{}
	}
	a.startModelDiscovery(&Request{ID: "discovery-overflow", Command: &UserCommand{Name: CommandModel}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusRejected || event.Command.Code != "busy" {
		t.Fatalf("full discovery worker pool response = %+v", event.Command)
	}
}

type blockingCompactor struct {
	started chan struct{}
}

func (compactor *blockingCompactor) Compact(ctx context.Context, _ CompactionInput) (CompactionResult, error) {
	close(compactor.started)
	<-ctx.Done()
	return CompactionResult{}, ctx.Err()
}

type gatedCompactor struct {
	started chan struct{}
	release chan struct{}
}

func (compactor *gatedCompactor) Compact(context.Context, CompactionInput) (CompactionResult, error) {
	close(compactor.started)
	<-compactor.release
	return CompactionResult{PriorContext: "summary"}, nil
}

func TestCompactCommandCancellationReleasesOperation(t *testing.T) {
	compactor := &blockingCompactor{started: make(chan struct{})}
	a := newCommandTestAgent(WithConversationCompactor(compactor))
	a.historyMu.Lock()
	a.messages = []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}
	a.lastUserIndex = 3
	a.historyVersion++
	a.historyMu.Unlock()
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.handleUserCommand(&Request{ID: "compact-cancel", Command: &UserCommand{Name: CommandCompact}})
	select {
	case <-compactor.started:
	case <-time.After(time.Second):
		t.Fatal("compactor did not start")
	}
	a.operationMu.Lock()
	operationDone := a.operationDone
	a.operationMu.Unlock()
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
	if a.operationActive {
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
	a.historyMu.Lock()
	a.messages = []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}
	a.lastUserIndex = 3
	a.historyVersion++
	a.historyMu.Unlock()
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
