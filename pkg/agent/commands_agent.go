package agent

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

type agentsCommand struct{ a *Agent }

type agentSelectionState struct {
	Interaction string   `json:"interaction"`
	Names       []string `json:"names,omitempty"`
	Name        string   `json:"name,omitempty"`
}

func newAgentsCommand(a *Agent) *agentsCommand { return &agentsCommand{a: a} }

func (c *agentsCommand) Name() CommandName { return CommandAgents }

func (c *agentsCommand) Description() string { return "Switch the active agent" }

func (c *agentsCommand) Handle(request *Request) {
	if request == nil || request.Command == nil {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_request", "agent command payload is missing")
		return
	}
	command := request.Command
	if len(command.Continuation) != 0 {
		c.finishSelection(request)
		return
	}
	if command.Result != nil {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
		return
	}
	if len(command.Arguments) > 1 {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /agents [name]")
		return
	}
	if len(command.Arguments) == 1 {
		c.selectNamed(request, command.Arguments[0])
		return
	}
	c.openSelection(request)
}

func (c *agentsCommand) openSelection(request *Request) {
	if request.ID == "" {
		request.ID = uuid.NewString()
	}
	current := c.a.spec.AgentState()
	options := []SelectionOption{{ID: "default", Label: "default", Description: "Built-in unrestricted agent", Selected: current.Name == "default"}}
	names := []string{"default"}
	for _, entry := range DiscoverAgentProfiles(c.a.spec.AgentDirs()...) {
		if entry.Name == "default" {
			continue
		}
		names = append(names, entry.Name)
		if entry.Err != nil {
			options = append(options, SelectionOption{ID: entry.Name, Label: "! " + entry.Name, Description: "malformed config — press Enter for details"})
			continue
		}
		options = append(options, SelectionOption{ID: entry.Name, Label: entry.Name, Description: entry.Profile.Description, Selected: current.Name == entry.Name})
	}
	state, _ := json.Marshal(agentSelectionState{Interaction: "agent_selection", Names: names})
	c.emitSelection(request, "agent_selection", "Select agent", "", options, state)
}

func (c *agentsCommand) emitSelection(request *Request, interaction, title, description string, options []SelectionOption, state json.RawMessage) {
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandAgents, Correlation: request.ID, State: state,
	}).Marshal()
	if err != nil {
		c.a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	c.a.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose an agent")
	c.a.emitStandaloneEvent(&Event{Kind: EventKindSelection, Selection: &SelectionRequest{
		Name: CommandAgents, Interaction: interaction, CommandID: request.ID,
		Title: title, Description: description, Options: options, Continuation: continuation, Cancellable: true,
	}})
}

func (c *agentsCommand) finishSelection(request *Request) {
	command := request.Command
	if command.Result == nil || len(command.Arguments) != 0 {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "agent continuation requires a result and no arguments")
		return
	}
	continuation, err := ParseCommandContinuation(command.Continuation, CommandAgents)
	if err != nil || continuation.Correlation != request.ID {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "invalid agent selection")
		return
	}
	var state agentSelectionState
	if err := json.Unmarshal(continuation.State, &state); err != nil || state.Interaction == "" {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_continuation", "invalid agent selection")
		return
	}
	if err := command.Result.Validate(); err != nil {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", err.Error())
		return
	}
	if command.Result.Action != "" {
		c.a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "agent selection does not support actions")
		return
	}
	if command.Result.Cancelled {
		c.a.emitCommandEvent(request, CommandStatusCanceled, "", "agent selection canceled")
		return
	}
	if state.Interaction == "agent_error" {
		if command.Result.OptionID != "back" || state.Name == "" {
			c.a.emitCommandEvent(request, CommandStatusRejected, "unknown_option", "agent diagnostic selection is no longer available")
			return
		}
		c.openSelection(request)
		return
	}
	if state.Interaction != "agent_selection" || !containsString(state.Names, command.Result.OptionID) {
		c.a.emitCommandEvent(request, CommandStatusRejected, "unknown_option", "selected agent is not available")
		return
	}
	c.selectNamed(request, command.Result.OptionID)
}

func (c *agentsCommand) selectNamed(request *Request, name string) {
	if name == "default" {
		c.apply(request, &AgentProfile{Name: "default"})
		return
	}
	for _, entry := range DiscoverAgentProfiles(c.a.spec.AgentDirs()...) {
		if entry.Name != name {
			continue
		}
		if entry.Err != nil {
			if request.Command.Continuation == nil {
				c.a.emitCommandEvent(request, CommandStatusFailed, "malformed_agent", entry.Err.FormatDiagnostic())
				return
			}
			state, _ := json.Marshal(agentSelectionState{Interaction: "agent_error", Name: name})
			c.emitSelection(request, "agent_error", fmt.Sprintf("Malformed Agent Config (%s)", name), entry.Err.FormatDiagnostic(), []SelectionOption{{ID: "back", Label: "Back to agent selection"}}, state)
			return
		}
		c.apply(request, entry.Profile)
		return
	}
	c.a.emitCommandEvent(request, CommandStatusRejected, "unknown_agent", fmt.Sprintf("agent profile %q not found", name))
}

func (c *agentsCommand) apply(request *Request, profile *AgentProfile) {
	if err := c.a.ApplyAgentProfile(profile); err != nil {
		c.a.emitCommandEvent(request, CommandStatusFailed, "agent_switch_failed", err.Error())
		return
	}
	c.a.emitCommandEvent(request, CommandStatusSucceeded, "", fmt.Sprintf("agent switched to %q", profile.Name))
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
