package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/podman"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/mcp"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/wire"
)

// Lifecycle limits named by the master plan (§5.5) and the Phase 4 plan's
// Global Constraints. DefaultDetachGrace is how long an idle, unattached
// session runtime stays warm in memory before eviction; MaxLiveRuntimes caps
// how many active runtimes one hub holds (idle-cooldown runtimes are evicted
// LRU before rejecting with max_sessions_reached); DefaultAttachTailLimit is
// the attach baseline transcript window.
const (
	DefaultDetachGrace     = 60 * time.Second
	MaxLiveRuntimes        = 16
	DefaultAttachTailLimit = DefaultTailLimit
)

// Attach and role wire values. RoleWireController/RoleWireViewer are the
// session_attach/session_view role field values; sessionBusyReason and
// maxSessionsReachedReason are the typed hub-side rejections a client can
// branch on: session_busy mirrors ErrSessionLeased semantics for a runtime
// whose controller slot is taken, max_sessions_reached reports the
// MaxLiveRuntimes cap.
const (
	RoleWireController = "controller"
	RoleWireViewer     = "viewer"
	sessionBusyReason  = "session_busy"
	maxSessionsReason  = "max_sessions_reached"
)

// sessionRole is a connection's role on the runtime it attached: controller
// (drives that runtime's agent), viewer (read-only stream), or roleNone
// (unattached or detached).
type sessionRole string

const (
	roleNone       sessionRole = ""
	roleController sessionRole = RoleWireController
	roleViewer     sessionRole = RoleWireViewer
)

// isController reports whether a role may drive the runtime it is attached to.
func (r sessionRole) isController() bool {
	return r == roleController
}

// exitAgent stops one runtime's agent (and therefore its whole subagent tree)
// exactly once, whether the runtime was cooldown-evicted or closed with the hub.
func (rt *Runtime) exitAgent() error {
	if rt == nil || rt.Agent == nil {
		return nil
	}
	var failure error
	rt.agentExitOnce.Do(func() { failure = rt.Agent.Exit() })
	return failure
}

// isRestoring reports whether the runtime is currently holding a cold-attach
// restore handoff before restore_commit completes.
func (rt *Runtime) isRestoring() bool {
	if rt == nil {
		return false
	}
	rt.stateMu.Lock()
	defer rt.stateMu.Unlock()
	return rt.restoring
}

// setRestoring updates the internal restoring substate flag.
func (rt *Runtime) setRestoring(restoring bool) {
	if rt == nil {
		return
	}
	rt.stateMu.Lock()
	rt.restoring = restoring
	rt.stateMu.Unlock()
}

// markClosing marks the runtime as shutting down before its final save so no
// concurrent attach, view, or cooldown transition can re-claim or re-arm it.
func (rt *Runtime) markClosing() {
	if rt == nil {
		return
	}
	rt.stateMu.Lock()
	rt.closing = true
	rt.stateMu.Unlock()
}

// isClosing reports whether the runtime has begun closing.
func (rt *Runtime) isClosing() bool {
	if rt == nil {
		return false
	}
	rt.stateMu.Lock()
	defer rt.stateMu.Unlock()
	return rt.closing
}

// markClosed marks the runtime's final save and lease release as complete.
func (rt *Runtime) markClosed() {
	if rt == nil {
		return
	}
	rt.stateMu.Lock()
	rt.closed = true
	rt.restoring = false
	rt.stateMu.Unlock()
}

// isClosed reports whether the runtime has completed closing.
func (rt *Runtime) isClosed() bool {
	if rt == nil {
		return true
	}
	rt.stateMu.Lock()
	defer rt.stateMu.Unlock()
	return rt.closed
}

func (rt *Runtime) isUnread() bool {
	if rt == nil {
		return false
	}
	rt.stateMu.Lock()
	defer rt.stateMu.Unlock()
	return rt.unread
}

func (rt *Runtime) setUnread(unread bool) bool {
	if rt == nil {
		return false
	}
	rt.stateMu.Lock()
	changed := rt.unread != unread
	rt.unread = unread
	rt.stateMu.Unlock()
	return changed
}

// hasActiveWork reports whether the runtime is actively running a main turn,
// has any active background subagents, or has an in-flight Light Sandbox startup.
func (rt *Runtime) hasActiveWork() bool {
	if rt == nil {
		return false
	}
	rt.turnMu.Lock()
	activeTurn := rt.activeTurnID != ""
	rt.turnMu.Unlock()
	if activeTurn {
		return true
	}
	rt.sandboxInitMu.Lock()
	sandboxStarting := rt.sandboxInit != nil
	rt.sandboxInitMu.Unlock()
	if sandboxStarting {
		return true
	}
	return rt.Agent != nil && (rt.Agent.HasActiveSubagents() || rt.Agent.HasActiveBashJobs() || rt.Agent.IsPausedOrPausing())
}

// supervisorConfig is what the supervisor needs to build session runtimes:
// the application config, the hub database, the default work directory, and
// the lifecycle limits. Zero values take the named defaults. ExecutorRunner
// overrides the daemon-side SSH runner used for remote executors (tests
// inject a fake); nil uses the real ssh command runner.
type supervisorConfig struct {
	Context              context.Context
	AppConfig            *config.Config
	DB                   *db.DB
	Logger               *slog.Logger
	WorkDir              string
	DetachGrace          time.Duration
	MaxLiveRuntimes      int
	ExecutorRunner       ssh.Runner
	PodmanRunner         podman.Runner
	DefaultLocalExecutor bool
	ModelResolver        *modelcatalog.Resolver
	MCPManager           *mcp.Manager

	// TitleSummarizeTimeout bounds one hub-side session title summarization
	// (summarizer.go); zero selects DefaultTitleSummarizeTimeout.
	TitleSummarizeTimeout time.Duration
}

