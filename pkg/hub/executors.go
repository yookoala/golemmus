package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/wire"
)

// ExecutorRPCTimeout bounds one remote-executor connect or create RPC. The
// bootstrap may have to probe, cross-compile, and upload the executor binary,
// so the window is generous; the watchdog cancels the in-flight dial rather
// than racing the response, so a healthy stream never carries a deadline into
// the daemon reader loop.
const ExecutorRPCTimeout = 30 * time.Second

// Typed executor rejections clients branch on, in the same shape as
// session_busy: subagents_running refuses executor_switch while the target
// runtime has active subagents (agent.ErrSubagentsRunning on the wire), and
// viewer_readonly refuses it for a connection that is not the target's
// controller.
const (
	subagentsRunningReason = "subagents_running"
	viewerReadonlyReason   = "viewer_readonly"
	localDisabledReason    = "local_disabled"
)

// executorEntry is one live remote-executor connection in the hub-owned
// registry, keyed by the saved profile's ID — the same value the executor's
// Identity().ID carries and what executor_switch names. The registry is a
// hub-global resource (Phase 5 constraint: the TUI process never dials):
// runtimes borrow a connection through executor_switch, closing one runtime
// never closes a shared connection, and only the supervisor's shutdown closes
// the registry.
//
// remote is nil for a provisional entry — a connection dialed for browsing
// or awaiting the work-directory step — and set once a daemon session is
// attached (executors_connect with a stored credential) or created
// (executors_create). Entry fields are guarded by supervisor.mu.
type executorEntry struct {
	profileID  string
	identity   executor.Identity
	dialer     executor.StreamDialer
	client     *executor.RemoteClient
	remote     *executor.RemoteExecutor
	cancelDial context.CancelFunc
}

func (e *executorEntry) summary() wire.ExecutorSummary {
	return wire.ExecutorSummary{
		ID: e.identity.ID, Label: e.identity.Label, IsRemote: true,
		Host: e.identity.Host, User: e.identity.User, Nickname: e.identity.Nickname,
		OS: e.identity.OS, Arch: e.identity.Arch, WorkDir: e.identity.WorkDir,
		Ready: e.remote != nil,
	}
}

var (
	buildVersionMu       sync.RWMutex
	buildVersionOverride string
)

// SetBuildVersion records the version string stamped into golemmus-hub at
// build time so hubExecutorBuildVersion matches `golemmus-executor version`.
func SetBuildVersion(v string) {
	buildVersionMu.Lock()
	buildVersionOverride = strings.TrimSpace(v)
	buildVersionMu.Unlock()
}

