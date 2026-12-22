package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

// FullScreenOutputStateModel presents the transcript without the prompt and sidebar.
type FullScreenOutputStateModel struct {
	GlobalState
	OutputBox                component.OutputBoxCompModel
	TableModal               component.TableModalModel
	TableModalVisible        bool
	HelpVisible              bool
	SubagentStopConfirmID    string
	SubagentStopConfirmUntil time.Time
	peekActive               bool
	peekFrame                int
	peekColorIndex           int
	rewindPreview            *rewindPreviewState
	navStack                 []focusNavEntry
}

type focusNavEntry struct {
	tabID      string
	focusedRow int
	yOffset    int
}

func (m FullScreenOutputStateModel) subagentStopConfirmActive(id string, now time.Time) bool {
	return id != "" && m.SubagentStopConfirmID == id && now.Before(m.SubagentStopConfirmUntil)
}

type rewindPreviewState struct {
	targetItemID string
	picker       component.RewindPickerModel
}

func NewFullScreenOutputStateModel(global GlobalState, output component.OutputBoxCompModel) FullScreenOutputStateModel {
	output.Focused = true
	output.ShowFocusIndicator = true
	output.SyncMetadataNoRefresh(
		global.PauseState,
		global.bashWidgetStatuses(),
		global.bashLiveDataMap(global.canTerminateBash()),
		global.canTerminateBash(),
		global.subagentWidgetInfos(),
		output.LiveStatus,
	)
	if conversation := global.ActiveConversation(); conversation != nil {
		output.Conversation = conversation
		output.Transcript = conversation.Transcript
		output.Refresh()
	}
	model := FullScreenOutputStateModel{
		GlobalState: global,
		OutputBox:   output,
		peekActive:  global.LatestToken != "",
	}
	model.OutputBox.Title = activeOutputTitle(model.GlobalState)
	model.syncHeaderBanner(global.ViewWidth)
	model.syncLiveStatus(time.Now())
	model.resize(global.ViewWidth, global.ViewHeight)
	model.OutputBox.FocusLastRow()
	return model
}

// NewRewindPreviewFullScreenModel opens FullScreenOutputStateModel in rewind
// preview mode showing previewConv centered on and highlighting targetItemID.
// Quitting preview returns to BasicStateModel with picker still open.
func NewRewindPreviewFullScreenModel(global GlobalState, previewConv *component.ConversationModel, targetItemID string, picker component.RewindPickerModel) FullScreenOutputStateModel {
	output := component.NewOutputBoxModelWithConversation(previewConv)
	output.HighlightItemID = targetItemID
	output.Title = global.SessionTitle
	output.HeaderBanner = ""
	model := FullScreenOutputStateModel{
		GlobalState: global,
		OutputBox:   output,
		rewindPreview: &rewindPreviewState{
			targetItemID: targetItemID,
			picker:       picker,
		},
	}
	model.resize(global.ViewWidth, global.ViewHeight)
	model.OutputBox.CenterOnItem(targetItemID)
	return model
}

// enterFocusModeCmd returns the terminal command emitted when transitioning
// from the Main UI (main buffer) into Focus Mode (alternate screen buffer),
// enabling mouse tracking only when MouseMode is turned on.
func enterFocusModeCmd(mouseMode bool) tea.Cmd {
	if mouseMode {
		return tea.Sequence(tea.EnterAltScreen, tea.EnableMouseAllMotion)
	}
	return tea.EnterAltScreen
}

// enterFocusModeFromOverlayCmd returns the terminal command emitted when
// transitioning into Focus Mode from an overlay that is already in the
// alternate screen buffer (e.g. RewindPicker -> Rewind Preview).
func enterFocusModeFromOverlayCmd(mouseMode bool) tea.Cmd {
	if mouseMode {
		return tea.EnableMouseAllMotion
	}
	return nil
}

// exitFocusModeCmd returns the terminal command emitted when leaving Focus Mode
// back to the Main UI, always disabling terminal mouse tracking and exiting the
// alternate screen buffer so native scrollback and text selection work.
func exitFocusModeCmd() tea.Cmd {
	return tea.Sequence(tea.DisableMouse, tea.ExitAltScreen)
}

func (m FullScreenOutputStateModel) exitFocusModeToBasic(selection *agent.SelectionRequest, extraCmd tea.Cmd) (BasicStateModel, tea.Cmd) {
	model := m.returnToBasic(selection)
	var transitionCmd tea.Cmd
	if model.InAltScreenOverlay {
		// Returning to an alt-screen overlay (e.g. RewindPicker): disable mouse
		// tracking only and keep alt-screen active without flushing scrollback.
		transitionCmd = tea.DisableMouse
	} else {
		flushCmd := model.flushFinalizedScrollbackCmd()
		if flushCmd != nil {
			transitionCmd = tea.Sequence(tea.DisableMouse, tea.ExitAltScreen, flushCmd)
		} else {
			transitionCmd = tea.Sequence(tea.DisableMouse, tea.ExitAltScreen)
		}
	}
	if extraCmd == nil {
		return model, transitionCmd
	}
	return model, tea.Batch(transitionCmd, extraCmd)
}

func focusModeMouseCmd(mouseMode bool) tea.Cmd {
	if mouseMode {
		return tea.EnableMouseAllMotion
	}
	return tea.DisableMouse
}

func (m FullScreenOutputStateModel) Init() tea.Cmd { return nil }