// supervisor owns the hub's session runtimes: a registry keyed by
// ConversationSession.ID, the attach-id index that resolves restore handoffs
// across runtimes, and the factory that builds a directory-bound agent per
// session. Every agent, projector, journal, coordinator, and restore handoff
// lives inside a runtime; the hub itself holds only transport state.
type supervisor struct {
	cfg supervisorConfig
	hub *Hub

	// titleRoute/titleModel are the hub-side session title fallback route from
	// cfg.AppConfig's default provider (nil route when there is none); adopt
	// hands them to every runtime it takes in. The conversation's own active
	// model is preferred at summarization time. See summarizer.go.
	titleRoute *provider.ProviderConfig
	titleModel string

	modelResolver *modelcatalog.Resolver
	mcpManager    *mcp.Manager

	mu             sync.Mutex
	runtimes       map[string]*Runtime
	ordered        []*Runtime
	attachRuntimes map[string]*Runtime
	executors      map[string]*executorEntry
	closed         bool
}

// newSupervisor normalizes the configuration and returns an empty supervisor.
func newSupervisor(cfg supervisorConfig) *supervisor {
	if cfg.Context == nil {
		cfg.Context = context.Background()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.DetachGrace <= 0 {
		cfg.DetachGrace = DefaultDetachGrace
	}
	if cfg.MaxLiveRuntimes <= 0 {
		cfg.MaxLiveRuntimes = MaxLiveRuntimes
	}
	if cfg.TitleSummarizeTimeout <= 0 {
		cfg.TitleSummarizeTimeout = DefaultTitleSummarizeTimeout
	}
	titleRoute, titleModel, _ := defaultTitleRoute(cfg.AppConfig)
	resolver := cfg.ModelResolver
	if resolver == nil && cfg.AppConfig != nil {
		var err error
		resolver, err = modelcatalog.NewResolverFromConfig(cfg.AppConfig, cfg.Logger)
		if err != nil {
			cfg.Logger.Warn("failed to initialize model catalog resolver", "error", err)
		}
	}
	mcpMgr := cfg.MCPManager
	if mcpMgr == nil && cfg.AppConfig != nil && len(cfg.AppConfig.MCP.Servers) > 0 {
		mcpMgr = mcp.NewManager(cfg.AppConfig.MCP, mcp.WithLogger(cfg.Logger))
		mcpMgr.Start(cfg.Context)
	}
	sup := &supervisor{
		cfg:            cfg,
		titleRoute:     titleRoute,
		titleModel:     titleModel,
		modelResolver:  resolver,
		mcpManager:     mcpMgr,
		runtimes:       make(map[string]*Runtime),
		attachRuntimes: make(map[string]*Runtime),
		executors:      make(map[string]*executorEntry),
	}
	if mcpMgr != nil {
		mcpMgr.OnToolsChanged(sup.syncAllRuntimesMCPTools)
	}
	return sup
}

func (s *supervisor) syncAllRuntimesMCPTools() {
	if s == nil {
		return
	}
	s.mu.Lock()
	runtimes := make([]*Runtime, 0, len(s.runtimes))
	for _, rt := range s.runtimes {
		if rt != nil && rt.Agent != nil {
			runtimes = append(runtimes, rt)
		}
	}
	s.mu.Unlock()
	for _, rt := range runtimes {
		rt.Agent.SyncMCPTools()
	}
}

func (s *supervisor) closeMCPManager() {
	if s == nil || s.mcpManager == nil {
		return
	}
	_ = s.mcpManager.Close()
}

// newSupervisedHub builds a hub whose supervisor owns the runtime registry
// and constructs directory-bound session runtimes on explicit sessions_create
// or sessions_attach calls.
func newSupervisedHub(cfg supervisorConfig) (*Hub, error) {
	return newSupervisor(cfg).newHub()
}

// newHub builds the hub for this supervisor.
func (s *supervisor) newHub() (*Hub, error) {
	h := &Hub{
		sup:          s,
		conns:        make(map[*conn]struct{}),
		writeTimeout: DefaultConnectionWriteTimeout,
	}
	h.pairing = NewPairingManager(s.cfg.DB, h.broadcastNotification)
	s.hub = h
	return h, nil
}

// expandHomeDir expands a leading "~" or "~/" using the hub host's home
// directory so remote clients can pass "~/Workspace/project" without knowing
// the remote user's absolute home path.
func expandHomeDir(dir string) (string, error) {
	if dir == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, dir[2:]), nil
	}
	return dir, nil
}