// hubExecutorBuildVersion is the version stamp EnsureRemoteExecutor and
// EnsureHostExecutorBinary match against an installed executor binary.
func hubExecutorBuildVersion() string {
	buildVersionMu.RLock()
	override := buildVersionOverride
	buildVersionMu.RUnlock()
	if override != "" {
		return override
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// sshRunner reports the daemon-side SSH runner: the injected one (tests) or
// the real ssh command runner.
func (s *supervisor) sshRunner() ssh.Runner {
	if s.cfg.ExecutorRunner != nil {
		return s.cfg.ExecutorRunner
	}
	return ssh.NewExecRunner()
}

// dialExecutorProfile runs the full daemon-side connection for one profile:
// the ssh probe/bootstrap, the bridge dialer, and the RPC handshake with the
// remote executor daemon. The dialer stays on the entry so the remote
// executor can re-dial on its own after a dropped stream.
func (s *supervisor) dialExecutorProfile(ctx context.Context, profile db.RemoteExecutorProfile) (*executorEntry, error) {
	runner := s.sshRunner()
	target := ssh.Target{Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname}
	platform, err := ssh.EnsureRemoteExecutor(ctx, runner, target, hubExecutorBuildVersion(), nil)
	if err != nil {
		return nil, err
	}
	dialer := ssh.NewBridgeDialer(runner, target)
	client, ping, err := executor.ConnectRemote(ctx, dialer)
	if err != nil {
		return nil, fmt.Errorf("connect to remote executor daemon: %w", err)
	}
	if platform.OS != "" {
		ping.OS = platform.OS
	}
	if platform.Arch != "" {
		ping.Arch = platform.Arch
	}
	return &executorEntry{
		profileID: profile.ID,
		identity: executor.Identity{
			ID: profile.ID, Label: profile.Label(), IsRemote: true,
			Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname,
			OS: ping.OS, Arch: ping.Arch,
		},
		dialer: dialer,
		client: client,
	}, nil
}

// connectExecutor dials one profile under the ExecutorRPCTimeout watchdog and
// registers the entry, deduping by profile identity: a reconnect closes the
// previous connection instead of stacking a second daemon stream.
func (s *supervisor) connectExecutor(profile db.RemoteExecutorProfile) (*executorEntry, error) {
	dialCtx, cancel := context.WithCancel(s.cfg.Context)
	type dialOutcome struct {
		entry *executorEntry
		err   error
	}
	done := make(chan dialOutcome, 1)
	go func() {
		entry, err := s.dialExecutorProfile(dialCtx, profile)
		done <- dialOutcome{entry: entry, err: err}
	}()
	watchdog := time.AfterFunc(ExecutorRPCTimeout, cancel)
	outcome := <-done
	watchdog.Stop()
	if outcome.err != nil || outcome.entry == nil {
		cancel()
		if outcome.err == nil {
			outcome.err = errors.New("remote executor dial produced no connection")
		}
		return nil, outcome.err
	}
	outcome.entry.cancelDial = cancel
	s.registerExecutor(outcome.entry)
	return outcome.entry, nil
}

// registerExecutor stores one entry under its profile id, closing whatever
// connection previously held that identity. An ad-hoc setup dial has no
// profile row yet (empty id): it stays unregistered until rekeyExecutor keys
// it under the freshly saved profile.
func (s *supervisor) registerExecutor(entry *executorEntry) {
	if entry.profileID == "" {
		return
	}
	s.mu.Lock()
	previous := s.executors[entry.profileID]
	s.executors[entry.profileID] = entry
	s.mu.Unlock()
	if previous != nil && previous != entry {
		closeExecutorEntry(previous)
	}
}

// rekeyExecutor re-keys one entry after a fresh profile row is saved: an
// ad-hoc setup dial (no profile id yet) becomes the saved profile's registry
// entry, and the executor identity follows the saved row.
func (s *supervisor) rekeyExecutor(entry *executorEntry, profile db.RemoteExecutorProfile) {
	s.mu.Lock()
	if entry.profileID != "" && entry.profileID != profile.ID {
		delete(s.executors, entry.profileID)
	}
	entry.profileID = profile.ID
	entry.identity.ID = profile.ID
	entry.identity.Label = profile.Label()
	entry.identity.Host = profile.Host
	entry.identity.User = profile.User
	entry.identity.KeyFile = profile.KeyFile
	entry.identity.Nickname = profile.Nickname
	s.executors[profile.ID] = entry
	s.mu.Unlock()
}

// bindExecutorSession attaches the daemon session to the entry, building the
// executor agents switch to. Replacing an existing remote shares the live
// client: the outgoing remote is dropped, not closed, so the shared stream
// survives.
func (s *supervisor) bindExecutorSession(entry *executorEntry, summary executor.SessionSummary, password string) {
	s.mu.Lock()
	identity := entry.identity
	if summary.WorkDir != "" {
		identity.WorkDir = summary.WorkDir
	}
	entry.identity = identity
	entry.remote = executor.NewRemoteExecutor(identity, summary, password, entry.dialer, entry.client)
	s.mu.Unlock()
}

// executorEntryFor reports the registry entry for one profile id.
func (s *supervisor) executorEntryFor(profileID string) *executorEntry {
	if profileID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executors[profileID]
}

// executorSummaries lists the registry as wire DTOs, ordered by identity for
// a stable listing.
func (s *supervisor) executorSummaries() []wire.ExecutorSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	summaries := make([]wire.ExecutorSummary, 0, len(s.executors))
	for _, entry := range s.executors {
		summaries = append(summaries, entry.summary())
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].ID < summaries[j].ID })
	return summaries
}

// closeExecutorProfile closes and drops one registry entry.
func (s *supervisor) closeExecutorProfile(profileID string) {
	s.mu.Lock()
	entry := s.executors[profileID]
	delete(s.executors, profileID)
	s.mu.Unlock()
	closeExecutorEntry(entry)
}

