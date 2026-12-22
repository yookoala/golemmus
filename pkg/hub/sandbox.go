package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/podman"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultLightSandboxProfileID is the stable ID of the hub's built-in default
// Light Sandbox profile backed by the configured devcontainer image.
const DefaultLightSandboxProfileID = "default-devcontainer"

type sandboxInitState struct {
	id     string
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *supervisor) allowLocalExecutor() bool {
	if s != nil && s.cfg.AppConfig != nil {
		return s.cfg.AppConfig.AllowLocalExecutor()
	}
	return false
}

func (s *supervisor) defaultLightSandboxImage() string {
	if s != nil && s.cfg.AppConfig != nil {
		return s.cfg.AppConfig.DefaultLightSandboxImage()
	}
	return config.DefaultLightSandboxImage
}

func (s *supervisor) localExecutorEnv() map[string]string {
	if s != nil && s.cfg.AppConfig != nil {
		return s.cfg.AppConfig.ExecutorEnv(executor.KindLocal)
	}
	return nil
}

func (s *supervisor) lightSandboxEnv() map[string]string {
	if s != nil && s.cfg.AppConfig != nil {
		return s.cfg.AppConfig.ExecutorEnv(executor.KindLightSandbox)
	}
	return nil
}

func (s *supervisor) defaultLightSandboxProfile() db.LightSandboxProfile {
	return db.LightSandboxProfile{
		ID:         DefaultLightSandboxProfileID,
		Name:       "Default Devcontainer",
		SourceType: db.SandboxSourceImage,
		ImageRef:   s.defaultLightSandboxImage(),
	}
}

func (s *supervisor) resolveSandboxProfile(profileID string) (db.LightSandboxProfile, error) {
	if strings.TrimSpace(profileID) == DefaultLightSandboxProfileID {
		return s.defaultLightSandboxProfile(), nil
	}
	database := s.database()
	if database == nil {
		return db.LightSandboxProfile{}, errors.New("the hub has no database")
	}
	return database.GetLightSandboxProfile(profileID)
}

// podmanRunner reports the hub-side Podman command runner: the injected test
// runner or the real exec runner.
func (s *supervisor) podmanRunner() podman.Runner {
	if s != nil && s.cfg.PodmanRunner != nil {
		return s.cfg.PodmanRunner
	}
	return podman.NewExecRunner()
}