// createSession builds a fresh directory-bound runtime, creates its
// ConversationSession row + lease + coordinator immediately so it has a real
// session ID from birth, indexes it, and claims controller for c.
func (s *supervisor) createSession(directory string, params wire.AttachParams, c *conn) (*Runtime, wire.SessionSummary, error) {
	if s.isClosed() {
		return nil, wire.SessionSummary{}, errors.New("hub supervisor is closed")
	}
	if s.cfg.DB == nil {
		return nil, wire.SessionSummary{}, errors.New("hub session runtime requires a hub database")
	}
	if directory == "" {
		directory = s.cfg.WorkDir
	}
	if directory == "" {
		return nil, wire.SessionSummary{}, errors.New("sessions_create requires a directory")
	}
	expandedDir, err := expandHomeDir(directory)
	if err != nil {
		return nil, wire.SessionSummary{}, fmt.Errorf("resolve session directory: %w", err)
	}
	canonical, err := db.CanonicalDirectory(expandedDir)
	if err != nil {
		return nil, wire.SessionSummary{}, fmt.Errorf("resolve session directory: %w", err)
	}
	if err := s.ensureCapacity(); err != nil {
		return nil, wire.SessionSummary{}, err
	}
	a, err := s.newAgent(canonical, params)
	if err != nil {
		return nil, wire.SessionSummary{}, err
	}
	runtime, err := NewRuntimeWithPersistence(a, s.cfg.DB, canonical)
	if err != nil {
		_ = a.Exit()
		return nil, wire.SessionSummary{}, err
	}
	if err := s.adopt(runtime); err != nil {
		_ = a.Exit()
		return nil, wire.SessionSummary{}, err
	}
	summary, err := runtime.ensureCoordinator()
	if err != nil {
		s.closeRuntimeNow(runtime)
		return nil, wire.SessionSummary{}, err
	}
	s.mu.Lock()
	if s.closed || runtime.isClosing() {
		s.mu.Unlock()
		s.closeRuntimeNow(runtime)
		return nil, wire.SessionSummary{}, errors.New("hub supervisor is closed")
	}
	runtime.addController(c)
	runtime.lastPublicState = computePublicState(runtime.hasActiveWork(), true)
	s.mu.Unlock()
	if !s.cfg.DefaultLocalExecutor {
		runtime.bindAndStartDefaultLightSandbox(canonical)
	}
	return runtime, summary, nil
}

// ErrMaxSessionsReached reports a runtime open refused because the hub already
// holds MaxLiveRuntimes live runtimes. It is reported, never enforced by
// evicting a session someone else is driving.
var ErrMaxSessionsReached = errors.New(maxSessionsReason)

// openRuntime returns the live runtime driving one conversation session, or
// opens a new one bound to that row's directory. Opening a row that is already
// live returns the existing runtime, so the MaxLiveRuntimes cap counts distinct
// sessions rather than calls.
func (s *supervisor) openRuntime(sessionID string, params wire.AttachParams) (*Runtime, error) {
	if s.cfg.DB == nil {
		return nil, errors.New("hub session runtime requires a hub database")
	}
	if runtime := s.runtimeFor(sessionID); runtime != nil {
		return runtime, nil
	}
	row, err := s.cfg.DB.GetConversationSession(sessionID, "")
	if err != nil {
		return nil, fmt.Errorf("resolve session %s: %w", sessionID, err)
	}
	if err := s.ensureCapacity(); err != nil {
		return nil, err
	}
	runtime, err := s.newRuntime(row, params)
	if err != nil {
		return nil, err
	}
	return runtime, nil
}

// newRuntime builds one directory-bound runtime for a conversation row: its
// agent gets the row's session manager, local executor, and skill roots, and
// the attach parameters apply to that agent only. The runtime is adopted and
// registered under the row it was opened for.
func (s *supervisor) newRuntime(row db.ConversationSession, params wire.AttachParams) (*Runtime, error) {
	a, err := s.newAgent(row.Directory, params)
	if err != nil {
		return nil, err
	}
	runtime, err := NewRuntimeWithPersistence(a, s.cfg.DB, row.Directory)
	if err != nil {
		_ = a.Exit()
		return nil, err
	}
	runtime.setUnread(row.Unread)
	if err := s.adopt(runtime); err != nil {
		_ = a.Exit()
		return nil, err
	}
	// The runtime belongs to the row it was opened for from the start, even
	// before its own coordinator exists.
	s.indexRuntime(runtime, row.ID)
	return runtime, nil
}

// ensureCapacity guarantees a slot below MaxLiveRuntimes by evicting the
// oldest idle-cooldown runtimes (earliest non-zero idleSince) first. It
// returns ErrMaxSessionsReached only when every slot is occupied by a running,
// attached, or viewer-watched runtime.
func (s *supervisor) ensureCapacity() error {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errors.New("hub supervisor is closed")
		}
		maximum := s.cfg.MaxLiveRuntimes
		if len(s.ordered) < maximum {
			s.mu.Unlock()
			return nil
		}
		var victim *Runtime
		for _, rt := range s.ordered {
			if rt == nil || rt.isClosing() || rt.isClosed() || rt.idleSince.IsZero() {
				continue
			}
			if rt.hasActiveWork() || rt.hasControllers() || s.attachedConnCount(rt) > 0 {
				continue
			}
			if victim == nil || rt.idleSince.Before(victim.idleSince) {
				victim = rt
			}
		}
		if victim == nil {
			s.mu.Unlock()
			return fmt.Errorf("%w (%d sessions)", ErrMaxSessionsReached, maximum)
		}
		victim.markClosing()
		s.cancelCooldownLocked(victim)
		s.mu.Unlock()
		s.closeRuntimeNow(victim)
	}
}

// evictIfIdle synchronously closes an idle-cooldown, unattached runtime
// (releasing its DB lease and unregistering it) and returns true. Checking
// !rt.idleSince.IsZero() matches ensureCapacity's predicate and prevents a
// TOCTOU race with a concurrent viewSession (which clears idleSince before
// c.runtime is set) or cold attachSession (which indexes a new runtime before
// claiming controller).
func (s *supervisor) evictIfIdle(rt *Runtime) bool {
	if s == nil || rt == nil {
		return false
	}
	s.mu.Lock()
	if s.closed || rt.isClosing() || rt.isClosed() || rt.idleSince.IsZero() || rt.hasActiveWork() || rt.hasControllers() || s.attachedConnCount(rt) > 0 {
		s.mu.Unlock()
		return false
	}
	rt.markClosing()
	s.cancelCooldownLocked(rt)
	s.mu.Unlock()
	s.closeRuntimeNow(rt)
	return true
}