func (m FullScreenOutputStateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case component.BashModalTerminateMsg:
		if m.rewindPreview != nil {
			return m, nil
		}
		return m, m.terminateBashCmd(msg)
	case subagentSeedMsg:
		if m.applySubagentSeedState(msg) && m.rewindPreview == nil {
			m.OutputBox.SetSubagentInfos(m.subagentWidgetInfos())
			m.syncLiveStatus(time.Now())
			m.resize(m.ViewWidth, m.ViewHeight)
		}
		return m, nil
	case bashJobsSeedMsg:
		if m.applyBashJobsSeedState(msg) && m.rewindPreview == nil {
			m.OutputBox.SetBashStates(m.bashWidgetStatuses())
			m.OutputBox.SetBashLiveData(m.bashLiveDataMap(m.canTerminateBash()), m.canTerminateBash())
			m.syncLiveStatus(time.Now())
			return m, m.ensureActivityTick()
		}
		return m, nil
	case subagentTranscriptMsg:
		if m.applySubagentTranscript(msg) && m.ActiveTabID == msg.SubagentID {
			m.bindActiveConversation()
			m.OutputBox.FocusLastRow()
		}
		return m, nil
	case component.OpenSubagentFocusMsg:
		if m.rewindPreview != nil {
			return m, nil
		}
		prevTabID := m.ActiveTabID
		prevRow := m.OutputBox.FocusedRow
		prevYOffset := m.OutputBox.Viewport.YOffset
		if m.OpenSubagentTab(msg.SubagentID) {
			if msg.SubagentID != prevTabID {
				m.navStack = append(m.navStack, focusNavEntry{
					tabID:      prevTabID,
					focusedRow: prevRow,
					yOffset:    prevYOffset,
				})
			}
			m.SessionError = ""
			m.OutputBox.ResetCapture()
			m.OutputBox.FocusedRow = -1
			m.bindActiveConversation()
			m.OutputBox.Title = activeOutputTitle(m.GlobalState)
			m.OutputBox.FocusLastRow()
			return m, m.loadSubagentTranscriptCmd(msg.SubagentID)
		}
		m.SessionError = subagentTranscriptUnavailableNotice
		return m, nil
	case bashTerminateResultMsg:
		if msg.err != nil {
			m.SessionError = fmt.Sprintf("terminate bash %s: %v", msg.jobID, msg.err)
		}
		return m, nil
	case subagentControlResultMsg:
		if msg.err != nil {
			m.SessionError = fmt.Sprintf("subagent %s %s: %v", msg.action, msg.subagentID, msg.err)
		} else if msg.action == "background" && msg.backgrounded {
			for _, tab := range m.Subagents {
				if tab != nil && tab.ID == msg.subagentID {
					tab.Background = true
					break
				}
			}
		}
		return m, nil
	case component.OpenTableModalMsg:
		if m.rewindPreview != nil {
			return m, nil
		}
		if data, ok := extractTableModalData(m.OutputBox.Transcript, msg); ok {
			m.TableModal = component.NewTableModalModel(data, m.ViewWidth, m.ViewHeight)
			m.TableModalVisible = true
		}
		return m, nil
	case component.TableModalCloseMsg:
		m.TableModalVisible = false
		return m, nil
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		if handled, cmd := m.GlobalState.handleForceQuitPromptKey(key); handled {
			return m, cmd
		}
		if key.String() == "ctrl+d" {
			if reason := m.focusQuitBlockerReason(); reason != "" {
				m.GlobalState.openForceQuitPrompt(reason)
				return m, nil
			}
			m.GlobalState.openForceQuitPrompt("Exit from Focus Mode")
			return m, nil
		}
		if key.String() == "ctrl+c" {
			if reason := m.focusQuitBlockerReason(); reason != "" {
				m.GlobalState.openForceQuitPrompt(reason)
				return m, nil
			}
		}
	}
	if m.TableModalVisible {
		if _, ok := msg.(tea.KeyMsg); ok {
			var cmd tea.Cmd
			m.TableModal, cmd = m.TableModal.Update(msg)
			return m, cmd
		}
		if mouse, ok := msg.(tea.MouseMsg); ok {
			if m.MouseMode && mouse.Action == tea.MouseActionPress && tea.MouseEvent(mouse).IsWheel() {
				var cmd tea.Cmd
				m.TableModal, cmd = m.TableModal.Update(mouse)
				return m, cmd
			}
			return m, nil
		}
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		if m.HelpVisible {
			switch key.String() {
			case "esc", "?":
				m.HelpVisible = false
				return m, nil
			case "q", "ctrl+c":
				return m.exitFocusModeToBasic(nil, nil)
			default:
				return m, nil
			}
		}
		if m.rewindPreview == nil {
			if key.Type == tea.KeyCtrlP {
				m.TokenPeekVisible = !m.TokenPeekVisible
				if data := m.dataClient(); data != nil {
					return m, saveTUISetting(data, component.SettingKeyTokenPeek, strconv.FormatBool(m.TokenPeekVisible))
				}
				return m, nil
			}
			if key.String() == "ctrl+n" && m.CycleTab(1) {
				m.OutputBox.ResetCapture()
				m.OutputBox.FocusedRow = -1
				m.bindActiveConversation()
				m.OutputBox.Title = activeOutputTitle(m.GlobalState)
				m.OutputBox.FocusLastRow()
				return m, m.loadSubagentTranscriptCmd(m.ActiveTabID)
			}
			if key.String() == "ctrl+b" && m.CycleTab(-1) {
				m.OutputBox.ResetCapture()
				m.OutputBox.FocusedRow = -1
				m.bindActiveConversation()
				m.OutputBox.Title = activeOutputTitle(m.GlobalState)
				m.OutputBox.FocusLastRow()
				return m, m.loadSubagentTranscriptCmd(m.ActiveTabID)
			}
		}
	}
	previousToken := m.LatestToken
	previousMouseMode := m.MouseMode
	sessionUpdate := (&m.GlobalState).Update(msg)
	m.OutputBox.Title = activeOutputTitle(m.GlobalState)
	if sessionUpdate.Handled {
		if sessionUpdate.TUISettingsChanged && m.MouseMode != previousMouseMode {
			sessionUpdate.Command = tea.Batch(focusModeMouseCmd(m.MouseMode), sessionUpdate.Command)
		}
		statusTime := time.Now()
		if sessionUpdate.ActivityTick {
			statusTime = time.Time(msg.(activityTickMsg))
		}
		if sessionUpdate.TokenPeek != "" {
			m.peekActive = true
			m.peekFrame = (m.peekFrame + 1) % len(fullScreenPeekFrames)
			m.peekColorIndex = (m.peekColorIndex + 1) % len(fullScreenPeekColors)
		} else if previousToken != "" && m.LatestToken == "" {
			m.peekActive = false
		}
		if sessionUpdate.RefreshConversation && m.rewindPreview == nil {
			m.OutputBox.SyncMetadataNoRefresh(
				m.PauseState,
				m.bashWidgetStatuses(),
				m.bashLiveDataMap(m.canTerminateBash()),
				m.canTerminateBash(),
				m.subagentWidgetInfos(),
				outputLiveStatus(m.GlobalState.viewedState(), statusTime),
			)
			m.bindActiveConversation()
			m.syncTableModalLive()
		} else {
			m.OutputBox.SetPauseState(m.PauseState)
			if sessionUpdate.BashUpdated != "" && m.rewindPreview == nil {
				m.OutputBox.SyncMetadataNoRefresh(
					m.PauseState,
					m.bashWidgetStatuses(),
					m.bashLiveDataMap(m.canTerminateBash()),
					m.canTerminateBash(),
					m.OutputBox.SubagentInfos,
					m.OutputBox.LiveStatus,
				)
				m.OutputBox.Refresh()
			}
		}
		if sessionUpdate.WindowSize {
			windowSize := msg.(tea.WindowSizeMsg)
			m.resize(windowSize.Width, windowSize.Height)
			if m.rewindPreview != nil {
				m.OutputBox.CenterOnItem(m.rewindPreview.targetItemID)
			}
		}
		if sessionUpdate.SpinnerTick && m.rewindPreview == nil {
			m.OutputBox.AdvanceToolSpinner()
		}
		if m.rewindPreview == nil {
			m.syncLiveStatus(statusTime)
		}
		if sessionUpdate.Selection != nil && m.rewindPreview == nil {
			return m.exitFocusModeToBasic(sessionUpdate.Selection, sessionUpdate.Command)
		}
		return m, sessionUpdate.Command
	}

	if mouse, ok := msg.(tea.MouseMsg); ok {
		if m.MouseMode && m.rewindPreview == nil && !m.HelpVisible && mouse.Action == tea.MouseActionMotion {
			if mouse.Y >= 0 && mouse.Y < m.contentHeight() {
				m.OutputBox.HoverAtRow(m.OutputBox.Viewport.YOffset + mouse.Y)
			}
			return m, nil
		}
		if m.rewindPreview == nil && !m.HelpVisible && mouse.Action == tea.MouseActionPress && mouse.Button == tea.MouseButtonLeft {
			if mouse.Y >= 0 && mouse.Y < m.contentHeight() {
				cmd := m.OutputBox.ClickAt(mouse.X, m.OutputBox.Viewport.YOffset+mouse.Y)
				return m, cmd
			}
			if m.MouseMode && m.showFollowPill() && mouse.Y == m.ViewHeight-2 {
				m.OutputBox.MoveFocusToEnd()
				m.OutputBox.Viewport.GotoBottom()
				return m, nil
			}
			if mouse.Y == m.ViewHeight-1 {
				return m.handleBottomBarClick(mouse.X)
			}
			return m, nil
		}
		switch mouse.Button {
		case tea.MouseButtonWheelUp:
			m.scroll(-3)
		case tea.MouseButtonWheelDown:
			m.scroll(3)
		}
		return m, nil
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	if key.String() == "?" {
		m.HelpVisible = !m.HelpVisible
		return m, nil
	}
	if m.rewindPreview != nil {
		switch key.String() {
		case "esc", "q", "ctrl+c":
			return m.exitFocusModeToBasic(nil, nil)
		case "up", "k":
			m.scroll(-1)
		case "down", "j":
			m.scroll(1)
		case "pgup":
			m.scroll(-m.contentHeight())
		case "pgdown":
			m.scroll(m.contentHeight())
		case "home":
			m.OutputBox.Viewport.SetYOffset(0)
		case "end", "G":
			m.OutputBox.Viewport.GotoBottom()
		}
		return m, nil
	}

	// Captured navigation item (e.g. overflowing Markdown Table) receives keys first.
	if m.OutputBox.CapturedItemID != "" {
		if key.String() == "ctrl+c" {
			return m.exitFocusModeToBasic(nil, nil)
		}
		var cmd tea.Cmd
		m.OutputBox, cmd = m.OutputBox.Update(key)
		return m, cmd
	}

	// Action bar row: route button navigation/activation to OutputBox instead of
	// cycling subagent tabs with left/right; route Esc only when confirming stop.
	if m.OutputBox.IsOnActionBarRow() {
		switch key.String() {
		case "left", "right", "h", "l", "enter", "y", "Y", "n", "N":
			var cmd tea.Cmd
			m.OutputBox, cmd = m.OutputBox.Update(key)
			return m, cmd
		case "esc":
			if m.OutputBox.IsBashConfirmActive() {
				var cmd tea.Cmd
				m.OutputBox, cmd = m.OutputBox.Update(key)
				return m, cmd
			}
		}
	}

	// Session-level interactions (Subagent Focus Mode).
	if tab := m.ActiveSubagentTab(); tab != nil {
		switch key.String() {
		case "left":
			return m, m.switchSubagentTab(-1)
		case "right":
			return m, m.switchSubagentTab(1)
		case "x":
			if isSubagentActive(tab.Status) && m.SessionRole != "viewer" {
				now := time.Now()
				if m.subagentStopConfirmActive(tab.ID, now) {
					m.SubagentStopConfirmID = ""
					m.SubagentStopConfirmUntil = time.Time{}
					return m, m.terminateSubagentCmd(tab.ID, "terminated by user")
				}
				m.SubagentStopConfirmID = tab.ID
				m.SubagentStopConfirmUntil = now.Add(stopConfirmationWindow)
			}
			return m, nil
		case "b":
			if isSubagentActive(tab.Status) && !tab.Background && m.SessionRole != "viewer" {
				return m, m.backgroundSubagentCmd(tab.ID)
			}
			return m, nil
		case "d":
			if isSubagentFinished(tab.Status) {
				dismissedID := tab.ID
				if m.DismissSubagent(dismissedID) {
					if popped, cmd := m.popFocusNav(dismissedID, true); popped {
						return m, cmd
					}
					if m.ActiveSubagentTab() == nil {
						return m.exitFocusModeToBasic(nil, nil)
					}
					m.OutputBox.ResetCapture()
					m.OutputBox.FocusedRow = -1
					m.bindActiveConversation()
					m.OutputBox.FocusLastRow()
					return m, m.loadSubagentTranscriptCmd(m.ActiveTabID)
				}
			}
			return m, nil
		}
	}

	switch key.String() {
	case "ctrl+c":
		return m.exitFocusModeToBasic(nil, nil)
	case "esc", "q":
		return m.exitOrPopFocus()
	case "up", "k":
		m.OutputBox.MoveFocusRow(-1)
		m.keepFocusedRowAboveFollowPill()
	case "down", "j":
		m.OutputBox.MoveFocusRow(1)
		m.keepFocusedRowAboveFollowPill()
	case "'":
		m.OutputBox.ToggleFocusedWidgetExpansion()
	case "enter", " ":
		return m, m.OutputBox.ActivateFocusedLine()
	case "pgup":
		m.OutputBox.MoveFocusRow(-max(1, m.contentHeight()))
		m.keepFocusedRowAboveFollowPill()
	case "pgdown":
		m.OutputBox.MoveFocusRow(max(1, m.contentHeight()))
		m.keepFocusedRowAboveFollowPill()
	case "home":
		m.OutputBox.FocusFirstRow()
	case "end", "G":
		m.OutputBox.MoveFocusToEnd()
	}
	return m, nil
}

