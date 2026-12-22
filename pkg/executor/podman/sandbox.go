package podman

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/tool"
)

// RestartHooks receives lifecycle callbacks when LightSandboxExecutor detects
// an unstarted or ended container during workspace operations and restarts it.
type RestartHooks struct {
	OnRestarting func(status string)
	OnRestarted  func(warnings string, identity executor.Identity)
	OnFailed     func(err error, output string)
}

// Config configures a LightSandboxExecutor instance.
type Config struct {
	Profile         db.LightSandboxProfile
	LocalSessionKey string
	WorkDir         string
	Mounts          []executor.MountSpec
	Env             map[string]string
	ExpectedVersion string
	Runner          Runner
	Hooks           RestartHooks
}

// StartResult reports the outcome of a background sandbox startup.
type StartResult struct {
	Warnings string
	Err      error
}

type sandboxStartFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	remote   *executor.RemoteExecutor
	warnings string
	output   string
	err      error
}

// LightSandboxExecutor runs workspace tools inside a local Podman container via
// the golemmus-executor JSON-RPC bridge, checking container liveness before
// every operation and automatically restarting with identical configuration.
type LightSandboxExecutor struct {
	profile           db.LightSandboxProfile
	containerfilePath string
	localSessionKey   string
	workDir           string
	mounts            []executor.MountSpec
	env               map[string]string
	expectedVersion   string
	runner            Runner

	hooksMu sync.RWMutex
	hooks   RestartHooks

	stateMu  sync.RWMutex
	identity executor.Identity

	lifecycleMu sync.Mutex
	closed      bool
	containerID string
	remote      *executor.RemoteExecutor
	starting    *sandboxStartFlight
}

var _ executor.BashRunner = (*LightSandboxExecutor)(nil)

func NewLightSandboxExecutor(cfg Config) (*LightSandboxExecutor, error) {
	var containerfilePath string
	switch cfg.Profile.SourceType {
	case db.SandboxSourceImage:
		if strings.TrimSpace(cfg.Profile.ImageRef) == "" {
			return nil, errors.New("sandbox profile image reference is required")
		}
	case db.SandboxSourceContainerfile:
		rawCF := strings.TrimSpace(cfg.Profile.ContainerfilePath)
		if rawCF == "" {
			return nil, errors.New("sandbox profile Containerfile path is required")
		}
		expandedCF, err := executor.ExpandLocalPath(rawCF)
		if err != nil {
			return nil, fmt.Errorf("expand Containerfile path: %w", err)
		}
		absCF, err := filepath.Abs(expandedCF)
		if err != nil {
			return nil, fmt.Errorf("resolve Containerfile path: %w", err)
		}
		containerfilePath = filepath.Clean(absCF)
		cfg.Profile.ContainerfilePath = containerfilePath
	default:
		return nil, fmt.Errorf("unsupported sandbox source type %q", cfg.Profile.SourceType)
	}

	workDir := strings.TrimSpace(cfg.WorkDir)
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve working directory: %w", err)
		}
		workDir = wd
	}
	expandedWorkDir, err := executor.ExpandLocalPath(workDir)
	if err != nil {
		return nil, fmt.Errorf("expand working directory: %w", err)
	}
	absWorkDir, err := filepath.Abs(expandedWorkDir)
	if err != nil {
		return nil, fmt.Errorf("resolve absolute working directory: %w", err)
	}
	workDir = filepath.Clean(absWorkDir)

	mounts, err := normalizeSandboxMounts(workDir, cfg.Mounts)
	if err != nil {
		return nil, err
	}

	runner := cfg.Runner
	if runner == nil {
		runner = NewExecRunner()
	}
	sessionKey := strings.TrimSpace(cfg.LocalSessionKey)
	if sessionKey == "" {
		sessionKey = uuid.NewString()
	}
	profileID := strings.TrimSpace(cfg.Profile.ID)
	if profileID == "" {
		profileID = "sandbox-" + shortRandomID()
		cfg.Profile.ID = profileID
	}

	identity := executor.Identity{
		ID:         profileID,
		Label:      cfg.Profile.Label(),
		Kind:       executor.KindLightSandbox,
		IsRemote:   false,
		OS:         "linux",
		Arch:       runtime.GOARCH,
		WorkDir:    workDir,
		SourceType: string(cfg.Profile.SourceType),
		Source:     cfg.Profile.SourceSummary(),
		Mounts:     append([]executor.MountSpec(nil), mounts...),
	}

	return &LightSandboxExecutor{
		profile:           cfg.Profile,
		containerfilePath: containerfilePath,
		localSessionKey:   sessionKey,
		workDir:           workDir,
		mounts:            mounts,
		env:               cloneEnvMap(cfg.Env),
		expectedVersion:   cfg.ExpectedVersion,
		runner:            runner,
		hooks:             cfg.Hooks,
		identity:          identity,
	}, nil
}

