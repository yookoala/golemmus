package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// newCommandContinuation builds the opaque continuation one selection carries: the
// command it belongs to, the correlation its reply must name, and the state only
// this dispatcher issued it with.
func newCommandContinuation(command CommandName, correlation string, state json.RawMessage) (json.RawMessage, error) {
	return (CommandContinuation{
		Version:     CommandContinuationVersion,
		Command:     command,
		Correlation: correlation,
		State:       state,
	}).Marshal()
}

// sessionTokenState encodes one session selection's token as the continuation
// state. The token is the only part of the pending selection the UI ever sees.
func sessionTokenState(token string) json.RawMessage {
	state, _ := json.Marshal(token)
	return state
}

// sessionIdentity is the human-readable identification one delete confirmation
// shows, so a confirmation names the session it authorizes deleting.
func sessionIdentity(value session.Session) string {
	return fmt.Sprintf("Session %s, last updated %s: %s", value.ID, value.UpdatedAt.Local().Format(time.DateTime), value.Preview)
}

// handleUserCommand dispatches one parsed command to its handler. It is the
// command loop's body, and it is where a selection reservation is retired: a
// selection that finishes synchronously resolves its barrier in the defer, and a
// selection handed to a worker resolves its own barrier when the worker ends.
func (d *CommandDispatcher) handleUserCommand(request *Request) {
	if request == nil || request.Command == nil {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_request", "user command payload is missing")
		return
	}
	if request.ID == "" {
		request.ID = uuid.NewString()
	}
	if request.modelSelectionToken != 0 {
		defer func() {
			if !request.modelSelectionAsync {
				d.resolveModelSelection(request)
			}
		}()
	}
	command := request.Command
	switch command.Name {
	case CommandCompact:
		d.handleCompactCommand(request)
	case CommandModel:
		d.handleModelCommand(request)
	case CommandSessions:
		d.handleSessionsCommand(request)
	default:
		d.emitCommandEvent(request, CommandStatusRejected, "unknown_command", fmt.Sprintf("unknown command %q", command.Name))
	}
}

// handleModelCommand handles /model in each of its three forms: a bare picker
// request, a two-argument direct selection, and a picker continuation. A
// two-argument selection takes its dispatch order here, at intake, so its install
// is proposed in request order whatever order discovery finishes in.
func (d *CommandDispatcher) handleModelCommand(request *Request) {
	command := request.Command
	if len(command.Continuation) == 0 {
		if command.Result != nil {
			d.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
			return
		}
		if len(command.Arguments) != 0 && len(command.Arguments) != 2 {
			d.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /model [provider model]")
			return
		}
		if len(command.Arguments) == 2 {
			request.modelSelectionOrder = d.reserveModelSelectionOrder()
		}
		d.startModelDiscovery(request)
		return
	}
	if len(command.Arguments) != 0 || command.Result == nil {
		d.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "model continuation requires a result and no arguments")
		return
	}
	continuation, err := ParseCommandContinuation(command.Continuation, CommandModel)
	if err != nil {
		d.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", err.Error())
		return
	}
	if continuation.Correlation != request.ID {
		d.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "selection continuation does not match this request")
		return
	}
	if err := command.Result.Validate(); err != nil {
		d.rejectModelSelection(request, CommandStatusRejected, "invalid_result", err.Error())
		return
	}
	if command.Result.Cancelled {
		d.emitCommandEvent(request, CommandStatusCanceled, "", "model selection canceled")
		return
	}
	var state modelSelectionState
	if err := json.Unmarshal(continuation.State, &state); err != nil {
		d.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "model selection state is invalid")
		return
	}
	if request.modelSelectionOrder == 0 {
		request.modelSelectionOrder = d.reserveModelSelectionOrder()
	}
	d.startModelSelection(request, state, command.Result.OptionID)
}

// startModelDiscovery schedules one model listing on a command worker. A listing
// is not exclusive work: it asks providers and changes nothing. When every worker
// is busy the command is reported busy, because a queued listing would answer
// after the UI has moved on. The report goes through the ordered rejection path:
// the two-argument form has already reserved its dispatch order at intake, and a
// busy listing has to retire that order in sequence rather than skip over it.
func (d *CommandDispatcher) startModelDiscovery(request *Request) {
	if d.startWorker(func() { d.discoverModelsForCommand(request) }) == workerBusy {
		d.rejectModelSelection(request, CommandStatusRejected, "busy", "model discovery is busy; try again shortly")
	}
}