func (m FullScreenOutputStateModel) View() string {
	if !m.Initialized || m.ViewWidth <= 0 || m.ViewHeight <= 0 {
		return ""
	}
	if m.ViewHeight == 1 {
		return m.statusBar()
	}

	lines := m.displayLines()
	contentHeight := m.contentHeight()
	start := min(m.OutputBox.Viewport.YOffset, max(0, len(lines)-contentHeight))
	end := min(len(lines), start+contentHeight)
	visible := append([]string(nil), lines[start:end]...)
	for len(visible) < contentHeight {
		visible = append(visible, "")
	}
	if m.showFollowPill() {
		visible = append(visible, m.followPillBar())
	}
	view := strings.Join(append(visible, m.statusBar()), "\n")
	if m.TableModalVisible {
		view = overlayModal(view, m.TableModal.View(), m.ViewWidth, m.ViewHeight)
		if m.ForceQuitPromptVisible {
			return attachBottomPromptBar(view, renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, m.ViewWidth), m.ViewWidth, m.ViewHeight)
		}
		return view
	}
	if m.HelpVisible {
		view = m.overlayHelp(view)
		if m.ForceQuitPromptVisible {
			return attachBottomPromptBar(view, renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, m.ViewWidth), m.ViewWidth, m.ViewHeight)
		}
		return view
	}
	return view
}

