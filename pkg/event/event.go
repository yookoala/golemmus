// Package event defines the transport-neutral, serializable event envelope an
// agent publishes to its observers, plus the pure-data payload types the
// envelope carries. It is a leaf domain package: it holds wire data only, and
// imports nothing but the standard library, uuid, and pkg/session. No storage
// types, provider configuration, agent pointers, or in-process capabilities
// belong in the wire payload.
//
// Correlation beyond actor/turn/generation is intentionally not defined yet:
// a future routing layer may add session, parent-run, and delegation
// correlation to this envelope. Those fields are deliberately absent here so
// the envelope stays the contract rather than an invented routing schema.
package event

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
)

// EventKind separates the top-level families of published events.
type EventKind string

const (
	EventKindTurn       EventKind = "turn"
	EventKindCommand    EventKind = "command"
	EventKindSelection  EventKind = "selection"
	EventKindModelState EventKind = "model_state"
	EventKindSession    EventKind = "session"
)

// EventType specifies the type of communication from an agent to its caller (user or other agent).
type EventType int

// String implements the Stringer interface for EventType to provide a string representation of the type.
//
// Reference: https://pkg.go.dev/fmt#Stringer
func (c EventType) String() string {
	return c.GoString()
}

// GoString implement GoStringer interface for EventType to provide a string representation of the type.
//
// Reference: https://pkg.go.dev/fmt#GoStringer
func (c EventType) GoString() string {
	switch c {
	case EventTypeText:
		return "EventType(Text)"
	case EventTypeToolCallRequest:
		return "EventType(ToolCallRequest)"
	case EventTypeToolCallResponse:
		return "EventType(ToolCallResponse)"
	case EventTypeReasoning:
		return "EventType(Reasoning)"
	case EventTypeError:
		return "EventType(Error)"
	default:
		return "EventType(Unknown)"
	}
}

const (
	// Just to indicate communication has not been initialized yet.
	// This is useful for debugging and logging in IO Loop.
	EventTypeNeutral EventType = -1

	EventTypeText EventType = iota
	EventTypeToolCallRequest
	EventTypeToolCallResponse
	EventTypeReasoning
	EventTypeOperation
	EventTypeError
)

type TurnPhase string

const (
	TurnPhaseConnecting          TurnPhase = "connecting"
	TurnPhaseStreamingText       TurnPhase = "streaming_text"
	TurnPhaseStreamingReasoning  TurnPhase = "streaming_reasoning"
	TurnPhaseStreamingToolCall   TurnPhase = "streaming_tool_call"
	TurnPhaseExecutingTool       TurnPhase = "executing_tool"
	TurnPhaseWaitingForModel     TurnPhase = "waiting_for_model"
	TurnPhaseNoRecentActivity    TurnPhase = "no_recent_activity"
	TurnPhaseCheckingProvider    TurnPhase = "checking_provider"
	TurnPhaseProviderReachable   TurnPhase = "provider_reachable"
	TurnPhaseProviderUnavailable TurnPhase = "provider_unavailable"
	TurnPhaseCompacting          TurnPhase = "compacting"
	TurnPhaseCompacted           TurnPhase = "compacted"
	TurnPhaseCompleted           TurnPhase = "completed"
	TurnPhaseCanceled            TurnPhase = "canceled"
	TurnPhaseFailed              TurnPhase = "failed"
)

type ActorType int

const (
	ActorTypeUnknown ActorType = iota
	ActorTypeUser
	ActorTypeAgent
	ActorTypeSubAgent
)

// String implements the Stringer interface for EventSource to provide a string representation of the type.
func (s ActorType) String() string {
	switch s {
	case ActorTypeUser:
		return "ActorType(User)"
	case ActorTypeAgent:
		return "ActorType(Agent)"
	case ActorTypeSubAgent:
		return "ActorType(SubAgent)"
	default:
		return "ActorType(Unknown)"
	}
}

