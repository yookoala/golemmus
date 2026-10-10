package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

type modelSelectionState struct {
	Targets []modelSelectionTarget `json:"targets"`
}

type modelSelectionTarget struct {
	OptionID string    `json:"option_id"`
	Model    ModelInfo `json:"model"`
	Disabled bool      `json:"disabled,omitempty"`
}

type modelSelectionCompletion struct {
	request *Request
	model   *ModelInfo
	status  CommandStatus
	code    string
	message string
}

func (a *Agent) isShuttingDown() bool {
	select {
	case <-a.chDone:
		return true
	default:
		return false
	}
}

func (a *Agent) runCommandLoop() {
	for {
		select {
		case <-a.chDone:
			return
		case request := <-a.chCommands:
			a.handleUserCommand(request)
		}
	}
}

func isFinalizedModelSelection(request *Request) bool {
	if request == nil || request.Kind != RequestKindCommand || request.Command == nil || request.Command.Name != CommandModel {
		return false
	}
	command := request.Command
	return len(command.Continuation) != 0 && command.Result != nil && !command.Result.Cancelled
}

func (a *Agent) sendFinalizedModelSelection(request *Request) error {
	a.operationMu.Lock()
	defer a.operationMu.Unlock()
	select {
	case <-a.chDone:
		return fmt.Errorf("agent is done")
	default:
	}
	request.modelSelectionOrder = a.reserveModelSelectionOrder()
	request.modelSelectionTracked = true
	if a.modelSelectionInFlight == 0 {
		a.modelSelectionsResolved = make(chan struct{})
	}
	a.modelSelectionInFlight++
	select {
	case <-a.chDone:
		a.resolveModelSelectionLocked(request)
		return fmt.Errorf("agent is done")
	case a.chCommands <- request:
		return nil
	default:
		a.resolveModelSelectionLocked(request)
		return fmt.Errorf("agent command intake is busy")
	}
}

func (a *Agent) resolveModelSelectionLocked(request *Request) {
	if !request.modelSelectionTracked {
		return
	}
	request.modelSelectionTracked = false
	a.modelSelectionInFlight--
	if a.modelSelectionInFlight == 0 {
		close(a.modelSelectionsResolved)
		a.modelSelectionsResolved = nil
	}
}

func (a *Agent) resolveModelSelection(request *Request) {
	a.operationMu.Lock()
	a.resolveModelSelectionLocked(request)
	a.operationMu.Unlock()
}

func (a *Agent) rejectModelSelection(request *Request, status CommandStatus, code, message string) {
	if request.modelSelectionOrder != 0 {
		a.completeModelSelection(request, nil, status, code, message)
		return
	}
	a.emitCommandEvent(request, status, code, message)
}

func (a *Agent) handleUserCommand(request *Request) {
	if request == nil || request.Command == nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_request", "user command payload is missing")
		return
	}
	if request.ID == "" {
		request.ID = uuid.NewString()
	}
	if request.modelSelectionTracked {
		defer func() {
			if !request.modelSelectionAsync {
				a.resolveModelSelection(request)
			}
		}()
	}
	command := request.Command
	switch command.Name {
	case CommandCompact:
		a.handleCompactCommand(request)
	case CommandModel:
		a.handleModelCommand(request)
	case CommandSessions:
		a.handleSessionsCommand(request)
	default:
		a.emitCommandEvent(request, CommandStatusRejected, "unknown_command", fmt.Sprintf("unknown command %q", command.Name))
	}
}

type sessionSelectionState struct {
	Directory       string
	SessionIDs      map[string]struct{}
	PermittedAction string
	Token           string
}

