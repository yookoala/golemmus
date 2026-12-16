package tui

// Tests for the plan §6 silent-drop removal: a prompt typed while the
// conversation is receiving is offered to the hub's instruction queue
// (wire.MethodQueueAdd) with a user-visible confirmation notice instead of
// being dropped on the floor.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// queueOfferTestClient records the wire calls a client receives, standing in
// for *RemoteAgentClient's generic call surface (queueAddClient).
type queueOfferTestClient struct {
	*testAgentClient
	calls   []wire.Request
	callErr error
}

func (c *queueOfferTestClient) Call(method string, params any, _ any) error {
	encoded, err := json.Marshal(params)
	if err != nil {
		c.callErr = err
		return err
	}
	c.calls = append(c.calls, wire.Request{Method: method, Params: encoded})
	return c.callErr
}

// TestBusyPromptIsOfferedToQueueNotDropped: while Receiving, a typed prompt
// must produce a queue_add wire call (the hub's busy-state offer) and a
// transcript notice — and must NOT produce an agent send or a new user
// message in the conversation.
func TestBusyPromptIsOfferedToQueueNotDropped(t *testing.T) {
	client := &queueOfferTestClient{testAgentClient: &testAgentClient{}}
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.Agent = client
	model.Receiving = true

	updated, command := model.Update(component.InputSubmitMsg{Value: "queued while busy"})
	model = updated.(BasicStateModel)
	if command == nil {
		t.Fatal("busy-state prompt produced no command")
	}
	if model.Receiving != true {
		t.Fatal("the busy offer must not flip the conversation out of receiving")
	}

	// Execute the offer command (it produces the wire call synchronously).
	if msg, ok := command().(agentSendResultMsg); ok && msg.err != nil {
		t.Fatalf("busy-state offer command: %v", msg.err)
	}

	// The offer reached the hub as queue_add with the typed text...
	if len(client.calls) != 1 || client.calls[0].Method != wire.MethodQueueAdd {
		t.Fatalf("wire calls = %+v, want exactly one queue_add", client.calls)
	}
	var params wire.QueueAddParams
	if err := json.Unmarshal(client.calls[0].Params, &params); err != nil {
		t.Fatalf("decode queue_add params: %v", err)
	}
	if params.Text != "queued while busy" {
		t.Fatalf("queue_add text = %q, want the typed prompt", params.Text)
	}

	// ...no agent send happened...
	if len(client.requests) != 0 {
		t.Fatalf("busy-state prompt must not send to the agent: %+v", client.requests)
	}

	// ...and the transcript carries the confirmation notice, not a user
	// message.
	items := model.Conversation.Transcript.Snapshot().Items
	var notices []string
	for _, item := range items {
		if item.Kind == transcript.KindNotice {
			notices = append(notices, item.Text)
		}
	}
	if len(notices) == 0 {
		t.Fatalf("no confirmation notice was rendered: %+v", items)
	}
	joined := strings.Join(notices, "\n")
	if !strings.Contains(joined, "queued") {
		t.Fatalf("notices = %q, want a queue confirmation", joined)
	}
	for _, item := range items {
		if item.Kind == transcript.KindUserMessage {
			t.Fatalf("busy-state prompt must not append a user message: %+v", item)
		}
	}

	_ = command()
}

// TestBusyPromptWithoutHubSurfacesNotice: a client that cannot reach the hub
// (e.g. simulation mode) still gets the typed text acknowledged — the offer
// errors through the agent-send failure channel rather than dropping it
// silently.
func TestBusyPromptWithoutHubSurfacesNotice(t *testing.T) {
	client := &testAgentClient{}
	model := newBasicStateModelWithConversation(nil, component.NewConversationModel(), "")
	model.Agent = client
	model.Receiving = true

	updated, command := model.Update(component.InputSubmitMsg{Value: "typed while busy"})
	model = updated.(BasicStateModel)
	if command == nil {
		t.Fatal("busy-state prompt produced no command")
	}
	items := model.Conversation.Transcript.Snapshot().Items
	var notices int
	for _, item := range items {
		if item.Kind == transcript.KindNotice {
			notices++
		}
	}
	if notices == 0 {
		t.Fatalf("no confirmation notice was rendered: %+v", items)
	}
	if len(client.requests) != 0 {
		t.Fatalf("busy-state prompt must not send to the agent: %+v", client.requests)
	}
	if msg, ok := command().(agentSendResultMsg); !ok || msg.err == nil {
		t.Fatal("the offer should surface an error when the hub surface is unavailable")
	}
}