// bindAndStartDefaultLightSandbox binds the built-in default Light Sandbox
// executor to rt and kicks off eager background container startup so the
// frontend is never blocked while workspace tool calls wait until ready.
func (rt *Runtime) bindAndStartDefaultLightSandbox(workDir string) {
	if rt == nil || rt.Agent == nil || rt.hub == nil || rt.hub.sup == nil {
		return
	}
	profile := rt.hub.sup.defaultLightSandboxProfile()
	if strings.TrimSpace(workDir) == "" {
		workDir = rt.Directory
	}
	sessionKey := rt.SessionID()
	if sessionKey == "" {
		sessionKey = rt.Agent.LocalSessionKey()
	}
	hooks := rt.Agent.SandboxRestartHooks("sandbox-restart-"+profile.ID, profile.Label())
	sandbox, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile:         profile,
		LocalSessionKey: sessionKey,
		WorkDir:         workDir,
		Env:             rt.hub.sup.lightSandboxEnv(),
		ExpectedVersion: hubExecutorBuildVersion(),
		Runner:          rt.hub.sup.podmanRunner(),
		Hooks:           hooks,
	})
	if err != nil {
		rt.hub.sup.cfg.Logger.Warn("failed to initialize default light sandbox executor", "error", err, "work_dir", workDir)
		return
	}
	if err := rt.Agent.RestoreExecutor(sandbox); err != nil {
		_ = sandbox.Close()
		rt.hub.sup.cfg.Logger.Warn("failed to bind default light sandbox executor", "error", err, "work_dir", workDir)
		return
	}
	rt.Agent.EmitExecutorState()

	rt.cancelSandboxInit()
	initID := uuid.NewString()
	ctx, cancel := context.WithCancel(supervisorBaseContext(rt.hub))
	initState := &sandboxInitState{
		id:     initID,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	rt.sandboxInitMu.Lock()
	rt.sandboxInit = initState
	rt.sandboxInitMu.Unlock()
	rt.hub.sup.reconcileRuntime(rt)

	header := fmt.Sprintf("Starting sandbox %s (%s)...", profile.Label(), profile.SourceSummary())
	rt.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
		ID:    initID,
		Label: profile.Label(),
		State: agent.SandboxStateRunning,
		Text:  header,
	})

	onProgress := func(stage, warnings string) {
		if ctx.Err() != nil || rt.isClosing() {
			return
		}
		lines := []string{header}
		if s := strings.TrimSpace(stage); s != "" {
			lines = append(lines, s)
		}
		if w := strings.TrimSpace(warnings); w != "" {
			lines = append(lines, w)
		}
		rt.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
			ID:    initID,
			Label: profile.Label(),
			State: agent.SandboxStateRunning,
			Text:  strings.Join(lines, "\n"),
		})
	}

	resCh := sandbox.StartBackground(ctx, onProgress)
	go func() {
		defer close(initState.done)
		defer cancel()

		res := <-resCh
		rt.clearSandboxInitIf(initState)

		if ctx.Err() != nil || rt.isClosing() || errors.Is(res.Err, context.Canceled) {
			rt.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateCanceled,
				Text:  fmt.Sprintf("Sandbox initiation canceled: %s", profile.Label()),
			})
			return
		}
		if res.Err != nil {
			failText := fmt.Sprintf("Failed to start sandbox %s: %v", profile.Label(), res.Err)
			if w := strings.TrimSpace(res.Warnings); w != "" && !strings.Contains(failText, w) {
				failText += "\n" + w
			}
			rt.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateFailed,
				Text:  failText,
			})
			return
		}

		rt.Agent.EmitExecutorState()
		readyText := fmt.Sprintf("Sandbox ready: %s (%s)", profile.Label(), profile.SourceSummary())
		if w := strings.TrimSpace(res.Warnings); w != "" {
			readyText += "\n" + w
		}
		rt.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
			ID:    initID,
			Label: profile.Label(),
			State: agent.SandboxStateSucceeded,
			Text:  readyText,
		})
	}()
}

func (rt *Runtime) cancelSandboxInit() bool {
	if rt == nil {
		return false
	}
	rt.sandboxInitMu.Lock()
	init := rt.sandboxInit
	rt.sandboxInit = nil
	rt.sandboxInitMu.Unlock()
	if init == nil {
		return false
	}
	init.cancel()
	if rt.hub != nil && rt.hub.sup != nil {
		rt.hub.sup.reconcileRuntime(rt)
	}
	return true
}

func (rt *Runtime) clearSandboxInitIf(target *sandboxInitState) bool {
	if rt == nil || target == nil {
		return false
	}
	rt.sandboxInitMu.Lock()
	if rt.sandboxInit != target {
		rt.sandboxInitMu.Unlock()
		return false
	}
	rt.sandboxInit = nil
	rt.sandboxInitMu.Unlock()
	if rt.hub != nil && rt.hub.sup != nil {
		rt.hub.sup.reconcileRuntime(rt)
	}
	return true
}

// abandonSandboxInitAndWait cancels any in-flight Light Sandbox container
// initiation and waits boundedly for its cleanup goroutine to finish so no
// started Podman container leaks on runtime close or hub shutdown.
func (rt *Runtime) abandonSandboxInitAndWait(timeout time.Duration) {
	if rt == nil {
		return
	}
	rt.sandboxInitMu.Lock()
	init := rt.sandboxInit
	rt.sandboxInit = nil
	rt.sandboxInitMu.Unlock()
	if init == nil {
		return
	}
	init.cancel()
	if timeout <= 0 {
		<-init.done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-init.done:
	case <-timer.C:
	}
}

