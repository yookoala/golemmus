package agent

import (
	"context"
	"fmt"
	"log/slog"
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
	// spec groups the agent's identity and startup configuration.
	spec  agentSpec
	tools *tool.Registry

	// sess owns the in-memory conversation history state.
	sess *session.Session

	// manager owns the persisted conversation session lifecycle. It is nil
	// when the database is absent or the startup directory cannot be resolved.
	manager *session.Manager

	// modelRegistry owns the agent's provider/model binding: the candidate
	// list, the active route, and the persisted selection history behind
	// switching.
	modelRegistry *modelRegistry

	// channels for communication between the agent and its caller (user or other agent).

	// chRequests is the channel for receiving input messages from the caller.
	chRequests     chan *Request
	chCommands     chan *Request
	commandWorkers chan struct{}

	// modelCmd owns the /model command's local state: selection ordering,
	// completion dispatch, and supersede bookkeeping.
	modelCmd *modelCommand

	// events publishes side effects to observers and preserves legacy delivery.
	events EventPublisher

	gate   *operationGate
	runner *turnRunner
}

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
	RequestKindUser    RequestKind = "user"
	RequestKindCommand RequestKind = "user_command"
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
	Session           *db.ConversationSession
	SessionLeaseToken string
	SessionHandoff    *session.SessionRestoreHandoff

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
		spec:           agentSpec{id: uuid.New(), logger: slog.Default(), sysPrompt: "You are a helpful assistant."},
		sess:           session.NewSession(slog.Default(), "[UNFINISHED]"),
		chRequests:     make(chan *Request),
		chCommands:     make(chan *Request, 32),
		commandWorkers: make(chan struct{}, 4),
		gate:           newOperationGate(),
		modelRegistry: &modelRegistry{
			ioLock:            new(sync.RWMutex),
			activeProviderKey: "default",
		},
	}
	defaultMonitor := newProviderPingMonitor(DefaultTurnMonitorOptions())
	a.runner = &turnRunner{
		spec:           &a.spec,
		sess:           a.sess,
		modelRegistry:  a.modelRegistry,
		gate:           a.gate,
		monitor:        defaultMonitor,
		defaultMonitor: defaultMonitor,
	}
	a.modelCmd = &modelCommand{
		a:         a,
		nextOrder: 1,
		results:   make(map[uint64]modelSelectionCompletion),
	}

	// Apply the provided configurations to the agent.
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		slog.Debug("apply agent option", "id", a.spec.id, "option", opt.String())
		if err := opt.Apply(a); err != nil {
			logger := a.spec.logger
			if logger == nil {
				logger = slog.Default()
			}
			logger.Error("Failed to apply agent config", "error", err)
		}
	}
	if a.events == nil {
		a.events = newEventBus(&a.spec, a.gate.Done())
	}
	a.runner.SetEvents(a.events)

	// The model registry shares the agent's database reference; the app
	// config is supplied to it directly by WithAppConfig.
	a.modelRegistry.SetDB(a.spec.db)

	// Ensure some of the fields exists for agent to proper function.
	if a.spec.ctx == nil {
		a.spec.ctx = context.Background()
	}
	if a.spec.logger == nil {
		a.spec.logger = slog.Default()
	}
	a.sess.SetLogger(a.spec.logger)
	if a.spec.db != nil {
		directory := a.spec.startupDirectory
		if directory == "" {
			resolved, err := db.CanonicalDirectory(".")
			if err != nil {
				a.spec.logger.Error("Failed to resolve session directory", "error", err)
			} else {
				directory = resolved
			}
		}
		if directory != "" {
			manager, err := session.New(a.spec.db, directory, a.spec.logger)
			if err != nil {
				a.spec.logger.Error("Failed to configure session manager", "error", err)
			} else {
				a.manager = manager
			}
		}
	}
	a.spec.startupDirectory = ""
	if a.tools == nil {
		if a.spec.skills != nil {
			a.tools = tool.NewRegistry(tool.AllToolsWithSkills(a.spec.skills)...)
		} else {
			a.tools = tool.NewRegistry(tool.AllTools()...)
		}
	}
	a.runner.SetTools(a.tools)
	return
}

// SetSystemPrompt sets the system prompt for the agent, which is used to
// guide the behavior of the LLM for the agent.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.spec.sysPrompt = prompt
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

func (a *Agent) compactConversation() {
	a.runner.CompactConversation()
}

func (a *Agent) monitorInference(ctx context.Context, stopped <-chan struct{}, activity *inferenceActivity, cfg *provider.ProviderConfig) {
	a.runner.MonitorInference(ctx, stopped, activity, cfg)
}

// Receive waits for a message from the agent.
func (a *Agent) Receive() (*Event, error) {
	return a.events.Receive()
}

func (a *Agent) Subscribe() (<-chan *Event, func()) {
	return a.events.Subscribe(a.ActiveModelState())
}

// Send sends a message to the agent.
func (a *Agent) Send(req *Request) error {
	if req == nil {
		return fmt.Errorf("request cannot be nil")
	}
	if req.Kind == RequestKindCommand {
		if a.modelCmd.isFinalizedModelSelection(req) {
			return a.modelCmd.sendFinalizedModelSelection(req)
		}
		select {
		case <-a.gate.Done():
			return fmt.Errorf("agent is done")
		case a.chCommands <- req:
			return nil
		default:
			return fmt.Errorf("agent command intake is busy")
		}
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
	a.gate.Exit(a.events.Close)
	return nil
}

// Terminate interrupts the currently ongoing inference or tool call.
func (a *Agent) Terminate() {
	a.gate.Terminate()
}

// Peek returns the last generated message, or an error if there's no history.
func (a *Agent) Peek() (llms.MessageContent, error) {
	return a.sess.Peek()
}

// Pop removes and returns the last generated message from the state. Error if no history.
func (a *Agent) Pop() (llms.MessageContent, error) {
	return a.sess.Pop()
}