func (a *Agent) handleSessionsCommand(request *Request) {
	if len(request.Command.Arguments) != 0 {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /sessions")
		return
	}
	if len(request.Command.Continuation) != 0 {
		a.finishSessionsSelection(request)
		return
	}
	if request.Command.Result != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
		return
	}
	if a.dependencies.Sessions == nil {
		a.emitCommandEvent(request, CommandStatusFailed, "sessions_unavailable", "conversation storage is unavailable")
		return
	}
	if a.dependencies.SessionDirectory == "" {
		a.emitCommandEvent(request, CommandStatusFailed, "directory_error", "startup directory is unavailable")
		return
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	sessions, err := a.dependencies.Sessions.List(context.Background(), a.dependencies.SessionDirectory)
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "sessions_error", err.Error())
		return
	}
	now := time.Now()
	state := sessionSelectionState{Directory: a.dependencies.SessionDirectory, SessionIDs: make(map[string]struct{}, len(sessions)), PermittedAction: "list", Token: uuid.NewString()}
	options := make([]SelectionOption, 0, len(sessions))
	for _, value := range sessions {
		state.SessionIDs[value.ID] = struct{}{}
		eligibilityErr := ValidateSession(value, now)
		description := value.Preview
		if eligibilityErr != nil {
			description += " (" + eligibilityErr.Error() + ")"
		}
		options = append(options, SelectionOption{ID: value.ID, Label: value.UpdatedAt.Local().Format(time.DateTime), Description: description, Disabled: eligibilityErr != nil})
	}
	a.replaceSessionSelections(request.ID, state)
	tokenState, _ := json.Marshal(state.Token)
	continuation, err := (CommandContinuation{Version: CommandContinuationVersion, Command: CommandSessions, Correlation: request.ID, State: tokenState}).Marshal()
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	a.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose a conversation session")
	a.emitStandaloneEvent(&Event{Kind: EventKindSelection, Selection: &SelectionRequest{Name: CommandSessions, Interaction: "session_manager", CommandID: request.ID, Title: "Conversation sessions", Options: options, Continuation: continuation, Cancellable: true}})
}

func (a *Agent) finishSessionsSelection(request *Request) {
	command := request.Command
	if command.Result == nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "session continuation requires a result")
		return
	}
	continuation, err := ParseCommandContinuation(command.Continuation, CommandSessions)
	var token string
	if err != nil || continuation.Correlation != request.ID || json.Unmarshal(continuation.State, &token) != nil || command.Result.Validate() != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "invalid session selection")
		return
	}
	state, ok := a.takeSessionSelection(request.ID, token)
	if !ok || a.dependencies.Sessions == nil || state.Directory != a.dependencies.SessionDirectory {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "session selection is no longer pending")
		return
	}
	if command.Result.Cancelled {
		a.emitCommandEvent(request, CommandStatusCanceled, "", "session selection canceled")
		return
	}
	if _, ok := state.SessionIDs[command.Result.OptionID]; !ok {
		a.emitCommandEvent(request, CommandStatusRejected, "unknown_option", "selected session is unavailable")
		return
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	selected, err := a.dependencies.Sessions.Load(context.Background(), command.Result.OptionID, state.Directory)
	if err != nil || selected.Directory != state.Directory || ValidateSession(selected, time.Now()) != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "session_unavailable", "selected session is unavailable")
		return
	}
	switch command.Result.Action {
	case "request_delete":
		if state.PermittedAction != "list" {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session selection action is not permitted")
			return
		}
		correlation := uuid.NewString()
		confirmationState := sessionSelectionState{Directory: state.Directory, SessionIDs: map[string]struct{}{selected.ID: {}}, PermittedAction: "confirm_delete", Token: uuid.NewString()}
		a.storeSessionSelection(correlation, confirmationState)
		tokenState, _ := json.Marshal(confirmationState.Token)
		confirmation, _ := (CommandContinuation{Version: CommandContinuationVersion, Command: CommandSessions, Correlation: correlation, State: tokenState}).Marshal()
		identity := fmt.Sprintf("Session %s, last updated %s: %s", selected.ID, selected.UpdatedAt.Local().Format(time.DateTime), selected.Preview)
		a.emitStandaloneEvent(&Event{Kind: EventKindSelection, Selection: &SelectionRequest{Name: CommandSessions, Interaction: "confirm_delete", CommandID: correlation, Title: "Delete conversation session", Description: identity, Options: []SelectionOption{{ID: selected.ID, Label: "Delete " + selected.ID, Description: identity}}, Continuation: confirmation, Cancellable: true}})
	case "confirm_delete":
		if state.PermittedAction != "confirm_delete" {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session deletion confirmation is not permitted")
			return
		}
		if err := a.dependencies.Sessions.Delete(context.Background(), selected.ID, state.Directory); err != nil {
			a.emitCommandEvent(request, CommandStatusFailed, "delete_failed", err.Error())
			return
		}
		a.emitCommandEvent(request, CommandStatusSucceeded, "", "conversation session deleted")
	case "resume":
		if state.PermittedAction != "list" {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session selection action is not permitted")
			return
		}
		if !a.tryBeginCommandOperation() {
			a.emitCommandEvent(request, CommandStatusRejected, "busy", "session restore is unavailable while the agent is busy")
			return
		}
		a.emitCommandEvent(request, CommandStatusAccepted, "restore_pending", "restoring conversation session")
		go func() {
			handoff, err := a.prepareSessionRestore(selected.ID)
			if err != nil {
				a.emitCommandEvent(request, CommandStatusFailed, "restore_failed", err.Error())
				return
			}
			leased := handoff.Session()
			a.emitStandaloneEvent(&Event{Kind: EventKindSession, Session: &leased, SessionHandoff: handoff})
			if err := handoff.Wait(); err != nil {
				a.emitCommandEvent(request, CommandStatusFailed, "restore_failed", err.Error())
				return
			}
			a.emitCommandEvent(request, CommandStatusSucceeded, "", "conversation session restored")
		}()
	default:
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "unknown session selection action")
	}
}

