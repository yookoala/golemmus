package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/mcp"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

// ModelInfo represents a model and the provider it belongs to
type ModelInfo struct {
	ID           string
	ProviderKey  string
	ProviderName string
	IsActive     bool
	DisplayName  string
	Family       string
	Tags         map[string]string
}

// Agent is a struct for constructing an agent from context, config, logger
// and other initialization parameters. It manages the interaction between an agent
// and its caller (user or other agent).
type Agent struct {
	spec                    agentSpec
	sess                    *session.Session
	manager                 *session.Manager
	modelRegistry           *modelRegistry
	mcpManager              *mcp.Manager
	tools                   *tool.Registry
	events                  EventPublisher
	gate                    *operationGate
	pause                   *pauseController
	pauseScope              *tool.PauseScope
	pauseParticipant        *tool.PauseParticipant
	pauseUnsub              func()
	commands                *commandRouter
	runner                  *turnRunner
	chRequests              chan *Request
	wakeupMu                sync.Mutex
	pendingWakeups          []*Request
	subagents               *SubagentManager
	bashJobs                *BashJobManager
	subagentDepth           int
	subagentMaxDepth        int
	subagentWatchdogOptions *SubagentWatchdogOptions
	subagentParent          *SubagentManager
	subagentRecord          *subagentRecord
	stallPolicies           map[StallClass]StallPolicy
	toolStallChecker        ToolStallChecker
}

type TurnPhase string

