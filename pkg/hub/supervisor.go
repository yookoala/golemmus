package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/tool"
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
	roleController sessionRole = RoleWireController
	roleViewer     sessionRole = RoleWireViewer
)

// supervisorConfig is what the supervisor needs to build session runtimes:
// the application config, the hub database, the default work directory, and
// the lifecycle limits. Zero values take the named defaults.
type supervisorConfig struct {
	Context         context.Context
	AppConfig       *config.Config
	DB              *db.DB
	Logger          *slog.Logger
	WorkDir         string
	DetachGrace     time.Duration
	MaxLiveRuntimes int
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

	mu             sync.Mutex
	runtimes       map[string]*Runtime
	ordered        []*Runtime
	primary        *Runtime
	attachRuntimes map[string]*Runtime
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
	return &supervisor{
		cfg:            cfg,
		runtimes:       make(map[string]*Runtime),
		attachRuntimes: make(map[string]*Runtime),
	}
}

// newSupervisedHub builds a hub whose supervisor owns the runtime registry
// and primes the default runtime from the configured work directory. This is
// the daemon path: the hub no longer pins one pre-built agent, the supervisor
// builds it through the same factory it uses for attached sessions.
func newSupervisedHub(cfg supervisorConfig) (*Hub, error) {
	return newSupervisor(cfg).newHub()
}

// newHub builds the hub for this supervisor and adopts its default runtime.
func (s *supervisor) newHub() (*Hub, error) {
	h := &Hub{
		sup:          s,
		conns:        make(map[*conn]struct{}),
		writeTimeout: DefaultConnectionWriteTimeout,
	}
	s.hub = h
	runtime, err := s.openDefaultRuntime()
	if err != nil {
		return nil, err
	}
	h.Runtime, h.rt = runtime, runtime
	return h, nil
}

// openDefaultRuntime builds and adopts the default runtime for the hub's
// configured work directory.
func (s *supervisor) openDefaultRuntime() (*Runtime, error) {
	a, err := s.newAgent(s.cfg.WorkDir)
	if err != nil {
		return nil, err
	}
	runtime, err := newRuntimeForAgent(a, s.cfg.DB, s.cfg.WorkDir)
	if err != nil {
		_ = a.Exit()
		return nil, err
	}
	if err := s.adopt(runtime); err != nil {
		_ = a.Exit()
		return nil, err
	}
	return runtime, nil
}

// newRuntimeForAgent wraps a built agent in a runtime, binding persistence to
// the database and canonical directory when both are present.
func newRuntimeForAgent(a *agent.Agent, database *db.DB, directory string) (*Runtime, error) {
	if database == nil || directory == "" {
		return NewRuntime(a), nil
	}
	return NewRuntimeWithPersistence(a, database, directory)
}

// newAgent constructs one session agent through the same options list the
// Phase 3 daemon used for its pinned agent, bound to the session directory:
// WithSessionDirectory gives the agent a directory-matched session manager, so
// every pkg/session directory guard stays true by construction.
func (s *supervisor) newAgent(directory string) (*agent.Agent, error) {
	skills, err := s.discoverSkills()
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
	if s.cfg.DB != nil {
		cfg.DB = s.cfg.DB
	}
	if directory != "" {
		cfg.SessionDirectory = directory
	}
	a := agent.NewAgent(agent.OptionsFromConfig(cfg)...)
	go a.Run()
	return a, nil
}

// discoverSkills lists the hub-wide skill roots, matching the Phase 3 daemon's
// discovery exactly.
func (s *supervisor) discoverSkills() (tool.SkillInfos, error) {
	skills, err := tool.DiscoverSkills(
		os.ExpandEnv("$HOME/.agents/skills"),
		os.ExpandEnv("$HOME/.config/golemmus/skills"),
		"skills",
	)
	if err != nil {
		return nil, fmt.Errorf("error listing skills: %w", err)
	}
	return skills, nil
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
	if s.primary == nil {
		s.primary = runtime
	}
	s.ordered = append(s.ordered, runtime)
	runtime.hub = s.hub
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

// defaultRuntime returns the hub's default runtime: the runtime the Phase 3
// hub behavior runs on for connections that attached no session explicitly.
func (s *supervisor) defaultRuntime() *Runtime {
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
	return failure
}

// exitRuntimes cascades Agent.Exit() into every runtime's agent, which
// terminates that agent's whole subagent tree.
func (s *supervisor) exitRuntimes() error {
	var failure error
	for _, runtime := range s.runtimesList() {
		if runtime.Agent == nil {
			continue
		}
		failure = errors.Join(failure, runtime.Agent.Exit())
	}
	return failure
}
