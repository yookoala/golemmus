package component

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
)

type ExecutorsPopupMode int

const (
	ExecutorsModeSelect ExecutorsPopupMode = iota
	ExecutorsModeSetup
	ExecutorsModeConnecting
	ExecutorsModeWorkDir
	ExecutorsModeConfirmCreateDir
	ExecutorsModeCreateSandbox
	ExecutorsModeSandboxMounts
	ExecutorsModeSandboxPathAction
	ExecutorsModeSandboxEditPath
)

type ExecutorOptionItem struct {
	ID                    string
	Label                 string
	Description           string
	IsLocal               bool
	IsSandbox             bool
	IsCreateSandboxAction bool
	IsSetupAction         bool
	Selected              bool
	Profile               db.RemoteExecutorProfile
	SandboxProfile        db.LightSandboxProfile
}

type ExecutorsPopupSelectLocalMsg struct{}
type ExecutorsPopupConnectProfileMsg struct{ Profile db.RemoteExecutorProfile }
type ExecutorsPopupDeleteProfileMsg struct{ ProfileID string }
type ExecutorsPopupStartSetupConnectMsg struct{ Host, User, KeyFile, Nickname string }
type ExecutorsPopupWorkDirQueryMsg struct{ Prefix string }
type ExecutorsPopupWorkDirChosenMsg struct {
	Path            string
	CreateIfMissing bool
}
type ExecutorsPopupCreateSandboxMsg struct {
	Name              string
	SourceType        db.LightSandboxSourceType
	ImageRef          string
	ContainerfilePath string
}
type ExecutorsPopupSelectSandboxMsg struct {
	Profile db.LightSandboxProfile
}
type ExecutorsPopupDeleteSandboxMsg struct {
	ProfileID string
}
type ExecutorsPopupLocalPathQueryMsg struct {
	Prefix   string
	DirsOnly bool
}
type ExecutorsPopupValidateLocalPathMsg struct {
	RawPath   string
	ReadOnly  bool
	EditIndex int
	DirsOnly  bool
}
type ExecutorsPopupFinishSandboxMsg struct {
	Profile db.LightSandboxProfile
	WorkDir string
	Mounts  []db.SandboxMount
}
type ExecutorsPopupCloseMsg struct{}

const (
	executorsPopupWidth  = 64
	executorsPopupHeight = 16
)

type ExecutorsPopupModel struct {
	AllowLocal           bool
	Profiles             []db.RemoteExecutorProfile
	LightSandboxProfiles []db.LightSandboxProfile
	SSHHosts             []ssh.HostEntry
	ActiveID             string
	Mode                 ExecutorsPopupMode
	Width                int
	Height               int
	Hostname             string
	User                 string
	KeyFile              string
	Nickname             string
	WorkDir              string
	Directories          []string
	ExactExists          bool
	ConnectingLabel      string
	Status               string
	ValidationError      string

	SandboxSourceType    db.LightSandboxSourceType
	SandboxProfile       db.LightSandboxProfile
	SandboxWorkDir       string
	SandboxMounts        []db.SandboxMount
	SandboxEditIndex     int
	SandboxEditReadOnly  bool
	SandboxEditDirsOnly  bool
	LocalPathPrefix      string
	LocalPathSuggestions []string
	LocalPathExactExists bool
	LocalPathIsDir       bool

	selected              int
	first                 int
	directorySelection    int
	directoryFirst        int
	field                 int
	hint                  int
	confirm               int
	sandboxCreateField    int
	sandboxMountSelected  int
	sandboxMountFirst     int
	sandboxActionTarget   int
	sandboxActionSelected int
	sandboxEditField      int
	localPathHint         int
	inputHost             textinput.Model
	inputUser             textinput.Model
	inputKey              textinput.Model
	inputNick             textinput.Model
	inputDir              textinput.Model
	inputSandboxImage     textinput.Model
	inputContainerfile    textinput.Model
	inputSandboxName      textinput.Model
	inputMountPath        textinput.Model
}

func NewExecutorsPopupModel(profiles []db.RemoteExecutorProfile, activeID string, sshHosts []ssh.HostEntry) ExecutorsPopupModel {
	model := ExecutorsPopupModel{
		AllowLocal:        true,
		Profiles:          append([]db.RemoteExecutorProfile(nil), profiles...),
		SSHHosts:          append([]ssh.HostEntry(nil), sshHosts...),
		ActiveID:          activeID,
		Width:             executorsPopupWidth,
		Height:            executorsPopupHeight,
		hint:              -1,
		localPathHint:     -1,
		SandboxEditIndex:  -1,
		SandboxSourceType: db.SandboxSourceImage,
		ConnectingLabel:   "remote executor",
	}
	model.inputHost = newExecutorsInput("Hostname", true)
	model.inputUser = newExecutorsInput("Optional user", false)
	model.inputKey = newExecutorsInput("Optional keyfile", false)
	model.inputNick = newExecutorsInput("Optional nickname", false)
	model.inputDir = newExecutorsInput("Remote working directory", true)
	model.inputSandboxImage = newExecutorsInput("e.g. ghcr.io/org/go-dev:latest", false)
	model.inputContainerfile = newExecutorsInput("Path to Containerfile / Dockerfile", false)
	model.inputSandboxName = newExecutorsInput("e.g. Go Development", false)
	model.inputMountPath = newExecutorsInput("Host directory or file path (~ or $HOME)", false)
	for i, option := range model.Options() {
		if option.ID == activeID {
			model.selected = i
			break
		}
	}
	model.keepSelectionVisible()
	return model
}

func newExecutorsInput(placeholder string, focused bool) textinput.Model {
	input := textinput.New()
	input.Placeholder = placeholder
	input.CharLimit = 1024
	if focused {
		input.Focus()
	} else {
		input.Blur()
	}
	return input
}

func (m ExecutorsPopupModel) Options() []ExecutorOptionItem {
	var options []ExecutorOptionItem
	if m.AllowLocal {
		options = append(options, ExecutorOptionItem{ID: "local", Label: "local", Description: "Run tools on this machine", IsLocal: true, Selected: m.ActiveID == "local"})
	}
	for _, sp := range m.LightSandboxProfiles {
		options = append(options, ExecutorOptionItem{
			ID:             sp.ID,
			Label:          sp.Label(),
			IsSandbox:      true,
			Selected:       sp.ID == m.ActiveID,
			SandboxProfile: sp,
		})
	}
	for _, profile := range m.Profiles {
		options = append(options, ExecutorOptionItem{ID: profile.ID, Label: profile.Label(), Selected: profile.ID == m.ActiveID, Profile: profile})
	}
	options = append(options,
		ExecutorOptionItem{ID: "create_sandbox", Label: "+ Create new light sandbox executor", IsCreateSandboxAction: true},
		ExecutorOptionItem{ID: "setup", Label: "+ Setup remote executor", IsSetupAction: true},
	)
	return options
}