// GoString implements the GoStringer interface for EventSource to provide a string representation of the type.
func (s ActorType) GoString() string {
	return s.String()
}

type GenerationState string

const (
	GenerationStateStarted    GenerationState = "started"
	GenerationStateSucceeded  GenerationState = "succeeded"
	GenerationStateFailed     GenerationState = "failed"
	GenerationStateCanceled   GenerationState = "canceled"
	GenerationStateIncomplete GenerationState = "incomplete"
)

type ToolCallState string

const (
	ToolCallStateStarted    ToolCallState = "started"
	ToolCallStateSucceeded  ToolCallState = "succeeded"
	ToolCallStateFailed     ToolCallState = "failed"
	ToolCallStateCanceled   ToolCallState = "canceled"
	ToolCallStateIncomplete ToolCallState = "incomplete"
)

type ToolCallEvent struct {
	CallID    string
	Name      string
	Arguments string
	Intent    string
	Result    string
	Error     string
	State     ToolCallState
}

type CommandName string

const (
	CommandModel    CommandName = "model"
	CommandCompact  CommandName = "compact"
	CommandSessions CommandName = "sessions"
)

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

type ModelState struct {
	ProviderKey  string `json:"provider_key"`
	ProviderName string `json:"provider_name"`
	ModelID      string `json:"model_id"`
}

// Event is the serializable envelope delivered from an agent to its observers.
// Attribution (ActorID, ActorType), operation correlation (TurnID,
// GenerationID), and Sequence are stamped by the publishing runtime, not by
// payload producers. Sequence is assigned by the dispatching hub from one
// hub-wide counter shared by all streams, so every stream sees monotonic,
// gapless order and can detect gaps in what it received.
//
// SessionHandoff is not wire data: it is an opaque in-process capability
// (currently the agent's session-restore handoff credential) carried only for
// local consumers that can act on it. It never serializes. A restore handoff
// and its lease credential remain internal capabilities; the public session
// information travels in the Session field as a defensive copy.
type Event struct {
	Kind            EventKind
	ActorID         uuid.UUID
	ActorType       ActorType
	TurnID          string
	GenerationID    string
	Sequence        uint64
	GenerationState GenerationState
	ToolCall        *ToolCallEvent
	Command         *CommandEvent
	Selection       *SelectionRequest
	ModelState      *ModelState
	Session         *session.Session
	SessionHandoff  any `json:"-"`

	Content    string
	Type       EventType
	End        bool
	Phase      TurnPhase
	Detail     string
	OccurredAt time.Time
}

// Clone returns a delivery copy of the envelope. The envelope value and every
// mutable payload pointer (ToolCall, Command, Selection with its options and
// continuation bytes, ModelState, and the Session aggregate with its history
// and transcript bytes) are copied, so one subscriber editing its copy cannot
// change another subscriber's event or the producer's original.
//
// The opaque SessionHandoff capability is deliberately shared, not copied: it
// is an in-process credential whose pointer identity local consumers rely on,
// not payload data.
func (e *Event) Clone() *Event {
	if e == nil {
		return nil
	}
	copied := *e
	if e.ToolCall != nil {
		toolCall := *e.ToolCall
		copied.ToolCall = &toolCall
	}
	if e.Command != nil {
		command := *e.Command
		copied.Command = &command
	}
	if e.Selection != nil {
		selection := *e.Selection
		if e.Selection.Options != nil {
			selection.Options = append([]SelectionOption(nil), e.Selection.Options...)
		}
		if e.Selection.Continuation != nil {
			selection.Continuation = append(json.RawMessage(nil), e.Selection.Continuation...)
		}
		copied.Selection = &selection
	}
	if e.ModelState != nil {
		modelState := *e.ModelState
		copied.ModelState = &modelState
	}
	if e.Session != nil {
		value := e.Session.Clone()
		copied.Session = &value
	}
	return &copied
}
