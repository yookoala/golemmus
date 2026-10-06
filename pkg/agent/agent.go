package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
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

	// Unique identifier for the agent, useful for logging and tracking.
	id uuid.UUID

	// Type of the agent, which can be used to differentiate between different kinds of agents.
	agentType ActorType

	// basic fields for the agent

	ctx       context.Context
	appConfig *config.Config
	db        *db.DB
	logger    *slog.Logger
	sysPrompt string
	skills    tool.SkillInfos
	tools     *tool.Registry
	firstMsg  string

	messages []llms.MessageContent

	// Provider tracking
	activeProviderKey string
	activeProviderCfg *provider.ProviderConfig
	activeModel       string

	// channels for communication between the agent and its caller (user or other agent).

	// chRequests is the channel for receiving input messages from the caller.
	chRequests chan *Request

	// chEvents is the channel for sending side effects (like chat response, tool calls
	// or reasoning) to observer(s).
	chEvents chan *Event

	// chDone is the channel for signaling that the agent has completed its operations and is ready to exit.
	chDone chan int

	// ioLock is the RWMutex used to synchronize access to the
	// ioLock of LLM outputs.
	ioLock *sync.RWMutex

	// cancelFunc is used to cancel ongoing LLM generation.
	cancelFunc     context.CancelFunc
	cancelMu       sync.Mutex
	monitorOptions TurnMonitorOptions
	lastPingMu     sync.Mutex
	lastPingAt     time.Time
	pingInFlight   atomic.Bool

	// unfinishedToken is appended to incomplete messages
	unfinishedToken string

	historyMu             sync.RWMutex
	lastUserIndex         int
	historyVersion        uint64
	conversationCompactor ConversationCompactor
	eventContextMu        sync.RWMutex
	eventTurnID           string
	eventGenerationID     string
}

// AgentOption is an interface that defines a method for applying configuration changes to an agent.
type AgentOption func(*Agent) error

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

type TurnMonitorOptions struct {
	IdleWarningAfter    time.Duration
	PingDelayAfterIdle  time.Duration
	MinimumPingInterval time.Duration
}

func DefaultTurnMonitorOptions() TurnMonitorOptions {
	return TurnMonitorOptions{
		IdleWarningAfter:    10 * time.Second,
		PingDelayAfterIdle:  0,
		MinimumPingInterval: 15 * time.Second,
	}
}

func WithTurnMonitorOptions(options TurnMonitorOptions) AgentOption {
	return func(a *Agent) error {
		if options.IdleWarningAfter <= 0 || options.PingDelayAfterIdle < 0 || options.MinimumPingInterval <= 0 {
			return fmt.Errorf("invalid turn monitor timing options")
		}
		a.monitorOptions = options
		return nil
	}
}

// WithActorType applies the actor type to an agent
func WithActorType(actorType ActorType) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with actor type", "id", a.id, "actorType", actorType)
		a.agentType = actorType
		return nil
	}
}

func (a *Agent) emitEvent(event *Event) {
	a.eventContextMu.RLock()
	if event.TurnID == "" {
		event.TurnID = a.eventTurnID
	}
	if event.GenerationID == "" {
		event.GenerationID = a.eventGenerationID
	}
	a.eventContextMu.RUnlock()
	event.ActorID = a.id
	event.ActorType = a.agentType
	event.OccurredAt = time.Now()
	a.chEvents <- event
}

func (a *Agent) setEventContext(turnID, generationID string) {
	a.eventContextMu.Lock()
	a.eventTurnID = turnID
	a.eventGenerationID = generationID
	a.eventContextMu.Unlock()
}

// WithAppConfig applies the global app configuration to the agent
func WithAppConfig(appConfig *config.Config) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with app config", "id", a.id)
		a.appConfig = appConfig

		if appConfig != nil {
			a.activeProviderKey = appConfig.DefaultProvider
			// Set the default model from the active provider if config exists
			if p, ok := appConfig.Providers[appConfig.DefaultProvider]; ok {
				a.activeModel = p.Model
				a.activeProviderCfg = &p
			}
		}

		return nil
	}
}

// WithLogger would apply a logger to an agent
func WithLogger(logger *slog.Logger) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with logger", "id", a.id, "logger", logger)
		a.logger = logger
		return nil
	}
}

