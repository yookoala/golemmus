package agent

// Compatibility aliases for the transport-neutral event domain extracted to
// pkg/event. The wire envelope and pure-data payload types live there; the
// agent keeps these exported names so every existing consumer and test
// compiles unchanged. Command behavior (parsing, continuations, results)
// stays in this package.

import (
	"github.com/yookoala/golemmus/pkg/event"
)

type Event = event.Event
type EventKind = event.EventKind

const (
	EventKindTurn       = event.EventKindTurn
	EventKindCommand    = event.EventKindCommand
	EventKindSelection  = event.EventKindSelection
	EventKindModelState = event.EventKindModelState
	EventKindSession    = event.EventKindSession
)

type EventType = event.EventType

const (
	EventTypeNeutral          = event.EventTypeNeutral
	EventTypeText             = event.EventTypeText
	EventTypeToolCallRequest  = event.EventTypeToolCallRequest
	EventTypeToolCallResponse = event.EventTypeToolCallResponse
	EventTypeReasoning        = event.EventTypeReasoning
	EventTypeOperation        = event.EventTypeOperation
	EventTypeError            = event.EventTypeError
)

type TurnPhase = event.TurnPhase

const (
	TurnPhaseConnecting          = event.TurnPhaseConnecting
	TurnPhaseStreamingText       = event.TurnPhaseStreamingText
	TurnPhaseStreamingReasoning  = event.TurnPhaseStreamingReasoning
	TurnPhaseStreamingToolCall   = event.TurnPhaseStreamingToolCall
	TurnPhaseExecutingTool       = event.TurnPhaseExecutingTool
	TurnPhaseWaitingForModel     = event.TurnPhaseWaitingForModel
	TurnPhaseNoRecentActivity    = event.TurnPhaseNoRecentActivity
	TurnPhaseCheckingProvider    = event.TurnPhaseCheckingProvider
	TurnPhaseProviderReachable   = event.TurnPhaseProviderReachable
	TurnPhaseProviderUnavailable = event.TurnPhaseProviderUnavailable
	TurnPhaseCompacting          = event.TurnPhaseCompacting
	TurnPhaseCompacted           = event.TurnPhaseCompacted
	TurnPhaseCompleted           = event.TurnPhaseCompleted
	TurnPhaseCanceled            = event.TurnPhaseCanceled
	TurnPhaseFailed              = event.TurnPhaseFailed
)

type ActorType = event.ActorType

const (
	ActorTypeUnknown  = event.ActorTypeUnknown
	ActorTypeUser     = event.ActorTypeUser
	ActorTypeAgent    = event.ActorTypeAgent
	ActorTypeSubAgent = event.ActorTypeSubAgent
)

type GenerationState = event.GenerationState

const (
	GenerationStateStarted    = event.GenerationStateStarted
	GenerationStateSucceeded  = event.GenerationStateSucceeded
	GenerationStateFailed     = event.GenerationStateFailed
	GenerationStateCanceled   = event.GenerationStateCanceled
	GenerationStateIncomplete = event.GenerationStateIncomplete
)

type ToolCallState = event.ToolCallState

const (
	ToolCallStateStarted    = event.ToolCallStateStarted
	ToolCallStateSucceeded  = event.ToolCallStateSucceeded
	ToolCallStateFailed     = event.ToolCallStateFailed
	ToolCallStateCanceled   = event.ToolCallStateCanceled
	ToolCallStateIncomplete = event.ToolCallStateIncomplete
)

type ToolCallEvent = event.ToolCallEvent
type CommandName = event.CommandName
type CommandStatus = event.CommandStatus
type CommandEvent = event.CommandEvent
type ModelState = event.ModelState
type SelectionOption = event.SelectionOption
type SelectionRequest = event.SelectionRequest

const (
	CommandModel    = event.CommandModel
	CommandCompact  = event.CommandCompact
	CommandSessions = event.CommandSessions
)

const (
	CommandStatusAccepted   = event.CommandStatusAccepted
	CommandStatusPending    = event.CommandStatusPending
	CommandStatusRejected   = event.CommandStatusRejected
	CommandStatusSucceeded  = event.CommandStatusSucceeded
	CommandStatusFailed     = event.CommandStatusFailed
	CommandStatusCanceled   = event.CommandStatusCanceled
	CommandStatusSuperseded = event.CommandStatusSuperseded
)