func normalizeSandboxMounts(workDir string, rawMounts []executor.MountSpec) ([]executor.MountSpec, error) {
	resolved := make([]executor.MountSpec, 0, len(rawMounts)+1)
	for _, m := range rawMounts {
		trimmed := strings.TrimSpace(m.Path)
		if trimmed == "" {
			continue
		}
		expanded, err := executor.ExpandLocalPath(trimmed)
		if err != nil {
			return nil, fmt.Errorf("expand mount path %q: %w", m.Path, err)
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return nil, fmt.Errorf("resolve mount path %q: %w", m.Path, err)
		}
		resolved = append(resolved, executor.MountSpec{
			Path:     filepath.Clean(abs),
			ReadOnly: m.ReadOnly,
		})
	}
	resolved = deduplicateMounts(resolved)

	workDirCovered := false
	sep := string(filepath.Separator)
	for _, m := range resolved {
		if m.Path == workDir {
			workDirCovered = true
			break
		}
		if info, err := os.Stat(m.Path); err == nil && !info.IsDir() {
			continue
		}
		if rel, err := filepath.Rel(m.Path, workDir); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+sep) {
			workDirCovered = true
			break
		}
	}
	if !workDirCovered {
		resolved = append([]executor.MountSpec{{Path: workDir, ReadOnly: false}}, resolved...)
	}
	return resolved, nil
}

func (e *LightSandboxExecutor) SetRestartHooks(hooks RestartHooks) {
	e.hooksMu.Lock()
	e.hooks = hooks
	e.hooksMu.Unlock()
}

func (e *LightSandboxExecutor) getHooks() RestartHooks {
	e.hooksMu.RLock()
	defer e.hooksMu.RUnlock()
	return e.hooks
}

func (e *LightSandboxExecutor) Identity() executor.Identity {
	e.stateMu.RLock()
	id := e.identity
	e.stateMu.RUnlock()
	id.Mounts = append([]executor.MountSpec(nil), id.Mounts...)
	return id
}