// WithSystemPrompt would apply a system prompt to an agent
func WithSystemPrompt(prompt string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with system prompt", "id", a.id, "prompt", prompt)
		a.sysPrompt = prompt
		return nil
	}
}

// WithUnfinishedToken sets the special token to append to interrupted generations
func WithUnfinishedToken(token string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with unfinished token", "id", a.id, "token", token)
		a.unfinishedToken = token
		return nil
	}
}

// WithContext would apply a context to an agent
func WithContext(ctx context.Context) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with context", "id", a.id, "context", ctx)
		a.ctx = ctx
		return nil
	}
}

// WithFirstMessage would apply a first message to an agent
func WithFirstMessage(message string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with first message", "id", a.id, "message", message)
		a.firstMsg = message
		return nil
	}
}

// WithSkills would apply a list of skills to an agent
func WithSkills(skills tool.SkillInfos) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with skills", "id", a.id, "skills", skills)
		a.skills = skills
		return nil
	}
}

// WithTools applies a custom tool registry to an agent.
func WithTools(registry *tool.Registry) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with tools", "id", a.id)
		a.tools = registry
		return nil
	}
}

func WithConversationCompactor(compactor ConversationCompactor) AgentOption {
	return func(a *Agent) error {
		if compactor == nil {
			return fmt.Errorf("conversation compactor cannot be nil")
		}
		a.conversationCompactor = compactor
		return nil
	}
}

// WithDB applies the database connection to the agent
func WithDB(database *db.DB) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with db", "id", a.id)
		a.db = database
		return nil
	}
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
	Kind    RequestKind
	Content string
	TurnID  string
}

type RequestKind string

const (
	RequestKindUser    RequestKind = "user"
	RequestKindCompact RequestKind = "compact"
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
	ActorID         uuid.UUID
	ActorType       ActorType
	TurnID          string
	GenerationID    string
	GenerationState GenerationState
	ToolCall        *ToolCallEvent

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
	Result    string
	Error     string
	State     ToolCallState
}

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(opts ...AgentOption) (a *Agent) {
	a = &Agent{
		id:                uuid.New(),
		sysPrompt:         "You are a helpful assistant.",
		lastUserIndex:     -1,
		chRequests:        make(chan *Request),
		chEvents:          make(chan *Event),
		chDone:            make(chan int),
		ioLock:            new(sync.RWMutex),
		activeProviderKey: "default",
		unfinishedToken:   "[UNFINISHED]",
		monitorOptions:    DefaultTurnMonitorOptions(),
	}

	// Apply the provided configurations to the agent.
	for _, config := range opts {
		if err := config(a); err != nil {
			a.logger.Error("Failed to apply agent config", "error", err)
		}
	}

	// Ensure some of the fields exists for agent to proper function.
	if a.ctx == nil {
		a.ctx = context.Background()
	}
	if a.logger == nil {
		a.logger = slog.Default()
	}
	if a.tools == nil {
		if a.skills != nil {
			a.tools = tool.NewRegistry(tool.AllToolsWithSkills(a.skills)...)
		} else {
			a.tools = tool.NewRegistry(tool.AllTools()...)
		}
	}
	return
}

// SetSystemPrompt sets the system prompt for the agent, which is used to
// guide the behavior of the LLM for the agent.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.sysPrompt = prompt
}

