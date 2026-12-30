// Package wire holds the shared hub protocol DTOs: request/response/
// notification frames, event frames, and session summaries. It carries no
// behavior beyond DTO conversion and is shared by the hub and its clients.
package wire

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/mcp"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// ProtocolVersion is the hub wire protocol version spoken by this binary.
// MinHubProtocolVersion is the oldest hub protocol version a client accepts.
const (
	ProtocolVersion       = 1
	MinHubProtocolVersion = 1
)

// RPC method names (client → hub requests).
const (
	MethodPing                    = "ping"
	MethodSend                    = "send"
	MethodTerminate               = "terminate"
	MethodPause                   = "pause"
	MethodUnpause                 = "unpause"
	MethodEventsSubscribe         = "events_subscribe"
	MethodCommandsList            = "commands_list"
	MethodBackgroundSubagents     = "background_subagents"
	MethodRestoreCommit           = "restore_commit"
	MethodRestoreReject           = "restore_reject"
	MethodTranscriptTail          = "transcript_tail"
	MethodAuth                    = "auth"
	MethodShutdown                = "shutdown"
	MethodPromptHistoryList       = "prompt_history_list"
	MethodPromptHistoryRecord     = "prompt_history_record"
	MethodSettingsGet             = "settings_get"
	MethodSettingsSet             = "settings_set"
	MethodSessionsNewestAvailable = "sessions_newest_available"
	MethodSessionsList            = "sessions_list"
	MethodSessionsDirectories     = "sessions_directories"
	MethodSessionsCreate          = "sessions_create"
	MethodSessionsAttach          = "sessions_attach"
	MethodSessionsTakeover        = "sessions_takeover"
	MethodSessionsView            = "sessions_view"
	MethodSessionsDetach          = "sessions_detach"
	MethodSessionsDelete          = "sessions_delete"
	MethodSessionsRename          = "sessions_rename"
	MethodSessionsExport          = "sessions_export"
	MethodSessionsImport          = "sessions_import"
	MethodExecutorsList           = "executors_list"
	MethodExecutorsConnect        = "executors_connect"
	MethodExecutorsCreate         = "executors_create"
	MethodExecutorsDelete         = "executors_delete"
	MethodExecutorsDirs           = "executors_dirs"
	MethodExecutorsHints          = "executors_hints"
	MethodExecutorSwitch          = "executor_switch"
	MethodSandboxProfileCreate    = "sandbox_profile_create"
	MethodSandboxProfileDelete    = "sandbox_profile_delete"
	MethodSandboxLocalPaths       = "sandbox_local_paths"
	MethodSandboxValidatePath     = "sandbox_validate_path"
	MethodSandboxStart            = "sandbox_start"
	MethodSandboxCancel           = "sandbox_cancel"
	MethodSubagentsState          = "subagents_state"
	MethodSubagentInspect         = "subagent_inspect"
	MethodTerminateSubagent       = "terminate_subagent"
	MethodBackgroundSubagent      = "background_subagent"
	MethodBashJobsState           = "bash_jobs_state"
	MethodBashJobInspect          = "bash_job_inspect"
	MethodBashJobTerminate        = "bash_job_terminate"
	MethodBackgroundBash          = "background_bash"
	MethodRewindTimeline          = "rewind_timeline"
	MethodRewindPreview           = "rewind_preview"
	MethodRewindExecute           = "rewind_execute"
	MethodContextUsage            = "context_usage"
	MethodModelInfo               = "model_info"
	MethodSessionSkills           = "session_skills"
	MethodSessionTools            = "session_tools"
	MethodQueueList               = "queue_list"
	MethodQueueAdd                = "queue_add"
	MethodQueueEdit               = "queue_edit"
	MethodQueueRemove             = "queue_remove"
	MethodQueueReorder            = "queue_reorder"
	MethodQueueSetPaused          = "queue_set_paused"
	MethodQueueSend               = "queue_send"
	MethodHubDirs                 = "hub_dirs"
	MethodHubRecentDirs           = "hub_recent_dirs"
	MethodHubMkdir                = "hub_mkdir"
	MethodPairRequest             = "pair_request"
	MethodPairCreate              = "pair_create"
	MethodPairListPending         = "pair_list_pending"
	MethodPairApprove             = "pair_approve"
	MethodPairDeny                = "pair_deny"
	MethodDevicesList             = "devices_list"
	MethodDevicesRevoke           = "devices_revoke"
	MethodMCPList                 = "mcp.list"
	MethodMCPReconnect            = "mcp.reconnect"
)

// Notification method names (hub → client, no request id).
const (
	NotifyEvent           = "event"
	NotifyEventGap        = "event_gap"
	NotifySessionStatus   = "session_status"
	NotifySessionState    = "session_state"
	NotifySessionPresence = "session_presence"
	NotifyTranscriptReset = "transcript_reset"
	NotifyQueueUpdate     = "queue_update"
	NotifyQueueNotice     = "queue_notice"
	NotifyQueuePrompt     = "queue_prompt"
	NotifyPairChallenge   = "pair_challenge"
	NotifyPairRequest     = "pair_request"
	NotifyPairResolved    = "pair_resolved"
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
	CallID       string                 `json:"call_id"`
	Name         string                 `json:"name"`
	Arguments    string                 `json:"arguments"`
	Intent       string                 `json:"intent,omitempty"`
	Result       string                 `json:"result,omitempty"`
	Error        string                 `json:"error,omitempty"`
	State        agent.ToolCallState    `json:"state"`
	BashJobID    string                 `json:"bash_job_id,omitempty"`
	BashState    string                 `json:"bash_state,omitempty"`
	BashExitCode *int                   `json:"bash_exit_code,omitempty"`
	OutputChunks []agent.BashEventChunk `json:"output_chunks,omitempty"`
	Display      *tool.DisplayData      `json:"display,omitempty"`
}

