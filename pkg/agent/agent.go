package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/db"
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
}

// Agent is a struct for constructing an agent from context, config, logger
// and other initialization parameters. It manages the interaction between an agent
// and its caller (user or other agent).
type Agent struct {
	spec                    agentSpec
	sess                    *session.Session
	manager                 *session.Manager
	modelRegistry           *modelRegistry
	tools                   *tool.Registry
	events                  EventPublisher
	gate                    *operationGate
	commands                *commandRouter
	runner                  *turnRunner
	chRequests              chan *Request
	subagents               *SubagentManager
	subagentDepth           int
	subagentMaxDepth        int
	subagentWatchdogOptions *SubagentWatchdogOptions
	subagentParent          *SubagentManager
	subagentRecord          *subagentRecord
	sessionsScopeMu         sync.Mutex
	sessionsScopeDir        string
	foreignResumeAttach     bool
}

// SessionsScopeAll is the sessions-view scope sentinel meaning "every
// directory". An empty scope means the manager directory: the default
// directory-scoped view.
const SessionsScopeAll = "*"

// SessionsScope returns the effective sessions listing scope: the manager's
// directory when unset, a specific directory, or SessionsScopeAll.
func (a *Agent) SessionsScope() string {
	a.sessionsScopeMu.Lock()
	defer a.sessionsScopeMu.Unlock()
	return a.effectiveSessionsScopeLocked()
}

func (a *Agent) effectiveSessionsScopeLocked() string {
	if a.sessionsScopeDir != "" {
		return a.sessionsScopeDir
	}
	if a.manager == nil {
		return ""
	}
	return a.manager.Directory()
}

// SetSessionsScope sets the sessions listing view scope. "" resets to the
// manager directory and SessionsScopeAll lists every directory; any other
// value scopes listings to that directory.
func (a *Agent) SetSessionsScope(scope string) {
	if scope != "" && scope != SessionsScopeAll {
		if canonical, err := db.CanonicalDirectory(scope); err == nil {
			scope = canonical
		}
	}
	a.sessionsScopeMu.Lock()
	defer a.sessionsScopeMu.Unlock()
	a.sessionsScopeDir = scope
}

// CycleSessionsScope walks the sessions view scope by delta steps through the
// current directory, the directories that hold conversation sessions, the
// all-directories sentinel, and back to the current directory; it returns the
// new scope.
func (a *Agent) CycleSessionsScope(delta int) string {
	a.sessionsScopeMu.Lock()
	defer a.sessionsScopeMu.Unlock()
	directories := a.sessionsScopeCycleLocked()
	current := a.effectiveSessionsScopeLocked()
	position := -1
	for index, directory := range directories {
		if directory == current {
			position = index
			break
		}
	}
	if position < 0 {
		position = 0
	}
	count := len(directories)
	next := directories[((position+delta)%count+count)%count]
	a.sessionsScopeDir = next
	return next
}

func (a *Agent) sessionsScopeCycleLocked() []string {
	directories := make([]string, 0, 8)
	managerDirectory := ""
	if a.manager != nil {
		managerDirectory = a.manager.Directory()
		directories = append(directories, managerDirectory)
	}
	if database := a.spec.DB(); database != nil {
		known, err := database.ListConversationSessionDirectories()
		if err == nil {
			for _, directory := range known {
				if directory != managerDirectory {
					directories = append(directories, directory)
				}
			}
		}
	}
	return append(directories, SessionsScopeAll)
}

type TurnPhase string

