// Package wire holds the shared hub protocol DTOs: request/response/
// notification frames, event frames, and session summaries. It carries no
// behavior beyond DTO conversion and is shared by the hub and its clients.
package wire

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// RPC method names (client → hub requests).
const (
	MethodPing                = "ping"
	MethodSend                = "send"
	MethodTerminate           = "terminate"
	MethodEventsSubscribe     = "events_subscribe"
	MethodCommandsList        = "commands_list"
	MethodSessionsScopeCycle  = "sessions_scope_cycle"
	MethodSessionsScopeSet    = "sessions_scope_set"
	MethodBackgroundSubagents = "background_subagents"
	MethodPrepareRestore      = "prepare_restore"
	MethodRestoreCommit       = "restore_commit"
	MethodRestoreReject       = "restore_reject"
)

// Notification method names (hub → client, no request id).
const (
	NotifyEvent         = "event"
	NotifyEventGap      = "event_gap"
	NotifySessionStatus = "session_status"
)

type Request struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type Response struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Notification is a hub→client frame with no request id.
type Notification struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// ToolCallFrame mirrors agent.ToolCallEvent with explicit JSON tags.
type ToolCallFrame struct {
	CallID    string              `json:"call_id"`
	Name      string              `json:"name"`
	Arguments string              `json:"arguments"`
	Intent    string              `json:"intent,omitempty"`
	Result    string              `json:"result,omitempty"`
	Error     string              `json:"error,omitempty"`
	State     agent.ToolCallState `json:"state"`
}

// EventFrame is an agent.Event flattened for the wire: pointer fields that
// carry runtime objects are replaced by DTOs — SessionHandoff becomes
// AttachID and *db.ConversationSession becomes a SessionSummary (no
// History/Transcript blobs).
type EventFrame struct {
	Seq             uint64                  `json:"seq"`
	Kind            agent.EventKind         `json:"kind"`
	ActorID         string                  `json:"actor_id"`
	ActorType       agent.ActorType         `json:"actor_type"`
	TurnID          string                  `json:"turn_id,omitempty"`
	GenerationID    string                  `json:"generation_id,omitempty"`
	GenerationState agent.GenerationState   `json:"generation_state,omitempty"`
	ToolCall        *ToolCallFrame          `json:"tool_call,omitempty"`
	Command         *agent.CommandEvent     `json:"command,omitempty"`
	Selection       *agent.SelectionRequest `json:"selection,omitempty"`
	ModelState      *agent.ModelState       `json:"model_state,omitempty"`
	ExecutorState   *agent.ExecutorState    `json:"executor_state,omitempty"`
	AgentState      *agent.AgentState       `json:"agent_state,omitempty"`
	SubagentID      string                  `json:"subagent_id,omitempty"`
	ParentActorID   string                  `json:"parent_actor_id,omitempty"`
	Subagent        *agent.SubagentEvent    `json:"subagent,omitempty"`
	Content         string                  `json:"content,omitempty"`
	Type            agent.EventType         `json:"type"`
	End             bool                    `json:"end"`
	Phase           agent.TurnPhase         `json:"phase,omitempty"`
	Detail          string                  `json:"detail,omitempty"`
	OccurredAt      time.Time               `json:"occurred_at"`
	AttachID        string                  `json:"attach_id,omitempty"`
	Session         *SessionSummary         `json:"session,omitempty"`
}

