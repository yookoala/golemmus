package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
)

type sessionsCommand struct {
	a *Agent
}

func newSessionsCommand(a *Agent) *sessionsCommand {
	return &sessionsCommand{a: a}
}

func (c *sessionsCommand) Name() CommandName { return CommandSessions }

func (c *sessionsCommand) Description() string {
	return "List, resume, or delete conversation sessions"
}

func (c *sessionsCommand) Handle(request *Request) {
	c.handleSessionsCommand(request)
}

func (c *sessionsCommand) prepareSessionRestore(id string) (*session.SessionRestoreHandoff, error) {
	a := c.a
	if a.manager == nil || a.gate.IsShuttingDown() {
		a.gate.FinishOperation()
		return nil, errors.New("conversation restoration is unavailable")
	}
	handoff, err := a.manager.PrepareRestore(id, session.PrepareOptions{
		Target:     a.sess,
		Ctx:        a.spec.Context(),
		AgentDone:  a.gate.Done(),
		OnResolve:  a.gate.FinishOperation,
		OnRestored: func() { a.setEventContext("", "") },
	})
	if err != nil {
		a.gate.FinishOperation()
	}
	return handoff, err
}

type compactCommand struct {
	a *Agent
}

type compactFlushCommand struct {
	a *Agent
}

func newCompactCommand(a *Agent) *compactCommand {
	return &compactCommand{a: a}
}

func (c *compactCommand) Name() CommandName { return CommandCompact }

func (c *compactCommand) Description() string { return "Compact the conversation to free context" }

func (c *compactCommand) Handle(request *Request) {
	c.handleCompactCommand(request)
}

func newCompactFlushCommand(a *Agent) *compactFlushCommand {
	return &compactFlushCommand{a: a}
}

func (c *compactFlushCommand) Name() CommandName { return CommandCompactFlush }

func (c *compactFlushCommand) Description() string { return "Flush the cached model context size" }

func (c *compactFlushCommand) Handle(request *Request) {
	a := c.a
	command := request.Command
	if len(command.Arguments) != 0 || len(command.Continuation) != 0 || command.Result != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /compact:flush")
		return
	}
	if !a.gate.TryBeginCommand() {
		a.emitCommandEvent(request, CommandStatusRejected, "busy", "/compact:flush is unavailable while the agent is busy")
		return
	}
	a.modelRegistry.FlushContextSizeCache()
	a.gate.FinishOperation()
	a.emitCommandEvent(request, CommandStatusSucceeded, "", "model context size cache flushed")
}

func (a *Agent) runCommandLoop() {
	a.commands.RunLoop()
}

func (a *Agent) handleUserCommand(request *Request) {
	a.commands.Dispatch(request)
}

func (a *Agent) tryBeginCommandOperation() bool {
	return a.gate.TryBeginCommand()
}

func (a *Agent) beginOperation() bool {
	return a.gate.BeginOperation()
}

func (a *Agent) finishOperation() {
	a.gate.FinishOperation()
}