func (h *Hub) handleSandboxProfileCreate(request wire.Request) (any, string) {
	var params wire.SandboxProfileCreateParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	database := h.sup.database()
	if database == nil {
		return nil, "sandbox_profile_create: the hub has no database"
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return nil, "sandbox_profile_create: name is required"
	}
	sourceType := db.LightSandboxSourceType(strings.TrimSpace(params.SourceType))
	imageRef := strings.TrimSpace(params.ImageRef)
	containerfilePath := strings.TrimSpace(params.ContainerfilePath)

	switch sourceType {
	case db.SandboxSourceImage:
		if imageRef == "" {
			return nil, "sandbox_profile_create: image reference is required"
		}
		containerfilePath = ""
	case db.SandboxSourceContainerfile:
		if containerfilePath == "" {
			return nil, "sandbox_profile_create: Containerfile path is required"
		}
		resolved, err := validateHubHostPath(containerfilePath, false)
		if err != nil {
			return nil, fmt.Sprintf("sandbox_profile_create: %v", err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Sprintf("sandbox_profile_create: %v", err)
		}
		if info.IsDir() {
			return nil, fmt.Sprintf("sandbox_profile_create: Containerfile path must be a file, not a directory: %s", resolved)
		}
		containerfilePath = resolved
		imageRef = ""
	default:
		return nil, fmt.Sprintf("sandbox_profile_create: unsupported source_type %q", params.SourceType)
	}

	saved, err := database.SaveLightSandboxProfile(db.LightSandboxProfile{
		Name:              name,
		SourceType:        sourceType,
		ImageRef:          imageRef,
		ContainerfilePath: containerfilePath,
	})
	if err != nil {
		return nil, fmt.Sprintf("sandbox_profile_create: %v", err)
	}
	return sandboxProfileToDTO(saved), ""
}

func (h *Hub) handleSandboxProfileDelete(request wire.Request) (any, string) {
	var params wire.SandboxProfileDeleteParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	profileID := strings.TrimSpace(params.ProfileID)
	if profileID == "" {
		return nil, "sandbox_profile_delete: profile_id is required"
	}
	if profileID == DefaultLightSandboxProfileID {
		return nil, "sandbox_profile_delete: cannot delete built-in default sandbox profile"
	}
	database := h.sup.database()
	if database == nil {
		return nil, "sandbox_profile_delete: the hub has no database"
	}
	if err := database.DeleteLightSandboxProfile(profileID); err != nil {
		return nil, fmt.Sprintf("sandbox_profile_delete: %v", err)
	}
	return map[string]bool{"deleted": true}, ""
}

func (h *Hub) handleSandboxLocalPaths(request wire.Request) (any, string) {
	var params wire.SandboxLocalPathsParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	suggestions, exact, isDir, err := executor.ListLocalPaths(params.Prefix, params.DirsOnly)
	if err != nil {
		return nil, fmt.Sprintf("sandbox_local_paths: %v", err)
	}
	return wire.SandboxLocalPathsResult{
		Suggestions: suggestions,
		ExactExists: exact,
		IsDir:       isDir,
	}, ""
}

func (h *Hub) handleSandboxValidatePath(request wire.Request) (any, string) {
	var params wire.SandboxValidatePathParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	resolved, err := validateHubHostPath(params.RawPath, params.DirsOnly)
	if err != nil {
		return nil, fmt.Sprintf("sandbox_validate_path: %v", err)
	}
	return wire.SandboxValidatePathResult{ResolvedPath: resolved}, ""
}

func (h *Hub) handleSandboxStart(c *conn, request wire.Request) (any, string) {
	var params wire.SandboxStartParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, "sandbox_start: " + reason
	}
	if !h.connControlsRuntime(c, runtime) {
		return nil, fmt.Sprintf("sandbox_start: %s: connection is not the controller of session %s",
			viewerReadonlyReason, params.SessionID)
	}
	if runtime.Agent.HasActiveSubagents() {
		return nil, fmt.Sprintf("sandbox_start: %s: %v", subagentsRunningReason, agent.ErrSubagentsRunning)
	}
	database := h.sup.database()
	profile, err := h.sup.resolveSandboxProfile(params.ProfileID)
	if err != nil {
		if database == nil && strings.TrimSpace(params.ProfileID) != DefaultLightSandboxProfileID {
			return nil, "sandbox_start: the hub has no database"
		}
		return nil, fmt.Sprintf("sandbox_start: unknown profile %q", params.ProfileID)
	}

	rawWorkDir := strings.TrimSpace(params.WorkDir)
	if rawWorkDir == "" {
		rawWorkDir = runtime.Directory
	}
	workDir, err := validateHubHostPath(rawWorkDir, true)
	if err != nil {
		return nil, fmt.Sprintf("sandbox_start: invalid working directory: %v", err)
	}

	dbMounts := make([]db.SandboxMount, 0, len(params.Mounts))
	mountSpecs := make([]executor.MountSpec, 0, len(params.Mounts))
	for _, m := range params.Mounts {
		resolved, err := validateHubHostPath(m.Path, false)
		if err != nil {
			return nil, fmt.Sprintf("sandbox_start: invalid mount %q: %v", m.Path, err)
		}
		dbMounts = append(dbMounts, db.SandboxMount{Path: resolved, ReadOnly: m.ReadOnly})
		mountSpecs = append(mountSpecs, executor.MountSpec{Path: resolved, ReadOnly: m.ReadOnly})
	}

	sessionKey := runtime.SessionID()
	if sessionKey == "" {
		sessionKey = runtime.Agent.LocalSessionKey()
	}
	hooks := runtime.Agent.SandboxRestartHooks("sandbox-restart-"+profile.ID, profile.Label())
	sandbox, err := podman.NewLightSandboxExecutor(podman.Config{
		Profile:         profile,
		LocalSessionKey: sessionKey,
		WorkDir:         workDir,
		Mounts:          mountSpecs,
		Env:             h.sup.lightSandboxEnv(),
		ExpectedVersion: hubExecutorBuildVersion(),
		Runner:          h.sup.podmanRunner(),
		Hooks:           hooks,
	})
	if err != nil {
		return nil, fmt.Sprintf("sandbox_start: %v", err)
	}

	// Cancel any prior in-flight initiation on this runtime.
	runtime.cancelSandboxInit()

	initID := uuid.NewString()
	ctx, cancel := context.WithCancel(supervisorBaseContext(h))
	initState := &sandboxInitState{
		id:     initID,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	runtime.sandboxInitMu.Lock()
	runtime.sandboxInit = initState
	runtime.sandboxInitMu.Unlock()
	if runtime.hub != nil && runtime.hub.sup != nil {
		runtime.hub.sup.reconcileRuntime(runtime)
	}

	header := fmt.Sprintf("Starting sandbox %s (%s)...", profile.Label(), profile.SourceSummary())
	runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
		ID:    initID,
		Label: profile.Label(),
		State: agent.SandboxStateRunning,
		Text:  header,
	})

	go func() {
		defer close(initState.done)
		defer cancel()

		onProgress := func(stage, warnings string) {
			if ctx.Err() != nil || runtime.isClosing() {
				return
			}
			lines := []string{header}
			if s := strings.TrimSpace(stage); s != "" {
				lines = append(lines, s)
			}
			if w := strings.TrimSpace(warnings); w != "" {
				lines = append(lines, w)
			}
			runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateRunning,
				Text:  strings.Join(lines, "\n"),
			})
		}

		warnings, startErr := sandbox.StartInitial(ctx, onProgress)
		if ctx.Err() != nil || runtime.isClosing() {
			_ = sandbox.Close()
			runtime.clearSandboxInitIf(initState)
			runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateCanceled,
				Text:  fmt.Sprintf("Sandbox initiation canceled: %s", profile.Label()),
			})
			return
		}
		if startErr != nil {
			_ = sandbox.Close()
			runtime.clearSandboxInitIf(initState)
			if errors.Is(startErr, context.Canceled) {
				runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
					ID:    initID,
					Label: profile.Label(),
					State: agent.SandboxStateCanceled,
					Text:  fmt.Sprintf("Sandbox initiation canceled: %s", profile.Label()),
				})
				return
			}
			failText := fmt.Sprintf("Failed to start sandbox %s: %v", profile.Label(), startErr)
			if w := strings.TrimSpace(warnings); w != "" && !strings.Contains(failText, w) {
				failText += "\n" + w
			}
			runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateFailed,
				Text:  failText,
			})
			return
		}

		if !runtime.clearSandboxInitIf(initState) {
			_ = sandbox.Close()
			runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateCanceled,
				Text:  fmt.Sprintf("Sandbox initiation canceled: %s", profile.Label()),
			})
			return
		}

		if err := runtime.Agent.SwitchExecutor(sandbox); err != nil {
			_ = sandbox.Close()
			runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
				ID:    initID,
				Label: profile.Label(),
				State: agent.SandboxStateFailed,
				Text:  fmt.Sprintf("Failed to activate sandbox %s: %v", profile.Label(), err),
			})
			return
		}

		if database != nil {
			if sessionID := runtime.SessionID(); sessionID != "" {
				_ = database.SaveLightSandboxSessionState(sessionID, profile.ID, workDir, dbMounts)
			}
		}

		readyText := fmt.Sprintf("Sandbox ready: %s (%s)", profile.Label(), profile.SourceSummary())
		if w := strings.TrimSpace(warnings); w != "" {
			readyText += "\n" + w
		}
		runtime.Agent.EmitSandboxStatus(agent.SandboxStatusEvent{
			ID:    initID,
			Label: profile.Label(),
			State: agent.SandboxStateSucceeded,
			Text:  readyText,
		})
	}()

	return wire.SandboxStartResult{InitID: initID}, ""
}

