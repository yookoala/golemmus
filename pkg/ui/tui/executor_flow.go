package tui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// hubExecutorDefaultWorkDir is the starting remote path when a profile has no
// remembered work directory.
const hubExecutorDefaultWorkDir = "~/"

type executorFlowState struct {
	token   string
	profile db.RemoteExecutorProfile
	hub     HubClient
	saved   bool
}

type executorDirectoriesResultMsg struct {
	token       string
	prefix      string
	directories []string
	exact       bool
	err         error
}

// executorHubOperationResultMsg carries one executors_connect or
// executors_create outcome for the hub flow. NeedsWorkDir routes into the
// work-directory step; a ready executor routes straight into the switch.
type executorHubOperationResultMsg struct {
	token   string
	profile db.RemoteExecutorProfile
	op      wire.ExecutorsOpResult
	err     error
}

// executorHubSwitchResultMsg carries one executor_switch outcome; the hub
// reports the target runtime's resulting executor state.
type executorHubSwitchResultMsg struct {
	token string
	state wire.ExecutorSwitchResult
	err   error
}

type sandboxLocalPathsResultMsg struct {
	prefix      string
	suggestions []string
	exact       bool
	isDir       bool
	err         error
}

type sandboxStartResultMsg struct {
	result wire.SandboxStartResult
	err    error
}

type sandboxCancelResultMsg struct {
	err error
}

func (m *BasicStateModel) hasActiveSubagents() bool {
	if m.GlobalState.HasRunningSubagents() {
		return true
	}
	active, ok := m.Agent.(interface{ HasActiveSubagents() bool })
	return ok && active.HasActiveSubagents()
}

func (m *BasicStateModel) openExecutorsPopup() (BasicStateModel, tea.Cmd) {
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.DirBrowserVisible = false
	m.RenamePromptVisible = false
	if m.GlobalState.isSandboxInitiating() {
		m.ensureConversation()
		m.Conversation.AppendError(errors.New("cannot switch executor while a sandbox is starting"))
		m.SessionError = "Cannot switch executor while a sandbox is starting"
		m.OutputBox.Refresh()
		m.syncViewedTab(time.Now())
		return *m, nil
	}
	if m.hasActiveSubagents() {
		m.ensureConversation()
		m.Conversation.AppendError(errors.New("cannot switch executor while subagents are running"))
		m.SessionError = "Cannot switch executor while subagents are running"
		m.OutputBox.Refresh()
		m.syncViewedTab(time.Now())
		return *m, nil
	}
	hub, ok := m.hubClient()
	if !ok {
		m.appendExecutorError(errors.New("remote executors require a hub connection"))
		return *m, nil
	}
	list, err := hub.ExecutorsList()
	if err != nil {
		m.ensureConversation()
		m.Conversation.AppendError(fmt.Errorf("load hub executor overview: %w", err))
		m.OutputBox.Refresh()
		return *m, nil
	}
	m.ExecutorsPopup = component.NewExecutorsPopupModel(
		executorProfilesFromDTO(list.Profiles),
		m.effectiveExecutorID(),
		executorHostHintsFromDTO(list.Hints),
	)
	m.ExecutorsPopup.SetAllowLocal(list.AllowLocal)
	m.ExecutorsPopup.SetSandboxProfiles(sandboxProfilesFromDTO(list.SandboxProfiles), "")
	m.sessionSandbox = list.SessionSandbox
	m.ExecutorsPopupVisible = true
	m.Focus = FocusExecutorsPopup
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.enterAltScreenOverlayCmd()
}

func (m *BasicStateModel) closeExecutorsPopup() (BasicStateModel, tea.Cmd) {
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	m.executorFlow = nil
	m.sessionSandbox = nil
	return *m, tea.Batch(m.exitAltScreenOverlayCmd(), m.InputBox.Focus())
}