// EventFrame is an agent.Event flattened for the wire.
type EventFrame struct {
	Seq             uint64                    `json:"seq"`
	Kind            agent.EventKind           `json:"kind"`
	ActorID         string                    `json:"actor_id"`
	ActorType       agent.ActorType           `json:"actor_type"`
	AuthorID        string                    `json:"author_id,omitempty"`
	AuthorName      string                    `json:"author_name,omitempty"`
	TurnID          string                    `json:"turn_id,omitempty"`
	GenerationID    string                    `json:"generation_id,omitempty"`
	GenerationState agent.GenerationState     `json:"generation_state,omitempty"`
	ToolCall        *ToolCallFrame            `json:"tool_call,omitempty"`
	Command         *agent.CommandEvent       `json:"command,omitempty"`
	Selection       *agent.SelectionRequest   `json:"selection,omitempty"`
	ModelState      *agent.ModelState         `json:"model_state,omitempty"`
	ExecutorState   *agent.ExecutorState      `json:"executor_state,omitempty"`
	SandboxStatus   *agent.SandboxStatusEvent `json:"sandbox_status,omitempty"`
	AgentState      *agent.AgentState         `json:"agent_state,omitempty"`
	SubagentID      string                    `json:"subagent_id,omitempty"`
	ParentActorID   string                    `json:"parent_actor_id,omitempty"`
	Subagent        *agent.SubagentEvent      `json:"subagent,omitempty"`
	Bash            *agent.BashEvent          `json:"bash,omitempty"`
	PauseStatus     *agent.PauseStatus        `json:"pause_status,omitempty"`
	SpeedStats      *agent.SpeedStats         `json:"speed_stats,omitempty"`
	Content         string                    `json:"content,omitempty"`
	Type            agent.EventType           `json:"type"`
	End             bool                      `json:"end"`
	Phase           agent.TurnPhase           `json:"phase,omitempty"`
	Detail          string                    `json:"detail,omitempty"`
	OccurredAt      time.Time                 `json:"occurred_at"`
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
	Unread    bool      `json:"unread,omitempty"`
}

// EventFrameOf snapshots an agent.Event into a wire DTO copy. The returned
// frame shares no pointers with the event.
func EventFrameOf(event *agent.Event) EventFrame {
	frame := EventFrame{
		Seq:             event.Seq,
		Kind:            event.Kind,
		ActorID:         event.ActorID.String(),
		ActorType:       event.ActorType,
		AuthorID:        event.AuthorID,
		AuthorName:      event.AuthorName,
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
	}
	if event.ToolCall != nil {
		tc := &ToolCallFrame{
			CallID: event.ToolCall.CallID, Name: event.ToolCall.Name, Arguments: event.ToolCall.Arguments,
			Intent: event.ToolCall.Intent, Result: event.ToolCall.Result, Error: event.ToolCall.Error,
			State: event.ToolCall.State, BashJobID: event.ToolCall.BashJobID, BashState: event.ToolCall.BashState,
		}
		if event.ToolCall.BashExitCode != nil {
			code := *event.ToolCall.BashExitCode
			tc.BashExitCode = &code
		}
		if len(event.ToolCall.OutputChunks) > 0 {
			tc.OutputChunks = append([]agent.BashEventChunk(nil), event.ToolCall.OutputChunks...)
		}
		if event.ToolCall.Display != nil {
			tc.Display = tool.CloneDisplayData(event.ToolCall.Display)
		}
		frame.ToolCall = tc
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
	if event.SandboxStatus != nil {
		status := *event.SandboxStatus
		frame.SandboxStatus = &status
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
	if event.Bash != nil {
		bash := *event.Bash
		if event.Bash.ExitCode != nil {
			code := *event.Bash.ExitCode
			bash.ExitCode = &code
		}
		if event.Bash.FinishedAt != nil {
			ft := *event.Bash.FinishedAt
			bash.FinishedAt = &ft
		}
		if len(event.Bash.Chunks) > 0 {
			bash.Chunks = append([]agent.BashEventChunk(nil), event.Bash.Chunks...)
		}
		frame.Bash = &bash
	}
	if event.PauseStatus != nil {
		ps := event.PauseStatus.Clone()
		frame.PauseStatus = &ps
	}
	if event.SpeedStats != nil {
		frame.SpeedStats = event.SpeedStats.Clone()
	}
	return frame
}

// EventOf reconstructs the client-side agent.Event from a frame.
func EventOf(frame EventFrame) *agent.Event {
	event := &agent.Event{
		Seq:             frame.Seq,
		Kind:            frame.Kind,
		ActorType:       frame.ActorType,
		AuthorID:        frame.AuthorID,
		AuthorName:      frame.AuthorName,
		TurnID:          frame.TurnID,
		GenerationID:    frame.GenerationID,
		GenerationState: frame.GenerationState,
		Command:         frame.Command,
		Selection:       frame.Selection,
		ModelState:      frame.ModelState,
		ExecutorState:   frame.ExecutorState,
		SandboxStatus:   frame.SandboxStatus,
		AgentState:      frame.AgentState,
		SubagentID:      frame.SubagentID,
		Subagent:        frame.Subagent,
		Bash:            frame.Bash,
		PauseStatus:     frame.PauseStatus,
		SpeedStats:      frame.SpeedStats.Clone(),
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
			State: frame.ToolCall.State, BashJobID: frame.ToolCall.BashJobID, BashState: frame.ToolCall.BashState,
			BashExitCode: frame.ToolCall.BashExitCode, OutputChunks: frame.ToolCall.OutputChunks,
			Display: tool.CloneDisplayData(frame.ToolCall.Display),
		}
	}
	if actorID, err := uuid.Parse(frame.ActorID); err == nil {
		event.ActorID = actorID
	}
	if parentID, err := uuid.Parse(frame.ParentActorID); err == nil {
		event.ParentActorID = parentID
	}
	return event
}

// SendParams carries an agent.Request submitted through the hub. The hub
// mirrors the TUI's submit-time transcript append using the agent's active
// model state, so the client does not send model/provider fields.
type SendParams struct {
	Request agent.Request `json:"request"`
}

// SendResult reports the outcome of a send RPC. When Queued is true, a
// concurrent turn was already active and the prompt was diverted into the
// instruction queue instead of starting a new turn immediately.
type SendResult struct {
	Accepted bool   `json:"accepted"`
	Queued   bool   `json:"queued,omitempty"`
	TurnID   string `json:"turn_id,omitempty"`
}

// EventsSubscribeParams requests journal replay plus live delivery. An absent
// SessionID subscribes the connection's attached runtime; an explicit one
// re-points the connection at that session's runtime before subscribing.
type EventsSubscribeParams struct {
	FromSeq   uint64 `json:"from_seq"`
	SessionID string `json:"session_id,omitempty"`
}

// EventsSubscribeResult reports the journal position the subscription starts
// from; OldestSeq is non-zero when from_seq predates the buffered ring (the
// durable transcript snapshot covers the gap). ActiveTurnID, SandboxInitiating,
// and SandboxInitID carry the journal's atomic snapshot so the client can
// reconcile live state when an eviction gap (OldestSeq > FromSeq) occurs.
type EventsSubscribeResult struct {
	AttachSeq         uint64 `json:"attach_seq"`
	OldestSeq         uint64 `json:"oldest_seq"`
	ActiveTurnID      string `json:"active_turn_id,omitempty"`
	SandboxInitiating bool   `json:"sandbox_initiating,omitempty"`
	SandboxInitID     string `json:"sandbox_init_id,omitempty"`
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
	// Title carries the hub-generated session title when the row's title
	// changes after the connection attached (pkg/hub summarizer.go), so live
	// clients keep their display in sync without re-listing sessions.
	Title         string   `json:"title,omitempty"`
	PauseState    string   `json:"pause_state,omitempty"`
	PauseBlockers []string `json:"pause_blockers,omitempty"`
}

// BackgroundSubagentsResult reports whether foreground subagents were
// detached into the background.
type BackgroundSubagentsResult struct {
	Active bool `json:"active"`
}

// Window is a transcript page: items in canonical snapshot order, plus
// exactly the turns and generations those items reference. It rebuilds into
// a valid transcript.Snapshot on its own (see SnapshotFromWindow), so a
// client can seed a conversation view from a window without ever receiving
// the full record.
type Window struct {
	Items       []transcript.Item       `json:"items"`
	Turns       []transcript.Turn       `json:"turns"`
	Generations []transcript.Generation `json:"generations"`
}

// SnapshotFromWindow rebuilds the window into a standalone transcript
// snapshot; window+context passes transcript.Snapshot validation because the
// window carries every turn and generation its items reference.
func SnapshotFromWindow(window Window) transcript.Snapshot {
	return transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       window.Turns,
		Generations: window.Generations,
		Items:       window.Items,
	}
}