func (h *Hub) handleSandboxCancel(c *conn, request wire.Request) (any, string) {
	var params wire.SandboxCancelParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	runtime, reason := h.executorTargetRuntime(c, params.SessionID)
	if reason != "" {
		return nil, "sandbox_cancel: " + reason
	}
	if !h.connControlsRuntime(c, runtime) {
		return nil, fmt.Sprintf("sandbox_cancel: %s: connection is not the controller of session %s",
			viewerReadonlyReason, params.SessionID)
	}
	canceled := runtime.cancelSandboxInit()
	return map[string]bool{"canceled": canceled}, ""
}

// restoreLightSandboxExecutor binds any persisted LightSandboxSessionState for
// a cold-restored conversation session into a lazy unstarted LightSandboxExecutor
// without appending duplicate switch notices, then publishes a silent
// ExecutorState refresh so attached clients synchronize sidebar state.
func (rt *Runtime) restoreLightSandboxExecutor(sessionID, fallbackDir string) {
	if rt == nil || rt.Agent == nil {
		return
	}
	if rt.Database != nil && sessionID != "" {
		if state, err := rt.Database.GetLightSandboxSessionState(sessionID); err == nil && state != nil {
			var profile db.LightSandboxProfile
			var profErr error
			if rt.hub != nil && rt.hub.sup != nil {
				profile, profErr = rt.hub.sup.resolveSandboxProfile(state.ProfileID)
			} else {
				profile, profErr = rt.Database.GetLightSandboxProfile(state.ProfileID)
			}
			if profErr == nil {
				workDir := state.WorkDir
				mounts := state.Mounts()
				if workDir == "" {
					workDir = fallbackDir
				} else if fallbackDir != "" && workDir != fallbackDir {
					if _, statErr := os.Stat(workDir); os.IsNotExist(statErr) {
						if info, fbErr := os.Stat(fallbackDir); fbErr == nil && info.IsDir() {
							mounts, _ = db.RewriteSandboxMounts(mounts, workDir, fallbackDir)
							workDir = fallbackDir
						}
					}
				}
				var runner podman.Runner
				var sandboxEnv map[string]string
				if rt.hub != nil && rt.hub.sup != nil {
					runner = rt.hub.sup.podmanRunner()
					sandboxEnv = rt.hub.sup.lightSandboxEnv()
				}
				hooks := rt.Agent.SandboxRestartHooks("sandbox-restart-"+profile.ID, profile.Label())
				if lazyExec, err := podman.NewLightSandboxExecutor(podman.Config{
					Profile:         profile,
					LocalSessionKey: sessionID,
					WorkDir:         workDir,
					Mounts:          sandboxMountsToSpecs(mounts),
					Env:             sandboxEnv,
					ExpectedVersion: hubExecutorBuildVersion(),
					Runner:          runner,
					Hooks:           hooks,
				}); err == nil {
					if err := rt.Agent.RestoreExecutor(lazyExec); err == nil {
						rt.Agent.EmitExecutorState()
						return
					}
					_ = lazyExec.Close()
				}
			}
		}
	}
	allowLocal := rt.hub != nil && rt.hub.sup != nil && rt.hub.sup.allowLocalExecutor()
	defaultLocal := rt.hub != nil && rt.hub.sup != nil && rt.hub.sup.cfg.DefaultLocalExecutor
	if !allowLocal && !defaultLocal {
		rt.bindAndStartDefaultLightSandbox(fallbackDir)
		return
	}
	active := rt.Agent.ActiveExecutorState()
	alreadyLocal := active.ID == "local" && (active.Kind == "" || active.Kind == executor.KindLocal) && !active.IsRemote
	if !alreadyLocal {
		var localEnv map[string]string
		if rt.hub != nil && rt.hub.sup != nil {
			localEnv = rt.hub.sup.localExecutorEnv()
		}
		_ = rt.Agent.RestoreExecutor(executor.NewLocalExecutorWithEnv(fallbackDir, localEnv))
		rt.Agent.EmitExecutorState()
	}
}