// ListAllModels queries all active providers and groups models into a single list
func (a *Agent) ListAllModels() []ModelInfo {
	if a.appConfig == nil || len(a.appConfig.Providers) == 0 {
		return nil
	}

	var results []ModelInfo

	// Loop over providers to get models
	for key, provConf := range a.appConfig.Providers {
		// If models are hardcoded:
		if len(provConf.Models) > 0 {
			for _, m := range provConf.Models {
				results = append(results, ModelInfo{
					ID:           m,
					ProviderKey:  key,
					ProviderName: provConf.Name,
					IsActive:     a.activeProviderKey == key && a.activeModel == m,
				})
			}
		} else {
			// Query the actual models array via Provider Index
			if provType, exists := provider.Index.Get(provConf.Type); exists {
				fetchedModels, err := provType.GetModelIds(&provConf)
				if err == nil && len(fetchedModels) > 0 {
					for _, m := range fetchedModels {
						results = append(results, ModelInfo{
							ID:           m,
							ProviderKey:  key,
							ProviderName: provConf.Name,
							IsActive:     a.activeProviderKey == key && a.activeModel == m,
						})
					}
					continue // move onto next provider
				}
			}

			// Fallback: Defaulting to the configured main model for this provider if fetching fails
			if provConf.Model != "" {
				results = append(results, ModelInfo{
					ID:           provConf.Model,
					ProviderKey:  key,
					ProviderName: provConf.Name,
					IsActive:     a.activeProviderKey == key && a.activeModel == provConf.Model,
				})
			}
		}
	}

	// Sort by Usage Count first (if DB is present), then Alphabetically
	var usageCounts map[string]int
	if a.db != nil {
		usageCounts, _ = a.db.GetChoiceCounts("model")
	}

	sort.Slice(results, func(i, j int) bool {
		// usage count sorting
		if usageCounts != nil {
			keyI := fmt.Sprintf("%s::%s", results[i].ProviderKey, results[i].ID)
			keyJ := fmt.Sprintf("%s::%s", results[j].ProviderKey, results[j].ID)

			countI := usageCounts[keyI]
			countJ := usageCounts[keyJ]

			if countI != countJ {
				return countI > countJ // descending
			}
		}

		// alphabetical tie-breaker
		if results[i].ProviderName == results[j].ProviderName {
			return results[i].ID < results[j].ID
		}
		return results[i].ProviderName < results[j].ProviderName
	})

	return results
}

// RestoreLastModel loads the most recent model selected by the user.
// Uses DB history if available, ignores error if the DB fails to read.
func (a *Agent) RestoreLastModel() {
	if a.db != nil {
		lastSelection, err := a.db.GetLastChoice("model")
		if err == nil && lastSelection != nil {
			a.SwitchActiveModel(lastSelection.Provider, lastSelection.ChoiceID)
		}
	}
}

// SwitchActiveModel changes the active configuration settings
func (a *Agent) SwitchActiveModel(providerKey, modelID string) error {
	a.ioLock.Lock()
	defer a.ioLock.Unlock()

	// If switching to the same model on the same provider, do nothing
	if a.activeProviderKey == providerKey && a.activeModel == modelID {
		return nil
	}

	// Fetch config for new provider
	newProvider, exists := a.appConfig.Providers[providerKey]
	if !exists {
		return fmt.Errorf("provider %s not found", providerKey)
	}

	// Process unloading of previous model if self management is true
	if a.activeProviderCfg != nil && a.activeModel != "" && a.activeProviderCfg.ModelSelfManagement {
		if provType, ok := provider.Index.Get(a.activeProviderCfg.Type); ok {
			err := provType.UnloadModel(a.activeProviderCfg, a.activeModel)
			if err != nil {
				a.logger.Warn("Failed to unload previous model", "provider", a.activeProviderCfg.Type, "model", a.activeModel, "error", err)
			}
		}
	}

	// Process loading of new model if self management is true
	if newProvider.ModelSelfManagement {
		if provType, ok := provider.Index.Get(newProvider.Type); ok {
			err := provType.LoadModel(&newProvider, modelID)
			if err != nil {
				a.logger.Warn("Failed to load new model", "provider", newProvider.Type, "model", modelID, "error", err)
			}
		}
	}

	a.activeProviderKey = providerKey
	a.activeProviderCfg = &newProvider
	a.activeModel = modelID

	if a.db != nil {
		if err := a.db.RecordChoice("model", modelID, providerKey); err != nil {
			a.logger.Error("Failed to record model choice", "error", err)
		}
	}

	return nil
}

func (a *Agent) GetHistory() ([]llms.MessageContent, error) {
	a.historyMu.RLock()
	defer a.historyMu.RUnlock()
	if a.messages == nil {
		return nil, fmt.Errorf("no history available")
	}
	return cloneMessages(a.messages), nil
}

func (a *Agent) historySnapshot() ([]llms.MessageContent, int, uint64) {
	a.historyMu.RLock()
	defer a.historyMu.RUnlock()
	return cloneMessages(a.messages), a.lastUserIndex, a.historyVersion
}

func (a *Agent) appendHistory(message llms.MessageContent) {
	a.historyMu.Lock()
	a.messages = append(a.messages, message)
	a.historyVersion++
	a.historyMu.Unlock()
}