// closeExecutors closes every registry connection. It runs from
// closeRuntimes — after every runtime's final save — because the daemon is
// the only owner of these streams (daemon-shutdown close).
func (s *supervisor) closeExecutors() {
	s.mu.Lock()
	entries := make([]*executorEntry, 0, len(s.executors))
	for _, entry := range s.executors {
		entries = append(entries, entry)
	}
	s.executors = make(map[string]*executorEntry)
	s.mu.Unlock()
	for _, entry := range entries {
		closeExecutorEntry(entry)
	}
}

func closeExecutorEntry(entry *executorEntry) {
	if entry == nil {
		return
	}
	if entry.remote != nil {
		_ = entry.remote.Close()
	}
	if entry.client != nil {
		_ = entry.client.Close()
	}
	if entry.cancelDial != nil {
		entry.cancelDial()
	}
}

// controllerIs reports whether one connection holds a runtime's explicit
// controller claim.
func (s *supervisor) controllerIs(runtime *Runtime, c *conn) bool {
	if runtime == nil || c == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return runtime.isController(c)
}

// Executor credentials: executors_connect and executors_create key their
// credentials by the target runtime's conversation row id, so cascade cleanup
// and cross-rebuild credential reuse keep working.

func (rt *Runtime) logExecutorCredential(action, profileID string, err error) {
	if err == nil || rt.hub == nil || rt.hub.sup == nil {
		return
	}
	rt.hub.sup.cfg.Logger.Warn("hub executor credential "+action+" failed",
		"error", err, "executor_profile_id", profileID)
}

// lookupExecutorCredential reports the stored remote-session credential
// pairing this runtime with one executor profile.
func (rt *Runtime) lookupExecutorCredential(profileID string) *db.ExecutorSessionCredential {
	if profileID == "" || rt.Database == nil {
		return nil
	}
	id := rt.SessionID()
	if id == "" {
		return nil
	}
	credential, err := rt.Database.GetExecutorSessionCredential(id, profileID)
	if err != nil {
		rt.logExecutorCredential("lookup", profileID, err)
		return nil
	}
	return credential
}

// storeExecutorCredential persists one credential under this runtime's row id.
func (rt *Runtime) storeExecutorCredential(credential db.ExecutorSessionCredential) {
	if credential.ExecutorProfileID == "" || rt.Database == nil {
		return
	}
	id := rt.SessionID()
	if id == "" {
		return
	}
	credential.LocalSessionKey = id
	rt.logExecutorCredential("save", credential.ExecutorProfileID, rt.Database.SaveExecutorSessionCredential(credential))
}

// deleteExecutorCredential drops this runtime's credential for one profile.
func (rt *Runtime) deleteExecutorCredential(profileID string) {
	if profileID == "" || rt.Database == nil {
		return
	}
	if id := rt.SessionID(); id != "" {
		rt.logExecutorCredential("delete", profileID, rt.Database.DeleteExecutorSessionCredential(id, profileID))
	}
}

// executorTargetRuntime resolves the runtime an executor RPC operates on: an
// explicit session id must name a live registered runtime, and an empty one
// follows the connection's attached runtime.
func (h *Hub) executorTargetRuntime(c *conn, sessionID string) (*Runtime, string) {
	if sessionID != "" {
		runtime := h.sup.runtimeFor(sessionID)
		if runtime == nil || runtime.isClosing() || runtime.isClosed() {
			return nil, fmt.Sprintf("unknown session %q", sessionID)
		}
		return runtime, ""
	}
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "no attached session"
	}
	return runtime, ""
}

// connControlsRuntime reports whether a connection holds the controller role
// on one runtime.
func (h *Hub) connControlsRuntime(c *conn, runtime *Runtime) bool {
	if runtime == nil || c == nil {
		return false
	}
	c.runtimeMu.Lock()
	attached, role := c.runtime, c.role
	c.runtimeMu.Unlock()
	if attached == runtime && role.isController() {
		return true
	}
	return h.sup.controllerIs(runtime, c)
}

