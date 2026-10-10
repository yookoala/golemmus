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
	"github.com/yookoala/golemmus/pkg/model"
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

	// Unique identifier for the agent, useful for logging and tracking. The
	// actor identity is generated here; the actor role is definition policy.
	id uuid.UUID

	// definition is the construction-time policy: system prompt, configured
	// skills, actor role, default model identity, unfinished-message policy,
	// tool capability policy, and turn-monitor timings. definitionMu guards the
	// policy that has a controlled update path after construction.
	definition AgentDefinition

	// definitionMu guards a.definition against the controlled updates that exist
	// after construction (SetSystemPrompt, and options applied to a live agent).
	definitionMu sync.RWMutex

	// dependencies are the operational resources the agent runs with: logger,
	// root context, provider configuration, storage ports, the instantiated tool
	// registry, the compactor, and the canonical session directory.
	dependencies agentDependencies

	// firstMsg is startup-adapter input: the first user prompt a caller hands
	// the agent at construction. It is not definition policy, and it never
	// triggers a turn by itself.
	firstMsg string

	// Provider tracking
	activeProviderKey string
	activeProviderCfg *provider.ProviderConfig
	activeModel       string

	// channels for communication between the agent and its caller (user or other agent).

	// chRequests is the channel for receiving input messages from the caller.
	chRequests               chan *Request
	chCommands               chan *Request
	commandWorkers           chan struct{}
	modelSelectionMu         sync.Mutex
	modelSelectionDispatchMu sync.Mutex
	modelSelectionOrder      uint64
	nextModelSelectionOrder  uint64
	modelSelectionResults    map[uint64]modelSelectionCompletion
	sessionSelectionMu       sync.Mutex
	pendingSessionSelections map[string]sessionSelectionState

	// events is the hub that owns subscriber registration, delivery queues,
	// ordered dispatch, and closure. The agent keeps no subscriber maps or
	// queues of its own; Receive and Subscribe forward to the hub.
	events *EventHub

	// chDone is the channel for signaling that the agent has completed its operations and is ready to exit.
	chDone   chan int
	exitOnce sync.Once

	// operations is the single owner of this agent's operation exclusivity:
	// the active-operation slot, the pending model-install slot, the
	// model-selection barrier, and cancellation of the active operation. No
	// feature locks or mutates scheduling state of its own; each one acquires a
	// handle from this controller first.
	operations *OperationController

	// ioLock is the RWMutex used to synchronize access to the
	// ioLock of LLM outputs.
	ioLock *sync.RWMutex

	lastPingMu   sync.Mutex
	lastPingAt   time.Time
	pingInFlight atomic.Bool

	// history owns the mutable model-history state: the message slice, the
	// last-user index, the mutation version, and the mutation subscribers. No
	// history mutation happens outside it; Agent keeps forwarding methods so
	// existing callers are unchanged.
	history *ConversationHistory
}

// AgentOption applies one configuration change to an agent. Each option writes
// its value to the agent definition when the value is construction policy, and
// to the agent dependencies when it is an operational resource.
type AgentOption func(*Agent) error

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

// validate reports whether the timings can drive a monitor. It is the single
// rule for turn-monitor policy: the option refuses invalid values and the
// composed definition reports them if they ever appear.
func (o TurnMonitorOptions) validate() error {
	if o.IdleWarningAfter <= 0 || o.PingDelayAfterIdle < 0 || o.MinimumPingInterval <= 0 {
		return fmt.Errorf("invalid turn monitor timing options")
	}
	return nil
}

func WithTurnMonitorOptions(options TurnMonitorOptions) AgentOption {
	return func(a *Agent) error {
		if err := options.validate(); err != nil {
			return err
		}
		a.updateDefinition(func(definition *AgentDefinition) { definition.Monitor = options })
		return nil
	}
}

// WithActorType applies the actor type to an agent
func WithActorType(actorType ActorType) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with actor type", "id", a.id, "actorType", actorType)
		a.updateDefinition(func(definition *AgentDefinition) { definition.ActorRole = actorType })
		return nil
	}
}

// WithAppConfig applies the global app configuration to the agent
func WithAppConfig(appConfig *config.Config) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with app config", "id", a.id)
		a.dependencies.AppConfig = appConfig

		if appConfig != nil {
			// The configured default provider and model are definition policy.
			// Which model is active now stays mutable runtime state.
			identity := model.Ref{ProviderKey: appConfig.DefaultProvider}
			if p, ok := appConfig.Providers[appConfig.DefaultProvider]; ok {
				identity.ID = p.Model
			}
			a.updateDefinition(func(definition *AgentDefinition) { definition.DefaultModel = identity })
			a.initializeActiveModel()
		}

		return nil
	}
}