func (m *FullScreenOutputStateModel) syncHeaderBanner(width int) {
	if width <= 0 {
		width = m.ViewWidth
	}
	if m.rewindPreview == nil && m.ActiveSubagentTab() == nil && width > 0 {
		m.OutputBox.HeaderBanner = renderWelcomeBanner(AppVersion(), m.welcomeDirectory(), width)
		return
	}
	m.OutputBox.HeaderBanner = ""
}

func (m *FullScreenOutputStateModel) resize(width, height int) {
	if width <= 0 || height <= 0 {
		return
	}
	m.syncHeaderBanner(width)
	m.OutputBox.SetSize(width, height)
	if m.TableModalVisible {
		m.TableModal.SetSize(width, height)
	}
}

func (m *FullScreenOutputStateModel) syncTableModalLive() {
	if !m.TableModalVisible || m.OutputBox.Transcript == nil {
		return
	}
	data, ok := extractTableModalData(m.OutputBox.Transcript, component.OpenTableModalMsg{
		ItemID:     m.TableModal.Data.ItemID,
		TableIndex: m.TableModal.Data.TableIndex,
		Reasoning:  m.TableModal.Data.Reasoning,
	})
	if ok {
		m.TableModal.ApplyUpdate(data.Table)
	}
}

func (m *FullScreenOutputStateModel) bindActiveConversation() {
	m.syncHeaderBanner(m.ViewWidth)
	if conversation := m.ActiveConversation(); conversation != nil {
		m.OutputBox.Conversation = conversation
		m.OutputBox.Transcript = conversation.Transcript
		m.OutputBox.Refresh()
	}
	m.syncLiveStatus(time.Now())
}

func (m *FullScreenOutputStateModel) syncLiveStatus(now time.Time) {
	m.OutputBox.SetLiveStatus(outputLiveStatus(m.GlobalState.viewedState(), now))
}

// displayLines returns the rendered transcript lines plus one trailing empty
// breathing-room line when non-empty, so scrolling to the bottom leaves 1 blank
// row directly above the Focus Mode bottom bar.
func (m FullScreenOutputStateModel) displayLines() []string {
	if m.OutputBox.Content == "" {
		return nil
	}
	return append(strings.Split(m.OutputBox.Content, "\n"), "")
}

func (m *FullScreenOutputStateModel) scroll(delta int) {
	baseHeight := max(0, m.ViewHeight-1)
	maxOffset := max(0, len(m.displayLines())-baseHeight)
	m.OutputBox.Viewport.SetYOffset(min(max(0, m.OutputBox.Viewport.YOffset+delta), maxOffset))
}

// keepFocusedRowAboveFollowPill advances Viewport.YOffset when the follow pill
// reserves the bottom content row so keyboard focus never sits behind the pill.
func (m *FullScreenOutputStateModel) keepFocusedRowAboveFollowPill() {
	if !m.showFollowPill() {
		return
	}
	row := m.OutputBox.FocusedRow
	if row < 0 {
		return
	}
	visibleHeight := m.contentHeight()
	if visibleHeight <= 0 {
		return
	}
	if row >= m.OutputBox.Viewport.YOffset+visibleHeight {
		baseHeight := max(0, m.ViewHeight-1)
		maxOffset := max(0, len(m.displayLines())-baseHeight)
		target := min(max(0, row-visibleHeight+1), maxOffset)
		m.OutputBox.Viewport.SetYOffset(target)
	}
}

func (m FullScreenOutputStateModel) showFollowPill() bool {
	if m.ViewHeight < 3 || m.rewindPreview != nil || m.TableModalVisible || m.HelpVisible || m.ForceQuitPromptVisible || m.OutputBox.CapturedItemID != "" {
		return false
	}
	if len(m.displayLines()) <= m.ViewHeight-1 {
		return false
	}
	return !m.OutputBox.Viewport.AtBottom()
}

func (m FullScreenOutputStateModel) contentHeight() int {
	if m.showFollowPill() {
		return max(0, m.ViewHeight-2)
	}
	return max(0, m.ViewHeight-1)
}

var (
	followPillActiveStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#FBBF24")).
				Background(lipgloss.Color("#451A03")).
				Bold(true).
				Padding(0, 2)
	followPillIdleStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#D1D5DB")).
				Background(lipgloss.Color("#2D3748")).
				Padding(0, 2)
)

