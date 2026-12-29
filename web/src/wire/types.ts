export const PROTOCOL_VERSION = 1;
export const MIN_PROTOCOL_VERSION = 1;

export interface WireRequest {
  id: string;
  method: string;
  params?: unknown;
}

export interface WireResponse<T = unknown> {
  id: string;
  result?: T;
  error?: string;
}

export interface WireNotification<T = unknown> {
  method: string;
  params: T;
}

export interface Principal {
  user_id: string;
  display_name: string;
  role?: string;
  client_id?: string;
  client_kind?: string;
  device_id?: string;
}

export interface SessionParticipant {
  user_id: string;
  display_name: string;
  client_id: string;
  client_kind?: string;
  role: SessionRole;
}

export interface SessionPresenceParams {
  session_id: string;
  participants: SessionParticipant[];
}

export interface SendResult {
  accepted: boolean;
  queued?: boolean;
  turn_id?: string;
}

export interface AuthParams {
  token?: string;
  pair_code?: string;
  device_name?: string;
  username?: string;
  display_name?: string;
  client_id?: string;
  client_kind?: string;
}

export interface AuthResult {
  ok: boolean;
  protocol_version?: number;
  user?: Principal;
  device_token?: string;
  device_id?: string;
}

export interface PairRequestParams {
  device_name?: string;
  client_id?: string;
  client_kind?: string;
  username?: string;
  display_name?: string;
}

export interface PairChallengeParams {
  request_id: string;
  verify_code: string;
  expires_at: string;
}

export interface PingResult {
  status: string;
  protocol_version?: number;
}

export type SessionLifecycleState = "running" | "attached" | "idle";
export type SessionRole = "controller" | "viewer" | "";

export interface SessionSummary {
  id: string;
  directory: string;
  title: string;
  preview: string;
  version: number;
  updated_at: string;
  unread?: boolean;
}

export interface SessionRuntimeInfo extends SessionSummary {
  live: boolean;
  state: SessionLifecycleState;
  participants?: SessionParticipant[];
}

export interface OutputChunk {
  stream: "stdout" | "stderr";
  data: string;
}

export interface ToolDiffDisplay {
  path: string;
  operation: string;
  old_start_line?: number;
  new_start_line?: number;
  before_context?: string[];
  after_context?: string[];
  old_text?: string;
  new_text?: string;
  lines_added?: number;
  lines_removed?: number;
}

export interface ToolFileDisplay {
  path: string;
  start_line?: number;
  end_line?: number;
  total_lines?: number;
  size_bytes?: number;
  is_dir?: boolean;
  entry_count?: number;
}

export interface ToolDisplay {
  kind: string;
  diff?: ToolDiffDisplay;
  file?: ToolFileDisplay;
  truncated?: boolean;
}

export interface ToolInvocation {
  call_id: string;
  name: string;
  arguments: string;
  intent?: string;
  result?: string;
  error?: string;
  bash_job_id?: string;
  bash_state?: string;
  bash_exit_code?: number;
  output_chunks?: OutputChunk[];
  display?: ToolDisplay;
}

export type TranscriptItemKind =
  | "user_message"
  | "assistant_text"
  | "reasoning"
  | "tool_invocation"
  | "notice"
  | "subagent_setup";

export type TranscriptState =
  | "running"
  | "streaming"
  | "succeeded"
  | "failed"
  | "canceled"
  | "incomplete";

export interface TranscriptItem {
  id: string;
  turn_id: string;
  generation_id?: string;
  kind: TranscriptItemKind;
  state: TranscriptState;
  stateful?: boolean;
  text?: string;
  target_item_id?: string;
  model?: string;
  provider?: string;
  author_id?: string;
  author_name?: string;
  tool?: ToolInvocation;
  started_at?: string;
  finished_at?: string;
}

export interface TranscriptTurn {
  id: string;
  state: TranscriptState;
}

export interface TranscriptGeneration {
  id: string;
  turn_id: string;
  state: TranscriptState;
}

export interface TranscriptWindow {
  items: TranscriptItem[];
  turns: TranscriptTurn[];
  generations: TranscriptGeneration[];
}

export type PauseState = "active" | "pausing" | "paused";

export interface PauseStatus {
  state: PauseState;
  blockers?: string[];
}

export interface SpeedStats {
  live_tps?: number;
  last_tps?: number;
  avg_tps?: number;
  generations?: number;
  streaming_seconds?: number;
}

export interface SessionsAttachResult {
  session_id: string;
  role: SessionRole;
  attach_seq: number;
  oldest_seq?: number;
  attach_id?: string;
  session?: SessionSummary;
  window?: TranscriptWindow;
  total_items?: number;
  pause_state?: PauseState;
  pause_blockers?: string[];
  speed_stats?: SpeedStats;
  participants?: SessionParticipant[];
}

export interface TranscriptTailParams {
  session_id?: string;
  limit?: number;
  before_item_id?: string;
}

export interface TranscriptTailResult {
  window: TranscriptWindow;
  oldest_item_id?: string;
  has_more: boolean;
  total_items: number;
}