const (
	TurnPhaseConnecting          TurnPhase = "connecting"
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
	Seq               uint64 `json:"seq"`
	Kind              EventKind
	ActorID           uuid.UUID
	ActorType         ActorType
	TurnID            string
	GenerationID      string
	GenerationState   GenerationState
	ToolCall          *ToolCallEvent
	Command           *CommandEvent
	Selection         *SelectionRequest
	ModelState        *ModelState
	ExecutorState     *ExecutorState
	AgentState        *AgentState
	Session           *db.ConversationSession
	SessionLeaseToken string
	SessionHandoff    *session.SessionRestoreHandoff
	// AttachID identifies a hub-held restore handoff when the runtime
	// pointer cannot travel to the client (wire frames carry it verbatim).
	AttachID      string
	SubagentID    string
	ParentActorID uuid.UUID
	Subagent      *SubagentEvent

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
	CallID    string
	Name      string
	Arguments string
	Intent    string
	Result    string
	Error     string
	State     ToolCallState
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
	a.commands.Register(modelCmd, newSessionsCommand(a), newCompactCommand(a), newCompactFlushCommand(a), newAgentsCommand(a))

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
	maxDepth := a.subagentMaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultSubagentMaxDepth
	}
	a.subagents = newSubagentManager(a, a.subagentDepth, maxDepth, a.subagentWatchdogOptions)
	a.commands.SetEvents(a.events)
	a.runner.SetEvents(&subagentWaitPublisher{parent: a.events, manager: a.subagents})
	registerGolemmusTools(a.tools, a)
	registerSubagentTool(a.tools, a.subagents)
	a.runner.SetTools(a.tools)
	return
}

// SetSystemPrompt sets the system prompt for the agent, which is used to
// guide the behavior of the LLM for the agent.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.spec.SetSystemPrompt(prompt)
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

// RestoreLastModel loads the most recent model selected by the user.
// Uses DB history if available, ignores error if the DB fails to read.
func (a *Agent) RestoreLastModel() {
	a.modelRegistry.RestoreLastModel()
}

// ActiveModelState returns the current provider/model binding.
func (a *Agent) ActiveModelState() ModelState {
	return a.modelRegistry.ActiveModelState()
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
func (a *Agent) GetHistory() ([]llms.MessageContent, error) {
	messages := a.sess.Messages()
	if messages == nil {
		return nil, fmt.Errorf("no history available")
	}
	return messages, nil
}

// RestoreHistory replaces the conversation history from an encoded snapshot.
func (a *Agent) RestoreHistory(data []byte) error {
	return a.sess.Restore(data)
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

func (a *Agent) historySnapshot() ([]llms.MessageContent, int, uint64) {
	return a.sess.Snapshot()
}

func (a *Agent) appendHistory(message llms.MessageContent) {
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
		}
	}
}

func (a *Agent) runSubagent() {
	if a.subagentRecord != nil && a.subagentRecord.cancel != nil {
		defer a.subagentRecord.cancel()
	}
	for {
		select {
		case <-a.gate.Done():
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
			if a.subagents.HasActiveChildren() {
				if a.subagentParent != nil {
					a.subagentParent.setWaiting(a.subagentRecord)
				}
				continue
			}
			if a.subagentParent != nil {
				a.subagentParent.complete(a.subagentRecord, outcome)
			}
			return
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

// Send sends a message to the agent.
func (a *Agent) Send(req *Request) error {
	if req == nil {
		return fmt.Errorf("request cannot be nil")
	}
	if req.Kind == RequestKindCommand {
		return a.commands.Send(req)
	}
	select {
	case <-a.gate.Done():
		return fmt.Errorf("agent is done")
	case a.chRequests <- req:
		return nil
	}
}

// Exit signals the agent to stop its main loop and exit gracefully.
func (a *Agent) Exit() error {
	if a.subagents != nil {
		a.subagents.TerminateAll()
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
// spawn_subagent tool calls can return without waiting for completion.
func (a *Agent) BackgroundSubagents() bool {
	if a == nil || a.subagents == nil {
		return false
	}
	return a.subagents.BackgroundActive()
}

// Peek returns the last generated message, or an error if there's no history.
func (a *Agent) Peek() (llms.MessageContent, error) {
	return a.sess.Peek()
}

// Pop removes and returns the last generated message from the state. Error if no history.
func (a *Agent) Pop() (llms.MessageContent, error) {
	return a.sess.Pop()
}