// WithLogger would apply a logger to an agent. A nil logger is refused in favor
// of the process default, so an agent's dependencies never hold an
// uninitialized logger.
func WithLogger(logger *slog.Logger) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with logger", "id", a.id, "logger", logger)
		if logger == nil {
			logger = slog.Default()
		}
		a.dependencies.Logger = logger
		return nil
	}
}

// WithSystemPrompt would apply a system prompt to an agent
func WithSystemPrompt(prompt string) AgentOption {
	return func(a *Agent) error {
		a.SetSystemPrompt(prompt)
		return nil
	}
}

// WithUnfinishedToken sets the special token to append to interrupted generations
func WithUnfinishedToken(token string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with unfinished token", "id", a.id, "token", token)
		a.updateDefinition(func(definition *AgentDefinition) { definition.UnfinishedToken = token })
		return nil
	}
}

// WithContext would apply a context to an agent
func WithContext(ctx context.Context) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with context", "id", a.id, "context", ctx)
		a.dependencies.Context = ctx
		return nil
	}
}

// WithFirstMessage would apply a first message to an agent. The message is
// startup-adapter input for the caller's first turn; it is not definition policy
// and it never dispatches a turn on its own.
func WithFirstMessage(message string) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with first message", "id", a.id, "message", message)
		a.firstMsg = message
		return nil
	}
}

// WithSkills would apply a list of skills to an agent. The map is copied, so
// later edits to the caller's map cannot change the agent's definition.
func WithSkills(skills tool.SkillInfos) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with skills", "id", a.id, "skills", skills)
		copied := copySkills(skills)
		a.updateDefinition(func(definition *AgentDefinition) {
			definition.Skills = copied
			definition.ToolPolicy.SkillTools = copied != nil
		})
		return nil
	}
}

// WithTools applies a custom tool registry to an agent. The registry is an
// operational dependency; the definition only records that the capability set
// came from the caller.
func WithTools(registry *tool.Registry) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with tools", "id", a.id)
		a.dependencies.Tools = registry
		custom := registry != nil
		a.updateDefinition(func(definition *AgentDefinition) { definition.ToolPolicy.CustomRegistry = custom })
		return nil
	}
}

func WithConversationCompactor(compactor ConversationCompactor) AgentOption {
	return func(a *Agent) error {
		if compactor == nil {
			return fmt.Errorf("conversation compactor cannot be nil")
		}
		a.dependencies.Compactor = compactor
		return nil
	}
}

// WithSessionStore applies the store that persists conversation sessions
// and their leases. An agent without a session store still runs turns but
// offers, restores, and saves no sessions.
func WithSessionStore(store session.Store) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with session store", "id", a.id)
		a.dependencies.Sessions = store
		return nil
	}
}

// WithModelPreferences applies the store that persists the user's model
// selections. It is injected independently of the agent's other storage
// dependencies: an agent without a preference store still switches models, but
// records no selection and restores none.
func WithModelPreferences(store model.PreferenceStore) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with model preferences", "id", a.id)
		a.dependencies.ModelPreferences = store
		return nil
	}
}

func WithSessionDirectory(canonicalDirectory string) AgentOption {
	return func(a *Agent) error {
		a.dependencies.SessionDirectory = canonicalDirectory
		return nil
	}
}

// Request represents a request to an agent
type Request struct {
	Kind                RequestKind
	Content             string
	TurnID              string
	ID                  string
	Command             *UserCommand
	modelSelectionOrder uint64
	modelSelectionToken uint64
	modelSelectionAsync bool
}

type RequestKind string

const (
	RequestKindUser    RequestKind = "user"
	RequestKindCommand RequestKind = "user_command"
)