// handleExecutorsList reports the hub's executor overview: connected
// registry entries, saved profiles, Light Sandbox profiles, the attached
// session's saved Light Sandbox state (if any), and a summary of the
// daemon-side SSH config hosts.
func (h *Hub) handleExecutorsList(c *conn, request wire.Request) (any, string) {
	result := wire.ExecutorsListResult{
		AllowLocal:      h.sup.allowLocalExecutor(),
		Executors:       h.sup.executorSummaries(),
		SandboxProfiles: []wire.SandboxProfileInfo{sandboxProfileToDTO(h.sup.defaultLightSandboxProfile())},
	}
	if database := h.sup.database(); database != nil {
		profiles, err := database.ListRemoteExecutorProfiles()
		if err != nil {
			return nil, fmt.Sprintf("executors_list: %v", err)
		}
		for _, profile := range profiles {
			result.Profiles = append(result.Profiles, wire.ExecutorProfileInfo{
				ID: profile.ID, Label: profile.Label(), Host: profile.Host, User: profile.User,
				KeyFile: profile.KeyFile, Nickname: profile.Nickname, LastWorkDir: profile.LastWorkDir,
			})
		}
		sandboxProfiles, err := database.ListLightSandboxProfiles()
		if err != nil {
			return nil, fmt.Sprintf("executors_list: %v", err)
		}
		for _, profile := range sandboxProfiles {
			if profile.ID == DefaultLightSandboxProfileID {
				continue
			}
			result.SandboxProfiles = append(result.SandboxProfiles, sandboxProfileToDTO(profile))
		}
		if c != nil {
			if runtime := c.attachedRuntime(); runtime != nil {
				if sessionID := runtime.SessionID(); sessionID != "" {
					if state, err := database.GetLightSandboxSessionState(sessionID); err == nil && state != nil {
						info := sandboxSessionStateToDTO(*state)
						result.SessionSandbox = &info
					}
				}
			}
		}
	}
	if entries, err := ssh.LoadUserConfig(); err == nil {
		result.Hints = executorHostHints(entries)
	}
	return result, ""
}

// handleExecutorsConnect dials one saved profile and, when this target
// session already has a remote-session credential for it, attaches that
// daemon session so the executor becomes switch-ready. Without a credential
// (or with a stale one) the connection stays registered provisional and the
// result asks the client for the work-directory step.
func (h *Hub) handleExecutorsConnect(c *conn, request wire.Request) (any, string) {
	var params wire.ExecutorsConnectParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.ProfileID == "" {
		return nil, "executors_connect: profile_id is required"
	}
	database := h.sup.database()
	if database == nil {
		return nil, "executors_connect: the hub has no database"
	}
	profile, err := database.GetRemoteExecutorProfile(params.ProfileID)
	if err != nil {
		return nil, fmt.Sprintf("executors_connect: unknown profile %q", params.ProfileID)
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, "executors_connect: " + reason
	}
	entry, err := h.sup.connectExecutor(profile)
	if err != nil {
		return nil, fmt.Sprintf("executors_connect: %v", err)
	}
	if credential := runtime.lookupExecutorCredential(profile.ID); credential != nil {
		callCtx, cancel := context.WithTimeout(supervisorBaseContext(h), ExecutorRPCTimeout)
		summary, attachErr := entry.client.AttachSession(callCtx, credential.RemoteSessionID, credential.AgentID, credential.Password)
		cancel()
		if attachErr != nil {
			// A stale credential (the remote session is gone): drop it and
			// fall back to the work-directory step, like the TUI flow.
			runtime.deleteExecutorCredential(profile.ID)
			return wire.ExecutorsOpResult{Executor: entry.summary(), NeedsWorkDir: true}, ""
		}
		h.sup.bindExecutorSession(entry, summary, credential.Password)
		return wire.ExecutorsOpResult{Executor: entry.summary()}, ""
	}
	return wire.ExecutorsOpResult{Executor: entry.summary(), NeedsWorkDir: true}, ""
}

