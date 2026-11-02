package agent

import (
	"testing"
	"time"
)

type testCommandHandler struct {
	name    CommandName
	handled chan *Request
}

func (h *testCommandHandler) Name() CommandName { return h.name }

func (h *testCommandHandler) Handle(request *Request) { h.handled <- request }

func TestCommandRouterDispatchesRegisteredHandlerAndAssignsID(t *testing.T) {
	gate := newOperationGate()
	modelCmd := &modelCommand{nextOrder: 1}
	router := newCommandRouter(gate, modelCmd)
	handler := &testCommandHandler{name: "test", handled: make(chan *Request, 1)}
	router.Register(handler)

	request := &Request{Command: &UserCommand{Name: handler.name}}
	router.Dispatch(request)

	select {
	case got := <-handler.handled:
		if got != request || got.ID == "" {
			t.Fatalf("handled request = %#v, want same request with generated ID", got)
		}
	case <-time.After(time.Second):
		t.Fatal("registered handler was not called")
	}
}

func TestCommandRouterRejectsUnknownCommand(t *testing.T) {
	gate := newOperationGate()
	router := newCommandRouter(gate, &modelCommand{nextOrder: 1})
	events := newEventBus(&agentSpec{}, gate.Done())
	router.SetEvents(events)
	stream, unsubscribe := events.Subscribe(ModelState{})
	defer unsubscribe()

	router.Dispatch(&Request{ID: "unknown-1", Command: &UserCommand{Name: "unknown"}})

	select {
	case event := <-stream:
		if event.Command == nil || event.Command.Status != CommandStatusRejected || event.Command.Code != "unknown_command" || event.Command.Message != `unknown command "unknown"` {
			t.Fatalf("unknown command event = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("unknown command rejection was not emitted")
	}
}

func TestCommandRouterSendPreservesIntakeErrors(t *testing.T) {
	gate := newOperationGate()
	router := newCommandRouter(gate, &modelCommand{nextOrder: 1})
	for range cap(router.chCommands) {
		if err := router.Send(&Request{Command: &UserCommand{Name: CommandCompact}}); err != nil {
			t.Fatalf("fill command intake: %v", err)
		}
	}
	if err := router.Send(&Request{Command: &UserCommand{Name: CommandCompact}}); err == nil || err.Error() != "agent command intake is busy" {
		t.Fatalf("full intake error = %v, want agent command intake is busy", err)
	}
	gate.Exit(nil)
	if err := router.Send(&Request{Command: &UserCommand{Name: CommandCompact}}); err == nil || err.Error() != "agent is done" {
		t.Fatalf("closed gate error = %v, want agent is done", err)
	}
}