const (
	TurnPhaseConnecting          TurnPhase = "connecting"
	TurnPhaseSendingRequest      TurnPhase = "sending_request"
	TurnPhaseEvaluatingContext   TurnPhase = "evaluating_context"
	TurnPhaseStreamingText       TurnPhase = "streaming_text"
	TurnPhaseStreamingReasoning  TurnPhase = "streaming_reasoning"
	TurnPhaseStreamingToolCall   TurnPhase = "streaming_tool_call"
	TurnPhaseExecutingTool       TurnPhase = "executing_tool"
	TurnPhaseWaitingForModel     TurnPhase = "waiting_for_model"
	TurnPhaseWaitingForSubagent  TurnPhase = "waiting_for_subagent"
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

func (a *Agent) emitEvent(event *Event) {
	a.events.Emit(event)
}

func (a *Agent) emitStandaloneEvent(event *Event) {
	a.events.EmitStandalone(event)
}

// EmitUserPrompt publishes a sequenced user_prompt event through the agent's
// event bus so every attached client observes the prompt in strict journal
// order ahead of the turn's assistant tokens.
func (a *Agent) EmitUserPrompt(turnID, content, authorID, authorName string, model *ModelState) {
	if a == nil || a.events == nil {
		return
	}
	var ms *ModelState
	if model != nil {
		copied := *model
		ms = &copied
	}
	a.emitStandaloneEvent(&Event{
		Kind:       EventKindUserPrompt,
		TurnID:     turnID,
		AuthorID:   authorID,
		AuthorName: authorName,
		ModelState: ms,
		Content:    content,
	})
}

func (a *Agent) setEventContext(turnID, generationID string) {
	a.events.SetContext(turnID, generationID)
}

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

// Request represents a request to an agent
type Request struct {
	Kind                  RequestKind
	Content               string
	TurnID                string
	ID                    string
	Command               *UserCommand
	modelSelectionOrder   uint64
	modelSelectionTracked bool
	modelSelectionAsync   bool
}

type RequestKind string

const (
	RequestKindUser          RequestKind = "user"
	RequestKindCommand       RequestKind = "user_command"
	RequestKindSubagentEvent RequestKind = "subagent_event"
	RequestKindBashEvent     RequestKind = "bash_event"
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

// Event represents an event from an agent to its caller (user or other agent).
type Event struct {
	// Seq is the event-bus sequence number assigned by stamp when the
	// event is published; it is monotonic per agent instance and shared
	// verbatim by every subscriber of the same event.
	Seq             uint64 `json:"seq"`
	Kind            EventKind
	ActorID         uuid.UUID
	ActorType       ActorType
	AuthorID        string `json:"author_id,omitempty"`
	AuthorName      string `json:"author_name,omitempty"`
	TurnID          string
	GenerationID    string
	GenerationState GenerationState
	ToolCall        *ToolCallEvent
	Command         *CommandEvent
	Selection       *SelectionRequest
	ModelState      *ModelState
	ExecutorState   *ExecutorState
	SandboxStatus   *SandboxStatusEvent
	AgentState      *AgentState
	SubagentID      string
	ParentActorID   uuid.UUID
	Subagent        *SubagentEvent
	Bash            *BashEvent
	PauseStatus     *PauseStatus
	SpeedStats      *SpeedStats `json:"speed_stats,omitempty"`

	Content    string
	Type       EventType
	End        bool
	Phase      TurnPhase
	Detail     string
	OccurredAt time.Time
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
	CallID       string
	Name         string
	Arguments    string
	Intent       string
	Result       string
	Error        string
	State        ToolCallState
	BashJobID    string            `json:"bash_job_id,omitempty"`
	BashState    string            `json:"bash_state,omitempty"`
	BashExitCode *int              `json:"bash_exit_code,omitempty"`
	OutputChunks []BashEventChunk  `json:"output_chunks,omitempty"`
	Display      *tool.DisplayData `json:"display,omitempty"`
}

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(opts ...AgentOption) (a *Agent) {
	a = &Agent{
		spec:          newAgentSpec(),
		sess:          session.NewSession(slog.Default(), "[UNFINISHED]"),
		chRequests:    make(chan *Request),
		gate:          newOperationGate(),
		modelRegistry: newModelRegistry(),
	}
	a.runner = newTurnRunner(&a.spec, a.sess, a.modelRegistry, a.gate, newProviderPingMonitor(DefaultTurnMonitorOptions()))
	modelCmd := newModelCommand(a)
	a.commands = newCommandRouter(a.gate, modelCmd)
	a.commands.Register(modelCmd, newCompactCommand(a), newCompactFlushCommand(a), newAgentsCommand(a), newMCPCommand(a))

	// Apply the provided configurations to the agent.
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		slog.Debug("apply agent option", "id", a.spec.ID(), "option", opt.String())
		if err := opt.Apply(a); err != nil {
			logger := a.spec.Logger()
			if logger == nil {
				logger = slog.Default()
			}
			logger.Error("Failed to apply agent config", "error", err)
		}
	}
	if a.events == nil {
		a.events = newEventBus(&a.spec, a.gate.Done())
	}
	a.commands.SetEvents(a.events)
	a.runner.SetEvents(a.events)

	// The model registry shares the agent's database reference; the app
	// config is supplied to it directly by WithAppConfig.
	a.modelRegistry.SetDB(a.spec.DB())

	// Ensure some of the fields exists for agent to proper function.
	if a.spec.Context() == nil {
		a.spec.SetContext(context.Background())
	}
	if a.spec.Logger() == nil {
		a.spec.SetLogger(slog.Default())
	}
	a.sess.SetLogger(a.spec.Logger())
	if a.spec.DB() != nil {
		directory := a.spec.StartupDirectory()
		if directory == "" {
			resolved, err := db.CanonicalDirectory(".")
			if err != nil {
				a.spec.Logger().Error("Failed to resolve session directory", "error", err)
			} else {
				directory = resolved
			}
		}
		if directory != "" {
			manager, err := session.New(a.spec.DB(), directory, a.spec.Logger())
			if err != nil {
				a.spec.Logger().Error("Failed to configure session manager", "error", err)
			} else {
				a.manager = manager
			}
		}
	}
	a.spec.ClearStartupDirectory()
	if a.tools == nil {
		if a.spec.Skills() != nil {
			a.tools = tool.NewRegistry(tool.AllToolsWithSkills(a.spec.Skills())...)
		} else {
			a.tools = tool.NewRegistry(tool.AllTools()...)
		}
	}
	if a.stallPolicies == nil {
		a.stallPolicies = DefaultStallPolicies()
	}
	if a.toolStallChecker == nil {
		toolPolicy := stallPolicyFor(a.stallPolicies, StallClassTool)
		a.toolStallChecker = NewLLMToolStallChecker(a.resolveActiveLLM, toolPolicy.MaxCheckInterval)
	}
	a.runner.stallPolicies = a.stallPolicies
	maxDepth := a.subagentMaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultSubagentMaxDepth
	}
	a.subagents = newSubagentManager(a, a.subagentDepth, maxDepth, a.subagentWatchdogOptions)
	a.bashJobs = newBashJobManager(a)
	if inheritedScope := tool.PauseScopeFrom(a.spec.Context()); inheritedScope != nil {
		a.pauseScope = inheritedScope.Fork(func() {
			if a.pause != nil {
				a.pause.Refresh()
			}
		})
		a.spec.SetContext(tool.WithPauseScope(a.spec.Context(), a.pauseScope))
		a.pause = newPauseController(a.pauseScope, true, a.evalPauseBlockers, a.handlePauseChange)
		label := "subagent"
		if name := strings.TrimSpace(a.spec.AgentState().Name); name != "" && name != "default" {
			label = "subagent " + name
		}
		a.pauseParticipant = a.pauseScope.Join(label)
		a.pauseUnsub = a.pauseScope.Subscribe(func(requested bool) {
			a.pause.Refresh()
			if !requested {
				a.drainBufferedWakeups()
			}
		})
	} else {
		a.pauseScope = tool.NewPauseScope(func() {
			if a.pause != nil {
				a.pause.Refresh()
			}
		})
		a.spec.SetContext(tool.WithPauseScope(a.spec.Context(), a.pauseScope))
		a.pause = newPauseController(a.pauseScope, false, a.evalPauseBlockers, a.handlePauseChange)
	}
	a.runner.SetPauseController(a.pause)
	a.commands.SetEvents(a.events)
	a.runner.SetEvents(&subagentWaitPublisher{parent: a.events, manager: a.subagents})
	registerGolemmusTools(a.tools, a)
	registerSubagentTool(a.tools, a.subagents)
	registerBashTools(a.tools, a.bashJobs)
	a.registerMCPTools()
	a.configureLazyLoading()
	a.spec.SetTools(a.tools)
	a.runner.SetTools(a.tools)
	return
}