func (m FullScreenOutputStateModel) followPillBar() string {
	label := "↓ Jump to bottom (End / G)"
	style := followPillIdleStyle
	if m.hasReceivingActivity() {
		label = "↓ Follow latest (End / G)"
		style = followPillActiveStyle
	}
	maxLabelWidth := max(1, m.ViewWidth-style.GetHorizontalFrameSize())
	pill := style.Render(ansi.Truncate(label, maxLabelWidth, "…"))
	return lipgloss.PlaceHorizontal(m.ViewWidth, lipgloss.Center, pill)
}

func (m FullScreenOutputStateModel) focusQuitBlockerReason() string {
	switch {
	case m.Receiving && m.CancelRequested:
		return "Cancellation is still waiting on the hub"
	case m.GlobalState.isSandboxInitiating():
		return "Sandbox is still starting"
	case m.SessionError != "":
		return "Hub connection dropped or unresponsive"
	default:
		return ""
	}
}

func (m FullScreenOutputStateModel) statusBar() string {
	if m.ForceQuitPromptVisible {
		return renderForceQuitPromptBar(m.ForceQuitPromptReason, m.ForceQuitSelectedYes, m.ViewWidth)
	}
	if m.rewindPreview != nil {
		leftWidth, centerWidth, rightWidth := fullScreenStatusColumnWidths(m.ViewWidth)
		left := ansi.Truncate("REWIND PREVIEW · Esc/q return to picker", leftWidth, "…")
		right := ansi.Truncate("↑/↓ scroll · Enter disabled", rightWidth, "")
		return fullScreenStatusColumn(leftWidth, lipgloss.Left, left) +
			fullScreenStatusColumn(centerWidth, lipgloss.Center, ansi.Truncate(m.scrollPercent(), centerWidth, "")) +
			fullScreenStatusColumn(rightWidth, lipgloss.Right, right)
	}
	if m.OutputBox.CapturedItemID != "" {
		return m.renderActionHintBar(m.OutputBox.CapturedItemHints(), "")
	}
	if m.OutputBox.IsBashConfirmActive() || m.OutputBox.IsOnJumpNoticeRow() || m.OutputBox.IsOnCapturableTableRow() {
		return m.renderActionHintBar(m.OutputBox.FocusedLineHints(), "")
	}
	if tab := m.ActiveSubagentTab(); tab != nil {
		return m.renderSubagentFocusBar(tab)
	}
	leftWidth, centerWidth, rightWidth := fullScreenStatusColumnWidths(m.ViewWidth)
	left := m.statusSegment(leftWidth)
	right := m.mouseHelpSegment(rightWidth)
	return fullScreenStatusColumn(leftWidth, lipgloss.Left, left) +
		fullScreenStatusColumn(centerWidth, lipgloss.Center, ansi.Truncate(m.scrollPercent(), centerWidth, "")) +
		fullScreenStatusColumn(rightWidth, lipgloss.Right, right)
}

func (m FullScreenOutputStateModel) subagentSessionHints(tab *SubagentTabState) []component.ActionHint {
	if tab == nil {
		return nil
	}
	var hints []component.ActionHint
	if isSubagentActive(tab.Status) && m.SessionRole != "viewer" {
		hints = append(hints, component.ActionHint{Key: "x", Label: "Stop", Action: "subagent_stop"})
		if !tab.Background {
			hints = append(hints, component.ActionHint{Key: "b", Label: "Background", Action: "subagent_bg"})
		}
	}
	if isSubagentFinished(tab.Status) {
		hints = append(hints, component.ActionHint{Key: "d", Label: "Dismiss", Action: "subagent_dismiss"})
	}
	if len(m.VisibleSubagents()) > 1 {
		hints = append(hints, component.ActionHint{Key: "←/→", Label: "Switch", Action: "subagent_next"})
	}
	hints = append(hints, component.ActionHint{Key: "Esc", Label: "Back", Action: "exit_focus"})
	return hints
}

func (m FullScreenOutputStateModel) renderSubagentFocusBar(tab *SubagentTabState) string {
	if m.subagentStopConfirmActive(tab.ID, time.Now()) {
		profile := strings.TrimSpace(tab.Name)
		if profile == "" {
			profile = tab.ID
		}
		text := fmt.Sprintf("Press [x] again to stop %s · [Esc] Back", profile)
		return subagentConfirmBarStyle.Width(max(1, m.ViewWidth)).Render(ansi.Truncate(text, max(1, m.ViewWidth-2), "…"))
	}
	profile := strings.TrimSpace(tab.Name)
	if profile == "" {
		profile = tab.ID
	}
	mode := "fg"
	if tab.Background {
		mode = "bg"
	}
	prefix := fmt.Sprintf("Subagent: %s [%s %s]", profile, tab.Status, mode)
	hints := append(m.OutputBox.FocusedLineHints(), m.subagentSessionHints(tab)...)
	return m.renderActionHintBar(hints, prefix)
}

func (m FullScreenOutputStateModel) renderActionHintBar(hints []component.ActionHint, prefix string) string {
	text, _ := buildActionHintBar(hints, prefix)
	return fullScreenStatusColumn(m.ViewWidth, lipgloss.Left, text)
}

func buildActionHintBar(hints []component.ActionHint, prefix string) (string, []component.MouseHitRegion) {
	var b strings.Builder
	var hits []component.MouseHitRegion
	col := 0
	if prefix != "" {
		b.WriteString(prefix)
		col += ansi.StringWidth(prefix)
	}
	for _, h := range hints {
		if col > 0 {
			b.WriteString(" · ")
			col += 3
		}
		chip := fmt.Sprintf("[%s] %s", h.Key, h.Label)
		startX := col
		b.WriteString(chip)
		col += ansi.StringWidth(chip)
		if h.Action != "" {
			hits = append(hits, component.MouseHitRegion{
				StartX: startX,
				EndX:   col,
				Action: h.Action,
			})
		}
	}
	return b.String(), hits
}