func (a *Agent) appendUserPrompt(content string) {
	a.historyMu.Lock()
	a.messages = append(a.messages, llms.TextParts(llms.ChatMessageTypeHuman, content))
	a.lastUserIndex = len(a.messages) - 1
	a.historyVersion++
	a.historyMu.Unlock()
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API.
func (a *Agent) Run() {
	// The LLM client shouldn't be statically created here anymore,
	// but created lazily below inside the loop using current configs,
	// so it can respect SwitchActiveModel.

	// Send the system prompt as the first message to the LLM.
	a.historyMu.Lock()
	a.messages = []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, fmt.Sprintf("%s\n\n%s", a.sysPrompt, a.skills)),
	}
	a.lastUserIndex = -1
	a.historyVersion++
	a.historyMu.Unlock()

	// The main loop for passing user input to the LLM and
	// pass responses from the LLM to the user.
	for {
		select {
		case <-a.chDone:
			return
		case i := <-a.chRequests:
			turnID := i.TurnID
			if turnID == "" {
				turnID = uuid.NewString()
			}
			a.setEventContext(turnID, "")
			if i.Kind == RequestKindCompact {
				a.compactConversation()
				continue
			}
			if i.Content == "" {
				continue
			}

			a.appendUserPrompt(i.Content)

			recoveryAttempts := 0
			toolFailureAttempts := 0
			for {
				var fullResponse string
				generationID := uuid.NewString()
				a.setEventContext(turnID, generationID)
				a.emitEvent(&Event{Type: EventTypeOperation, GenerationState: GenerationStateStarted})

				// Generate on the fly using active configuration
				a.ioLock.RLock()
				// Setup cancelable context for this generation run
				reqCtx, cancel := context.WithCancel(a.ctx)
				a.cancelMu.Lock()
				a.cancelFunc = cancel
				a.cancelMu.Unlock()
				finishRequest := func() {
					cancel()
					a.cancelMu.Lock()
					a.cancelFunc = nil
					a.cancelMu.Unlock()
				}

				ctx, l := reqCtx, a.logger

				if a.activeProviderCfg == nil {
					l.Error("Active provider is not configured")
					a.ioLock.RUnlock()
					finishRequest()
					a.emitEvent(&Event{Type: EventTypeText, Content: "[Error: active provider is not configured]", Phase: TurnPhaseFailed, GenerationState: GenerationStateFailed, End: true})
					break
				}

				providerConfig := *a.activeProviderCfg
				llm := NewCustomOpenAILLM(
					providerConfig.APIKey,
					providerConfig.BaseURL,
					a.activeModel,
				)
				a.ioLock.RUnlock()
				a.emitEvent(&Event{Type: EventTypeOperation, Phase: TurnPhaseConnecting})
				activity := newInferenceActivity()
				monitorStop := make(chan struct{})
				monitorExited := make(chan struct{})
				go func() {
					defer close(monitorExited)
					a.monitorInference(ctx, monitorStop, activity, &providerConfig)
				}()

				// Call GenerateContent with the streaming function option and tools
				history, _, _ := a.historySnapshot()
				completion, err := llm.GenerateContent(ctx, history,
					llms.WithTools(a.tools.Info()),
					llms.WithStreamingFunc(
						func(ctx context.Context, chunk []byte) error {
							text := string(chunk)

							contentType, _ := ctx.Value(StreamContextKey).(StreamContentType)
							if contentType == StreamContentTypeText {
								fullResponse += text
							}
							eventType := EventTypeText
							phase := TurnPhaseStreamingText

							switch contentType {
							case StreamContentTypeToolCall:
								eventType = EventTypeToolCallRequest
								phase = TurnPhaseStreamingToolCall
							case StreamContentTypeReasoning:
								eventType = EventTypeReasoning
								phase = TurnPhaseStreamingReasoning
							}

							activity.touch()
							a.emitEvent(&Event{Type: eventType, Content: text, Phase: phase})
							return nil
						},
					),
				)
				close(monitorStop)
				<-monitorExited

				if err != nil {
					l.Error("Model generation failed", "model", a.activeModel, "error", err)
					phase := TurnPhaseFailed
					content := fmt.Sprintf("[Error: %s]", err)
					detail := err.Error()
					if errors.Is(err, context.Canceled) {
						phase = TurnPhaseCanceled
						content = "[Turn canceled]"
						detail = "context canceled"
						if fullResponse != "" {
							fullResponse += a.unfinishedToken
							a.appendHistory(llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
						}
					}
					generationState := GenerationStateFailed
					if phase == TurnPhaseCanceled {
						generationState = GenerationStateCanceled
					}
					a.emitEvent(&Event{Type: EventTypeText, Content: content, Phase: phase, Detail: detail, GenerationState: generationState, End: true})
					finishRequest()
					break // break inner loop, let user try again
				}
				if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
					l.Error("Model returned no choices", "model", a.activeModel)
					a.emitEvent(&Event{Type: EventTypeText, Content: "[Error: model returned no choices]", Phase: TurnPhaseFailed, Detail: "model returned no choices", GenerationState: GenerationStateFailed, End: true})
					finishRequest()
					break
				}

				choice := completion.Choices[0]

				if choice.StopReason == "length" || choice.StopReason == "content_filter" {
					detail := fmt.Sprintf("Provider stopped with finish reason %q; no tools executed. Retry with a smaller request or adjust provider limits.", choice.StopReason)
					l.Error("Incomplete model response", "model", a.activeModel, "finish_reason", choice.StopReason)
					a.emitEvent(&Event{Type: EventTypeText, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateIncomplete, End: true})
					finishRequest()
					break
				}
				if err := a.validateToolCalls(choice); err != nil {
					recoveryAttempts++
					l.Error("Invalid model tool call", "model", a.activeModel, "finish_reason", choice.StopReason, "attempt", recoveryAttempts, "error", err)
					detail := fmt.Sprintf("Invalid tool call: %s", err)
					if recoveryAttempts > 2 {
						a.emitEvent(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "; correction limit reached]", Phase: TurnPhaseFailed, Detail: detail + "; correction limit reached", GenerationState: GenerationStateFailed, End: true})
						finishRequest()
						break
					}
					a.emitEvent(&Event{Type: EventTypeError, Content: fmt.Sprintf("[%s; requesting correction %d/2]", detail, recoveryAttempts), Detail: detail, GenerationState: GenerationStateFailed})
					a.appendHistory(llms.TextParts(llms.ChatMessageTypeHuman,
						"Your previous response could not be used: "+err.Error()+". Return a complete structured tool call using the supplied tools, with a function name and JSON object arguments. Do not output arguments alone as text. No tools from that response were executed."))
					finishRequest()
					continue
				}
				a.emitEvent(&Event{Type: EventTypeOperation, GenerationState: GenerationStateSucceeded})
				assistant := llms.MessageContent{Role: llms.ChatMessageTypeAI}
				if choice.Content != "" {
					assistant.Parts = append(assistant.Parts, llms.TextContent{Text: choice.Content})
				}
				for _, call := range choice.ToolCalls {
					assistant.Parts = append(assistant.Parts, call)
				}
				if len(assistant.Parts) > 0 {
					a.appendHistory(assistant)
				}
				if len(choice.ToolCalls) == 0 {
					a.emitEvent(&Event{Type: EventTypeOperation, Phase: TurnPhaseCompleted, End: true})
					finishRequest()
					break
				}
				failedTools := false
				for _, call := range choice.ToolCalls {
					toolName := call.FunctionCall.Name
					callEvent := &ToolCallEvent{CallID: call.ID, Name: toolName, Arguments: call.FunctionCall.Arguments, State: ToolCallStateStarted}
					a.emitEvent(&Event{Type: EventTypeToolCallResponse, Content: fmt.Sprintf("[Executing tool: %s; call ID: %s]", toolName, call.ID), Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: callEvent})
					var toolResult string
					toolErr := ctx.Err()
					if toolErr == nil {
						toolResult, toolErr = a.tools.UseWithDiagnostics(ctx, toolName, call.FunctionCall.Arguments)
					} else {
						encoded, _ := json.Marshal(map[string]string{"status": "error", "error": "tool skipped: " + toolErr.Error()})
						toolResult = string(encoded)
					}
					if toolErr != nil {
						failedTools = true
						l.Error("Tool execution failed", "tool", toolName, "call_id", call.ID, "error", toolErr)
						outcome := *callEvent
						outcome.State = ToolCallStateFailed
						if errors.Is(toolErr, context.Canceled) {
							outcome.State = ToolCallStateCanceled
						}
						outcome.Result = toolResult
						outcome.Error = toolErr.Error()
						a.emitEvent(&Event{Type: EventTypeError, Content: fmt.Sprintf("[Tool %s failed; call ID: %s: %s]", toolName, call.ID, toolErr), Phase: TurnPhaseExecutingTool, Detail: toolErr.Error(), ToolCall: &outcome})
					} else {
						outcome := *callEvent
						outcome.State = ToolCallStateSucceeded
						outcome.Result = toolResult
						a.emitEvent(&Event{Type: EventTypeOperation, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: &outcome})
					}
					a.appendHistory(llms.MessageContent{
						Role:  llms.ChatMessageTypeTool,
						Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: call.ID, Name: toolName, Content: toolResult}},
					})
				}
				if ctx.Err() != nil {
					detail := ctx.Err().Error()
					finishRequest()
					a.emitEvent(&Event{Type: EventTypeError, Content: "[Turn canceled: " + detail + "]", Phase: TurnPhaseCanceled, Detail: detail, End: true})
					break
				}
				finishRequest()
				if failedTools {
					toolFailureAttempts++
				} else {
					toolFailureAttempts = 0
				}
				if toolFailureAttempts >= 3 {
					detail := "Tools failed in three consecutive responses; stopping to prevent an error loop. Check the tool errors above before retrying."
					l.Error("Tool recovery limit reached", "model", a.activeModel)
					a.emitEvent(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, End: true})
					break
				}
				a.emitEvent(&Event{Type: EventTypeOperation, Phase: TurnPhaseWaitingForModel})
			}
		}
	}
}