func (m *BasicStateModel) startExecutorConnection(profile db.RemoteExecutorProfile) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		return m.executorConnectionFailed(errors.New("remote executors require a hub connection"))
	}
	token := uuid.NewString()
	saved := false
	for _, savedProfile := range m.ExecutorsPopup.Profiles {
		if savedProfile.ID == profile.ID {
			saved = true
			break
		}
	}
	m.executorFlow = &executorFlowState{token: token, profile: profile, hub: hub, saved: saved}
	m.ExecutorsPopup.Mode = component.ExecutorsModeConnecting
	m.ExecutorsPopup.ConnectingLabel = profile.Label()
	m.ExecutorsPopup.Status = "Connecting to " + profile.Label() + "..."
	return *m, func() tea.Msg {
		if !saved {
			// An ad-hoc setup host has no hub profile yet: the hub dials it
			// through the dirs and create RPCs, so the flow goes straight to
			// the work-directory step.
			return executorHubOperationResultMsg{token: token, profile: profile, op: wire.ExecutorsOpResult{
				Executor:     wire.ExecutorSummary{Label: profile.Label(), Host: profile.Host, User: profile.User, Nickname: profile.Nickname},
				NeedsWorkDir: true,
			}}
		}
		op, err := hub.ExecutorsConnect(profile.ID)
		return executorHubOperationResultMsg{token: token, profile: profile, op: op, err: err}
	}
}

func (m *BasicStateModel) handleExecutorHubOperationResult(msg executorHubOperationResultMsg) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.token != msg.token {
		return *m, nil
	}
	if msg.err != nil {
		return m.executorConnectionFailed(fmt.Errorf("connect remote executor: %w", msg.err))
	}
	if msg.op.NeedsWorkDir {
		return m.openExecutorWorkDirOverHub(msg.profile)
	}
	return m.switchExecutorOverHub(msg.op.Executor)
}

func (m *BasicStateModel) openExecutorWorkDirOverHub(profile db.RemoteExecutorProfile) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.hub == nil {
		return m.executorConnectionFailed(errors.New("hub executor connection is unavailable"))
	}
	if profile.LastWorkDir == "" {
		profile.LastWorkDir = hubExecutorDefaultWorkDir
	}
	flow.profile = profile
	m.ExecutorsPopup.SetWorkingDirectory(profile)
	m.ExecutorsPopup.ConnectingLabel = profile.Label()
	return *m, queryExecutorDirectoriesOverHub(flow.token, flow.hub, profile, profile.LastWorkDir)
}

func (m *BasicStateModel) queryExecutorDirectories(prefix string) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.hub == nil {
		return *m, nil
	}
	return *m, queryExecutorDirectoriesOverHub(flow.token, flow.hub, flow.profile, prefix)
}

func queryExecutorDirectoriesOverHub(token string, hub HubClient, profile db.RemoteExecutorProfile, prefix string) tea.Cmd {
	return func() tea.Msg {
		result, err := hub.ExecutorsDirs(wire.ExecutorsDirsParams{
			ExecutorID: profile.ID, Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile, Nickname: profile.Nickname, Prefix: prefix,
		})
		return executorDirectoriesResultMsg{token: token, prefix: prefix, directories: result.Directories, exact: result.ExactExists, err: err}
	}
}

func (m *BasicStateModel) handleExecutorDirectoriesResult(msg executorDirectoriesResultMsg) (BasicStateModel, tea.Cmd) {
	if m.executorFlow == nil || m.executorFlow.token != msg.token || !m.ExecutorsPopupVisible || m.ExecutorsPopup.WorkDir != msg.prefix {
		return *m, nil
	}
	if msg.err != nil {
		m.appendExecutorError(fmt.Errorf("list remote directories: %w", msg.err))
		return *m, nil
	}
	m.ExecutorsPopup.SetDirectories(msg.directories, msg.exact)
	return *m, nil
}

func (m *BasicStateModel) chooseExecutorWorkDir(choice component.ExecutorsPopupWorkDirChosenMsg) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.hub == nil || strings.TrimSpace(choice.Path) == "" {
		return *m, nil
	}
	token, profile, hubClient, saved := flow.token, flow.profile, flow.hub, flow.saved
	return *m, func() tea.Msg {
		params := wire.ExecutorsCreateParams{WorkDir: choice.Path, CreateIfMissing: choice.CreateIfMissing}
		if saved {
			params.ProfileID = profile.ID
		} else {
			params.Host, params.User, params.KeyFile, params.Nickname = profile.Host, profile.User, profile.KeyFile, profile.Nickname
		}
		op, err := hubClient.ExecutorsCreate(params)
		return executorHubOperationResultMsg{token: token, profile: profile, op: op, err: err}
	}
}