// startModelSelection validates one picker reply against the catalog's current
// availability and completes the selection with the model the catalog reported.
// Validation is a query: it writes no active-model state and records no
// selection. It runs on a worker, so the selection barrier is held by the worker
// rather than by the command loop.
func (d *CommandDispatcher) startModelSelection(request *Request, state modelSelectionState, optionID string) {
	var selected *ModelInfo
	for _, target := range state.Targets {
		if target.OptionID == optionID {
			if target.Disabled {
				d.completeModelSelection(request, nil, CommandStatusRejected, "disabled_option", "selected model option is disabled")
				return
			}
			chosen := target.Model
			selected = &chosen
			break
		}
	}
	if selected == nil {
		d.completeModelSelection(request, nil, CommandStatusRejected, "unknown_option", "selected model option is not available")
		return
	}
	outcome := d.startWorker(func() {
		// The worker owns the barrier from here: it retires the reservation when
		// its selection has been completed and dispatched, whatever the outcome.
		defer d.resolveModelSelection(request)
		if d.isShuttingDown() {
			d.retireModelSelection(request)
			return
		}
		// Availability is the catalog's rule, the same one the picker was built
		// from. Validation is a query: it writes no active-model state and records
		// no selection.
		catalog, ctx, _ := d.modelQuery()
		if available, ok := catalog.Allows(ctx, model.Ref{ProviderKey: selected.ProviderKey, ID: selected.ID}); ok {
			d.completeModelSelection(request, &available, CommandStatusAccepted, "", "")
			return
		}
		d.completeModelSelection(request, nil, CommandStatusRejected, "model_unavailable", "selected model is no longer available")
	})
	switch outcome {
	case workerRan:
		// The barrier now belongs to the worker's completion rather than to this
		// dispatch, so the command loop must not retire it on the way out.
		if request.modelSelectionToken != 0 {
			request.modelSelectionAsync = true
		}
	case workerBusy:
		d.completeModelSelection(request, nil, CommandStatusRejected, "busy", "model selection validation is busy; try again shortly")
	case workerStopped:
		// No worker ran to complete the selection, so this dispatch retires the
		// order the intake reserved for it.
		d.retireModelSelection(request)
	}
}

