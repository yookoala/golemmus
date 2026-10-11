package agent

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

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

	// models is the single owner of this agent's active provider and model
	// state: the selected provider key, that provider's copied configuration,
	// and the selected model ID. Agent keeps forwarding methods so existing
	// callers are unchanged; no model-state field or lock of its own is left
	// here.
	models *ModelController

	// channels for communication between the agent and its caller (user or other
	// agent). The command intake, the command workers, model-selection ordering
	// and completion, and session-selection state are not here: the command
	// dispatcher owns them and everything that mutates them.
	chRequests chan *Request
	commands   *CommandDispatcher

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

	// monitor is the single owner of this agent's turn-monitor runtime: the
	// per-agent probe throttle shared by every scoped monitor the agent
	// starts. Generation and compaction each start a monitor on it and pass it
	// their own provider copy, timings, activity source, and scoped emitter;
	// no monitor reads live Agent state.
	monitor *ActivityMonitor

	// history owns the mutable model-history state: the message slice, the
	// last-user index, the mutation version, and the mutation subscribers. No
	// history mutation happens outside it; Agent keeps forwarding methods so
	// existing callers are unchanged.
	history *ConversationHistory

	// turns is the one-turn executor the request intake delegates each turn to.
	// The intake keeps the request loop, the operation boundary, the user prompt,
	// and the model snapshot; the runner owns only the generation and tool rounds
	// of one turn. It reaches the agent's resources as the values and interfaces
	// the intake hands it, never through a pointer back to the agent.
	turns *TurnRunner

	// compactions is the compaction orchestrator the command dispatcher's compact
	// handler runs each /compact run on. It owns the snapshot, segment, summarize,
	// validate, and compare-and-replace sequence of one compaction run. Like the
	// runner, it reaches the agent's resources only as the values and seams the
	// handler hands it: the history owner, the committed model snapshot, the
	// monitor timings, and the scoped emitter. It holds no pointer back to the
	// agent, acquires no operation boundary of its own, and touches no storage or
	// UI state.
	compactions *CompactionService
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
			// Which model is active now stays mutable runtime state, and NewAgent
			// seeds it from the resolved definition once every option has run.
			identity := model.Ref{ProviderKey: appConfig.DefaultProvider}
			if p, ok := appConfig.Providers[appConfig.DefaultProvider]; ok {
				identity.ID = p.Model
			}
			a.updateDefinition(func(definition *AgentDefinition) { definition.DefaultModel = identity })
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

// WithModelDiscovery applies the discovery seam the model catalog asks about
// providers that have no hardcoded model list. It is injected independently so
// several agents can share one discovery path, and so a test can replace it
// without registering a provider type. Passing nil does not disable discovery:
// NewAgent replaces a nil seam with the default provider registry, so nil means
// "use the default", and an agent always has a seam.
func WithModelDiscovery(discovery ModelDiscovery) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with model discovery", "id", a.id)
		a.dependencies.ModelDiscovery = discovery
		return nil
	}
}

