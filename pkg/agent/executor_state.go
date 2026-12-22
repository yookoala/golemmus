package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/podman"
	"github.com/yookoala/golemmus/pkg/session"
)

var ErrSubagentsRunning = errors.New("cannot switch executor while subagents are running")

// ExecutorState describes the active workspace execution environment.
// All fields are Go-comparable primitives so ExecutorState == ExecutorState compiles.
type ExecutorState struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Kind       string `json:"kind,omitempty"`
	IsRemote   bool   `json:"is_remote"`
	Host       string `json:"host,omitempty"`
	User       string `json:"user,omitempty"`
	OS         string `json:"os,omitempty"`
	Arch       string `json:"arch,omitempty"`
	WorkDir    string `json:"work_dir"`
	SourceType string `json:"source_type,omitempty"`
	Source     string `json:"source,omitempty"`
	MountsJSON string `json:"mounts_json,omitempty"`
}

// Mounts decodes the 1:1 host mounts configured for a Light Sandbox executor.
func (s ExecutorState) Mounts() []executor.MountSpec {
	if s.MountsJSON == "" {
		return nil
	}
	var mounts []executor.MountSpec
	_ = json.Unmarshal([]byte(s.MountsJSON), &mounts)
	return mounts
}

func encodeMountsJSON(mounts []executor.MountSpec) string {
	if len(mounts) == 0 {
		return ""
	}
	data, err := json.Marshal(mounts)
	if err != nil {
		return ""
	}
	return string(data)
}

func normalizeExecutorKind(identity executor.Identity) string {
	if identity.Kind != "" {
		return identity.Kind
	}
	if identity.IsRemote {
		return executor.KindRemote
	}
	return executor.KindLocal
}

func (a *Agent) localExecutorEnv() map[string]string {
	if a == nil || a.modelRegistry == nil {
		return nil
	}
	appCfg := a.modelRegistry.AppConfig()
	if appCfg == nil {
		return nil
	}
	return appCfg.ExecutorEnv(executor.KindLocal)
}

func (a *Agent) newLocalExecutor() *executor.LocalExecutor {
	return executor.NewLocalExecutorWithEnv(a.spec.LocalWorkDir(), a.localExecutorEnv())
}

// ActiveExecutorState returns the active executor's public identity.
func (a *Agent) ActiveExecutorState() ExecutorState {
	active := a.spec.ActiveExecutor()
	if active == nil {
		active = a.newLocalExecutor()
	}
	identity := active.Identity()
	if identity.ID == "" {
		identity.ID = "local"
	}
	if identity.Label == "" {
		identity.Label = identity.ID
	}
	if identity.WorkDir == "" {
		identity.WorkDir = a.spec.LocalWorkDir()
	}
	return ExecutorState{
		ID:         identity.ID,
		Label:      identity.Label,
		Kind:       normalizeExecutorKind(identity),
		IsRemote:   identity.IsRemote,
		Host:       identity.Host,
		User:       identity.User,
		OS:         identity.OS,
		Arch:       identity.Arch,
		WorkDir:    identity.WorkDir,
		SourceType: identity.SourceType,
		Source:     identity.Source,
		MountsJSON: encodeMountsJSON(identity.Mounts),
	}
}

// ActiveExecutor returns the currently configured workspace executor.
func (a *Agent) ActiveExecutor() executor.Executor {
	if active := a.spec.ActiveExecutor(); active != nil {
		return active
	}
	return a.newLocalExecutor()
}

// LocalSessionKey returns the persistent local session key when available, or
// this agent's stable runtime ID when no persisted session has been selected.
func (a *Agent) LocalSessionKey() string { return a.spec.ID().String() }

// HasActiveSubagents reports whether any direct or nested subagent is running
// or waiting for a descendant.
func (a *Agent) HasActiveSubagents() bool {
	return a != nil && a.subagents != nil && a.subagents.HasActiveSubagents()
}

func (a *Agent) prepareExecutor(next executor.Executor) (executor.Executor, executor.Identity, error) {
	if next == nil {
		next = a.newLocalExecutor()
	}
	identity := next.Identity()
	if identity.ID == "" {
		return nil, executor.Identity{}, fmt.Errorf("executor ID must not be empty")
	}
	if identity.Label == "" {
		identity.Label = identity.ID
	}
	identity.Kind = normalizeExecutorKind(identity)
	if identity.IsRemote && identity.WorkDir == "" {
		return nil, executor.Identity{}, fmt.Errorf("remote executor work directory must not be empty")
	}
	if !identity.UsesExecutorBridge() || identity.WorkDir == "" {
		identity.WorkDir = a.spec.LocalWorkDir()
	}
	orig := next.Identity()
	if identity.WorkDir != orig.WorkDir || identity.Label != orig.Label || identity.Kind != orig.Kind {
		next = &executorWithIdentity{Executor: next, identity: identity}
	}
	return next, identity, nil
}

