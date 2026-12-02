package agent

import (
	"errors"

	"github.com/yookoala/golemmus/pkg/session"
)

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