var defaultBuiltinDeferredTools = map[string]bool{
	"read":               false,
	"write_file":         false,
	"edit_file":          false,
	"bash":               false,
	"grep":               false,
	"glob_search":        false,
	"append_file":        true,
	"delete_file":        true,
	"find":               true,
	"git":                true,
	"bash_inspect":       true,
	"bash_terminate":     true,
	"subagent_spawn":     true,
	"subagent_send":      true,
	"subagent_inspect":   true,
	"subagent_terminate": true,
	"list_skills":        true,
	"skill":              true,
	"golemmus_models":    true,
	"golemmus_agents":    true,
	"golemmus_agents_md": true,
	"queue_status":       true,
}

func (a *Agent) resolveLazyLoadPolicy() config.LazyLoadPolicy {
	if appConfig := a.modelRegistry.AppConfig(); appConfig != nil {
		if policy, err := appConfig.LazyLoadPolicy(); err == nil {
			return policy
		}
	}
	return config.DefaultLazyLoadPolicy()
}

func (a *Agent) configureLazyLoading() {
	if a.tools == nil {
		return
	}
	policy := a.resolveLazyLoadPolicy()
	a.tools.Register(tool.NewToolSearchTool(a.tools, tool.ToolSearchConfig{
		SearchMode:       policy.SearchMode,
		DefaultAlgorithm: policy.DefaultAlgorithm,
		MaxResults:       policy.MaxResults,
	}))
	a.applyDeferralPolicy(policy)
	a.tools.SetLazyLoading(policy.Mode == config.LazyLoadModeAlways)
	a.runner.SetLazyLoadPolicy(policy)
}

func (a *Agent) applyDeferralPolicy(policy config.LazyLoadPolicy) {
	if a.tools == nil {
		return
	}
	alwaysLoad := append([]string(nil), policy.AlwaysLoad...)
	seen := make(map[string]bool, len(alwaysLoad))
	for _, p := range alwaysLoad {
		seen[p] = true
	}
	addAlwaysLoad := func(source string) {
		if !seen[source] {
			seen[source] = true
			alwaysLoad = append(alwaysLoad, source)
		}
	}
	if a.mcpManager != nil {
		for _, srv := range a.mcpManager.AlwaysLoadServers() {
			addAlwaysLoad("mcp:" + srv)
		}
	}
	if appConfig := a.modelRegistry.AppConfig(); appConfig != nil {
		for name, srv := range appConfig.MCP.Servers {
			if srv.IsEnabled() && srv.AlwaysLoad {
				addAlwaysLoad("mcp:" + name)
			}
		}
	}
	a.tools.ApplyDeferralPolicy(tool.DeferralPolicy{
		DefaultDeferred: defaultBuiltinDeferredTools,
		AlwaysLoad:      alwaysLoad,
		Defer:           policy.Defer,
	})
}

func (a *Agent) registerMCPTools() {
	if a.tools == nil || a.mcpManager == nil {
		return
	}
	for _, entry := range a.mcpManager.Tools() {
		a.tools.RegisterWithOptions(
			entry.Tool,
			tool.WithDeferred(!entry.AlwaysLoad),
			tool.WithSource("mcp:"+entry.Server),
		)
	}
}