func (a *Agent) storeSessionSelection(correlation string, state sessionSelectionState) {
	a.sessionSelectionMu.Lock()
	a.pendingSessionSelections[correlation] = state
	a.sessionSelectionMu.Unlock()
}

func (a *Agent) replaceSessionSelections(correlation string, state sessionSelectionState) {
	a.sessionSelectionMu.Lock()
	clear(a.pendingSessionSelections)
	a.pendingSessionSelections[correlation] = state
	a.sessionSelectionMu.Unlock()
}

func (a *Agent) takeSessionSelection(correlation, token string) (sessionSelectionState, bool) {
	a.sessionSelectionMu.Lock()
	defer a.sessionSelectionMu.Unlock()
	state, ok := a.pendingSessionSelections[correlation]
	if !ok || state.Token != token {
		return sessionSelectionState{}, false
	}
	delete(a.pendingSessionSelections, correlation)
	return state, ok
}

// ValidateSession reports whether a listed session may be offered or acted
// on: its snapshot version must match, it must not hold a live lease, and
// its history and transcript must decode and normalize cleanly. Corrupt or
// live sessions stay disabled in listings.
func ValidateSession(value session.Session, now time.Time) error {
	if value.Version != session.Version {
		return fmt.Errorf("incompatible session version")
	}
	if value.Lease != "" && value.LeaseExpiresAt != nil && value.LeaseExpiresAt.After(now) {
		return fmt.Errorf("active session")
	}
	if _, _, err := DecodeHistory(value.History); err != nil {
		return fmt.Errorf("corrupt session history")
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(value.Transcript, &snapshot); err != nil {
		return fmt.Errorf("corrupt session transcript")
	}
	if _, err := transcript.NormalizeInterrupted(snapshot); err != nil {
		return fmt.Errorf("corrupt session transcript")
	}
	return nil
}

func (a *Agent) handleCompactCommand(request *Request) {
	command := request.Command
	if len(command.Arguments) != 0 || len(command.Continuation) != 0 || command.Result != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /compact")
		return
	}
	if !a.tryBeginCommandOperation() {
		a.emitCommandEvent(request, CommandStatusRejected, "busy", "/compact is unavailable while the agent is busy")
		return
	}
	turnID := request.TurnID
	if turnID == "" {
		turnID = request.ID
	}
	emitter := a.emitter(turnID, "")
	a.emitCommandEvent(request, CommandStatusAccepted, "", "compaction started")
	go func() {
		a.compactConversation(emitter)
		a.finishOperation()
	}()
}