// SetAllowLocal controls whether the local hub host executor option is shown.
func (m *ExecutorsPopupModel) SetAllowLocal(allow bool) {
	m.AllowLocal = allow
	options := m.Options()
	m.selected = 0
	for i, option := range options {
		if option.ID == m.ActiveID {
			m.selected = i
			break
		}
	}
	m.keepSelectionVisible()
}

// SetProfiles replaces the saved profile history while preserving a valid selection.
func (m *ExecutorsPopupModel) SetProfiles(profiles []db.RemoteExecutorProfile) {
	previousID := ""
	if options := m.Options(); m.selected >= 0 && m.selected < len(options) {
		previousID = options[m.selected].ID
	}
	m.Profiles = append([]db.RemoteExecutorProfile(nil), profiles...)
	options := m.Options()
	for index, option := range options {
		if option.ID == previousID {
			m.selected = index
			m.keepSelectionVisible()
			return
		}
	}
	m.selected = min(m.selected, max(0, len(options)-1))
	m.keepSelectionVisible()
}

// SetSandboxProfiles replaces the saved Light Sandbox profiles, returns to
// ExecutorsModeSelect if creating a sandbox, and highlights selectID when found.
func (m *ExecutorsPopupModel) SetSandboxProfiles(profiles []db.LightSandboxProfile, selectID string) {
	previousID := ""
	if options := m.Options(); m.selected >= 0 && m.selected < len(options) {
		previousID = options[m.selected].ID
	}
	m.LightSandboxProfiles = append([]db.LightSandboxProfile(nil), profiles...)
	m.ValidationError = ""
	if m.Mode == ExecutorsModeCreateSandbox {
		m.Mode = ExecutorsModeSelect
	}
	options := m.Options()
	targetID := selectID
	if targetID == "" {
		targetID = previousID
	}
	for index, option := range options {
		if targetID != "" && option.ID == targetID {
			m.selected = index
			m.keepSelectionVisible()
			return
		}
	}
	for index, option := range options {
		if previousID != "" && option.ID == previousID {
			m.selected = index
			m.keepSelectionVisible()
			return
		}
	}
	m.selected = min(m.selected, max(0, len(options)-1))
	m.keepSelectionVisible()
}

// OpenSandboxMounts enters ExecutorsModeSandboxMounts for profile, ensuring
// workDir is placed at row 0 as the session working directory mount.
func (m *ExecutorsPopupModel) OpenSandboxMounts(profile db.LightSandboxProfile, workDir string, mounts []db.SandboxMount) {
	m.SandboxProfile = profile
	normalized := make([]db.SandboxMount, 0, max(1, len(mounts)+1))
	if len(mounts) == 0 {
		normalized = append(normalized, db.SandboxMount{Path: workDir, ReadOnly: false})
	} else {
		workIdx := -1
		for i, mnt := range mounts {
			if workDir != "" && mnt.Path == workDir {
				workIdx = i
				break
			}
		}
		if workIdx >= 0 {
			normalized = append(normalized, mounts[workIdx])
			for i, mnt := range mounts {
				if i != workIdx {
					normalized = append(normalized, mnt)
				}
			}
		} else if workDir != "" {
			normalized = append(normalized, db.SandboxMount{Path: workDir, ReadOnly: false})
			normalized = append(normalized, mounts...)
		} else {
			normalized = append(normalized, mounts...)
		}
	}
	m.SandboxMounts = normalized
	if len(m.SandboxMounts) > 0 {
		m.SandboxWorkDir = m.SandboxMounts[0].Path
	} else {
		m.SandboxWorkDir = workDir
	}
	m.Mode = ExecutorsModeSandboxMounts
	m.sandboxMountSelected = 0
	m.sandboxMountFirst = 0
	m.ValidationError = ""
}

// SetLocalPathSuggestions updates local filesystem completion candidates for
// Containerfile or mount path inputs.
func (m *ExecutorsPopupModel) SetLocalPathSuggestions(prefix string, suggestions []string, exactExists, isDir bool) {
	m.LocalPathPrefix = prefix
	m.LocalPathSuggestions = append([]string(nil), suggestions...)
	m.LocalPathExactExists = exactExists
	m.LocalPathIsDir = isDir
	vis := m.visibleLocalPathSuggestions()
	if m.localPathHint >= len(vis) {
		m.localPathHint = len(vis) - 1
	}
}

// ApplyValidatedMountPath commits a validated host mount path back into the
// mount list and returns to ExecutorsModeSandboxMounts.
func (m *ExecutorsPopupModel) ApplyValidatedMountPath(mount db.SandboxMount, editIndex int) {
	if editIndex >= 0 && editIndex < len(m.SandboxMounts) {
		dup := -1
		for i, cur := range m.SandboxMounts {
			if i != editIndex && cur.Path == mount.Path {
				dup = i
				break
			}
		}
		switch {
		case dup < 0:
			m.SandboxMounts[editIndex] = mount
			if editIndex == 0 {
				m.SandboxWorkDir = mount.Path
			}
			m.sandboxMountSelected = editIndex
		case editIndex == 0:
			m.SandboxMounts[0] = mount
			m.SandboxWorkDir = mount.Path
			m.SandboxMounts = append(m.SandboxMounts[:dup], m.SandboxMounts[dup+1:]...)
			m.sandboxMountSelected = 0
		case dup < editIndex:
			m.SandboxMounts[dup] = mount
			if dup == 0 {
				m.SandboxWorkDir = mount.Path
			}
			m.SandboxMounts = append(m.SandboxMounts[:editIndex], m.SandboxMounts[editIndex+1:]...)
			m.sandboxMountSelected = dup
		default:
			m.SandboxMounts[editIndex] = mount
			m.SandboxMounts = append(m.SandboxMounts[:dup], m.SandboxMounts[dup+1:]...)
			m.sandboxMountSelected = editIndex
		}
	} else {
		existing := -1
		for i, cur := range m.SandboxMounts {
			if cur.Path == mount.Path {
				existing = i
				break
			}
		}
		if existing >= 0 {
			m.SandboxMounts[existing] = mount
			if existing == 0 {
				m.SandboxWorkDir = mount.Path
			}
			m.sandboxMountSelected = existing
		} else {
			m.SandboxMounts = append(m.SandboxMounts, mount)
			m.sandboxMountSelected = len(m.SandboxMounts) - 1
		}
	}
	m.ValidationError = ""
	m.Mode = ExecutorsModeSandboxMounts
	m.keepSandboxMountSelectionVisible()
}