// SyncMCPTools reconciles the agent's tool registry with the current tool set
// reported by its MCP manager. Disconnected or removed server tools are
// unregistered cleanly, while newly discovered tools are registered deferred
// by default without disturbing already-activated tools in loadedOrder.
func (a *Agent) SyncMCPTools() {
	if a == nil || a.tools == nil || a.mcpManager == nil {
		return
	}
	entries := a.mcpManager.Tools()
	nextBySource := make(map[string]map[string]mcp.RegisteredMCPTool)
	for _, entry := range entries {
		src := "mcp:" + entry.Server
		info := entry.Tool.Info()
		if info.Function == nil || info.Function.Name == "" {
			continue
		}
		if nextBySource[src] == nil {
			nextBySource[src] = make(map[string]mcp.RegisteredMCPTool)
		}
		nextBySource[src][info.Function.Name] = entry
	}

	snap := a.tools.ToolMetaSnapshot()
	existingBySource := make(map[string]map[string]bool)
	for name, meta := range snap {
		if strings.HasPrefix(meta.Source, "mcp:") {
			if existingBySource[meta.Source] == nil {
				existingBySource[meta.Source] = make(map[string]bool)
			}
			existingBySource[meta.Source][name] = true
		}
	}

	// Unregister any mcp:<server> source that disappeared completely, or
	// unregister only the specific disappeared tool names so still-present
	// activated sibling tools retain their loadedOrder position.
	for src, oldNames := range existingBySource {
		nextNames := nextBySource[src]
		if len(nextNames) == 0 {
			a.tools.UnregisterBySource(src)
			continue
		}
		var removed []string
		for oldName := range oldNames {
			if _, stillPresent := nextNames[oldName]; !stillPresent {
				removed = append(removed, oldName)
			}
		}
		if len(removed) > 0 {
			a.tools.Unregister(removed...)
		}
	}

	// Register current MCP tools (updating existing ones in place to keep loadedOrder stable).
	for _, entry := range entries {
		a.tools.RegisterWithOptions(
			entry.Tool,
			tool.WithDeferred(!entry.AlwaysLoad),
			tool.WithSource("mcp:"+entry.Server),
		)
	}
	a.applyDeferralPolicy(a.resolveLazyLoadPolicy())
}

// MCPManager returns the agent's optional MCP client manager.
func (a *Agent) MCPManager() *mcp.Manager {
	if a == nil {
		return nil
	}
	return a.mcpManager
}

// SetSystemPrompt sets the system prompt for the agent, which is used to
// guide the behavior of the LLM for the agent.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.spec.SetSystemPrompt(prompt)
}

// RefreshSystemPrompt re-applies the current live composed system prompt to
// session messages[0] (used after history rewind so live runtime config stays intact).
func (a *Agent) RefreshSystemPrompt() {
	a.sess.SetSystemPrompt(a.spec.ComposedSystemPrompt())
}

// ApplyAgentProfile switches the prompt, model, and security rules.
func (a *Agent) ApplyAgentProfile(profile *AgentProfile) error {
	if profile == nil || strings.TrimSpace(profile.Name) == "" {
		return fmt.Errorf("agent profile name is required")
	}
	previousModel := a.ActiveModelState()
	if profile.Model != "" {
		providerKey, modelID, ok := strings.Cut(profile.Model, "/")
		if !ok || providerKey == "" || modelID == "" {
			return fmt.Errorf("agent profile model must be provider/model")
		}
		if err := a.modelRegistry.switchActiveModel(providerKey, modelID); err != nil {
			return err
		}
	}

	name, description, prompt := profile.Name, profile.Description, profile.Prompt
	var security *tool.SecurityContext
	if name == "default" {
		description = ""
		prompt = a.spec.baseSysPrompt
	} else {
		security = &tool.SecurityContext{
			AgentName: name,
			WorkDir:   a.spec.WorkDir(),
			Rules:     append([]tool.PermissionRule(nil), profile.Permissions...),
		}
	}
	a.spec.SetProfilePrompt(prompt)
	a.spec.SetAgentProfile(name, description, security)
	a.runner.ResetLazyAuto()
	a.sess.SetSystemPrompt(a.spec.ComposedSystemPrompt())

	state := a.spec.AgentState()
	a.events.EmitStandalone(&Event{Kind: EventKindAgentState, AgentState: &state})
	if modelState := a.ActiveModelState(); modelState != previousModel {
		a.events.EmitStandalone(&Event{Kind: EventKindModelState, ModelState: &modelState})
	}
	return nil
}

// ListAllModels queries all active providers and groups models into a single list
func (a *Agent) ListAllModels() []ModelInfo {
	return a.modelRegistry.ListAllModels()
}

// CachedModels returns the published model cache, or nil when no discovery has
// been published yet.
func (a *Agent) CachedModels() []ModelInfo {
	return a.modelRegistry.CachedModels()
}

// RefreshModels runs a full model discovery, publishes the result as the
// registry's model cache, and returns the discovered list.
func (a *Agent) RefreshModels() []ModelInfo {
	return a.modelRegistry.RefreshModels()
}