export interface EventsSubscribeResult {
  attach_seq: number;
  oldest_seq: number;
}

export interface EventGapParams {
  from_seq: number;
  oldest_seq: number;
}

export interface SessionStatus {
  error?: string;
  ownership_lost?: boolean;
  title?: string;
  pause_state?: PauseState;
  pause_blockers?: string[];
}

export interface SessionStateParams {
  session_id: string;
  role?: SessionRole;
  state: SessionLifecycleState;
  unread?: boolean;
}

export interface TranscriptResetParams {
  session_id: string;
  reason?: string;
}

export const EventType = {
  Neutral: -1,
  Text: 1,
  ToolCallRequest: 2,
  ToolCallResponse: 3,
  Reasoning: 4,
  Operation: 5,
  Error: 6,
} as const;
export type EventTypeValue = (typeof EventType)[keyof typeof EventType];

export const ActorType = {
  Unknown: 0,
  User: 1,
  Agent: 2,
  SubAgent: 3,
} as const;
export type ActorTypeValue = (typeof ActorType)[keyof typeof ActorType];

export type ToolCallState =
  | "started"
  | "succeeded"
  | "failed"
  | "canceled"
  | "incomplete";

export interface ToolCallFrame {
  call_id: string;
  name: string;
  arguments: string;
  intent?: string;
  result?: string;
  error?: string;
  state: ToolCallState;
  bash_job_id?: string;
  bash_state?: string;
  bash_exit_code?: number;
  output_chunks?: OutputChunk[];
  display?: ToolDisplay;
}

export interface CommandEvent {
  request_id: string;
  name: string;
  status: string;
  code?: string;
  message?: string;
}

export interface SelectionOption {
  id: string;
  label: string;
  description?: string;
  provider_key?: string;
  model_id?: string;
  selected?: boolean;
  disabled?: boolean;
}

export interface SelectionRequest {
  name: string;
  interaction: string;
  command_id: string;
  title: string;
  description?: string;
  options: SelectionOption[];
  continuation: unknown;
  cancellable: boolean;
}

export interface ModelState {
  provider_key: string;
  provider_name: string;
  model_id: string;
}

export interface AgentState {
  name: string;
  description?: string;
}

export interface ExecutorState {
  id?: string;
  label?: string;
  is_remote?: boolean;
}

export interface EventFrame {
  seq: number;
  kind: string;
  actor_id: string;
  actor_type: ActorTypeValue;
  author_id?: string;
  author_name?: string;
  turn_id?: string;
  generation_id?: string;
  generation_state?: string;
  tool_call?: ToolCallFrame;
  command?: CommandEvent;
  selection?: SelectionRequest;
  model_state?: ModelState;
  executor_state?: ExecutorState;
  agent_state?: AgentState;
  subagent_id?: string;
  parent_actor_id?: string;
  speed_stats?: SpeedStats;
  content?: string;
  type: EventTypeValue;
  end: boolean;
  phase?: string;
  detail?: string;
  occurred_at: string;
}

export interface CommandUIResult {
  option_id?: string;
  cancelled?: boolean;
  action?: string;
}

export interface UserCommand {
  name: string;
  arguments?: string[];
  continuation?: unknown;
  result?: CommandUIResult;
}

export interface AgentRequest {
  Kind: "user" | "user_command";
  Content?: string;
  TurnID?: string;
  ID?: string;
  Command?: UserCommand;
}

export interface CommandInfo {
  Name: string;
  Description: string;
}

export interface SkillInspectionEntry {
  name: string;
  description?: string;
  path?: string;
  scope?: string;
}

export interface SkillsSnapshot {
  directory?: string;
  home?: string;
  searched_dirs?: string[];
  skills: SkillInspectionEntry[];
}

export interface SessionSkillsResult {
  snapshot: SkillsSnapshot;
}

export interface ContextUsageSnapshot {
  provider_name?: string;
  model_id?: string;
  context_size?: number;
  trigger_tokens?: number;
  total_tokens: number;
  system_tokens: number;
  tool_schema_tokens: number;
  user_tokens: number;
  assistant_tokens: number;
  reasoning_tokens?: number;
  tool_io_tokens: number;
  message_count: number;
  user_count: number;
  assistant_count: number;
  tool_call_count: number;
  tool_schema_count: number;
  estimated: boolean;
}

export interface ContextUsageResult {
  usage: ContextUsageSnapshot;
  speed_stats?: SpeedStats;
}

export interface ModelDetails {
  provider_key: string;
  provider_name?: string;
  provider_type?: string;
  model_id: string;
  display_name?: string;
  family?: string;
  tags?: Record<string, string>;
  context_size?: number;
  attributes?: Record<string, unknown>;
  error?: string;
}

export interface ModelInfoResult {
  details: ModelDetails;
}

// Phase 4 TUI feature parity DTOs (exact match to pkg/wire/wire.go).

export interface SubagentSummary {
  id: string;
  parent_id?: string;
  description?: string;
  provider_name?: string;
  model_label?: string;
  state: string;
  executor_id?: string;
  elapsed_seconds: number;
  background?: boolean;
}