// switchExecutorOverHub binds the hub-side executor onto the target runtime
// (the hub keys the remote credential and composes the executor state itself).
func (m *BasicStateModel) switchExecutorOverHub(summary wire.ExecutorSummary) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.hub == nil {
		return m.executorConnectionFailed(errors.New("hub executor connection is unavailable"))
	}
	token, hub := flow.token, flow.hub
	return *m, func() tea.Msg {
		state, err := hub.ExecutorSwitch(summary.ID)
		return executorHubSwitchResultMsg{token: token, state: state, err: err}
	}
}

func (m *BasicStateModel) handleExecutorHubSwitchResult(msg executorHubSwitchResultMsg) (BasicStateModel, tea.Cmd) {
	flow := m.executorFlow
	if flow == nil || flow.token != msg.token {
		return *m, nil
	}
	if msg.err != nil {
		return m.executorConnectionFailed(fmt.Errorf("switch remote executor: %w", msg.err))
	}
	state := msg.state.State
	if state.ID == "" {
		state.ID, state.Label = "local", "local"
	}
	m.ExecutorID, m.ExecutorLabel = state.ID, state.Label
	m.normalizeExecutorState()
	if m.ActiveTabID != "" && m.ActiveSubagentTab() == nil {
		m.ActiveTabID = ""
		m.bindActiveConversation(true)
	}
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	m.executorFlow = nil
	m.updateTurnStatus(time.Now())
	return *m, tea.Batch(m.exitAltScreenOverlayCmd(), m.InputBox.Focus())
}

func (m *BasicStateModel) switchToLocalExecutor() (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		return m.executorConnectionFailed(errors.New("remote executors require a hub connection"))
	}
	token := uuid.NewString()
	m.executorFlow = &executorFlowState{token: token, hub: hub}
	return *m, func() tea.Msg {
		state, err := hub.ExecutorSwitch("local")
		return executorHubSwitchResultMsg{token: token, state: state, err: err}
	}
}

func (m *BasicStateModel) deleteExecutorProfile(profileID string) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		return *m, nil
	}
	if err := hub.ExecutorsDelete(profileID); err != nil {
		m.appendExecutorError(fmt.Errorf("delete remote executor profile: %w", err))
		return *m, nil
	}
	list, err := hub.ExecutorsList()
	if err != nil {
		m.appendExecutorError(fmt.Errorf("refresh remote executor profiles: %w", err))
		return *m, nil
	}
	m.ExecutorsPopup.SetProfiles(executorProfilesFromDTO(list.Profiles))
	return *m, nil
}

func (m *BasicStateModel) executorConnectionFailed(err error) (BasicStateModel, tea.Cmd) {
	m.executorFlow = nil
	m.appendExecutorError(err)
	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	return *m, tea.Batch(m.exitAltScreenOverlayCmd(), m.InputBox.Focus())
}

func (m *BasicStateModel) appendExecutorError(err error) {
	m.ensureConversation()
	m.Conversation.AppendError(err)
	m.SessionError = "Remote executor operation failed"
	m.OutputBox.Refresh()
	m.updateTurnStatus(time.Now())
}

func executorProfilesFromDTO(profiles []wire.ExecutorProfileInfo) []db.RemoteExecutorProfile {
	converted := make([]db.RemoteExecutorProfile, 0, len(profiles))
	for _, profile := range profiles {
		converted = append(converted, db.RemoteExecutorProfile{
			ID: profile.ID, Host: profile.Host, User: profile.User, KeyFile: profile.KeyFile,
			Nickname: profile.Nickname, LastWorkDir: profile.LastWorkDir,
		})
	}
	return converted
}

func executorHostHintsFromDTO(hints []wire.ExecutorHostHint) []ssh.HostEntry {
	converted := make([]ssh.HostEntry, 0, len(hints))
	for _, hint := range hints {
		converted = append(converted, ssh.HostEntry{
			Alias: hint.Alias, HostName: hint.HostName, User: hint.User, IdentityFile: hint.IdentityFile,
		})
	}
	return converted
}