// PrepareRestoreResult carries the pending handoff and the durable baseline
// the client views while deciding: the tail window of the normalized
// transcript (DefaultTailLimit items, never the full blob), the total item
// count behind it, and the journal sequence the baseline is current at.
type PrepareRestoreResult struct {
	AttachID   string         `json:"attach_id"`
	Session    SessionSummary `json:"session"`
	Window     Window         `json:"window"`
	TotalItems int            `json:"total_items"`
	AttachSeq  uint64         `json:"attach_seq"`
}

// TranscriptTailParams requests one page of the hub conversation transcript.
// Limit 0 asks for the default page size; BeforeItemID fetches the page
// ending just before that item (walking older). SessionID, when set, must
// name the hub's current conversation.
type TranscriptTailParams struct {
	SessionID    string `json:"session_id,omitempty"`
	Limit        int    `json:"limit"`
	BeforeItemID string `json:"before_item_id,omitempty"`
}

// TranscriptTailResult reports one transcript window: OldestItemID is the
// cursor for the next older page (empty when the window reaches the head of
// the transcript), HasMore says whether older items exist, and TotalItems is
// the size of the full record the window was cut from.
type TranscriptTailResult struct {
	Window       Window `json:"window"`
	OldestItemID string `json:"oldest_item_id,omitempty"`
	HasMore      bool   `json:"has_more"`
	TotalItems   int    `json:"total_items"`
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

// Principal identifies the authenticated user and client connection on a hub.
type Principal struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	ClientKind  string `json:"client_kind,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
}

// SessionParticipant describes one client currently attached to a session.
type SessionParticipant struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	ClientID    string `json:"client_id"`
	ClientKind  string `json:"client_kind,omitempty"`
	Role        string `json:"role"`
}

// SessionPresenceParams is the payload of the session_presence notification
// emitted whenever the set of clients attached to a session or their roles
// changes.
type SessionPresenceParams struct {
	SessionID    string               `json:"session_id"`
	Participants []SessionParticipant `json:"participants"`
}

// AuthParams is the token (and optional client identity) carried by the
// mandatory first frame of every hub daemon connection.
type AuthParams struct {
	Token       string `json:"token,omitempty"`
	PairCode    string `json:"pair_code,omitempty"`
	DeviceName  string `json:"device_name,omitempty"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	ClientKind  string `json:"client_kind,omitempty"`
}

// AuthResult reports a successful authentication.
type AuthResult struct {
	OK              bool       `json:"ok"`
	ProtocolVersion int        `json:"protocol_version,omitempty"`
	User            *Principal `json:"user,omitempty"`
	DeviceToken     string     `json:"device_token,omitempty"`
	DeviceID        string     `json:"device_id,omitempty"`
}

