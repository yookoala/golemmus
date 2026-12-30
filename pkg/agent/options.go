package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/mcp"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

// AgentOption applies one configuration change to an Agent and describes it
// for startup diagnostics.
type AgentOption interface {
	Apply(*Agent) error
	String() string
}

type agentOption struct {
	description string
	apply       func(*Agent) error
}

func newAgentOption(description string, apply func(*Agent) error) AgentOption {
	return agentOption{description: description, apply: apply}
}

func (o agentOption) Apply(a *Agent) error { return o.apply(a) }
func (o agentOption) String() string       { return o.description }

type agentSpec struct {
	id               uuid.UUID
	agentType        ActorType
	ctx              context.Context
	logger           *slog.Logger
	sysPrompt        string
	skills           tool.SkillInfos
	firstMsg         string
	startupDirectory string
	db               *db.DB
	baseSysPrompt    string
	tools            *tool.Registry
	profile          *agentProfileState
}

type agentProfileState struct {
	mu           sync.RWMutex
	name         string
	description  string
	dirs         []string
	workDir      string
	localWorkDir string
	security     *tool.SecurityContext
	executor     executor.Executor
}

func newAgentSpec() agentSpec {
	workDir, err := os.Getwd()
	if err != nil {
		workDir = "."
	}
	systemPrompt := "You are a helpful assistant."
	return agentSpec{
		id:            uuid.New(),
		logger:        slog.Default(),
		sysPrompt:     systemPrompt,
		baseSysPrompt: systemPrompt,
		profile: &agentProfileState{
			name:    "default",
			dirs:    DefaultAgentDirs(workDir),
			workDir: workDir, localWorkDir: workDir,
			executor: executor.NewLocalExecutor(workDir),
		},
	}
}

func (s *agentSpec) ID() uuid.UUID {
	return s.id
}

func (s *agentSpec) ActorType() ActorType {
	return s.agentType
}

func (s *agentSpec) SetActorType(actorType ActorType) {
	s.agentType = actorType
}

func (s *agentSpec) Context() context.Context {
	return s.ctx
}

func (s *agentSpec) SetContext(ctx context.Context) {
	s.ctx = ctx
}

func (s *agentSpec) Logger() *slog.Logger {
	return s.logger
}

func (s *agentSpec) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

func (s *agentSpec) SystemPrompt() string {
	return s.sysPrompt
}

func (s *agentSpec) SetSystemPrompt(prompt string) {
	s.sysPrompt = prompt
	s.baseSysPrompt = prompt
}

func (s *agentSpec) SetProfilePrompt(prompt string) { s.sysPrompt = prompt }

func (s *agentSpec) AgentState() AgentState {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	return AgentState{Name: s.profile.name, Description: s.profile.description}
}

func (s *agentSpec) AgentDirs() []string {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	return append([]string(nil), s.profile.dirs...)
}

func (s *agentSpec) SetAgentDirs(dirs []string) {
	s.profile.mu.Lock()
	defer s.profile.mu.Unlock()
	s.profile.dirs = append([]string(nil), dirs...)
}

func (s *agentSpec) WorkDir() string {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	if s.profile.executor != nil && s.profile.executor.Identity().UsesExecutorBridge() {
		if workDir := s.profile.executor.Identity().WorkDir; workDir != "" {
			return workDir
		}
	}
	if s.profile.localWorkDir != "" {
		return s.profile.localWorkDir
	}
	return s.profile.workDir
}

func (s *agentSpec) LocalWorkDir() string {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	if s.profile.localWorkDir != "" {
		return s.profile.localWorkDir
	}
	return s.profile.workDir
}

func (s *agentSpec) ActiveExecutor() executor.Executor {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	return s.profile.executor
}

func (s *agentSpec) setExecutor(active executor.Executor) {
	s.profile.mu.Lock()
	defer s.profile.mu.Unlock()
	s.profile.executor = active
	if active == nil {
		return
	}
	identity := active.Identity()
	if identity.UsesExecutorBridge() && identity.WorkDir != "" {
		s.profile.workDir = identity.WorkDir
	} else {
		s.profile.workDir = s.profile.localWorkDir
	}
	if s.profile.security != nil {
		s.profile.security.WorkDir = s.profile.workDir
	}
}