// WithProviderLifecycle applies the seam the agent uses to reach a provider
// type: resolving it, loading and unloading one model, and probing one endpoint.
// It is injected independently so several agents can share one adapter and so a
// test can record the exact order of installation calls without registering a
// provider type. Passing nil does not disable it: NewAgent replaces a nil seam
// with the default provider registry, so nil means "use the default", and an
// agent always has a seam.
//
// A custom seam inherits the single-agent limitation stated on
// providerTypeLifecycle: nothing at this boundary keeps a model one agent loaded
// safe from another agent configured with the same provider.
func WithProviderLifecycle(lifecycle ProviderLifecycle) AgentOption {
	return func(a *Agent) error {
		slog.Debug("with provider lifecycle", "id", a.id)
		a.dependencies.ProviderLifecycle = lifecycle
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
		id:           uuid.New(),
		definition:   defaultAgentDefinition(),
		dependencies: agentDependencies{Logger: slog.Default()},
		history:      newConversationHistory(),
		chRequests:   make(chan *Request),
		chDone:       make(chan int),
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
	// The model catalog reaches providers only through its discovery seam. The
	// default is the existing provider registry, so the catalog never grows a
	// registry or a provider client of its own.
	if a.dependencies.ModelDiscovery == nil {
		a.dependencies.ModelDiscovery = newProviderTypeDiscovery(provider.Index)
	}
	// Model installation and provider probing reach their provider type only
	// through the injected lifecycle seam. The default is the existing provider
	// registry, so no agent feature code looks a provider type up itself.
	if a.dependencies.ProviderLifecycle == nil {
		a.dependencies.ProviderLifecycle = newProviderTypeLifecycle(provider.Index)
	}
	// The activity monitor owns the per-agent probe throttle and reaches the
	// provider through the same lifecycle seam model installation uses, so it
	// starts monitors without holding an Agent pointer.
	a.monitor = newActivityMonitor(a.dependencies.ProviderLifecycle)
	// The model controller is composed after the options and the defaults above
	// have resolved, so it holds the resolved dependencies as values rather than
	// reading them back through the agent: the configuration, the discovery seam,
	// the preference store, the lifecycle seam, the root context, and the logger
	// it was built with are the ones the agent runs on, and they do not change
	// afterwards. Its committed state then starts from the resolved definition's
	// default model, which is why the seeding happens here rather than inside an
	// option: the last configuration applied is the one that seeds the agent.
	a.models = newModelController(modelControllerDeps{
		appConfig:   a.dependencies.AppConfig,
		discovery:   a.dependencies.ModelDiscovery,
		preferences: a.dependencies.ModelPreferences,
		lifecycle:   a.dependencies.ProviderLifecycle,
		root:        a.dependencies.Context,
		logger:      a.dependencies.Logger,
	})
	a.initializeActiveModel()
	// The canonical session directory is resolved before the dispatcher is
	// composed, because the dispatcher receives it as an injected value: it owns no
	// working directory of its own and resolves none.
	if a.dependencies.Sessions != nil && a.dependencies.SessionDirectory == "" {
		directory, err := session.CanonicalDirectory(".")
		if err != nil {
			a.dependencies.Logger.Error("Failed to resolve session directory", "error", err)
		} else {
			a.dependencies.SessionDirectory = directory
		}
	}
	// The operation controller owns per-agent scheduling, and its handles derive
	// from the agent's resolved root context. Model-install work runs through the
	// command dispatcher's executor, never under the controller lock. The
	// dispatcher is composed with the controller it serves, so the closure defers
	// the executor lookup until both owners exist: that is the agent's own wiring,
	// not a service locator, and nothing else reaches either owner through it.
	a.operations = newOperationController(a.dependencies.Context, func(pending *pendingModelSwitch) {
		a.commands.applyModelSwitch(pending)
	})
	if a.dependencies.Tools == nil {
		if a.definition.ToolPolicy.SkillTools {
			a.dependencies.Tools = tool.NewRegistry(tool.AllToolsWithSkills(a.definition.Skills)...)
		} else {
			a.dependencies.Tools = tool.NewRegistry(tool.AllTools()...)
		}
	}

	// The turn runner is composed from the resolved dependencies it runs on: the
	// agent's monitor runtime, the production generation seam (the existing
	// CustomOpenAILLM provider adapter), and the agent's resolved logger. The
	// history owner, the tool registry, the model snapshot, and the definition
	// policy are supplied per turn by the request intake, so the runner holds no
	// agent state and no pointer back to the agent.
	a.turns = newTurnRunner(a.monitor, customOpenAIGeneratorFactory(), a.dependencies.Logger)

	// The compaction service is composed from the resolved dependencies it runs
	// on: the agent's monitor runtime, the injected compactor strategy (nil
	// means the default LLM compactor the service builds per run from the model
	// snapshot), and the agent's resolved logger. The history owner, the model
	// snapshot, the monitor timings, and the scoped emitter are supplied per run
	// by the compact command facade, so the service holds no agent state and no
	// pointer back to the agent.
	a.compactions = newCompactionService(a.monitor, a.dependencies.Compactor, a.dependencies.Logger)

	// The command dispatcher is composed last, from the resolved owners it runs
	// on: the operation controller, the model controller, the compaction service,
	// the history owner, the session store and its canonical directory, the root
	// context, and the agent's resolved logger. Its two seams into the agent are
	// the narrowest ones it needs: the standalone/operation event publication it
	// produces, and the restore preparation one resume action needs. It holds no
	// Agent pointer, no database, and no UI state, and every command-only field of
	// the agent now lives in it.
	a.commands = newCommandDispatcher(commandDispatcherDeps{
		operations:    a.operations,
		models:        a.models,
		compactions:   a.compactions,
		history:       a.history,
		monitorPolicy: func() TurnMonitorOptions { return a.policy().Monitor },
		sessions:      a.dependencies.Sessions,
		directory:     a.dependencies.SessionDirectory,
		restore:       a,
		events:        a,
		root:          a.dependencies.Context,
		logger:        a.dependencies.Logger,
	})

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

// initializeActiveModel seeds the model controller's committed state from the
// definition's default model identity. The active model stays runtime state; the
// definition only names the configured default. Seeding is composition, not a
// switch: it validates nothing, loads nothing, and records nothing. NewAgent
// calls it once, after every option and default has resolved, so the resolved
// definition and the resolved dependencies are what the agent starts with.
func (a *Agent) initializeActiveModel() {
	a.models.seed(a.policy().DefaultModel)
}

// modelQuery builds the catalog for one model query and returns the context and
// active-model identity that query runs with. The model controller answers both
// in one call: the catalog is its defensive configuration snapshot, taken per
// query, so a listing in progress is not changed by a later configuration edit
// and no provider query runs under an agent lock, and the active identity is its
// committed one, so a listing reports what is committed and never a candidate an
// install is still working on.
func (a *Agent) modelQuery() (*ModelCatalog, context.Context, model.Ref) {
	catalog, active := a.models.query()
	return catalog, a.dependencies.Context, active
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

// ListAllModels queries all active providers and groups models into a single
// list. It is a forwarding compatibility method: ModelCatalog owns the
// discovery, fallback, and ranking computation, ModelController owns the
// configuration snapshot and the active-model identity the returned descriptors
// project, and the agent only reports the result.
func (a *Agent) ListAllModels() []ModelInfo {
	catalog, ctx, active := a.modelQuery()
	models, err := catalog.List(ctx, active)
	if err != nil {
		a.dependencies.Logger.Debug("model listing stopped early", "error", err)
	}
	return models
}

// RestoreLastModel loads the most recent model selected by the user. It is the
// model controller's preference-restoration path: a read of the injected
// preference store followed by an ordinary switch. A missing store, a failed
// read, or an empty history leaves the configured model active, and a switch that
// fails is reported through the agent's logger rather than changing what is
// active.
//
// TODO(016): this is the one model-state mutation that does not hold an
// operation handle. Child 014 kept restoration startup-only: extracting the command
// dispatcher adds no runtime restoration command, so this call still runs before Run
// takes intake and cannot overlap a turn, compaction, restoration, or install.
// Child 016 owns the startup and runtime wiring that would reach restoration at
// runtime, and there it means one command that acquires the boundary through the
// command dispatcher.
func (a *Agent) RestoreLastModel() {
	if err := a.models.restoreLastSelection(); err != nil {
		a.dependencies.Logger.Error("Could not restore the last model selection", "error", err)
	}
}

// switchActiveModel forwards one model switch to the model controller, which
// owns the active provider and model state and performs the installation. It is
// the agent-side entry point the operation controller's install executor and the
// startup restoration use; the agent holds no model state of its own and adds no
// lock of its own. ModelController states the validation, ordering, and rollback
// rules, and the operation boundary is what keeps installs exclusive.
func (a *Agent) switchActiveModel(providerKey, modelID string) error {
	return a.models.switchActiveModel(a.dependencies.Context, providerKey, modelID)
}

// ActiveModelState reports the agent's committed provider and model identity:
// the provider key, the provider name, and the model ID. It is the public
// projection, so it carries no credentials or transport configuration, and it
// reports committed state rather than a model an install is still working on.
func (a *Agent) ActiveModelState() ModelState {
	return a.models.publicState()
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

// appendHistory adds one generated message to the history through the owner. The
// turn runner appends through the TurnHistory seam it is handed, so this is not a
// production path any more: it is the agent-side half of the history-forwarding
// surface, kept because the agent still owns that surface, and it is exercised by
// the test that pins the forwarding.
func (a *Agent) appendHistory(message llms.MessageContent) {
	a.history.Append(message)
}

// appendUserPrompt records an explicit user prompt through the owner, closing
// tool calls that were left unresolved at that boundary.
func (a *Agent) appendUserPrompt(content string) {
	a.history.AppendUserPrompt(content)
}

// Run starts the agent's main loop, allowing it to interact with the user and
// generate responses using the OpenAI API. It is the interactive adapter around
// the turn runner: it owns the request intake, the operation boundary, the user
// prompt, and the model snapshot the turn runs on, and it delegates the whole
// generation and tool round loop of one turn to the runner.
func (a *Agent) Run() {
	// The LLM client is not created here: the runner builds one per generation
	// from the committed model snapshot this intake supplies, so a switch that has
	// committed is what the next turn runs on.

	// Start fresh only when restoration has not already supplied a history.
	a.InitializeHistory()
	a.commands.start()

	// The intake loop: take one request, take the operation boundary it needs, and
	// hand the turn to the runner. Responses reach the user through the event hub,
	// not through this loop.
	for {
		select {
		case <-a.chDone:
			// Stop has been requested; report cleanup-complete before returning.
			a.awaitCleanup()
			return
		case i := <-a.chRequests:
			operation, err := a.acquireOperation(a.dependencies.Context)
			if err != nil {
				a.awaitCleanup()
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

			// The runner reports what the turn produced. The interactive intake
			// reports it through the event stream it already owns and keeps no turn
			// results of its own: the application-facing adapter is the consumer of
			// the result itself, so the intake only logs it here.
			result, err := a.turns.RunTurn(operation.Context(), a.turnInput(turnID), turn)
			if err != nil {
				// The runner refused the turn before it ran and published nothing, so
				// the intake publishes this turn's one terminal event itself: a turn a
				// caller named still has to end for every observer watching it, and an
				// observer that never sees an end keeps its turn open forever.
				a.dependencies.Logger.Error("Turn could not run", "turn_id", turnID, "error", err)
				turn.emit(&Event{
					Type:    EventTypeError,
					Content: "[Turn failed: " + err.Error() + "]",
					Phase:   TurnPhaseFailed,
					Detail:  err.Error(),
					End:     true,
				})
			} else {
				a.dependencies.Logger.Debug("Turn completed",
					"turn_id", result.TurnID, "outcome", result.Outcome, "generations", len(result.Generations))
			}
			operation.finish()
		}
	}
}

// turnInput builds the one-turn input the runner executes: the committed model
// snapshot this turn generates on, read after the acquired boundary has resolved
// any pending model install, together with the history owner, the tool registry,
// and the definition policy values the turn runs on. The intake keeps the request
// loop, the operation boundary, and the user prompt; the runner is handed values
// and interfaces, never the agent.
func (a *Agent) turnInput(turnID string) TurnInput {
	policy := a.policy()
	return TurnInput{
		TurnID:  turnID,
		Model:   a.models.runtimeSnapshot(),
		History: a.history,
		Tools:   a.dependencies.Tools,
		Policy: TurnPolicy{
			UnfinishedToken: policy.UnfinishedToken,
			Monitor:         policy.Monitor,
		},
	}
}

// awaitCleanup reports that the agent's own work has finished: the operation
// controller has no active operation, no pending model install, and no
// outstanding selection reservation, and the command dispatcher has joined the
// command loop and the command workers it started. It needs no UI and no event
// consumer; each owner reports its own completion.
func (a *Agent) awaitCleanup() {
	a.operations.awaitIdle()
	a.commands.awaitWorkers()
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

// Send sends a message to the agent. It is the facade over the two intakes: a
// typed command goes to the command dispatcher, which reserves a model-selection
// barrier for a finalized picker reply before it enqueues, and a user prompt goes
// to the request intake that runs turns.
func (a *Agent) Send(req *Request) error {
	if req == nil {
		return fmt.Errorf("request cannot be nil")
	}
	if req.Kind == RequestKindCommand {
		return a.commands.send(req)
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
// reports through the controller's idle signal and the dispatcher's worker join.
func (a *Agent) Exit() error {
	a.exitOnce.Do(func() {
		a.commands.requestStop()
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