// SessionSummary is the wire-safe view of a ConversationSession without the
// History/Transcript blobs.
type SessionSummary struct {
	ID        string    `json:"id"`
	Directory string    `json:"directory"`
	Title     string    `json:"title"`
	Preview   string    `json:"preview"`
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

// EventFrameOf snapshots an agent.Event into a wire DTO copy, dropping the
// runtime-only SessionHandoff and *db.ConversationSession fields (the latter
// summarized). The returned frame shares no pointers with the event.
func EventFrameOf(event *agent.Event, attachID string) EventFrame {
	frame := EventFrame{
		Seq:             event.Seq,
		Kind:            event.Kind,
		ActorID:         event.ActorID.String(),
		ActorType:       event.ActorType,
		TurnID:          event.TurnID,
		GenerationID:    event.GenerationID,
		GenerationState: event.GenerationState,
		SubagentID:      event.SubagentID,
		ParentActorID:   event.ParentActorID.String(),
		Content:         event.Content,
		Type:            event.Type,
		End:             event.End,
		Phase:           event.Phase,
		Detail:          event.Detail,
		OccurredAt:      event.OccurredAt,
		AttachID:        attachID,
	}
	if event.ToolCall != nil {
		frame.ToolCall = &ToolCallFrame{
			CallID: event.ToolCall.CallID, Name: event.ToolCall.Name, Arguments: event.ToolCall.Arguments,
			Intent: event.ToolCall.Intent, Result: event.ToolCall.Result, Error: event.ToolCall.Error,
			State: event.ToolCall.State,
		}
	}
	if event.Command != nil {
		command := *event.Command
		frame.Command = &command
	}
	if event.Selection != nil {
		selection := *event.Selection
		selection.Options = append([]agent.SelectionOption(nil), event.Selection.Options...)
		selection.Continuation = append(json.RawMessage(nil), event.Selection.Continuation...)
		frame.Selection = &selection
	}
	if event.ModelState != nil {
		state := *event.ModelState
		frame.ModelState = &state
	}
	if event.ExecutorState != nil {
		state := *event.ExecutorState
		frame.ExecutorState = &state
	}
	if event.AgentState != nil {
		state := *event.AgentState
		frame.AgentState = &state
	}
	if event.Subagent != nil {
		subagent := *event.Subagent
		if event.Subagent.Result != nil {
			result := *event.Subagent.Result
			subagent.Result = &result
		}
		frame.Subagent = &subagent
	}
	if event.Session != nil {
		frame.Session = &SessionSummary{
			ID: event.Session.ID, Directory: event.Session.Directory,
			Title: event.Session.Title, Preview: event.Session.Preview,
			Version: event.Session.Version, UpdatedAt: event.Session.UpdatedAt,
		}
	}
	return frame
}

// EventOf reconstructs the client-side agent.Event from a frame. The hub-side
// runtime pointers (SessionHandoff, ConversationSession) are not rebuilt; the
// TUI handles frames without them.
func EventOf(frame EventFrame) *agent.Event {
	event := &agent.Event{
		Seq:             frame.Seq,
		Kind:            frame.Kind,
		ActorType:       frame.ActorType,
		TurnID:          frame.TurnID,
		GenerationID:    frame.GenerationID,
		GenerationState: frame.GenerationState,
		Command:         frame.Command,
		Selection:       frame.Selection,
		ModelState:      frame.ModelState,
		ExecutorState:   frame.ExecutorState,
		AgentState:      frame.AgentState,
		SubagentID:      frame.SubagentID,
		Subagent:        frame.Subagent,
		Content:         frame.Content,
		Type:            frame.Type,
		End:             frame.End,
		Phase:           frame.Phase,
		Detail:          frame.Detail,
		OccurredAt:      frame.OccurredAt,
	}
	if frame.ToolCall != nil {
		event.ToolCall = &agent.ToolCallEvent{
			CallID: frame.ToolCall.CallID, Name: frame.ToolCall.Name, Arguments: frame.ToolCall.Arguments,
			Intent: frame.ToolCall.Intent, Result: frame.ToolCall.Result, Error: frame.ToolCall.Error,
			State: frame.ToolCall.State,
		}
	}
	if actorID, err := uuid.Parse(frame.ActorID); err == nil {
		event.ActorID = actorID
	}
	if parentID, err := uuid.Parse(frame.ParentActorID); err == nil {
		event.ParentActorID = parentID
	}
	event.AttachID = frame.AttachID
	return event
}

// SendParams carries an agent.Request submitted through the hub. The hub
// mirrors the TUI's submit-time transcript append using the agent's active
// model state, so the client does not send model/provider fields.
type SendParams struct {
	Request agent.Request `json:"request"`
}

// EventsSubscribeParams requests journal replay plus live delivery.
type EventsSubscribeParams struct {
	FromSeq uint64 `json:"from_seq"`
}

// EventsSubscribeResult reports the journal position the subscription starts
// from; OldestSeq is non-zero when from_seq predates the buffered ring (the
// durable transcript snapshot covers the gap).
type EventsSubscribeResult struct {
	AttachSeq uint64 `json:"attach_seq"`
	OldestSeq uint64 `json:"oldest_seq"`
}

// EventGapParams is the payload of the event_gap notification: the hub dropped
// this connection's frames from FromSeq onward (its outbound queue overflowed)
// and OldestSeq is the oldest frame the journal can still replay. Anything
// older than OldestSeq is covered by the durable transcript baseline.
type EventGapParams struct {
	FromSeq   uint64 `json:"from_seq"`
	OldestSeq uint64 `json:"oldest_seq"`
}

// SessionStatus is the payload of the session_status notification emitted on
// hub-side persistence or lease errors.
type SessionStatus struct {
	Error         string `json:"error,omitempty"`
	OwnershipLost bool   `json:"ownership_lost,omitempty"`
}

// ScopeCycleParams steps the hub-side sessions listing view scope.
type ScopeCycleParams struct {
	Delta int `json:"delta"`
}

// ScopeSetParams sets an explicit sessions listing view scope.
type ScopeSetParams struct {
	Scope string `json:"scope"`
}

// ScopeResult reports the effective sessions listing scope after a scope
// RPC.
type ScopeResult struct {
	Scope string `json:"scope"`
}

// BackgroundSubagentsResult reports whether foreground subagents were
// detached into the background.
type BackgroundSubagentsResult struct {
	Active bool `json:"active"`
}

// PrepareRestoreParams names the conversation session to restore.
type PrepareRestoreParams struct {
	ID string `json:"id"`
}

// PrepareRestoreResult carries the pending handoff and the durable baseline
// (session summary + normalized transcript) the client views while deciding.
type PrepareRestoreResult struct {
	AttachID   string              `json:"attach_id"`
	Session    SessionSummary      `json:"session"`
	Transcript transcript.Snapshot `json:"transcript"`
}

// RestoreCommitParams acknowledges a prepared restore handoff.
type RestoreCommitParams struct {
	AttachID string `json:"attach_id"`
}

// RestoreRejectParams refuses a prepared restore handoff.
type RestoreRejectParams struct {
	AttachID string `json:"attach_id"`
	Reason   string `json:"reason,omitempty"`
}