func (s *agentSpec) SecurityContext() *tool.SecurityContext {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	sc := tool.CloneSecurityContext(s.profile.security)
	if s.profile.executor != nil && s.profile.executor.Identity().Kind == executor.KindLightSandbox {
		identity := s.profile.executor.Identity()
		allowed := allowedPathsFromMounts(identity.Mounts)
		workDir := s.profile.workDir
		if identity.WorkDir != "" {
			workDir = identity.WorkDir
		}
		if sc == nil {
			sc = &tool.SecurityContext{
				AgentName:    s.profile.name,
				WorkDir:      workDir,
				AllowedPaths: allowed,
			}
		} else {
			attachAllowedPaths(sc, allowed)
		}
	}
	return sc
}

func allowedPathsFromMounts(mounts []executor.MountSpec) []tool.AllowedPath {
	if len(mounts) == 0 {
		return nil
	}
	out := make([]tool.AllowedPath, len(mounts))
	for i, m := range mounts {
		out[i] = tool.AllowedPath{Path: m.Path, ReadOnly: m.ReadOnly}
	}
	return out
}

func attachAllowedPaths(sc *tool.SecurityContext, allowed []tool.AllowedPath) {
	for cur := sc; cur != nil; cur = cur.Parent {
		cur.AllowedPaths = append([]tool.AllowedPath(nil), allowed...)
	}
}

func (s *agentSpec) SetAgentProfile(name, description string, security *tool.SecurityContext) {
	s.profile.mu.Lock()
	defer s.profile.mu.Unlock()
	s.profile.name = name
	s.profile.description = description
	s.profile.security = tool.CloneSecurityContext(security)
}

func (s *agentSpec) Skills() tool.SkillInfos {
	return s.skills
}

func (s *agentSpec) SetSkills(skills tool.SkillInfos) {
	s.skills = skills
}

func (s *agentSpec) FirstMessage() string {
	return s.firstMsg
}

func (s *agentSpec) SetFirstMessage(firstMsg string) {
	s.firstMsg = firstMsg
}

func (s *agentSpec) StartupDirectory() string {
	return s.startupDirectory
}

func (s *agentSpec) SetStartupDirectory(dir string) {
	s.startupDirectory = dir
}

func (s *agentSpec) ClearStartupDirectory() {
	s.startupDirectory = ""
}

func (s *agentSpec) DB() *db.DB {
	return s.db
}

func (s *agentSpec) SetDB(database *db.DB) {
	s.db = database
}

func (s *agentSpec) SetTools(tools *tool.Registry) {
	s.profile.mu.Lock()
	defer s.profile.mu.Unlock()
	s.tools = tools
}

func (s *agentSpec) Tools() *tool.Registry {
	s.profile.mu.RLock()
	defer s.profile.mu.RUnlock()
	return s.tools
}

func (s *agentSpec) ComposedSystemPrompt() string {
	prompt := s.sysPrompt
	if skillsText := s.skills.String(); skillsText != "" {
		if prompt != "" {
			prompt = fmt.Sprintf("%s\n\n%s", prompt, skillsText)
		} else {
			prompt = skillsText
		}
	}
	if reg := s.Tools(); reg != nil && reg.LazyLoading() {
		ctx := tool.WithSecurityContext(context.Background(), s.SecurityContext())
		if deferred := reg.DeferredNamesForContext(ctx); len(deferred) > 0 && tool.CanUseTool(ctx, tool.ToolSearchName) {
			block := fmt.Sprintf(
				"<available_deferred_tools>\nThe following additional tools are available on demand. Use %s before calling them to load their full schemas:\n%s\n</available_deferred_tools>",
				tool.ToolSearchName,
				strings.Join(deferred, ", "),
			)
			if prompt != "" {
				prompt = fmt.Sprintf("%s\n\n%s", prompt, block)
			} else {
				prompt = block
			}
		}
	}
	active := s.ActiveExecutor()
	if active == nil {
		return prompt
	}
	identity := active.Identity()
	switch {
	case identity.Kind == executor.KindLightSandbox:
		return prompt + fmt.Sprintf(`

<light_sandbox_executor>
Active executor: %s (source: %s, workdir: %s)
Mounted host paths (1:1 path mapping): %s
Workspace tools (read, write_file, edit_file, append_file, delete_file, glob_search, find, grep, git, bash) execute inside this Podman sandbox container.
Harness configuration stays local: use golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill (do not use read or bash) to inspect models, agent profiles, local AGENTS.md, or skills.
</light_sandbox_executor>`, identity.Label, identity.Source, identity.WorkDir, formatMountList(identity.Mounts, identity.WorkDir))
	case identity.IsRemote:
		return prompt + fmt.Sprintf(`

<remote_executor>
Active executor: %s (%s %s, workdir: %s)
Workspace tools (read, write_file, edit_file, append_file, delete_file, glob_search, find, grep, git, bash) execute on the remote host.
Harness configuration stays local: use golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill (do not use read or bash) to inspect models, agent profiles, local AGENTS.md, or skills.
</remote_executor>`, identity.Label, identity.OS, identity.Arch, identity.WorkDir)
	default:
		return prompt
	}
}