// NewAgent creates a new Agent instance with the provided context, configuration,
// and logger.
func NewAgent(opts ...AgentOption) (a *Agent) {
	a = &Agent{
		id:                       uuid.New(),
		definition:               defaultAgentDefinition(),
		dependencies:             agentDependencies{Logger: slog.Default()},
		history:                  newConversationHistory(),
		chRequests:               make(chan *Request),
		chCommands:               make(chan *Request, 32),
		commandWorkers:           make(chan struct{}, 4),
		nextModelSelectionOrder:  1,
		modelSelectionResults:    make(map[uint64]modelSelectionCompletion),
		pendingSessionSelections: make(map[string]sessionSelectionState),
		chDone:                   make(chan int),
		ioLock:                   new(sync.RWMutex),
		activeProviderKey:        DefaultProviderKey,
	}

	// Apply the provided configurations to the agent. The safe default logger is
	// resolved before any option runs, so a rejected option is always reported
	// through a logger that exists.
	for _, config := range opts {
		if err := config(a); err != nil {
			a.dependencies.Logger.Error("Failed to apply agent config", "error", err)
		}
	}

	// The event hub reports delivery disconnections through the agent's
	// resolved logger.
	a.events = newEventHub(a.chDone, a.dependencies.Logger)

	// Ensure some of the dependencies exists for agent to proper function.
	// a.dependencies.Logger needs no fallback: NewAgent seeds the process default
	// before any option runs, and WithLogger refuses to store nil.
	if a.dependencies.Context == nil {
		a.dependencies.Context = context.Background()
	}
	// The operation controller owns per-agent scheduling, and its handles derive
	// from the agent's resolved root context. Model-install work runs through the
	// agent's executor, never under the controller lock.
	a.operations = newOperationController(a.dependencies.Context, a.applyModelSwitch)
	if a.dependencies.Sessions != nil && a.dependencies.SessionDirectory == "" {
		directory, err := session.CanonicalDirectory(".")
		if err != nil {
			a.dependencies.Logger.Error("Failed to resolve session directory", "error", err)
		} else {
			a.dependencies.SessionDirectory = directory
		}
	}
	if a.dependencies.Tools == nil {
		if a.definition.ToolPolicy.SkillTools {
			a.dependencies.Tools = tool.NewRegistry(tool.AllToolsWithSkills(a.definition.Skills)...)
		} else {
			a.dependencies.Tools = tool.NewRegistry(tool.AllTools()...)
		}
	}

	// Report every problem with the composed configuration before the caller can
	// start a goroutine with it. Each reported value keeps the safe default the
	// option refused to replace.
	for _, err := range a.definition.validate() {
		a.dependencies.Logger.Error("Invalid agent definition", "error", err)
	}
	for _, err := range a.dependencies.validate(a.definition) {
		a.dependencies.Logger.Error("Invalid agent dependencies", "error", err)
	}
	return
}

// Definition returns a copy of the agent's construction policy. The copy keeps
// the agent's own skill descriptors out of the caller's reach.
func (a *Agent) Definition() AgentDefinition {
	return a.policy().clone()
}

// policy reads the definition under its lock. The returned value shares the
// agent's skill map with the caller; anything kept longer than the call must be
// cloned.
func (a *Agent) policy() AgentDefinition {
	a.definitionMu.RLock()
	defer a.definitionMu.RUnlock()
	return a.definition
}

// updateDefinition applies one controlled change to the definition. Every
// definition write goes through it, during construction and afterwards.
func (a *Agent) updateDefinition(update func(definition *AgentDefinition)) {
	a.definitionMu.Lock()
	update(&a.definition)
	a.definitionMu.Unlock()
}

// initializeActiveModel seeds the mutable active-model state from the
// definition's default model identity. The active model stays runtime state;
// the definition only names the configured default.
func (a *Agent) initializeActiveModel() {
	identity := a.policy().DefaultModel

	a.ioLock.Lock()
	defer a.ioLock.Unlock()
	a.activeProviderKey = identity.ProviderKey
	a.activeModel = identity.ID
	a.activeProviderCfg = nil
	if appConfig := a.dependencies.AppConfig; appConfig != nil {
		if providerCfg, ok := appConfig.Providers[appConfig.DefaultProvider]; ok {
			a.activeProviderCfg = &providerCfg
		}
	}
}

// SetSystemPrompt sets the system prompt for the agent, which is used to
// guide the behavior of the LLM for the agent. It updates the definition through
// the controlled path: like the field it replaced, it guides the initialization
// of a fresh history and never rewrites a history that is already initialized
// or restored.
func (a *Agent) SetSystemPrompt(prompt string) {
	slog.Debug("set system prompt", "id", a.id, "prompt", prompt)
	a.updateDefinition(func(definition *AgentDefinition) { definition.SystemPrompt = prompt })
}