// SwitchExecutor changes the workspace execution environment, closes any
// replaced executor, updates the composed system prompt, and appends a
// conversation switch notice whenever the execution environment changed.
func (a *Agent) SwitchExecutor(next executor.Executor) error {
	if a.HasActiveSubagents() {
		return ErrSubagentsRunning
	}
	previous := a.ActiveExecutorState()
	prevExec := a.spec.ActiveExecutor()
	prepared, identity, err := a.prepareExecutor(next)
	if err != nil {
		return err
	}
	a.spec.setExecutor(prepared)
	if identity.UsesExecutorBridge() {
		a.tools.SetExecutor(prepared)
	} else {
		a.tools.SetExecutor(nil)
	}
	if isRuntimeOwnedExecutor(prevExec) && !sameUnderlyingExecutor(prevExec, prepared) {
		_ = prevExec.Close()
	}
	a.sess.SetSystemPrompt(a.spec.ComposedSystemPrompt())
	state := a.ActiveExecutorState()
	changed := previous.ID != state.ID || previous.Kind != state.Kind || previous.WorkDir != state.WorkDir || previous.MountsJSON != state.MountsJSON
	if changed {
		a.sess.Append(session.TextMessage(session.RoleSystem, executorSwitchNotice(state)))
		a.events.EmitStandalone(&Event{
			Kind:          EventKindExecutorState,
			ExecutorState: &state,
			Content:       FormatExecutorSwitchTranscriptNotice(state),
		})
	}
	return nil
}

// EmitSandboxStatus publishes a standalone EventKindSandboxStatus event on the
// agent's event bus so hub journals, canonical projectors, and all subscribed
// clients receive the update in sequence order.
func (a *Agent) EmitSandboxStatus(status SandboxStatusEvent) {
	if a == nil {
		return
	}
	copy := status
	a.emitStandaloneEvent(&Event{
		Kind:          EventKindSandboxStatus,
		SandboxStatus: &copy,
	})
}

// EmitExecutorState publishes the current ExecutorState without a transcript
// notice, used after cold session restore so clients synchronize sidebar state
// without appending duplicate switch notices.
func (a *Agent) EmitExecutorState() {
	if a == nil {
		return
	}
	state := a.ActiveExecutorState()
	a.events.EmitStandalone(&Event{
		Kind:          EventKindExecutorState,
		ExecutorState: &state,
	})
}

// RestoreExecutor binds a restored session's executor and refreshes the
// composed system prompt without appending duplicate switch notices or events.
func (a *Agent) RestoreExecutor(next executor.Executor) error {
	if a.HasActiveSubagents() {
		return ErrSubagentsRunning
	}
	prevExec := a.spec.ActiveExecutor()
	prepared, identity, err := a.prepareExecutor(next)
	if err != nil {
		return err
	}
	a.spec.setExecutor(prepared)
	if identity.UsesExecutorBridge() {
		a.tools.SetExecutor(prepared)
	} else {
		a.tools.SetExecutor(nil)
	}
	if isRuntimeOwnedExecutor(prevExec) && !sameUnderlyingExecutor(prevExec, prepared) {
		_ = prevExec.Close()
	}
	if a.sess.Messages() != nil {
		a.sess.SetSystemPrompt(a.spec.ComposedSystemPrompt())
	}
	return nil
}

// SandboxRestartHooks returns podman.RestartHooks wired to emit live
// EventKindSandboxStatus events and enqueue a turn-safe LLM restart notice.
func (a *Agent) SandboxRestartHooks(id, label string) podman.RestartHooks {
	baseID := strings.TrimSpace(id)
	if baseID == "" {
		baseID = "sandbox-restart"
	}
	var mu sync.Mutex
	var cycle int
	currentID := baseID

	resolveLabel := func(candidate string) string {
		if strings.TrimSpace(candidate) != "" {
			return strings.TrimSpace(candidate)
		}
		if strings.TrimSpace(label) != "" {
			return strings.TrimSpace(label)
		}
		return baseID
	}

	return podman.RestartHooks{
		OnRestarting: func(status string) {
			mu.Lock()
			cycle++
			if cycle == 1 {
				currentID = baseID
			} else {
				currentID = fmt.Sprintf("%s-%d", baseID, cycle)
			}
			activeID := currentID
			mu.Unlock()

			effLabel := resolveLabel("")
			text := strings.TrimSpace(status)
			if text == "" {
				text = fmt.Sprintf("Sandbox container ended; restarting %s...", effLabel)
			}
			a.emitStandaloneEvent(&Event{
				Kind: EventKindSandboxStatus,
				SandboxStatus: &SandboxStatusEvent{
					ID:    activeID,
					Label: effLabel,
					State: SandboxStateRunning,
					Text:  text,
				},
			})
		},
		OnRestarted: func(warnings string, identity executor.Identity) {
			mu.Lock()
			activeID := currentID
			mu.Unlock()

			effLabel := resolveLabel(identity.Label)
			mounts := formatMountList(identity.Mounts, identity.WorkDir)
			text := fmt.Sprintf("Sandbox container restarted: %s (source: %s, workdir: %s, mounts: %s)", effLabel, identity.Source, identity.WorkDir, mounts)
			if trimmedWarn := strings.TrimSpace(warnings); trimmedWarn != "" {
				text += "\n" + trimmedWarn
			}
			a.emitStandaloneEvent(&Event{
				Kind: EventKindSandboxStatus,
				SandboxStatus: &SandboxStatusEvent{
					ID:    activeID,
					Label: effLabel,
					State: SandboxStateSucceeded,
					Text:  text,
				},
			})
			a.EnqueueSystemNotice(fmt.Sprintf(
				"[System notice: Light Sandbox container %s ended and was automatically restarted with identical configuration (source: %s, working directory: %s, mounted host paths: %s). Mounted host paths retain their files, while ephemeral in-container state outside mounted paths was reset.]",
				effLabel, identity.Source, identity.WorkDir, mounts,
			))
		},
		OnFailed: func(err error, output string) {
			mu.Lock()
			activeID := currentID
			mu.Unlock()

			effLabel := resolveLabel("")
			text := fmt.Sprintf("Failed to restart sandbox %s: %v", effLabel, err)
			if trimmedOut := strings.TrimSpace(output); trimmedOut != "" {
				text += "\n" + trimmedOut
			}
			a.emitStandaloneEvent(&Event{
				Kind: EventKindSandboxStatus,
				SandboxStatus: &SandboxStatusEvent{
					ID:    activeID,
					Label: effLabel,
					State: SandboxStateFailed,
					Text:  text,
				},
			})
		},
	}
}