func formatMountList(mounts []executor.MountSpec, fallbackWorkDir string) string {
	if len(mounts) == 0 {
		return fallbackWorkDir
	}
	formatted := make([]string, len(mounts))
	for i, m := range mounts {
		formatted[i] = m.Format()
	}
	return strings.Join(formatted, ", ")
}

// AgentConfig declaratively describes the startup configuration of an Agent.
// Zero and nil fields are skipped when converted to AgentOption values.
type AgentConfig struct {
	Context                 context.Context
	ActorType               ActorType
	AppConfig               *config.Config
	Logger                  *slog.Logger
	SystemPrompt            string
	UnfinishedToken         string
	FirstMessage            string
	Skills                  tool.SkillInfos
	Tools                   *tool.Registry
	ConversationCompactor   session.ConversationCompactor
	DB                      *db.DB
	SessionDirectory        string
	TurnMonitorOptions      *TurnMonitorOptions
	SubagentWatchdogOptions *SubagentWatchdogOptions
	TurnMonitor             TurnMonitor
	EventPublisher          EventPublisher
	TokenEstimator          func([]session.Message, []llms.Tool) int
	ModelResolver           *modelcatalog.Resolver
	MCPManager              *mcp.Manager
}

// SubagentWatchdogOptions controls subagent nesting and inactivity handling.
type SubagentWatchdogOptions struct {
	MaxDepth            int
	StallWarningAfter   time.Duration
	StallTerminateAfter time.Duration
}

// DefaultSubagentWatchdogOptions returns the standard nesting and stall limits.
// StallTerminateAfter defaults to 0 (disabled) so phase-aware stall policies
// govern long quiet bash commands and slow large-context prefills without
// false-positive subagent kills.
func DefaultSubagentWatchdogOptions() SubagentWatchdogOptions {
	return SubagentWatchdogOptions{
		MaxDepth:            defaultSubagentMaxDepth,
		StallWarningAfter:   30 * time.Second,
		StallTerminateAfter: 0,
	}
}

// OptionsFromConfig converts a declarative AgentConfig into options in stable
// field order, omitting values that were not configured.
func OptionsFromConfig(cfg AgentConfig) []AgentOption {
	options := make([]AgentOption, 0, 18)
	if cfg.Context != nil {
		options = append(options, WithContext(cfg.Context))
	}
	if cfg.ActorType != ActorTypeUnknown {
		options = append(options, WithActorType(cfg.ActorType))
	}
	if cfg.AppConfig != nil {
		options = append(options, WithAppConfig(cfg.AppConfig))
	}
	if cfg.Logger != nil {
		options = append(options, WithLogger(cfg.Logger))
	}
	if cfg.SystemPrompt != "" {
		options = append(options, WithSystemPrompt(cfg.SystemPrompt))
	}
	if cfg.UnfinishedToken != "" {
		options = append(options, WithUnfinishedToken(cfg.UnfinishedToken))
	}
	if cfg.FirstMessage != "" {
		options = append(options, WithFirstMessage(cfg.FirstMessage))
	}
	if cfg.Skills != nil {
		options = append(options, WithSkills(cfg.Skills))
	}
	if cfg.Tools != nil {
		options = append(options, WithTools(cfg.Tools))
	}
	if cfg.ConversationCompactor != nil {
		options = append(options, WithConversationCompactor(cfg.ConversationCompactor))
	}
	if cfg.DB != nil {
		options = append(options, WithDB(cfg.DB))
	}
	if cfg.SessionDirectory != "" {
		options = append(options, WithSessionDirectory(cfg.SessionDirectory))
	}
	if cfg.TurnMonitorOptions != nil {
		options = append(options, WithTurnMonitorOptions(*cfg.TurnMonitorOptions))
	}
	if cfg.SubagentWatchdogOptions != nil {
		options = append(options, WithSubagentWatchdogOptions(*cfg.SubagentWatchdogOptions))
	}
	if cfg.TurnMonitor != nil {
		options = append(options, WithTurnMonitor(cfg.TurnMonitor))
	}
	if cfg.EventPublisher != nil {
		options = append(options, WithEventPublisher(cfg.EventPublisher))
	}
	if cfg.TokenEstimator != nil {
		options = append(options, WithTokenEstimator(cfg.TokenEstimator))
	}
	if cfg.ModelResolver != nil {
		options = append(options, WithModelResolver(cfg.ModelResolver))
	}
	if cfg.MCPManager != nil {
		options = append(options, WithMCPManager(cfg.MCPManager))
	}
	return options
}

