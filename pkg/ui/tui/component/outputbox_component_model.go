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
	SelectedItemID     string
	SelectionStack     []string
	HighlightItemID    string
	ExpandedItems      map[string]bool
	CollapsedItems     map[string]bool
	ReasoningCollapsed bool
	LiveStatus         string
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
		Width:          80,
		Title:          "",
		FocusedRow:     -1,
		Viewport:       viewport.New(80, 0),
		Conversation:   conversation,
		Transcript:     conversation.Transcript,
		ItemRows:       make(map[string]RowSpan),
		TitleRows:      make(map[string]int),
		ExpandedItems:  make(map[string]bool),
		CollapsedItems: make(map[string]bool),
		InlineBash:     make(map[string]*InlineBashState),
		InlineTables:   make(map[string]*InlineTableState),
		toolSpinner:    spinner.New(spinner.WithSpinner(spinner.Dot)),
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

// AdvanceToolSpinner refreshes running tool, stateful notice, and ephemeral
// live status widgets with the next dot-spinner frame.
func (m *OutputBoxCompModel) AdvanceToolSpinner() {
	if m.hasActiveSpinner() {
		m.toolSpinner, _ = m.toolSpinner.Update(m.toolSpinner.Tick())
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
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

// FindBashItemID returns the transcript item ID of a bash tool invocation matching
// callID or jobID in the active transcript, or "" if not present.
func (m *OutputBoxCompModel) FindBashItemID(jobID, callID string) string {
	if m.Transcript == nil {
		return ""
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if item.Kind != transcript.KindToolInvocation || item.Tool == nil || item.Tool.Name != "bash" {
			continue
		}
		if callID != "" && item.Tool.CallID == callID {
			return string(item.ID)
		}
		if jobID != "" && item.Tool.BashJobID == jobID {
			return string(item.ID)
		}
		if st, ok := m.BashStates[item.Tool.CallID]; ok && jobID != "" && st.JobID == jobID {
			return string(item.ID)
		}
	}
	return ""
}

// ExpandAndSelectItem expands (including any enclosing collapsed tool group),
// selects, focuses, and scrolls itemID into view.
func (m *OutputBoxCompModel) ExpandAndSelectItem(itemID string) bool {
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
	m.setWidgetExpanded(itemID, true)
	m.ensureInlineBashState(itemID)
	m.SelectedItemID = itemID
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	if titleRow, ok := m.TitleRows[itemID]; ok {
		m.FocusedRow = titleRow
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	m.ensureSelectedItemVisible()
	return true
}

// SelectLastWidget selects the most recent selectable widget if none is selected yet.
func (m *OutputBoxCompModel) SelectLastWidget() {
	if m.SelectedItemID != "" {
		return
	}
	selectable := m.selectableItemIDs()
	if len(selectable) == 0 {
		return
	}
	m.SelectedItemID = selectable[len(selectable)-1]
	if row, ok := m.TitleRows[m.SelectedItemID]; ok {
		m.FocusedRow = row
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	m.ensureSelectedItemVisible()
}

// FocusLastRow moves line focus to the last non-gap transcript row if none is focused.
func (m *OutputBoxCompModel) FocusLastRow() {
	if m.FocusedRow >= 0 && m.FocusedRow < len(m.RowOwners) && m.RowOwners[m.FocusedRow] != "" {
		return
	}
	for r := len(m.RowOwners) - 1; r >= 0; r-- {
		if m.RowOwners[r] != "" {
			m.FocusedRow = r
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			m.ensureRowVisible(m.FocusedRow)
			return
		}
	}
}

// FocusItem moves line focus to the title row of itemID if present.
func (m *OutputBoxCompModel) FocusItem(itemID string) bool {
	row, ok := m.TitleRows[itemID]
	if !ok {
		return false
	}
	m.FocusedRow = row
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

// ResetSelection clears SelectedItemID and SelectionStack without triggering
// a refresh (for callers that will rebind or refresh immediately after).
func (m *OutputBoxCompModel) ResetSelection() {
	m.SelectedItemID = ""
	m.SelectionStack = nil
}

func (m *OutputBoxCompModel) popSelectionNoRefresh() {
	if len(m.SelectionStack) > 0 {
		m.SelectedItemID = m.SelectionStack[len(m.SelectionStack)-1]
		m.SelectionStack = m.SelectionStack[:len(m.SelectionStack)-1]
		return
	}
	m.SelectedItemID = ""
}

// ClearSelection deselects the currently selected widget (and any outer stack)
// without collapsing it. Returns true if a selection was cleared.
func (m *OutputBoxCompModel) ClearSelection() bool {
	if m.SelectedItemID == "" && len(m.SelectionStack) == 0 {
		return false
	}
	m.ResetSelection()
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	return true
}

// PopSelectionOrClear pops back to the enclosing selected widget if one was
// pushed onto SelectionStack; otherwise clears SelectedItemID without collapsing.
func (m *OutputBoxCompModel) PopSelectionOrClear() bool {
	if len(m.SelectionStack) > 0 {
		parent := m.SelectionStack[len(m.SelectionStack)-1]
		m.SelectionStack = m.SelectionStack[:len(m.SelectionStack)-1]
		m.SelectedItemID = parent
		if start, end, ok := m.selectedWidgetBounds(); ok && (m.FocusedRow < start || m.FocusedRow >= end) {
			m.FocusedRow = start
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		return true
	}
	return m.ClearSelection()
}

// selectedWidgetBounds returns the half-open row span [start, end) of the
// currently selected widget (including all children when an expanded tool group
// is selected).
func (m *OutputBoxCompModel) selectedWidgetBounds() (int, int, bool) {
	if m.SelectedItemID == "" {
		return 0, 0, false
	}
	span, ok := m.ItemRows[m.SelectedItemID]
	if !ok {
		return 0, 0, false
	}
	start, end := span.Start, span.End
	if strings.HasPrefix(m.SelectedItemID, "group:") && m.Transcript != nil {
		for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
			if block.Group != nil && block.Group.ID == m.SelectedItemID {
				for _, child := range block.Group.Items {
					if cSpan, exists := m.ItemRows[string(child.ID)]; exists {
						if cSpan.End > end {
							end = cSpan.End
						}
					}
				}
				break
			}
		}
	}
	return start, end, end > start
}

func (m *OutputBoxCompModel) showFocusLine() bool {
	return m.ShowFocusIndicator || m.Focused || m.Hovered
}

func (m *OutputBoxCompModel) hasActiveSpinner() bool {
	if m.LiveStatus != "" {
		return true
	}
	for _, st := range m.BashStates {
		if st.State == "running" {
			return true
		}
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
	if m.SelectedItemID != "" {
		m.ensureSelectedItemVisible()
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
		st.FocusedOnControls = hasTitle && m.SelectedItemID == id && m.FocusedRow == titleRow+1
	}
	rendered, err := renderTranscriptWithOptions(snapshot, max(1, m.Viewport.Width), m.SelectedItemID, m.ExpandedItems, effectiveCollapsedItems, &m.renderCache, transcriptRenderOptions{
		runner:               m.toolSpinner.View(),
		liveStatus:           m.LiveStatus,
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
	})
	if err != nil {
		return
	}
	m.Content = rendered.Content
	m.ItemRows = rendered.ItemRows
	m.RowOwners = rendered.RowOwners
	m.TitleRows = rendered.TitleRows
	m.HitRegions = rendered.HitRegions
	if len(m.SelectionStack) > 0 {
		filtered := m.SelectionStack[:0]
		for _, id := range m.SelectionStack {
			if _, exists := rendered.ItemRows[id]; exists {
				filtered = append(filtered, id)
			}
		}
		if len(filtered) == 0 {
			m.SelectionStack = nil
		} else {
			m.SelectionStack = filtered
		}
	}
	if m.SelectedItemID != "" {
		if _, exists := rendered.ItemRows[m.SelectedItemID]; !exists {
			m.ResetSelection()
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
	parentID, _, isTable := ParseTableSubwidgetID(m.SelectedItemID)
	for _, item := range m.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning {
			delete(m.CollapsedItems, string(item.ID))
			if collapsed && isTable && string(item.ID) == parentID {
				m.ResetSelection()
			}
		}
	}
	m.Refresh()
}

func (m *OutputBoxCompModel) setViewportContent() {
	m.Viewport.SetContent(m.Content)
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

func (m *OutputBoxCompModel) selectableItemIDs() []string {
	blocks := groupTranscriptItems(m.Transcript.Snapshot().Items)
	var selectable []string
	for _, block := range blocks {
		if block.Group != nil {
			selectable = append(selectable, block.Group.ID)
			if toolGroupIsExpandedWithBash(*block.Group, m.ExpandedItems, m.BashStates) {
				for _, child := range block.Group.Items {
					selectable = append(selectable, string(child.ID))
				}
			}
			continue
		}
		item := *block.Item
		itemID := string(item.ID)
		if item.Kind == transcript.KindReasoning || item.Kind == transcript.KindToolInvocation || item.Kind == transcript.KindSubagentSetup {
			selectable = append(selectable, itemID)
		}
		if item.Kind == transcript.KindAssistantText || (item.Kind == transcript.KindReasoning && !m.isReasoningCollapsed(itemID)) {
			if text := safeTranscriptText(item.Text); text != "" {
				tableCount := CountMarkdownTables(text)
				for i := 0; i < tableCount; i++ {
					selectable = append(selectable, TableSubwidgetID(itemID, i))
				}
			}
		}
	}
	return selectable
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
		if m.SelectedItemID != "" {
			if handled, cmd := m.handleSelectedWidgetKey(key); handled {
				return *m, cmd
			}
		} else if handled, cmd := m.handleUnselectedActionBarKey(key); handled {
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
				if m.FocusedItemID() != "" {
					m.ToggleFocusedWidgetExpansion()
					return *m, nil
				}
				if m.SelectedItemID != "" {
					cmd := m.toggleSelectedItem()
					return *m, cmd
				}
			}
		}
		switch key.Type {
		case tea.KeyDown:
			m.MoveFocusRow(1)
			return *m, nil
		case tea.KeyUp:
			m.MoveFocusRow(-1)
			return *m, nil
		case tea.KeyEnter:
			cmd := m.ActivateFocusedWidget()
			return *m, cmd
		case tea.KeyEsc:
			m.PopSelectionOrClear()
			return *m, nil
		case tea.KeySpace:
			if m.FocusedItemID() != "" {
				m.ToggleFocusedWidgetExpansion()
				return *m, nil
			}
			if m.SelectedItemID != "" {
				cmd := m.toggleSelectedItem()
				return *m, cmd
			}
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

func (m *OutputBoxCompModel) handleSelectedWidgetKey(key tea.KeyMsg) (bool, tea.Cmd) {
	// 1. Selected inline markdown table panning.
	if _, _, isTable := ParseTableSubwidgetID(m.SelectedItemID); isTable {
		tableID := m.SelectedItemID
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
		case "esc", "enter":
			m.PopSelectionOrClear()
			return true, nil
		}
		return false, nil
	}

	// 2. Selected expanded inline bash widget.
	if item, ok := m.isBashItem(m.SelectedItemID); ok && m.ExpandedItems[m.SelectedItemID] {
		itemID := m.SelectedItemID
		st := m.ensureInlineBashState(itemID)
		var live *BashModalData
		if m.BashLiveData != nil {
			if data, exists := m.BashLiveData[item.Tool.CallID]; exists {
				copyData := data
				live = &copyData
			}
		}
		data := ParseBashModalDataFromItem(item, live, m.CanTerminateBash)
		span, hasSpan := m.ItemRows[itemID]
		ctrlRow := m.TitleRows[itemID] + 1
		onControlRow := hasSpan && m.FocusedRow == ctrlRow
		chips := m.bashControlActions(itemID)
		if len(chips) > 0 {
			st.FocusedChip = min(max(0, st.FocusedChip), len(chips)-1)
		}

		if st.ConfirmTerminate && data.State == "running" && data.CanTerminate {
			switch key.String() {
			case "left", "h":
				if len(chips) > 0 {
					st.FocusedChip = (st.FocusedChip - 1 + len(chips)) % len(chips)
					m.FocusedRow = ctrlRow
					m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				}
				return true, nil
			case "right", "l":
				if len(chips) > 0 {
					st.FocusedChip = (st.FocusedChip + 1) % len(chips)
					m.FocusedRow = ctrlRow
					m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				}
				return true, nil
			case "enter":
				if onControlRow && st.FocusedChip >= 0 && st.FocusedChip < len(chips) {
					return true, m.HandleInlineAction(itemID, chips[st.FocusedChip])
				}
				st.ConfirmTerminate = false
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				jobID, callID := data.JobID, data.CallID
				return true, func() tea.Msg {
					return BashModalTerminateMsg{JobID: jobID, CallID: callID}
				}
			case "y", "Y":
				st.ConfirmTerminate = false
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				jobID, callID := data.JobID, data.CallID
				return true, func() tea.Msg {
					return BashModalTerminateMsg{JobID: jobID, CallID: callID}
				}
			case "n", "N", "esc":
				st.ConfirmTerminate = false
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				return true, nil
			}
			return true, nil
		}

		switch key.String() {
		case "left", "h":
			if onControlRow && len(chips) > 0 {
				st.FocusedChip = (st.FocusedChip - 1 + len(chips)) % len(chips)
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			return true, nil
		case "right", "l":
			if onControlRow && len(chips) > 0 {
				st.FocusedChip = (st.FocusedChip + 1) % len(chips)
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			return true, nil
		case "enter":
			if onControlRow && st.FocusedChip >= 0 && st.FocusedChip < len(chips) {
				return true, m.HandleInlineAction(itemID, chips[st.FocusedChip])
			}
			return false, nil
		case "m":
			st.Filter = BashStreamFilterMixed
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "1", "o":
			st.Filter = BashStreamFilterStdout
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "2", "e":
			st.Filter = BashStreamFilterStderr
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "f":
			st.AutoFollow = !st.AutoFollow
			if st.AutoFollow {
				st.ScrollY = max(0, st.TotalOutputLines-st.ViewportRows)
			}
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "c":
			st.ScriptExpanded = !st.ScriptExpanded
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "x":
			if data.State == "running" && data.CanTerminate {
				st.ConfirmTerminate = true
				st.FocusedChip = 0
				m.FocusedRow = ctrlRow
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			}
			return true, nil
		case "up", "k":
			if hasSpan && m.FocusedRow > span.Start {
				m.FocusedRow--
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				m.ensureRowVisible(m.FocusedRow)
				return true, nil
			}
			st.AutoFollow = false
			st.ScrollY = max(0, st.ScrollY-1)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "down", "j":
			if hasSpan && m.FocusedRow < span.End-1 {
				m.FocusedRow++
				m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
				m.ensureRowVisible(m.FocusedRow)
				return true, nil
			}
			maxScroll := max(0, st.TotalOutputLines-st.ViewportRows)
			st.ScrollY = min(maxScroll, st.ScrollY+1)
			if st.ScrollY >= maxScroll {
				st.AutoFollow = true
			}
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "pgup":
			st.AutoFollow = false
			st.ScrollY = max(0, st.ScrollY-max(1, st.ViewportRows/2))
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "pgdown":
			maxScroll := max(0, st.TotalOutputLines-st.ViewportRows)
			st.ScrollY = min(maxScroll, st.ScrollY+max(1, st.ViewportRows/2))
			if st.ScrollY >= maxScroll {
				st.AutoFollow = true
			}
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return true, nil
		case "esc":
			m.PopSelectionOrClear()
			return true, nil
		case "'":
			m.ToggleFocusedWidgetExpansion()
			return true, nil
		}
	}
	// Check if focused row is an [Open Subagent] button on a selected spawn_subagent widget.
	if m.SelectedItemID != "" && key.Type == tea.KeyEnter {
		for _, h := range m.HitRegions {
			if h.Row == m.FocusedRow && h.ItemID == m.SelectedItemID && strings.HasPrefix(h.Action, "open_subagent:") {
				return true, m.HandleInlineAction(h.ItemID, h.Action)
			}
		}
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
// When a widget is selected, hover is strictly confined within the selected widget.
func (m *OutputBoxCompModel) HoverAtRow(row int) {
	if row < 0 || row >= len(m.RowOwners) {
		return
	}
	if m.RowOwners[row] == "" {
		return
	}
	if start, end, confined := m.selectedWidgetBounds(); confined {
		if row < start || row >= end {
			return
		}
	}
	if m.FocusedRow == row && m.Hovered {
		return
	}
	m.Hovered = true
	m.FocusedRow = row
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
// bar row (Bash controls or spawn_subagent Open Session), regardless of whether
// the widget is selected or simply expanded.
func (m *OutputBoxCompModel) IsOnActionBarRow() bool {
	_, hits := m.actionBarAtRow(m.FocusedRow)
	return len(hits) > 0
}

func (m *OutputBoxCompModel) handleUnselectedActionBarKey(key tea.KeyMsg) (bool, tea.Cmd) {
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
		}
	}
	return false, nil
}

// ClickAt handles left-click at transcript coordinates (x, row):
// - If clicking an interactive control hit region of the currently selected widget: invokes it.
// - If clicking an interactive action-bar button on an expanded unselected widget: invokes it.
// - If clicking outside the currently selected widget: deselects without collapsing.
// - If clicking empty gap space: deselects without collapsing.
// - If clicking a collapsed widget: expands AND selects it.
// - If clicking an already-expanded widget: collapses & unselects it.
func (m *OutputBoxCompModel) ClickAt(x, row int) tea.Cmd {
	if m.SelectedItemID != "" {
		for _, h := range m.HitRegions {
			if h.Row == row && h.ItemID == m.SelectedItemID && x >= h.StartX && x < h.EndX {
				m.FocusedRow = row
				return m.HandleInlineAction(h.ItemID, h.Action)
			}
		}
		if start, end, confined := m.selectedWidgetBounds(); confined && (row < start || row >= end) {
			m.ClearSelection()
			return nil
		}
	} else {
		for _, h := range m.HitRegions {
			if h.Row == row && isActionBarHit(h) && x >= h.StartX && x < h.EndX {
				m.FocusedRow = row
				return m.HandleInlineAction(h.ItemID, h.Action)
			}
		}
	}
	return m.selectItemAtRow(row)
}

// SelectedWidgetHints returns the context-sensitive action hints for the
// currently selected widget (used by Focus Mode's bottom bar).
func (m *OutputBoxCompModel) SelectedWidgetHints() []ActionHint {
	if m.SelectedItemID == "" {
		return nil
	}
	if _, _, isTable := ParseTableSubwidgetID(m.SelectedItemID); isTable {
		return []ActionHint{
			{Key: "←→", Label: "Pan H", Action: "table_right"},
			{Key: "↑↓", Label: "Pan V", Action: "table_down"},
			{Key: "Esc", Label: "Done", Action: "deselect"},
		}
	}
	if item, ok := m.isBashItem(m.SelectedItemID); ok && m.ExpandedItems[m.SelectedItemID] {
		st := m.ensureInlineBashState(m.SelectedItemID)
		var live *BashModalData
		if m.BashLiveData != nil {
			if data, exists := m.BashLiveData[item.Tool.CallID]; exists {
				copyData := data
				live = &copyData
			}
		}
		data := ParseBashModalDataFromItem(item, live, m.CanTerminateBash)
		if st.ConfirmTerminate && data.State == "running" && data.CanTerminate {
			return []ActionHint{
				{Key: "y", Label: "Confirm Stop", Action: "bash_confirm_stop"},
				{Key: "n", Label: "Cancel", Action: "bash_cancel_stop"},
			}
		}
		hints := []ActionHint{
			{Key: "m/1/2", Label: "Stream", Action: "bash_filter_mixed"},
			{Key: "f", Label: "Follow", Action: "bash_toggle_follow"},
			{Key: "c", Label: "Cmd", Action: "bash_toggle_cmd"},
			{Key: "↑↓", Label: "Scroll", Action: "bash_scroll_down"},
		}
		if data.State == "running" && data.CanTerminate {
			hints = append(hints, ActionHint{Key: "x", Label: "Stop", Action: "bash_request_stop"})
		}
		hints = append(hints, ActionHint{Key: "Esc", Label: "Deselect", Action: "deselect"})
		return hints
	}
	if item, ok := m.findItem(m.SelectedItemID); ok && item.Kind == transcript.KindToolInvocation && item.Tool != nil && item.Tool.Name == "spawn_subagent" {
		if sid, _ := resolveSpawnSubagentInfo(item, m.SubagentInfos); sid != "" {
			return []ActionHint{
				{Key: "Enter", Label: "Open Session", Action: "open_subagent:" + sid},
				{Key: "Esc", Label: "Deselect", Action: "deselect"},
			}
		}
	}
	if _, _, isSubfield := ParseSubfieldSubwidgetID(m.SelectedItemID); isSubfield {
		return []ActionHint{
			{Key: "'", Label: "Collapse", Action: "toggle_expand"},
			{Key: "Esc", Label: "Back", Action: "deselect"},
		}
	}
	return []ActionHint{
		{Key: "'", Label: "Collapse", Action: "toggle_expand"},
		{Key: "Esc", Label: "Deselect", Action: "deselect"},
	}
}

// MoveFocusRow moves line-based focus by delta rows, skipping blank gap rows,
// and scrolls the viewport to keep the focused line visible.
// When a widget is selected, movement is strictly confined within that widget.
func (m *OutputBoxCompModel) MoveFocusRow(delta int) {
	if len(m.RowOwners) == 0 || delta == 0 {
		return
	}
	minRow, maxRow := 0, len(m.RowOwners)-1
	if start, end, confined := m.selectedWidgetBounds(); confined {
		minRow = max(0, start)
		maxRow = min(len(m.RowOwners)-1, end-1)
	}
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
				// If a child (or its subfield) inside this group was selected, clear selection.
				for _, child := range block.Group.Items {
					if m.SelectedItemID == string(child.ID) {
						m.ResetSelection()
					} else if parentID, _, isSub := ParseSubfieldSubwidgetID(m.SelectedItemID); isSub && parentID == string(child.ID) {
						m.ResetSelection()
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
				if parentID, _, isSub := ParseSubfieldSubwidgetID(m.SelectedItemID); isSub && parentID == id {
					m.ResetSelection()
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
				if parentID, _, isTable := ParseTableSubwidgetID(m.SelectedItemID); isTable && parentID == id {
					m.ResetSelection()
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
				if parentID, _, isTable := ParseTableSubwidgetID(m.SelectedItemID); isTable && parentID == id {
					m.ResetSelection()
				}
				if parentID, _, isSub := ParseSubfieldSubwidgetID(m.SelectedItemID); isSub && parentID == id {
					m.ResetSelection()
				}
			}
			return true
		}
	}
	return false
}

// ToggleFocusedWidgetExpansion toggles inline expansion of the widget owning FocusedRow
// without changing focus (snapping FocusedRow to the widget's title row if collapsed).
func (m *OutputBoxCompModel) ToggleFocusedWidgetExpansion() {
	targetID := m.FocusedItemID()
	if targetID == "" {
		targetID = m.SelectedItemID
	}
	if targetID == "" {
		return
	}
	if parentID, _, isTable := ParseTableSubwidgetID(targetID); isTable {
		targetID = parentID
	}
	wantExpand := m.isWidgetCollapsed(targetID)
	if !m.setWidgetExpanded(targetID, wantExpand) {
		return
	}
	if !wantExpand && m.SelectedItemID == targetID {
		m.popSelectionNoRefresh()
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	if titleRow, ok := m.TitleRows[targetID]; ok && (!wantExpand || m.FocusedItemID() != targetID) {
		m.FocusedRow = titleRow
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	if m.FocusedRow >= 0 {
		m.ensureRowVisible(m.FocusedRow)
	}
}

// ActivateFocusedWidget implements Enter semantics:
// - On a collapsed widget: expands AND selects it.
// - On an already expanded widget: collapses & unselects it (unless selected with
//   a widget-specific Enter meaning).
// - On a non-collapsible subwidget (e.g., markdown table): toggles selection.
func (m *OutputBoxCompModel) ActivateFocusedWidget() tea.Cmd {
	targetID := m.FocusedItemID()
	if targetID == "" {
		targetID = m.SelectedItemID
	}
	if targetID == "" {
		return nil
	}
	if _, _, isTable := ParseTableSubwidgetID(targetID); isTable {
		if m.SelectedItemID == targetID {
			m.PopSelectionOrClear()
		} else {
			if m.SelectedItemID != "" && m.SelectedItemID != targetID {
				m.SelectionStack = append(m.SelectionStack, m.SelectedItemID)
			}
			m.SelectedItemID = targetID
			m.ensureInlineTableState(targetID)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		}
		return nil
	}
	if m.isWidgetCollapsed(targetID) {
		if m.SelectedItemID != "" && m.SelectedItemID != targetID {
			m.SelectionStack = append(m.SelectionStack, m.SelectedItemID)
		}
		m.setWidgetExpanded(targetID, true)
		if _, isBash := m.isBashItem(targetID); isBash {
			m.ensureInlineBashState(targetID)
		}
		m.SelectedItemID = targetID
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		if titleRow, ok := m.TitleRows[targetID]; ok && (m.FocusedRow < 0 || m.FocusedItemID() != targetID) {
			m.FocusedRow = titleRow
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		}
		m.ensureSelectedItemVisible()
		return nil
	}
	// Already expanded: collapse & unselect (or pop back to outer selected widget).
	if m.setWidgetExpanded(targetID, false) {
		if m.SelectedItemID == targetID {
			m.popSelectionNoRefresh()
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		if titleRow, ok := m.TitleRows[targetID]; ok {
			m.FocusedRow = titleRow
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			m.ensureRowVisible(titleRow)
		}
		return nil
	}
	if m.SelectedItemID == targetID {
		m.popSelectionNoRefresh()
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	}
	return nil
}

// SelectItemAtRow selects the narrowest interactive widget covering row, or
// activates it if it is already selected.
func (m *OutputBoxCompModel) SelectItemAtRow(row int) tea.Cmd {
	return m.selectItemAtRow(row)
}

// MoveSelection moves widget selection forward (+1) or backward (-1).
func (m *OutputBoxCompModel) MoveSelection(direction int) {
	m.moveSelection(direction)
}

// ToggleSelectedItem activates or toggles the currently selected widget.
func (m *OutputBoxCompModel) ToggleSelectedItem() tea.Cmd {
	return m.toggleSelectedItem()
}

func (m *OutputBoxCompModel) selectItemAtRow(row int) tea.Cmd {
	if row < 0 || row >= len(m.RowOwners) {
		if m.ClearSelection() {
			return nil
		}
		return nil
	}
	owner := m.RowOwners[row]
	if owner == "" {
		m.ClearSelection()
		return nil
	}
	m.FocusedRow = row
	return m.ActivateFocusedWidget()
}

func (m *OutputBoxCompModel) moveSelection(direction int) {
	selectable := m.selectableItemIDs()
	if len(selectable) == 0 {
		m.ResetSelection()
		return
	}
	currentID := m.SelectedItemID
	if currentID == "" {
		currentID = m.FocusedItemID()
	}
	index := -1
	for candidateIndex, itemID := range selectable {
		if itemID == currentID {
			index = candidateIndex
			break
		}
	}
	if index < 0 {
		if direction > 0 {
			index = 0
		} else {
			index = len(selectable) - 1
		}
	} else {
		index = min(max(0, index+direction), len(selectable)-1)
	}
	nextID := selectable[index]
	if m.SelectedItemID != nextID || (m.TitleRows[nextID] != m.FocusedRow) {
		m.SelectedItemID = nextID
		if row, ok := m.TitleRows[nextID]; ok {
			m.FocusedRow = row
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureSelectedItemVisible()
	}
}

func (m *OutputBoxCompModel) toggleSelectedItem() tea.Cmd {
	if m.SelectedItemID == "" {
		return nil
	}
	if row, ok := m.TitleRows[m.SelectedItemID]; ok && m.FocusedItemID() != m.SelectedItemID {
		m.FocusedRow = row
	}
	return m.ActivateFocusedWidget()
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
	} else if row >= bottom {
		m.Viewport.SetYOffset(row - height + 1)
	}
}

func (m *OutputBoxCompModel) ensureSelectedItemVisible() {
	span, exists := m.ItemRows[m.SelectedItemID]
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