// newAgent constructs one session agent through the same options list the
// Phase 3 daemon used for its pinned agent, bound to the session directory:
// WithSessionDirectory gives the agent a directory-matched session manager (so
// every pkg/session directory guard holds by construction), the local executor
// is bound to the same directory, and the attach parameters configure only this
// agent.
func (s *supervisor) newAgent(directory string, params wire.AttachParams) (*agent.Agent, error) {
	skills, err := s.discoverSkills(directory)
	if err != nil {
		return nil, err
	}
	cfg := agent.AgentConfig{
		Context:       s.cfg.Context,
		ActorType:     agent.ActorTypeAgent,
		AppConfig:     s.cfg.AppConfig,
		Logger:        s.cfg.Logger,
		Skills:        skills,
		ModelResolver: s.modelResolver,
		MCPManager:    s.mcpManager,
	}
	if params.SystemPrompt != "" {
		cfg.SystemPrompt = params.SystemPrompt
	}
	if s.cfg.DB != nil {
		cfg.DB = s.cfg.DB
	}
	if directory != "" {
		cfg.SessionDirectory = directory
	}
	options := agent.OptionsFromConfig(cfg)
	if directory != "" {
		options = append(options, agent.WithExecutor(executor.NewLocalExecutorWithEnv(directory, s.localExecutorEnv())))
	}
	a := agent.NewAgent(options...)
	a.RestoreLastModel()
	// Warm the model cache in the background so the first /models can serve a
	// cached list immediately while providers are queried for fresh data.
	a.WarmModelsCache()
	if params.AgentProfile != "" {
		profile, err := s.agentProfile(directory, params.AgentProfile)
		if err != nil {
			_ = a.Exit()
			return nil, err
		}
		if err := a.ApplyAgentProfile(profile); err != nil {
			_ = a.Exit()
			return nil, err
		}
	}
	go a.Run()
	return a, nil
}

// agentProfile resolves one attach agent profile the way the CLI startup does:
// the built-in "default", or a named profile discovered from the hub home and
// the session directory's own .golemmus/agents.
func (s *supervisor) agentProfile(directory, name string) (*agent.AgentProfile, error) {
	if name == "default" {
		return &agent.AgentProfile{Name: "default"}, nil
	}
	if directory == "" {
		directory = s.cfg.WorkDir
	}
	for _, entry := range agent.DiscoverAgentProfiles(agent.DefaultAgentDirs(directory)...) {
		if entry.Name != name {
			continue
		}
		if entry.Err != nil {
			return nil, entry.Err
		}
		return entry.Profile, nil
	}
	return nil, fmt.Errorf("agent profile %q not found", name)
}

// discoverSkills lists the skill roots for one session directory: the global
// roots plus that directory's project-local skill directories. Candidate paths
// are existence-filtered first so missing skill roots are not a listing failure.
func (s *supervisor) discoverSkills(directory string) (tool.SkillInfos, error) {
	candidates := tool.SkillDirsForWorkdir(directory)
	existing := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			existing = append(existing, candidate)
		}
	}
	skills, err := tool.DiscoverSkills(existing...)
	if err != nil {
		return nil, fmt.Errorf("error listing skills: %w", err)
	}
	return skills, nil
}

// database reports the hub's data-plane database.
func (s *supervisor) database() *db.DB {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.DB
}

// listSessions tags stored conversation rows with the public state of the
// runtime the supervisor holds for them: a row with no active runtime (or an
// idle warm runtime) reports idle with Live=false.
func (s *supervisor) listSessions(rows []db.ConversationSession) []wire.SessionRuntimeInfo {
	infos := make([]wire.SessionRuntimeInfo, 0, len(rows))
	for _, row := range rows {
		info := wire.SessionRuntimeInfo{
			SessionSummary: sessionSummaryOf(row),
			State:          wire.SessionStateIdle,
		}
		if runtime := s.runtimeFor(row.ID); runtime != nil && !runtime.isClosing() && !runtime.isClosed() {
			state := s.publicState(runtime)
			info.State = state
			info.Live = state != wire.SessionStateIdle
			info.Unread = runtime.isUnread()
			info.Participants = s.sessionParticipants(runtime)
		}
		infos = append(infos, info)
	}
	return infos
}

// adopt registers an existing runtime with the supervisor and starts its
// recording: the agent event subscription fans into that runtime's journal
// and canonical projector, and a persistence-bound runtime initializes its
// history and starts its own lease heartbeat.
func (s *supervisor) adopt(runtime *Runtime) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("hub supervisor is closed")
	}
	if s.hub == nil {
		s.mu.Unlock()
		return errors.New("runtime adopted without a hub")
	}
	s.ordered = append(s.ordered, runtime)
	runtime.hub = s.hub
	runtime.titleRoute = s.titleRoute
	runtime.titleModel = s.titleModel
	runtime.titleSummarizeTimeout = s.cfg.TitleSummarizeTimeout
	s.mu.Unlock()

	events, unsubscribe := runtime.Agent.SubscribeLossless()
	runtime.recorderCancel = unsubscribe
	runtime.recorderDone = make(chan struct{})
	runtime.hook = startTurnHook(runtime)
	go func() {
		defer close(runtime.recorderDone)
		runtime.record(events)
	}()
	runtime.wireQueueNotifier()
	if runtime.Database != nil && runtime.Directory != "" {
		runtime.Agent.InitializeHistory()
		go runtime.heartbeat()
	}
	s.indexRuntime(runtime, runtime.SessionID())
	return nil
}

// indexRuntime registers a runtime under the conversation session id it
// currently drives, and re-keys it when the runtime moves to another row. The
// caller supplies the id: the supervisor lock is never held while a runtime's
// own locks are taken.
func (s *supervisor) indexRuntime(runtime *Runtime, sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, registered := range s.runtimes {
		if registered == runtime && id != sessionID {
			delete(s.runtimes, id)
		}
	}
	s.runtimes[sessionID] = runtime
}