// PromptRecord mirrors one db.PromptHistory row across the wire.
type PromptRecord struct {
	ID        uint      `json:"id"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// PromptHistoryRecordParams carries the submitted prompt text for
// prompt_history_record.
type PromptHistoryRecordParams struct {
	Content string `json:"content"`
}

// SettingsSetParams carries one TUI setting write for settings_set.
type SettingsSetParams struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// SettingsResult carries the full TUI settings map for settings_get.
type SettingsResult struct {
	Settings map[string]string `json:"settings"`
}

// NewestAvailableParams scopes the sessions_newest_available lookup to one
// conversation session directory.
type NewestAvailableParams struct {
	Directory string `json:"directory,omitempty"`
}

// NewestAvailableResult reports the newest conversation session the hub can
// take for a resume. Available=false means no row qualifies (every candidate
// is leased live or none exist); the lookup itself is not an error.
type NewestAvailableResult struct {
	Session   SessionSummary `json:"session"`
	Available bool           `json:"available"`
}

// AttachParams are the session-scoped agent configuration a client asks the
// hub to build one runtime with. They apply only when the hub constructs that
// runtime's agent; an already live runtime keeps its own.
type AttachParams struct {
	SystemPrompt string `json:"system_prompt,omitempty"`
	AgentProfile string `json:"agent_profile,omitempty"`
}

// HubDirsParams asks the hub to list subdirectories on the hub host's
// filesystem. Empty Path defaults to the hub user's $HOME.
type HubDirsParams struct {
	Path       string `json:"path,omitempty"`
	ShowHidden bool   `json:"show_hidden,omitempty"`
}

// HubDirEntry describes one subdirectory returned by hub_dirs.
type HubDirEntry struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Hidden bool   `json:"hidden,omitempty"`
}

// HubDirsResult is the hub_dirs listing for Path. Parent is empty at root "/".
type HubDirsResult struct {
	Path    string        `json:"path"`
	Parent  string        `json:"parent,omitempty"`
	Home    string        `json:"home,omitempty"`
	Entries []HubDirEntry `json:"entries"`
}

// HubRecentDir describes a working directory suggested from existing/previous
// hub sessions.
type HubRecentDir struct {
	Path         string    `json:"path"`
	SessionCount int       `json:"session_count"`
	ActiveCount  int       `json:"active_count,omitempty"`
	RunningCount int       `json:"running_count,omitempty"`
	LastUsedAt   time.Time `json:"last_used_at"`
	LatestTitle  string    `json:"latest_title,omitempty"`
}

// HubRecentDirsResult is returned by hub_recent_dirs.
type HubRecentDirsResult struct {
	Home        string         `json:"home,omitempty"`
	Directories []HubRecentDir `json:"directories"`
}

// HubMkdirParams asks the hub to create a single child directory inside Parent.
type HubMkdirParams struct {
	Parent string `json:"parent,omitempty"`
	Name   string `json:"name"`
}

// HubMkdirResult returns the canonical path of the newly created directory.
type HubMkdirResult struct {
	Path string `json:"path"`
}

// SessionsListParams scopes sessions_list: a Directory limits the listing to
// that conversation session directory, and the empty scope lists every
// directory the hub holds rows in.
type SessionsListParams struct {
	Directory string `json:"directory,omitempty"`
}

// Public session lifecycle states reported on the wire in SessionRuntimeInfo
// and SessionStateParams. Internal hub substates (restoring, warm cooldown,
// closing/closed) are never exposed on the wire.
const (
	SessionStateRunning  = "running"
	SessionStateAttached = "attached"
	SessionStateIdle     = "idle"
)

// SessionRuntimeInfo is one conversation row plus the hub-side state of the
// runtime driving it: State is "running" (active turn, subagent, or sandbox
// startup), "attached" (controller attached with no active work), or "idle"
// (no active work and no controller, whether evicted or warm in cooldown/viewed).
// Live is true for "running" and "attached", and false for "idle". Row blobs
// (history, transcript) stay hub-side.
type SessionRuntimeInfo struct {
	SessionSummary
	Live         bool                 `json:"live"`
	State        string               `json:"state"`
	Participants []SessionParticipant `json:"participants,omitempty"`
}

// SessionsCreateParams requests a new conversation session bound to
// Directory (or the hub's default work directory when empty) with the given
// session-scoped AttachParams.
type SessionsCreateParams struct {
	Directory string `json:"directory,omitempty"`
	AttachParams
}

// SessionsAttachParams names the conversation session to attach as controller
// and, for a closed row, the agent configuration its runtime is built with.
// AttachParams apply only when the hub constructs that runtime.
type SessionsAttachParams struct {
	SessionID string `json:"session_id"`
	AttachParams
}

// SessionsTakeoverParams names the conversation session to claim as controller
// (demoting any existing controller to viewer) and, for a closed row, the
// agent configuration its runtime is built with.
type SessionsTakeoverParams struct {
	SessionID string `json:"session_id"`
	AttachParams
}

// SessionsSessionParams names the session a view, detach, or delete call targets.
type SessionsSessionParams struct {
	SessionID string `json:"session_id"`
}

// SessionsAttachResult is one attach outcome. A live join carries the role,
// the journal cursor to subscribe from, and the journal's oldest replayable
// sequence; a cold (closed-row) attach additionally carries the pending
// restore handoff in the PrepareRestoreResult shape — the client completes it
// through restore_commit/restore_reject before the runtime turns live.
type SessionsAttachResult struct {
	SessionID         string          `json:"session_id"`
	Role              string          `json:"role"`
	AttachSeq         uint64          `json:"attach_seq"`
	OldestSeq         uint64          `json:"oldest_seq,omitempty"`
	AttachID          string          `json:"attach_id,omitempty"`
	Session           *SessionSummary `json:"session,omitempty"`
	Window            *Window         `json:"window,omitempty"`
	TotalItems        int             `json:"total_items,omitempty"`
	PauseState        string          `json:"pause_state,omitempty"`
	PauseBlockers     []string        `json:"pause_blockers,omitempty"`
	ActiveTurnID      string            `json:"active_turn_id,omitempty"`
	SandboxInitiating bool                 `json:"sandbox_initiating,omitempty"`
	SandboxInitID     string               `json:"sandbox_init_id,omitempty"`
	SpeedStats        *agent.SpeedStats    `json:"speed_stats,omitempty"`
	Participants      []SessionParticipant `json:"participants,omitempty"`
}

// SessionStateParams is the payload of the session_state notification the hub
// emits when a session's public state ("running", "attached", or "idle")
// changes or a connection's role on it changes.
type SessionStateParams struct {
	SessionID string `json:"session_id"`
	Role      string `json:"role,omitempty"`
	State     string `json:"state"`
	Unread    bool   `json:"unread,omitempty"`
}

// Executor RPC DTOs (Phase 5). The hub owns remote executor profiles, the
// daemon-side SSH bootstrap, the registry of live executor connections, and
// the per-session remote credentials; the executor connection RPCs
// (executors_list/connect/create/delete/dirs/hints) work on hub-global
// resources, while executor_switch is controller-only on the target runtime.

// ExecutorSummary is one executor the hub currently holds connected. Ready is
// true once the executor has an attached remote session and can be switched
// onto a runtime.
type ExecutorSummary struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	IsRemote bool   `json:"is_remote"`
	Host     string `json:"host,omitempty"`
	User     string `json:"user,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	OS       string `json:"os,omitempty"`
	Arch     string `json:"arch,omitempty"`
	WorkDir  string `json:"work_dir,omitempty"`
	Ready    bool   `json:"ready"`
}

// ExecutorProfileInfo is one saved remote executor profile.
type ExecutorProfileInfo struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Host        string `json:"host"`
	User        string `json:"user,omitempty"`
	KeyFile     string `json:"key_file,omitempty"`
	Nickname    string `json:"nickname,omitempty"`
	LastWorkDir string `json:"last_work_dir,omitempty"`
}

// ExecutorHostHint is one host entry discovered from the daemon-side SSH
// config, offered as autocomplete during executor setup.
type ExecutorHostHint struct {
	Alias        string `json:"alias,omitempty"`
	HostName     string `json:"host_name,omitempty"`
	User         string `json:"user,omitempty"`
	IdentityFile string `json:"identity_file,omitempty"`
}

