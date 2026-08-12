package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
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
	skills    SkillInfos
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
	cancelFunc context.CancelFunc
	cancelMu   sync.Mutex

	// unfinishedToken is appended to incomplete messages
	unfinishedToken string
}

// AgentOption is an interface that defines a method for applying configuration changes to an agent.
type AgentOption func(*Agent) error

// WithActorType applies the actor type to an agent
func WithActorType(actorType ActorType) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with actor type", "id", a.id, "actorType", actorType)
		a.agentType = actorType
		return nil
	}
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
func WithSkills(skills SkillInfos) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with skills", "id", a.id, "skills", skills)
		a.skills = skills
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
)

// Request represents a request to an agent
type Request struct {
	Content string
}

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
	ActorID   uuid.UUID
	ActorType ActorType

	Content string
	Type    EventType
	End     bool
}

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(opts ...AgentOption) (a *Agent) {
	a = &Agent{
		id:                uuid.New(),
		sysPrompt:         "You are a helpful assistant.",
		chRequests:        make(chan *Request),
		chEvents:          make(chan *Event),
		chDone:            make(chan int),
		ioLock:            new(sync.RWMutex),
		activeProviderKey: "default",
		unfinishedToken:   "[UNFINISHED]",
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
		a.logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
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
	if a.messages == nil {
		return nil, fmt.Errorf("no history available")
	}
	return a.messages, nil
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API.
func (a *Agent) Run() {
	// The LLM client shouldn't be statically created here anymore,
	// but created lazily below inside the loop using current configs,
	// so it can respect SwitchActiveModel.

	// Send the system prompt as the first message to the LLM.
	a.messages = []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, fmt.Sprintf("%s\n\n%s", a.sysPrompt, a.skills)),
	}

	// The main loop for passing user input to the LLM and
	// pass responses from the LLM to the user.
	for {
		select {
		case <-a.chDone:
			return
		case i := <-a.chRequests:
			if i.Content == "" {
				continue
			}

			a.messages = append(
				a.messages,
				llms.TextParts(llms.ChatMessageTypeHuman, i.Content),
			)

			for {
				var fullResponse string

				// Generate on the fly using active configuration
				a.ioLock.RLock()
				// Setup cancelable context for this generation run
				reqCtx, cancel := context.WithCancel(a.ctx)
				a.cancelMu.Lock()
				a.cancelFunc = cancel
				a.cancelMu.Unlock()

				ctx, l := reqCtx, a.logger

				if a.activeProviderCfg == nil {
					l.Error("activeProviderCfg is nil, terminating program")
					os.Exit(1)
				}

				llm := NewCustomOpenAILLM(
					a.activeProviderCfg.APIKey,
					a.activeProviderCfg.BaseURL,
					a.activeModel,
				)
				a.ioLock.RUnlock()

				// Call GenerateContent with the streaming function option and tools
				completion, err := llm.GenerateContent(ctx, a.messages,
					llms.WithTools(fileTools),
					llms.WithStreamingFunc(
						func(ctx context.Context, chunk []byte) error {
							text := string(chunk)
							fullResponse += text

							contentType, _ := ctx.Value(StreamContextKey).(StreamContentType)
							eventType := EventTypeText

							switch contentType {
							case StreamContentTypeToolCall:
								eventType = EventTypeToolCallRequest
							case StreamContentTypeReasoning:
								eventType = EventTypeReasoning
							}

							a.chEvents <- &Event{
								ActorID:   a.id,
								ActorType: a.agentType,
								Type:      eventType,
								Content:   text,
							}
							return nil
						},
					),
				)

				a.cancelMu.Lock()
				a.cancelFunc = nil
				a.cancelMu.Unlock()

				if err != nil {
					l.Error(err.Error())
					if errors.Is(err, context.Canceled) {
						if fullResponse != "" {
							fullResponse += a.unfinishedToken
							a.messages = append(a.messages, llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
						}
					}
					a.chEvents <- &Event{
						ActorID:   a.id,
						ActorType: a.agentType,
						Type:      EventTypeText,
						Content:   fmt.Sprintf("[Error: %s]", err),
						End:       true,
					}
					break // break inner loop, let user try again
				}

				choice := completion.Choices[0]

				// Append normal text response if generated
				if fullResponse != "" {
					a.messages = append(a.messages, llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
				}

				// If no tools were called, we are done with this turn
				if len(choice.ToolCalls) == 0 {
					a.chEvents <- &Event{
						ActorID:   a.id,
						ActorType: a.agentType,
						Type:      EventTypeOperation,
						End:       true,
					}
					break
				}

				// Add the tool call to history
				a.messages = append(a.messages, llms.MessageContent{
					Role: llms.ChatMessageTypeAI,
					Parts: []llms.ContentPart{
						llms.ToolCall{
							ID:           choice.ToolCalls[0].ID,
							Type:         choice.ToolCalls[0].Type,
							FunctionCall: choice.ToolCalls[0].FunctionCall,
						},
					},
				})

				// Let user know execution is happening
				a.chEvents <- &Event{
					ActorID:   a.id,
					ActorType: a.agentType,
					Type:      EventTypeToolCallResponse,
					Content:   fmt.Sprintf("[Executing Tool: %s(%v)]", choice.ToolCalls[0].FunctionCall.Name, choice.ToolCalls[0].FunctionCall.Arguments),
				}

				// Execute tool
				toolResult, err := executeTool(ctx, choice.ToolCalls[0])
				if err != nil {
					toolResult = fmt.Sprintf("[Error executing tool: %v]", err)
				} else if toolResult == "" {
					toolResult = "[No output or error from tool. Success]"
				}

				// Provide result to LLM
				a.messages = append(a.messages, llms.MessageContent{
					Role: llms.ChatMessageTypeTool,
					Parts: []llms.ContentPart{
						llms.ToolCallResponse{
							ToolCallID: choice.ToolCalls[0].ID,
							Name:       choice.ToolCalls[0].FunctionCall.Name,
							Content:    toolResult,
						},
					},
				})
			}
		}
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
	if len(a.messages) == 0 {
		return llms.MessageContent{}, fmt.Errorf("no messages to peek")
	}
	return a.messages[len(a.messages)-1], nil
}

// Pop removes and returns the last generated message from the state. Error if no history.
func (a *Agent) Pop() (llms.MessageContent, error) {
	if len(a.messages) == 0 {
		return llms.MessageContent{}, fmt.Errorf("no messages to pop")
	}
	lastItem := a.messages[len(a.messages)-1]
	a.messages = a.messages[:len(a.messages)-1]
	return lastItem, nil
}