// SetValidationError displays an inline validation message inside the active
// popup mode without closing the modal.
func (m *ExecutorsPopupModel) SetValidationError(message string) {
	m.ValidationError = strings.TrimSpace(message)
}

// ActiveLocalPathInput returns the current prefix of an active local-path input
// field so stale asynchronous suggestion results can be ignored.
func (m ExecutorsPopupModel) ActiveLocalPathInput() (string, bool) {
	switch m.Mode {
	case ExecutorsModeCreateSandbox:
		if m.SandboxSourceType == db.SandboxSourceContainerfile {
			return m.inputContainerfile.Value(), true
		}
	case ExecutorsModeSandboxEditPath:
		return m.inputMountPath.Value(), true
	}
	return "", false
}

func (m ExecutorsPopupModel) FocusedField() string {
	return []string{"hostname", "user", "keyfile", "nickname"}[max(0, min(m.field, 3))]
}

func (m ExecutorsPopupModel) Init() tea.Cmd { return nil }

func (m ExecutorsPopupModel) Update(msg tea.Msg) (ExecutorsPopupModel, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch m.Mode {
	case ExecutorsModeSelect:
		return m.updateSelect(key)
	case ExecutorsModeSetup:
		return m.updateSetup(key)
	case ExecutorsModeConnecting:
		if key.String() == "esc" {
			return m, closeExecutorsPopup()
		}
	case ExecutorsModeWorkDir:
		return m.updateWorkDir(key)
	case ExecutorsModeConfirmCreateDir:
		return m.updateConfirmCreateDir(key)
	case ExecutorsModeCreateSandbox:
		return m.updateCreateSandbox(key)
	case ExecutorsModeSandboxMounts:
		return m.updateSandboxMounts(key)
	case ExecutorsModeSandboxPathAction:
		return m.updateSandboxPathAction(key)
	case ExecutorsModeSandboxEditPath:
		return m.updateSandboxEditPath(key)
	}
	return m, nil
}

func (m ExecutorsPopupModel) updateSelect(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	options := m.Options()
	switch key.String() {
	case "up", "k":
		m.selected = max(0, m.selected-1)
	case "down", "j":
		m.selected = min(len(options)-1, m.selected+1)
	case "enter":
		if len(options) == 0 {
			return m, nil
		}
		selected := options[m.selected]
		if selected.IsLocal {
			return m, func() tea.Msg { return ExecutorsPopupSelectLocalMsg{} }
		}
		if selected.IsCreateSandboxAction {
			m.openCreateSandbox()
			return m, nil
		}
		if selected.IsSetupAction {
			m.Mode = ExecutorsModeSetup
			m.field = 0
			m.hint = -1
			m.inputHost.Focus()
			return m, nil
		}
		if selected.IsSandbox {
			profile := selected.SandboxProfile
			return m, func() tea.Msg { return ExecutorsPopupSelectSandboxMsg{Profile: profile} }
		}
		profile := selected.Profile
		return m, func() tea.Msg { return ExecutorsPopupConnectProfileMsg{Profile: profile} }
	case "delete", "backspace":
		if m.selected > 0 && m.selected < len(options) {
			selected := options[m.selected]
			if selected.IsSandbox {
				if selected.Selected {
					return m, nil
				}
				id := selected.SandboxProfile.ID
				return m, func() tea.Msg { return ExecutorsPopupDeleteSandboxMsg{ProfileID: id} }
			}
			if !selected.IsLocal && !selected.IsCreateSandboxAction && !selected.IsSetupAction {
				id := selected.Profile.ID
				return m, func() tea.Msg { return ExecutorsPopupDeleteProfileMsg{ProfileID: id} }
			}
		}
	case "esc":
		return m, closeExecutorsPopup()
	}
	m.keepSelectionVisible()
	return m, nil
}

func (m *ExecutorsPopupModel) keepSelectionVisible() {
	visibleRows := max(1, m.Height-4)
	if m.selected < m.first {
		m.first = m.selected
	}
	if m.selected >= m.first+visibleRows {
		m.first = m.selected - visibleRows + 1
	}
}

func (m ExecutorsPopupModel) updateSetup(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.Mode = ExecutorsModeSelect
		return m, nil
	case "tab":
		if m.field == 0 && m.selectedHint() >= 0 {
			m.applyHint(m.selectedHint())
			m.focusField(1)
			return m, nil
		}
		m.focusField((m.field + 1) % 4)
		return m, nil
	case "shift+tab":
		m.focusField((m.field + 3) % 4)
		return m, nil
	case "up", "down":
		if m.field == 0 {
			hints := m.hints()
			if len(hints) > 0 {
				if key.String() == "down" {
					m.hint = min(len(hints)-1, m.hint+1)
				} else {
					m.hint = max(0, m.hint-1)
				}
				return m, nil
			}
		}
	case "enter":
		if m.field == 0 && m.selectedHint() >= 0 && m.Hostname != m.hints()[m.selectedHint()].EffectiveHost() {
			m.applyHint(m.selectedHint())
			return m, nil
		}
		if strings.TrimSpace(m.Hostname) == "" {
			return m, nil
		}
		return m, func() tea.Msg {
			return ExecutorsPopupStartSetupConnectMsg{
				Host: strings.TrimSpace(m.Hostname), User: strings.TrimSpace(m.User),
				KeyFile: strings.TrimSpace(m.KeyFile), Nickname: strings.TrimSpace(m.Nickname),
			}
		}
	}

	before := m.focusedInput().Value()
	var cmd tea.Cmd
	switch m.field {
	case 0:
		m.inputHost, cmd = m.inputHost.Update(key)
	case 1:
		m.inputUser, cmd = m.inputUser.Update(key)
	case 2:
		m.inputKey, cmd = m.inputKey.Update(key)
	case 3:
		m.inputNick, cmd = m.inputNick.Update(key)
	}
	m.syncFormValues()
	if m.field == 0 && before != m.Hostname {
		m.hint = -1
	}
	return m, cmd
}

