package agent

import (
	"errors"
	"fmt"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/executor"
)

var ErrSubagentsRunning = errors.New("cannot switch executor while subagents are running")

// ExecutorState describes the active workspace execution environment.
type ExecutorState struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	IsRemote bool   `json:"is_remote"`
	Host     string `json:"host,omitempty"`
	User     string `json:"user,omitempty"`
	OS       string `json:"os,omitempty"`
	Arch     string `json:"arch,omitempty"`
	WorkDir  string `json:"work_dir"`
}

// ActiveExecutorState returns the active executor's public identity.
func (a *Agent) ActiveExecutorState() ExecutorState {
	active := a.spec.ActiveExecutor()
	if active == nil {
		active = executor.NewLocalExecutor(a.spec.LocalWorkDir())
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
		ID: identity.ID, Label: identity.Label, IsRemote: identity.IsRemote,
		Host: identity.Host, User: identity.User, OS: identity.OS, Arch: identity.Arch,
		WorkDir: identity.WorkDir,
	}
}

// ActiveExecutor returns the currently configured workspace executor.
func (a *Agent) ActiveExecutor() executor.Executor {
	if active := a.spec.ActiveExecutor(); active != nil {
		return active
	}
	return executor.NewLocalExecutor(a.spec.LocalWorkDir())
}

// LocalSessionKey returns the persistent local session key when available, or
// this agent's stable runtime ID when no persisted session has been selected.
func (a *Agent) LocalSessionKey() string { return a.spec.ID().String() }

// HasActiveSubagents reports whether any direct or nested subagent is running
// or waiting for a descendant.
func (a *Agent) HasActiveSubagents() bool {
	return a != nil && a.subagents != nil && a.subagents.HasActiveSubagents()
}

// SwitchExecutor changes the workspace execution environment.
func (a *Agent) SwitchExecutor(next executor.Executor) error {
	if a.HasActiveSubagents() {
		return ErrSubagentsRunning
	}
	if next == nil {
		next = executor.NewLocalExecutor(a.spec.LocalWorkDir())
	}
	previous := a.ActiveExecutorState()
	identity := next.Identity()
	if identity.ID == "" {
		return fmt.Errorf("executor ID must not be empty")
	}
	if identity.Label == "" {
		identity.Label = identity.ID
	}
	if identity.IsRemote && identity.WorkDir == "" {
		return fmt.Errorf("remote executor work directory must not be empty")
	}
	if !identity.IsRemote {
		identity.WorkDir = a.spec.LocalWorkDir()
	}
	if identity.WorkDir != next.Identity().WorkDir {
		next = executorWithIdentity{Executor: next, identity: identity}
	}
	changed := previous.ID != identity.ID || previous.WorkDir != identity.WorkDir
	a.spec.setExecutor(next)
	if identity.IsRemote {
		a.tools.SetExecutor(next)
	} else {
		a.tools.SetExecutor(nil)
	}
	a.sess.SetSystemPrompt(a.spec.ComposedSystemPrompt())
	state := a.ActiveExecutorState()
	if changed {
		if a.sess.HasUserTurns() {
			a.sess.Append(llms.TextParts(llms.ChatMessageTypeSystem, executorSwitchNotice(state)))
		}
		a.events.EmitStandalone(&Event{Kind: EventKindExecutorState, ExecutorState: &state})
	}
	return nil
}

type executorWithIdentity struct {
	executor.Executor
	identity executor.Identity
}

func (e executorWithIdentity) Identity() executor.Identity { return e.identity }

func executorSwitchNotice(state ExecutorState) string {
	if !state.IsRemote {
		return fmt.Sprintf("[System notice: Execution environment switched to local (working directory: %s). Workspace tools now execute on the local machine.]", state.WorkDir)
	}
	return fmt.Sprintf("[System notice: Execution environment switched to %s (%s %s, working directory: %s). Workspace tools (read, write_file, edit_file, append_file, delete_file, glob_search, find, grep, git, bash) now execute in this environment; use golemmus_models, golemmus_agents, golemmus_agents_md, list_skills, and skill for local harness inspection.]", state.Label, state.OS, state.Arch, state.WorkDir)
}
