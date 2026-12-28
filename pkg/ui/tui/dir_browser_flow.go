package tui

import (
	"errors"
	"fmt"
	"path"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// dirBrowserSwitchResultMsg delivers the outcome of creating or resuming a hub
// session bound to the directory selected in the inline Directory Browser or
// passed to `/chdir <path>`.
type dirBrowserSwitchResultMsg struct {
	Directory string
	Resumed   bool
	Attach    wire.SessionsAttachResult
	Window    wire.Window
	HasMore   bool
	Err       error
}

// dirSessionsCheckResultMsg delivers the async sessions_list check for a
// directory selected in the Directory Browser or `/chdir <path>` so the TUI
// can present the Step 2 workspace session picker when running/unread sessions
// exist.
type dirSessionsCheckResultMsg struct {
	Directory string
	Rows      []component.SessionBrowserRow
	Err       error
}

// dirChdirDirectResultMsg delivers the hub_dirs validation result for `/chdir <path>`.
type dirChdirDirectResultMsg struct {
	RequestedPath string
	Result        wire.HubDirsResult
	Err           error
}

func fetchHubDirsCmd(client HubClient, request uint64, path string, showHidden bool) tea.Cmd {
	return func() tea.Msg {
		res, err := client.HubDirs(wire.HubDirsParams{
			Path:       path,
			ShowHidden: showHidden,
		})
		if err != nil {
			return component.DirBrowserLoadedMsg{
				Request: request,
				Err:     err,
			}
		}
		entries := make([]component.DirBrowserEntry, 0, len(res.Entries))
		for _, entry := range res.Entries {
			entries = append(entries, component.DirBrowserEntry{
				Name:   entry.Name,
				Path:   entry.Path,
				Hidden: entry.Hidden,
			})
		}
		return component.DirBrowserLoadedMsg{
			Request: request,
			Path:    res.Path,
			Parent:  res.Parent,
			Home:    res.Home,
			Entries: entries,
		}
	}
}

func fetchHubRecentDirsCmd(client HubClient, request uint64) tea.Cmd {
	return func() tea.Msg {
		res, err := client.HubRecentDirs()
		if err != nil {
			return component.DirBrowserRecentLoadedMsg{
				Request: request,
				Err:     err,
			}
		}
		entries := make([]component.DirBrowserRecentEntry, 0, len(res.Directories))
		for _, dir := range res.Directories {
			entries = append(entries, component.DirBrowserRecentEntry{
				Path:         dir.Path,
				SessionCount: dir.SessionCount,
				ActiveCount:  dir.ActiveCount,
				RunningCount: dir.RunningCount,
				LastUsedAt:   dir.LastUsedAt,
				LatestTitle:  dir.LatestTitle,
			})
		}
		return component.DirBrowserRecentLoadedMsg{
			Request: request,
			Home:    res.Home,
			Entries: entries,
		}
	}
}

func hubMkdirCmd(client HubClient, request uint64, parent, name string) tea.Cmd {
	return func() tea.Msg {
		res, err := client.HubMkdir(wire.HubMkdirParams{
			Parent: parent,
			Name:   name,
		})
		if err != nil {
			return component.DirBrowserMkdirResultMsg{
				Request: request,
				Err:     err,
			}
		}
		return component.DirBrowserMkdirResultMsg{
			Request: request,
			Path:    res.Path,
		}
	}
}

// openDirBrowser opens the inline Directory Browser below InputBox.
func (m *BasicStateModel) openDirBrowser(initialPath string, required bool, errNotice string) (BasicStateModel, tea.Cmd) {
	m.ModelSelectorVisible = false
	m.Selection = nil
	m.SettingsPaletteVisible = false
	m.SessionBrowserVisible = false
	m.QueueOverlayVisible = false
	m.BackgroundDrawerOpen = false
	m.ContextPanelVisible = false
	m.InspectPanelVisible = false
	m.RenamePromptVisible = false
	exitAltCmd := m.exitAltScreenOverlayCmd()

	client, ok := m.hubClient()
	if !ok {
		m.OutputBox.AppendError(errors.New("directory browsing requires a hub connection"))
		return *m, exitAltCmd
	}
	m.DirBrowser = component.NewDirBrowserModel(initialPath, required)
	m.DirBrowser.CurrentDirectory = strings.TrimSpace(m.SessionDirectory)
	m.pendingDirWarning = strings.TrimSpace(errNotice)
	if m.pendingDirWarning != "" {
		m.DirBrowser.Warning = m.pendingDirWarning
	}
	m.DirBrowserVisible = true
	m.Focus = FocusDirBrowser
	m.InputBox.Blur()
	m.resize(m.ViewWidth, m.ViewHeight)
	m.DirBrowser.Request++
	req := m.DirBrowser.Request
	fetchDirsCmd := fetchHubDirsCmd(client, req, initialPath, m.DirBrowser.ShowHidden)
	fetchRecentCmd := fetchHubRecentDirsCmd(client, req)
	if exitAltCmd != nil {
		return *m, tea.Batch(exitAltCmd, fetchRecentCmd, fetchDirsCmd)
	}
	return *m, tea.Batch(fetchRecentCmd, fetchDirsCmd)
}

// closeDirBrowser dismisses the inline Directory Browser unless no working
// directory has been selected yet (Required mode).
func (m *BasicStateModel) closeDirBrowser() (BasicStateModel, tea.Cmd) {
	if m.DirBrowser.Required && strings.TrimSpace(m.SessionDirectory) == "" {
		m.DirBrowser.Warning = component.DirBrowserRequiredNotice
		m.DirBrowserVisible = true
		m.Focus = FocusDirBrowser
		return *m, nil
	}
	m.DirBrowserVisible = false
	m.pendingDirWarning = ""
	m.Focus = FocusInputBox
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, m.InputBox.Focus()
}

// resolveChdirQueryPath resolves relative `/chdir <path>` arguments against
// sessionDir so the hub does not interpret them relative to the hub daemon's
// process working directory.
func resolveChdirQueryPath(targetPath, sessionDir string) string {
	target := strings.TrimSpace(targetPath)
	base := strings.TrimSpace(sessionDir)
	if target == "" || base == "" {
		return target
	}
	if strings.HasPrefix(target, "/") || target == "~" || strings.HasPrefix(target, "~/") {
		return target
	}
	return path.Join(base, target)
}

// handleChdirCommand handles `/chdir` (interactive browser) and `/chdir <path>`
// (direct hub_dirs validation and switch, falling back to browser on error).
func (m *BasicStateModel) handleChdirCommand(targetPath string) (BasicStateModel, tea.Cmd) {
	client, ok := m.hubClient()
	if !ok {
		m.OutputBox.AppendError(errors.New("directory browsing requires a hub connection"))
		return *m, nil
	}
	if strings.TrimSpace(m.SessionDirectory) == "" {
		if dir := strings.TrimSpace(client.SessionDirectory()); dir != "" {
			m.SessionDirectory = dir
		}
	}
	if strings.TrimSpace(m.SessionID) == "" {
		if idProvider, hasID := m.Agent.(interface{ SessionID() string }); hasID {
			if id := strings.TrimSpace(idProvider.SessionID()); id != "" {
				m.SessionID = id
			}
		}
	}
	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" {
		startPath := strings.TrimSpace(m.SessionDirectory)
		return m.openDirBrowser(startPath, startPath == "", "")
	}
	queryPath := resolveChdirQueryPath(targetPath, m.SessionDirectory)
	return *m, func() tea.Msg {
		res, err := client.HubDirs(wire.HubDirsParams{Path: queryPath})
		return dirChdirDirectResultMsg{
			RequestedPath: targetPath,
			Result:        res,
			Err:           err,
		}
	}
}