func (m *ExecutorsPopupModel) focusField(field int) {
	m.field = field
	inputs := []*textinput.Model{&m.inputHost, &m.inputUser, &m.inputKey, &m.inputNick}
	for i, input := range inputs {
		if i == field {
			input.Focus()
		} else {
			input.Blur()
		}
	}
}

func (m ExecutorsPopupModel) focusedInput() textinput.Model {
	switch m.field {
	case 1:
		return m.inputUser
	case 2:
		return m.inputKey
	case 3:
		return m.inputNick
	default:
		return m.inputHost
	}
}

func (m *ExecutorsPopupModel) syncFormValues() {
	m.Hostname, m.User, m.KeyFile, m.Nickname = m.inputHost.Value(), m.inputUser.Value(), m.inputKey.Value(), m.inputNick.Value()
}

func (m ExecutorsPopupModel) hints() []ssh.HostEntry {
	hints := ssh.FilterHints(m.SSHHosts, m.Hostname)
	if len(hints) > 5 {
		hints = hints[:5]
	}
	return hints
}

func (m ExecutorsPopupModel) selectedHint() int {
	hints := m.hints()
	if m.hint >= 0 && m.hint < len(hints) {
		return m.hint
	}
	return -1
}

func (m *ExecutorsPopupModel) applyHint(index int) {
	hints := m.hints()
	if index < 0 || index >= len(hints) {
		return
	}
	hint := hints[index]
	m.Hostname = hint.EffectiveHost()
	m.inputHost.SetValue(m.Hostname)
	m.inputHost.CursorEnd()
	if m.User == "" && hint.User != "" {
		m.User = hint.User
		m.inputUser.SetValue(m.User)
		m.inputUser.CursorEnd()
	}
	if m.KeyFile == "" && hint.IdentityFile != "" {
		m.KeyFile = hint.IdentityFile
		m.inputKey.SetValue(m.KeyFile)
		m.inputKey.CursorEnd()
	}
	m.hint = -1
}

func (m ExecutorsPopupModel) updateWorkDir(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	switch key.String() {
	case "esc":
		return m, closeExecutorsPopup()
	case "up":
		m.directorySelection = max(0, m.directorySelection-1)
		m.keepDirectorySelectionVisible()
		return m, nil
	case "down":
		m.directorySelection = min(m.directoryRowCount()-1, m.directorySelection+1)
		m.keepDirectorySelectionVisible()
		return m, nil
	case "tab":
		if m.directorySelection > 0 && m.directorySelection <= len(m.Directories) {
			m.setWorkDirInput(m.Directories[m.directorySelection-1])
			m.directorySelection = 0
			m.directoryFirst = 0
			return m, queryWorkDir(m.WorkDir)
		}
		return m, nil
	case "enter":
		path := strings.TrimSpace(m.WorkDir)
		if path == "" {
			return m, nil
		}
		if m.directorySelection > 0 && m.directorySelection <= len(m.Directories) {
			path = m.Directories[m.directorySelection-1]
			return m, chooseWorkDir(path, false)
		}
		if m.directorySelection == m.createDirectoryRow() || !m.ExactExists {
			m.Mode = ExecutorsModeConfirmCreateDir
			m.confirm = 0
			return m, nil
		}
		return m, chooseWorkDir(path, false)
	}

	if m.inputDir.Value() != m.WorkDir {
		m.inputDir.SetValue(m.WorkDir)
	}
	before := m.inputDir.Value()
	var cmd tea.Cmd
	m.inputDir, cmd = m.inputDir.Update(key)
	m.WorkDir = m.inputDir.Value()
	if before != m.WorkDir {
		m.directorySelection = 0
		m.directoryFirst = 0
		return m, queryWorkDir(m.WorkDir)
	}
	return m, cmd
}

func (m *ExecutorsPopupModel) setWorkDirInput(path string) {
	m.WorkDir = path
	m.inputDir.SetValue(path)
	m.inputDir.CursorEnd()
}

// SetWorkingDirectory initializes the directory picker for a selected profile.
func (m *ExecutorsPopupModel) SetWorkingDirectory(profile db.RemoteExecutorProfile) {
	m.Mode = ExecutorsModeWorkDir
	m.WorkDir = profile.LastWorkDir
	if m.WorkDir == "" {
		m.WorkDir = "~/"
	}
	m.setWorkDirInput(m.WorkDir)
	m.inputDir.Focus()
	m.Directories = nil
	m.ExactExists = false
	m.directorySelection = 0
	m.directoryFirst = 0
}

// SetDirectories applies the latest remote directory completion response.
func (m *ExecutorsPopupModel) SetDirectories(directories []string, exactExists bool) {
	m.Directories = append([]string(nil), directories...)
	m.ExactExists = exactExists
	m.directorySelection = min(m.directorySelection, m.directoryRowCount()-1)
	m.keepDirectorySelectionVisible()
}

func (m *ExecutorsPopupModel) keepDirectorySelectionVisible() {
	visibleRows := max(1, min(8, m.Height-6))
	if m.directorySelection < m.directoryFirst {
		m.directoryFirst = m.directorySelection
	}
	if m.directorySelection >= m.directoryFirst+visibleRows {
		m.directoryFirst = m.directorySelection - visibleRows + 1
	}
}

func (m ExecutorsPopupModel) directoryRowCount() int {
	rows := len(m.Directories) + 1
	if !m.ExactExists {
		rows++
	}
	return rows
}

func (m ExecutorsPopupModel) createDirectoryRow() int {
	if m.ExactExists {
		return -1
	}
	return len(m.Directories) + 1
}

func (m ExecutorsPopupModel) updateConfirmCreateDir(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.Mode = ExecutorsModeWorkDir
		return m, nil
	case "up", "k", "down", "j":
		m.confirm = 1 - m.confirm
	case "enter":
		if m.confirm == 0 {
			return m, chooseWorkDir(strings.TrimSpace(m.WorkDir), true)
		}
		m.Mode = ExecutorsModeWorkDir
	}
	return m, nil
}

func (m *ExecutorsPopupModel) openCreateSandbox() {
	m.Mode = ExecutorsModeCreateSandbox
	m.SandboxSourceType = db.SandboxSourceImage
	m.ValidationError = ""
	m.LocalPathPrefix = ""
	m.LocalPathSuggestions = nil
	m.LocalPathExactExists = false
	m.LocalPathIsDir = false
	m.localPathHint = -1
	m.inputSandboxImage.SetValue("")
	m.inputContainerfile.SetValue("")
	m.inputSandboxName.SetValue("")
	m.focusCreateSandboxField(0)
}

