package component

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor/ssh"
)

type ExecutorsPopupMode int

const (
	ExecutorsModeSelect ExecutorsPopupMode = iota
	ExecutorsModeSetup
	ExecutorsModeConnecting
	ExecutorsModeWorkDir
	ExecutorsModeConfirmCreateDir
)

type ExecutorOptionItem struct {
	ID            string
	Label         string
	Description   string
	IsLocal       bool
	IsSetupAction bool
	Selected      bool
	Profile       db.RemoteExecutorProfile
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
type ExecutorsPopupCloseMsg struct{}

const (
	executorsPopupWidth  = 64
	executorsPopupHeight = 16
)

type ExecutorsPopupModel struct {
	Profiles        []db.RemoteExecutorProfile
	SSHHosts        []ssh.HostEntry
	ActiveID        string
	Mode            ExecutorsPopupMode
	Width           int
	Height          int
	Hostname        string
	User            string
	KeyFile         string
	Nickname        string
	WorkDir         string
	Directories     []string
	ExactExists     bool
	ConnectingLabel string
	Status          string

	selected           int
	first              int
	directorySelection int
	directoryFirst     int
	field              int
	hint               int
	confirm            int
	inputHost          textinput.Model
	inputUser          textinput.Model
	inputKey           textinput.Model
	inputNick          textinput.Model
	inputDir           textinput.Model
}

func NewExecutorsPopupModel(profiles []db.RemoteExecutorProfile, activeID string, sshHosts []ssh.HostEntry) ExecutorsPopupModel {
	model := ExecutorsPopupModel{
		Profiles:        append([]db.RemoteExecutorProfile(nil), profiles...),
		SSHHosts:        append([]ssh.HostEntry(nil), sshHosts...),
		ActiveID:        activeID,
		Width:           executorsPopupWidth,
		Height:          executorsPopupHeight,
		hint:            -1,
		ConnectingLabel: "remote executor",
	}
	model.inputHost = newExecutorsInput("Hostname", true)
	model.inputUser = newExecutorsInput("Optional user", false)
	model.inputKey = newExecutorsInput("Optional keyfile", false)
	model.inputNick = newExecutorsInput("Optional nickname", false)
	model.inputDir = newExecutorsInput("Remote working directory", true)
	for i, profile := range profiles {
		if profile.ID == activeID {
			model.selected = i + 1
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
	options := []ExecutorOptionItem{{ID: "local", Label: "local", Description: "Run tools on this machine", IsLocal: true, Selected: m.ActiveID == "local"}}
	for _, profile := range m.Profiles {
		options = append(options, ExecutorOptionItem{ID: profile.ID, Label: profile.Label(), Selected: profile.ID == m.ActiveID, Profile: profile})
	}
	options = append(options, ExecutorOptionItem{ID: "setup", Label: "+ Setup remote executor", IsSetupAction: true})
	return options
}

// SetProfiles replaces the saved profile history while preserving a valid selection.
func (m *ExecutorsPopupModel) SetProfiles(profiles []db.RemoteExecutorProfile) {
	previousID := ""
	if options := m.Options(); m.selected >= 0 && m.selected < len(options) {
		previousID = options[m.selected].ID
	}
	m.Profiles = append([]db.RemoteExecutorProfile(nil), profiles...)
	for index, option := range m.Options() {
		if option.ID == previousID {
			m.selected = index
			m.keepSelectionVisible()
			return
		}
	}
	m.selected = min(m.selected, len(m.Profiles))
	m.keepSelectionVisible()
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
		if selected.IsSetupAction {
			m.Mode = ExecutorsModeSetup
			m.field = 0
			m.hint = -1
			m.inputHost.Focus()
			return m, nil
		}
		profile := selected.Profile
		return m, func() tea.Msg { return ExecutorsPopupConnectProfileMsg{Profile: profile} }
	case "delete", "backspace":
		if m.selected > 0 && m.selected < len(options)-1 {
			id := options[m.selected].Profile.ID
			return m, func() tea.Msg { return ExecutorsPopupDeleteProfileMsg{ProfileID: id} }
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

func queryWorkDir(prefix string) tea.Cmd {
	return func() tea.Msg { return ExecutorsPopupWorkDirQueryMsg{Prefix: prefix} }
}

func chooseWorkDir(path string, create bool) tea.Cmd {
	return func() tea.Msg { return ExecutorsPopupWorkDirChosenMsg{Path: path, CreateIfMissing: create} }
}

func closeExecutorsPopup() tea.Cmd {
	return func() tea.Msg { return ExecutorsPopupCloseMsg{} }
}