func sandboxProfilesFromDTO(profiles []wire.SandboxProfileInfo) []db.LightSandboxProfile {
	converted := make([]db.LightSandboxProfile, 0, len(profiles))
	for _, p := range profiles {
		converted = append(converted, db.LightSandboxProfile{
			ID:                p.ID,
			Name:              p.Name,
			SourceType:        db.LightSandboxSourceType(p.SourceType),
			ImageRef:          p.ImageRef,
			ContainerfilePath: p.ContainerfilePath,
		})
	}
	return converted
}

func sandboxProfileFromDTO(p wire.SandboxProfileInfo) db.LightSandboxProfile {
	return db.LightSandboxProfile{
		ID:                p.ID,
		Name:              p.Name,
		SourceType:        db.LightSandboxSourceType(p.SourceType),
		ImageRef:          p.ImageRef,
		ContainerfilePath: p.ContainerfilePath,
	}
}

func (m *BasicStateModel) createSandboxProfile(msg component.ExecutorsPopupCreateSandboxMsg) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		m.ExecutorsPopup.SetValidationError("light sandbox requires a hub connection")
		return *m, nil
	}
	created, err := hub.SandboxProfileCreate(wire.SandboxProfileCreateParams{
		Name:              msg.Name,
		SourceType:        string(msg.SourceType),
		ImageRef:          msg.ImageRef,
		ContainerfilePath: msg.ContainerfilePath,
	})
	if err != nil {
		m.ExecutorsPopup.SetValidationError(err.Error())
		return *m, nil
	}
	if list, listErr := hub.ExecutorsList(); listErr == nil {
		m.ExecutorsPopup.SetSandboxProfiles(sandboxProfilesFromDTO(list.SandboxProfiles), "")
		m.sessionSandbox = list.SessionSandbox
	}
	return m.openSandboxMounts(sandboxProfileFromDTO(created))
}

func (m *BasicStateModel) selectSandboxProfile(profile db.LightSandboxProfile) (BasicStateModel, tea.Cmd) {
	return m.openSandboxMounts(profile)
}

func (m *BasicStateModel) openSandboxMounts(profile db.LightSandboxProfile) (BasicStateModel, tea.Cmd) {
	workDir := strings.TrimSpace(m.SessionDirectory)
	if workDir == "" {
		if hub, ok := m.hubClient(); ok {
			workDir = strings.TrimSpace(hub.SessionDirectory())
		}
	}
	var mounts []db.SandboxMount
	if m.sessionSandbox != nil && m.sessionSandbox.ProfileID == profile.ID {
		if strings.TrimSpace(m.sessionSandbox.WorkDir) != "" {
			workDir = m.sessionSandbox.WorkDir
		}
		for _, mnt := range m.sessionSandbox.Mounts {
			mounts = append(mounts, db.SandboxMount{Path: mnt.Path, ReadOnly: mnt.ReadOnly})
		}
	}
	m.ExecutorsPopup.OpenSandboxMounts(profile, workDir, mounts)
	return *m, nil
}

func (m *BasicStateModel) deleteSandboxProfile(profileID string) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		return *m, nil
	}
	if err := hub.SandboxProfileDelete(profileID); err != nil {
		m.appendExecutorError(fmt.Errorf("delete light sandbox profile: %w", err))
		return *m, nil
	}
	list, err := hub.ExecutorsList()
	if err != nil {
		m.appendExecutorError(fmt.Errorf("refresh light sandbox profiles: %w", err))
		return *m, nil
	}
	m.ExecutorsPopup.SetSandboxProfiles(sandboxProfilesFromDTO(list.SandboxProfiles), "")
	m.sessionSandbox = list.SessionSandbox
	return *m, nil
}

func (m *BasicStateModel) querySandboxLocalPaths(msg component.ExecutorsPopupLocalPathQueryMsg) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		return *m, nil
	}
	prefix := msg.Prefix
	dirsOnly := msg.DirsOnly
	return *m, func() tea.Msg {
		res, err := hub.SandboxLocalPaths(wire.SandboxLocalPathsParams{
			Prefix:   prefix,
			DirsOnly: dirsOnly,
		})
		return sandboxLocalPathsResultMsg{
			prefix:      prefix,
			suggestions: res.Suggestions,
			exact:       res.ExactExists,
			isDir:       res.IsDir,
			err:         err,
		}
	}
}