func (a *Agent) handleModelCommand(request *Request) {
	command := request.Command
	if len(command.Continuation) == 0 {
		if command.Result != nil {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
			return
		}
		if len(command.Arguments) != 0 && len(command.Arguments) != 2 {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /model [provider model]")
			return
		}
		if len(command.Arguments) == 2 {
			request.modelSelectionOrder = a.reserveModelSelectionOrder()
		}
		a.startModelDiscovery(request)
		return
	}
	if len(command.Arguments) != 0 || command.Result == nil {
		a.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "model continuation requires a result and no arguments")
		return
	}
	continuation, err := ParseCommandContinuation(command.Continuation, CommandModel)
	if err != nil {
		a.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", err.Error())
		return
	}
	if continuation.Correlation != request.ID {
		a.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "selection continuation does not match this request")
		return
	}
	if err := command.Result.Validate(); err != nil {
		a.rejectModelSelection(request, CommandStatusRejected, "invalid_result", err.Error())
		return
	}
	if command.Result.Cancelled {
		a.emitCommandEvent(request, CommandStatusCanceled, "", "model selection canceled")
		return
	}
	var state modelSelectionState
	if err := json.Unmarshal(continuation.State, &state); err != nil {
		a.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "model selection state is invalid")
		return
	}
	if request.modelSelectionOrder == 0 {
		request.modelSelectionOrder = a.reserveModelSelectionOrder()
	}
	a.startModelSelection(request, state, command.Result.OptionID)
}

func (a *Agent) startModelDiscovery(request *Request) {
	select {
	case <-a.chDone:
		return
	case a.commandWorkers <- struct{}{}:
		go func() {
			defer func() { <-a.commandWorkers }()
			a.discoverModelsForCommand(request)
		}()
	default:
		a.emitCommandEvent(request, CommandStatusRejected, "busy", "model discovery is busy; try again shortly")
	}
}

func (a *Agent) startModelSelection(request *Request, state modelSelectionState, optionID string) {
	var selected *ModelInfo
	for _, target := range state.Targets {
		if target.OptionID == optionID {
			if target.Disabled {
				a.completeModelSelection(request, nil, CommandStatusRejected, "disabled_option", "selected model option is disabled")
				return
			}
			model := target.Model
			selected = &model
			break
		}
	}
	if selected == nil {
		a.completeModelSelection(request, nil, CommandStatusRejected, "unknown_option", "selected model option is not available")
		return
	}
	select {
	case <-a.chDone:
		return
	case a.commandWorkers <- struct{}{}:
		if request.modelSelectionTracked {
			request.modelSelectionAsync = true
		}
		go func() {
			defer func() {
				<-a.commandWorkers
				if request.modelSelectionTracked {
					a.resolveModelSelection(request)
				}
			}()
			if a.isShuttingDown() {
				return
			}
			for _, available := range a.ListAllModels() {
				if available.ProviderKey == selected.ProviderKey && available.ID == selected.ID {
					a.completeModelSelection(request, &available, CommandStatusAccepted, "", "")
					return
				}
			}
			a.completeModelSelection(request, nil, CommandStatusRejected, "model_unavailable", "selected model is no longer available")
		}()
	default:
		a.completeModelSelection(request, nil, CommandStatusRejected, "busy", "model selection validation is busy; try again shortly")
	}
}