// handleExecutorsCreate runs the setup step hub-side: dial (or reuse) the
// profile's connection, create the remote work directory when asked, create a
// remote daemon session with a generated password, save the profile, and key
// the credential under the target runtime — persisting it when a row exists
// and holding it pending on the runtime when it does not.
func (h *Hub) handleExecutorsCreate(c *conn, request wire.Request) (any, string) {
	var params wire.ExecutorsCreateParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	database := h.sup.database()
	if database == nil {
		return nil, "executors_create: the hub has no database"
	}
	profile := db.RemoteExecutorProfile{Host: params.Host, User: params.User, KeyFile: params.KeyFile, Nickname: params.Nickname}
	if params.ProfileID != "" {
		loaded, err := database.GetRemoteExecutorProfile(params.ProfileID)
		if err != nil {
			return nil, fmt.Sprintf("executors_create: unknown profile %q", params.ProfileID)
		}
		profile = loaded
	}
	if strings.TrimSpace(profile.Host) == "" {
		return nil, "executors_create: a host is required"
	}
	if strings.TrimSpace(params.WorkDir) == "" {
		return nil, "executors_create: work_dir is required"
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, "executors_create: " + reason
	}
	entry := h.sup.executorEntryFor(profile.ID)
	dialedAdHoc := false
	if entry == nil {
		connected, err := h.sup.connectExecutor(profile)
		if err != nil {
			return nil, fmt.Sprintf("executors_create: %v", err)
		}
		entry = connected
		dialedAdHoc = profile.ID == ""
	}
	// An ad-hoc setup dial is only registered once the profile row is saved;
	// a failed create must not leave its daemon connection open.
	closeAdHoc := func() {
		if dialedAdHoc {
			closeExecutorEntry(entry)
		}
	}
	callCtx, cancel := context.WithTimeout(supervisorBaseContext(h), ExecutorRPCTimeout)
	defer cancel()
	if params.CreateIfMissing {
		if err := entry.client.MakeDirectory(callCtx, params.WorkDir); err != nil {
			closeAdHoc()
			return nil, fmt.Sprintf("executors_create: create remote directory: %v", err)
		}
	}
	passwordBytes := make([]byte, 16)
	if _, err := rand.Read(passwordBytes); err != nil {
		closeAdHoc()
		return nil, fmt.Sprintf("executors_create: generate executor session password: %v", err)
	}
	password := hex.EncodeToString(passwordBytes)
	// The remote session is owned by the target runtime's row id — the hub
	// port of the TUI's localExecutorSessionKey — or, before the row exists,
	// a fresh key the pending credential remembers.
	agentID := runtime.SessionID()
	if agentID == "" {
		agentID = uuid.NewString()
	}
	summary, err := entry.client.CreateSession(callCtx, agentID, password, params.WorkDir)
	if err != nil {
		closeAdHoc()
		return nil, fmt.Sprintf("executors_create: create remote executor session: %v", err)
	}
	profile.LastWorkDir = summary.WorkDir
	saved, err := database.SaveRemoteExecutorProfile(profile)
	if err != nil {
		closeAdHoc()
		return nil, fmt.Sprintf("executors_create: save remote executor profile: %v", err)
	}
	h.sup.rekeyExecutor(entry, saved)
	runtime.storeExecutorCredential(db.ExecutorSessionCredential{
		ExecutorProfileID: saved.ID, RemoteSessionID: summary.SessionID,
		AgentID: agentID, Password: password, WorkDir: summary.WorkDir,
	})
	h.sup.bindExecutorSession(entry, summary, password)
	return wire.ExecutorsOpResult{Executor: entry.summary()}, ""
}

// handleExecutorsDelete removes one saved profile and closes whatever
// registry connection holds that identity.
func (h *Hub) handleExecutorsDelete(request wire.Request) (any, string) {
	var params wire.ExecutorsDeleteParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.ProfileID == "" {
		return nil, "executors_delete: profile_id is required"
	}
	database := h.sup.database()
	if database == nil {
		return nil, "executors_delete: the hub has no database"
	}
	if err := database.DeleteRemoteExecutorProfile(params.ProfileID); err != nil {
		return nil, fmt.Sprintf("executors_delete: %v", err)
	}
	h.sup.closeExecutorProfile(params.ProfileID)
	for _, runtime := range h.sup.runtimesList() {
		runtime.deleteExecutorCredential(params.ProfileID)
	}
	return map[string]bool{"deleted": true}, ""
}

// handleExecutorsDirs browses one remote filesystem: through a connected
// registry entry, or through an ad-hoc dial of a host specification when the
// profile is not saved yet (the setup form's directory picker).
func (h *Hub) handleExecutorsDirs(c *conn, request wire.Request) (any, string) {
	var params wire.ExecutorsDirsParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if entry := h.sup.executorEntryFor(params.ExecutorID); entry != nil {
		callCtx, cancel := context.WithTimeout(supervisorBaseContext(h), ExecutorRPCTimeout)
		defer cancel()
		directories, exact, err := entry.client.ListDirectories(callCtx, params.Prefix)
		if err != nil {
			return nil, fmt.Sprintf("executors_dirs: %v", err)
		}
		return wire.ExecutorsDirsResult{Directories: directories, ExactExists: exact}, ""
	}
	if strings.TrimSpace(params.Host) == "" {
		return nil, "executors_dirs: unknown executor"
	}
	profile := db.RemoteExecutorProfile{Host: params.Host, User: params.User, KeyFile: params.KeyFile, Nickname: params.Nickname}
	callCtx, cancel := context.WithTimeout(supervisorBaseContext(h), ExecutorRPCTimeout)
	defer cancel()
	entry, err := h.sup.dialExecutorProfile(callCtx, profile)
	if err != nil {
		return nil, fmt.Sprintf("executors_dirs: %v", err)
	}
	defer closeExecutorEntry(entry)
	directories, exact, err := entry.client.ListDirectories(callCtx, params.Prefix)
	if err != nil {
		return nil, fmt.Sprintf("executors_dirs: %v", err)
	}
	return wire.ExecutorsDirsResult{Directories: directories, ExactExists: exact}, ""
}