// SandboxProfileInfo is one saved Light Sandbox (Podman) executor profile.
type SandboxProfileInfo struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Label             string `json:"label"`
	SourceType        string `json:"source_type"`
	ImageRef          string `json:"image_ref,omitempty"`
	ContainerfilePath string `json:"containerfile_path,omitempty"`
}

// SandboxMountDTO is one 1:1 host path mount for a Light Sandbox session.
type SandboxMountDTO struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// SandboxSessionStateInfo is the persisted Light Sandbox configuration for the
// target session runtime.
type SandboxSessionStateInfo struct {
	ProfileID string            `json:"profile_id"`
	WorkDir   string            `json:"work_dir"`
	Mounts    []SandboxMountDTO `json:"mounts,omitempty"`
}

// ExecutorsListResult is the hub's executor overview: connected executors,
// saved remote profiles, host hints, Light Sandbox profiles, and the attached
// session's saved Light Sandbox state (if any).
type ExecutorsListResult struct {
	AllowLocal      bool                     `json:"allow_local"`
	Executors       []ExecutorSummary        `json:"executors"`
	Profiles        []ExecutorProfileInfo    `json:"profiles"`
	Hints           []ExecutorHostHint       `json:"host_hints,omitempty"`
	SandboxProfiles []SandboxProfileInfo     `json:"sandbox_profiles,omitempty"`
	SessionSandbox  *SandboxSessionStateInfo `json:"session_sandbox,omitempty"`
}

// ExecutorsConnectParams names the saved profile to dial. SessionID names the
// runtime the remote credential is keyed for; empty follows the connection's
// attached runtime.
type ExecutorsConnectParams struct {
	ProfileID string `json:"profile_id"`
	SessionID string `json:"session_id,omitempty"`
}

// ExecutorsCreateParams carries the setup form: an existing profile or a new
// host specification, the chosen remote work directory, and whether a missing
// directory is created first. SessionID keys the generated credential like
// executors_connect does.
type ExecutorsCreateParams struct {
	ProfileID       string `json:"profile_id,omitempty"`
	Host            string `json:"host,omitempty"`
	User            string `json:"user,omitempty"`
	KeyFile         string `json:"key_file,omitempty"`
	Nickname        string `json:"nickname,omitempty"`
	WorkDir         string `json:"work_dir"`
	CreateIfMissing bool   `json:"create_if_missing,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
}

// ExecutorsOpResult is the outcome of executors_connect and executors_create.
// NeedsWorkDir reports that no remote session credential exists yet for this
// (profile, session) pair: the client continues through the work-directory
// step and executors_create.
type ExecutorsOpResult struct {
	Executor     ExecutorSummary `json:"executor"`
	NeedsWorkDir bool            `json:"needs_work_dir,omitempty"`
}

// ExecutorsDeleteParams names the profile to delete; deleting a profile also
// closes its registry connection.
type ExecutorsDeleteParams struct {
	ProfileID string `json:"profile_id"`
}

// ExecutorsDirsParams browses one remote filesystem: an already-connected
// executor id, or an ad-hoc host specification dialed just for the query,
// plus the directory prefix.
type ExecutorsDirsParams struct {
	ExecutorID string `json:"executor_id,omitempty"`
	Host       string `json:"host,omitempty"`
	User       string `json:"user,omitempty"`
	KeyFile    string `json:"key_file,omitempty"`
	Nickname   string `json:"nickname,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
}

// ExecutorsDirsResult is one remote directory listing: the child directories
// of Prefix and whether Prefix itself exists.
type ExecutorsDirsResult struct {
	Directories []string `json:"directories"`
	ExactExists bool     `json:"exact_exists"`
}

// ExecutorsHintsParams filters the daemon-side SSH config autocomplete.
type ExecutorsHintsParams struct {
	Query string `json:"query,omitempty"`
}

// ExecutorsHintsResult carries the filtered host entries.
type ExecutorsHintsResult struct {
	Hints []ExecutorHostHint `json:"hints"`
}

// ExecutorSwitchParams names the executor to bind onto the target runtime: a
// connected executor id, or "local" (or empty) for the local fallback.
// SessionID names the target runtime; empty follows the connection.
type ExecutorSwitchParams struct {
	ExecutorID string `json:"executor_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
}

// ExecutorSwitchResult is the target runtime's executor state after the
// switch.
type ExecutorSwitchResult struct {
	State agent.ExecutorState `json:"state"`
}

// SandboxProfileCreateParams creates a new Light Sandbox profile on the hub.
type SandboxProfileCreateParams struct {
	Name              string `json:"name"`
	SourceType        string `json:"source_type"`
	ImageRef          string `json:"image_ref,omitempty"`
	ContainerfilePath string `json:"containerfile_path,omitempty"`
}

// SandboxProfileDeleteParams deletes one Light Sandbox profile on the hub.
type SandboxProfileDeleteParams struct {
	ProfileID string `json:"profile_id"`
}

// SandboxLocalPathsParams requests hub-host filesystem path autocomplete.
type SandboxLocalPathsParams struct {
	Prefix   string `json:"prefix,omitempty"`
	DirsOnly bool   `json:"dirs_only,omitempty"`
}

// SandboxLocalPathsResult reports matching hub-host paths for a prefix.
type SandboxLocalPathsResult struct {
	Suggestions []string `json:"suggestions"`
	ExactExists bool     `json:"exact_exists"`
	IsDir       bool     `json:"is_dir"`
}

// SandboxValidatePathParams validates a raw hub-host path (expanding ~/$HOME).
type SandboxValidatePathParams struct {
	RawPath  string `json:"raw_path"`
	DirsOnly bool   `json:"dirs_only,omitempty"`
}

// SandboxValidatePathResult carries the resolved absolute hub-host path.
type SandboxValidatePathResult struct {
	ResolvedPath string `json:"resolved_path"`
}

// SandboxStartParams initiates a Light Sandbox container on the target runtime.
type SandboxStartParams struct {
	ProfileID string            `json:"profile_id"`
	WorkDir   string            `json:"work_dir"`
	Mounts    []SandboxMountDTO `json:"mounts,omitempty"`
	SessionID string            `json:"session_id,omitempty"`
}

// SandboxStartResult reports the initiation ID tracking live SandboxStatus
// events emitted onto the runtime's event stream.
type SandboxStartResult struct {
	InitID string `json:"init_id"`
}

// SandboxCancelParams cancels an in-flight sandbox_start on the target runtime.
type SandboxCancelParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// SubagentsStateParams names the conversation session whose subagent tree to
// report; empty follows the connection's attached runtime.
type SubagentsStateParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// SubagentSummary is one child agent (or deeper descendant) of a runtime's
// agent, shaped like the lifecycle events the same child emits on the parent
// bus: a viewer that attaches mid-turn seeds its subagent tabs from it.
type SubagentSummary struct {
	ID             string               `json:"id"`
	ParentID       string               `json:"parent_id,omitempty"`
	Description    string               `json:"description,omitempty"`
	ProviderName   string               `json:"provider_name,omitempty"`
	ModelLabel     string               `json:"model_label,omitempty"`
	State          string               `json:"state"`
	ExecutorID     string               `json:"executor_id,omitempty"`
	ElapsedSeconds float64              `json:"elapsed_seconds"`
	Background     bool                 `json:"background,omitempty"`
	Setup          *agent.SubagentSetup `json:"setup,omitempty"`
}

// SubagentsStateResult is the bounded depth-first snapshot of one runtime's
// subagent tree.
type SubagentsStateResult struct {
	Subagents []SubagentSummary `json:"subagents"`
}

// SubagentInspectParams requests one page of one subagent's transcript: the
// hub accumulates a transcript per stamped SubagentID, and the page rules
// (default/bounded limit, before_item_id cursor walking older) are exactly
// transcript_tail's.
type SubagentInspectParams struct {
	SubagentID   string `json:"subagent_id"`
	Limit        int    `json:"limit"`
	BeforeItemID string `json:"before_item_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
}

