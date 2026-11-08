package agent

import (
	"fmt"

	"github.com/google/uuid"
)

type CommandHandler interface {
	Name() CommandName
	Description() string
	Handle(request *Request)
}

type commandRouter struct {
	chCommands     chan *Request
	commandWorkers chan struct{}
	handlers       map[CommandName]CommandHandler
	handlerOrder   []CommandHandler
	modelCmd       *modelCommand
	events         EventPublisher
	gate           *operationGate
}

func newCommandRouter(gate *operationGate, modelCmd *modelCommand) *commandRouter {
	return &commandRouter{
		chCommands:     make(chan *Request, 32),
		commandWorkers: make(chan struct{}, 4),
		handlers:       make(map[CommandName]CommandHandler),
		modelCmd:       modelCmd,
		gate:           gate,
	}
}

func (r *commandRouter) SetEvents(events EventPublisher) {
	r.events = events
}

func (r *commandRouter) Events() EventPublisher {
	return r.events
}

func (r *commandRouter) Register(handlers ...CommandHandler) {
	for _, handler := range handlers {
		r.handlers[handler.Name()] = handler
		r.handlerOrder = append(r.handlerOrder, handler)
	}
}

func (r *commandRouter) Commands() []CommandInfo {
	commands := make([]CommandInfo, 0, len(r.handlerOrder))
	for _, handler := range r.handlerOrder {
		commands = append(commands, CommandInfo{Name: handler.Name(), Description: handler.Description()})
	}
	return commands
}

func (r *commandRouter) Send(request *Request) error {
	if r.modelCmd.isFinalizedModelSelection(request) {
		return r.modelCmd.sendFinalizedModelSelection(request)
	}
	select {
	case <-r.gate.Done():
		return fmt.Errorf("agent is done")
	case r.chCommands <- request:
		return nil
	default:
		return fmt.Errorf("agent command intake is busy")
	}
}

func (r *commandRouter) EnqueueTracked(request *Request) error {
	select {
	case <-r.gate.Done():
		return fmt.Errorf("agent is done")
	case r.chCommands <- request:
		return nil
	default:
		return fmt.Errorf("agent command intake is busy")
	}
}

func (r *commandRouter) RunLoop() {
	for {
		select {
		case <-r.gate.Done():
			return
		case request := <-r.chCommands:
			r.Dispatch(request)
		}
	}
}

func (r *commandRouter) Dispatch(request *Request) {
	if request == nil || request.Command == nil {
		r.events.EmitCommand(request, CommandStatusRejected, "invalid_request", "user command payload is missing")
		return
	}
	if request.ID == "" {
		request.ID = uuid.NewString()
	}
	if request.modelSelectionTracked {
		defer func() {
			if !request.modelSelectionAsync {
				r.modelCmd.resolveSelection(request)
			}
		}()
	}
	handler, ok := r.handlers[request.Command.Name]
	if !ok {
		r.events.EmitCommand(request, CommandStatusRejected, "unknown_command", fmt.Sprintf("unknown command %q", request.Command.Name))
		return
	}
	handler.Handle(request)
}

func (r *commandRouter) TryRunWorker(fn func()) bool {
	select {
	case <-r.gate.Done():
		return false
	case r.commandWorkers <- struct{}{}:
		go func() {
			defer func() { <-r.commandWorkers }()
			fn()
		}()
		return true
	default:
		return false
	}
}