func (m FullScreenOutputStateModel) handleBottomBarClick(x int) (tea.Model, tea.Cmd) {
	if m.rewindPreview != nil {
		return m, nil
	}
	// 1. Captured item action bar (e.g. overflowing Markdown Table).
	if m.OutputBox.CapturedItemID != "" {
		_, hits := buildActionHintBar(m.OutputBox.CapturedItemHints(), "")
		for _, h := range hits {
			if x >= h.StartX && x < h.EndX {
				if h.Action == "release_capture" {
					m.OutputBox.ClearCapture()
					return m, nil
				}
				return m, m.OutputBox.HandleInlineAction(m.OutputBox.CapturedItemID, h.Action)
			}
		}
		return m, nil
	}
	// 2. Active Bash termination confirmation bar, jump-back completion notice, or capturable table hint.
	if m.OutputBox.IsBashConfirmActive() || m.OutputBox.IsOnJumpNoticeRow() || m.OutputBox.IsOnCapturableTableRow() {
		_, hits := buildActionHintBar(m.OutputBox.FocusedLineHints(), "")
		for _, h := range hits {
			if x >= h.StartX && x < h.EndX {
				switch h.Action {
				case "activate_line":
					return m, m.OutputBox.ActivateFocusedLine()
				case "toggle_expand":
					m.OutputBox.ToggleFocusedWidgetExpansion()
					return m, nil
				default:
					return m, m.OutputBox.HandleInlineAction(m.OutputBox.FocusedItemID(), h.Action)
				}
			}
		}
		return m, nil
	}
	// 3. Subagent session action bar (line hints + session hints).
	if tab := m.ActiveSubagentTab(); tab != nil {
		profile := strings.TrimSpace(tab.Name)
		if profile == "" {
			profile = tab.ID
		}
		mode := "fg"
		if tab.Background {
			mode = "bg"
		}
		prefix := fmt.Sprintf("Subagent: %s [%s %s]", profile, tab.Status, mode)
		hints := append(m.OutputBox.FocusedLineHints(), m.subagentSessionHints(tab)...)
		_, hits := buildActionHintBar(hints, prefix)
		for _, h := range hits {
			if x >= h.StartX && x < h.EndX {
				switch h.Action {
				case "activate_line":
					return m, m.OutputBox.ActivateFocusedLine()
				case "toggle_expand":
					m.OutputBox.ToggleFocusedWidgetExpansion()
					return m, nil
				case "subagent_stop":
					return m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
				case "subagent_bg":
					return m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}})
				case "subagent_dismiss":
					return m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
				case "subagent_next":
					return m, m.switchSubagentTab(1)
				case "exit_focus":
					return m.exitOrPopFocus()
				default:
					return m, m.OutputBox.HandleInlineAction(m.OutputBox.FocusedItemID(), h.Action)
				}
			}
		}
		return m, nil
	}
	// 3. Primary Focus Mode right-aligned Help [?] / Peek chips.
	leftW, centerW, rightW := fullScreenStatusColumnWidths(m.ViewWidth)
	rightStart := leftW + centerW
	if x >= rightStart && x < rightStart+rightW {
		rightText := ansi.Strip(m.mouseHelpSegment(rightW))
		padLeft := max(0, rightW-ansi.StringWidth(rightText))
		relX := x - rightStart - padLeft
		if idx := strings.Index(rightText, "Help [?]"); idx >= 0 {
			start := ansi.StringWidth(rightText[:idx])
			end := start + ansi.StringWidth("Help [?]")
			if relX >= start && relX < end {
				m.HelpVisible = !m.HelpVisible
				return m, nil
			}
		}
		if idx := strings.Index(rightText, "Peek"); idx >= 0 {
			start := ansi.StringWidth(rightText[:idx])
			end := start + ansi.StringWidth("Peek")
			if relX >= start && relX < end {
				return m.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
			}
		}
	}
	return m, nil
}

var fullScreenStatusBarStyle = lipgloss.NewStyle().
	Background(lipgloss.Color("#4A4A4A")).
	Foreground(lipgloss.Color("#F5F5F5"))

var fullScreenStatusActiveStyle = fullScreenStatusBarStyle.Foreground(lipgloss.Color("#F5F5F5"))

var fullScreenStatusInactiveStyle = fullScreenStatusBarStyle.Foreground(lipgloss.Color("#9CA3AF"))

var fullScreenStatusErrorStyle = fullScreenStatusBarStyle.Foreground(lipgloss.Color("#F87171"))

var fullScreenStatusReadyStyle = fullScreenStatusBarStyle.Foreground(lipgloss.Color("#4ADE80"))

var fullScreenPeekFrames = component.ClockwiseDot.Frames

var fullScreenPeekColors = []lipgloss.Color{"#2DD4BF", "#60A5FA", "#C084FC", "#FB923C"}

func fullScreenStatusColumn(width int, alignment lipgloss.Position, content string) string {
	if width <= 0 {
		return ""
	}
	return fullScreenStatusBarStyle.Width(width).Align(alignment).Render(ansi.Truncate(content, width, ""))
}

func fullScreenStatusColumnWidths(width int) (int, int, int) {
	if width <= 0 {
		return 0, 0, 0
	}
	left := width / 3
	center := width / 3
	return left, center, width - left - center
}

func (m FullScreenOutputStateModel) statusSegment(width int) string {
	if width <= 0 {
		return ""
	}
	status := fullScreenTurnStatus(m.GlobalState)
	indicator := m.activityCell()
	prefix := indicator
	if indicator != "" && ansi.StringWidth(prefix) < width {
		prefix += fullScreenStatusBarStyle.Render(" ")
	}
	statusWidth := max(0, width-ansi.StringWidth(prefix))
	if ansi.StringWidth(status) > statusWidth {
		status = compactFullScreenTurnStatus(m.GlobalState)
	}
	return prefix + fullScreenStatusBarStyle.Render(ansi.Truncate(status, statusWidth, ""))
}

func (m FullScreenOutputStateModel) activityCell() string {
	global := m.GlobalState
	switch {
	case persistenceWarningText(global.SessionError) != "":
		return fullScreenStatusErrorStyle.Render("!")
	case global.SessionError != "" || global.TurnPhase == agent.TurnPhaseFailed:
		return fullScreenStatusErrorStyle.Render("✕")
	case global.PauseState == agent.PauseStatePaused:
		return fullScreenStatusBarStyle.Foreground(lipgloss.Color("#F59E0B")).Render("⏸")
	case global.PauseState == agent.PauseStatePausing:
		return fullScreenStatusBarStyle.Foreground(lipgloss.Color("#F59E0B")).Render(strings.TrimSpace(ansi.Strip(m.OutputBox.SpinnerView())))
	case fullScreenTurnIsActive(global):
		if m.TokenPeekVisible {
			color := lipgloss.Color("#6B7280")
			if m.peekActive {
				color = fullScreenPeekColors[m.peekColorIndex]
			}
			frame := strings.TrimSpace(fullScreenPeekFrames[m.peekFrame])
			return fullScreenStatusBarStyle.Foreground(color).Render(frame)
		}
		return fullScreenStatusActiveStyle.Blink(true).Render("●")
	case fullScreenTurnIsReady(global):
		return fullScreenStatusReadyStyle.Render("✓")
	default:
		return ""
	}
}