func (m *ExecutorsPopupModel) focusCreateSandboxField(field int) {
	m.sandboxCreateField = field
	m.inputSandboxImage.Blur()
	m.inputContainerfile.Blur()
	m.inputSandboxName.Blur()
	switch field {
	case 1:
		if m.SandboxSourceType == db.SandboxSourceContainerfile {
			m.inputContainerfile.Focus()
		} else {
			m.inputSandboxImage.Focus()
		}
	case 2:
		m.inputSandboxName.Focus()
	}
}

func (m *ExecutorsPopupModel) setContainerfileInput(path string) {
	m.inputContainerfile.SetValue(path)
	m.inputContainerfile.CursorEnd()
}

func (m *ExecutorsPopupModel) openEditSandboxPath(editIndex int, rawPath string, readOnly, dirsOnly bool) tea.Cmd {
	m.Mode = ExecutorsModeSandboxEditPath
	m.SandboxEditIndex = editIndex
	m.SandboxEditReadOnly = readOnly
	m.SandboxEditDirsOnly = dirsOnly
	m.ValidationError = ""
	m.LocalPathPrefix = ""
	m.LocalPathSuggestions = nil
	m.LocalPathExactExists = false
	m.LocalPathIsDir = false
	m.localPathHint = -1
	m.inputMountPath.SetValue(rawPath)
	m.inputMountPath.CursorEnd()
	m.focusSandboxEditField(0)
	return queryLocalPaths(rawPath, dirsOnly)
}

func (m *ExecutorsPopupModel) focusSandboxEditField(field int) {
	m.sandboxEditField = field
	if field == 0 {
		m.inputMountPath.Focus()
	} else {
		m.inputMountPath.Blur()
	}
}

func (m ExecutorsPopupModel) visibleLocalPathSuggestions() []string {
	if len(m.LocalPathSuggestions) > 5 {
		return m.LocalPathSuggestions[:5]
	}
	return m.LocalPathSuggestions
}

func (m ExecutorsPopupModel) selectedLocalPathHint() int {
	vis := m.visibleLocalPathSuggestions()
	if m.localPathHint >= 0 && m.localPathHint < len(vis) {
		return m.localPathHint
	}
	return -1
}

func (m *ExecutorsPopupModel) tryCompleteLocalPath(current string, dirsOnly bool) (string, bool) {
	if idx := m.selectedLocalPathHint(); idx >= 0 {
		chosen := m.visibleLocalPathSuggestions()[idx]
		m.localPathHint = -1
		if chosen != current {
			return chosen, true
		}
		return current, false
	}
	suggestions := m.LocalPathSuggestions
	if m.LocalPathPrefix != current {
		if sugs, _, _, err := executor.ListLocalPaths(current, dirsOnly); err == nil {
			suggestions = sugs
		}
	}
	completed := executor.CompleteLocalPath(current, suggestions)
	if completed != current {
		m.localPathHint = -1
		return completed, true
	}
	return current, false
}

func isSpaceKey(key tea.KeyMsg) bool {
	return key.Type == tea.KeySpace || key.String() == " "
}

func (m ExecutorsPopupModel) updateCreateSandbox(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.Mode = ExecutorsModeSelect
		m.ValidationError = ""
		return m, nil
	case "shift+tab":
		m.focusCreateSandboxField((m.sandboxCreateField + 2) % 3)
		return m, nil
	case "tab":
		if m.sandboxCreateField == 1 && m.SandboxSourceType == db.SandboxSourceContainerfile {
			if completed, ok := m.tryCompleteLocalPath(m.inputContainerfile.Value(), false); ok {
				m.setContainerfileInput(completed)
				m.ValidationError = ""
				return m, queryLocalPaths(completed, false)
			}
		}
		m.focusCreateSandboxField((m.sandboxCreateField + 1) % 3)
		if m.sandboxCreateField == 1 && m.SandboxSourceType == db.SandboxSourceContainerfile && m.LocalPathPrefix != m.inputContainerfile.Value() {
			return m, queryLocalPaths(m.inputContainerfile.Value(), false)
		}
		return m, nil
	case "left", "right":
		if m.sandboxCreateField == 0 {
			return m.toggleCreateSandboxSource()
		}
	case "up", "down":
		if m.sandboxCreateField == 1 && m.SandboxSourceType == db.SandboxSourceContainerfile {
			vis := m.visibleLocalPathSuggestions()
			if len(vis) > 0 {
				if key.String() == "down" {
					m.localPathHint = min(len(vis)-1, m.localPathHint+1)
				} else {
					m.localPathHint = max(-1, m.localPathHint-1)
				}
				return m, nil
			}
		}
		if key.String() == "down" {
			m.focusCreateSandboxField(min(2, m.sandboxCreateField+1))
		} else {
			m.focusCreateSandboxField(max(0, m.sandboxCreateField-1))
		}
		return m, nil
	case "enter":
		if m.sandboxCreateField == 1 && m.SandboxSourceType == db.SandboxSourceContainerfile && m.selectedLocalPathHint() >= 0 {
			chosen := m.visibleLocalPathSuggestions()[m.selectedLocalPathHint()]
			m.localPathHint = -1
			if chosen != m.inputContainerfile.Value() {
				m.setContainerfileInput(chosen)
				m.ValidationError = ""
				return m, queryLocalPaths(chosen, false)
			}
		}
		name := strings.TrimSpace(m.inputSandboxName.Value())
		if m.SandboxSourceType == db.SandboxSourceContainerfile {
			cf := strings.TrimSpace(m.inputContainerfile.Value())
			if cf == "" {
				m.SetValidationError("Containerfile path is required")
				return m, nil
			}
			if name == "" {
				m.SetValidationError("Executor name is required")
				return m, nil
			}
			m.ValidationError = ""
			return m, func() tea.Msg {
				return ExecutorsPopupCreateSandboxMsg{
					Name:              name,
					SourceType:        db.SandboxSourceContainerfile,
					ContainerfilePath: cf,
				}
			}
		}
		imageRef := strings.TrimSpace(m.inputSandboxImage.Value())
		if imageRef == "" {
			m.SetValidationError("Image URL is required")
			return m, nil
		}
		if name == "" {
			m.SetValidationError("Executor name is required")
			return m, nil
		}
		m.ValidationError = ""
		return m, func() tea.Msg {
			return ExecutorsPopupCreateSandboxMsg{
				Name:       name,
				SourceType: db.SandboxSourceImage,
				ImageRef:   imageRef,
			}
		}
	}

	if m.sandboxCreateField == 0 && isSpaceKey(key) {
		return m.toggleCreateSandboxSource()
	}

	var cmd tea.Cmd
	switch m.sandboxCreateField {
	case 1:
		if m.SandboxSourceType == db.SandboxSourceContainerfile {
			before := m.inputContainerfile.Value()
			m.inputContainerfile, cmd = m.inputContainerfile.Update(key)
			if after := m.inputContainerfile.Value(); after != before {
				m.ValidationError = ""
				m.localPathHint = -1
				return m, queryLocalPaths(after, false)
			}
		} else {
			before := m.inputSandboxImage.Value()
			m.inputSandboxImage, cmd = m.inputSandboxImage.Update(key)
			if m.inputSandboxImage.Value() != before {
				m.ValidationError = ""
			}
		}
	case 2:
		before := m.inputSandboxName.Value()
		m.inputSandboxName, cmd = m.inputSandboxName.Update(key)
		if m.inputSandboxName.Value() != before {
			m.ValidationError = ""
		}
	}
	return m, cmd
}