export interface SubagentsStateResult {
  subagents: SubagentSummary[];
}

export interface SubagentInspectResult {
  subagent_id: string;
  window: TranscriptWindow;
  oldest_item_id?: string;
  has_more: boolean;
  total_items: number;
}

export interface BashJobState {
  job_id: string;
  call_id?: string;
  command: string;
  description?: string;
  background: boolean;
  state: string;
  exit_code?: number;
  error?: string;
  started_at: string;
  finished_at?: string;
  truncated?: boolean;
  chunks?: OutputChunk[];
}

export interface BashJobsStateResult {
  jobs: BashJobState[];
}

export interface BashJobInspectResult {
  job: BashJobState;
}

export interface RewindEntry {
  id: string;
  kind: string;
  prompt?: string;
  turn_id?: string;
  item_id?: string;
}

export interface RewindTimelineResult {
  entries: RewindEntry[];
  queued?: RewindEntry[];
  position: number;
  has_forward: boolean;
}

export interface RewindPreviewResult {
  transcript: unknown;
}

export interface RewindExecuteResult {
  prompt?: string;
  is_head?: boolean;
  window: TranscriptWindow;
  total_items: number;
  attach_seq: number;
}

export interface ExecutorSummary {
  id: string;
  label: string;
  is_remote: boolean;
  host?: string;
  user?: string;
  nickname?: string;
  os?: string;
  arch?: string;
  work_dir?: string;
  ready: boolean;
}

export interface ExecutorProfileInfo {
  id: string;
  label: string;
  host: string;
  user?: string;
  key_file?: string;
  nickname?: string;
  last_work_dir?: string;
}

export interface SandboxProfileInfo {
  id: string;
  name: string;
  label: string;
  source_type: string;
  image_ref?: string;
  containerfile_path?: string;
}

export interface SandboxMountDTO {
  path: string;
  read_only?: boolean;
}

export interface SandboxSessionStateInfo {
  profile_id: string;
  work_dir: string;
  mounts?: SandboxMountDTO[];
}

export interface ExecutorsListResult {
  allow_local?: boolean;
  executors: ExecutorSummary[];
  profiles: ExecutorProfileInfo[];
  sandbox_profiles?: SandboxProfileInfo[];
  session_sandbox?: SandboxSessionStateInfo;
}

export interface ExecutorSwitchResult {
  state: ExecutorState;
}

export interface SandboxStartParams {
  profile_id: string;
  work_dir: string;
  mounts?: SandboxMountDTO[];
  session_id?: string;
}

export interface SandboxStartResult {
  init_id: string;
}

export interface SessionsExportParams {
  session_ids?: string[];
  latest?: boolean;
  directory?: string;
  all?: boolean;
  include_checkpoints?: boolean;
  raw?: boolean;
}

export interface SessionsExportResult {
  archive: string; // base64-encoded .tar.gz bytes from Go []byte
  count: number;
  warnings?: string[];
}

export interface SessionsImportParams {
  archive: string; // base64-encoded .tar.gz/.tar bytes for Go []byte
  directory?: string;
  conflict_policy?: string;
  dry_run?: boolean;
}

export interface ImportedSessionRecord {
  original_id: string;
  final_id: string;
  directory: string;
  title?: string;
  preview: string;
  outcome: string;
}

export interface SessionsImportResult {
  sessions: ImportedSessionRecord[];
  dry_run?: boolean;
}

// Instruction queue DTOs (decision 012, pkg/hub/queue.go). Exact JSON-tag
// parity with pkg/wire/wire.go: ItemState, QueueItemView, and the
// queue_update notification / queue_* RPC param+result shapes.

export type ItemState = "todo" | "doing" | "pending_user" | "done" | "discarded";

export interface QueueItemView {
  id: string;
  text: string;
  state: ItemState;
  auto_count: number;
  author_id?: string;
  author_name?: string;
  created_at: string;
  updated_at: string;
  doing_since: string;
}

// The full ordered queue plus the session-level pause flag, as broadcast in
// every queue_update notification and returned by every queue_* RPC.
export interface QueueUpdateParams {
  paused: boolean;
  items: QueueItemView[];
}

export interface QueueNoticeParams {
  session_id?: string;
  text: string;
  created_at?: string;
}

export interface QueuePromptParams {
  session_id?: string;
  turn_id: string;
  item_id: string;
  text: string;
  model_id?: string;
  provider_name?: string;
  author_id?: string;
  author_name?: string;
  created_at?: string;
}

export interface QueueUpdateResult {
  paused: boolean;
  items: QueueItemView[];
}

export interface QueueAddParams {
  text: string;
}

export interface QueueEditParams {
  id: string;
  text: string;
}

export interface QueueRemoveParams {
  id: string;
}

export interface QueueReorderParams {
  id: string;
  to: number;
}

export interface QueueSetPausedParams {
  paused: boolean;
}

export interface QueueSendParams {
  id: string;
  turn_id?: string;
}

export interface QueueSendResult {
  accepted: boolean;
  item_id: string;
  turn_id: string;
}