// StartInitial pulls/builds the configured image, starts the Podman container,
// connects the JSON-RPC bridge, and creates the initial workspace session.
func (e *LightSandboxExecutor) StartInitial(ctx context.Context, onProgress func(stage, warnings string)) (string, error) {
	e.lifecycleMu.Lock()
	if e.closed {
		e.lifecycleMu.Unlock()
		return "", errors.New("sandbox executor is closed")
	}
	flight := e.starting
	if flight == nil {
		flight = e.launchFlightLocked(ctx, onProgress, false)
	}
	e.lifecycleMu.Unlock()

	select {
	case <-flight.done:
		return flight.warnings, flight.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// StartBackground kicks off container startup in a background goroutine if not
// already running or starting. Concurrent workspace tool calls wait on the
// same in-flight startup until it completes. Returns a channel that receives
// one StartResult and closes once startup finishes.
func (e *LightSandboxExecutor) StartBackground(ctx context.Context, onProgress func(stage, warnings string)) <-chan StartResult {
	resCh := make(chan StartResult, 1)
	if ctx == nil {
		ctx = context.Background()
	}
	e.lifecycleMu.Lock()
	if e.closed {
		e.lifecycleMu.Unlock()
		resCh <- StartResult{Err: errors.New("sandbox executor is closed")}
		close(resCh)
		return resCh
	}
	if e.containerID != "" && e.remote != nil && e.starting == nil {
		e.lifecycleMu.Unlock()
		resCh <- StartResult{}
		close(resCh)
		return resCh
	}
	flight := e.starting
	if flight == nil {
		flight = e.launchFlightLocked(ctx, onProgress, false)
	}
	e.lifecycleMu.Unlock()

	go func() {
		<-flight.done
		resCh <- StartResult{Warnings: flight.warnings, Err: flight.err}
		close(resCh)
	}()
	return resCh
}

// launchFlightLocked starts a single-flight container startup goroutine.
// Caller must hold e.lifecycleMu.
func (e *LightSandboxExecutor) launchFlightLocked(parentCtx context.Context, onProgress func(stage, warnings string), emitRestartHooks bool) *sandboxStartFlight {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	startCtx, cancel := context.WithCancel(parentCtx)
	flight := &sandboxStartFlight{
		done:   make(chan struct{}),
		cancel: cancel,
	}
	e.starting = flight

	go func() {
		defer cancel()
		cid, remote, warnings, output, err := e.buildAndStartContainer(startCtx, onProgress)

		var oldRemote *executor.RemoteExecutor
		var oldCID string
		var hooks RestartHooks
		var updatedIdentity executor.Identity
		var wasClosed bool

		e.lifecycleMu.Lock()
		wasClosed = e.closed
		if wasClosed {
			if remote != nil {
				oldRemote = remote
			}
			if cid != "" {
				oldCID = cid
			}
			flight.warnings = warnings
			flight.output = output
			flight.err = errors.New("sandbox executor is closed")
		} else if err != nil {
			flight.warnings = warnings
			flight.output = output
			flight.err = err
			if emitRestartHooks {
				hooks = e.getHooks()
			}
		} else {
			oldRemote = e.remote
			oldCID = e.containerID
			e.containerID = cid
			e.remote = remote
			flight.remote = remote
			flight.warnings = warnings
			flight.output = output
			if emitRestartHooks {
				hooks = e.getHooks()
				updatedIdentity = e.Identity()
			}
		}
		if e.starting == flight {
			e.starting = nil
		}
		e.lifecycleMu.Unlock()

		if oldRemote != nil {
			_ = oldRemote.Close()
		}
		if oldCID != "" && (wasClosed || oldCID != cid) {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = e.runner.RemoveContainer(rmCtx, oldCID)
			rmCancel()
		}

		if emitRestartHooks {
			if err != nil {
				if hooks.OnFailed != nil {
					hooks.OnFailed(err, output)
				}
			} else if !wasClosed {
				if hooks.OnRestarted != nil {
					hooks.OnRestarted(warnings, updatedIdentity)
				}
			}
		}

		close(flight.done)
	}()

	return flight
}

func (e *LightSandboxExecutor) isClosed() bool {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	return e.closed
}

func (e *LightSandboxExecutor) ExecuteWorkspaceTool(ctx context.Context, name, input string) (tool.ToolExecutionResult, error) {
	result, err := e.ExecuteTool(ctx, executor.ToolRequest{
		ToolName: name,
		Input:    input,
		WorkDir:  tool.WorkDirFrom(ctx),
		Security: buildSecuritySnapshot(tool.SecurityContextFrom(ctx), e.allowedPaths()),
	})
	return tool.ToolExecutionResult(result), err
}

func (e *LightSandboxExecutor) ExecuteTool(ctx context.Context, req executor.ToolRequest) (executor.ToolResult, error) {
	if !tool.IsWorkspaceTool(req.ToolName) {
		return executor.ToolResult{}, fmt.Errorf("tool %q is not a workspace tool", req.ToolName)
	}
	remote, err := e.ensureRunning(ctx)
	if err != nil {
		return executor.ToolResult{}, err
	}
	req.Security = ensureSnapshotAllowedPaths(req.Security, e.allowedPaths())
	return remote.ExecuteTool(ctx, req)
}

func (e *LightSandboxExecutor) StartBash(ctx context.Context, req executor.BashStartRequest) (string, error) {
	remote, err := e.ensureRunning(ctx)
	if err != nil {
		return "", err
	}
	req.Security = ensureSnapshotAllowedPaths(req.Security, e.allowedPaths())
	return remote.StartBash(ctx, req)
}

func (e *LightSandboxExecutor) ReadBash(ctx context.Context, jobID string, fromSeq int64, wait time.Duration) (executor.BashJobSnapshot, error) {
	remote, err := e.ensureRunning(ctx)
	if err != nil {
		return executor.BashJobSnapshot{}, err
	}
	return remote.ReadBash(ctx, jobID, fromSeq, wait)
}

func (e *LightSandboxExecutor) TerminateBash(ctx context.Context, jobID string) error {
	remote, err := e.ensureRunning(ctx)
	if err != nil {
		return err
	}
	return remote.TerminateBash(ctx, jobID)
}

func (e *LightSandboxExecutor) ListDirectories(ctx context.Context, prefix string) ([]string, bool, error) {
	remote, err := e.ensureRunning(ctx)
	if err != nil {
		return nil, false, err
	}
	return remote.ListDirectories(ctx, prefix)
}

func (e *LightSandboxExecutor) MakeDirectory(ctx context.Context, path string) error {
	remote, err := e.ensureRunning(ctx)
	if err != nil {
		return err
	}
	return remote.MakeDirectory(ctx, path)
}

func (e *LightSandboxExecutor) Close() error {
	e.lifecycleMu.Lock()
	e.closed = true
	flight := e.starting
	remote := e.remote
	e.remote = nil
	cid := e.containerID
	e.containerID = ""
	e.lifecycleMu.Unlock()

	if flight != nil {
		flight.cancel()
		<-flight.done
	}
	if remote != nil {
		_ = remote.Close()
	}
	if cid == "" {
		return nil
	}
	rmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return e.runner.RemoveContainer(rmCtx, cid)
}

func (e *LightSandboxExecutor) ensureRunning(ctx context.Context) (*executor.RemoteExecutor, error) {
	for {
		e.lifecycleMu.Lock()
		if e.closed {
			e.lifecycleMu.Unlock()
			return nil, errors.New("sandbox executor is closed")
		}
		if e.starting != nil {
			flight := e.starting
			e.lifecycleMu.Unlock()
			select {
			case <-flight.done:
				if flight.err != nil {
					return nil, flight.err
				}
				if flight.remote == nil {
					return nil, errors.New("sandbox executor is closed")
				}
				return flight.remote, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		cid := e.containerID
		remote := e.remote
		if cid != "" && remote != nil {
			e.lifecycleMu.Unlock()
			running, err := e.runner.IsContainerRunning(ctx, cid)
			if err != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && running {
				return remote, nil
			}
			// Container stopped; re-acquire lock and start a single-flight restart.
			e.lifecycleMu.Lock()
			if e.closed {
				e.lifecycleMu.Unlock()
				return nil, errors.New("sandbox executor is closed")
			}
			if e.starting != nil {
				// Another goroutine started a restart; loop to wait on it.
				e.lifecycleMu.Unlock()
				continue
			}
			if e.containerID != cid && e.containerID != "" && e.remote != nil {
				// Another goroutine already restarted the container.
				restarted := e.remote
				e.lifecycleMu.Unlock()
				return restarted, nil
			}
		}

		// Launch a single-flight restart/lazy-start.
		hooks := e.getHooks()
		if hooks.OnRestarting != nil {
			hooks.OnRestarting(fmt.Sprintf("Sandbox container ended; restarting %s...", e.Identity().Label))
		}
		flight := e.launchFlightLocked(context.Background(), nil, true)
		e.lifecycleMu.Unlock()

		select {
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			if flight.remote == nil {
				return nil, errors.New("sandbox executor is closed")
			}
			return flight.remote, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (e *LightSandboxExecutor) buildAndStartContainer(ctx context.Context, onProgress func(stage, warnings string)) (cid string, remote *executor.RemoteExecutor, warnings string, diagOutput string, err error) {
	if err := e.validateHostPaths(); err != nil {
		return "", nil, "", "", err
	}

	var lineMu sync.Mutex
	var warnLines []string
	var tailLines []string

	currentWarnings := func() string {
		lineMu.Lock()
		defer lineMu.Unlock()
		return strings.Join(warnLines, "\n")
	}
	currentOutput := func() string {
		lineMu.Lock()
		defer lineMu.Unlock()
		return strings.Join(tailLines, "\n")
	}
	emitProgress := func(stage string) {
		if onProgress != nil {
			onProgress(stage, currentWarnings())
		}
	}
	recordLine := func(prefix string) func(string) {
		return func(line string) {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				return
			}
			lineMu.Lock()
			tailLines = appendTail(tailLines, trimmed, 30)
			if IsWarningLine(trimmed) && (len(warnLines) == 0 || warnLines[len(warnLines)-1] != trimmed) {
				warnLines = append(warnLines, trimmed)
			}
			warnSnapshot := strings.Join(warnLines, "\n")
			lineMu.Unlock()
			if onProgress != nil {
				onProgress(prefix+": "+trimmed, warnSnapshot)
			}
		}
	}

	_, goArch, err := e.runner.HostArch(ctx)
	if err != nil {
		return "", nil, currentWarnings(), currentOutput(), fmt.Errorf("detect host architecture: %w", err)
	}
	if strings.TrimSpace(goArch) == "" {
		goArch = runtime.GOARCH
	}

	emitProgress("Preparing golemmus-executor binary...")
	binPath, err := e.runner.EnsureExecutorBinary(ctx, goArch, e.expectedVersion, recordLine("Building executor"))
	if err != nil {
		return "", nil, currentWarnings(), currentOutput(), err
	}

	var imageRef string
	switch e.profile.SourceType {
	case db.SandboxSourceImage:
		imageRef = e.profile.ImageRef
		exists, existsErr := e.runner.ImageExists(ctx, imageRef)
		if existsErr != nil {
			return "", nil, currentWarnings(), currentOutput(), existsErr
		}
		if !exists {
			emitProgress(fmt.Sprintf("Pulling image %s...", imageRef))
			if err := e.runner.PullImage(ctx, imageRef, recordLine("Pulling image")); err != nil {
				return "", nil, currentWarnings(), currentOutput(), err
			}
		}
	case db.SandboxSourceContainerfile:
		imageRef = "localhost/golemmus-sandbox:" + sanitizeTag(e.profile.ID)
		emitProgress(fmt.Sprintf("Building Containerfile %s...", e.containerfilePath))
		if err := e.runner.BuildContainerfile(ctx, e.containerfilePath, imageRef, recordLine("Building image")); err != nil {
			return "", nil, currentWarnings(), currentOutput(), err
		}
	}

	_, fuseErr := os.Stat("/dev/fuse")
	spec := ContainerRunSpec{
		Name:            "golemmus-sandbox-" + shortRandomID(),
		SessionKey:      e.localSessionKey,
		Image:           imageRef,
		ExecutorBinPath: binPath,
		WorkDir:         e.workDir,
		Mounts:          append([]executor.MountSpec(nil), e.mounts...),
		FuseAvailable:   fuseErr == nil,
		Env:             cloneEnvMap(e.env),
	}

	emitProgress("Starting Podman sandbox container...")
	cid, err = e.runner.RunContainer(ctx, spec, recordLine("Starting container"))
	if err != nil {
		return "", nil, currentWarnings(), currentOutput(), err
	}

	dialer := e.newBridgeDialer(cid)
	emitProgress("Connecting to sandbox executor...")
	client, ping, err := connectBridgeWithRetry(ctx, dialer)
	if err != nil {
		rmCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.runner.RemoveContainer(rmCtx, cid)
		cancel()
		return "", nil, currentWarnings(), currentOutput(), fmt.Errorf("connect to sandbox executor daemon: %w", err)
	}

	password, err := randomSecret()
	if err != nil {
		_ = client.Close()
		rmCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.runner.RemoveContainer(rmCtx, cid)
		cancel()
		return "", nil, currentWarnings(), currentOutput(), err
	}
	agentID := "sandbox-" + e.localSessionKey
	summary, err := client.CreateSession(ctx, agentID, password, e.workDir)
	if err != nil {
		_ = client.Close()
		rmCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.runner.RemoveContainer(rmCtx, cid)
		cancel()
		return "", nil, currentWarnings(), currentOutput(), fmt.Errorf("create sandbox workspace session: %w", err)
	}

	e.stateMu.Lock()
	if ping.OS != "" {
		e.identity.OS = ping.OS
	}
	if ping.Arch != "" {
		e.identity.Arch = ping.Arch
	}
	updatedIdentity := e.identity
	updatedIdentity.Mounts = append([]executor.MountSpec(nil), e.identity.Mounts...)
	e.stateMu.Unlock()

	remote = executor.NewRemoteExecutor(updatedIdentity, summary, password, dialer, client)
	return cid, remote, currentWarnings(), currentOutput(), nil
}

func (e *LightSandboxExecutor) validateHostPaths() error {
	workInfo, err := os.Stat(e.workDir)
	if err != nil {
		return fmt.Errorf("sandbox working directory %q does not exist on host: %w", e.workDir, err)
	}
	if !workInfo.IsDir() {
		return fmt.Errorf("sandbox working directory %q is not a directory", e.workDir)
	}
	for _, m := range e.mounts {
		if _, err := os.Stat(m.Path); err != nil {
			return fmt.Errorf("sandbox mount path %q does not exist on host: %w", m.Path, err)
		}
	}
	if e.profile.SourceType == db.SandboxSourceContainerfile {
		info, err := os.Stat(e.containerfilePath)
		if err != nil {
			return fmt.Errorf("sandbox Containerfile %q does not exist on host: %w", e.containerfilePath, err)
		}
		if info.IsDir() {
			return fmt.Errorf("sandbox Containerfile %q is a directory", e.containerfilePath)
		}
	}
	return nil
}

func (e *LightSandboxExecutor) newBridgeDialer(containerID string) executor.StreamDialer {
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		return e.runner.StartExecStream(ctx, containerID, []string{
			ContainerExecutorBinPath,
			"bridge",
			"--socket",
			ContainerSocketPath,
		})
	}
}

func connectBridgeWithRetry(ctx context.Context, dialer executor.StreamDialer) (*executor.RemoteClient, executor.PingResult, error) {
	var lastErr error
	for attempt := 0; attempt < 25; attempt++ {
		client, ping, err := executor.ConnectRemote(ctx, dialer)
		if err == nil {
			return client, ping, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, executor.PingResult{}, ctx.Err()
		}
		timer := time.NewTimer(40 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, executor.PingResult{}, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, executor.PingResult{}, lastErr
}

func (e *LightSandboxExecutor) allowedPaths() []tool.AllowedPath {
	out := make([]tool.AllowedPath, len(e.mounts))
	for i, m := range e.mounts {
		out[i] = tool.AllowedPath{Path: m.Path, ReadOnly: m.ReadOnly}
	}
	return out
}

func buildSecuritySnapshot(sc *tool.SecurityContext, defaultAllowed []tool.AllowedPath) *executor.SecuritySnapshot {
	if sc == nil {
		if len(defaultAllowed) == 0 {
			return nil
		}
		return &executor.SecuritySnapshot{
			AllowedPaths: append([]tool.AllowedPath(nil), defaultAllowed...),
		}
	}
	allowed := append([]tool.AllowedPath(nil), sc.AllowedPaths...)
	if len(allowed) == 0 && len(defaultAllowed) > 0 {
		allowed = append([]tool.AllowedPath(nil), defaultAllowed...)
	}
	var parent *executor.SecuritySnapshot
	if sc.Parent != nil {
		parent = buildSecuritySnapshot(sc.Parent, defaultAllowed)
	}
	return &executor.SecuritySnapshot{
		AgentName:    sc.AgentName,
		WorkDir:      sc.WorkDir,
		AllowedPaths: allowed,
		Rules:        append([]tool.PermissionRule(nil), sc.Rules...),
		Parent:       parent,
	}
}

func ensureSnapshotAllowedPaths(snapshot *executor.SecuritySnapshot, defaultAllowed []tool.AllowedPath) *executor.SecuritySnapshot {
	if len(defaultAllowed) == 0 {
		return snapshot
	}
	if snapshot == nil {
		return &executor.SecuritySnapshot{
			AllowedPaths: append([]tool.AllowedPath(nil), defaultAllowed...),
		}
	}
	clone := *snapshot
	if len(clone.AllowedPaths) == 0 {
		clone.AllowedPaths = append([]tool.AllowedPath(nil), defaultAllowed...)
	} else {
		clone.AllowedPaths = append([]tool.AllowedPath(nil), clone.AllowedPaths...)
	}
	clone.Rules = append([]tool.PermissionRule(nil), clone.Rules...)
	if clone.Parent != nil {
		clone.Parent = ensureSnapshotAllowedPaths(clone.Parent, defaultAllowed)
	}
	return &clone
}

func sanitizeTag(id string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(id) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.TrimLeft(b.String(), ".-")
	if out == "" {
		return "default"
	}
	return out
}

func shortRandomID() string {
	raw := strings.ReplaceAll(uuid.NewString(), "-", "")
	if len(raw) > 12 {
		return raw[:12]
	}
	return raw
}

func randomSecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate sandbox session secret: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func cloneEnvMap(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(env))
	for k, v := range env {
		cloned[k] = v
	}
	return cloned
}