type executorWithIdentity struct {
	executor.Executor
	identity executor.Identity
}

func (e *executorWithIdentity) Identity() executor.Identity {
	id := e.identity
	id.Mounts = append([]executor.MountSpec(nil), e.identity.Mounts...)
	return id
}

func unwrapExecutor(exec executor.Executor) executor.Executor {
	for {
		wrapped, ok := exec.(*executorWithIdentity)
		if !ok || wrapped == nil {
			return exec
		}
		exec = wrapped.Executor
	}
}

func isRuntimeOwnedExecutor(exec executor.Executor) bool {
	return exec != nil && exec.Identity().Kind == executor.KindLightSandbox
}

func sameUnderlyingExecutor(a, b executor.Executor) bool {
	a, b = unwrapExecutor(a), unwrapExecutor(b)
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

// FormatExecutorSwitchTranscriptNotice formats the user-facing TUI transcript
// summary notice emitted when switching execution environments.
func FormatExecutorSwitchTranscriptNotice(state ExecutorState) string {
	switch {
	case state.Kind == executor.KindLightSandbox:
		if strings.HasSuffix(strings.TrimSpace(state.Label), "(Light Sandbox)") {
			return fmt.Sprintf("[Executor switched to %s (source: %s, workdir: %s, mounts: %s)]", state.Label, state.Source, state.WorkDir, formatMountList(state.Mounts(), state.WorkDir))
		}
		return fmt.Sprintf("[Executor switched to %s (Light Sandbox — source: %s, workdir: %s, mounts: %s)]", state.Label, state.Source, state.WorkDir, formatMountList(state.Mounts(), state.WorkDir))
	case state.IsRemote:
		platform := strings.TrimSpace(state.OS + " " + state.Arch)
		if platform != "" {
			return fmt.Sprintf("[Executor switched to %s (%s, workdir: %s)]", state.Label, platform, state.WorkDir)
		}
		return fmt.Sprintf("[Executor switched to %s (workdir: %s)]", state.Label, state.WorkDir)
	default:
		return fmt.Sprintf("[Executor switched to local (workdir: %s)]", state.WorkDir)
	}
}

func executorSwitchNotice(state ExecutorState) string {
	switch {
	case state.Kind == executor.KindLightSandbox:
		target := "Light Sandbox " + state.Label
		if strings.HasSuffix(strings.TrimSpace(state.Label), "(Light Sandbox)") {
			target = state.Label
		}
		return fmt.Sprintf("[System notice: Execution environment switched to %s (source: %s, working directory: %s, mounted host paths: %s). Workspace tools (read, write_file, edit_file, append_file, delete_file, glob_search, find, grep, git, bash) now execute inside this Podman sandbox container with 1:1 host path mounts; paths marked (ro) are read-only; use golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill for local harness inspection.]", target, state.Source, state.WorkDir, formatMountList(state.Mounts(), state.WorkDir))
	case state.IsRemote:
		return fmt.Sprintf("[System notice: Execution environment switched to %s (%s %s, working directory: %s). Workspace tools (read, write_file, edit_file, append_file, delete_file, glob_search, find, grep, git, bash) now execute in this environment; use golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill for local harness inspection.]", state.Label, state.OS, state.Arch, state.WorkDir)
	default:
		return fmt.Sprintf("[System notice: Execution environment switched to local (working directory: %s). Workspace tools now execute on the local machine.]", state.WorkDir)
	}
}