func (a *Agent) compactConversation() {
	ctx, cancel := context.WithCancel(a.ctx)
	a.cancelMu.Lock()
	a.cancelFunc = cancel
	a.cancelMu.Unlock()
	defer func() {
		cancel()
		a.cancelMu.Lock()
		a.cancelFunc = nil
		a.cancelMu.Unlock()
	}()

	history, lastUserIndex, version := a.historySnapshot()
	if lastUserIndex <= 0 || lastUserIndex >= len(history) || history[lastUserIndex].Role != llms.ChatMessageTypeHuman {
		a.emitCompactionEnd(TurnPhaseCompacted, "[Nothing to compact]", "no tracked user prompt")
		return
	}
	originalSystem, input, err := segmentConversation(history, lastUserIndex)
	if err != nil {
		a.emitCompactionEnd(TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}
	if len(input.BeforeLastUser) == 0 && len(input.AfterLastUser) == 0 {
		a.emitCompactionEnd(TurnPhaseCompacted, "[Nothing to compact]", "no messages to summarize")
		return
	}

	a.ioLock.RLock()
	compactor := a.conversationCompactor
	var providerConfig *provider.ProviderConfig
	model := a.activeModel
	useDefaultCompactor := compactor == nil
	if a.activeProviderCfg != nil {
		configCopy := *a.activeProviderCfg
		providerConfig = &configCopy
	}
	a.ioLock.RUnlock()
	if compactor == nil {
		if providerConfig == nil {
			err = errors.New("active provider is not configured")
		} else {
			compactor = newLLMConversationCompactor(*providerConfig, model)
		}
	}
	if err != nil {
		a.emitCompactionEnd(TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}

	activity := newInferenceActivity()
	input.Progress = func(stage CompactionStage) {
		activity.touch()
		detail := string(stage)
		content := "[Compacting recent work]"
		if stage == CompactionStagePriorContext {
			content = "[Compacting prior context]"
		}
		a.emitEvent(&Event{Type: EventTypeOperation, Content: content, Phase: TurnPhaseCompacting, Detail: detail})
	}
	monitorStop := make(chan struct{})
	monitorExited := make(chan struct{})
	if useDefaultCompactor && providerConfig != nil {
		go func() {
			defer close(monitorExited)
			a.monitorInference(ctx, monitorStop, activity, providerConfig)
		}()
	} else {
		close(monitorExited)
	}
	result, err := compactor.Compact(ctx, input)
	close(monitorStop)
	<-monitorExited
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		phase, content := TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]"
		if errors.Is(err, context.Canceled) {
			phase, content = TurnPhaseCanceled, "[Compaction canceled]"
		}
		a.emitCompactionEnd(phase, content, err.Error())
		return
	}

	compacted, compactedLastUserIndex, err := assembleCompactedHistory(originalSystem, input, result)
	if err != nil {
		a.emitCompactionEnd(TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}
	if ctx.Err() != nil {
		err = ctx.Err()
		a.emitCompactionEnd(TurnPhaseCanceled, "[Compaction canceled]", err.Error())
		return
	}

	a.historyMu.Lock()
	if a.historyVersion != version {
		a.historyMu.Unlock()
		err = errors.New("conversation changed while compaction was running")
		a.emitCompactionEnd(TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}
	a.messages = compacted
	a.lastUserIndex = compactedLastUserIndex
	a.historyVersion++
	a.historyMu.Unlock()
	a.emitCompactionEnd(TurnPhaseCompacted, "[Conversation compacted]", "")
}

func (a *Agent) emitCompactionEnd(phase TurnPhase, content, detail string) {
	typeOfEvent := EventTypeOperation
	if phase == TurnPhaseFailed || phase == TurnPhaseCanceled {
		typeOfEvent = EventTypeError
	}
	a.emitEvent(&Event{Type: typeOfEvent, Content: content, Phase: phase, Detail: detail, End: true})
}

func (a *Agent) validateToolCalls(choice *llms.ContentChoice) error {
	if len(choice.ToolCalls) == 0 {
		if choice.StopReason == "tool_calls" || choice.StopReason == "function_call" {
			return errors.New("provider reported a tool call but supplied no structured calls")
		}
		if a.isToolArgumentText(choice.Content) {
			return errors.New("provider returned tool-shaped arguments as ordinary text, without a structured tool name or call ID")
		}
		return nil
	}
	ids := make(map[string]bool)
	for index := range choice.ToolCalls {
		call := &choice.ToolCalls[index]
		if strings.TrimSpace(call.ID) == "" || ids[call.ID] {
			return fmt.Errorf("call %d has a missing or duplicate call ID", index+1)
		}
		ids[call.ID] = true
		if call.Type != "function" || call.FunctionCall == nil || strings.TrimSpace(call.FunctionCall.Name) == "" {
			return fmt.Errorf("call %q is missing a function name or has an unsupported type", call.ID)
		}
		if _, ok := a.tools.Get(call.FunctionCall.Name); !ok {
			lower := strings.ToLower(call.FunctionCall.Name)
			if _, ok := a.tools.Get(lower); !ok {
				return fmt.Errorf("call %q names unknown tool %q", call.ID, call.FunctionCall.Name)
			}
			call.FunctionCall.Name = lower
		}
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(call.FunctionCall.Arguments), &args); err != nil || args == nil {
			return fmt.Errorf("call %q (%s) arguments must be a complete JSON object", call.ID, call.FunctionCall.Name)
		}
	}
	return nil
}

func (a *Agent) isToolArgumentText(content string) bool {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &args) != nil || len(args) == 0 {
		return false
	}
	for _, info := range a.tools.Info() {
		encoded, err := json.Marshal(info.Function.Parameters)
		if err != nil {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if json.Unmarshal(encoded, &schema) != nil || len(schema.Required) == 0 {
			continue
		}
		matches := true
		for key := range args {
			if _, ok := schema.Properties[key]; !ok {
				matches = false
			}
		}
		for _, key := range schema.Required {
			if _, ok := args[key]; !ok {
				matches = false
			}
		}
		if matches {
			return true
		}
	}
	return false
}

type inferenceActivity struct {
	mu      sync.Mutex
	version uint64
	last    time.Time
	changed chan struct{}
}

func newInferenceActivity() *inferenceActivity {
	return &inferenceActivity{last: time.Now(), changed: make(chan struct{}, 1)}
}

func (activity *inferenceActivity) touch() {
	activity.mu.Lock()
	activity.version++
	activity.last = time.Now()
	activity.mu.Unlock()
	select {
	case activity.changed <- struct{}{}:
	default:
	}
}

func (activity *inferenceActivity) snapshot() (uint64, time.Time) {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	return activity.version, activity.last
}

func (activity *inferenceActivity) emitIfUnchanged(version uint64, emit func()) bool {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	if activity.version != version {
		return false
	}
	emit()
	return true
}

func (a *Agent) monitorInference(ctx context.Context, stopped <-chan struct{}, activity *inferenceActivity, cfg *provider.ProviderConfig) {
	options := a.monitorOptions
	timer := time.NewTimer(options.IdleWarningAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopped:
			return
		case <-activity.changed:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(options.IdleWarningAfter)
		case <-timer.C:
			if ctx.Err() != nil || channelClosed(stopped) {
				return
			}
			version, lastActivity := activity.snapshot()
			a.emitEvent(&Event{
				Type:   EventTypeOperation,
				Phase:  TurnPhaseNoRecentActivity,
				Detail: time.Since(lastActivity).Round(time.Second).String(),
			})
			if options.PingDelayAfterIdle > 0 {
				delay := time.NewTimer(options.PingDelayAfterIdle)
				select {
				case <-ctx.Done():
					delay.Stop()
					return
				case <-stopped:
					delay.Stop()
					return
				case <-delay.C:
				}
			}
			if !a.reserveProviderPing(time.Now(), options.MinimumPingInterval) {
				return
			}
			a.emitEvent(&Event{Type: EventTypeOperation, Phase: TurnPhaseCheckingProvider})
			result := make(chan error, 1)
			// ProviderType.Ping has no context; built-in clients bound this request with a 10-second timeout.
			go func() {
				defer a.pingInFlight.Store(false)
				result <- a.pingProvider(cfg)
			}()
			select {
			case <-ctx.Done():
				return
			case <-stopped:
				return
			case pingErr := <-result:
				if ctx.Err() != nil || channelClosed(stopped) {
					return
				}
				activity.emitIfUnchanged(version, func() {
					phase := TurnPhaseProviderReachable
					detail := "provider accepted a new health request"
					if pingErr != nil {
						phase, detail = TurnPhaseProviderUnavailable, pingErr.Error()
					}
					a.emitEvent(&Event{Type: EventTypeOperation, Phase: phase, Detail: detail})
				})
				return
			}
		}
	}
}