// handleExecutorsHints filters the daemon-side SSH config for the setup
// form's host autocomplete.
func (h *Hub) handleExecutorsHints(request wire.Request) (any, string) {
	var params wire.ExecutorsHintsParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	entries, err := ssh.LoadUserConfig()
	if err != nil {
		return nil, fmt.Sprintf("executors_hints: %v", err)
	}
	return wire.ExecutorsHintsResult{Hints: executorHostHints(ssh.FilterHints(entries, params.Query))}, ""
}

// handleExecutorSwitch rebinds the target runtime's workspace tools and
// system prompt to a connected executor — or back to the agent's local
// executor (pkg/agent SwitchExecutor(nil), bound to the agent's local work
// dir) when the id is "local" (or empty). It is controller-only on the target
// runtime, and a target with active subagents gets the typed
// subagents_running refusal.
func (h *Hub) handleExecutorSwitch(c *conn, request wire.Request) (any, string) {
	var params wire.ExecutorSwitchParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, "executor_switch: " + reason
	}
	if !h.connControlsRuntime(c, runtime) {
		return nil, fmt.Sprintf("executor_switch: %s: connection is not the controller of session %s",
			viewerReadonlyReason, params.SessionID)
	}
	var next executor.Executor
	if params.ExecutorID == "" || params.ExecutorID == "local" {
		if !h.sup.allowLocalExecutor() {
			return nil, fmt.Sprintf("executor_switch: %s: local host executor is disabled by hub configuration", localDisabledReason)
		}
		// Local fallback rebuilds a local executor bound to the runtime's
		// directory (the plan's semantics); pkg/agent's SwitchExecutor then
		// reports the agent's local work dir in the state DTO.
		next = executor.NewLocalExecutorWithEnv(runtime.Directory, h.sup.localExecutorEnv())
	} else {
		entry := h.sup.executorEntryFor(params.ExecutorID)
		if entry == nil {
			return nil, fmt.Sprintf("executor_switch: unknown executor %q", params.ExecutorID)
		}
		h.sup.mu.Lock()
		if entry.remote != nil {
			next = entry.remote
		}
		h.sup.mu.Unlock()
		if next == nil {
			return nil, fmt.Sprintf("executor_switch: executor %q has no attached remote session", params.ExecutorID)
		}
	}
	runtime.cancelSandboxInit()
	if err := runtime.Agent.SwitchExecutor(next); err != nil {
		if errors.Is(err, agent.ErrSubagentsRunning) {
			return nil, fmt.Sprintf("executor_switch: %s: %v", subagentsRunningReason, err)
		}
		return nil, fmt.Sprintf("executor_switch: %v", err)
	}
	if runtime.Database != nil {
		if sessionID := runtime.SessionID(); sessionID != "" {
			_ = runtime.Database.DeleteLightSandboxSessionState(sessionID)
		}
	}
	return wire.ExecutorSwitchResult{State: runtime.Agent.ActiveExecutorState()}, ""
}

func supervisorBaseContext(h *Hub) context.Context {
	if h.sup.cfg.Context != nil {
		return h.sup.cfg.Context
	}
	return context.Background()
}

func executorHostHints(entries []ssh.HostEntry) []wire.ExecutorHostHint {
	hints := make([]wire.ExecutorHostHint, 0, len(entries))
	for _, entry := range entries {
		hints = append(hints, wire.ExecutorHostHint{
			Alias: entry.Alias, HostName: entry.HostName, User: entry.User, IdentityFile: entry.IdentityFile,
		})
	}
	return hints
}
