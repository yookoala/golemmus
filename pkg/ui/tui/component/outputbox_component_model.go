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
	Viewport           viewport.Model
	Conversation       *ConversationModel
	Transcript         *transcript.Transcript
	ItemRows           map[string]RowSpan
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
		Viewport:       viewport.New(80, 0),
		Conversation:   conversation,
		Transcript:     conversation.Transcript,
		ItemRows:       make(map[string]RowSpan),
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
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	m.ensureSelectedItemVisible()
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
	})
	if err != nil {
		return
	}
	m.Content = rendered.Content
	m.ItemRows = rendered.ItemRows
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
				m.moveSelection(1)
				return *m, nil
			case 'k':
				m.moveSelection(-1)
				return *m, nil
			case ' ':
				if m.SelectedItemID != "" {
					cmd := m.toggleSelectedItem()
					return *m, cmd
				}
			}
		}
		switch key.Type {
		case tea.KeyDown:
			m.moveSelection(1)
			return *m, nil
		case tea.KeyUp:
			m.moveSelection(-1)
			return *m, nil
		case tea.KeyEnter:
			cmd := m.toggleSelectedItem()
			return *m, cmd
		case tea.KeySpace:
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
	bestID := ""
	bestHeight := 0
	for _, itemID := range m.selectableItemIDs() {
		span, exists := m.ItemRows[itemID]
		if !exists || row < span.Start || row >= span.End {
			continue
		}
		height := span.End - span.Start
		if bestID == "" || height < bestHeight {
			bestID = itemID
			bestHeight = height
		}
	}
	if bestID == "" {
		return nil
	}
	if m.SelectedItemID == bestID {
		return m.toggleSelectedItem()
	}
	m.SelectedItemID = bestID
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	m.ensureSelectedItemVisible()
	return nil
}

func (m *OutputBoxCompModel) moveSelection(direction int) {
	selectable := m.selectableItemIDs()
	if len(selectable) == 0 {
		m.SelectedItemID = ""
		return
	}
	index := -1
	for candidateIndex, itemID := range selectable {
		if itemID == m.SelectedItemID {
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
	if m.SelectedItemID != selectable[index] {
		m.SelectedItemID = selectable[index]
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureSelectedItemVisible()
	}
}

func (m *OutputBoxCompModel) toggleSelectedItem() tea.Cmd {
	if m.SelectedItemID == "" {
		return nil
	}
	if parentID, tableIdx, ok := ParseTableSubwidgetID(m.SelectedItemID); ok {
		for _, item := range m.Transcript.Snapshot().Items {
			if string(item.ID) != parentID {
				continue
			}
			if item.Kind == transcript.KindAssistantText || (item.Kind == transcript.KindReasoning && !m.isReasoningCollapsed(parentID)) {
				reasoning := item.Kind == transcript.KindReasoning
				msg := OpenTableModalMsg{
					ItemID:     parentID,
					TableIndex: tableIdx,
					Reasoning:  reasoning,
				}
				return func() tea.Msg { return msg }
			}
			return nil
		}
		return nil
	}
	for _, block := range groupTranscriptItems(m.Transcript.Snapshot().Items) {
		if block.Group != nil && block.Group.ID == m.SelectedItemID {
			m.ExpandedItems[block.Group.ID] = !toolGroupIsExpandedWithBash(*block.Group, m.ExpandedItems, m.BashStates)
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			m.ensureSelectedItemVisible()
			return nil
		}
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) != m.SelectedItemID {
			continue
		}
		switch item.Kind {
		case transcript.KindReasoning:
			collapsed, hasOverride := m.CollapsedItems[m.SelectedItemID]
			if !hasOverride {
				collapsed = m.ReasoningCollapsed
			}
			nextCollapsed := !collapsed
			if nextCollapsed == m.ReasoningCollapsed {
				delete(m.CollapsedItems, m.SelectedItemID)
			} else {
				m.CollapsedItems[m.SelectedItemID] = nextCollapsed
			}
		case transcript.KindSubagentSetup:
			m.CollapsedItems[m.SelectedItemID] = !m.CollapsedItems[m.SelectedItemID]
		case transcript.KindToolInvocation:
			if item.Tool != nil && item.Tool.Name == "bash" {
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
			m.ExpandedItems[m.SelectedItemID] = !m.ExpandedItems[m.SelectedItemID]
		default:
			return nil
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureSelectedItemVisible()
		return nil
	}
	return nil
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
