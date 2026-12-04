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
	"github.com/yookoala/golemmus/pkg/executor/podman"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/provider"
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
// exactly once, whether the runtime was grace-closed or closed with the hub.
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

// markClosing marks the runtime as shutting down before its final save so no
// concurrent attach, view, or grace transition can re-claim or re-arm it.
func (rt *Runtime) markClosing() {
	rt.stateMu.Lock()
	rt.closing = true
	rt.stateMu.Unlock()
}

// isClosing reports whether the runtime has begun closing.
func (rt *Runtime) isClosing() bool {
	rt.stateMu.Lock()
	defer rt.stateMu.Unlock()
	return rt.closing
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
	PodmanRunner    podman.Runner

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
	return &supervisor{
		cfg:            cfg,
		titleRoute:     titleRoute,
		titleModel:     titleModel,
		runtimes:       make(map[string]*Runtime),
		attachRuntimes: make(map[string]*Runtime),
		executors:      make(map[string]*executorEntry),
	}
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
	s.hub = h
	return h, nil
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
	canonical, err := db.CanonicalDirectory(directory)
	if err != nil {
		return nil, wire.SessionSummary{}, fmt.Errorf("resolve session directory: %w", err)
	}
	if err := s.checkCapacity(); err != nil {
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
	runtime.controller = c
	runtime.setState(RuntimeStateLive)
	s.mu.Unlock()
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
	if directory != "" {
		options = append(options, agent.WithExecutor(executor.NewLocalExecutor(directory)))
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

// database reports the hub's data-plane database.
func (s *supervisor) database() *db.DB {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.DB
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
	runtime.hub = s.hub
	runtime.titleRoute = s.titleRoute
	runtime.titleModel = s.titleModel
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
// already runs is claimed for the connection: its pending detach grace is
// cancelled and it returns to live (a restoring runtime keeps its state and
// answers with a fresh cold-attach handshake). A stored closed row gets a new
// directory-bound runtime in restoring. A session another connection already
// controls (or that is mid-close) reports busy: the hub never takes a session
// away from the client driving it or re-claims a closing runtime. The booleans
// are (cold attach, busy).
func (s *supervisor) attachSession(sessionID string, params wire.AttachParams, c *conn) (*Runtime, bool, bool, error) {
	if s.isClosed() {
		return nil, false, false, errors.New("hub supervisor is closed")
	}
	s.mu.Lock()
	runtime := s.runtimes[sessionID]
	if runtime != nil {
		if runtime.isClosing() || runtime.currentState() == RuntimeStateClosed {
			s.mu.Unlock()
			return runtime, false, true, nil
		}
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
	if err := s.checkCapacity(); err != nil {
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

// viewSession resolves one sessions_view call: any registered runtime that is
// not closing or closed can be watched, including a restoring one — a viewer
// streams the baseline events that follow its commit.
func (s *supervisor) viewSession(sessionID string) (*Runtime, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runtime := s.runtimes[sessionID]
	if runtime == nil || runtime.isClosing() || runtime.currentState() == RuntimeStateClosed {
		return nil, false
	}
	return runtime, true
}

// runtimeForSubscribe resolves the runtime an events_subscribe {session_id}
// re-points its connection at.
func (s *supervisor) runtimeForSubscribe(sessionID string) (*Runtime, bool) {
	return s.viewSession(sessionID)
}

// releaseClaim ends c's controller claim on one runtime and puts that runtime
// under the detach grace. It returns true when the runtime detached.
func (s *supervisor) releaseClaim(runtime *Runtime, c *conn) bool {
	s.mu.Lock()
	if runtime == nil || runtime.controller != c {
		s.mu.Unlock()
		return false
	}
	runtime.controller = nil
	if runtime.isClosing() {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	return s.armGrace(runtime)
}

// detachConnection ends one connection's control of a runtime through
// sessions_detach: the recorded controller releases it into the detach grace;
// a viewer's detach changes nothing about the runtime, only that connection's
// role.
func (s *supervisor) detachConnection(c *conn, runtime *Runtime, role sessionRole) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	s.mu.Lock()
	if runtime.isClosing() {
		s.mu.Unlock()
		return false
	}
	if runtime.controller == c {
		runtime.controller = nil
		s.mu.Unlock()
		return s.armGrace(runtime)
	}
	s.mu.Unlock()
	return false
}

// connClosed reports a connection leaving the runtime it was attached to. A
// controller claim is released into the detach grace; a departing viewer on an
// uncontrolled runtime whose grace already expired (expireGrace skipped
// closing while it was attached) re-arms grace so the runtime closes and frees
// its slot; a grace still pending is left to fire once. It returns true when
// the runtime detached.
func (s *supervisor) connClosed(c *conn, runtime *Runtime, role sessionRole) bool {
	if runtime == nil || s.isClosed() {
		return false
	}
	s.mu.Lock()
	if runtime.isClosing() {
		s.mu.Unlock()
		return false
	}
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

// armGrace moves one runtime to detached and schedules its grace-expiry close.
func (s *supervisor) armGrace(runtime *Runtime) bool {
	if runtime == nil {
		return false
	}
	s.mu.Lock()
	if s.closed || runtime.isClosing() || runtime.currentState() == RuntimeStateClosed {
		s.mu.Unlock()
		return false
	}
	runtime.setState(RuntimeStateDetached)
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
	skip := runtime.controller != nil || runtime.isClosing()
	s.mu.Unlock()
	if skip {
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
	// Re-check under s.mu before committing to close: if a client reclaimed
	// the runtime while the turn drained, abort the close; otherwise mark
	// closing atomically under s.mu so no concurrent attach/view/grace call
	// can re-claim it during the final save.
	s.mu.Lock()
	if runtime.controller != nil || runtime.isClosing() {
		s.mu.Unlock()
		return
	}
	runtime.markClosing()
	s.mu.Unlock()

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
// mark closing, final save and lease release, then Agent.Exit() for its whole
// subagent tree, then the registry prune — so any observation of the runtime
// as gone implies its lease is already released.
func (s *supervisor) closeRuntimeNow(runtime *Runtime) {
	if runtime == nil {
		return
	}
	s.mu.Lock()
	runtime.markClosing()
	if runtime.graceTimer != nil {
		runtime.graceTimer.Stop()
		runtime.graceTimer = nil
	}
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
	if runtime.controller == c && runtime.currentState() == RuntimeStateRestoring && !runtime.isClosing() {
		runtime.setState(RuntimeStateLive)
	}
	s.mu.Unlock()
	s.notifyRuntimeState(runtime, "", RoleWireController, string(runtime.currentState()))
}