// WithSubagentWatchdogOptions configures subagent depth and inactivity limits.
func WithSubagentWatchdogOptions(options SubagentWatchdogOptions) AgentOption {
	return newAgentOption(fmt.Sprintf("set subagent watchdog options (depth=%d, warning=%s, terminate=%s)", options.MaxDepth, options.StallWarningAfter, options.StallTerminateAfter), func(a *Agent) error {
		if options.MaxDepth < 0 || options.StallWarningAfter < 0 || options.StallTerminateAfter < 0 {
			return fmt.Errorf("invalid subagent watchdog options")
		}
		if options.MaxDepth == 0 {
			options.MaxDepth = defaultSubagentMaxDepth
		}
		copy := options
		a.subagentWatchdogOptions = &copy
		a.subagentMaxDepth = options.MaxDepth
		return nil
	})
}

// WithToolStallChecker configures the stateless judge used to classify quiet
// long-running foreground bash commands.
func WithToolStallChecker(checker ToolStallChecker) AgentOption {
	return newAgentOption("set tool stall checker", func(a *Agent) error {
		a.toolStallChecker = checker
		return nil
	})
}

// WithStallPolicies overrides one or more phase-aware StallPolicy entries.
func WithStallPolicies(policies map[StallClass]StallPolicy) AgentOption {
	return newAgentOption("set stall policies", func(a *Agent) error {
		a.stallPolicies = mergeStallPolicies(policies)
		return nil
	})
}

func WithEventPublisher(publisher EventPublisher) AgentOption {
	return newAgentOption(fmt.Sprintf("set custom event publisher (%T)", publisher), func(a *Agent) error {
		if publisher == nil {
			return fmt.Errorf("event publisher cannot be nil")
		}
		a.events = publisher
		a.commands.SetEvents(publisher)
		a.runner.SetEvents(publisher)
		return nil
	})
}

func WithTurnMonitor(monitor TurnMonitor) AgentOption {
	return newAgentOption(fmt.Sprintf("set custom turn monitor (%T)", monitor), func(a *Agent) error {
		if monitor == nil {
			return fmt.Errorf("turn monitor cannot be nil")
		}
		a.runner.SetMonitor(monitor)
		return nil
	})
}

func WithTurnMonitorOptions(options TurnMonitorOptions) AgentOption {
	return newAgentOption(fmt.Sprintf("set turn monitor options (idle=%s, delay=%s, minPing=%s)", options.IdleWarningAfter, options.PingDelayAfterIdle, options.MinimumPingInterval), func(a *Agent) error {
		if options.IdleWarningAfter <= 0 || options.PingDelayAfterIdle < 0 || options.MinimumPingInterval <= 0 {
			return fmt.Errorf("invalid turn monitor timing options")
		}
		a.runner.SetMonitorOptions(options)
		return nil
	})
}

func WithActorType(actorType ActorType) AgentOption {
	return newAgentOption(fmt.Sprintf("set actor type to %s", actorType), func(a *Agent) error {
		a.spec.SetActorType(actorType)
		return nil
	})
}

func WithAppConfig(appConfig *config.Config) AgentOption {
	description := "set app config to <nil>"
	if appConfig != nil {
		description = fmt.Sprintf("set app config (default provider: %q, providers: %d)", appConfig.DefaultProvider, len(appConfig.Providers))
	}
	return newAgentOption(description, func(a *Agent) error {
		a.modelRegistry.ConfigureApp(appConfig)
		if appConfig != nil {
			if active := a.spec.ActiveExecutor(); active != nil {
				if localExec, ok := unwrapExecutor(active).(*executor.LocalExecutor); ok && len(localExec.Env()) == 0 {
					if env := appConfig.ExecutorEnv(executor.KindLocal); len(env) > 0 {
						a.spec.setExecutor(executor.NewLocalExecutorWithEnv(a.spec.LocalWorkDir(), env))
					}
				}
			}
		}
		return nil
	})
}