func (m ExecutorsPopupModel) toggleCreateSandboxSource() (ExecutorsPopupModel, tea.Cmd) {
	if m.SandboxSourceType == db.SandboxSourceImage {
		m.SandboxSourceType = db.SandboxSourceContainerfile
		m.ValidationError = ""
		m.localPathHint = -1
		return m, queryLocalPaths(m.inputContainerfile.Value(), false)
	}
	m.SandboxSourceType = db.SandboxSourceImage
	m.ValidationError = ""
	m.localPathHint = -1
	return m, nil
}

func (m ExecutorsPopupModel) sandboxMountRowCount() int {
	return len(m.SandboxMounts) + 2
}

func (m *ExecutorsPopupModel) keepSandboxMountSelectionVisible() {
	visibleRows := max(1, m.Height-6)
	if m.sandboxMountSelected < m.sandboxMountFirst {
		m.sandboxMountFirst = m.sandboxMountSelected
	}
	if m.sandboxMountSelected >= m.sandboxMountFirst+visibleRows {
		m.sandboxMountFirst = m.sandboxMountSelected - visibleRows + 1
	}
}

func (m ExecutorsPopupModel) updateSandboxMounts(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	rowCount := m.sandboxMountRowCount()
	switch key.String() {
	case "esc":
		m.Mode = ExecutorsModeSelect
		m.ValidationError = ""
		return m, nil
	case "up", "k":
		m.sandboxMountSelected = max(0, m.sandboxMountSelected-1)
		m.keepSandboxMountSelectionVisible()
		return m, nil
	case "down", "j":
		m.sandboxMountSelected = min(rowCount-1, m.sandboxMountSelected+1)
		m.keepSandboxMountSelectionVisible()
		return m, nil
	case "delete", "backspace":
		// Row 0 is the required working directory mount and cannot be deleted.
		if m.sandboxMountSelected > 0 && m.sandboxMountSelected < len(m.SandboxMounts) {
			idx := m.sandboxMountSelected
			m.SandboxMounts = append(m.SandboxMounts[:idx], m.SandboxMounts[idx+1:]...)
			m.sandboxMountSelected = min(m.sandboxMountSelected, m.sandboxMountRowCount()-1)
			m.keepSandboxMountSelectionVisible()
		}
		return m, nil
	case "enter":
		switch {
		case m.sandboxMountSelected == 0 && len(m.SandboxMounts) > 0:
			cur := m.SandboxMounts[0]
			cmd := m.openEditSandboxPath(0, cur.Path, cur.ReadOnly, true)
			return m, cmd
		case m.sandboxMountSelected > 0 && m.sandboxMountSelected < len(m.SandboxMounts):
			m.Mode = ExecutorsModeSandboxPathAction
			m.sandboxActionTarget = m.sandboxMountSelected
			m.sandboxActionSelected = 0
			return m, nil
		case m.sandboxMountSelected == len(m.SandboxMounts):
			cmd := m.openEditSandboxPath(-1, "", false, false)
			return m, cmd
		case m.sandboxMountSelected == len(m.SandboxMounts)+1:
			workDir := m.SandboxWorkDir
			if len(m.SandboxMounts) > 0 {
				workDir = m.SandboxMounts[0].Path
			}
			mounts := append([]db.SandboxMount(nil), m.SandboxMounts...)
			profile := m.SandboxProfile
			return m, func() tea.Msg {
				return ExecutorsPopupFinishSandboxMsg{
					Profile: profile,
					WorkDir: workDir,
					Mounts:  mounts,
				}
			}
		}
	}
	return m, nil
}

func (m ExecutorsPopupModel) updateSandboxPathAction(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.Mode = ExecutorsModeSandboxMounts
		return m, nil
	case "up", "k", "left":
		m.sandboxActionSelected = max(0, m.sandboxActionSelected-1)
		return m, nil
	case "down", "j", "right":
		m.sandboxActionSelected = min(2, m.sandboxActionSelected+1)
		return m, nil
	case "enter":
		switch m.sandboxActionSelected {
		case 0:
			if m.sandboxActionTarget >= 0 && m.sandboxActionTarget < len(m.SandboxMounts) {
				target := m.SandboxMounts[m.sandboxActionTarget]
				cmd := m.openEditSandboxPath(m.sandboxActionTarget, target.Path, target.ReadOnly, m.sandboxActionTarget == 0)
				return m, cmd
			}
			m.Mode = ExecutorsModeSandboxMounts
		case 1:
			if m.sandboxActionTarget > 0 && m.sandboxActionTarget < len(m.SandboxMounts) {
				idx := m.sandboxActionTarget
				m.SandboxMounts = append(m.SandboxMounts[:idx], m.SandboxMounts[idx+1:]...)
				m.sandboxMountSelected = min(idx, m.sandboxMountRowCount()-1)
				m.keepSandboxMountSelectionVisible()
			}
			m.Mode = ExecutorsModeSandboxMounts
		default:
			m.Mode = ExecutorsModeSandboxMounts
		}
		return m, nil
	}
	return m, nil
}