// discoverModelsForCommand answers one /model listing: the two-argument form
// resolves to one model or to an unavailable report, and the bare form offers a
// picker whose opaque option IDs are the selection state the reply must carry.
// Each early exit retires the dispatch order the two-argument form reserved, so a
// listing that never answered cannot hold the selections behind it.
func (d *CommandDispatcher) discoverModelsForCommand(request *Request) {
	if d.isShuttingDown() {
		d.retireModelSelection(request)
		return
	}
	catalog, ctx, active := d.modelQuery()
	models, err := catalog.List(ctx, active)
	if d.isShuttingDown() {
		d.retireModelSelection(request)
		return
	}
	if err != nil {
		d.rejectModelSelection(request, CommandStatusCanceled, "discovery_canceled", "model discovery was canceled")
		return
	}
	if len(request.Command.Arguments) == 2 {
		providerKey, modelID := request.Command.Arguments[0], request.Command.Arguments[1]
		for _, info := range models {
			if info.ProviderKey == providerKey && info.ID == modelID {
				d.completeModelSelection(request, &info, CommandStatusAccepted, "", "")
				return
			}
		}
		d.completeModelSelection(request, nil, CommandStatusFailed, "model_unavailable", fmt.Sprintf("model %q is not available for provider %q", modelID, providerKey))
		return
	}
	if len(models) == 0 {
		d.emitCommandEvent(request, CommandStatusFailed, "no_models", "no models are available")
		return
	}
	state := modelSelectionState{Targets: make([]modelSelectionTarget, 0, len(models))}
	options := make([]SelectionOption, 0, len(models))
	for _, info := range models {
		optionID := uuid.NewString()
		state.Targets = append(state.Targets, modelSelectionTarget{OptionID: optionID, Model: info})
		options = append(options, SelectionOption{
			ID:          optionID,
			Label:       info.ID,
			Description: info.ProviderName,
			Selected:    info.IsActive,
		})
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		d.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	continuation, err := newCommandContinuation(CommandModel, request.ID, stateJSON)
	if err != nil {
		d.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	d.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose a model")
	d.emitSelection(&SelectionRequest{
		Name:         CommandModel,
		Interaction:  "single_select",
		CommandID:    request.ID,
		Title:        "Select model",
		Options:      options,
		Continuation: continuation,
		Cancellable:  true,
	})
}

// ValidateSession reports whether a listed session may be offered or acted
// on: its snapshot version must match, it must not hold a live lease, and
// its history and transcript must decode and normalize cleanly. Corrupt or
// live sessions stay disabled in listings.
//
// It is a session handler rule rather than dispatcher machinery, and it is the
// same rule asked at listing time and again at every action boundary, because
// current storage decides eligibility and a listing does not.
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

// handleSessionsCommand handles /sessions. A bare listing offers only the sessions
// of the agent's canonical startup directory, and it marks the ones current
// storage says are ineligible as disabled. The listing's own token is the only
// part of its state the UI receives.
func (d *CommandDispatcher) handleSessionsCommand(request *Request) {
	if len(request.Command.Arguments) != 0 {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /sessions")
		return
	}
	if len(request.Command.Continuation) != 0 {
		d.finishSessionsSelection(request)
		return
	}
	if request.Command.Result != nil {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
		return
	}
	if d.sessions == nil {
		d.emitCommandEvent(request, CommandStatusFailed, "sessions_unavailable", "conversation storage is unavailable")
		return
	}
	if d.directory == "" {
		d.emitCommandEvent(request, CommandStatusFailed, "directory_error", "startup directory is unavailable")
		return
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	sessions, err := d.sessions.List(context.Background(), d.directory)
	if err != nil {
		d.emitCommandEvent(request, CommandStatusFailed, "sessions_error", err.Error())
		return
	}
	now := time.Now()
	state := sessionSelectionState{Directory: d.directory, SessionIDs: make(map[string]struct{}, len(sessions)), PermittedAction: "list", Token: uuid.NewString()}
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
	d.replaceSessionSelections(request.ID, state)
	continuation, err := newCommandContinuation(CommandSessions, request.ID, sessionTokenState(state.Token))
	if err != nil {
		d.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	d.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose a conversation session")
	d.emitSelection(&SelectionRequest{
		Name:         CommandSessions,
		Interaction:  "session_manager",
		CommandID:    request.ID,
		Title:        "Conversation sessions",
		Options:      options,
		Continuation: continuation,
		Cancellable:  true,
	})
}

// finishSessionsSelection acts on one session selection reply. Every check below
// is an authority check, in the order the reply has to pass it: the continuation
// must be the one this dispatcher issued for this request, the pending selection
// must still exist and match the canonical directory, the reply must be a
// cancellation or name a session this listing actually offered, and the session
// must still be loadable, in this directory, and eligible right now. Only then
// does the permitted action decide what may happen, and only a resume takes the
// operation boundary a turn would be refused for.
func (d *CommandDispatcher) finishSessionsSelection(request *Request) {
	command := request.Command
	if command.Result == nil {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "session continuation requires a result")
		return
	}
	continuation, err := ParseCommandContinuation(command.Continuation, CommandSessions)
	var token string
	if err != nil || continuation.Correlation != request.ID || json.Unmarshal(continuation.State, &token) != nil || command.Result.Validate() != nil {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "invalid session selection")
		return
	}
	state, ok := d.takeSessionSelection(request.ID, token)
	if !ok || d.sessions == nil || state.Directory != d.directory {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "session selection is no longer pending")
		return
	}
	if command.Result.Cancelled {
		d.emitCommandEvent(request, CommandStatusCanceled, "", "session selection canceled")
		return
	}
	if _, ok := state.SessionIDs[command.Result.OptionID]; !ok {
		d.emitCommandEvent(request, CommandStatusRejected, "unknown_option", "selected session is unavailable")
		return
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	selected, err := d.sessions.Load(context.Background(), command.Result.OptionID, state.Directory)
	if err != nil || selected.Directory != state.Directory || ValidateSession(selected, time.Now()) != nil {
		d.emitCommandEvent(request, CommandStatusRejected, "session_unavailable", "selected session is unavailable")
		return
	}
	switch command.Result.Action {
	case "request_delete":
		if state.PermittedAction != "list" {
			d.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session selection action is not permitted")
			return
		}
		correlation := uuid.NewString()
		confirmationState := sessionSelectionState{Directory: state.Directory, SessionIDs: map[string]struct{}{selected.ID: {}}, PermittedAction: "confirm_delete", Token: uuid.NewString()}
		d.storeSessionSelection(correlation, confirmationState)
		confirmation, _ := newCommandContinuation(CommandSessions, correlation, sessionTokenState(confirmationState.Token))
		identity := sessionIdentity(selected)
		d.emitSelection(&SelectionRequest{
			Name:         CommandSessions,
			Interaction:  "confirm_delete",
			CommandID:    correlation,
			Title:        "Delete conversation session",
			Description:  identity,
			Options:      []SelectionOption{{ID: selected.ID, Label: "Delete " + selected.ID, Description: identity}},
			Continuation: confirmation,
			Cancellable:  true,
		})
	case "confirm_delete":
		if state.PermittedAction != "confirm_delete" {
			d.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session deletion confirmation is not permitted")
			return
		}
		// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
		if err := d.sessions.Delete(context.Background(), selected.ID, state.Directory); err != nil {
			d.emitCommandEvent(request, CommandStatusFailed, "delete_failed", err.Error())
			return
		}
		d.emitCommandEvent(request, CommandStatusSucceeded, "", "conversation session deleted")
	case "resume":
		if state.PermittedAction != "list" {
			d.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session selection action is not permitted")
			return
		}
		// The same rule the compact handler states: a stopping controller does not
		// report busy, so this handler is the one that keeps a stopped agent from
		// taking a fresh boundary for a restore.
		if d.isShuttingDown() {
			d.emitCommandEvent(request, CommandStatusCanceled, "shutdown", "session restore canceled during shutdown")
			return
		}
		operation, ok := d.operations.tryAcquire()
		if !ok {
			d.emitCommandEvent(request, CommandStatusRejected, "busy", "session restore is unavailable while the agent is busy")
			return
		}
		d.emitCommandEvent(request, CommandStatusAccepted, "restore_pending", "restoring conversation session")
		go func() {
			handoff, err := d.restore.prepareSessionRestore(selected.ID, operation)
			if err != nil {
				d.emitCommandEvent(request, CommandStatusFailed, "restore_failed", err.Error())
				return
			}
			leased := handoff.Session()
			d.events.emitStandaloneEvent(&Event{Kind: EventKindSession, Session: &leased, SessionHandoff: handoff})
			if err := handoff.Wait(); err != nil {
				d.emitCommandEvent(request, CommandStatusFailed, "restore_failed", err.Error())
				return
			}
			d.emitCommandEvent(request, CommandStatusSucceeded, "", "conversation session restored")
		}()
	default:
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "unknown session selection action")
	}
}

// handleCompactCommand handles /compact. The command takes the same operation
// boundary a turn takes, or reports busy: a compaction rewrites the conversation,
// so it cannot run alongside a turn, a restore, or an install. The run itself is
// the compaction service's, on the context of the boundary this handler holds.
//
// The stop is asked before the boundary is taken. The operation controller does not
// report busy once it is stopping, so a command still inside the loop when the stop
// arrives would otherwise be handed a fresh boundary the cleanup join had already
// observed idle.
func (d *CommandDispatcher) handleCompactCommand(request *Request) {
	command := request.Command
	if len(command.Arguments) != 0 || len(command.Continuation) != 0 || command.Result != nil {
		d.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /compact")
		return
	}
	if d.isShuttingDown() {
		d.emitCommandEvent(request, CommandStatusCanceled, "shutdown", "compaction canceled during shutdown")
		return
	}
	operation, ok := d.operations.tryAcquire()
	if !ok {
		d.emitCommandEvent(request, CommandStatusRejected, "busy", "/compact is unavailable while the agent is busy")
		return
	}
	turnID := request.TurnID
	if turnID == "" {
		turnID = request.ID
	}
	emitter := d.events.operationEmitter(turnID)
	d.emitCommandEvent(request, CommandStatusAccepted, "", "compaction started")
	go func() {
		outcome := d.runCompaction(operation, emitter)
		d.reportCompactionOutcome(request, outcome)
		operation.finish()
	}()
}

// runCompaction hands one compaction run to the compaction service and reports
// its terminal outcome. The history owner, the committed model snapshot, and the
// definition's monitor timings are read while the caller holds the boundary, so
// no switch can commit underneath the run.
func (d *CommandDispatcher) runCompaction(operation *OperationHandle, emitter EventEmitter) CompactionOutcome {
	return d.compactions.Compact(operation.Context(), CompactionRequest{
		History: d.history,
		Model:   d.models.runtimeSnapshot(),
		Monitor: d.monitorPolicy(),
		Emitter: emitter,
	})
}

// reportCompactionOutcome records what one compaction run ended as, against the
// command request that started it. This is the dispatcher's whole consumption of
// the outcome. The run has already published its one terminal event through its
// scoped emitter, and a second terminal report for the same run would give an
// observer two answers to one command; the service already reports its own failure
// and cancellation reasons. What was missing is the correlation: the accepted
// command event, the run's events, and the service's reports carry different
// identifiers, so the outcome is logged against the request that started the run
// rather than published as another event.
func (d *CommandDispatcher) reportCompactionOutcome(request *Request, outcome CompactionOutcome) {
	d.logger.Debug("Command finished",
		"command", CommandCompact,
		"request_id", request.ID,
		"phase", outcome.Phase,
		"detail", outcome.Detail)
}

// isShuttingDown reports that a permanent stop has been requested, asked of the
// operation controller that owns that request. The dispatcher's own stop signal
// and the controller's stop request are raised together by Agent.Exit; each check
// asks the signal that describes its own work.
func (d *CommandDispatcher) isShuttingDown() bool {
	return d.operations.isShuttingDown()
}