func fullScreenTurnIsActive(global GlobalState) bool {
	if global.isSandboxInitiating() {
		return true
	}
	if !global.Receiving {
		return false
	}
	if global.CancelRequested {
		return true
	}
	switch global.TurnPhase {
	case agent.TurnPhaseConnecting,
		agent.TurnPhaseSendingRequest,
		agent.TurnPhaseEvaluatingContext,
		agent.TurnPhaseStreamingText,
		agent.TurnPhaseStreamingReasoning,
		agent.TurnPhaseStreamingToolCall,
		agent.TurnPhaseExecutingTool,
		agent.TurnPhaseWaitingForModel,
		agent.TurnPhaseWaitingForSubagent,
		agent.TurnPhaseCheckingProvider,
		agent.TurnPhaseProviderReachable,
		agent.TurnPhaseProviderUnavailable,
		agent.TurnPhaseCompacting:
		return true
	default:
		return false
	}
}

func fullScreenTurnIsReady(global GlobalState) bool {
	if global.Receiving || global.CancelRequested || global.SessionError != "" || global.isSandboxInitiating() {
		return false
	}
	switch global.TurnPhase {
	case "", agent.TurnPhaseCompleted, agent.TurnPhaseCompacted:
		return true
	default:
		return false
	}
}

func (m FullScreenOutputStateModel) mouseHelpSegment(width int) string {
	mouseStyle := fullScreenStatusInactiveStyle
	if m.MouseMode {
		mouseStyle = fullScreenStatusActiveStyle
	}
	peekStyle := fullScreenStatusInactiveStyle
	if m.TokenPeekVisible {
		peekStyle = fullScreenStatusActiveStyle
	}
	return ansi.Truncate(
		mouseStyle.Render("Mouse")+fullScreenStatusBarStyle.Render("  ")+peekStyle.Render("Peek")+fullScreenStatusBarStyle.Render("  Help [?]"),
		width,
		"",
	)
}

func compactFullScreenTurnStatus(global GlobalState) string {
	if warning := persistenceWarningText(global.SessionError); warning != "" {
		return warning
	}
	if global.SessionError != "" || global.TurnPhase == agent.TurnPhaseFailed {
		return "Failed"
	}
	if global.PauseState == agent.PauseStatePaused {
		return "Paused"
	}
	if global.PauseState == agent.PauseStatePausing {
		return "Pausing"
	}
	if global.isSandboxInitiating() {
		return "Sandbox"
	}
	if global.Receiving && global.CancelRequested {
		return "Cancel"
	}
	switch global.TurnPhase {
	case agent.TurnPhaseConnecting:
		return "Connect"
	case agent.TurnPhaseSendingRequest:
		return "Send"
	case agent.TurnPhaseEvaluatingContext:
		return "Eval"
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		return "Stream"
	case agent.TurnPhaseStreamingToolCall, agent.TurnPhaseExecutingTool:
		return "Tool"
	case agent.TurnPhaseWaitingForModel, agent.TurnPhaseWaitingForSubagent, agent.TurnPhaseCheckingProvider, agent.TurnPhaseProviderReachable, agent.TurnPhaseProviderUnavailable:
		return "Wait"
	case agent.TurnPhaseCompacting:
		return "Compact"
	case agent.TurnPhaseNoRecentActivity:
		return "No activity"
	case agent.TurnPhaseCanceled:
		return "Canceled"
	case agent.TurnPhaseFailed:
		return "Failed"
	default:
		return "Ready"
	}
}

func (m FullScreenOutputStateModel) overlayHelp(view string) string {
	modal := m.helpModal()
	if modal == "" || m.contentHeight() <= 0 {
		return view
	}
	modalWidth, modalHeight := lipgloss.Width(modal), lipgloss.Height(modal)
	if modalWidth > m.ViewWidth || modalHeight > m.contentHeight() {
		return view
	}
	left := max(0, (m.ViewWidth-modalWidth)/2)
	top := max(0, (m.contentHeight()-modalHeight)/2)
	lines := strings.Split(view, "\n")
	for index, modalLine := range strings.Split(modal, "\n") {
		row := top + index
		if row >= len(lines)-1 {
			break
		}
		prefix := ansi.Cut(lines[row], 0, left)
		prefix += strings.Repeat(" ", max(0, left-ansi.StringWidth(prefix)))
		suffix := ansi.Cut(lines[row], left+modalWidth, m.ViewWidth)
		lines[row] = prefix + modalLine + suffix
	}
	return strings.Join(lines, "\n")
}

func (m FullScreenOutputStateModel) helpModal() string {
	innerWidth := min(46, max(1, m.ViewWidth-4))
	style := lipgloss.NewStyle().
		Width(innerWidth).
		Padding(0, 1).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("#94A3B8")).
		Background(lipgloss.Color("#1F1F1F")).
		Foreground(lipgloss.Color("#F5F5F5"))
	for _, lines := range [][]string{
		{"FOCUS MODE KEYS", "", "Esc           Release table / back / exit", "q Ctrl+C      Return to basic", "Up/k Down/j   Move line (←→ bar / tab)", "Enter         Toggle title / activate / pan", "'             Expand / collapse widget", "Ctrl+P        Toggle peek", "Ctrl+E        Toggle mouse", "?             Toggle help", "PgUp/PgDn Home/End  Page / boundary"},
		{"FOCUS MODE KEYS", "Esc back", "q/Ctrl+C return", "' expand", "Ctrl+P peek", "Ctrl+E mouse", "? help"},
		{"? closes help"},
	} {
		content := make([]string, len(lines))
		for index, line := range lines {
			content[index] = ansi.Truncate(line, innerWidth, "")
		}
		modal := style.Render(strings.Join(content, "\n"))
		if lipgloss.Height(modal) <= m.contentHeight() {
			return modal
		}
	}
	return ""
}