func (m ExecutorsPopupModel) updateSandboxEditPath(key tea.KeyMsg) (ExecutorsPopupModel, tea.Cmd) {
	if key.Type == tea.KeyCtrlR || key.String() == "ctrl+r" {
		m.SandboxEditReadOnly = !m.SandboxEditReadOnly
		return m, nil
	}
	switch key.String() {
	case "esc":
		m.Mode = ExecutorsModeSandboxMounts
		m.ValidationError = ""
		return m, nil
	case "shift+tab":
		m.focusSandboxEditField((m.sandboxEditField + 2) % 3)
		return m, nil
	case "tab":
		if m.sandboxEditField == 0 {
			if completed, ok := m.tryCompleteLocalPath(m.inputMountPath.Value(), m.SandboxEditDirsOnly); ok {
				m.inputMountPath.SetValue(completed)
				m.inputMountPath.CursorEnd()
				m.ValidationError = ""
				return m, queryLocalPaths(completed, m.SandboxEditDirsOnly)
			}
		}
		m.focusSandboxEditField((m.sandboxEditField + 1) % 3)
		return m, nil
	case "up", "down":
		if m.sandboxEditField == 0 {
			vis := m.visibleLocalPathSuggestions()
			if len(vis) > 0 {
				if key.String() == "down" {
					m.localPathHint = min(len(vis)-1, m.localPathHint+1)
				} else {
					m.localPathHint = max(-1, m.localPathHint-1)
				}
				return m, nil
			}
		}
		if key.String() == "down" {
			m.focusSandboxEditField(min(2, m.sandboxEditField+1))
		} else {
			m.focusSandboxEditField(max(0, m.sandboxEditField-1))
		}
		return m, nil
	case "enter":
		if m.sandboxEditField == 0 && m.selectedLocalPathHint() >= 0 {
			chosen := m.visibleLocalPathSuggestions()[m.selectedLocalPathHint()]
			m.localPathHint = -1
			if chosen != m.inputMountPath.Value() {
				m.inputMountPath.SetValue(chosen)
				m.inputMountPath.CursorEnd()
				m.ValidationError = ""
				return m, queryLocalPaths(chosen, m.SandboxEditDirsOnly)
			}
		}
		return m.submitSandboxEditPath()
	}

	if isSpaceKey(key) {
		switch m.sandboxEditField {
		case 1:
			m.SandboxEditReadOnly = !m.SandboxEditReadOnly
			return m, nil
		case 2:
			return m.submitSandboxEditPath()
		}
	}

	if m.sandboxEditField == 0 {
		before := m.inputMountPath.Value()
		var cmd tea.Cmd
		m.inputMountPath, cmd = m.inputMountPath.Update(key)
		if after := m.inputMountPath.Value(); after != before {
			m.ValidationError = ""
			m.localPathHint = -1
			return m, queryLocalPaths(after, m.SandboxEditDirsOnly)
		}
		return m, cmd
	}
	return m, nil
}

func (m ExecutorsPopupModel) submitSandboxEditPath() (ExecutorsPopupModel, tea.Cmd) {
	rawPath := strings.TrimSpace(m.inputMountPath.Value())
	if rawPath == "" {
		m.SetValidationError("Mount path is required")
		return m, nil
	}
	m.ValidationError = ""
	readOnly := m.SandboxEditReadOnly
	editIndex := m.SandboxEditIndex
	dirsOnly := m.SandboxEditDirsOnly
	return m, func() tea.Msg {
		return ExecutorsPopupValidateLocalPathMsg{
			RawPath:   rawPath,
			ReadOnly:  readOnly,
			EditIndex: editIndex,
			DirsOnly:  dirsOnly,
		}
	}
}