func (c *sessionsCommand) handleSessionsCommand(request *Request) {
	a := c.a
	if len(request.Command.Arguments) != 0 {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /sessions")
		return
	}
	if len(request.Command.Continuation) != 0 {
		c.finishSessionsSelection(request)
		return
	}
	if request.Command.Result != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
		return
	}
	if a.spec.DB() == nil {
		a.emitCommandEvent(request, CommandStatusFailed, "sessions_unavailable", "conversation storage is unavailable")
		return
	}
	if a.manager == nil {
		a.emitCommandEvent(request, CommandStatusFailed, "directory_error", "startup directory is unavailable")
		return
	}
	scope := a.SessionsScope()
	var listed []db.ConversationSession
	var err error
	switch {
	case scope == SessionsScopeAll:
		listed, err = a.manager.ListAll()
	case scope == a.manager.Directory():
		listed, err = a.manager.List()
	default:
		listed, err = a.spec.DB().ListConversationSessions(scope)
	}
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "sessions_error", err.Error())
		return
	}
	// Directory-scoped views keep the manager directory in the selection
	// state; every other view scope stores "" and addresses rows by ID.
	stateDirectory := a.manager.Directory()
	if scope != a.manager.Directory() {
		stateDirectory = ""
	}
	allDirectoriesView := stateDirectory == ""
	now := time.Now()
	state := session.SelectionState{Directory: stateDirectory, SessionIDs: make(map[string]struct{}, len(listed)), PermittedAction: "list", Token: uuid.NewString()}
	options := make([]SelectionOption, 0, len(listed))
	for _, sess := range listed {
		state.SessionIDs[sess.ID] = struct{}{}
		eligibilityErr := session.Validate(sess, now)
		description := sess.Preview
		if eligibilityErr != nil {
			description += " (" + eligibilityErr.Error() + ")"
		}
		// Foreign-directory sessions are browsable in an unscoped view;
		// without the hub-routed resume capability they are not actionable,
		// and cross-directory actions activate with the hub supervisor
		// (WithForeignResumeAttach).
		foreign := allDirectoriesView && sess.Directory != a.manager.Directory()
		if foreign {
			description += " (directory " + sess.Directory + ")"
		}
		options = append(options, SelectionOption{ID: sess.ID, Label: sess.UpdatedAt.Local().Format(time.DateTime), Description: description, Disabled: eligibilityErr != nil || (foreign && !a.foreignResumeAttach)})
	}
	a.manager.ReplaceSelections(request.ID, state)
	tokenState, _ := json.Marshal(state.Token)
	continuation, err := (CommandContinuation{Version: CommandContinuationVersion, Command: CommandSessions, Correlation: request.ID, State: tokenState}).Marshal()
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	selectionDescription := ""
	if scope == SessionsScopeAll {
		selectionDescription = "Viewing conversation sessions from all directories"
	} else if allDirectoriesView {
		selectionDescription = "Viewing conversation sessions from directory " + scope
	}
	a.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose a conversation session")
	a.emitStandaloneEvent(&Event{Kind: EventKindSelection, Selection: &SelectionRequest{Name: CommandSessions, Interaction: "session_manager", CommandID: request.ID, Title: "Conversation sessions", Description: selectionDescription, Options: options, Continuation: continuation, Cancellable: true}})
}

func (c *sessionsCommand) finishSessionsSelection(request *Request) {
	a := c.a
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
	if !ok || a.spec.DB() == nil || (state.Directory != a.manager.Directory() && state.Directory != "") {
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
	if err != nil || (state.Directory != "" && sess.Directory != state.Directory) || session.Validate(sess, time.Now()) != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "session_unavailable", "selected session is unavailable")
		return
	}
	// ID-first maintenance makes foreign rows selectable in unscoped views;
	// on a resume-capable agent (the hub supervisor's factory,
	// WithForeignResumeAttach) a foreign resume is routed to the hub's attach
	// path: the accepted attach_foreign command event carries the row id to
	// the client, which runs sessions_attach on the row's own directory
	// (pkg/hub supervisor.go). Incapable agents (sim/local) and all delete
	// actions keep the Phase 1-3 rejection.
	if sess.Directory != a.manager.Directory() && command.Result.Action == "resume" && a.foreignResumeAttach {
		a.emitCommandEvent(request, CommandStatusAccepted, "attach_foreign", sess.ID)
		return
	}
	if sess.Directory != a.manager.Directory() && (command.Result.Action == "resume" || command.Result.Action == "request_delete") {
		a.emitCommandEvent(request, CommandStatusRejected, "session_unavailable", "selected session belongs to another directory")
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
		if !a.gate.TryBeginCommand() {
			a.emitCommandEvent(request, CommandStatusRejected, "busy", "session restore is unavailable while the agent is busy")
			return
		}
		a.emitCommandEvent(request, CommandStatusAccepted, "restore_pending", "restoring conversation session")
		go func() {
			handoff, err := c.prepareSessionRestore(sess.ID)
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
	if !a.gate.TryBeginCommand() {
		return nil, ErrSessionRestoreBusy
	}
	return a.prepareSessionRestore(id)
}

func (a *Agent) prepareSessionRestore(id string) (*session.SessionRestoreHandoff, error) {
	return newSessionsCommand(a).prepareSessionRestore(id)
}

func (c *compactCommand) handleCompactCommand(request *Request) {
	a := c.a
	command := request.Command
	if len(command.Arguments) != 0 || len(command.Continuation) != 0 || command.Result != nil {
		a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /compact")
		return
	}
	if !a.gate.TryBeginCommand() {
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
		a.gate.FinishOperation()
	}()
}

func (a *Agent) emitCommandEvent(request *Request, status CommandStatus, code, message string) {
	a.events.EmitCommand(request, status, code, message)
}