// WarmModelsCache starts a background model refresh when none is already in
// flight, so a later /models can serve a cached list immediately.
func (a *Agent) WarmModelsCache() {
	a.modelRegistry.WarmModelsCache()
}

// RestoreLastModel loads the most recent model selected by the user.
// Uses DB history if available, ignores error if the DB fails to read.
func (a *Agent) RestoreLastModel() {
	a.modelRegistry.RestoreLastModel()
}

// ActiveModelState returns the current provider/model binding.
func (a *Agent) ActiveModelState() ModelState {
	return a.modelRegistry.ActiveModelState()
}

func (a *Agent) resolveActiveLLM(_ context.Context) (llms.Model, error) {
	if a == nil || a.modelRegistry == nil {
		return nil, fmt.Errorf("model registry unavailable")
	}
	providerCfg, activeModel, unlockRoute := a.modelRegistry.SnapshotActiveRoute()
	if providerCfg == nil {
		unlockRoute()
		return nil, fmt.Errorf("active provider is not configured")
	}
	cfgCopy := *providerCfg
	unlockRoute()
	providerType, _ := provider.Index.Get(cfgCopy.Type)
	apiKey, baseURL, headers, err := provider.ResolveInferenceRoute(providerType, &cfgCopy)
	if err != nil {
		return nil, err
	}
	return provider.NewCustomOpenAILLM(apiKey, baseURL, activeModel, headers), nil
}

// InspectModel returns live or configured metadata for a specific provider/model
// pair without exposing secrets. Safe to call concurrently.
func (a *Agent) InspectModel(ctx context.Context, providerKey, modelID string) ModelDetails {
	if a == nil || a.modelRegistry == nil {
		return ModelDetails{
			ProviderKey: providerKey,
			ModelID:     modelID,
			Error:       "model registry unavailable",
		}
	}
	return a.modelRegistry.InspectModel(ctx, providerKey, modelID)
}