// unindexRuntime drops a runtime from the registry (its row is closed).
func (s *supervisor) unindexRuntime(runtime *Runtime) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, registered := range s.runtimes {
		if registered == runtime {
			delete(s.runtimes, id)
		}
	}
}

// indexAttach records which runtime owns a restore handoff, so
// restore_commit and restore_reject resolve across runtimes.
func (s *supervisor) indexAttach(attachID string, runtime *Runtime) {
	if attachID == "" || runtime == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attachRuntimes[attachID] = runtime
}

// unindexAttach drops one attach-id entry.
func (s *supervisor) unindexAttach(attachID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.attachRuntimes, attachID)
}

// runtimeForAttach resolves the runtime a pending handoff belongs to.
func (s *supervisor) runtimeForAttach(attachID string) (*Runtime, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runtime, ok := s.attachRuntimes[attachID]
	return runtime, ok
}

// runtimeFor looks up the runtime driving one conversation session id. Only
// the registry map is consulted: a runtime's session id is its coordinator's,
// and reading it under the supervisor lock would invert the lock order with
// the runtime-side re-index.
func (s *supervisor) runtimeFor(sessionID string) *Runtime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtimes[sessionID]
}

// runtimesList returns the registered runtimes in creation order.
func (s *supervisor) runtimesList() []*Runtime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Runtime(nil), s.ordered...)
}

// runtimeCount reports how many runtimes the supervisor holds.
func (s *supervisor) runtimeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ordered)
}

// closeRuntimes closes every runtime: final save and lease release for its
// coordinator, its pending handoffs rejected, its recorder detached, and
// Agent.Exit() cascaded into every runtime's agent and subagent tree. It
// returns the joined outcome.
func (s *supervisor) closeRuntimes() error {
	s.mu.Lock()
	s.closed = true
	runtimes := append([]*Runtime(nil), s.ordered...)
	for _, runtime := range runtimes {
		runtime.markClosing()
		s.cancelCooldownLocked(runtime)
	}
	s.ordered = nil
	s.runtimes = make(map[string]*Runtime)
	s.attachRuntimes = make(map[string]*Runtime)
	s.mu.Unlock()
	var failure error
	for _, runtime := range runtimes {
		failure = errors.Join(failure, runtime.close(), runtime.exitAgent())
	}
	// Executor connections are hub-global: the registry only closes after
	// every runtime has done its final save (daemon-shutdown close).
	s.closeExecutors()
	return failure
}

// attachSession resolves one sessions_attach call. A session the supervisor
// already runs (active or warm in cooldown) is claimed for the connection: its
// pending cooldown timer is cancelled and it reuses the warm runtime without a
// cold DB restore (a restoring runtime keeps its internal restoring flag and
// answers with a fresh cold-attach handshake). An evicted row gets a new
// directory-bound runtime in internal restoring substate. A session another
// connection already controls (or that is mid-close) reports busy: the hub
// never takes a session away from the client driving it or re-claims a closing
// runtime. The booleans are (cold attach, busy).
func (s *supervisor) attachSession(sessionID string, params wire.AttachParams, c *conn) (*Runtime, bool, bool, error) {
	if s.isClosed() {
		return nil, false, false, errors.New("hub supervisor is closed")
	}
	s.mu.Lock()
	runtime := s.runtimes[sessionID]
	if runtime != nil {
		if runtime.isClosing() || runtime.isClosed() {
			s.mu.Unlock()
			return runtime, false, true, nil
		}
		// Cold-attach serialization: while the initial attacher is still in
		// the restore_commit / restore_reject handoff, reject concurrent
		// sessions_attach calls as retryable session_busy so two clients never
		// race the restore handshake.
		if runtime.isRestoring() && runtime.hasControllers() && !runtime.isController(c) {
			s.mu.Unlock()
			return runtime, false, true, nil
		}
		runtime.addController(c)
		s.cancelCooldownLocked(runtime)
		cold := runtime.isRestoring()
		runtime.lastPublicState = computePublicState(runtime.hasActiveWork(), true)
		s.mu.Unlock()
		return runtime, cold, false, nil
	}
	s.mu.Unlock()

	database := s.database()
	if database == nil {
		return nil, false, false, errors.New("hub session runtime requires a hub database")
	}
	row, rowErr := database.GetConversationSession(sessionID, "")
	if rowErr != nil {
		return nil, false, false, fmt.Errorf("resolve session %s: %w", sessionID, rowErr)
	}
	if err := s.ensureCapacity(); err != nil {
		return nil, false, false, err
	}
	runtime, err := s.newRuntime(row, params)
	if err != nil {
		return nil, false, false, err
	}
	s.mu.Lock()
	if s.closed || runtime.isClosing() {
		s.mu.Unlock()
		s.closeRuntimeNow(runtime)
		return nil, false, false, errors.New("hub supervisor is closed")
	}
	if registered := s.runtimes[sessionID]; registered != nil && registered != runtime {
		// A concurrent attach to the same row won the registry: close this
		// unused runtime. If the winner is still restoring or closing, report
		// busy; if it is already live, join it as a Co-Driver.
		s.mu.Unlock()
		s.closeRuntimeNow(runtime)
		return s.attachSession(sessionID, params, c)
	}
	if runtime.isRestoring() && runtime.hasControllers() && !runtime.isController(c) {
		s.mu.Unlock()
		return runtime, false, true, nil
	}
	runtime.addController(c)
	runtime.setRestoring(true)
	runtime.lastPublicState = computePublicState(runtime.hasActiveWork(), true)
	s.mu.Unlock()
	return runtime, true, false, nil
}