func (a *Agent) discoverModelsForCommand(request *Request) {
	if a.isShuttingDown() {
		return
	}
	models := a.ListAllModels()
	if a.isShuttingDown() {
		return
	}
	if len(request.Command.Arguments) == 2 {
		providerKey, modelID := request.Command.Arguments[0], request.Command.Arguments[1]
		for _, model := range models {
			if model.ProviderKey == providerKey && model.ID == modelID {
				a.completeModelSelection(request, &model, CommandStatusAccepted, "", "")
				return
			}
		}
		a.completeModelSelection(request, nil, CommandStatusFailed, "model_unavailable", fmt.Sprintf("model %q is not available for provider %q", modelID, providerKey))
		return
	}
	if len(models) == 0 {
		a.emitCommandEvent(request, CommandStatusFailed, "no_models", "no models are available")
		return
	}
	state := modelSelectionState{Targets: make([]modelSelectionTarget, 0, len(models))}
	options := make([]SelectionOption, 0, len(models))
	for _, model := range models {
		optionID := uuid.NewString()
		state.Targets = append(state.Targets, modelSelectionTarget{OptionID: optionID, Model: model})
		options = append(options, SelectionOption{
			ID:          optionID,
			Label:       model.ID,
			Description: model.ProviderName,
			Selected:    model.IsActive,
		})
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	continuation, err := (CommandContinuation{
		Version:     CommandContinuationVersion,
		Command:     CommandModel,
		Correlation: request.ID,
		State:       stateJSON,
	}).Marshal()
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	a.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose a model")
	a.emitStandaloneEvent(&Event{
		Kind: EventKindSelection,
		Selection: &SelectionRequest{
			Name:         CommandModel,
			Interaction:  "single_select",
			CommandID:    request.ID,
			Title:        "Select model",
			Options:      options,
			Continuation: continuation,
			Cancellable:  true,
		},
	})
}

func (a *Agent) reserveModelSelectionOrder() uint64 {
	a.modelSelectionMu.Lock()
	defer a.modelSelectionMu.Unlock()
	a.modelSelectionOrder++
	return a.modelSelectionOrder
}

func (a *Agent) completeModelSelection(request *Request, model *ModelInfo, status CommandStatus, code, message string) {
	if request.modelSelectionOrder == 0 {
		request.modelSelectionOrder = a.reserveModelSelectionOrder()
	}
	a.modelSelectionDispatchMu.Lock()
	defer a.modelSelectionDispatchMu.Unlock()
	a.modelSelectionMu.Lock()
	a.modelSelectionResults[request.modelSelectionOrder] = modelSelectionCompletion{
		request: request,
		model:   model,
		status:  status,
		code:    code,
		message: message,
	}
	a.modelSelectionMu.Unlock()
	for {
		a.modelSelectionMu.Lock()
		completion, exists := a.modelSelectionResults[a.nextModelSelectionOrder]
		if exists {
			delete(a.modelSelectionResults, a.nextModelSelectionOrder)
			a.nextModelSelectionOrder++
		}
		a.modelSelectionMu.Unlock()
		if !exists {
			return
		}
		if completion.model == nil {
			a.emitCommandEvent(completion.request, completion.status, completion.code, completion.message)
			continue
		}
		a.queueModelSwitch(completion.request.ID, *completion.model)
	}
}

func (a *Agent) tryBeginCommandOperation() bool {
	a.operationMu.Lock()
	defer a.operationMu.Unlock()
	if a.operationActive || a.pendingModelSwitch != nil || a.modelSelectionInFlight != 0 {
		return false
	}
	a.operationActive = true
	a.operationDone = make(chan struct{})
	return true
}

func (a *Agent) beginOperation() bool {
	for {
		a.operationMu.Lock()
		if a.operationActive {
			done := a.operationDone
			a.operationMu.Unlock()
			if done == nil {
				return false
			}
			select {
			case <-done:
				continue
			case <-a.chDone:
				return false
			}
		}
		if a.modelSelectionInFlight != 0 {
			resolved := a.modelSelectionsResolved
			a.operationMu.Unlock()
			select {
			case <-resolved:
				continue
			case <-a.chDone:
				return false
			}
		}
		if a.pendingModelSwitch != nil {
			pending := a.pendingModelSwitch
			a.pendingModelSwitch = nil
			a.operationActive = true
			a.operationDone = make(chan struct{})
			a.operationMu.Unlock()
			a.applyModelSwitch(pending)
			a.finishOperation()
			continue
		}
		a.operationActive = true
		a.operationDone = make(chan struct{})
		a.operationMu.Unlock()
		return true
	}
}

func (a *Agent) finishOperation() {
	for {
		a.operationMu.Lock()
		if a.isShuttingDown() {
			a.pendingModelSwitch = nil
			a.operationActive = false
			done := a.operationDone
			a.operationDone = nil
			if done != nil {
				close(done)
			}
			a.operationMu.Unlock()
			return
		}
		if a.pendingModelSwitch != nil {
			pending := a.pendingModelSwitch
			a.pendingModelSwitch = nil
			a.operationMu.Unlock()
			a.applyModelSwitch(pending)
			continue
		}
		if a.modelSelectionInFlight != 0 {
			resolved := a.modelSelectionsResolved
			a.operationMu.Unlock()
			select {
			case <-resolved:
				continue
			case <-a.chDone:
				continue
			}
		}
		a.operationActive = false
		done := a.operationDone
		a.operationDone = nil
		if done != nil {
			close(done)
		}
		a.operationMu.Unlock()
		return
	}
}

func (a *Agent) queueModelSwitch(requestID string, model ModelInfo) {
	pending := &pendingModelSwitch{RequestID: requestID, Model: model}
	a.operationMu.Lock()
	if a.isShuttingDown() {
		a.operationMu.Unlock()
		a.emitCommandEvent(&Request{ID: requestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusCanceled, "shutdown", "model switch canceled during shutdown")
		return
	}
	if a.operationActive {
		previous := a.pendingModelSwitch
		a.pendingModelSwitch = pending
		a.operationMu.Unlock()
		if previous != nil {
			a.emitCommandEvent(&Request{ID: previous.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusSuperseded, "", "a newer model selection was received")
		}
		a.emitCommandEvent(&Request{ID: requestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusPending, "", "model change will apply after the current operation")
		return
	}
	a.operationActive = true
	a.operationDone = make(chan struct{})
	a.operationMu.Unlock()
	a.emitCommandEvent(&Request{ID: requestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusAccepted, "", "model change started")
	go func() {
		a.applyModelSwitch(pending)
		a.finishOperation()
	}()
}

func (a *Agent) applyModelSwitch(pending *pendingModelSwitch) {
	err := a.switchActiveModel(pending.Model.ProviderKey, pending.Model.ID)
	state := a.ActiveModelState()
	a.emitStandaloneEvent(&Event{Kind: EventKindModelState, ModelState: &state})
	if err != nil {
		a.emitCommandEvent(&Request{ID: pending.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusFailed, "switch_failed", err.Error())
		return
	}
	a.emitCommandEvent(&Request{ID: pending.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusSucceeded, "", "model switched")
}

func (a *Agent) emitCommandEvent(request *Request, status CommandStatus, code, message string) {
	if request == nil {
		request = &Request{}
	}
	name := CommandName("")
	if request.Command != nil {
		name = request.Command.Name
	}
	a.emitStandaloneEvent(&Event{
		Kind: EventKindCommand,
		Type: EventTypeOperation,
		Command: &CommandEvent{
			RequestID: request.ID,
			Name:      name,
			Status:    status,
			Code:      code,
			Message:   message,
		},
	})
}