// ContextUsage returns a point-in-time estimate of the session's context window
// usage. Safe to call concurrently while a turn is running.
func (a *Agent) ContextUsage(ctx context.Context) ContextUsageSnapshot {
	if a == nil {
		return ContextUsageSnapshot{Estimated: true}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var messages []session.Message
	lastUserIndex := -1
	if a.sess != nil {
		messages, lastUserIndex, _ = a.sess.Snapshot()
	}
	var tools []llms.Tool
	if a.tools != nil {
		toolCtx := tool.WithSecurityContext(ctx, a.spec.SecurityContext())
		tools = a.tools.InfoForContext(toolCtx)
	}
	activeProviderKey := ""
	activeModelID := ""
	activeRetention := provider.ReasoningRetentionFullHistory
	if a.modelRegistry != nil {
		activeProviderKey, activeModelID, activeRetention = a.modelRegistry.ActiveReasoningRetention()
	}
	usage := EstimateContextUsageForPolicy(messages, tools, lastUserIndex, activeRetention, activeProviderKey, activeModelID)
	if a.modelRegistry != nil {
		state := a.modelRegistry.ActiveModelState()
		usage.ProviderName = state.ProviderName
		usage.ModelID = state.ModelID
		refreshTurns := 5
		if appConfig := a.modelRegistry.AppConfig(); appConfig != nil {
			if policy, err := appConfig.SessionPolicy(); err == nil && policy.Compaction.RefreshTurns > 0 {
				refreshTurns = policy.Compaction.RefreshTurns
			}
		}
		usage.ContextSize, usage.TriggerTokens = a.modelRegistry.ResolveContextAndTrigger(ctx, a.spec.Logger(), refreshTurns)
	}
	return usage
}

// ActiveProviderRoute returns a copy of the provider configuration bound to
// the active model together with the active model ID, or (nil, "") when no
// provider is bound. Callers outside the agent — the hub's title summarizer —
// use it to run one-shot completions on the conversation's own model.
func (a *Agent) ActiveProviderRoute() (*provider.ProviderConfig, string) {
	cfg, model, unlock := a.modelRegistry.SnapshotActiveRoute()
	defer unlock()
	return cfg, model
}

// RegisterCommand adds an externally implemented command to the registry.
// Must be called before the agent's run loop starts. The name must be
// non-empty and unused.
func (a *Agent) RegisterCommand(handler CommandHandler) error {
	if handler.Name() == "" {
		return fmt.Errorf("command name is required")
	}
	if _, exists := a.commands.handlers[handler.Name()]; exists {
		return fmt.Errorf("command %q is already registered", handler.Name())
	}
	a.commands.Register(handler)
	return nil
}

// Commands returns the registered commands in registration order.
func (a *Agent) Commands() []CommandInfo {
	return a.commands.Commands()
}

// HasTool reports whether one tool is present in the agent's tool registry.
// It is a read-only probe for callers that assemble agents (the hub session
// factory) and need to verify what a built agent can use.
func (a *Agent) HasTool(name string) bool {
	if a.tools == nil {
		return false
	}
	_, ok := a.tools.Get(name)
	return ok
}

// GetHistory returns a cloned snapshot of the conversation history.
func (a *Agent) GetHistory() ([]session.Message, error) {
	messages := a.sess.Messages()
	if messages == nil {
		return nil, fmt.Errorf("no history available")
	}
	return messages, nil
}

// RestoreHistory replaces the conversation history from an encoded snapshot
// and rehydrates any previously used or discovered deferred tools.
func (a *Agent) RestoreHistory(data []byte) error {
	if err := a.sess.Restore(data); err != nil {
		return err
	}
	a.rehydrateLoadedTools()
	return nil
}

func (a *Agent) rehydrateLoadedTools() {
	if a == nil || a.tools == nil || a.sess == nil {
		return
	}
	messages := a.sess.Messages()
	if len(messages) == 0 {
		return
	}
	var names []string
	for _, msg := range messages {
		for _, part := range msg.Parts {
			switch p := part.(type) {
			case session.ToolCallPart:
				if p.Name != "" && p.Name != tool.ToolSearchName {
					names = append(names, p.Name)
				}
			case session.ToolResultPart:
				if p.Name == tool.ToolSearchName && p.Content != "" {
					var res tool.ToolSearchResult
					if err := json.Unmarshal([]byte(p.Content), &res); err == nil {
						for _, entry := range res.Loaded {
							if entry.Name != "" {
								names = append(names, entry.Name)
							}
						}
					}
				}
			}
		}
	}
	if len(names) == 0 {
		return
	}
	ctx := tool.WithSecurityContext(context.Background(), a.spec.SecurityContext())
	a.tools.Activate(ctx, names...)
}

// EncodeHistory serializes the current conversation history.
func (a *Agent) EncodeHistory() ([]byte, error) {
	return a.sess.Encode()
}

// InitializeHistory installs the composed system prompt as the initial history.
func (a *Agent) InitializeHistory() {
	a.sess.Initialize(a.spec.ComposedSystemPrompt())
}

func (a *Agent) SubscribeHistory(listener func(session.HistoryMutation)) func() {
	return a.sess.Subscribe(listener)
}

func (a *Agent) historySnapshot() ([]session.Message, int, uint64) {
	return a.sess.Snapshot()
}

func (a *Agent) appendHistory(message session.Message) {
	a.sess.Append(message)
}

func (a *Agent) appendUserPrompt(content string) {
	a.sess.AppendUserPrompt(content)
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API.
func (a *Agent) Run() {
	a.InitializeHistory()
	if a.spec.ActorType() == ActorTypeSubAgent {
		a.runSubagent()
		return
	}
	go a.runCommandLoop()
	for {
		select {
		case <-a.gate.Done():
			return
		case req := <-a.chRequests:
			if !a.gate.BeginOperation() {
				return
			}
			a.runner.RunTurn(req)
			a.gate.FinishOperation()
			a.pause.Refresh()
		}
	}
}

func (a *Agent) runSubagent() {
	defer a.leavePauseScope()
	if a.subagentRecord != nil && a.subagentRecord.cancel != nil {
		defer a.subagentRecord.cancel()
	}
	var ctxDone <-chan struct{}
	if ctx := a.spec.Context(); ctx != nil {
		ctxDone = ctx.Done()
	}
	for {
		select {
		case <-a.gate.Done():
			a.completeCanceledSubagent()
			return
		case <-ctxDone:
			a.completeCanceledSubagent()
			return
		case request := <-a.chRequests:
			if request == nil {
				continue
			}
			if !a.gate.BeginOperation() {
				if a.gate.IsShuttingDown() {
					a.completeCanceledSubagent()
				}
				return
			}
			outcome := a.runner.RunTurnWithOutcome(request)
			a.gate.FinishOperation()
			a.pause.Refresh()
			if a.subagents.HasActiveChildren() {
				if a.subagentParent != nil {
					a.subagentParent.setWaiting(a.subagentRecord)
				}
				continue
			}
			if a.subagentParent != nil {
				a.subagentParent.complete(a.subagentRecord, outcome)
			}
		}
	}
}

func (a *Agent) completeCanceledSubagent() {
	for a.subagents.HasActiveChildren() {
		changed := a.subagents.waitForChildren()
		<-changed
	}
	if a.subagentParent != nil {
		a.subagentParent.complete(a.subagentRecord, failedTurn("context canceled", "canceled", TurnPhaseCanceled))
	}
}

func (a *Agent) compactConversation() {
	a.runner.CompactConversation()
}

func (a *Agent) monitorInference(ctx context.Context, stopped <-chan struct{}, activity *InferenceActivity, cfg *provider.ProviderConfig) {
	a.runner.MonitorInference(ctx, stopped, activity, cfg)
}

// Receive waits for a message from the agent.
func (a *Agent) Receive() (*Event, error) {
	return a.events.Receive()
}

func (a *Agent) Subscribe() (<-chan *Event, func()) {
	modelState, agentState, executorState := a.ActiveModelState(), a.spec.AgentState(), a.ActiveExecutorState()
	if publisher, ok := a.events.(executorStateSubscriber); ok {
		return publisher.subscribeWithExecutorState(modelState, agentState, executorState)
	}
	if publisher, ok := a.events.(agentStateSubscriber); ok {
		events, unsubscribe := publisher.subscribeWithAgentState(modelState, agentState)
		a.events.EmitStandalone(&Event{Kind: EventKindExecutorState, ExecutorState: &executorState})
		return events, unsubscribe
	}
	events, unsubscribe := a.events.Subscribe(modelState)
	a.events.EmitStandalone(&Event{Kind: EventKindAgentState, AgentState: &agentState})
	a.events.EmitStandalone(&Event{Kind: EventKindExecutorState, ExecutorState: &executorState})
	return events, unsubscribe
}

// SubscribeLossless registers a lossless subscriber backed by an unbounded FIFO
// queue that never blocks publishers and is never evicted under burst load.
// Intended for canonical recorders such as the hub runtime recorder.
func (a *Agent) SubscribeLossless() (<-chan *Event, func()) {
	modelState, agentState, executorState := a.ActiveModelState(), a.spec.AgentState(), a.ActiveExecutorState()
	if publisher, ok := a.events.(losslessExecutorStateSubscriber); ok {
		return publisher.subscribeLosslessWithExecutorState(modelState, agentState, executorState)
	}
	return a.Subscribe()
}

// Send sends a message to the agent.
func (a *Agent) Send(req *Request) error {
	if req == nil {
		return fmt.Errorf("request cannot be nil")
	}
	if req.Kind == RequestKindCommand {
		return a.commands.Send(req)
	}
	if (req.Kind == RequestKindSubagentEvent || req.Kind == RequestKindBashEvent) && a.IsPausedOrPausing() {
		a.wakeupMu.Lock()
		if a.IsPausedOrPausing() {
			a.pendingWakeups = append(a.pendingWakeups, req)
			a.wakeupMu.Unlock()
			return nil
		}
		a.wakeupMu.Unlock()
	}
	select {
	case <-a.gate.Done():
		return fmt.Errorf("agent is done")
	case a.chRequests <- req:
		return nil
	}
}

// Pause requests opportunistic pause across this agent's PauseScope (signaling
// all pause-aware tools and nested subagents). It never blocks on operationGate.
func (a *Agent) Pause() PauseStatus {
	if a == nil || a.pause == nil {
		return PauseStatus{State: PauseStateActive}
	}
	a.pause.RequestPause()
	return a.pause.Refresh()
}

// Unpause resumes this agent's PauseScope (waking all parked tools and
// subagents), then drains any buffered background wakeups asynchronously.
func (a *Agent) Unpause() PauseStatus {
	if a == nil || a.pause == nil {
		return PauseStatus{State: PauseStateActive}
	}
	a.pause.Unpause()
	status := a.pause.Refresh()
	a.drainBufferedWakeups()
	return status
}

// PauseStatus returns the current opportunistic pause status and blockers.
func (a *Agent) PauseStatus() PauseStatus {
	if a == nil || a.pause == nil {
		return PauseStatus{State: PauseStateActive}
	}
	return a.pause.Status()
}

// IsPausedOrPausing reports whether pause is currently requested (pausing or paused).
func (a *Agent) IsPausedOrPausing() bool {
	if a == nil || a.pause == nil {
		return false
	}
	return a.pause.IsRequested()
}

func (a *Agent) leavePauseScope() {
	if a == nil {
		return
	}
	if a.pauseUnsub != nil {
		a.pauseUnsub()
	}
	if a.pauseParticipant != nil {
		a.pauseParticipant.Leave()
	}
}

func (a *Agent) evalPauseBlockers() (busy bool, childBlockers []string, bgWarnings []string) {
	if a.gate != nil {
		busy = a.gate.IsBusy()
	}
	if a.pauseParticipant == nil && a.pauseScope != nil {
		childBlockers = a.pauseScope.ActiveBlockers()
	}
	if a.bashJobs != nil {
		if n := a.bashJobs.RunningBackgroundCount(); n == 1 {
			bgWarnings = []string{"1 background bash job"}
		} else if n > 1 {
			bgWarnings = []string{fmt.Sprintf("%d background bash jobs", n)}
		}
	}
	return busy, childBlockers, bgWarnings
}

func (a *Agent) handlePauseChange(status PauseStatus) {
	if a.events != nil {
		copied := status.Clone()
		a.events.EmitStandalone(&Event{
			Kind:        EventKindPause,
			PauseStatus: &copied,
		})
	}
	if a.pauseParticipant != nil {
		switch status.State {
		case PauseStatePaused:
			a.pauseParticipant.SetPaused()
		case PauseStatePausing:
			a.pauseParticipant.SetDraining(strings.Join(status.Blockers, ", "))
		default:
			a.pauseParticipant.SetActive()
		}
	}
}

func (a *Agent) drainBufferedWakeups() {
	a.wakeupMu.Lock()
	if len(a.pendingWakeups) == 0 {
		a.wakeupMu.Unlock()
		return
	}
	queued := a.pendingWakeups
	a.pendingWakeups = nil
	a.wakeupMu.Unlock()
	go func() {
		for _, req := range queued {
			if err := a.Send(req); err != nil {
				return
			}
		}
	}()
}

// EnqueueSystemNotice records a system notice for conversation history,
// deferring insertion until the end of any in-flight tool-call batch so
// assistant(tool_calls) -> tool message adjacency is never broken.
func (a *Agent) EnqueueSystemNotice(notice string) {
	if a == nil || a.runner == nil || strings.TrimSpace(notice) == "" {
		return
	}
	a.runner.EnqueueSystemNotice(notice)
}

// Exit signals the agent to stop its main loop and exit gracefully.
func (a *Agent) Exit() error {
	a.leavePauseScope()
	if a.subagents != nil {
		a.subagents.TerminateAll()
	}
	if a.bashJobs != nil {
		_ = a.bashJobs.Close()
	}
	if a.spec.ActorType() != ActorTypeSubAgent {
		if active := a.spec.ActiveExecutor(); isRuntimeOwnedExecutor(active) {
			_ = active.Close()
		}
	}
	a.gate.Exit(a.events.Close)
	return nil
}

// Terminate interrupts the currently ongoing inference or tool call.
func (a *Agent) Terminate() {
	a.gate.Terminate()
	if a.subagents != nil {
		a.subagents.TerminateAll()
	}
}

// BackgroundSubagents detaches active foreground child agents so their
// subagent_spawn or subagent_send tool calls can return without waiting for completion.
func (a *Agent) BackgroundSubagents() bool {
	if a == nil || a.subagents == nil {
		return false
	}
	return a.subagents.BackgroundActive()
}

// TerminateSubagent cancels a specific subagent and any active descendants it owns.
func (a *Agent) TerminateSubagent(subagentID, reason string) (SubagentResult, error) {
	if a == nil || a.subagents == nil {
		return SubagentResult{}, fmt.Errorf("subagent manager is not configured")
	}
	return a.subagents.Terminate(subagentID, reason)
}

// BackgroundSubagent detaches a specific active foreground subagent so its
// waiting subagent_spawn or subagent_send tool call returns immediately while it keeps running.
func (a *Agent) BackgroundSubagent(subagentID string) bool {
	if a == nil || a.subagents == nil {
		return false
	}
	return a.subagents.Background(subagentID)
}

// BashJobs returns the agent's bash job manager.
func (a *Agent) BashJobs() *BashJobManager {
	if a == nil {
		return nil
	}
	return a.bashJobs
}

// BackgroundBash detaches the active foreground bash command so its tool call
// returns immediately while the command continues running in the background.
func (a *Agent) BackgroundBash() bool {
	if a == nil || a.bashJobs == nil {
		return false
	}
	return a.bashJobs.BackgroundForeground()
}

// HasActiveBashJobs reports whether any managed bash job is currently running.
func (a *Agent) HasActiveBashJobs() bool {
	if a == nil || a.bashJobs == nil {
		return false
	}
	return a.bashJobs.HasActiveBashJobs()
}

// Peek returns the last generated message, or an error if there's no history.
func (a *Agent) Peek() (session.Message, error) {
	return a.sess.Peek()
}

// Pop removes and returns the last generated message from the state. Error if no history.
func (a *Agent) Pop() (session.Message, error) {
	return a.sess.Pop()
}