// ListAllModels queries all active providers and groups models into a single list
func (a *Agent) ListAllModels() []ModelInfo {
	a.ioLock.RLock()
	appConfig := a.dependencies.AppConfig
	activeProviderKey := a.activeProviderKey
	activeModel := a.activeModel
	preferences := a.dependencies.ModelPreferences
	ctx := a.dependencies.Context
	a.ioLock.RUnlock()
	if appConfig == nil || len(appConfig.Providers) == 0 {
		return nil
	}

	var results []ModelInfo

	// Loop over providers to get models
	for key, provConf := range appConfig.Providers {
		// If models are hardcoded:
		if len(provConf.Models) > 0 {
			for _, m := range provConf.Models {
				results = append(results, ModelInfo{
					ID:           m,
					ProviderKey:  key,
					ProviderName: provConf.Name,
					IsActive:     activeProviderKey == key && activeModel == m,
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
							IsActive:     activeProviderKey == key && activeModel == m,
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
					IsActive:     activeProviderKey == key && activeModel == provConf.Model,
				})
			}
		}
	}

	// Sort by Usage Count first (if a preference store is present), then Alphabetically
	var usageCounts map[model.Ref]int
	if preferences != nil {
		usageCounts, _ = preferences.UsageCounts(ctx)
	}

	sort.Slice(results, func(i, j int) bool {
		// usage count sorting
		if usageCounts != nil {
			countI := usageCounts[model.Ref{ProviderKey: results[i].ProviderKey, ID: results[i].ID}]
			countJ := usageCounts[model.Ref{ProviderKey: results[j].ProviderKey, ID: results[j].ID}]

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
// Uses the injected preference store if there is one, and ignores a read
// failure or an empty history so the configured model stays active.
//
// TODO(010): this is the one model-state mutation that does not hold an
// operation handle. It is startup-only today (Run has not taken intake yet), so
// it cannot overlap a turn, compaction, restore, or install; the model controller
// should acquire the operation boundary here once it can be reached at runtime.
func (a *Agent) RestoreLastModel() {
	a.ioLock.RLock()
	preferences := a.dependencies.ModelPreferences
	ctx := a.dependencies.Context
	a.ioLock.RUnlock()
	if preferences == nil {
		return
	}
	selection, found, err := preferences.LastSelection(ctx)
	if err != nil || !found {
		return
	}
	a.switchActiveModel(selection.Ref.ProviderKey, selection.Ref.ID)
}

// SwitchActiveModel changes the active configuration settings
func (a *Agent) switchActiveModel(providerKey, modelID string) error {
	a.ioLock.Lock()
	defer a.ioLock.Unlock()
	if a.dependencies.AppConfig == nil {
		return fmt.Errorf("application configuration is not available")
	}
	if modelID == "" {
		return fmt.Errorf("model ID is required")
	}

	// If switching to the same model on the same provider, do nothing
	if a.activeProviderKey == providerKey && a.activeModel == modelID {
		return nil
	}

	// Fetch config for new provider
	newProvider, exists := a.dependencies.AppConfig.Providers[providerKey]
	if !exists {
		return fmt.Errorf("provider %s not found", providerKey)
	}
	if len(newProvider.Models) > 0 {
		available := false
		for _, candidate := range newProvider.Models {
			if candidate == modelID {
				available = true
				break
			}
		}
		if !available {
			return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
		}
	} else if newProvider.Model != modelID {
		providerType, ok := provider.Index.Get(newProvider.Type)
		if !ok {
			return fmt.Errorf("provider type %q is not registered", newProvider.Type)
		}
		models, err := providerType.GetModelIds(&newProvider)
		if err != nil {
			return fmt.Errorf("list models for provider %s: %w", providerKey, err)
		}
		available := false
		for _, candidate := range models {
			if candidate == modelID {
				available = true
				break
			}
		}
		if !available {
			return fmt.Errorf("model %s is not available for provider %s", modelID, providerKey)
		}
	}

	var newProviderType provider.ProviderType
	newModelLoaded := false
	if newProvider.ModelSelfManagement {
		var ok bool
		newProviderType, ok = provider.Index.Get(newProvider.Type)
		if !ok {
			return fmt.Errorf("provider type %q is not registered", newProvider.Type)
		}
		if err := newProviderType.LoadModel(&newProvider, modelID); err != nil {
			return fmt.Errorf("load model %s for provider %s: %w", modelID, providerKey, err)
		}
		newModelLoaded = true
	}

	var previousProviderType provider.ProviderType
	previousUnloaded := false
	if a.activeProviderCfg != nil && a.activeModel != "" && a.activeProviderCfg.ModelSelfManagement {
		var ok bool
		previousProviderType, ok = provider.Index.Get(a.activeProviderCfg.Type)
		if !ok {
			if newModelLoaded {
				_ = newProviderType.UnloadModel(&newProvider, modelID)
			}
			return fmt.Errorf("provider type %q is not registered", a.activeProviderCfg.Type)
		}
		if err := previousProviderType.UnloadModel(a.activeProviderCfg, a.activeModel); err != nil {
			rollbackErr := error(nil)
			if newModelLoaded {
				rollbackErr = newProviderType.UnloadModel(&newProvider, modelID)
			}
			return errors.Join(fmt.Errorf("unload model %s for provider %s: %w", a.activeModel, a.activeProviderKey, err), rollbackErr)
		}
		previousUnloaded = true
	}

	if a.dependencies.ModelPreferences != nil {
		if err := a.dependencies.ModelPreferences.Record(a.dependencies.Context, model.Ref{ProviderKey: providerKey, ID: modelID}); err != nil {
			var rollbackErr error
			if previousUnloaded {
				rollbackErr = previousProviderType.LoadModel(a.activeProviderCfg, a.activeModel)
			}
			if newModelLoaded {
				rollbackErr = errors.Join(rollbackErr, newProviderType.UnloadModel(&newProvider, modelID))
			}
			return errors.Join(fmt.Errorf("record model choice: %w", err), rollbackErr)
		}
	}

	a.activeProviderKey = providerKey
	a.activeProviderCfg = &newProvider
	a.activeModel = modelID
	return nil
}

func (a *Agent) ActiveModelState() ModelState {
	a.ioLock.RLock()
	defer a.ioLock.RUnlock()
	state := ModelState{ProviderKey: a.activeProviderKey, ModelID: a.activeModel}
	if a.activeProviderCfg != nil {
		state.ProviderName = a.activeProviderCfg.Name
	}
	if state.ProviderName == "" {
		state.ProviderName = state.ProviderKey
	}
	return state
}

// GetHistory returns a clone of the conversation history. The messages live in
// the history owner; this forwarding method keeps the agent's reader API.
func (a *Agent) GetHistory() ([]llms.MessageContent, error) {
	return a.history.Messages()
}

// RestoreHistory installs saved history through the owner. The saved messages
// are kept exactly as they were saved: no system prompt is added and no saved
// tool call is repaired.
func (a *Agent) RestoreHistory(data []byte) error {
	return a.history.Restore(data)
}

// EncodeHistory encodes the current history in the saved snapshot format.
func (a *Agent) EncodeHistory() ([]byte, error) {
	return a.history.Encode()
}

// SubscribeHistory registers a history-mutation listener and returns its
// unsubscribe. ConversationHistory.Subscribe states the delivery contract.
func (a *Agent) SubscribeHistory(listener func(HistoryMutation)) func() {
	return a.history.Subscribe(listener)
}

// InitializeHistory builds a fresh history from the definition. It is a no-op
// once a history exists, whether initialized or restored, so it never adds a
// second system message. The definition is read as a copy, so the owner never
// holds the agent's own skill map.
func (a *Agent) InitializeHistory() {
	a.history.Initialize(a.Definition())
}

// appendHistory adds one generated message to the history through the owner.
func (a *Agent) appendHistory(message llms.MessageContent) {
	a.history.Append(message)
}

// appendUserPrompt records an explicit user prompt through the owner, closing
// tool calls that were left unresolved at that boundary.
func (a *Agent) appendUserPrompt(content string) {
	a.history.AppendUserPrompt(content)
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API.
func (a *Agent) Run() {
	// The LLM client shouldn't be statically created here anymore,
	// but created lazily below inside the loop using current configs,
	// so it can respect SwitchActiveModel.

	// Start fresh only when restoration has not already supplied a history.
	a.InitializeHistory()
	go a.runCommandLoop()

	// The main loop for passing user input to the LLM and
	// pass responses from the LLM to the user.
	for {
		select {
		case <-a.chDone:
			// Stop has been requested; report cleanup-complete before returning.
			a.operations.awaitIdle()
			return
		case i := <-a.chRequests:
			operation, err := a.acquireOperation(a.dependencies.Context)
			if err != nil {
				a.operations.awaitIdle()
				return
			}
			turnID := i.TurnID
			if turnID == "" {
				turnID = uuid.NewString()
			}
			turn := a.emitter(turnID, "")
			if i.Content == "" {
				operation.finish()
				continue
			}

			a.appendUserPrompt(i.Content)

			recoveryAttempts := 0
			toolFailureAttempts := 0
			for {
				var fullResponse string
				generationID := uuid.NewString()
				generation := turn.generation(generationID)
				generation.emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateStarted})

				// Generate on the fly using active configuration
				a.ioLock.RLock()
				// Setup cancelable context for this generation run, derived from
				// the context this operation handle owns.
				reqCtx, cancel := context.WithCancel(operation.Context())
				finishRequest := cancel

				ctx, l := reqCtx, a.dependencies.Logger

				if a.activeProviderCfg == nil {
					l.Error("Active provider is not configured")
					a.ioLock.RUnlock()
					finishRequest()
					generation.emit(&Event{Type: EventTypeText, Content: "[Error: active provider is not configured]", Phase: TurnPhaseFailed, GenerationState: GenerationStateFailed, End: true})
					break
				}

				providerConfig := *a.activeProviderCfg
				llm := NewCustomOpenAILLM(
					providerConfig.APIKey,
					providerConfig.BaseURL,
					a.activeModel,
				)
				a.ioLock.RUnlock()
				generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseConnecting})
				activity := newInferenceActivity()
				monitorStop := make(chan struct{})
				monitorExited := make(chan struct{})
				go func() {
					defer close(monitorExited)
					a.monitorInference(ctx, monitorStop, activity, &providerConfig, generation)
				}()

				// Call GenerateContent with the streaming function option and tools
				history, _, _ := a.history.Snapshot()
				completion, err := llm.GenerateContent(ctx, history,
					llms.WithTools(a.dependencies.Tools.Info()),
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
							generation.emit(&Event{Type: eventType, Content: text, Phase: phase})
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
							fullResponse += a.policy().UnfinishedToken
							a.appendHistory(llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
						}
					}
					generationState := GenerationStateFailed
					if phase == TurnPhaseCanceled {
						generationState = GenerationStateCanceled
					}
					generation.emit(&Event{Type: EventTypeText, Content: content, Phase: phase, Detail: detail, GenerationState: generationState, End: true})
					finishRequest()
					break // break inner loop, let user try again
				}
				if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
					l.Error("Model returned no choices", "model", a.activeModel)
					generation.emit(&Event{Type: EventTypeText, Content: "[Error: model returned no choices]", Phase: TurnPhaseFailed, Detail: "model returned no choices", GenerationState: GenerationStateFailed, End: true})
					finishRequest()
					break
				}

				choice := completion.Choices[0]

				if choice.StopReason == "length" || choice.StopReason == "content_filter" {
					detail := fmt.Sprintf("Provider stopped with finish reason %q; no tools executed. Retry with a smaller request or adjust provider limits.", choice.StopReason)
					l.Error("Incomplete model response", "model", a.activeModel, "finish_reason", choice.StopReason)
					generation.emit(&Event{Type: EventTypeText, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateIncomplete, End: true})
					finishRequest()
					break
				}
				if err := a.validateToolCalls(choice); err != nil {
					recoveryAttempts++
					l.Error("Invalid model tool call", "model", a.activeModel, "finish_reason", choice.StopReason, "attempt", recoveryAttempts, "error", err)
					detail := fmt.Sprintf("Invalid tool call: %s", err)
					if recoveryAttempts > 2 {
						generation.emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "; correction limit reached]", Phase: TurnPhaseFailed, Detail: detail + "; correction limit reached", GenerationState: GenerationStateFailed, End: true})
						finishRequest()
						break
					}
					generation.emit(&Event{Type: EventTypeError, Content: fmt.Sprintf("[%s; requesting correction %d/2]", detail, recoveryAttempts), Detail: detail, GenerationState: GenerationStateFailed})
					a.appendHistory(llms.TextParts(llms.ChatMessageTypeHuman,
						"Your previous response could not be used: "+err.Error()+". Return a complete structured tool call using the supplied tools, with a function name and JSON object arguments. Do not output arguments alone as text. No tools from that response were executed."))
					finishRequest()
					continue
				}
				generation.emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateSucceeded})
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
					generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCompleted, End: true})
					finishRequest()
					break
				}
				failedTools := false
				for _, call := range choice.ToolCalls {
					toolName := call.FunctionCall.Name
					intent := fmt.Sprintf("Use tool %q", toolName)
					if registeredTool, ok := a.dependencies.Tools.Get(toolName); ok {
						intent = registeredTool.Describe(ctx, call.FunctionCall.Arguments)
					}
					callEvent := &ToolCallEvent{CallID: call.ID, Name: toolName, Arguments: call.FunctionCall.Arguments, Intent: intent, State: ToolCallStateStarted}
					generation.emit(&Event{Type: EventTypeToolCallResponse, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: callEvent})
					var toolResult string
					toolErr := ctx.Err()
					if toolErr == nil {
						toolResult, toolErr = a.dependencies.Tools.UseWithDiagnostics(ctx, toolName, call.FunctionCall.Arguments)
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
						generation.emit(&Event{Type: EventTypeError, Phase: TurnPhaseExecutingTool, Detail: toolErr.Error(), ToolCall: &outcome})
					} else {
						outcome := *callEvent
						outcome.State = ToolCallStateSucceeded
						outcome.Result = toolResult
						generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: &outcome})
					}
					a.appendHistory(llms.MessageContent{
						Role:  llms.ChatMessageTypeTool,
						Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: call.ID, Name: toolName, Content: toolResult}},
					})
				}
				if ctx.Err() != nil {
					detail := ctx.Err().Error()
					finishRequest()
					generation.emit(&Event{Type: EventTypeError, Content: "[Turn canceled: " + detail + "]", Phase: TurnPhaseCanceled, Detail: detail, End: true})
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
					generation.emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, End: true})
					break
				}
				generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseWaitingForModel})
			}
			operation.finish()
		}
	}
}

