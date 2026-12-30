package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

type CommandName string

type CommandInfo struct {
	Name        CommandName
	Description string
}

const (
	CommandModel        CommandName = "models"
	CommandCompact      CommandName = "compact"
	CommandCompactFlush CommandName = "compact:flush"
	CommandAgents       CommandName = "agents"
	CommandMCP          CommandName = "mcp"
)

const CommandContinuationVersion = 1

type UserCommand struct {
	Name         CommandName      `json:"name"`
	Arguments    []string         `json:"arguments,omitempty"`
	Continuation json.RawMessage  `json:"continuation,omitempty"`
	Result       *CommandUIResult `json:"result,omitempty"`
}

type CommandContinuation struct {
	Version     int             `json:"version"`
	Command     CommandName     `json:"command"`
	Correlation string          `json:"correlation"`
	State       json.RawMessage `json:"state,omitempty"`
}

type CommandUIResult struct {
	OptionID  string `json:"option_id,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
	Action    string `json:"action,omitempty"`
}

type CommandStatus string

const (
	CommandStatusAccepted   CommandStatus = "accepted"
	CommandStatusPending    CommandStatus = "pending"
	CommandStatusRejected   CommandStatus = "rejected"
	CommandStatusSucceeded  CommandStatus = "succeeded"
	CommandStatusFailed     CommandStatus = "failed"
	CommandStatusCanceled   CommandStatus = "canceled"
	CommandStatusSuperseded CommandStatus = "superseded"
)

type SelectionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	ProviderKey string `json:"provider_key,omitempty"`
	ModelID     string `json:"model_id,omitempty"`
	Selected    bool   `json:"selected,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`
}

type SelectionRequest struct {
	Name         CommandName       `json:"name"`
	Interaction  string            `json:"interaction"`
	CommandID    string            `json:"command_id"`
	Title        string            `json:"title"`
	Description  string            `json:"description,omitempty"`
	Options      []SelectionOption `json:"options"`
	Continuation json.RawMessage   `json:"continuation"`
	Cancellable  bool              `json:"cancellable"`
}

type CommandEvent struct {
	RequestID string        `json:"request_id"`
	Name      CommandName   `json:"name"`
	Status    CommandStatus `json:"status"`
	Code      string        `json:"code,omitempty"`
	Message   string        `json:"message,omitempty"`
}

// SelectionAbandoned reports whether this event ended a model or agent
// selection without a switch: canceled by the user, superseded by a newer
// selection, or canceled during shutdown. The visible result is the popup
// closing (or the newer selection's own outcome), so the event message is
// transcript noise and the transcript builders skip it.
func (e *CommandEvent) SelectionAbandoned() bool {
	if e == nil {
		return false
	}
	if e.Name != CommandModel && e.Name != CommandAgents {
		return false
	}
	return e.Status == CommandStatusCanceled || e.Status == CommandStatusSuperseded
}

type ModelState struct {
	ProviderKey  string `json:"provider_key"`
	ProviderName string `json:"provider_name"`
	ModelID      string `json:"model_id"`
}

type AgentState struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type EventKind string

const (
	EventKindTurn          EventKind = "turn"
	EventKindUserPrompt    EventKind = "user_prompt"
	EventKindCommand       EventKind = "command"
	EventKindSelection     EventKind = "selection"
	EventKindModelState    EventKind = "model_state"
	EventKindExecutorState EventKind = "executor_state"
	EventKindSandboxStatus EventKind = "sandbox_status"
	EventKindAgentState    EventKind = "agent_state"
	EventKindSubagent      EventKind = "subagent"
	EventKindBash          EventKind = "bash"
	EventKindPause         EventKind = "pause"
)

type SandboxStatusState string

const (
	SandboxStateRunning   SandboxStatusState = "running"
	SandboxStateSucceeded SandboxStatusState = "succeeded"
	SandboxStateFailed    SandboxStatusState = "failed"
	SandboxStateCanceled  SandboxStatusState = "canceled"
)

type SandboxStatusEvent struct {
	ID    string             `json:"id"`
	Label string             `json:"label,omitempty"`
	State SandboxStatusState `json:"state"`
	Text  string             `json:"text"`
}

type ParsedUserInput struct {
	Text    string
	Command *UserCommand
}

func ParseUserInput(input string) (ParsedUserInput, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return ParsedUserInput{Text: input}, nil
	}
	leading := strings.Index(input, trimmed)
	if strings.HasPrefix(trimmed, "//") {
		return ParsedUserInput{Text: input[:leading] + input[leading+1:]}, nil
	}
	if !strings.HasPrefix(trimmed, "/") {
		return ParsedUserInput{Text: input}, nil
	}

	fields := strings.Fields(trimmed)
	command := strings.TrimPrefix(fields[0], "/")
	parsed := &UserCommand{Name: CommandName(command)}
	switch parsed.Name {
	case CommandModel:
		if len(fields) == 3 {
			parsed.Arguments = append(parsed.Arguments, fields[1:]...)
		} else if len(fields) != 1 {
			return ParsedUserInput{}, fmt.Errorf("usage: /models [provider model]")
		}
	case CommandCompact:
		if len(fields) != 1 {
			return ParsedUserInput{}, fmt.Errorf("usage: /compact")
		}
	case CommandCompactFlush:
		if len(fields) != 1 {
			return ParsedUserInput{}, fmt.Errorf("usage: /compact:flush")
		}
	case CommandAgents:
		if len(fields) > 2 {
			return ParsedUserInput{}, fmt.Errorf("usage: /agents [name]")
		}
		if len(fields) == 2 {
			parsed.Arguments = append(parsed.Arguments, fields[1])
		}
	default:
		return ParsedUserInput{}, fmt.Errorf("unknown command %q", fields[0])
	}
	return ParsedUserInput{Command: parsed}, nil
}

func (c CommandContinuation) Validate(command CommandName) error {
	if c.Version != CommandContinuationVersion {
		return fmt.Errorf("unsupported command continuation version %d", c.Version)
	}
	if c.Command != command {
		return fmt.Errorf("continuation command %q does not match %q", c.Command, command)
	}
	if c.Correlation == "" {
		return fmt.Errorf("continuation correlation is required")
	}
	if len(c.State) > 1<<20 {
		return fmt.Errorf("command continuation state exceeds 1 MiB")
	}
	if len(c.State) > 0 && !json.Valid(c.State) {
		return fmt.Errorf("command continuation state must be valid JSON")
	}
	return nil
}

func (c CommandContinuation) Marshal() (json.RawMessage, error) {
	if err := c.Validate(c.Command); err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

func ParseCommandContinuation(data json.RawMessage, command CommandName) (CommandContinuation, error) {
	if len(data) == 0 || len(data) > 1<<20 || !json.Valid(data) {
		return CommandContinuation{}, fmt.Errorf("invalid command continuation JSON")
	}
	var continuation CommandContinuation
	if err := json.Unmarshal(data, &continuation); err != nil {
		return CommandContinuation{}, err
	}
	if err := continuation.Validate(command); err != nil {
		return CommandContinuation{}, err
	}
	return continuation, nil
}

func (r CommandUIResult) Validate() error {
	if r.Cancelled && (r.OptionID != "" || r.Action != "") {
		return fmt.Errorf("selection result cannot contain both an option and cancellation")
	}
	if r.Action != "" {
		return fmt.Errorf("unknown selection action %q", r.Action)
	}
	if !r.Cancelled && r.OptionID == "" {
		return fmt.Errorf("selection result requires an option or cancellation")
	}
	return nil
}