func (m FullScreenOutputStateModel) scrollPercent() string {
	lineCount := len(m.displayLines())
	maxOffset := max(0, lineCount-m.contentHeight())
	if maxOffset == 0 {
		return "100%"
	}
	offset := min(max(0, m.OutputBox.Viewport.YOffset), maxOffset)
	return strconv.Itoa(offset*100/maxOffset) + "%"
}

func (m *FullScreenOutputStateModel) popFocusNav(skipTabID string, skipDismissed bool) (bool, tea.Cmd) {
	for len(m.navStack) > 0 {
		entry := m.navStack[len(m.navStack)-1]
		m.navStack = m.navStack[:len(m.navStack)-1]
		if skipTabID != "" && entry.tabID == skipTabID {
			continue
		}
		var cmd tea.Cmd
		if entry.tabID == "" {
			m.SelectTab("")
		} else {
			if skipDismissed {
				foundVisible := false
				for _, tab := range m.VisibleSubagents() {
					if tab != nil && tab.ID == entry.tabID {
						foundVisible = true
						break
					}
				}
				if !foundVisible {
					continue
				}
				m.SelectTab(entry.tabID)
			} else if !m.OpenSubagentTab(entry.tabID) {
				continue
			}
			cmd = m.loadSubagentTranscriptCmd(entry.tabID)
		}
		m.SessionError = ""
		m.OutputBox.ResetCapture()
		m.OutputBox.FocusedRow = -1
		m.bindActiveConversation()
		m.OutputBox.Title = activeOutputTitle(m.GlobalState)
		if entry.focusedRow >= 0 && len(m.OutputBox.RowOwners) > 0 {
			m.OutputBox.FocusedRow = min(entry.focusedRow, len(m.OutputBox.RowOwners)-1)
		} else {
			m.OutputBox.FocusLastRow()
		}
		m.OutputBox.Refresh()
		m.OutputBox.Viewport.SetYOffset(max(0, entry.yOffset))
		return true, cmd
	}
	return false, nil
}

func (m FullScreenOutputStateModel) exitOrPopFocus() (tea.Model, tea.Cmd) {
	if popped, cmd := m.popFocusNav("", false); popped {
		return m, cmd
	}
	return m.exitFocusModeToBasic(nil, nil)
}

func (m *FullScreenOutputStateModel) switchSubagentTab(delta int) tea.Cmd {
	if !m.cycleSubagentOnly(delta) {
		return nil
	}
	m.OutputBox.ResetCapture()
	m.OutputBox.FocusedRow = -1
	m.bindActiveConversation()
	m.OutputBox.FocusLastRow()
	return m.loadSubagentTranscriptCmd(m.ActiveTabID)
}

func (m FullScreenOutputStateModel) returnToBasic(selection *agent.SelectionRequest) BasicStateModel {
	wasSubagent := m.rewindPreview == nil && m.ActiveSubagentTab() != nil
	if wasSubagent {
		m.SelectTab("")
	}
	model := NewBasicStateModelFromGlobalState(m.GlobalState)
	if m.rewindPreview != nil {
		model.RewindPicker = m.rewindPreview.picker
		model.RewindPicker.SetSize(model.ViewWidth, model.ViewHeight)
		model.RewindPickerVisible = true
		model.Focus = FocusRewindPicker
		model.InputBox.Blur()
		model.resize(model.ViewWidth, model.ViewHeight)
		return model
	}
	model.OutputBox = m.OutputBox
	model.OutputBox.HeaderBanner = ""
	model.OutputBox.ShowFocusIndicator = false
	model.OutputBox.Hovered = false
	model.OutputBox.ResetCapture()
	if wasSubagent {
		model.OutputBox.FocusedRow = -1
	}
	if conv := model.ActiveConversation(); conv != nil {
		model.OutputBox.Conversation = conv
		model.OutputBox.Transcript = conv.Transcript
		model.OutputBox.Refresh()
	}
	model.Focus = FocusInputBox
	model.OutputBox.Focused = false
	model.InputBox.Focus()
	model.syncSessionTitle()
	model.resize(model.ViewWidth, model.ViewHeight)
	if selection == nil {
		return model
	}
	model.openModelSelector(selection)
	return model
}

func fullScreenTurnStatus(global GlobalState) string {
	if warning := persistenceWarningText(global.SessionError); warning != "" {
		return warning
	}
	if global.SessionError != "" || global.TurnPhase == agent.TurnPhaseFailed {
		return "Failed"
	}
	if global.PauseState == agent.PauseStatePaused {
		return "Paused"
	}
	if global.PauseState == agent.PauseStatePausing {
		return "Pausing..."
	}
	if global.isSandboxInitiating() {
		return "Starting sandbox"
	}
	if global.Receiving && global.CancelRequested {
		return "Canceling"
	}
	switch global.TurnPhase {
	case agent.TurnPhaseConnecting:
		return "Connecting"
	case agent.TurnPhaseSendingRequest:
		if global.TurnDetail != "" {
			return "Sending " + global.TurnDetail
		}
		return "Sending request"
	case agent.TurnPhaseEvaluatingContext:
		if global.TurnDetail != "" {
			return "Evaluating context (" + global.TurnDetail + ")"
		}
		return "Evaluating context"
	case agent.TurnPhaseStreamingText, agent.TurnPhaseStreamingReasoning:
		return "Streaming"
	case agent.TurnPhaseStreamingToolCall:
		if global.TurnDetail != "" {
			return "Preparing " + global.TurnDetail
		}
		return "Receiving tool call"
	case agent.TurnPhaseExecutingTool:
		return "Running tool"
	case agent.TurnPhaseWaitingForModel, agent.TurnPhaseCheckingProvider, agent.TurnPhaseProviderReachable, agent.TurnPhaseProviderUnavailable:
		return "Waiting for model"
	case agent.TurnPhaseWaitingForSubagent:
		return "Waiting for subagent"
	case agent.TurnPhaseCompacting:
		return "Compacting"
	case agent.TurnPhaseNoRecentActivity:
		return "No activity"
	case agent.TurnPhaseCanceled:
		return "Canceled"
	case agent.TurnPhaseFailed:
		return "Failed"
	case agent.TurnPhaseCompleted, agent.TurnPhaseCompacted:
		return "Ready"
	default:
		if global.Receiving {
			return "Waiting for model"
		}
		return "Ready"
	}
}