func validateHubHostPath(raw string, dirsOnly bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("path must not be empty")
	}
	expanded, err := executor.ExpandLocalPath(trimmed)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", trimmed, err)
	}
	clean := filepath.Clean(abs)
	info, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("path does not exist: %s", clean)
	}
	if dirsOnly && !info.IsDir() {
		return "", fmt.Errorf("path must be a directory: %s", clean)
	}
	return clean, nil
}

func sandboxProfileToDTO(profile db.LightSandboxProfile) wire.SandboxProfileInfo {
	return wire.SandboxProfileInfo{
		ID:                profile.ID,
		Name:              profile.Name,
		Label:             profile.Label(),
		SourceType:        string(profile.SourceType),
		ImageRef:          profile.ImageRef,
		ContainerfilePath: profile.ContainerfilePath,
	}
}

func sandboxSessionStateToDTO(state db.LightSandboxSessionState) wire.SandboxSessionStateInfo {
	mounts := state.Mounts()
	dtos := make([]wire.SandboxMountDTO, 0, len(mounts))
	for _, m := range mounts {
		dtos = append(dtos, wire.SandboxMountDTO{Path: m.Path, ReadOnly: m.ReadOnly})
	}
	return wire.SandboxSessionStateInfo{
		ProfileID: state.ProfileID,
		WorkDir:   state.WorkDir,
		Mounts:    dtos,
	}
}

func sandboxMountsToSpecs(mounts []db.SandboxMount) []executor.MountSpec {
	specs := make([]executor.MountSpec, 0, len(mounts))
	for _, m := range mounts {
		specs = append(specs, executor.MountSpec{Path: m.Path, ReadOnly: m.ReadOnly})
	}
	return specs
}