func WithLogger(logger *slog.Logger) AgentOption {
	return newAgentOption(fmt.Sprintf("set logger (nil=%t)", logger == nil), func(a *Agent) error {
		a.spec.SetLogger(logger)
		return nil
	})
}

func WithSystemPrompt(prompt string) AgentOption {
	return newAgentOption(fmt.Sprintf("set system prompt (%d chars)", len(prompt)), func(a *Agent) error {
		a.spec.SetSystemPrompt(prompt)
		return nil
	})
}

func WithUnfinishedToken(token string) AgentOption {
	return newAgentOption(fmt.Sprintf("set unfinished token to %q", token), func(a *Agent) error {
		a.sess.SetUnfinishedToken(token)
		return nil
	})
}

func WithContext(ctx context.Context) AgentOption {
	return newAgentOption(fmt.Sprintf("set base context (nil=%t)", ctx == nil), func(a *Agent) error {
		a.spec.SetContext(ctx)
		return nil
	})
}

func WithFirstMessage(message string) AgentOption {
	return newAgentOption(fmt.Sprintf("set first message (%d chars)", len(message)), func(a *Agent) error {
		a.spec.SetFirstMessage(message)
		return nil
	})
}

func WithSkills(skills tool.SkillInfos) AgentOption {
	return newAgentOption(fmt.Sprintf("set skills (%d skills)", len(skills)), func(a *Agent) error {
		a.spec.SetSkills(skills)
		return nil
	})
}

func WithTools(registry *tool.Registry) AgentOption {
	return newAgentOption(fmt.Sprintf("set custom tool registry (nil=%t)", registry == nil), func(a *Agent) error {
		a.tools = registry
		a.runner.SetTools(registry)
		return nil
	})
}

func WithConversationCompactor(compactor session.ConversationCompactor) AgentOption {
	return newAgentOption(fmt.Sprintf("set conversation compactor (%T)", compactor), func(a *Agent) error {
		if compactor == nil {
			return fmt.Errorf("conversation compactor cannot be nil")
		}
		a.runner.SetCompactor(compactor)
		return nil
	})
}

func WithTokenEstimator(estimator func([]session.Message, []llms.Tool) int) AgentOption {
	return newAgentOption("set custom token estimator", func(a *Agent) error {
		if estimator == nil {
			return fmt.Errorf("token estimator cannot be nil")
		}
		a.runner.SetTokenEstimator(estimator)
		return nil
	})
}

func WithDB(database *db.DB) AgentOption {
	return newAgentOption(fmt.Sprintf("set database connection (nil=%t)", database == nil), func(a *Agent) error {
		a.spec.SetDB(database)
		a.modelRegistry.SetDB(database)
		return nil
	})
}

// WithModelResolver binds an optional model catalog resolver used to enrich
// discovered models, model inspection details, and context-size fallbacks.
func WithModelResolver(resolver *modelcatalog.Resolver) AgentOption {
	return newAgentOption(fmt.Sprintf("set model catalog resolver (nil=%t)", resolver == nil), func(a *Agent) error {
		a.modelRegistry.SetModelResolver(resolver)
		return nil
	})
}

// WithMCPManager binds an optional MCP client manager whose discovered tools
// are registered with the agent's tool registry (deferred by default).
func WithMCPManager(manager *mcp.Manager) AgentOption {
	return newAgentOption(fmt.Sprintf("set MCP manager (nil=%t)", manager == nil), func(a *Agent) error {
		a.mcpManager = manager
		return nil
	})
}

// WithSessionDirectory sets the conversation session directory the agent's
// sessions manager is bound to.
func WithSessionDirectory(canonicalDirectory string) AgentOption {
	return newAgentOption(fmt.Sprintf("set session directory to %q", canonicalDirectory), func(a *Agent) error {
		a.spec.SetStartupDirectory(canonicalDirectory)
		return nil
	})
}

// WithExecutor binds the agent's workspace executor at construction. The hub
// session factory uses it to bind one session runtime's local executor to that
// session's directory.
func WithExecutor(active executor.Executor) AgentOption {
	return newAgentOption("set workspace executor", func(a *Agent) error {
		if active == nil {
			return fmt.Errorf("executor cannot be nil")
		}
		a.spec.setExecutor(active)
		return nil
	})
}