// takeoverSession claims the controller role on one conversation session for c,
// demoting any previous controller on that live runtime to roleViewer instead
// of returning session_busy. The previous controller's event subscription and
// any in-flight turn on the runtime remain completely uninterrupted.
func (s *supervisor) takeoverSession(sessionID string, params wire.AttachParams, c *conn) (*Runtime, *conn, bool, error) {
	if s.isClosed() {
		return nil, nil, false, errors.New("hub supervisor is closed")
	}
	s.mu.Lock()
	runtime := s.runtimes[sessionID]
	if runtime != nil {
		if runtime.isClosing() || runtime.isClosed() {
			s.mu.Unlock()
			return nil, nil, false, fmt.Errorf("sessions_takeover: session %s is closing", sessionID)
		}
		var prev *conn
		for other := range runtime.controllers {
			if other == c {
				continue
			}
			other.runtimeMu.Lock()
			if other.runtime == runtime && other.role == roleController {
				other.role = roleViewer
				if prev == nil {
					prev = other
				}
			}
			other.runtimeMu.Unlock()
		}
		runtime.controllers = map[*conn]struct{}{c: {}}
		s.cancelCooldownLocked(runtime)
		cold := runtime.isRestoring()
		runtime.lastPublicState = computePublicState(runtime.hasActiveWork(), true)
		s.mu.Unlock()
		return runtime, prev, cold, nil
	}
	s.mu.Unlock()

	database := s.database()
	if database == nil {
		return nil, nil, false, errors.New("hub session runtime requires a hub database")
	}
	row, rowErr := database.GetConversationSession(sessionID, "")
	if rowErr != nil {
		return nil, nil, false, fmt.Errorf("resolve session %s: %w", sessionID, rowErr)
	}
	if err := s.ensureCapacity(); err != nil {
		return nil, nil, false, err
	}
	runtime, err := s.newRuntime(row, params)
	if err != nil {
		return nil, nil, false, err
	}
	s.mu.Lock()
	if s.closed || runtime.isClosing() {
		s.mu.Unlock()
		s.closeRuntimeNow(runtime)
		return nil, nil, false, errors.New("hub supervisor is closed")
	}
	if registered := s.runtimes[sessionID]; registered != nil && registered != runtime {
		s.mu.Unlock()
		s.closeRuntimeNow(runtime)
		return s.takeoverSession(sessionID, params, c)
	}
	var prev *conn
	for other := range runtime.controllers {
		if other == c {
			continue
		}
		other.runtimeMu.Lock()
		if other.runtime == runtime && other.role == roleController {
			other.role = roleViewer
			if prev == nil {
				prev = other
			}
		}
		other.runtimeMu.Unlock()
	}
	runtime.controllers = map[*conn]struct{}{c: {}}
	runtime.setRestoring(true)
	runtime.lastPublicState = computePublicState(runtime.hasActiveWork(), true)
	s.mu.Unlock()
	return runtime, prev, true, nil
}

// viewSession resolves one sessions_view call: any registered runtime that is
// not closing or closed can be watched, including a restoring or idle-cooldown
// one — a viewer joining cancels any pending cooldown timer.
func (s *supervisor) viewSession(sessionID string) (*Runtime, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runtime := s.runtimes[sessionID]
	if runtime == nil || runtime.isClosing() || runtime.isClosed() {
		return nil, false
	}
	s.cancelCooldownLocked(runtime)
	return runtime, true
}

// runtimeForSubscribe resolves the runtime an events_subscribe {session_id}
// re-points its connection at.
func (s *supervisor) runtimeForSubscribe(sessionID string) (*Runtime, bool) {
	return s.viewSession(sessionID)
}

// cancelCooldownLocked stops any pending cooldown timer and clears idleSince.
// Caller must hold s.mu.
func (s *supervisor) cancelCooldownLocked(rt *Runtime) {
	if rt == nil {
		return
	}
	rt.cooldownGen++
	if rt.cooldownTimer != nil {
		rt.cooldownTimer.Stop()
		rt.cooldownTimer = nil
	}
	rt.idleSince = time.Time{}
}

// computePublicState maps (activeWork, hasController) to one of the three
// public wire session states.
func computePublicState(activeWork, hasController bool) string {
	switch {
	case activeWork:
		return wire.SessionStateRunning
	case hasController:
		return wire.SessionStateAttached
	default:
		return wire.SessionStateIdle
	}
}

// publicState reports a runtime's current public state ("running", "attached",
// or "idle").
func (s *supervisor) publicState(rt *Runtime) string {
	if rt == nil {
		return wire.SessionStateIdle
	}
	if s == nil {
		return computePublicState(rt.hasActiveWork(), false)
	}
	s.mu.Lock()
	hasController := rt.hasControllers()
	closed := rt.isClosing() || rt.isClosed()
	s.mu.Unlock()
	if closed {
		return wire.SessionStateIdle
	}
	return computePublicState(rt.hasActiveWork(), hasController)
}

// hasRunningRuntimes reports whether any non-closing runtime currently has
// active work (active main turn, active subagents, or in-flight sandbox init).
func (s *supervisor) hasRunningRuntimes() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rt := range s.ordered {
		if rt != nil && !rt.isClosing() && !rt.isClosed() && rt.hasActiveWork() {
			return true
		}
	}
	return false
}