// SubagentInspectResult is one windowed page of a subagent transcript, with
// the same cursor semantics TranscriptTailResult reports.
type SubagentInspectResult struct {
	SubagentID   string `json:"subagent_id"`
	Window       Window `json:"window"`
	OldestItemID string `json:"oldest_item_id,omitempty"`
	HasMore      bool   `json:"has_more"`
	TotalItems   int    `json:"total_items"`
}

// TerminateSubagentParams requests cancelling one specific subagent (and its
// active descendants) on the attached session.
type TerminateSubagentParams struct {
	SubagentID string `json:"subagent_id"`
	Reason     string `json:"reason,omitempty"`
}

// TerminateSubagentResult carries the terminated subagent's final outcome.
type TerminateSubagentResult struct {
	Result agent.SubagentResult `json:"result"`
}

// BackgroundSubagentParams requests detaching one specific active foreground
// subagent so its parent spawn_subagent call returns immediately.
type BackgroundSubagentParams struct {
	SubagentID string `json:"subagent_id"`
}

// BackgroundSubagentResult reports whether the targeted subagent transitioned
// from foreground to background.
type BackgroundSubagentResult struct {
	Backgrounded bool `json:"backgrounded"`
}

// RewindEntry describes one chronological marker in a session's rewind timeline.
type RewindEntry struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Prompt string `json:"prompt,omitempty"`
	TurnID string `json:"turn_id,omitempty"`
	ItemID string `json:"item_id,omitempty"`
}

// RewindEntryKindQueued marks a rewind-timeline entry that is a queued
// instruction, not a checkpoint: the queue lives outside the timeline
// (decision 012), so the picker renders these in a separate section that is
// never selectable — the item only enters the timeline when it is sent as an
// instruction.
const RewindEntryKindQueued = "queued"

// RewindTimelineResult lists the session's chronological rewind/fast-forward
// entries and the current timeline cursor. Queued entries ride in a separate
// non-selectable section; they never participate in rewind semantics.
type RewindTimelineResult struct {
	Entries    []RewindEntry `json:"entries"`
	Queued     []RewindEntry `json:"queued,omitempty"`
	Position   int           `json:"position"`
	HasForward bool          `json:"has_forward"`
}

// RewindPreviewResult returns the full timeline transcript snapshot (including
// turns after the current rewound position) for full-screen context preview.
type RewindPreviewResult struct {
	Transcript json.RawMessage `json:"transcript"`
}

// RewindExecuteParams requests rolling the attached session backward or forward
// to TargetID ("cp-N" or "head").
type RewindExecuteParams struct {
	TargetID string `json:"target_id"`
	Mode     string `json:"mode"`
}

// RewindExecuteResult returns the restored prompt text (empty when fast-forwarding
// to head) and the new baseline transcript window.
type RewindExecuteResult struct {
	Prompt     string `json:"prompt,omitempty"`
	IsHead     bool   `json:"is_head,omitempty"`
	Window     Window `json:"window"`
	TotalItems int    `json:"total_items"`
	AttachSeq  uint64 `json:"attach_seq"`
}

// TranscriptResetParams notifies attached viewers that the session's canonical
// transcript was replaced (e.g. after /rewind or /fast-forward) and should be reloaded.
type TranscriptResetParams struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason,omitempty"`
}

// SessionsRenameParams updates the title of the attached conversation session.
type SessionsRenameParams struct {
	Title string `json:"title"`
}

// SessionsRenameResult carries the persisted title after a session rename.
type SessionsRenameResult struct {
	Title string `json:"title"`
}

// SessionsExportParams selects one or more conversation sessions for export as
// a .tar.gz archive.
type SessionsExportParams struct {
	SessionIDs         []string `json:"session_ids,omitempty"`
	Latest             bool     `json:"latest,omitempty"`
	Directory          string   `json:"directory,omitempty"`
	All                bool     `json:"all,omitempty"`
	IncludeCheckpoints bool     `json:"include_checkpoints"`
	Raw                bool     `json:"raw,omitempty"`
}

// SessionsExportResult carries the .tar.gz archive bytes and export summary.
type SessionsExportResult struct {
	Archive  []byte   `json:"archive"`
	Count    int      `json:"count"`
	Warnings []string `json:"warnings,omitempty"`
}

// SessionsImportParams imports one or more conversation sessions from a .tar.gz
// or .tar archive into the hub's database.
type SessionsImportParams struct {
	Archive        []byte `json:"archive"`
	Directory      string `json:"directory,omitempty"`
	ConflictPolicy string `json:"conflict_policy,omitempty"`
	DryRun         bool   `json:"dry_run,omitempty"`
}

