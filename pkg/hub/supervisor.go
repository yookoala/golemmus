package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/wire"
)

// Lifecycle limits named by the master plan (§5.5) and the Phase 4 plan's
// Global Constraints. DefaultDetachGrace is how long a runtime keeps its
// agent — and therefore its whole subagent tree — alive after its controller
// disconnects or detaches; MaxLiveRuntimes caps how many live and detached
// runtimes one hub holds (over the cap is an explicit rejection, never a
// silent eviction); GraceTurnDrain bounds how long a grace-expiring runtime
// may finish its in-flight turn before the hub terminates it with a final
// save; DefaultAttachTailLimit is the attach baseline transcript window.
const (
	DefaultDetachGrace     = 60 * time.Second
	MaxLiveRuntimes        = 16
	GraceTurnDrain         = 10 * time.Second
	DefaultAttachTailLimit = DefaultTailLimit
)

// runtimeState is one supervisor runtime lifecycle state (master §5.5):
// closed (the DB row has no agent) → restoring (a two-phase handoff is
// resolving) → live (one controller drives the agent, N viewers watch) →
// detached (no controller; the grace timer keeps the agent alive) → closed.
type runtimeState string

const (
	RuntimeStateClosed    runtimeState = "closed"
	RuntimeStateRestoring runtimeState = "restoring"
	RuntimeStateLive      runtimeState = "live"
	RuntimeStateDetached  runtimeState = "detached"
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
// (drives that runtime's agent) or viewer (read-only stream). An authed
// connection with no explicit attach is implicitly the controller of its
// attached runtime, which is the Phase 3 single-client behavior.
type sessionRole string

const (
	// roleImplicit is an attached connection that never claimed a session
	// explicitly: it is the controller of the runtime it attached, which is
	// the Phase 3 single-client behavior. roleNone is what a detach leaves
	// behind: no role on that runtime.
	roleImplicit   sessionRole = ""
	roleNone       sessionRole = "none"
	roleController sessionRole = RoleWireController
	roleViewer     sessionRole = RoleWireViewer
)

// isController reports whether a role may drive the runtime it is attached to.
func (r sessionRole) isController() bool {
	return r == roleController || r == roleImplicit
}

// exitAgent stops one runtime's agent (and therefore its whole subagent tree)
// exactly once, whether the runtime was grace-closed, closed with the hub, or
// exited by the daemon's shutdown path.
func (rt *Runtime) exitAgent() error {
	if rt == nil || rt.Agent == nil {
		return nil
	}
	var failure error
	rt.agentExitOnce.Do(func() { failure = rt.Agent.Exit() })
	return failure
}

// currentState reports one runtime's lifecycle state.
func (rt *Runtime) currentState() runtimeState {
	rt.stateMu.Lock()
	defer rt.stateMu.Unlock()
	return rt.state
}

// setState records one runtime's lifecycle state.
func (rt *Runtime) setState(state runtimeState) {
	rt.stateMu.Lock()
	rt.state = state
	rt.stateMu.Unlock()
}

// supervisorConfig is what the supervisor needs to build session runtimes:
// the application config, the hub database, the default work directory, and
// the lifecycle limits. Zero values take the named defaults. ExecutorRunner
// overrides the daemon-side SSH runner used for remote executors (tests
// inject a fake); nil uses the real ssh command runner.
type supervisorConfig struct {
	Context         context.Context
	AppConfig       *config.Config
	DB              *db.DB
	Logger          *slog.Logger
	WorkDir         string
	DetachGrace     time.Duration
	MaxLiveRuntimes int
	ExecutorRunner  ssh.Runner

	// TitleSummarizeTimeout bounds one hub-side session title summarization
	// (summarizer.go); zero selects DefaultTitleSummarizeTimeout.
	TitleSummarizeTimeout time.Duration
}

// supervisor owns the hub's session runtimes: a registry keyed by
// ConversationSession.ID, the default runtime that carries the Phase 3
// single-session behavior, the attach-id index that resolves restore handoffs
// across runtimes, and the factory that builds a directory-bound agent per
// session. Every agent, projector, journal, coordinator, and restore handoff
// lives inside a runtime; the hub itself holds only transport state.
type supervisor struct {
	cfg supervisorConfig
	hub *Hub

	// titleSummarizer is the hub-side session title generator built from
	// cfg.AppConfig's default provider (nil when there is none); adopt hands
	// it to every runtime it takes in. See summarizer.go.
	titleSummarizer func(string) (string, error)

	mu             sync.Mutex
	buildMu        sync.Mutex
	runtimes       map[string]*Runtime
	ordered        []*Runtime
	adopted        []*Runtime
	primary        *Runtime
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
	return &supervisor{
		cfg:             cfg,
		titleSummarizer: titleSummarizerFor(cfg.AppConfig),
		runtimes:        make(map[string]*Runtime),
		attachRuntimes:  make(map[string]*Runtime),
		executors:       make(map[string]*executorEntry),
	}
}

// newSupervisedHub builds a hub whose supervisor owns the runtime registry
// and primes the default runtime from the configured work directory. This is
// the daemon path: the hub no longer pins one pre-built agent, the supervisor
// builds it through the same factory it uses for attached sessions.
func newSupervisedHub(cfg supervisorConfig) (*Hub, error) {
	return newSupervisor(cfg).newHub()
}

// newHub builds the hub for this supervisor. The default runtime is wired
// lazily: defaultRuntime() resolves it on the first agent-touching use and
// rebuilds it after a grace close. This is the daemon path: the hub no longer
// pins one pre-built agent, the supervisor builds it through the same factory
// it uses for attached sessions.
func (s *supervisor) newHub() (*Hub, error) {
	h := &Hub{
		sup:          s,
		conns:        make(map[*conn]struct{}),
		writeTimeout: DefaultConnectionWriteTimeout,
	}
	s.hub = h
	return h, nil
}

// openDefaultRuntime builds, adopts, and — when no default exists yet — pins
// the default runtime for the hub's configured work directory with the given
// attach parameters. They come from the request that triggers the
// construction: the first request wins for the runtime it built, and a
// post-grace rebuild re-applies the request that triggered the rebuild.
func (s *supervisor) openDefaultRuntime(params wire.AttachParams) (*Runtime, error) {
	a, err := s.newAgent(s.cfg.WorkDir, params)
	if err != nil {
		return nil, err
	}
	runtime, err := newRuntimeForAgent(a, s.cfg.DB, s.cfg.WorkDir)
	if err != nil {
		_ = a.Exit()
		return nil, err
	}
	// The default runtime is a factory-built runtime like every other one:
	// detach grace closes it, and defaultRuntime() re-resolves a fresh build
	// afterwards.
	runtime.factoryBuilt = true
	if err := s.adopt(runtime); err != nil {
		_ = a.Exit()
		return nil, err
	}
	s.mu.Lock()
	if s.primary == nil {
		s.primary = runtime
	}
	winner := s.primary
	s.mu.Unlock()
	if winner != runtime {
		// A concurrent resolution pinned a live default while this one was
		// building: first-wins, and the duplicate closes before it ever
		// leased a session.
		s.closeRuntimeNow(runtime)
		return winner, nil
	}
	return runtime, nil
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
	// Opening a new session runtime resolves the hub's default runtime first:
	// a configured hub always has one, and it counts against the
	// MaxLiveRuntimes cap like every other session.
	s.defaultRuntime()
	if err := s.checkCapacity(); err != nil {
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
	// A factory-built runtime is a session runtime the supervisor may close on
	// its own through detach grace; the hub's default runtime is not.
	runtime.factoryBuilt = true
	if err := s.adopt(runtime); err != nil {
		_ = a.Exit()
		return nil, err
	}
	// The runtime belongs to the row it was opened for from the start, even
	// before its own coordinator exists.
	s.indexRuntime(runtime, row.ID)
	return runtime, nil
}

// checkCapacity reports ErrMaxSessionsReached when the hub already holds the
// cap. Every registered runtime — live or detached — counts, because each one
// holds a running agent.
func (s *supervisor) checkCapacity() error {
	s.mu.Lock()
	count := len(s.ordered)
	maximum := s.cfg.MaxLiveRuntimes
	s.mu.Unlock()
	if count >= maximum {
		return fmt.Errorf("%w (%d sessions)", ErrMaxSessionsReached, maximum)
	}
	return nil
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
		Context:   s.cfg.Context,
		ActorType: agent.ActorTypeAgent,
		AppConfig: s.cfg.AppConfig,
		Logger:    s.cfg.Logger,
		Skills:    skills,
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
	// Supervisor-built agents carry the hub-routed foreign resume capability:
	// a /sessions resume on a foreign-directory row becomes the attach_foreign
	// hand-off instead of the flat rejection (pkg/agent commands_runtime.go).
	options = append(options, agent.WithForeignResumeAttach())
	if directory != "" {
		options = append(options, agent.WithExecutor(executor.NewLocalExecutor(directory)))
	}
	a := agent.NewAgent(options...)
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

// newRuntimeForAgent wraps a built agent in a runtime, binding persistence to
// the database and canonical directory when both are present.
func newRuntimeForAgent(a *agent.Agent, database *db.DB, directory string) (*Runtime, error) {
	if database == nil || directory == "" {
		return NewRuntime(a), nil
	}
	return NewRuntimeWithPersistence(a, database, directory)
}

// discoverSkills lists the skill roots for one session directory: the hub-wide
// absolute roots plus that directory's own skills dir. A session's own skills
// are directory-scoped by construction, and candidate paths are existence-
// filtered first so a session without a skills dir is not a listing failure.
func (s *supervisor) discoverSkills(directory string) (tool.SkillInfos, error) {
	candidates := []string{
		os.ExpandEnv("$HOME/.agents/skills"),
		os.ExpandEnv("$HOME/.config/golemmus/skills"),
	}
	if directory != "" {
		candidates = append(candidates, filepath.Join(directory, "skills"))
	}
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

// database reports the hub's data-plane database: the supervisor's configured
// one, or the default runtime's binding for a hub adopted from a single
// persistence-bound runtime.
func (s *supervisor) database() *db.DB {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.DB != nil {
		return s.cfg.DB
	}
	if s.primary != nil {
		return s.primary.Database
	}
	return nil
}

// listSessions tags stored conversation rows with the state of the runtime the
// supervisor holds for them: a row nobody is driving reports closed.
func (s *supervisor) listSessions(rows []db.ConversationSession) []wire.SessionRuntimeInfo {
	infos := make([]wire.SessionRuntimeInfo, 0, len(rows))
	for _, row := range rows {
		info := wire.SessionRuntimeInfo{
			SessionSummary: sessionSummaryOf(row),
			State:          string(RuntimeStateClosed),
		}
		if runtime := s.runtimeFor(row.ID); runtime != nil {
			info.Live = true
			info.State = string(runtime.currentState())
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
	s.adopted = append(s.adopted, runtime)
	runtime.hub = s.hub
	runtime.titleSummarizer = s.titleSummarizer
	runtime.titleSummarizeTimeout = s.cfg.TitleSummarizeTimeout
	runtime.setState(RuntimeStateLive)
	s.mu.Unlock()

	events, unsubscribe := runtime.Agent.Subscribe()
	runtime.recorderCancel = unsubscribe
	go runtime.record(events)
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

// defaultRuntime reports the hub's default runtime: while a live default
// exists it is that same instance — a connection joining a live default
// runtime never replaces its agent configuration. With no live default and a
// supervisor configured to build one (a daemon with a database and a work
// directory) it resolves to a freshly built runtime, constructed with the
// attach parameters of the request that triggered the resolution: startup is
// lazy, and after a grace close the next resolution rebuilds from the hub
// configuration.
func (s *supervisor) defaultRuntime(params ...wire.AttachParams) *Runtime {
	for {
		s.mu.Lock()
		if s.primary != nil {
			if s.primary.currentState() != RuntimeStateClosed {
				runtime := s.primary
				s.mu.Unlock()
				return runtime
			}
			s.primary = nil
		}
		buildable := !s.closed && s.cfg.DB != nil && s.cfg.WorkDir != ""
		s.mu.Unlock()
		if !buildable {
			return nil
		}
		// One construction of the default at a time: the winner is re-checked
		// under buildMu so concurrent resolvers share a single runtime.
		s.buildMu.Lock()
		if runtime := s.peekDefaultRuntime(); runtime != nil && runtime.currentState() != RuntimeStateClosed {
			s.buildMu.Unlock()
			return runtime
		}
		attach := wire.AttachParams{}
		if len(params) > 0 {
			attach = params[0]
		}
		runtime, err := s.openDefaultRuntime(attach)
		s.buildMu.Unlock()
		if err != nil {
			s.cfg.Logger.Error("hub default runtime construction failed", "error", err)
			return nil
		}
		return runtime
	}
}

// peekDefaultRuntime reports the current default runtime without triggering a
// lazy build: the attach-counting, notification, and connection-release paths
// test against the default without constructing one.
func (s *supervisor) peekDefaultRuntime() *Runtime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.primary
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
// coordinator, its pending handoffs rejected, its recorder detached. It
// returns the joined persistence outcome.
func (s *supervisor) closeRuntimes() error {
	s.mu.Lock()
	s.closed = true
	runtimes := append([]*Runtime(nil), s.ordered...)
	s.ordered = nil
	s.runtimes = make(map[string]*Runtime)
	s.attachRuntimes = make(map[string]*Runtime)
	s.mu.Unlock()
	var failure error
	for _, runtime := range runtimes {
		failure = errors.Join(failure, runtime.close())
	}
	// Executor connections are hub-global: the registry only closes after
	// every runtime has done its final save (daemon-shutdown close).
	s.closeExecutors()
	return failure
}

// exitRuntimes cascades Agent.Exit() into every runtime the supervisor ever
// adopted, which terminates that agent's whole subagent tree. Runtimes the hub
// closed on its own already exited their agents, and exitAgent is
// once-guarded, so this is the daemon's final cascade, not a second shutdown.
func (s *supervisor) exitRuntimes() error {
	s.mu.Lock()
	adopted := append([]*Runtime(nil), s.adopted...)
	s.mu.Unlock()
	var failure error
	for _, runtime := range adopted {
		failure = errors.Join(failure, runtime.exitAgent())
	}
	return failure
}

// attachSession resolves one sessions_attach call. A session the supervisor
// already runs is claimed for the connection: its pending detach grace is
// cancelled and it returns to live (a restoring runtime keeps its state and
// answers with a fresh cold-attach handshake). A stored closed row gets a new
// directory-bound runtime in restoring. A session another connection already
// controls reports busy: the hub never takes a session away from the client
// driving it. The booleans are (cold attach, busy).
func (s *supervisor) attachSession(sessionID string, params wire.AttachParams, c *conn) (*Runtime, bool, bool, error) {
	if s.isClosed() {
		return nil, false, false, errors.New("hub supervisor is closed")
	}
	s.mu.Lock()
	runtime := s.runtimes[sessionID]
	if runtime != nil {
		claimed := runtime.controller != nil && runtime.controller != c
		s.mu.Unlock()
		if claimed || s.attachedControllers(runtime, c) > 0 {
			// Some other connection is driving this session — as an explicit
			// attach claim or as its implicit (Phase 3) controller.
			return runtime, false, true, nil
		}
		s.mu.Lock()
		if runtime.controller != nil && runtime.controller != c {
			s.mu.Unlock()
			return runtime, false, true, nil
		}
		runtime.controller = c
		if runtime.graceTimer != nil {
			runtime.graceTimer.Stop()
			runtime.graceTimer = nil
		}
		cold := runtime.currentState() == RuntimeStateRestoring
		if !cold {
			runtime.setState(RuntimeStateLive)
		}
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
	// A cold attach resolves the hub's default runtime first: a configured
	// hub always has one, and it counts against the MaxLiveRuntimes cap like
	// every other session.
	s.defaultRuntime()
	if err := s.checkCapacity(); err != nil {
		return nil, false, false, err
	}
	runtime, err := s.newRuntime(row, params)
	if err != nil {
		return nil, false, false, err
	}
	s.mu.Lock()
	if registered := s.runtimes[sessionID]; registered != nil && registered != runtime {
		// A concurrent attach to the same row won the registry: this runtime
		// never leased anything, so it closes clean and the caller reports
		// the winner's session as busy.
		s.mu.Unlock()
		s.closeRuntimeNow(runtime)
		return registered, false, true, nil
	}
	if runtime.controller != nil && runtime.controller != c {
		s.mu.Unlock()
		return runtime, false, true, nil
	}
	runtime.controller = c
	runtime.setState(RuntimeStateRestoring)
	s.mu.Unlock()
	return runtime, true, false, nil
}

// viewSession resolves one sessions_view call: any registered runtime can be
// watched, including a restoring one — a viewer streams the baseline events
// that follow its commit.
func (s *supervisor) viewSession(sessionID string) (*Runtime, bool) {
	runtime := s.runtimeFor(sessionID)
	if runtime == nil || runtime.currentState() == RuntimeStateClosed {
		return nil, false
	}
	return runtime, true
}

// runtimeForSubscribe resolves the runtime an events_subscribe {session_id}
// re-points its connection at.
func (s *supervisor) runtimeForSubscribe(sessionID string) (*Runtime, bool) {
	return s.viewSession(sessionID)
}

// releaseClaim ends c's explicit controller claim on one runtime and puts that
// runtime under the detach grace. It returns true when the runtime detached.
func (s *supervisor) releaseClaim(runtime *Runtime, c *conn) bool {
	s.mu.Lock()
	if runtime == nil || runtime.controller != c {
		s.mu.Unlock()
		return false
	}
	runtime.controller = nil
	s.mu.Unlock()
	return s.armGrace(runtime)
}

// detachConnection ends one connection's control of a runtime through
// sessions_detach: the recorded controller — explicit claim or implicit
// Phase 3 controller — releases it into the detach grace; a viewer's detach
// changes nothing about the runtime, only that connection's role.
func (s *supervisor) detachConnection(c *conn, runtime *Runtime, role sessionRole) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	s.mu.Lock()
	if runtime.controller == c {
		runtime.controller = nil
		s.mu.Unlock()
		return s.armGrace(runtime)
	}
	if role == roleViewer || (role == roleController && runtime.controller != nil) {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	return s.armGrace(runtime)
}

// connClosed reports a connection leaving the runtime it was attached to. An
// explicit claim is released into the detach grace; an unclaimed runtime only
// detaches once no connection remains attached to it, which is the shared-hub
// case where the last client closed its transport. A departing viewer is the
// same detach: if it was the last connection on an uncontrolled runtime whose
// grace already expired (expireGrace skipped closing while it was attached),
// the grace is re-armed so the runtime closes and frees its slot; a grace
// still pending is left to fire once. It returns true when the runtime
// detached.
func (s *supervisor) connClosed(c *conn, runtime *Runtime, role sessionRole) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	s.mu.Lock()
	if runtime.controller == c {
		runtime.controller = nil
		s.mu.Unlock()
		return s.armGrace(runtime)
	}
	claimed := runtime.controller != nil
	pending := runtime.graceTimer != nil
	s.mu.Unlock()
	if claimed {
		return false
	}
	if s.attachedConnCount(runtime) > 0 {
		return false
	}
	if role == roleViewer && pending {
		// The grace armed at the controller's departure is still running; it
		// will find no attached connections when it fires. No second timer.
		return false
	}
	return s.armGrace(runtime)
}

// armGrace moves one runtime to detached and schedules its grace-expiry
// close. Every runtime is grace-closed (Phase 5 F3 uniform grace) — including
// the hub's default runtime, which defaultRuntime() then rebuilds on its next
// resolution.
func (s *supervisor) armGrace(runtime *Runtime) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	runtime.setState(RuntimeStateDetached)
	s.mu.Lock()
	if runtime.graceTimer != nil {
		runtime.graceTimer.Stop()
	}
	runtime.graceTimer = time.AfterFunc(s.cfg.DetachGrace, func() { s.expireGrace(runtime) })
	s.mu.Unlock()
	return true
}

// expireGrace closes one runtime whose detach grace ran out: its in-flight
// turn gets GraceTurnDrain to finish, then the agent is terminated and the
// runtime final-saves and releases its lease. A runtime someone is still
// connected to, or that was re-claimed in the meantime, is left alone; its
// timer is cleared, so a later departure of the last attached connection
// re-arms the grace instead of leaking the runtime.
func (s *supervisor) expireGrace(runtime *Runtime) {
	if s.isClosed() {
		return
	}
	s.mu.Lock()
	runtime.graceTimer = nil
	claimed := runtime.controller != nil
	s.mu.Unlock()
	if claimed {
		return
	}
	if s.attachedConnCount(runtime) > 0 {
		return
	}

	sessionID := runtime.SessionID()
	s.drainInFlightTurn(runtime)
	if runtime.Agent != nil {
		runtime.Agent.Terminate()
	}
	// Close first, then notify: a connection that reacts to the closed
	// session_state (resume, foreign attach) must find the row's final save
	// done and its lease released, never refused busy mid-close.
	s.closeRuntimeNow(runtime)
	s.notifySessionState(runtime, sessionID, "", string(RuntimeStateClosed))
}

// drainInFlightTurn waits out the runtime's in-flight main turn, bounded by
// GraceTurnDrain: grace expiry terminates-with-save rather than truncating a
// reply the client may re-attach to read.
func (s *supervisor) drainInFlightTurn(runtime *Runtime) {
	deadline := time.Now().Add(GraceTurnDrain)
	for {
		runtime.turnMu.Lock()
		active := runtime.activeTurnID
		runtime.turnMu.Unlock()
		if active == "" {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// closeRuntimeNow shuts one runtime down and drops it from the registry:
// final save and lease release, then Agent.Exit() for its whole subagent
// tree, then the registry prune — so any observation of the runtime as gone
// implies its lease is already released.
func (s *supervisor) closeRuntimeNow(runtime *Runtime) {
	if runtime == nil {
		return
	}
	failure := runtime.close()
	failure = errors.Join(failure, runtime.exitAgent())
	if failure != nil && s.hub != nil {
		s.hub.recordPersistenceError(failure)
	}
	s.mu.Lock()
	if s.primary == runtime {
		// The default runtime closed: the next defaultRuntime() resolution
		// rebuilds a fresh one from the hub configuration.
		s.primary = nil
	}
	kept := s.ordered[:0]
	for _, registered := range s.ordered {
		if registered != runtime {
			kept = append(kept, registered)
		}
	}
	s.ordered = kept
	keptAdopted := s.adopted[:0]
	for _, registered := range s.adopted {
		if registered != runtime {
			keptAdopted = append(keptAdopted, registered)
		}
	}
	s.adopted = keptAdopted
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

// notifyRuntimeState reports a runtime's lifecycle state (and, when a role
// change caused it, the role) to every connection attached to that runtime.
func (s *supervisor) notifyRuntimeState(runtime *Runtime, sessionID, role, state string) {
	if runtime == nil {
		return
	}
	if sessionID == "" {
		sessionID = runtime.SessionID()
	}
	s.notifySessionState(runtime, sessionID, role, state)
}

// notifySessionState emits one session_state notification to the connections
// attached to one runtime. The session id is supplied by the caller: a closed
// runtime no longer has a coordinator to read it from.
func (s *supervisor) notifySessionState(runtime *Runtime, sessionID, role, state string) {
	if s.hub == nil || sessionID == "" {
		return
	}
	params := wire.SessionStateParams{SessionID: sessionID, Role: role, State: state}
	s.hub.connMu.Lock()
	defer s.hub.connMu.Unlock()
	for c := range s.hub.conns {
		if c.attachesTo(runtime) {
			c.notify(wire.NotifySessionState, params)
		}
	}
}

// isClosed reports whether the supervisor has been closed (hub shutdown).
func (s *supervisor) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// releaseIdleRuntime detaches one runtime when nobody holds its claim and no
// connection is left attached to it: the shape a controller leaves behind when
// it moves on to another session.
func (s *supervisor) releaseIdleRuntime(runtime *Runtime) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	s.mu.Lock()
	claimed := runtime.controller != nil
	s.mu.Unlock()
	if claimed {
		return false
	}
	if s.attachedConnCount(runtime) > 0 {
		return false
	}
	return s.armGrace(runtime)
}

// clearClaim drops a connection's claim on one runtime without arming grace:
// the runtime itself is being closed.
func (s *supervisor) clearClaim(runtime *Runtime, c *conn) {
	s.mu.Lock()
	if runtime != nil && runtime.controller == c {
		runtime.controller = nil
	}
	s.mu.Unlock()
}

// finishRestore returns a cold-attach runtime to live once its restore handoff
// commits: the restoring state exists only to hold the pending handoff.
func (s *supervisor) finishRestore(runtime *Runtime, c *conn) {
	if runtime == nil {
		return
	}
	s.mu.Lock()
	if runtime.controller == c && runtime.currentState() == RuntimeStateRestoring {
		runtime.setState(RuntimeStateLive)
	}
	s.mu.Unlock()
	s.notifyRuntimeState(runtime, "", RoleWireController, string(runtime.currentState()))
}

// attachedControllers counts the connections other than except that are
// attached to one runtime with a controller role — an explicit attach claim or
// the implicit Phase 3 controller. A session somebody is driving is never
// taken over by a new attach.
func (s *supervisor) attachedControllers(runtime *Runtime, except *conn) int {
	if s.hub == nil || runtime == nil {
		return 0
	}
	s.hub.connMu.Lock()
	defer s.hub.connMu.Unlock()
	count := 0
	for other := range s.hub.conns {
		if other == except {
			continue
		}
		if other.attachesTo(runtime) && other.currentRole().isController() {
			count++
		}
	}
	return count
}