func (a *Agent) compactConversation(operation *OperationHandle, emitter EventEmitter) {
	ctx := operation.Context()

	history, lastUserIndex, version := a.history.Snapshot()
	if lastUserIndex <= 0 || lastUserIndex >= len(history) || history[lastUserIndex].Role != llms.ChatMessageTypeHuman {
		a.emitCompactionEnd(emitter, TurnPhaseCompacted, "[Nothing to compact]", "no tracked user prompt")
		return
	}
	originalSystem, input, err := segmentConversation(history, lastUserIndex)
	if err != nil {
		a.emitCompactionEnd(emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}
	if len(input.BeforeLastUser) == 0 && len(input.AfterLastUser) == 0 {
		a.emitCompactionEnd(emitter, TurnPhaseCompacted, "[Nothing to compact]", "no messages to summarize")
		return
	}

	a.ioLock.RLock()
	compactor := a.dependencies.Compactor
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
		a.emitCompactionEnd(emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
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
		emitter.emit(&Event{Type: EventTypeOperation, Content: content, Phase: TurnPhaseCompacting, Detail: detail})
	}
	monitorStop := make(chan struct{})
	monitorExited := make(chan struct{})
	if useDefaultCompactor && providerConfig != nil {
		go func() {
			defer close(monitorExited)
			a.monitorInference(ctx, monitorStop, activity, providerConfig, emitter)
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
		a.emitCompactionEnd(emitter, phase, content, err.Error())
		return
	}

	compacted, compactedLastUserIndex, err := assembleCompactedHistory(originalSystem, input, result)
	if err != nil {
		a.emitCompactionEnd(emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}
	if ctx.Err() != nil {
		err = ctx.Err()
		a.emitCompactionEnd(emitter, TurnPhaseCanceled, "[Compaction canceled]", err.Error())
		return
	}

	// The replacement is a compare-and-replace against the version the compaction
	// read. A conversation that moved on while the compactor ran is reported and
	// left untouched.
	if err := a.history.Replace(version, compacted, compactedLastUserIndex); err != nil {
		if errors.Is(err, ErrHistoryVersionConflict) {
			err = errors.New("conversation changed while compaction was running")
		}
		a.emitCompactionEnd(emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
		return
	}
	a.emitCompactionEnd(emitter, TurnPhaseCompacted, "[Conversation compacted]", "")
}

func (a *Agent) emitCompactionEnd(emitter EventEmitter, phase TurnPhase, content, detail string) {
	typeOfEvent := EventTypeOperation
	if phase == TurnPhaseFailed || phase == TurnPhaseCanceled {
		typeOfEvent = EventTypeError
	}
	emitter.emit(&Event{Type: typeOfEvent, Content: content, Phase: phase, Detail: detail, End: true})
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
		if _, ok := a.dependencies.Tools.Get(call.FunctionCall.Name); !ok {
			lower := strings.ToLower(call.FunctionCall.Name)
			if _, ok := a.dependencies.Tools.Get(lower); !ok {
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
	for _, info := range a.dependencies.Tools.Info() {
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

func (a *Agent) monitorInference(ctx context.Context, stopped <-chan struct{}, activity *inferenceActivity, cfg *provider.ProviderConfig, emitter EventEmitter) {
	options := a.policy().Monitor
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
			emitter.emit(&Event{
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
			emitter.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCheckingProvider})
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
					emitter.emit(&Event{Type: EventTypeOperation, Phase: phase, Detail: detail})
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
//
// Deprecated: Receive is the legacy compatibility consumer of the hub's
// bounded legacy queue; EventHub.receive states the delivery and closure
// semantics. Prefer Subscribe. Receive is scheduled to be removed alongside
// the child 016 adapter work that retires the local compatibility layer.
func (a *Agent) Receive() (*Event, error) {
	return a.events.receive()
}

// Subscribe registers an event consumer. EventHub.subscribe states the
// delivery contract: a new subscriber receives an initial model-state event
// when an active model exists, its queue is bounded, and overflow disconnects
// only that subscriber. The returned unsubscribe is idempotent.
func (a *Agent) Subscribe() (<-chan *Event, func()) {
	return a.events.subscribe(func() *Event {
		state := a.ActiveModelState()
		if state.ModelID == "" {
			return nil
		}
		return &Event{
			Kind:       EventKindModelState,
			ModelState: &state,
			ActorID:    a.id,
			ActorType:  a.policy().ActorRole,
			OccurredAt: time.Now(),
		}
	})
}

// Send sends a message to the agent.
func (a *Agent) Send(req *Request) error {
	if req == nil {
		return fmt.Errorf("request cannot be nil")
	}
	if req.Kind == RequestKindCommand {
		if isFinalizedModelSelection(req) {
			return a.sendFinalizedModelSelection(req)
		}
		select {
		case <-a.chDone:
			return fmt.Errorf("agent is done")
		case a.chCommands <- req:
			return nil
		default:
			return fmt.Errorf("agent command intake is busy")
		}
	}
	select {
	case <-a.chDone:
		return fmt.Errorf("agent is done")
	case a.chRequests <- req:
		return nil
	}
}

// Exit requests a permanent stop, closes the agent to new requests and commands,
// and closes the event hub. It is idempotent: the hub closes its subscribers
// exactly once and later subscribes return closed channels. Exit reports the stop
// request; it does not wait for the active operation to clean up, which Run
// reports through the controller's idle signal.
func (a *Agent) Exit() error {
	a.exitOnce.Do(func() {
		a.operations.requestStop()
		close(a.chDone)
		a.events.close()
	})
	return nil
}

// Terminate interrupts the currently ongoing inference or tool call. It cancels
// exactly one active operation, through the context its handle owns.
func (a *Agent) Terminate() {
	a.operations.cancelActive()
}

// acquireOperation waits for this agent's operation boundary and returns the
// handle that owns it. The controller states the waiting rules. It blocks, and
// the handle's finish may apply a queued model install and wait out the selection
// barrier before it returns.
func (a *Agent) acquireOperation(ctx context.Context) (*OperationHandle, error) {
	return a.operations.acquire(ctx)
}

// tryAcquireOperation takes the operation boundary only when it is free, and
// reports busy otherwise. It does not block to acquire, but the handle's finish
// may apply a queued model install and wait out the selection barrier before it
// returns.
func (a *Agent) tryAcquireOperation() (*OperationHandle, bool) {
	return a.operations.tryAcquire()
}

// isShuttingDown reports that a permanent stop has been requested.
func (a *Agent) isShuttingDown() bool {
	return a.operations.isShuttingDown()
}

// Peek returns the last generated message, or an error if there's no history.
func (a *Agent) Peek() (llms.MessageContent, error) {
	return a.history.Peek()
}

// Pop removes and returns the last generated message from the state. Error if no history.
func (a *Agent) Pop() (llms.MessageContent, error) {
	return a.history.Pop()
}
