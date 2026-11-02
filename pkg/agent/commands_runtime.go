package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
)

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
				a.modelCmd.resolveSelection(request)
			}
		}()
	}
	command := request.Command
	switch command.Name {
	case CommandCompact:
		a.handleCompactCommand(request)
	case CommandModel:
		a.modelCmd.handle(request)
	case CommandSessions:
		a.handleSessionsCommand(request)
	default:
		a.emitCommandEvent(request, CommandStatusRejected, "unknown_command", fmt.Sprintf("unknown command %q", command.Name))
	}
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
	if a.spec.db == nil {
		a.emitCommandEvent(request, CommandStatusFailed, "sessions_unavailable", "conversation storage is unavailable")
		return
	}
	if a.manager == nil {
		a.emitCommandEvent(request, CommandStatusFailed, "directory_error", "startup directory is unavailable")
		return
	}
	listed, err := a.manager.List()
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "sessions_error", err.Error())
		return
	}
	now := time.Now()
	state := session.SelectionState{Directory: a.manager.Directory(), SessionIDs: make(map[string]struct{}, len(listed)), PermittedAction: "list", Token: uuid.NewString()}
	options := make([]SelectionOption, 0, len(listed))
	for _, sess := range listed {
		state.SessionIDs[sess.ID] = struct{}{}
		eligibilityErr := session.Validate(sess, now)
		description := sess.Preview
		if eligibilityErr != nil {
			description += " (" + eligibilityErr.Error() + ")"
		}
		options = append(options, SelectionOption{ID: sess.ID, Label: sess.UpdatedAt.Local().Format(time.DateTime), Description: description, Disabled: eligibilityErr != nil})
	}
	a.manager.ReplaceSelections(request.ID, state)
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
	if a.manager == nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "session selection is no longer pending")
		return
	}
	state, ok := a.manager.TakeSelection(request.ID, token)
	if !ok || a.spec.db == nil || state.Directory != a.manager.Directory() {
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
	sess, err := a.manager.Get(command.Result.OptionID)
	if err != nil || sess.Directory != state.Directory || session.Validate(sess, time.Now()) != nil {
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
		confirmationState := session.SelectionState{Directory: state.Directory, SessionIDs: map[string]struct{}{sess.ID: {}}, PermittedAction: "confirm_delete", Token: uuid.NewString()}
		a.manager.StoreSelection(correlation, confirmationState)
		tokenState, _ := json.Marshal(confirmationState.Token)
		confirmation, _ := (CommandContinuation{Version: CommandContinuationVersion, Command: CommandSessions, Correlation: correlation, State: tokenState}).Marshal()
		identity := fmt.Sprintf("Session %s, last updated %s: %s", sess.ID, sess.UpdatedAt.Local().Format(time.DateTime), sess.Preview)
		a.emitStandaloneEvent(&Event{Kind: EventKindSelection, Selection: &SelectionRequest{Name: CommandSessions, Interaction: "confirm_delete", CommandID: correlation, Title: "Delete conversation session", Description: identity, Options: []SelectionOption{{ID: sess.ID, Label: "Delete " + sess.ID, Description: identity}}, Continuation: confirmation, Cancellable: true}})
	case "confirm_delete":
		if state.PermittedAction != "confirm_delete" {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_action", "session deletion confirmation is not permitted")
			return
		}
		if err := a.manager.Delete(sess.ID); err != nil {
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
			handoff, err := a.prepareSessionRestore(sess.ID)
			if err != nil {
				a.emitCommandEvent(request, CommandStatusFailed, "restore_failed", err.Error())
				return
			}
			leased := handoff.Session()
			a.emitStandaloneEvent(&Event{Kind: EventKindSession, Session: &leased, SessionLeaseToken: handoff.LeaseToken(), SessionHandoff: handoff})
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

// ErrSessionRestoreBusy reports that a session restore was requested while
// the agent's operation gate was held by another operation.
var ErrSessionRestoreBusy = errors.New("session restore is unavailable while the agent is busy")

// PrepareSessionRestore acquires the agent's operation gate and prepares a
// session restore handoff through the sessions manager. The operation gate
// is released exactly once when the handoff resolves, or when preparation
// fails.
func (a *Agent) PrepareSessionRestore(id string) (*session.SessionRestoreHandoff, error) {
	if !a.tryBeginCommandOperation() {
		return nil, ErrSessionRestoreBusy
	}
	return a.prepareSessionRestore(id)
}

func (a *Agent) prepareSessionRestore(id string) (*session.SessionRestoreHandoff, error) {
	if a.manager == nil || a.isShuttingDown() {
		a.finishOperation()
		return nil, errors.New("conversation restoration is unavailable")
	}
	handoff, err := a.manager.PrepareRestore(id, session.PrepareOptions{
		Target:     a.sess,
		Ctx:        a.spec.ctx,
		AgentDone:  a.chDone,
		OnResolve:  a.finishOperation,
		OnRestored: func() { a.setEventContext("", "") },
	})
	if err != nil {
		a.finishOperation()
	}
	return handoff, err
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
	a.setEventContext(turnID, "")
	a.emitCommandEvent(request, CommandStatusAccepted, "", "compaction started")
	go func() {
		a.compactConversation()
		a.finishOperation()
	}()
}

func (a *Agent) tryBeginCommandOperation() bool {
	a.operationMu.Lock()
	defer a.operationMu.Unlock()
	if a.operationActive || a.pendingAction != nil || a.commandInFlight != 0 {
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
		if a.commandInFlight != 0 {
			resolved := a.commandsResolved
			a.operationMu.Unlock()
			select {
			case <-resolved:
				continue
			case <-a.chDone:
				return false
			}
		}
		if a.pendingAction != nil {
			action := a.pendingAction
			a.pendingAction = nil
			a.pendingActionKey = nil
			a.operationActive = true
			a.operationDone = make(chan struct{})
			a.operationMu.Unlock()
			action()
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
			a.pendingAction = nil
			a.pendingActionKey = nil
			a.operationActive = false
			done := a.operationDone
			a.operationDone = nil
			if done != nil {
				close(done)
			}
			a.operationMu.Unlock()
			return
		}
		if a.pendingAction != nil {
			action := a.pendingAction
			a.pendingAction = nil
			a.pendingActionKey = nil
			a.operationMu.Unlock()
			action()
			continue
		}
		if a.commandInFlight != 0 {
			resolved := a.commandsResolved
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