func (a *Agent) reserveProviderPing(now time.Time, minimumInterval time.Duration) bool {
	if !a.pingInFlight.CompareAndSwap(false, true) {
		return false
	}
	a.lastPingMu.Lock()
	defer a.lastPingMu.Unlock()
	if !a.lastPingAt.IsZero() && now.Sub(a.lastPingAt) < minimumInterval {
		a.pingInFlight.Store(false)
		return false
	}
	a.lastPingAt = now
	return true
}

func (a *Agent) pingProvider(cfg *provider.ProviderConfig) error {
	if cfg == nil {
		return errors.New("active provider is not configured")
	}
	providerType, ok := provider.Index.Get(cfg.Type)
	if !ok {
		return fmt.Errorf("provider type %q is not registered", cfg.Type)
	}
	return providerType.Ping(cfg)
}

func channelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Receive waits for a message from the agent.
func (a *Agent) Receive() (*Event, error) {
	select {
	case <-a.chDone:
		return nil, fmt.Errorf("agent is done")
	case o := <-a.chEvents:
		return o, nil
	}
}

// Send sends a message to the agent.
func (a *Agent) Send(req *Request) error {
	select {
	case <-a.chDone:
		return fmt.Errorf("agent is done")
	case a.chRequests <- req:
		return nil
	}
}

