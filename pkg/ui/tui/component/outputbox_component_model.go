package component

import (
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
	HighlightItemID    string
	ExpandedItems      map[string]bool
	CollapsedItems     map[string]bool
	ReasoningCollapsed bool
	LiveStatus         string
	BashStates         map[string]BashWidgetStatus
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

// ClearSelection deselects the currently selected widget without collapsing it.
// Returns true if a selection was cleared.
func (m *OutputBoxCompModel) ClearSelection() bool {
	if m.SelectedItemID == "" {
		return false
	}
	m.SelectedItemID = ""
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	return true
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
	rendered, err := renderTranscriptWithOptions(snapshot, max(1, m.Viewport.Width), m.SelectedItemID, m.ExpandedItems, effectiveCollapsedItems, &m.renderCache, transcriptRenderOptions{
		runner:               m.toolSpinner.View(),
		liveStatus:           m.LiveStatus,
		highlightItemID:      m.HighlightItemID,
		showStreamingSpinner: true,
		groupTools:           true,
		bashStates:           m.BashStates,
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
				m.SelectedItemID = ""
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
	if mouse, ok := msg.(tea.MouseMsg); ok && mouse.Action == tea.MouseActionPress && mouse.Button == tea.MouseButtonLeft {
		cmd := m.selectItemAtRow(m.Viewport.YOffset + mouse.Y)
		return *m, cmd
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		if key.Type == tea.KeyRunes && len(key.Runes) == 1 {
			switch key.Runes[0] {
			case 'j':
				m.MoveFocusRow(1)
				return *m, nil
			case 'k':
				m.MoveFocusRow(-1)
				return *m, nil
			case '/':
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
			m.ClearSelection()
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

// MoveFocusRow moves line-based focus by delta rows, skipping blank gap rows,
// and scrolls the viewport to keep the focused line visible.
func (m *OutputBoxCompModel) MoveFocusRow(delta int) {
	if len(m.RowOwners) == 0 || delta == 0 {
		return
	}
	step := 1
	count := delta
	if delta < 0 {
		step = -1
		count = -delta
	}
	row := m.FocusedRow
	if row < 0 || row >= len(m.RowOwners) {
		if step > 0 {
			for r := 0; r < len(m.RowOwners); r++ {
				if m.RowOwners[r] != "" {
					row = r
					break
				}
			}
		} else {
			for r := len(m.RowOwners) - 1; r >= 0; r-- {
				if m.RowOwners[r] != "" {
					row = r
					break
				}
			}
		}
		if row < 0 || row >= len(m.RowOwners) || m.RowOwners[row] == "" {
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
		for candidate >= 0 && candidate < len(m.RowOwners) && m.RowOwners[candidate] == "" {
			candidate += step
		}
		if candidate < 0 || candidate >= len(m.RowOwners) {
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
	for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
		if block.Group != nil && block.Group.ID == id {
			cur := toolGroupIsExpandedWithBash(*block.Group, m.ExpandedItems, m.BashStates)
			if cur == expand {
				return false
			}
			m.ExpandedItems[block.Group.ID] = expand
			if !expand {
				// If a child inside this group was selected, clear selection.
				for _, child := range block.Group.Items {
					if m.SelectedItemID == string(child.ID) {
						m.SelectedItemID = ""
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
					m.SelectedItemID = ""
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
					m.SelectedItemID = ""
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
		m.SelectedItemID = ""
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
	if parentID, tableIdx, isTable := ParseTableSubwidgetID(targetID); isTable {
		m.SelectedItemID = targetID
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		for _, item := range m.Transcript.Snapshot().Items {
			if string(item.ID) == parentID && (item.Kind == transcript.KindAssistantText || (item.Kind == transcript.KindReasoning && !m.isReasoningCollapsed(parentID))) {
				msg := OpenTableModalMsg{
					ItemID:     parentID,
					TableIndex: tableIdx,
					Reasoning:  item.Kind == transcript.KindReasoning,
				}
				return func() tea.Msg { return msg }
			}
		}
		return nil
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) == targetID && item.Kind == transcript.KindToolInvocation && item.Tool != nil && item.Tool.Name == "bash" {
			m.SelectedItemID = targetID
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			jobID := item.Tool.BashJobID
			if st, ok := m.BashStates[item.Tool.CallID]; ok && st.JobID != "" {
				jobID = st.JobID
			}
			msg := OpenBashModalMsg{
				ItemID: string(item.ID),
				CallID: item.Tool.CallID,
				JobID:  jobID,
			}
			return func() tea.Msg { return msg }
		}
	}
	if m.isWidgetCollapsed(targetID) {
		m.setWidgetExpanded(targetID, true)
		m.SelectedItemID = targetID
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		if titleRow, ok := m.TitleRows[targetID]; ok && (m.FocusedRow < 0 || m.FocusedItemID() != targetID) {
			m.FocusedRow = titleRow
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		}
		m.ensureSelectedItemVisible()
		return nil
	}
	// Already expanded: collapse & unselect.
	if m.setWidgetExpanded(targetID, false) {
		if m.SelectedItemID == targetID {
			m.SelectedItemID = ""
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
		m.SelectedItemID = ""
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
		m.SelectedItemID = ""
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