// ImportedSessionRecord reports the outcome for one imported session.
type ImportedSessionRecord struct {
	OriginalID string `json:"original_id"`
	FinalID    string `json:"final_id"`
	Directory  string `json:"directory"`
	Title      string `json:"title,omitempty"`
	Preview    string `json:"preview"`
	Outcome    string `json:"outcome"`
}

// SessionsImportResult reports the outcomes of a sessions_import RPC.
type SessionsImportResult struct {
	Sessions []ImportedSessionRecord `json:"sessions"`
	DryRun   bool                    `json:"dry_run,omitempty"`
}

// BashJobsStateParams requests the current bash jobs snapshot for a session.
type BashJobsStateParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// BashJobState summarizes a managed bash job and its buffered chunks for attach seeding.
type BashJobState struct {
	JobID       string                 `json:"job_id"`
	CallID      string                 `json:"call_id,omitempty"`
	Command     string                 `json:"command"`
	Description string                 `json:"description,omitempty"`
	Background  bool                   `json:"background"`
	State       string                 `json:"state"`
	ExitCode    *int                   `json:"exit_code,omitempty"`
	Error       string                 `json:"error,omitempty"`
	StartedAt   time.Time              `json:"started_at"`
	FinishedAt  *time.Time             `json:"finished_at,omitempty"`
	Truncated   bool                   `json:"truncated,omitempty"`
	Chunks      []agent.BashEventChunk `json:"chunks,omitempty"`
}

// BashJobsStateResult returns all tracked bash jobs on the target runtime.
type BashJobsStateResult struct {
	Jobs []BashJobState `json:"jobs"`
}

