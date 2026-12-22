package component

import (
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// BashWidgetStatus carries live bash job state for a tool invocation widget.
type BashWidgetStatus struct {
	JobID      string
	State      string
	Background bool
	ExitCode   *int
	PauseState agent.PauseState
}

// OpenBashModalMsg requests opening the Bash Monitor / Review modal for a bash tool invocation.
type OpenBashModalMsg struct {
	ItemID string
	CallID string
	JobID  string
}

// OpenTableModalMsg requests opening the 2D scrollable Table Viewer modal for a markdown table.
type OpenTableModalMsg struct {
	ItemID     string
	TableIndex int
	Reasoning  bool
}

type OutputBoxCompModel struct {
	Content            string
	HeaderBanner       string
	Title              string
	Width              int
	Height             int
	Focused            bool
	Hovered            bool
	ShowFocusIndicator bool
	FocusedRow         int
	Viewport           viewport.Model
	Conversation       *ConversationModel
	Transcript         *transcript.Transcript
	ItemRows           map[string]RowSpan
	RowOwners          []string
	TitleRows          map[string]int
	HitRegions         []MouseHitRegion
	CapturedItemID     string
	CapturableItems    map[string]bool
	HighlightItemID    string
	ExpandedItems      map[string]bool
	CollapsedItems     map[string]bool
	ReasoningCollapsed bool
	LiveStatus         string
	PauseState         agent.PauseState
	BashStates         map[string]BashWidgetStatus
	BashLiveData       map[string]BashModalData
	CanTerminateBash   bool
	InlineBash         map[string]*InlineBashState
	InlineTables       map[string]*InlineTableState
	SubagentInfos      map[string]SubagentWidgetInfo
	renderCache        transcriptRenderCache
	toolSpinner        spinner.Model
}

type scrollAnchor struct {
	itemID string
	row    int
}

func NewOutputBoxModel() OutputBoxCompModel {
	return NewOutputBoxModelWithConversation(NewConversationModel())
}

func NewOutputBoxModelWithConversation(conversation *ConversationModel) OutputBoxCompModel {
	if conversation == nil {
		conversation = NewConversationModel()
	}
	return OutputBoxCompModel{
		Width:           80,
		Title:           "",
		FocusedRow:      -1,
		Viewport:        viewport.New(80, 0),
		Conversation:    conversation,
		Transcript:      conversation.Transcript,
		ItemRows:        make(map[string]RowSpan),
		TitleRows:       make(map[string]int),
		CapturableItems: make(map[string]bool),
		ExpandedItems:   make(map[string]bool),
		CollapsedItems:  make(map[string]bool),
		InlineBash:      make(map[string]*InlineBashState),
		InlineTables:    make(map[string]*InlineTableState),
		toolSpinner:     spinner.New(spinner.WithSpinner(ClockwiseDot)),
	}
}

// SetLiveStatus updates the ephemeral bottom status line without mutating the
// transcript. When unchanged, it is a no-op to avoid redundant renders.
func (m *OutputBoxCompModel) SetLiveStatus(status string) {
	if m.LiveStatus == status {
		return
	}
	m.LiveStatus = status
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

// SetPauseState updates the session pause state used to style spinners (yellow
// while pausing, static ⏸ icon while paused).
func (m *OutputBoxCompModel) SetPauseState(state agent.PauseState) {
	if m.PauseState == state {
		return
	}
	m.PauseState = state
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

// SpinnerView returns the current rendered frame of the tool spinner.
func (m *OutputBoxCompModel) SpinnerView() string {
	return m.toolSpinner.View()
}

// AdvanceToolSpinner refreshes running tool, stateful notice, and ephemeral
// live status widgets with the next dot-spinner frame.
func (m *OutputBoxCompModel) AdvanceToolSpinner() {
	if m.hasActiveSpinner() {
		m.toolSpinner, _ = m.toolSpinner.Update(m.toolSpinner.Tick())
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
}

// AdvanceToolSpinnerTickOnly advances the tool spinner frame when an active
// spinner is present without re-rendering the transcript viewport. Used by
// BasicStateModel so OutputBox.SpinnerView() stays animated in activeTailView()
// without refreshing the hidden OutputBox viewport.
func (m *OutputBoxCompModel) AdvanceToolSpinnerTickOnly() {
	if m.hasActiveSpinner() {
		m.toolSpinner, _ = m.toolSpinner.Update(m.toolSpinner.Tick())
	}
}

// SyncMetadataNoRefresh updates pause, bash, subagent, and ephemeral live
// status fields in one call without triggering refreshTranscript. Callers
// that need an immediate viewport re-render should call Refresh() once after.
func (m *OutputBoxCompModel) SyncMetadataNoRefresh(
	pauseState agent.PauseState,
	bashStates map[string]BashWidgetStatus,
	bashLiveData map[string]BashModalData,
	canTerminateBash bool,
	subagentInfos map[string]SubagentWidgetInfo,
	liveStatus string,
) {
	m.PauseState = pauseState
	m.BashStates = bashStates
	m.BashLiveData = bashLiveData
	m.CanTerminateBash = canTerminateBash
	m.SubagentInfos = subagentInfos
	m.LiveStatus = liveStatus
}

// SetBashStates updates the live bash status map (keyed by CallID) used to render
// compact bash tool widgets with running/terminal indicators.
func (m *OutputBoxCompModel) SetBashStates(states map[string]BashWidgetStatus) {
	m.BashStates = states
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

// SetBashLiveData updates the live bash output/metadata map (keyed by CallID)
// used by expanded inline bash widgets.
func (m *OutputBoxCompModel) SetBashLiveData(data map[string]BashModalData, canTerminate bool) {
	m.BashLiveData = data
	m.CanTerminateBash = canTerminate
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

// SetSubagentInfos updates the live subagent state map (keyed by SubagentID)
// used by expanded spawn_subagent tool widgets.
func (m *OutputBoxCompModel) SetSubagentInfos(infos map[string]SubagentWidgetInfo) {
	m.SubagentInfos = infos
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

// FindBashItemIDInTranscript returns the transcript item ID of a bash tool
// invocation matching callID or jobID in t, or "" if not present.
func FindBashItemIDInTranscript(t *transcript.Transcript, jobID, callID string, bashStates map[string]BashWidgetStatus) string {
	if t == nil {
		return ""
	}
	for _, item := range t.Snapshot().Items {
		if item.Kind != transcript.KindToolInvocation || item.Tool == nil || item.Tool.Name != "bash" {
			continue
		}
		if callID != "" && item.Tool.CallID == callID {
			return string(item.ID)
		}
		if jobID != "" && item.Tool.BashJobID == jobID {
			return string(item.ID)
		}
		if st, ok := bashStates[item.Tool.CallID]; ok && jobID != "" && st.JobID == jobID {
			return string(item.ID)
		}
	}
	return ""
}

// FindSpawnSubagentItemIDInTranscript returns the transcript item ID of the
// spawn_subagent tool invocation matching subagentID in t, or "" if not present.
func FindSpawnSubagentItemIDInTranscript(t *transcript.Transcript, subagentID string) string {
	if t == nil || subagentID == "" {
		return ""
	}
	for _, item := range t.Snapshot().Items {
		if item.Kind != transcript.KindToolInvocation || item.Tool == nil || !isSubagentSpawnTool(item.Tool.Name) {
			continue
		}
		if parseSpawnSubagentID(item) == subagentID {
			return string(item.ID)
		}
	}
	return ""
}

// FindBashItemID returns the transcript item ID of a bash tool invocation matching
// callID or jobID in the active transcript, or "" if not present.
func (m *OutputBoxCompModel) FindBashItemID(jobID, callID string) string {
	return FindBashItemIDInTranscript(m.Transcript, jobID, callID, m.BashStates)
}

// JumpToItem moves FocusedRow directly to itemID's Line 0 (expanding any
// enclosing collapsed tool group so itemID is visible) and centers/scrolls it
// into the viewport. Unlike ExpandAndFocusItem, JumpToItem does not force-expand
// itemID itself.
func (m *OutputBoxCompModel) JumpToItem(itemID string) bool {
	if itemID == "" || m.Transcript == nil {
		return false
	}
	found := false
	for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
		if block.Group != nil {
			for _, child := range block.Group.Items {
				if string(child.ID) == itemID {
					m.ExpandedItems[block.Group.ID] = true
					found = true
					break
				}
			}
			if found {
				break
			}
		} else if block.Item != nil && string(block.Item.ID) == itemID {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	m.ResetCapture()
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	if titleRow, ok := m.TitleRows[itemID]; ok {
		m.FocusedRow = titleRow
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	} else if span, ok := m.ItemRows[itemID]; ok && span.Start < span.End {
		m.FocusedRow = span.Start
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	if !m.CenterOnItem(itemID) {
		m.ensureItemVisible(itemID)
	}
	return true
}

// IsOnJumpNoticeRow reports whether FocusedRow is on a completion notice item
// that jumps back to an originating background widget.
func (m *OutputBoxCompModel) IsOnJumpNoticeRow() bool {
	_, ok := m.jumpTargetAtRow(m.FocusedRow)
	return ok
}

func (m *OutputBoxCompModel) jumpTargetAtRow(row int) (string, bool) {
	if row < 0 || row >= len(m.RowOwners) || m.Transcript == nil {
		return "", false
	}
	owner := m.RowOwners[row]
	if owner == "" {
		return "", false
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) == owner {
			if item.Kind == transcript.KindNotice && item.TargetItemID != "" {
				return string(item.TargetItemID), true
			}
			return "", false
		}
	}
	return "", false
}

// ExpandAndFocusItem expands (including any enclosing collapsed tool group),
// focuses, and scrolls itemID into view without trapping navigation.
func (m *OutputBoxCompModel) ExpandAndFocusItem(itemID string) bool {
	if itemID == "" || m.Transcript == nil {
		return false
	}
	found := false
	for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
		if block.Group != nil {
			for _, child := range block.Group.Items {
				if string(child.ID) == itemID {
					m.ExpandedItems[block.Group.ID] = true
					found = true
					break
				}
			}
			if found {
				break
			}
		} else if block.Item != nil && string(block.Item.ID) == itemID {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	m.ResetCapture()
	m.setWidgetExpanded(itemID, true)
	if _, isBash := m.isBashItem(itemID); isBash {
		m.ensureInlineBashState(itemID)
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	if titleRow, ok := m.TitleRows[itemID]; ok {
		m.FocusedRow = titleRow
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	m.ensureItemVisible(itemID)
	return true
}

// FocusLastRow moves line focus to the last non-gap transcript row if none is focused.
func (m *OutputBoxCompModel) FocusLastRow() {
	if m.FocusedRow >= 0 && m.FocusedRow < len(m.RowOwners) && m.RowOwners[m.FocusedRow] != "" {
		return
	}
	m.MoveFocusToEnd()
}

// FocusFirstRow moves line focus to the first non-gap transcript row and scrolls to top.
func (m *OutputBoxCompModel) FocusFirstRow() {
	if m.CapturedItemID != "" {
		return
	}
	for r := 0; r < len(m.RowOwners); r++ {
		if m.RowOwners[r] != "" {
			if m.FocusedRow != r {
				m.FocusedRow = r
				m.clearBashConfirmIfOffRow()
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			m.Viewport.SetYOffset(0)
			return
		}
	}
	m.Viewport.SetYOffset(0)
}

// MoveFocusToEnd moves line focus to the last non-gap transcript row and scrolls to bottom.
func (m *OutputBoxCompModel) MoveFocusToEnd() {
	if m.CapturedItemID != "" {
		return
	}
	for r := len(m.RowOwners) - 1; r >= 0; r-- {
		if m.RowOwners[r] != "" {
			if m.FocusedRow != r {
				m.FocusedRow = r
				m.clearBashConfirmIfOffRow()
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			m.Viewport.GotoBottom()
			return
		}
	}
	m.Viewport.GotoBottom()
}

// FocusItem moves line focus to the title row of itemID if present.
func (m *OutputBoxCompModel) FocusItem(itemID string) bool {
	row, ok := m.TitleRows[itemID]
	if !ok {
		return false
	}
	m.FocusedRow = row
	m.clearBashConfirmIfOffRow()
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	m.ensureRowVisible(row)
	return true
}

// FocusedItemID returns the widget ID owning FocusedRow, or "" if unfocused or on a gap row.
func (m *OutputBoxCompModel) FocusedItemID() string {
	if m.FocusedRow < 0 || m.FocusedRow >= len(m.RowOwners) {
		return ""
	}
	return m.RowOwners[m.FocusedRow]
}

// ResetCapture clears CapturedItemID without triggering a refresh (for callers
// that will rebind or refresh immediately after).
func (m *OutputBoxCompModel) ResetCapture() {
	m.CapturedItemID = ""
}

// ClearCapture releases any currently captured navigation item (e.g. an
// overflowing Markdown Table) and refreshes the transcript.
func (m *OutputBoxCompModel) ClearCapture() bool {
	if m.CapturedItemID == "" {
		return false
	}
	m.CapturedItemID = ""
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	return true
}

// IsTableCapturable reports whether tableID is a rendered Markdown Table that
// overflows horizontally or vertically and therefore supports 2D capture.
func (m *OutputBoxCompModel) IsTableCapturable(tableID string) bool {
	return m.CapturableItems != nil && m.CapturableItems[tableID]
}

// IsOnCapturableTableRow reports whether FocusedRow is on an overflowing
// Markdown Table that supports 2D panning capture.
func (m *OutputBoxCompModel) IsOnCapturableTableRow() bool {
	_, ok := m.capturableTableAtRow(m.FocusedRow)
	return ok
}

func (m *OutputBoxCompModel) capturableTableAtRow(row int) (string, bool) {
	if row < 0 || row >= len(m.RowOwners) {
		return "", false
	}
	owner := m.RowOwners[row]
	if _, _, isTable := ParseTableSubwidgetID(owner); isTable && m.IsTableCapturable(owner) {
		return owner, true
	}
	return "", false
}

func (m *OutputBoxCompModel) isWidgetCollapsible(id string) bool {
	if id == "" {
		return false
	}
	if _, _, isTable := ParseTableSubwidgetID(id); isTable {
		return false
	}
	if _, _, isSubfield := ParseSubfieldSubwidgetID(id); isSubfield {
		return true
	}
	if strings.HasPrefix(id, "group:") {
		return true
	}
	item, ok := m.findItem(id)
	if !ok {
		return false
	}
	switch item.Kind {
	case transcript.KindToolInvocation, transcript.KindReasoning, transcript.KindSubagentSetup, transcript.KindUserMessage, transcript.KindAssistantText:
		return true
	case transcript.KindNotice:
		if m.CollapsedItems[id] {
			return true
		}
		if span, exists := m.ItemRows[id]; exists {
			return span.End-span.Start > 1
		}
		return false
	default:
		return false
	}
}

// collapsibleTitleTargetAtRow returns the narrowest collapsible widget or
// subwidget whose Line 0 (title row) is row.
func (m *OutputBoxCompModel) collapsibleTitleTargetAtRow(row int) (string, bool) {
	if row < 0 || row >= len(m.RowOwners) {
		return "", false
	}
	owner := m.RowOwners[row]
	if owner == "" {
		return "", false
	}
	if parentID, _, isTable := ParseTableSubwidgetID(owner); isTable {
		if m.IsTableCapturable(owner) {
			return "", false
		}
		if titleRow, ok := m.TitleRows[parentID]; ok && titleRow == row && m.isWidgetCollapsible(parentID) {
			return parentID, true
		}
		return "", false
	}
	if titleRow, ok := m.TitleRows[owner]; ok && titleRow == row && m.isWidgetCollapsible(owner) {
		return owner, true
	}
	return "", false
}

func (m *OutputBoxCompModel) clearBashConfirmIfOffRow() {
	for id, st := range m.InlineBash {
		if st == nil || !st.ConfirmTerminate {
			continue
		}
		titleRow, ok := m.TitleRows[id]
		if !ok || m.FocusedRow != titleRow+1 {
			st.ConfirmTerminate = false
		}
	}
}

// IsBashConfirmActive reports whether FocusedRow is currently on a Bash action
// bar row with termination confirmation active.
func (m *OutputBoxCompModel) IsBashConfirmActive() bool {
	itemID, hits := m.actionBarAtRow(m.FocusedRow)
	if len(hits) == 0 || itemID == "" {
		return false
	}
	st, ok := m.InlineBash[itemID]
	return ok && st != nil && st.ConfirmTerminate
}

func (m *OutputBoxCompModel) showFocusLine() bool {
	return m.ShowFocusIndicator || m.Focused || m.Hovered
}

func (m *OutputBoxCompModel) hasActiveSpinner() bool {
	for _, st := range m.BashStates {
		eff := st.PauseState
		if eff == "" {
			eff = m.PauseState
		}
		if st.State == "running" && eff != agent.PauseStatePaused {
			return true
		}
	}
	for _, info := range m.SubagentInfos {
		eff := info.PauseState
		if eff == "" {
			eff = m.PauseState
		}
		if (info.Status == "running" || info.Status == "waiting_for_subagent") && eff != agent.PauseStatePaused {
			return true
		}
	}
	if m.PauseState == agent.PauseStatePaused {
		return false
	}
	if m.LiveStatus != "" {
		return true
	}
	items := m.Transcript.Snapshot().Items
	if latestVisibleStreamingItemID(items) != "" {
		return true
	}
	for _, item := range items {
		if (item.Kind == transcript.KindToolInvocation || item.Kind == transcript.KindNotice) && item.State == transcript.StateRunning {
			return true
		}
	}
	return false
}

func (m *OutputBoxCompModel) SetSize(width, height int) {
	wasAtBottom := m.Viewport.AtBottom()
	currentOffset := m.Viewport.YOffset
	anchor, hasAnchor := m.captureScrollAnchor(currentOffset)
	m.Width = width
	m.Height = height
	m.Viewport.Width = max(1, width)
	m.Viewport.Height = max(1, height-1)
	m.refreshTranscript(wasAtBottom, currentOffset)
	if !wasAtBottom && hasAnchor {
		m.restoreScrollAnchor(anchor)
	}
	if m.CapturedItemID != "" {
		m.ensureItemVisible(m.CapturedItemID)
	}
}

// SyncViewportHeight sizes the viewport so the rendered box (title row when
// present plus viewport) fills the basic-mode allocation of Height+2 rows,
// so the stacked input box is never lifted off the bottom.
func (m *OutputBoxCompModel) SyncViewportHeight() {
	rows := m.Height + 2
	if m.Title != "" {
		rows--
	}
	nextHeight := max(1, rows)
	if m.Viewport.Height == nextHeight {
		return
	}
	wasAtBottom := m.Viewport.AtBottom()
	m.Viewport.Height = nextHeight
	if wasAtBottom {
		m.Viewport.GotoBottom()
		return
	}
	m.Viewport.SetYOffset(m.Viewport.YOffset)
}

func (m *OutputBoxCompModel) BeginTurn(turnID string) error {
	err := m.Conversation.BeginTurn(turnID)
	if err == nil {
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	return err
}

func (m *OutputBoxCompModel) AppendUserMessage(text, model, provider string) {
	m.Conversation.AppendUserMessage(text, model, provider)
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

func (m *OutputBoxCompModel) AppendUserMessageForTurn(itemID, turnID, text, model, provider string) error {
	err := m.Conversation.AppendUserMessageForTurn(itemID, turnID, text, model, provider)
	if err == nil {
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	return err
}

func (m *OutputBoxCompModel) AppendEvent(event *agent.Event) error {
	wasAtBottom, currentOffset := m.Viewport.AtBottom(), m.Viewport.YOffset
	err := m.Conversation.AppendEvent(event)
	m.refreshTranscript(wasAtBottom, currentOffset)
	return err
}

func (m *OutputBoxCompModel) AppendError(err error) {
	m.Conversation.AppendError(err)
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

func (m *OutputBoxCompModel) AppendErrorForTurn(turnID string, err error) {
	m.Conversation.AppendErrorForTurn(turnID, err)
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

func (m *OutputBoxCompModel) refreshTranscript(wasAtBottom bool, currentOffset int) {
	snapshot := m.Transcript.Snapshot()
	effectiveCollapsedItems := make(map[string]bool, len(m.CollapsedItems)+len(snapshot.Items))
	for _, item := range snapshot.Items {
		if item.Kind == transcript.KindReasoning {
			effectiveCollapsedItems[string(item.ID)] = m.ReasoningCollapsed
		}
	}
	for itemID, collapsed := range m.CollapsedItems {
		effectiveCollapsedItems[itemID] = collapsed
	}
	for id, st := range m.InlineBash {
		if st == nil {
			continue
		}
		titleRow, hasTitle := m.TitleRows[id]
		st.FocusedOnControls = hasTitle && m.showFocusLine() && m.FocusedRow == titleRow+1
	}
	focusedTableID := ""
	if m.CapturedItemID == "" && m.showFocusLine() {
		if owner := m.FocusedItemID(); owner != "" {
			if _, _, isTable := ParseTableSubwidgetID(owner); isTable {
				focusedTableID = owner
			}
		}
	}
	rendered, err := renderTranscriptWithOptions(snapshot, max(1, m.Viewport.Width), m.CapturedItemID, m.ExpandedItems, effectiveCollapsedItems, &m.renderCache, transcriptRenderOptions{
		runner:               m.toolSpinner.View(),
		liveStatus:           m.LiveStatus,
		pauseState:           m.PauseState,
		highlightItemID:      m.HighlightItemID,
		showStreamingSpinner: true,
		groupTools:           true,
		bashStates:           m.BashStates,
		liveBashData:         m.BashLiveData,
		inlineBash:           m.InlineBash,
		inlineTables:         m.InlineTables,
		subagentInfos:        m.SubagentInfos,
		canTerminateBash:     m.CanTerminateBash,
		focusedRow:           m.FocusedRow,
		showFocus:            m.showFocusLine(),
		focusedTableID:       focusedTableID,
		headerBanner:         m.HeaderBanner,
	})
	if err != nil {
		return
	}
	m.Content = rendered.Content
	m.ItemRows = rendered.ItemRows
	m.RowOwners = rendered.RowOwners
	m.TitleRows = rendered.TitleRows
	m.HitRegions = rendered.HitRegions
	m.CapturableItems = rendered.CapturableItems
	if m.CapturedItemID != "" {
		if _, exists := rendered.ItemRows[m.CapturedItemID]; !exists || !rendered.CapturableItems[m.CapturedItemID] {
			m.ResetCapture()
		}
	}
	if m.FocusedRow >= len(rendered.RowOwners) {
		m.FocusedRow = len(rendered.RowOwners) - 1
	}
	m.setViewportContent()
	if wasAtBottom {
		m.Viewport.GotoBottom()
	} else {
		m.Viewport.SetYOffset(currentOffset)
	}
}

func (m *OutputBoxCompModel) SetReasoningCollapsed(collapsed bool) {
	m.ReasoningCollapsed = collapsed
	parentID, _, isTable := ParseTableSubwidgetID(m.CapturedItemID)
	for _, item := range m.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning {
			delete(m.CollapsedItems, string(item.ID))
			if collapsed && isTable && string(item.ID) == parentID {
				m.ResetCapture()
			}
		}
	}
	m.Refresh()
}

func (m *OutputBoxCompModel) setViewportContent() {
	if m.Content == "" {
		m.Viewport.SetContent("")
		return
	}
	// Include 1 trailing empty breathing-room line so Viewport.GotoBottom()
	// aligns with Focus Mode's displayLines() and leaves 1 blank row above the bar.
	m.Viewport.SetContent(m.Content + "\n")
}

func (m *OutputBoxCompModel) Refresh() {
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

// CenterOnItem scrolls the viewport so itemID sits in the vertical middle of
// the visible area (used by full-screen rewind preview).
func (m *OutputBoxCompModel) CenterOnItem(itemID string) bool {
	span, ok := m.ItemRows[itemID]
	if !ok {
		return false
	}
	mid := (span.Start + span.End) / 2
	target := max(0, mid-m.Viewport.Height/2)
	m.Viewport.SetYOffset(target)
	return true
}

func (m *OutputBoxCompModel) orderedRenderIDs() []string {
	blocks := groupTranscriptItems(m.Transcript.Snapshot().Items)
	ids := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Group != nil {
			ids = append(ids, block.Group.ID)
			if toolGroupIsExpandedWithBash(*block.Group, m.ExpandedItems, m.BashStates) {
				for _, child := range block.Group.Items {
					ids = append(ids, string(child.ID))
				}
			}
			continue
		}
		ids = append(ids, string(block.Item.ID))
	}
	return ids
}

func (m *OutputBoxCompModel) isReasoningCollapsed(itemID string) bool {
	if collapsed, hasOverride := m.CollapsedItems[itemID]; hasOverride {
		return collapsed
	}
	return m.ReasoningCollapsed
}

func (m *OutputBoxCompModel) captureScrollAnchor(offset int) (scrollAnchor, bool) {
	var previous scrollAnchor
	for _, itemID := range m.orderedRenderIDs() {
		span, exists := m.ItemRows[itemID]
		if !exists {
			continue
		}
		if offset < span.Start {
			return scrollAnchor{itemID: itemID}, true
		}
		if offset < span.End {
			return scrollAnchor{itemID: itemID, row: offset - span.Start}, true
		}
		previous = scrollAnchor{itemID: itemID, row: span.End - span.Start - 1}
	}
	if previous.itemID == "" {
		return scrollAnchor{}, false
	}
	return previous, true
}

func (m *OutputBoxCompModel) restoreScrollAnchor(anchor scrollAnchor) {
	span, exists := m.ItemRows[anchor.itemID]
	if !exists {
		return
	}
	row := min(max(0, anchor.row), max(0, span.End-span.Start-1))
	m.Viewport.SetYOffset(span.Start + row)
}

func (m *OutputBoxCompModel) Update(msg tea.Msg) (OutputBoxCompModel, tea.Cmd) {
	if mouse, ok := msg.(tea.MouseMsg); ok {
		if mouse.Action == tea.MouseActionMotion {
			m.HoverAtRow(m.Viewport.YOffset + mouse.Y)
			return *m, nil
		}
		if mouse.Action == tea.MouseActionPress && mouse.Button == tea.MouseButtonLeft {
			cmd := m.ClickAt(mouse.X, m.Viewport.YOffset+mouse.Y)
			return *m, cmd
		}
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		if m.CapturedItemID != "" {
			if handled, cmd := m.handleCapturedItemKey(key); handled {
				return *m, cmd
			}
			return *m, nil
		}
		if handled, cmd := m.handleActionBarKey(key); handled {
			return *m, cmd
		}
		if key.Type == tea.KeyRunes && len(key.Runes) == 1 {
			switch key.Runes[0] {
			case 'j':
				m.MoveFocusRow(1)
				return *m, nil
			case 'k':
				m.MoveFocusRow(-1)
				return *m, nil
			case '\'':
				m.ToggleFocusedWidgetExpansion()
				return *m, nil
			case ' ':
				return *m, m.ActivateFocusedLine()
			}
		}
		switch key.Type {
		case tea.KeyDown:
			m.MoveFocusRow(1)
			return *m, nil
		case tea.KeyUp:
			m.MoveFocusRow(-1)
			return *m, nil
		case tea.KeyPgDown:
			if m.showFocusLine() {
				m.MoveFocusRow(max(1, m.Viewport.Height))
				return *m, nil
			}
		case tea.KeyPgUp:
			if m.showFocusLine() {
				m.MoveFocusRow(-max(1, m.Viewport.Height))
				return *m, nil
			}
		case tea.KeyHome:
			if m.showFocusLine() {
				m.FocusFirstRow()
				return *m, nil
			}
		case tea.KeyEnd:
			if m.showFocusLine() {
				m.MoveFocusToEnd()
				return *m, nil
			}
		case tea.KeyEnter, tea.KeySpace:
			return *m, m.ActivateFocusedLine()
		}
	}
	var cmd tea.Cmd
	m.Viewport, cmd = m.Viewport.Update(msg)
	return *m, cmd
}

func (m *OutputBoxCompModel) findItem(itemID string) (transcript.Item, bool) {
	if m.Transcript == nil || itemID == "" {
		return transcript.Item{}, false
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) == itemID {
			return item, true
		}
	}
	return transcript.Item{}, false
}

func (m *OutputBoxCompModel) isBashItem(itemID string) (transcript.Item, bool) {
	item, ok := m.findItem(itemID)
	if !ok || item.Kind != transcript.KindToolInvocation || item.Tool == nil || item.Tool.Name != "bash" {
		return transcript.Item{}, false
	}
	return item, true
}

func (m *OutputBoxCompModel) ensureInlineBashState(itemID string) *InlineBashState {
	if m.InlineBash == nil {
		m.InlineBash = make(map[string]*InlineBashState)
	}
	if st, ok := m.InlineBash[itemID]; ok && st != nil {
		return st
	}
	running := false
	if item, ok := m.isBashItem(itemID); ok {
		if bs := effectiveBashStatus(item, m.BashStates); bs != nil {
			running = bs.State == "running"
		} else {
			running = item.State == transcript.StateRunning
		}
	}
	st := defaultInlineBashState(running)
	m.InlineBash[itemID] = st
	return st
}

func (m *OutputBoxCompModel) ensureInlineTableState(tableID string) *InlineTableState {
	if m.InlineTables == nil {
		m.InlineTables = make(map[string]*InlineTableState)
	}
	if st, ok := m.InlineTables[tableID]; ok && st != nil {
		return st
	}
	st := &InlineTableState{}
	m.InlineTables[tableID] = st
	return st
}

func (m *OutputBoxCompModel) bashControlActions(itemID string) []string {
	titleRow, ok := m.TitleRows[itemID]
	if !ok {
		return nil
	}
	ctrlRow := titleRow + 1
	var actions []string
	for _, h := range m.HitRegions {
		if h.ItemID == itemID && h.Row == ctrlRow && h.Action != "" {
			actions = append(actions, h.Action)
		}
	}
	return actions
}

func (m *OutputBoxCompModel) handleCapturedItemKey(key tea.KeyMsg) (bool, tea.Cmd) {
	if _, _, isTable := ParseTableSubwidgetID(m.CapturedItemID); isTable {
		tableID := m.CapturedItemID
		st := m.ensureInlineTableState(tableID)
		switch key.String() {
		case "left", "h":
			st.ScrollX = max(0, st.ScrollX-4)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "right", "l":
			st.ScrollX = min(st.MaxScrollX, st.ScrollX+4)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "up", "k":
			st.ScrollY = max(0, st.ScrollY-1)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "down", "j":
			st.ScrollY = min(st.MaxScrollY, st.ScrollY+1)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "0", "home":
			st.ScrollX = 0
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "esc":
			m.ClearCapture()
			return true, nil
		case "enter", " ", "pgup", "pgdown", "end":
			return true, nil
		}
		return false, nil
	}
	return false, nil
}

// HandleInlineAction dispatches a clickable inline widget control action.
func (m *OutputBoxCompModel) HandleInlineAction(itemID, action string) tea.Cmd {
	if strings.HasPrefix(action, "open_subagent:") {
		subagentID := strings.TrimPrefix(action, "open_subagent:")
		if subagentID != "" {
			return func() tea.Msg {
				return OpenSubagentFocusMsg{SubagentID: subagentID}
			}
		}
		return nil
	}
	if _, _, isTable := ParseTableSubwidgetID(itemID); isTable {
		st := m.ensureInlineTableState(itemID)
		switch action {
		case "table_left":
			st.ScrollX = max(0, st.ScrollX-4)
		case "table_right":
			st.ScrollX = min(st.MaxScrollX, st.ScrollX+4)
		case "table_up":
			st.ScrollY = max(0, st.ScrollY-1)
		case "table_down":
			st.ScrollY = min(st.MaxScrollY, st.ScrollY+1)
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		return nil
	}
	if item, ok := m.isBashItem(itemID); ok {
		st := m.ensureInlineBashState(itemID)
		var live *BashModalData
		if m.BashLiveData != nil {
			if data, exists := m.BashLiveData[item.Tool.CallID]; exists {
				copyData := data
				live = &copyData
			}
		}
		data := ParseBashModalDataFromItem(item, live, m.CanTerminateBash)
		switch action {
		case "bash_filter_mixed":
			st.Filter = BashStreamFilterMixed
		case "bash_filter_stdout":
			st.Filter = BashStreamFilterStdout
		case "bash_filter_stderr":
			st.Filter = BashStreamFilterStderr
		case "bash_toggle_follow":
			st.AutoFollow = !st.AutoFollow
			if st.AutoFollow {
				st.ScrollY = max(0, st.TotalOutputLines-st.ViewportRows)
			}
		case "bash_toggle_cmd":
			st.ScriptExpanded = !st.ScriptExpanded
		case "bash_scroll_up":
			st.AutoFollow = false
			st.ScrollY = max(0, st.ScrollY-1)
		case "bash_scroll_down":
			maxScroll := max(0, st.TotalOutputLines-st.ViewportRows)
			st.ScrollY = min(maxScroll, st.ScrollY+1)
			if st.ScrollY >= maxScroll {
				st.AutoFollow = true
			}
		case "bash_request_stop":
			if data.State == "running" && data.CanTerminate {
				st.ConfirmTerminate = true
				st.FocusedChip = 0
				if titleRow, ok := m.TitleRows[itemID]; ok {
					m.FocusedRow = titleRow + 1
				}
			}
		case "bash_confirm_stop":
			st.ConfirmTerminate = false
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			jobID, callID := data.JobID, data.CallID
			return func() tea.Msg {
				return BashModalTerminateMsg{JobID: jobID, CallID: callID}
			}
		case "bash_cancel_stop":
			st.ConfirmTerminate = false
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		return nil
	}
	return nil
}

// HoverAtRow focuses the hovered transcript row (when non-gap) in Mouse Mode.
// While a navigation-capturing item is active, mouse hover does not hijack focus.
func (m *OutputBoxCompModel) HoverAtRow(row int) {
	if m.CapturedItemID != "" {
		return
	}
	if row < 0 || row >= len(m.RowOwners) {
		return
	}
	if m.RowOwners[row] == "" {
		return
	}
	if m.FocusedRow == row && m.Hovered {
		return
	}
	m.Hovered = true
	m.FocusedRow = row
	m.clearBashConfirmIfOffRow()
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

func isActionBarHit(h MouseHitRegion) bool {
	return strings.HasPrefix(h.Action, "bash_") || strings.HasPrefix(h.Action, "open_subagent:")
}

func (m *OutputBoxCompModel) actionBarAtRow(row int) (string, []MouseHitRegion) {
	if row < 0 {
		return "", nil
	}
	var itemID string
	var hits []MouseHitRegion
	for _, h := range m.HitRegions {
		if h.Row != row || !isActionBarHit(h) {
			continue
		}
		if itemID == "" {
			itemID = h.ItemID
		}
		if h.ItemID == itemID {
			hits = append(hits, h)
		}
	}
	return itemID, hits
}

// IsOnActionBarRow reports whether FocusedRow is currently on a widget action
// bar row (Bash controls or spawn_subagent Open Session).
func (m *OutputBoxCompModel) IsOnActionBarRow() bool {
	_, hits := m.actionBarAtRow(m.FocusedRow)
	return len(hits) > 0
}

func (m *OutputBoxCompModel) handleActionBarKey(key tea.KeyMsg) (bool, tea.Cmd) {
	itemID, hits := m.actionBarAtRow(m.FocusedRow)
	if len(hits) == 0 || itemID == "" {
		return false, nil
	}
	if strings.HasPrefix(hits[0].Action, "open_subagent:") {
		switch key.String() {
		case "left", "h", "right", "l":
			return true, nil
		case "enter":
			return true, m.HandleInlineAction(hits[0].ItemID, hits[0].Action)
		}
		return false, nil
	}
	if _, ok := m.isBashItem(itemID); ok {
		st := m.ensureInlineBashState(itemID)
		chips := m.bashControlActions(itemID)
		if len(chips) > 0 {
			st.FocusedChip = min(max(0, st.FocusedChip), len(chips)-1)
		}
		switch key.String() {
		case "left", "h":
			if len(chips) > 0 {
				st.FocusedChip = (st.FocusedChip - 1 + len(chips)) % len(chips)
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			return true, nil
		case "right", "l":
			if len(chips) > 0 {
				st.FocusedChip = (st.FocusedChip + 1) % len(chips)
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			return true, nil
		case "enter":
			if len(chips) > 0 && st.FocusedChip >= 0 && st.FocusedChip < len(chips) {
				return true, m.HandleInlineAction(itemID, chips[st.FocusedChip])
			}
			return true, nil
		case "y", "Y":
			if st.ConfirmTerminate {
				return true, m.HandleInlineAction(itemID, "bash_confirm_stop")
			}
		case "n", "N":
			if st.ConfirmTerminate {
				return true, m.HandleInlineAction(itemID, "bash_cancel_stop")
			}
		case "esc":
			if st.ConfirmTerminate {
				return true, m.HandleInlineAction(itemID, "bash_cancel_stop")
			}
		}
	}
	return false, nil
}

// ClickAt handles left-click at transcript coordinates (x, row):
//   - While captured: clicking pan controls activates them; clicking outside
//     releases capture (and focuses the clicked non-gap row without toggling).
//   - When not captured: clicking an action-bar button activates it; clicking
//     Line 0 of a collapsible widget/subwidget toggles it; clicking an overflowing
//     Markdown Table captures it; clicking a plain body line focuses it only.
func (m *OutputBoxCompModel) ClickAt(x, row int) tea.Cmd {
	if m.CapturedItemID != "" {
		for _, h := range m.HitRegions {
			if h.Row == row && h.ItemID == m.CapturedItemID && x >= h.StartX && x < h.EndX {
				return m.HandleInlineAction(h.ItemID, h.Action)
			}
		}
		capturedID := m.CapturedItemID
		prevSpan, hasSpan := m.ItemRows[capturedID]
		if !hasSpan || row < prevSpan.Start || row >= prevSpan.End {
			clickedNonGap := row >= 0 && row < len(m.RowOwners) && m.RowOwners[row] != ""
			m.ResetCapture()
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			if clickedNonGap {
				targetRow := row
				if hasSpan && row >= prevSpan.End {
					if newSpan, ok := m.ItemRows[capturedID]; ok {
						targetRow -= prevSpan.End - newSpan.End
					}
				}
				if targetRow >= 0 && targetRow < len(m.RowOwners) && m.RowOwners[targetRow] != "" {
					m.FocusedRow = targetRow
					m.clearBashConfirmIfOffRow()
					m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				}
			}
			return nil
		}
		return nil
	}

	for _, h := range m.HitRegions {
		if h.Row == row && isActionBarHit(h) && x >= h.StartX && x < h.EndX {
			m.FocusedRow = row
			m.clearBashConfirmIfOffRow()
			if _, ok := m.isBashItem(h.ItemID); ok {
				st := m.ensureInlineBashState(h.ItemID)
				for idx, act := range m.bashControlActions(h.ItemID) {
					if act == h.Action {
						st.FocusedChip = idx
						break
					}
				}
			}
			return m.HandleInlineAction(h.ItemID, h.Action)
		}
	}

	if row < 0 || row >= len(m.RowOwners) || m.RowOwners[row] == "" {
		return nil
	}
	m.FocusedRow = row
	m.clearBashConfirmIfOffRow()
	if targetID, ok := m.jumpTargetAtRow(row); ok {
		m.JumpToItem(targetID)
		return nil
	}
	if targetID, ok := m.collapsibleTitleTargetAtRow(row); ok {
		m.toggleWidgetAtTitleRow(targetID)
		return nil
	}
	if tableID, ok := m.capturableTableAtRow(row); ok {
		m.CapturedItemID = tableID
		m.ensureInlineTableState(tableID)
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureItemVisible(tableID)
		return nil
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	return nil
}

// CapturedItemHints returns the bottom-bar hints while a navigation-capturing
// item (currently an overflowing Markdown Table) is captured.
func (m *OutputBoxCompModel) CapturedItemHints() []ActionHint {
	if m.CapturedItemID == "" {
		return nil
	}
	if _, _, isTable := ParseTableSubwidgetID(m.CapturedItemID); isTable {
		return []ActionHint{
			{Key: "←→", Label: "Pan H", Action: "table_right"},
			{Key: "↑↓", Label: "Pan V", Action: "table_down"},
			{Key: "Esc", Label: "Release", Action: "release_capture"},
		}
	}
	return []ActionHint{
		{Key: "Esc", Label: "Release", Action: "release_capture"},
	}
}

// FocusedLineHints returns context-sensitive action hints for FocusedRow when
// not inside a captured item.
func (m *OutputBoxCompModel) FocusedLineHints() []ActionHint {
	if m.CapturedItemID != "" {
		return m.CapturedItemHints()
	}
	if itemID, hits := m.actionBarAtRow(m.FocusedRow); len(hits) > 0 && itemID != "" {
		if strings.HasPrefix(hits[0].Action, "open_subagent:") {
			return []ActionHint{
				{Key: "Enter", Label: "Open Session", Action: hits[0].Action},
				{Key: "'", Label: "Collapse", Action: "toggle_expand"},
			}
		}
		if _, ok := m.isBashItem(itemID); ok {
			if st, exists := m.InlineBash[itemID]; exists && st != nil && st.ConfirmTerminate {
				return []ActionHint{
					{Key: "y/Enter", Label: "Confirm Stop", Action: "bash_confirm_stop"},
					{Key: "n/Esc", Label: "Cancel", Action: "bash_cancel_stop"},
				}
			}
			return []ActionHint{
				{Key: "←→", Label: "Select", Action: ""},
				{Key: "Enter", Label: "Activate", Action: "activate_line"},
				{Key: "'", Label: "Collapse", Action: "toggle_expand"},
			}
		}
	}
	if _, ok := m.jumpTargetAtRow(m.FocusedRow); ok {
		return []ActionHint{
			{Key: "Enter", Label: "Jump to widget", Action: "activate_line"},
		}
	}
	if _, ok := m.capturableTableAtRow(m.FocusedRow); ok {
		return []ActionHint{
			{Key: "Enter", Label: "Pan Table", Action: "activate_line"},
			{Key: "'", Label: "Collapse", Action: "toggle_expand"},
		}
	}
	if targetID, ok := m.collapsibleTitleTargetAtRow(m.FocusedRow); ok {
		label := "Collapse"
		if m.isWidgetCollapsed(targetID) {
			label = "Expand"
		}
		return []ActionHint{
			{Key: "Enter", Label: label, Action: "activate_line"},
		}
	}
	owner := m.FocusedItemID()
	if parentID, _, isTable := ParseTableSubwidgetID(owner); isTable {
		owner = parentID
	}
	if owner != "" && m.isWidgetCollapsible(owner) && !m.isWidgetCollapsed(owner) {
		return []ActionHint{
			{Key: "'", Label: "Collapse", Action: "toggle_expand"},
		}
	}
	return nil
}

// MoveFocusRow moves line-based focus freely by delta rows, skipping blank gap
// rows, and scrolls the viewport to keep the focused line visible.
func (m *OutputBoxCompModel) MoveFocusRow(delta int) {
	if m.CapturedItemID != "" || len(m.RowOwners) == 0 || delta == 0 {
		return
	}
	minRow, maxRow := 0, len(m.RowOwners)-1
	step := 1
	count := delta
	if delta < 0 {
		step = -1
		count = -delta
	}
	row := m.FocusedRow
	if row < minRow || row > maxRow {
		if step > 0 {
			for r := minRow; r <= maxRow; r++ {
				if m.RowOwners[r] != "" {
					row = r
					break
				}
			}
		} else {
			for r := maxRow; r >= minRow; r-- {
				if m.RowOwners[r] != "" {
					row = r
					break
				}
			}
		}
		if row < minRow || row > maxRow || m.RowOwners[row] == "" {
			return
		}
		m.FocusedRow = row
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureRowVisible(row)
		return
	}
	next := row
	for moved := 0; moved < count; {
		candidate := next + step
		for candidate >= minRow && candidate <= maxRow && m.RowOwners[candidate] == "" {
			candidate += step
		}
		if candidate < minRow || candidate > maxRow {
			break
		}
		next = candidate
		moved++
	}
	if next != m.FocusedRow {
		m.FocusedRow = next
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureRowVisible(next)
	}
}

// isWidgetCollapsed reports whether id is currently rendered in its 1-line collapsed form.
func (m *OutputBoxCompModel) isWidgetCollapsed(id string) bool {
	if _, _, isTable := ParseTableSubwidgetID(id); isTable {
		return false
	}
	if _, _, isSubfield := ParseSubfieldSubwidgetID(id); isSubfield {
		return !m.ExpandedItems[id]
	}
	for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
		if block.Group != nil && block.Group.ID == id {
			return !toolGroupIsExpandedWithBash(*block.Group, m.ExpandedItems, m.BashStates)
		}
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) != id {
			continue
		}
		switch item.Kind {
		case transcript.KindToolInvocation:
			return !m.ExpandedItems[id]
		case transcript.KindReasoning:
			return m.isReasoningCollapsed(id)
		case transcript.KindSubagentSetup, transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindNotice:
			return m.CollapsedItems[id]
		}
	}
	return false
}

// setWidgetExpanded sets the expanded/collapsed state of id and returns true if changed.
func (m *OutputBoxCompModel) setWidgetExpanded(id string, expand bool) bool {
	if _, _, isTable := ParseTableSubwidgetID(id); isTable {
		return false
	}
	if _, _, isSubfield := ParseSubfieldSubwidgetID(id); isSubfield {
		if m.ExpandedItems[id] == expand {
			return false
		}
		if expand {
			m.ExpandedItems[id] = true
		} else {
			delete(m.ExpandedItems, id)
		}
		return true
	}
	for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
		if block.Group != nil && block.Group.ID == id {
			cur := toolGroupIsExpandedWithBash(*block.Group, m.ExpandedItems, m.BashStates)
			if cur == expand {
				return false
			}
			m.ExpandedItems[block.Group.ID] = expand
			if !expand {
				for _, child := range block.Group.Items {
					if st, ok := m.InlineBash[string(child.ID)]; ok && st != nil {
						st.ConfirmTerminate = false
					}
				}
			}
			return true
		}
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) != id {
			continue
		}
		switch item.Kind {
		case transcript.KindToolInvocation:
			if m.ExpandedItems[id] == expand {
				return false
			}
			m.ExpandedItems[id] = expand
			if !expand {
				if st, ok := m.InlineBash[id]; ok && st != nil {
					st.ConfirmTerminate = false
				}
			}
			return true
		case transcript.KindReasoning:
			wantCollapsed := !expand
			if m.isReasoningCollapsed(id) == wantCollapsed {
				return false
			}
			if wantCollapsed == m.ReasoningCollapsed {
				delete(m.CollapsedItems, id)
			} else {
				m.CollapsedItems[id] = wantCollapsed
			}
			if wantCollapsed {
				if parentID, _, isTable := ParseTableSubwidgetID(m.CapturedItemID); isTable && parentID == id {
					m.ResetCapture()
				}
			}
			return true
		case transcript.KindSubagentSetup, transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindNotice:
			wantCollapsed := !expand
			if m.CollapsedItems[id] == wantCollapsed {
				return false
			}
			if !wantCollapsed {
				delete(m.CollapsedItems, id)
			} else {
				m.CollapsedItems[id] = true
				if parentID, _, isTable := ParseTableSubwidgetID(m.CapturedItemID); isTable && parentID == id {
					m.ResetCapture()
				}
			}
			return true
		}
	}
	return false
}

func (m *OutputBoxCompModel) toggleWidgetAtTitleRow(targetID string) {
	wantExpand := m.isWidgetCollapsed(targetID)
	if !m.setWidgetExpanded(targetID, wantExpand) {
		return
	}
	if wantExpand {
		if _, isBash := m.isBashItem(targetID); isBash {
			m.ensureInlineBashState(targetID)
		}
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	if titleRow, ok := m.TitleRows[targetID]; ok {
		m.FocusedRow = titleRow
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureRowVisible(titleRow)
	}
}

// ToggleFocusedWidgetExpansion implements the ' key:
//   - On Line 0 of a collapsible widget/subwidget: toggles expand/collapse.
//   - On a non-first body line of an expanded widget/subwidget: collapses the
//     innermost enclosing expanded widget/subwidget and focuses its title row.
func (m *OutputBoxCompModel) ToggleFocusedWidgetExpansion() {
	if m.CapturedItemID != "" {
		return
	}
	targetID := m.FocusedItemID()
	if targetID == "" {
		return
	}
	if parentID, _, isTable := ParseTableSubwidgetID(targetID); isTable {
		targetID = parentID
	}
	if !m.isWidgetCollapsible(targetID) {
		return
	}
	wantExpand := m.isWidgetCollapsed(targetID)
	if !m.setWidgetExpanded(targetID, wantExpand) {
		return
	}
	if wantExpand {
		if _, isBash := m.isBashItem(targetID); isBash {
			m.ensureInlineBashState(targetID)
		}
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	if titleRow, ok := m.TitleRows[targetID]; ok && (!wantExpand || m.FocusedItemID() != targetID) {
		m.FocusedRow = titleRow
		m.clearBashConfirmIfOffRow()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	if m.FocusedRow >= 0 {
		m.ensureRowVisible(m.FocusedRow)
	}
}

// ActivateFocusedLine implements line-first Enter semantics:
//  1. Line 0 of a collapsible widget/subwidget: toggle expand/collapse.
//  2. Action bar row: activate the currently highlighted button.
//  3. Capturable (overflowing) Markdown Table row: enter capture mode.
//  4. Plain body line or non-collapsible 1-line widget: no-op.
func (m *OutputBoxCompModel) ActivateFocusedLine() tea.Cmd {
	if m.CapturedItemID != "" {
		return nil
	}
	if targetID, ok := m.jumpTargetAtRow(m.FocusedRow); ok {
		m.JumpToItem(targetID)
		return nil
	}
	if targetID, ok := m.collapsibleTitleTargetAtRow(m.FocusedRow); ok {
		m.toggleWidgetAtTitleRow(targetID)
		return nil
	}
	if itemID, hits := m.actionBarAtRow(m.FocusedRow); len(hits) > 0 && itemID != "" {
		if strings.HasPrefix(hits[0].Action, "open_subagent:") {
			return m.HandleInlineAction(hits[0].ItemID, hits[0].Action)
		}
		if _, ok := m.isBashItem(itemID); ok {
			st := m.ensureInlineBashState(itemID)
			chips := m.bashControlActions(itemID)
			if len(chips) > 0 {
				st.FocusedChip = min(max(0, st.FocusedChip), len(chips)-1)
				return m.HandleInlineAction(itemID, chips[st.FocusedChip])
			}
		}
		return nil
	}
	if tableID, ok := m.capturableTableAtRow(m.FocusedRow); ok {
		m.CapturedItemID = tableID
		m.ensureInlineTableState(tableID)
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureItemVisible(tableID)
		return nil
	}
	return nil
}

func (m *OutputBoxCompModel) lastNonGapRow() int {
	for r := len(m.RowOwners) - 1; r >= 0; r-- {
		if m.RowOwners[r] != "" {
			return r
		}
	}
	return -1
}

func (m *OutputBoxCompModel) ensureRowVisible(row int) {
	if row < 0 {
		return
	}
	height := max(1, m.Viewport.Height)
	top := m.Viewport.YOffset
	bottom := top + height
	if row < top {
		m.Viewport.SetYOffset(row)
	} else if row == m.lastNonGapRow() && len(m.RowOwners) >= bottom {
		m.Viewport.GotoBottom()
	} else if row >= bottom {
		m.Viewport.SetYOffset(row - height + 1)
	}
}

func (m *OutputBoxCompModel) ensureItemVisible(itemID string) {
	span, exists := m.ItemRows[itemID]
	if !exists {
		return
	}
	height := max(1, m.Viewport.Height)
	top := m.Viewport.YOffset
	bottom := top + height
	if span.Start < top {
		m.Viewport.SetYOffset(span.Start)
	} else if span.End > bottom {
		offset := span.End - height
		if span.End-span.Start > height {
			offset = span.Start
		}
		m.Viewport.SetYOffset(offset)
	}
}

func (m OutputBoxCompModel) View() string {
	content := outputTextStyle.Render(m.Viewport.View())
	if m.Title != "" {
		title := panelTitle
		if m.Focused {
			title = title.Underline(true)
		}
		content = lipgloss.JoinVertical(lipgloss.Left, title.Render(m.Title), content)
	}
	return outputBoxStyle.Width(m.Width + 2).Render(content)
}

var outputBoxStyle = lipgloss.NewStyle().Padding(0, 1, 0, 1)

var outputTextStyle = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#E2E8F0"})