func (m *BasicStateModel) handleChdirDirectResult(msg dirChdirDirectResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.Err != nil {
		fallback := strings.TrimSpace(m.SessionDirectory)
		return m.openDirBrowser(fallback, fallback == "", fmt.Sprintf("chdir %s: %v", msg.RequestedPath, msg.Err))
	}
	resolved := strings.TrimSpace(msg.Result.Path)
	if resolved == "" {
		resolved = strings.TrimSpace(msg.RequestedPath)
	}
	return m.selectDirBrowserDirectory(resolved)
}

func (m *BasicStateModel) handleDirBrowserLoad(msg component.DirBrowserLoadMsg) (BasicStateModel, tea.Cmd) {
	if !m.DirBrowserVisible {
		return *m, nil
	}
	client, ok := m.hubClient()
	if !ok {
		m.DirBrowser, _ = m.DirBrowser.Update(component.DirBrowserLoadedMsg{
			Request: msg.Request,
			Err:     errors.New("directory browsing requires a hub connection"),
		})
		return *m, nil
	}
	return *m, fetchHubDirsCmd(client, msg.Request, msg.Path, msg.ShowHidden)
}

func (m *BasicStateModel) handleDirBrowserLoaded(msg component.DirBrowserLoadedMsg) (BasicStateModel, tea.Cmd) {
	if !m.DirBrowserVisible {
		return *m, nil
	}
	m.DirBrowser, _ = m.DirBrowser.Update(msg)
	if msg.Err == nil && m.pendingDirWarning != "" {
		m.DirBrowser.Warning = m.pendingDirWarning
		m.pendingDirWarning = ""
	}
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

func (m *BasicStateModel) handleDirBrowserRecentLoaded(msg component.DirBrowserRecentLoadedMsg) (BasicStateModel, tea.Cmd) {
	if !m.DirBrowserVisible {
		return *m, nil
	}
	m.DirBrowser, _ = m.DirBrowser.Update(msg)
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, nil
}

func (m *BasicStateModel) handleDirBrowserMkdir(msg component.DirBrowserMkdirMsg) (BasicStateModel, tea.Cmd) {
	if !m.DirBrowserVisible {
		return *m, nil
	}
	client, ok := m.hubClient()
	if !ok {
		m.DirBrowser, _ = m.DirBrowser.Update(component.DirBrowserMkdirResultMsg{
			Request: msg.Request,
			Err:     errors.New("directory creation requires a hub connection"),
		})
		return *m, nil
	}
	return *m, hubMkdirCmd(client, msg.Request, msg.Parent, msg.Name)
}

func (m *BasicStateModel) handleDirBrowserMkdirResult(msg component.DirBrowserMkdirResultMsg) (BasicStateModel, tea.Cmd) {
	if !m.DirBrowserVisible {
		return *m, nil
	}
	var cmd tea.Cmd
	m.DirBrowser, cmd = m.DirBrowser.Update(msg)
	m.resize(m.ViewWidth, m.ViewHeight)
	return *m, cmd
}

// selectDirBrowserDirectory switches the TUI to a hub session in directory.
// Selecting the currently attached directory is a clean no-op with a status notice.
func (m *BasicStateModel) selectDirBrowserDirectory(directory string) (BasicStateModel, tea.Cmd) {
	selectedDir := strings.TrimSpace(directory)
	if selectedDir == "" {
		return *m, nil
	}
	if selectedDir == strings.TrimSpace(m.SessionDirectory) && m.currentSessionID() != "" {
		m.DirBrowserVisible = false
		m.pendingDirWarning = ""
		m.Focus = FocusInputBox
		m.StatusText = "Already in " + selectedDir
		m.APIStatusText = "-"
		m.resize(m.ViewWidth, m.ViewHeight)
		return *m, m.InputBox.Focus()
	}
	client, ok := m.hubClient()
	if !ok {
		if m.DirBrowserVisible {
			m.DirBrowser.Warning = "session create needs a hub connection"
		} else {
			m.OutputBox.AppendError(errors.New("session create needs a hub connection"))
		}
		return *m, nil
	}
	if m.Receiving || m.HasRunningSubagents() || m.runningBackgroundBashCount() > 0 {
		if prevID := m.currentSessionID(); prevID != "" {
			m.setRunningSession(prevID, true)
		}
	}
	tryResume := m.pendingDirResume && strings.TrimSpace(m.SessionDirectory) == "" && m.currentSessionID() == ""
	if tryResume {
		return m.startDirSessionSwitch(selectedDir, true)
	}
	m.dirBrowserSwitchInFlight = true
	if m.DirBrowserVisible {
		m.DirBrowser.Warning = ""
		m.DirBrowser.Status = "Checking sessions in " + selectedDir + "…"
		m.resize(m.ViewWidth, m.ViewHeight)
	}
	return *m, func() tea.Msg {
		rows, err := client.SessionsList(selectedDir)
		return dirSessionsCheckResultMsg{
			Directory: selectedDir,
			Rows:      rows,
			Err:       err,
		}
	}
}

func (m *BasicStateModel) handleDirSessionsCheckResult(msg dirSessionsCheckResultMsg) (BasicStateModel, tea.Cmd) {
	m.dirBrowserSwitchInFlight = false
	if msg.Err == nil {
		if filtered := component.FilterRunningOrUnreadSessions(msg.Rows); len(filtered) > 0 {
			required := m.currentSessionID() == ""
			backToDir := m.DirBrowserVisible && required
			m.DirBrowserVisible = false
			m.DirBrowser.Status = ""
			return m.openWorkspaceSessionPicker(msg.Directory, filtered, required, backToDir)
		}
	}
	return m.startDirSessionSwitch(msg.Directory, false)
}

func (m *BasicStateModel) startDirSessionSwitch(directory string, tryResume bool) (BasicStateModel, tea.Cmd) {
	client, ok := m.hubClient()
	if !ok {
		if m.DirBrowserVisible {
			m.DirBrowser.Warning = "session create needs a hub connection"
		} else {
			m.OutputBox.AppendError(errors.New("session create needs a hub connection"))
		}
		return *m, nil
	}
	m.dirBrowserSwitchInFlight = true
	action := "Opening new session"
	subtitle := "Creating session on hub…"
	if tryResume {
		action = "Resuming session"
		subtitle = "Restoring latest session from hub…"
	}
	loadCmd := m.beginSessionLoading(component.SessionLoadingSpec{
		Action:    action,
		Directory: formatLoadingDirectory(directory),
		Subtitle:  subtitle,
	})
	return *m, tea.Batch(loadCmd, func() tea.Msg {
		return runHubDirSwitch(client, directory, tryResume)
	})
}

func runHubDirSwitch(client HubClient, directory string, tryResume bool) dirBrowserSwitchResultMsg {
	if tryResume {
		if resumer, ok := client.(interface {
			NewestAvailableSession(directory string) (wire.SessionSummary, bool, error)
		}); ok {
			if summary, available, err := resumer.NewestAvailableSession(directory); err == nil && available {
				if attached, attachErr := AttachHubSession(client, summary.ID, false); attachErr == nil {
					if attached.Attach.Session == nil {
						summaryCopy := summary
						attached.Attach.Session = &summaryCopy
					}
					return dirBrowserSwitchResultMsg{
						Directory: directory,
						Resumed:   true,
						Attach:    attached.Attach,
						Window:    attached.Window,
						HasMore:   attached.HasMore,
					}
				}
			}
		}
	}
	msg := dirBrowserSwitchResultMsg{Directory: directory}
	attach, err := client.CreateSession(directory)
	msg.Attach = attach
	if err != nil {
		msg.Err = err
		return msg
	}
	if attach.SessionID == "" {
		msg.Err = errors.New("session create returned no session id")
		return msg
	}
	return msg
}

func (m *BasicStateModel) completeDirBrowserSwitch(msg dirBrowserSwitchResultMsg) (BasicStateModel, tea.Cmd) {
	m.dirBrowserSwitchInFlight = false
	if msg.Err != nil {
		m.endSessionLoading()
		errText := fmt.Sprintf("open session failed: %v", msg.Err)
		restoreCmd := mainBufferClear()
		if m.currentSessionID() != "" {
			restoreCmd = m.rewriteMainBufferCmd()
		}
		fallback := strings.TrimSpace(m.SessionDirectory)
		updated, openCmd := m.openDirBrowser(fallback, fallback == "", errText)
		return updated, tea.Batch(restoreCmd, openCmd)
	}
	m.pendingDirResume = false
	m.pendingDirWarning = ""
	if !msg.Resumed {
		m.SessionTitle = ""
	}
	postCmds, err := m.applyAttachedSession(
		msg.Attach,
		msg.Window,
		msg.HasMore,
		component.SessionBrowserRow{ID: msg.Attach.SessionID, Directory: msg.Directory},
	)
	if err != nil {
		m.endSessionLoading()
		restoreCmd := mainBufferClear()
		if m.currentSessionID() != "" {
			restoreCmd = m.rewriteMainBufferCmd()
		}
		fallback := strings.TrimSpace(m.SessionDirectory)
		updated, openCmd := m.openDirBrowser(fallback, fallback == "", fmt.Sprintf("open session failed: %v", err))
		return updated, tea.Batch(restoreCmd, openCmd)
	}
	m.endSessionLoading()
	m.DirBrowserVisible = false
	m.DirBrowser.Required = false
	m.DirBrowser.Status = ""
	m.DirBrowser.Warning = ""
	m.Focus = FocusInputBox
	m.CommandsLoaded = true
	syncCommandsCmd := m.syncAgentCommandsCmd()
	m.SkillsLoaded = true
	syncSkillsCmd := m.syncSessionSkillsCmd()
	m.resize(m.ViewWidth, m.ViewHeight)
	cmds := append([]tea.Cmd{m.rewriteMainBufferCmd(), m.InputBox.Focus()}, postCmds...)
	if syncCommandsCmd != nil {
		cmds = append(cmds, syncCommandsCmd)
	}
	if syncSkillsCmd != nil {
		cmds = append(cmds, syncSkillsCmd)
	}
	if watchCmd := m.watchSessionCmd(msg.Attach); watchCmd != nil {
		cmds = append(cmds, watchCmd)
	}
	if held := m.pendingDirInitialMessage; strings.TrimSpace(held) != "" {
		m.pendingDirInitialMessage = ""
		m.InitialMessage = held
		cmds = append(cmds, func() tea.Msg { return initialPromptMsg{content: held} })
	}
	return *m, tea.Batch(cmds...)
}