// Exit signals the agent to stop its main loop and exit gracefully.
func (a *Agent) Exit() error {
	close(a.chDone)
	return nil
}

// Terminate interrupts the currently ongoing inference or tool call.
func (a *Agent) Terminate() {
	a.cancelMu.Lock()
	defer a.cancelMu.Unlock()
	if a.cancelFunc != nil {
		a.cancelFunc()
	}
}

// Peek returns the last generated message, or an error if there's no history.
func (a *Agent) Peek() (llms.MessageContent, error) {
	a.historyMu.RLock()
	defer a.historyMu.RUnlock()
	if len(a.messages) == 0 {
		return llms.MessageContent{}, fmt.Errorf("no messages to peek")
	}
	return cloneMessages(a.messages[len(a.messages)-1:])[0], nil
}

// Pop removes and returns the last generated message from the state. Error if no history.
func (a *Agent) Pop() (llms.MessageContent, error) {
	a.historyMu.Lock()
	defer a.historyMu.Unlock()
	if len(a.messages) == 0 {
		return llms.MessageContent{}, fmt.Errorf("no messages to pop")
	}
	lastItem := cloneMessages(a.messages[len(a.messages)-1:])[0]
	a.messages = a.messages[:len(a.messages)-1]
	if a.lastUserIndex >= len(a.messages) {
		a.lastUserIndex = -1
	}
	a.historyVersion++
	return lastItem, nil
}