// reconcileRuntime is the single driver for runtime public-state transitions,
// cooldown timer arming/cancellation, and session_state notifications.
//
// Lock ordering: s.mu -> {rt.stateMu, rt.turnMu, rt.sandboxInitMu, s.hub.connMu -> c.runtimeMu}.
// Notifications are emitted after releasing s.mu so rt.SessionID() (rt.coordinatorMu)
// is never acquired under s.mu.
func (s *supervisor) reconcileRuntime(rt *Runtime) {
	if s == nil || rt == nil {
		return
	}
	s.mu.Lock()
	if s.closed || rt.isClosing() || rt.isClosed() {
		s.mu.Unlock()
		return
	}
	activeWork := rt.hasActiveWork()
	hasController := rt.hasControllers()
	attachedConns := s.attachedConnCount(rt)
	state := computePublicState(activeWork, hasController)

	if activeWork || hasController || attachedConns > 0 {
		s.cancelCooldownLocked(rt)
	} else if rt.cooldownTimer == nil {
		rt.cooldownGen++
		gen := rt.cooldownGen
		rt.idleSince = time.Now()
		rt.cooldownTimer = time.AfterFunc(s.cfg.DetachGrace, func() { s.expireCooldown(rt, gen) })
	}

	wasRunning := rt.lastPublicState == wire.SessionStateRunning
	becameUnread := false
	if wasRunning && !activeWork && attachedConns == 0 {
		if rt.setUnread(true) {
			becameUnread = true
		}
	}

	changed := rt.lastPublicState != state || becameUnread
	rt.lastPublicState = state
	s.mu.Unlock()

	if becameUnread {
		s.persistUnread(rt, "", true)
	}
	if changed {
		s.notifyRuntimeState(rt, "", "", state)
	}
}

// expireCooldown evicts an idle, unattached runtime whose warm cooldown window
// elapsed. If active work started or any connection attached in the meantime,
// eviction is aborted.
func (s *supervisor) expireCooldown(rt *Runtime, gen uint64) {
	if s == nil || rt == nil || s.isClosed() {
		return
	}
	s.mu.Lock()
	if rt.cooldownGen != gen {
		s.mu.Unlock()
		return
	}
	rt.cooldownTimer = nil
	if s.closed || rt.isClosing() || rt.isClosed() || rt.hasActiveWork() || rt.hasControllers() || s.attachedConnCount(rt) > 0 {
		rt.idleSince = time.Time{}
		s.mu.Unlock()
		return
	}
	rt.markClosing()
	s.mu.Unlock()

	s.closeRuntimeNow(rt)
}

// releaseClaim ends c's controller claim on one runtime and reconciles its
// public state and cooldown timer. It returns true when c's claim was released.
func (s *supervisor) releaseClaim(runtime *Runtime, c *conn) bool {
	s.mu.Lock()
	if runtime == nil || s.closed || !runtime.isController(c) || runtime.isClosing() || runtime.isClosed() {
		s.mu.Unlock()
		return false
	}
	runtime.removeController(c)
	s.mu.Unlock()
	s.reconcileRuntime(runtime)
	return true
}

// detachConnection ends one connection's attachment to a runtime through
// sessions_detach: if it held controller, that claim is cleared; in either
// case the runtime is reconciled (updating state and arming cooldown if idle
// with zero remaining connections).
func (s *supervisor) detachConnection(c *conn, runtime *Runtime, role sessionRole) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	s.mu.Lock()
	if s.closed || runtime.isClosing() || runtime.isClosed() {
		s.mu.Unlock()
		return false
	}
	released := runtime.removeController(c)
	s.mu.Unlock()
	s.reconcileRuntime(runtime)
	return released
}

// connClosed reports a connection leaving the runtime it was attached to. A
// controller claim is cleared and the runtime is reconciled so either it stays
// running (active work), stays warm (other viewers/controllers remain), or
// arms cooldown.
func (s *supervisor) connClosed(c *conn, runtime *Runtime, role sessionRole) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	runtime.clearCommandOwner(c)
	s.mu.Lock()
	if s.closed || runtime.isClosing() || runtime.isClosed() {
		s.mu.Unlock()
		return false
	}
	released := runtime.removeController(c)
	s.mu.Unlock()
	s.reconcileRuntime(runtime)
	s.notifyRuntimePresence(runtime, "")
	return released
}

// closeRuntimeNow shuts one runtime down and drops it from the registry:
// mark closing, final save and lease release, then Agent.Exit() for its whole
// subagent tree, then the registry prune — so any observation of the runtime
// as gone implies its lease is already released.
func (s *supervisor) closeRuntimeNow(runtime *Runtime) {
	if runtime == nil {
		return
	}
	s.mu.Lock()
	runtime.markClosing()
	s.cancelCooldownLocked(runtime)
	s.mu.Unlock()
	failure := runtime.close()
	failure = errors.Join(failure, runtime.exitAgent())
	if failure != nil && s.hub != nil {
		s.hub.recordPersistenceError(failure)
	}
	s.mu.Lock()
	kept := s.ordered[:0]
	for _, registered := range s.ordered {
		if registered != runtime {
			kept = append(kept, registered)
		}
	}
	s.ordered = kept
	for attachID, owner := range s.attachRuntimes {
		if owner == runtime {
			delete(s.attachRuntimes, attachID)
		}
	}
	s.mu.Unlock()
}

// attachedConnCount counts the live connections currently attached to one
// runtime.
func (s *supervisor) attachedConnCount(runtime *Runtime) int {
	if s.hub == nil || runtime == nil {
		return 0
	}
	s.hub.connMu.Lock()
	defer s.hub.connMu.Unlock()
	count := 0
	for c := range s.hub.conns {
		if c.attachesTo(runtime) {
			count++
		}
	}
	return count
}

// clearUnread clears the unread flag on a runtime (when a client attaches or
// views it) and persists the cleared state to the database without bumping
// updated_at.
func (s *supervisor) clearUnread(rt *Runtime, sessionID string) {
	if s == nil || rt == nil {
		return
	}
	rt.setUnread(false)
	s.persistUnread(rt, sessionID, false)
}