func (m ExecutorsPopupModel) View() string {
	var lines []string
	switch m.Mode {
	case ExecutorsModeSelect:
		lines = append(lines, modelSelectorTitle.Render("EXECUTION ENVIRONMENT"))
		options := m.Options()
		end := min(len(options), m.first+max(1, m.Height-4))
		for i, option := range options[m.first:end] {
			i += m.first
			marker := "  "
			if i == m.selected {
				marker = "> "
			}
			line := marker + option.Label
			if option.Description != "" {
				line += " (" + option.Description + ")"
			}
			if option.Selected {
				line += " *"
			}
			if i == m.selected {
				line = modelSelectorSelected.Render(line)
			}
			lines = append(lines, line)
		}
	case ExecutorsModeSetup:
		lines = append(lines, modelSelectorTitle.Render("SET UP REMOTE EXECUTOR"), "", "Hostname: "+m.inputHost.View(), "User:     "+m.inputUser.View(), "Keyfile:  "+m.inputKey.View(), "Nickname: "+m.inputNick.View())
		if m.field == 0 {
			for i, hint := range m.hints() {
				label := executorHintLabel(hint)
				if i == m.selectedHint() {
					label = "> " + label
				}
				lines = append(lines, "  "+label)
			}
		}
		lines = append(lines, "", "Tab / Shift+Tab: next field · Enter: connect")
	case ExecutorsModeConnecting:
		lines = append(lines, modelSelectorTitle.Render("CONNECTING"), "", m.Status)
		if m.Status == "" {
			lines[len(lines)-1] = "Connecting to " + m.ConnectingLabel + "..."
		}
		lines = append(lines, "", "Esc: cancel")
	case ExecutorsModeWorkDir:
		lines = append(lines, modelSelectorTitle.Render("REMOTE WORKING DIRECTORY"), "", m.ConnectingLabel, "Path: "+m.inputDir.View())
		end := min(m.directoryRowCount(), m.directoryFirst+max(1, min(8, m.Height-6)))
		for row := m.directoryFirst; row < end; row++ {
			label := ""
			switch {
			case row == 0:
				label = "Use current path: " + m.WorkDir
				if !m.ExactExists {
					label = "Create path: " + m.WorkDir
				}
			case row <= len(m.Directories):
				label = m.Directories[row-1]
			default:
				label = fmt.Sprintf("[Create new directory %q]", strings.TrimSpace(m.WorkDir))
			}
			if row == m.directorySelection {
				label = "> " + label
			}
			lines = append(lines, label)
		}
	case ExecutorsModeConfirmCreateDir:
		lines = append(lines, modelSelectorTitle.Render("CREATE REMOTE DIRECTORY?"), "", fmt.Sprintf("Directory %q does not exist on %s. Create it now?", strings.TrimSpace(m.WorkDir), m.ConnectingLabel))
		for i, option := range []string{"Yes, create directory", "No, go back"} {
			if i == m.confirm {
				option = "> " + option
			} else {
				option = "  " + option
			}
			lines = append(lines, option)
		}
	case ExecutorsModeCreateSandbox:
		lines = append(lines, modelSelectorTitle.Render("CREATE LIGHT SANDBOX EXECUTOR"), "")
		imgMark, cfMark := "[x]", "[ ]"
		if m.SandboxSourceType == db.SandboxSourceContainerfile {
			imgMark, cfMark = "[ ]", "[x]"
		}
		sourcePrefix := "  "
		if m.sandboxCreateField == 0 {
			sourcePrefix = "> "
		}
		sourceLine := fmt.Sprintf("%sSource: %s Image URL   %s Containerfile", sourcePrefix, imgMark, cfMark)
		if m.sandboxCreateField == 0 {
			sourceLine = modelSelectorSelected.Render(sourceLine)
		}
		lines = append(lines, sourceLine)

		field1Prefix := "  "
		if m.sandboxCreateField == 1 {
			field1Prefix = "> "
		}
		if m.SandboxSourceType == db.SandboxSourceContainerfile {
			lines = append(lines, field1Prefix+"File:   "+m.inputContainerfile.View())
			if m.sandboxCreateField == 1 {
				for i, sug := range m.visibleLocalPathSuggestions() {
					label := "    " + sug
					if i == m.selectedLocalPathHint() {
						label = "  > " + sug
					}
					lines = append(lines, label)
				}
			}
		} else {
			lines = append(lines, field1Prefix+"Image:  "+m.inputSandboxImage.View())
		}

		namePrefix := "  "
		if m.sandboxCreateField == 2 {
			namePrefix = "> "
		}
		lines = append(lines, namePrefix+"Name:   "+m.inputSandboxName.View())
		if m.ValidationError != "" {
			lines = append(lines, "", "Error: "+m.ValidationError)
		}
		lines = append(lines, "", "Space: toggle · Tab: complete/next · Enter: save")
	case ExecutorsModeSandboxMounts:
		lines = append(lines, modelSelectorTitle.Render("SANDBOX MOUNT PATHS"), m.SandboxProfile.Label())
		rowCount := m.sandboxMountRowCount()
		visibleRows := max(1, m.Height-6)
		end := min(rowCount, m.sandboxMountFirst+visibleRows)
		for row := m.sandboxMountFirst; row < end; row++ {
			marker := "  "
			if row == m.sandboxMountSelected {
				marker = "> "
			}
			var label string
			switch {
			case row < len(m.SandboxMounts):
				mnt := m.SandboxMounts[row]
				label = mnt.Path
				if row == 0 {
					label += " (workdir)"
				}
				if mnt.ReadOnly {
					label += " (ro)"
				}
			case row == len(m.SandboxMounts):
				label = "+ Add path"
			default:
				label = "[ Finish ]"
			}
			line := marker + label
			if row == m.sandboxMountSelected {
				line = modelSelectorSelected.Render(line)
			}
			lines = append(lines, line)
		}
		if m.ValidationError != "" {
			lines = append(lines, "Error: "+m.ValidationError)
		}
		lines = append(lines, "", "Enter: select · Del: remove · Esc: back")
	case ExecutorsModeSandboxPathAction:
		targetSummary := ""
		if m.sandboxActionTarget >= 0 && m.sandboxActionTarget < len(m.SandboxMounts) {
			mnt := m.SandboxMounts[m.sandboxActionTarget]
			targetSummary = mnt.Path
			if mnt.ReadOnly {
				targetSummary += " (ro)"
			}
		}
		lines = append(lines, modelSelectorTitle.Render("MOUNT PATH OPTIONS"), "", targetSummary, "")
		for i, option := range []string{"Edit path", "Remove path", "Cancel"} {
			line := "  " + option
			if i == m.sandboxActionSelected {
				line = modelSelectorSelected.Render("> " + option)
			}
			lines = append(lines, line)
		}
		lines = append(lines, "", "Enter: confirm · Esc: cancel")
	case ExecutorsModeSandboxEditPath:
		title := "ADD MOUNT PATH"
		if m.SandboxEditIndex >= 0 {
			title = "EDIT MOUNT PATH"
		}
		lines = append(lines, modelSelectorTitle.Render(title), "")
		pathPrefix := "  "
		if m.sandboxEditField == 0 {
			pathPrefix = "> "
		}
		lines = append(lines, pathPrefix+"Path:      "+m.inputMountPath.View())
		if m.sandboxEditField == 0 {
			for i, sug := range m.visibleLocalPathSuggestions() {
				label := "    " + sug
				if i == m.selectedLocalPathHint() {
					label = "  > " + sug
				}
				lines = append(lines, label)
			}
		}
		roMark := "[ ]"
		if m.SandboxEditReadOnly {
			roMark = "[x]"
		}
		roPrefix := "  "
		if m.sandboxEditField == 1 {
			roPrefix = "> "
		}
		roLine := roPrefix + "Read-only: " + roMark
		if m.sandboxEditField == 1 {
			roLine = modelSelectorSelected.Render(roLine)
		}
		lines = append(lines, roLine)

		saveLine := "  [ Save ]"
		if m.sandboxEditField == 2 {
			saveLine = modelSelectorSelected.Render("> [ Save ]")
		}
		lines = append(lines, saveLine)
		if m.ValidationError != "" {
			lines = append(lines, "", "Error: "+m.ValidationError)
		}
		lines = append(lines, "", "Tab: complete/next · Space/Ctrl+R: ro · Enter: save")
	}
	width := m.Width
	if width <= 0 {
		width = executorsPopupWidth
	}
	return modelSelectorStyle.Width(max(1, width-2)).Render(strings.Join(lines, "\n"))
}

func executorHintLabel(hint ssh.HostEntry) string {
	if hint.User != "" {
		return hint.User + "@" + hint.EffectiveHost()
	}
	return hint.EffectiveHost()
}

func queryLocalPaths(prefix string, dirsOnly bool) tea.Cmd {
	return func() tea.Msg {
		return ExecutorsPopupLocalPathQueryMsg{Prefix: prefix, DirsOnly: dirsOnly}
	}
}

func queryWorkDir(prefix string) tea.Cmd {
	return func() tea.Msg { return ExecutorsPopupWorkDirQueryMsg{Prefix: prefix} }
}

func chooseWorkDir(path string, create bool) tea.Cmd {
	return func() tea.Msg { return ExecutorsPopupWorkDirChosenMsg{Path: path, CreateIfMissing: create} }
}

func closeExecutorsPopup() tea.Cmd {
	return func() tea.Msg { return ExecutorsPopupCloseMsg{} }
}