// BashJobInspectParams requests full detail for one bash job by JobID or CallID.
type BashJobInspectParams struct {
	SessionID string `json:"session_id,omitempty"`
	JobID     string `json:"job_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}

// BashJobDetail carries full metadata and output chunks for one bash job.
type BashJobDetail = BashJobState

// BashJobInspectResult returns the requested bash job detail.
type BashJobInspectResult struct {
	Job BashJobDetail `json:"job"`
}

// BashJobTerminateParams requests terminating a running bash job (controller only).
type BashJobTerminateParams struct {
	SessionID string `json:"session_id,omitempty"`
	JobID     string `json:"job_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}

// BackgroundBashResult reports whether a foreground bash command was backgrounded.
type BackgroundBashResult struct {
	Backgrounded bool `json:"backgrounded"`
}

// ContextUsageParams requests a point-in-time context window usage snapshot.
type ContextUsageParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// ContextUsageResult carries the estimated context window usage snapshot.
type ContextUsageResult struct {
	Usage      agent.ContextUsageSnapshot `json:"usage"`
	SpeedStats *agent.SpeedStats          `json:"speed_stats,omitempty"`
}

// ModelInfoParams requests metadata for a specific provider/model pair.
type ModelInfoParams struct {
	SessionID   string `json:"session_id,omitempty"`
	ProviderKey string `json:"provider_key,omitempty"`
	ModelID     string `json:"model_id"`
}

// ModelInfoResult carries the inspected model metadata.
type ModelInfoResult struct {
	Details agent.ModelDetails `json:"details"`
}

// SessionSkillsParams requests a point-in-time snapshot of a session's loaded skills.
type SessionSkillsParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// SessionSkillsResult carries the session's loaded skills snapshot.
type SessionSkillsResult struct {
	Snapshot agent.SkillsSnapshot `json:"snapshot"`
}

// SessionToolsParams requests a point-in-time snapshot of a session's available tools.
type SessionToolsParams struct {
	SessionID string `json:"session_id,omitempty"`
}

// SessionToolsResult carries the session's available tools snapshot.
type SessionToolsResult struct {
	Snapshot agent.ToolsSnapshot `json:"snapshot"`
}

// --- Instruction queue RPCs (decision 012, pkg/hub/queue.go) -----------------

// ItemState is the lifecycle state of one queued instruction. States mirror
// docs/specs/QueueStateMachine.tla: Todo, Doing, PendingUser, Done, and the
// terminal Discarded sink.
type ItemState string

const (
	ItemStateTodo        ItemState = "todo"
	ItemStateDoing       ItemState = "doing"
	ItemStatePendingUser ItemState = "pending_user"
	ItemStateDone        ItemState = "done"
	ItemStateDiscarded   ItemState = "discarded"
)

// QueueItemView is the wire view of one queue item.
type QueueItemView struct {
	ID         string    `json:"id"`
	Text       string    `json:"text"`
	State      ItemState `json:"state"`
	AutoCount  int       `json:"auto_count"`
	AuthorID   string    `json:"author_id,omitempty"`
	AuthorName string    `json:"author_name,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	DoingSince time.Time `json:"doing_since"`
}

// QueueUpdateParams is the queue_update notification payload: the full ordered
// queue plus the session-level pause flag, so clients render identically after
// (re)attach without needing a separate list call.
type QueueUpdateParams struct {
	Paused bool            `json:"paused"`
	Items  []QueueItemView `json:"items"`
}

// QueueNoticeParams is the queue_notice notification payload: a hub-originated
// one-line control notice appended to the canonical transcript (ready/paused,
// exhausted auto-advance cap, branch-out failure, busy-offer confirmation) so
// live subscribed clients render it immediately without waiting for reconnect.
type QueueNoticeParams struct {
	SessionID string    `json:"session_id,omitempty"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// QueuePromptParams is the queue_prompt notification payload: a hub-originated
// user prompt submitted via auto-advance or manual queue_send so live clients
// render the user message idempotently (keyed by ItemID = "user:"+TurnID)
// before assistant tokens arrive.
type QueuePromptParams struct {
	SessionID    string    `json:"session_id,omitempty"`
	TurnID       string    `json:"turn_id"`
	ItemID       string    `json:"item_id"`
	Text         string    `json:"text"`
	ModelID      string    `json:"model_id,omitempty"`
	ProviderName string    `json:"provider_name,omitempty"`
	AuthorID     string    `json:"author_id,omitempty"`
	AuthorName   string    `json:"author_name,omitempty"`
	CreatedAt    time.Time `json:"created_at,omitempty"`
}

// QueueAddParams carries a new instruction's text.
type QueueAddParams struct {
	Text string `json:"text"`
}

// QueueEditParams rewrites the text of the item with the given ID.
type QueueEditParams struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// QueueRemoveParams discards the item with the given ID (terminal sink; only
// the /queue UI writes Discarded).
type QueueRemoveParams struct {
	ID string `json:"id"`
}

// QueueReorderParams moves the item with the given ID to index To.
type QueueReorderParams struct {
	ID string `json:"id"`
	To int    `json:"to"`
}

// QueueSetPausedParams sets the session-level auto-advance pause flag.
type QueueSetPausedParams struct {
	Paused bool `json:"paused"`
}

// QueueSendParams manually sends one queued item (the /queue Send button or
// the input box's Send action in rewind mode, plan §6): the hub claims the
// item (MarkSending, binding SentMessageID/SentTurnID so rewind can demote
// it), mints its turn id when none was supplied, and submits the item's text
// as a normal user prompt. TurnID is the client-known turn the item is being
// sent with (0-value allowed: the hub mints one).
type QueueSendParams struct {
	ID     string `json:"id"`
	TurnID string `json:"turn_id,omitempty"`
}

// QueueSendResult reports the accepted manual send.
type QueueSendResult struct {
	Accepted bool   `json:"accepted"`
	ItemID   string `json:"item_id"`
	TurnID   string `json:"turn_id"`
}

// QueueUpdateResult is the RPC result of every queue method.
type QueueUpdateResult struct {
	Paused bool            `json:"paused"`
	Items  []QueueItemView `json:"items"`
}

// --- Web client pairing & per-device token DTOs ---

// PairRequestParams is sent as the unauthenticated first frame of a stream
// requesting Option 2 interactive approval on the hub.
type PairRequestParams struct {
	DeviceName  string `json:"device_name,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	ClientKind  string `json:"client_kind,omitempty"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// PairChallengeParams is sent as a pair_challenge notification on an
// unauthenticated pair_request stream so the browser can display the 6-digit
// verification code while awaiting operator approval.
type PairChallengeParams struct {
	RequestID  string    `json:"request_id"`
	VerifyCode string    `json:"verify_code"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// PendingPairRequestInfo describes one pending Option 2 pairing request, used
// both in pair_list_pending results and pair_request broadcast notifications.
type PendingPairRequestInfo struct {
	RequestID  string    `json:"request_id"`
	VerifyCode string    `json:"verify_code"`
	DeviceName string    `json:"device_name"`
	ClientKind string    `json:"client_kind,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// PairResolvedParams is broadcast to authenticated clients when a pending
// pairing request resolves (approved, denied, expired, or cancelled).
type PairResolvedParams struct {
	RequestID  string `json:"request_id"`
	VerifyCode string `json:"verify_code"`
	Status     string `json:"status"`
	DeviceID   string `json:"device_id,omitempty"`
	DeviceName string `json:"device_name,omitempty"`
}

// PairCreateParams requests a new Option 1 single-use pairing code.
type PairCreateParams struct {
	TTLSeconds  int    `json:"ttl_seconds,omitempty"`
	UserID      string `json:"user_id,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Label       string `json:"label,omitempty"`
	WebURL      string `json:"web_url,omitempty"`
}

// PairCreateResult returns the generated single-use pairing code and ready-to-use
// pairing URLs (strictly using #fragment, never ?query).
type PairCreateResult struct {
	Code       string    `json:"code"`
	PairingURL string    `json:"pairing_url,omitempty"`
	WSURL      string    `json:"ws_url,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// PairListPendingResult lists currently pending Option 2 approval requests.
type PairListPendingResult struct {
	Requests []PendingPairRequestInfo `json:"requests"`
}

// PairApproveParams approves a pending Option 2 pairing request by 6-digit
// verification code (with or without hyphen) or request ID.
type PairApproveParams struct {
	Code        string `json:"code"`
	UserID      string `json:"user_id,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Label       string `json:"label,omitempty"`
}

// PairApproveResult reports the paired device created upon approval.
type PairApproveResult struct {
	Device PairedDeviceInfo `json:"device"`
}

// PairDenyParams denies a pending Option 2 pairing request.
type PairDenyParams struct {
	Code string `json:"code"`
}

// PairDenyResult reports whether the pairing request was denied.
type PairDenyResult struct {
	Denied bool `json:"denied"`
}

// PairedDeviceInfo is the wire-safe view of a db.PairedDevice (never carries
// the raw token or its hash).
type PairedDeviceInfo struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	UserID      string     `json:"user_id"`
	DisplayName string     `json:"display_name"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  time.Time  `json:"last_used_at"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

// DevicesListParams configures devices_list.
type DevicesListParams struct {
	IncludeRevoked bool `json:"include_revoked,omitempty"`
}

// DevicesListResult returns paired devices.
type DevicesListResult struct {
	Devices []PairedDeviceInfo `json:"devices"`
}

// DevicesRevokeParams revokes a paired device by ID.
type DevicesRevokeParams struct {
	DeviceID string `json:"device_id"`
}

// DevicesRevokeResult reports revocation outcome and how many active streams
// were disconnected.
type DevicesRevokeResult struct {
	Revoked      bool `json:"revoked"`
	Disconnected int  `json:"disconnected"`
}

// MCPServerStatus is the wire DTO for mcp.ServerStatus.
type MCPServerStatus struct {
	Name       string `json:"name"`
	Transport  string `json:"transport"`
	State      string `json:"state"`
	ToolCount  int    `json:"tool_count"`
	LastError  string `json:"last_error,omitempty"`
	AlwaysLoad bool   `json:"always_load,omitempty"`
	Enabled    bool   `json:"enabled"`
}

// MCPServerStatusFrom converts a pkg/mcp ServerStatus to its wire DTO.
func MCPServerStatusFrom(s mcp.ServerStatus) MCPServerStatus {
	return MCPServerStatus{
		Name:       s.Name,
		Transport:  s.Transport,
		State:      string(s.State),
		ToolCount:  s.ToolCount,
		LastError:  s.LastError,
		AlwaysLoad: s.AlwaysLoad,
		Enabled:    s.Enabled,
	}
}

// MCPListResult returns configured MCP server statuses.
type MCPListResult struct {
	Servers []MCPServerStatus `json:"servers"`
}

// MCPReconnectParams selects one server (or "all"/empty for all enabled servers).
type MCPReconnectParams struct {
	Server string `json:"server,omitempty"`
}

// MCPReconnectResult reports updated server statuses after a reconnect request.
type MCPReconnectResult struct {
	Servers []MCPServerStatus `json:"servers"`
}