func (m *BasicStateModel) handleSandboxLocalPathsResult(msg sandboxLocalPathsResultMsg) (BasicStateModel, tea.Cmd) {
	if !m.ExecutorsPopupVisible || msg.err != nil {
		return *m, nil
	}
	m.ExecutorsPopup.SetLocalPathSuggestions(msg.prefix, msg.suggestions, msg.exact, msg.isDir)
	return *m, nil
}

func (m *BasicStateModel) validateSandboxLocalPath(msg component.ExecutorsPopupValidateLocalPathMsg) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		m.ExecutorsPopup.SetValidationError("light sandbox requires a hub connection")
		return *m, nil
	}
	res, err := hub.SandboxValidatePath(wire.SandboxValidatePathParams{
		RawPath:  msg.RawPath,
		DirsOnly: msg.DirsOnly,
	})
	if err != nil {
		m.ExecutorsPopup.SetValidationError(err.Error())
		return *m, nil
	}
	m.ExecutorsPopup.ApplyValidatedMountPath(db.SandboxMount{Path: res.ResolvedPath, ReadOnly: msg.ReadOnly}, msg.EditIndex)
	return *m, nil
}

func (m *BasicStateModel) finishSandboxSelection(msg component.ExecutorsPopupFinishSandboxMsg) (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok {
		return m.executorConnectionFailed(errors.New("light sandbox requires a hub connection"))
	}
	if m.hasActiveSubagents() {
		return m.executorConnectionFailed(errors.New("cannot switch executor while subagents are running"))
	}

	mounts := make([]wire.SandboxMountDTO, 0, len(msg.Mounts))
	for _, mnt := range msg.Mounts {
		mounts = append(mounts, wire.SandboxMountDTO{Path: mnt.Path, ReadOnly: mnt.ReadOnly})
	}
	params := wire.SandboxStartParams{
		ProfileID: msg.Profile.ID,
		WorkDir:   msg.WorkDir,
		Mounts:    mounts,
	}

	m.ExecutorsPopupVisible = false
	m.Focus = FocusInputBox
	m.executorFlow = nil
	m.sessionSandbox = nil

	runtime := m.ensureRuntime()
	runtime.sandboxInitiating = true
	runtime.sandboxInitID = ""
	m.updateTurnStatus(time.Now())

	startCmd := func() tea.Msg {
		res, err := hub.SandboxStart(params)
		return sandboxStartResultMsg{result: res, err: err}
	}
	return *m, tea.Batch(m.exitAltScreenOverlayCmd(), m.InputBox.Focus(), startCmd, m.GlobalState.ensureActivityTick())
}

func (m *BasicStateModel) handleSandboxStartResult(msg sandboxStartResultMsg) (BasicStateModel, tea.Cmd) {
	runtime := m.ensureRuntime()
	if msg.err != nil {
		runtime.sandboxInitiating = false
		runtime.sandboxInitID = ""
		m.appendExecutorError(fmt.Errorf("start light sandbox: %w", msg.err))
		return *m, nil
	}
	if runtime.sandboxInitiating && runtime.sandboxInitID == "" {
		runtime.sandboxInitID = msg.result.InitID
	}
	m.updateTurnStatus(time.Now())
	return *m, m.GlobalState.ensureActivityTick()
}

func (m *BasicStateModel) cancelSandboxInitiation() (BasicStateModel, tea.Cmd) {
	hub, ok := m.hubClient()
	if !ok || !m.GlobalState.isSandboxInitiating() {
		return *m, nil
	}
	return *m, func() tea.Msg {
		return sandboxCancelResultMsg{err: hub.SandboxCancel()}
	}
}

func (m *BasicStateModel) handleSandboxCancelResult(msg sandboxCancelResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.appendExecutorError(fmt.Errorf("cancel light sandbox: %w", msg.err))
	}
	return *m, nil
}