func (s *supervisor) persistUnread(rt *Runtime, sessionID string, unread bool) {
	if rt == nil {
		return
	}
	database := rt.Database
	if database == nil && s != nil {
		database = s.database()
	}
	if database == nil {
		return
	}
	if sessionID == "" {
		sessionID = rt.SessionID()
	}
	if sessionID == "" {
		return
	}
	_ = database.MarkConversationSessionUnread(sessionID, unread)
}

// notifyRuntimeState reports a runtime's lifecycle state (and, when a role
// change caused it, the role) to every connection attached to that runtime,
// and broadcasts role-less state/unread updates to other hub connections so
// open session browsers stay in sync.
func (s *supervisor) notifyRuntimeState(runtime *Runtime, sessionID, role, state string) {
	if runtime == nil {
		return
	}
	if sessionID == "" {
		sessionID = runtime.SessionID()
	}
	s.notifySessionState(runtime, sessionID, role, state, runtime.isUnread())
}

// notifySessionState emits one session_state notification to the connections
// attached to one runtime (with role) and broadcasts a role-less state/unread
// update to other hub connections.
func (s *supervisor) notifySessionState(runtime *Runtime, sessionID, role, state string, unread bool) {
	if s.hub == nil || sessionID == "" {
		return
	}
	attachedParams := wire.SessionStateParams{SessionID: sessionID, Role: role, State: state, Unread: unread}
	broadcastParams := wire.SessionStateParams{SessionID: sessionID, State: state, Unread: unread}
	s.hub.connMu.Lock()
	defer s.hub.connMu.Unlock()
	for c := range s.hub.conns {
		if c.attachesTo(runtime) {
			c.notify(wire.NotifySessionState, attachedParams)
		} else {
			c.notify(wire.NotifySessionState, broadcastParams)
		}
	}
}

// notifyRuntimeRoles emits one session_state notification per connection: each
// connection attached to runtime receives its own actual role ("controller" or
// "viewer"), while other hub connections receive a role-less state update.
func (s *supervisor) notifyRuntimeRoles(runtime *Runtime, sessionID, state string) {
	if s.hub == nil || runtime == nil {
		return
	}
	if sessionID == "" {
		sessionID = runtime.SessionID()
	}
	if sessionID == "" {
		return
	}
	unread := runtime.isUnread()
	broadcastParams := wire.SessionStateParams{SessionID: sessionID, State: state, Unread: unread}
	s.hub.connMu.Lock()
	defer s.hub.connMu.Unlock()
	for c := range s.hub.conns {
		if c.attachesTo(runtime) {
			c.notify(wire.NotifySessionState, wire.SessionStateParams{
				SessionID: sessionID,
				Role:      string(c.currentRole()),
				State:     state,
				Unread:    unread,
			})
		} else {
			c.notify(wire.NotifySessionState, broadcastParams)
		}
	}
}

// sessionParticipants snapshots every connection currently attached to rt,
// deterministically sorted by DisplayName then ClientID.
func (s *supervisor) sessionParticipants(rt *Runtime) []wire.SessionParticipant {
	if s == nil || s.hub == nil || rt == nil {
		return nil
	}
	s.hub.connMu.Lock()
	participants := make([]wire.SessionParticipant, 0)
	for c := range s.hub.conns {
		if !c.attachesTo(rt) {
			continue
		}
		p := c.principal()
		participants = append(participants, wire.SessionParticipant{
			UserID:      p.UserID,
			DisplayName: p.DisplayName,
			ClientID:    p.ClientID,
			ClientKind:  p.ClientKind,
			Role:        string(c.currentRole()),
		})
	}
	s.hub.connMu.Unlock()
	sort.Slice(participants, func(i, j int) bool {
		if participants[i].DisplayName != participants[j].DisplayName {
			return participants[i].DisplayName < participants[j].DisplayName
		}
		return participants[i].ClientID < participants[j].ClientID
	})
	return participants
}

// notifyRuntimePresence broadcasts the current participant roster for rt to
// every connection attached to it.
func (s *supervisor) notifyRuntimePresence(rt *Runtime, sessionID string) {
	if s == nil || s.hub == nil || rt == nil {
		return
	}
	if sessionID == "" {
		sessionID = rt.SessionID()
	}
	if sessionID == "" {
		return
	}
	participants := s.sessionParticipants(rt)
	if participants == nil {
		participants = []wire.SessionParticipant{}
	}
	params := wire.SessionPresenceParams{
		SessionID:    sessionID,
		Participants: participants,
	}
	s.hub.connMu.Lock()
	defer s.hub.connMu.Unlock()
	for c := range s.hub.conns {
		if c.attachesTo(rt) {
			c.notify(wire.NotifySessionPresence, params)
		}
	}
}

// isClosed reports whether the supervisor has been closed (hub shutdown).
func (s *supervisor) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// clearClaim drops a connection's claim on one runtime without arming grace:
// the runtime itself is being closed.
func (s *supervisor) clearClaim(runtime *Runtime, c *conn) {
	s.mu.Lock()
	if runtime != nil {
		runtime.removeController(c)
	}
	s.mu.Unlock()
}

// finishRestore clears the internal restoring substate once a cold-attach
// restore handoff commits and reports the runtime's current public state.
func (s *supervisor) finishRestore(runtime *Runtime, c *conn) {
	if runtime == nil {
		return
	}
	s.mu.Lock()
	if runtime.isController(c) && runtime.isRestoring() && !runtime.isClosing() {
		runtime.setRestoring(false)
	}
	state := computePublicState(runtime.hasActiveWork(), runtime.hasControllers())
	runtime.lastPublicState = state
	s.mu.Unlock()
	s.notifyRuntimeState(runtime, "", RoleWireController, state)
}
