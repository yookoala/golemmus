package component

import (
	"fmt"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

type OutputBoxCompModel struct {
	Content           string
	Width             int
	Height            int
	Focused           bool
	Viewport          viewport.Model
	Transcript        *transcript.Transcript
	ItemRows          map[string]RowSpan
	SelectedItemID    string
	ExpandedItems     map[string]bool
	CollapsedItems    map[string]bool
	legacyGenerations map[string]string
	renderCache       transcriptRenderCache
	toolSpinner       spinner.Model

	activeTurnID string
	nextID       uint64
	turns        map[string]bool
	openTurns    map[string]bool
	generations  map[generationKey]bool
	textRuns     map[runKey]transcript.ItemID
	lastRunKind  map[runGroup]transcript.Kind
	toolItems    map[toolKey]transcript.ItemID
}

type generationKey struct {
	turnID       string
	generationID string
}

type runGroup struct {
	turnID       string
	generationID string
}

type runKey struct {
	group runGroup
	kind  transcript.Kind
}

type toolKey struct {
	turnID       string
	generationID string
	callID       string
}

type scrollAnchor struct {
	itemID string
	row    int
}

func NewOutputBoxModel() OutputBoxCompModel {
	return OutputBoxCompModel{
		Width:             80,
		Viewport:          viewport.New(80, 0),
		Transcript:        transcript.New(),
		ItemRows:          make(map[string]RowSpan),
		ExpandedItems:     make(map[string]bool),
		CollapsedItems:    make(map[string]bool),
		turns:             make(map[string]bool),
		openTurns:         make(map[string]bool),
		generations:       make(map[generationKey]bool),
		textRuns:          make(map[runKey]transcript.ItemID),
		lastRunKind:       make(map[runGroup]transcript.Kind),
		toolItems:         make(map[toolKey]transcript.ItemID),
		legacyGenerations: make(map[string]string),
		toolSpinner:       spinner.New(spinner.WithSpinner(spinner.Dot)),
	}
}

// AdvanceToolSpinner refreshes running tool notices with the next dot-spinner frame.
func (m *OutputBoxCompModel) AdvanceToolSpinner() {
	for _, item := range m.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindToolInvocation && item.State == transcript.StateRunning {
			m.toolSpinner, _ = m.toolSpinner.Update(m.toolSpinner.Tick())
			m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
			return
		}
	}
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

func (m *OutputBoxCompModel) BeginTurn(turnID string) error {
	if err := m.Transcript.StartTurn(transcript.TurnID(turnID)); err != nil {
		return err
	}
	m.turns[turnID] = true
	m.openTurns[turnID] = true
	m.activeTurnID = turnID
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	return nil
}

func (m *OutputBoxCompModel) AppendUserMessage(text string) {
	turnID := m.newID("turn")
	if err := m.AppendUserMessageForTurn(m.newID("user"), turnID, text); err != nil {
		m.AppendError(err)
	}
}

func (m *OutputBoxCompModel) AppendUserMessageForTurn(itemID, turnID, text string) error {
	if err := m.Transcript.AddUserMessage(transcript.ItemID(itemID), transcript.TurnID(turnID), text); err != nil {
		return err
	}
	m.turns[turnID] = true
	m.openTurns[turnID] = true
	m.activeTurnID = turnID
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
	return nil
}

func (m *OutputBoxCompModel) AppendEvent(event *agent.Event) error {
	if event == nil {
		return nil
	}
	turnID := event.TurnID
	if turnID == "" {
		turnID = m.activeTurnID
	}
	if turnID == "" || !m.turns[turnID] {
		turnID = m.newID("turn")
		if err := m.BeginTurn(turnID); err != nil {
			return err
		}
	}
	m.activeTurnID = turnID
	wasAtBottom, currentOffset := m.Viewport.AtBottom(), m.Viewport.YOffset

	generationID := event.GenerationID
	if generationID == "" && isStreamingEvent(event) {
		generationID = m.legacyGenerations[turnID]
		if generationID == "" {
			generationID = m.newID("generation")
			m.legacyGenerations[turnID] = generationID
		}
	}
	if generationID != "" && event.GenerationState == agent.GenerationStateStarted {
		if err := m.startGeneration(turnID, generationID); err != nil {
			return err
		}
	}
	if generationID != "" && isTerminalGenerationState(event.GenerationState) {
		key := generationKey{turnID: turnID, generationID: generationID}
		if !m.generations[key] {
			if err := m.startGeneration(turnID, generationID); err != nil {
				return err
			}
		}
		if err := m.Transcript.FinishGeneration(transcript.TurnID(turnID), transcript.GenerationID(generationID), transcriptStateForGeneration(event.GenerationState)); err != nil {
			return err
		}
		m.generations[key] = false
	}

	if event.ToolCall != nil {
		if err := m.applyToolEvent(turnID, generationID, event.ToolCall); err != nil {
			return err
		}
	} else if event.Type != agent.EventTypeToolCallRequest {
		if err := m.applyVisibleEvent(turnID, generationID, event); err != nil {
			return err
		}
	}

	if event.End {
		outcome := transcriptStateForTurn(event.Phase)
		if err := m.Transcript.FinishTurn(transcript.TurnID(turnID), outcome); err != nil {
			return err
		}
		m.openTurns[turnID] = false
		for key := range m.generations {
			if key.turnID == turnID {
				m.generations[key] = false
			}
		}
		if m.activeTurnID == turnID {
			m.activeTurnID = ""
		}
	}
	m.refreshTranscript(wasAtBottom, currentOffset)
	return nil
}

func (m *OutputBoxCompModel) AppendError(err error) {
	m.AppendErrorForTurn("", err)
}

func (m *OutputBoxCompModel) AppendErrorForTurn(turnID string, err error) {
	if err == nil {
		return
	}
	if turnID == "" || !m.openTurns[turnID] {
		turnID = m.newID("turn")
		if m.BeginTurn(turnID) != nil {
			return
		}
	}
	_ = m.Transcript.AddNoticeWithState(transcript.ItemID(m.newID("notice")), transcript.TurnID(turnID), fmt.Sprintf("[Error: %s]", err), transcript.StateFailed)
	if m.openTurns[turnID] {
		_ = m.Transcript.FinishTurn(transcript.TurnID(turnID), transcript.StateFailed)
		m.openTurns[turnID] = false
	}
	if m.activeTurnID == turnID {
		m.activeTurnID = ""
	}
	m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
}

func (m *OutputBoxCompModel) applyToolEvent(turnID, generationID string, call *agent.ToolCallEvent) error {
	key := toolKey{turnID: turnID, generationID: generationID, callID: call.CallID}
	itemID, exists := m.toolItems[key]
	if call.State == agent.ToolCallStateStarted {
		if !exists {
			itemID = transcript.ItemID(m.newID("tool"))
			if err := m.Transcript.StartTool(itemID, transcript.TurnID(turnID), transcript.GenerationID(generationID), call.CallID, call.Name, call.Arguments, call.Intent); err != nil {
				return err
			}
			m.toolItems[key] = itemID
			return nil
		}
		return fmt.Errorf("duplicate tool start for call %q", call.CallID)
	}
	if !exists {
		return fmt.Errorf("tool outcome for unknown call %q", call.CallID)
	}
	return m.Transcript.FinishTool(itemID, call.Result, call.Error, transcriptStateForTool(call.State))
}

func (m *OutputBoxCompModel) applyVisibleEvent(turnID, generationID string, event *agent.Event) error {
	if isStreamingEvent(event) {
		kind := transcript.KindAssistantText
		if event.Type == agent.EventTypeReasoning || event.Phase == agent.TurnPhaseStreamingReasoning {
			kind = transcript.KindReasoning
		}
		if event.Content == "" || (kind == transcript.KindReasoning && event.Content == "\n" && m.lastRunKind[runGroup{turnID, generationID}] != kind) {
			return nil
		}
		if generationID == "" {
			generationID = m.newID("generation")
		}
		if err := m.ensureGeneration(turnID, generationID); err != nil {
			return err
		}
		group := runGroup{turnID: turnID, generationID: generationID}
		run := runKey{group: group, kind: kind}
		itemID, exists := m.textRuns[run]
		if !exists || m.lastRunKind[group] != kind {
			itemID = transcript.ItemID(m.newID("text"))
			if err := m.Transcript.StartTextRun(itemID, transcript.TurnID(turnID), transcript.GenerationID(generationID), kind); err != nil {
				return err
			}
			m.textRuns[run] = itemID
		}
		if err := m.Transcript.AppendText(itemID, event.Content); err != nil {
			return err
		}
		m.lastRunKind[group] = kind
		return nil
	}

	content := event.Content
	if content == "" {
		content = phaseNotice(event)
	}
	if content == "" {
		return nil
	}
	state := transcript.StateSucceeded
	if event.Phase == agent.TurnPhaseFailed || event.Type == agent.EventTypeError {
		state = transcript.StateFailed
	} else if event.Phase == agent.TurnPhaseCanceled {
		state = transcript.StateCanceled
	}
	return m.Transcript.AddNoticeWithState(transcript.ItemID(m.newID("notice")), transcript.TurnID(turnID), content, state)
}

func isStreamingEvent(event *agent.Event) bool {
	return event.Phase == agent.TurnPhaseStreamingText || event.Phase == agent.TurnPhaseStreamingReasoning || event.Type == agent.EventTypeReasoning
}

func (m *OutputBoxCompModel) startGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if m.generations[key] {
		return fmt.Errorf("generation %q already started for turn %q", generationID, turnID)
	}
	if err := m.Transcript.StartGeneration(transcript.TurnID(turnID), transcript.GenerationID(generationID)); err != nil {
		return err
	}
	m.generations[key] = true
	return nil
}

func (m *OutputBoxCompModel) ensureGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if m.generations[key] {
		return nil
	}
	return m.startGeneration(turnID, generationID)
}

func (m *OutputBoxCompModel) refreshTranscript(wasAtBottom bool, currentOffset int) {
	rendered, err := renderTranscriptWithCacheAndRunner(m.Transcript.Snapshot(), max(1, m.Viewport.Width), m.SelectedItemID, m.ExpandedItems, m.CollapsedItems, &m.renderCache, m.toolSpinner.View())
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

func (m *OutputBoxCompModel) setViewportContent() {
	m.Viewport.SetContent(ansi.Wrap(m.Content, max(1, m.Viewport.Width), " "))
}

func (m *OutputBoxCompModel) newID(prefix string) string {
	m.nextID++
	return fmt.Sprintf("%s-%d", prefix, m.nextID)
}

func transcriptStateForGeneration(state agent.GenerationState) transcript.State {
	switch state {
	case agent.GenerationStateSucceeded:
		return transcript.StateSucceeded
	case agent.GenerationStateCanceled:
		return transcript.StateCanceled
	case agent.GenerationStateIncomplete:
		return transcript.StateIncomplete
	default:
		return transcript.StateFailed
	}
}

func (m *OutputBoxCompModel) captureScrollAnchor(offset int) (scrollAnchor, bool) {
	items := m.Transcript.Snapshot().Items
	var previous scrollAnchor
	for _, item := range items {
		span, exists := m.ItemRows[string(item.ID)]
		if !exists {
			continue
		}
		if offset < span.Start {
			return scrollAnchor{itemID: string(item.ID)}, true
		}
		if offset < span.End {
			return scrollAnchor{itemID: string(item.ID), row: offset - span.Start}, true
		}
		previous = scrollAnchor{itemID: string(item.ID), row: span.End - span.Start - 1}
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

func transcriptStateForTool(state agent.ToolCallState) transcript.State {
	switch state {
	case agent.ToolCallStateSucceeded:
		return transcript.StateSucceeded
	case agent.ToolCallStateCanceled:
		return transcript.StateCanceled
	case agent.ToolCallStateIncomplete:
		return transcript.StateIncomplete
	default:
		return transcript.StateFailed
	}
}

func transcriptStateForTurn(phase agent.TurnPhase) transcript.State {
	switch phase {
	case agent.TurnPhaseFailed:
		return transcript.StateFailed
	case agent.TurnPhaseCanceled:
		return transcript.StateCanceled
	default:
		return transcript.StateSucceeded
	}
}

func isTerminalGenerationState(state agent.GenerationState) bool {
	return state == agent.GenerationStateSucceeded || state == agent.GenerationStateFailed || state == agent.GenerationStateCanceled || state == agent.GenerationStateIncomplete
}

func phaseNotice(event *agent.Event) string {
	switch event.Phase {
	case agent.TurnPhaseNoRecentActivity:
		return "[No activity for " + event.Detail + "]"
	case agent.TurnPhaseCheckingProvider:
		return "[Checking provider reachability]"
	case agent.TurnPhaseProviderReachable:
		return "[Provider reachable; active stream may still be stalled]"
	case agent.TurnPhaseProviderUnavailable:
		return "[Provider unavailable: " + event.Detail + "]"
	case agent.TurnPhaseCanceled:
		return "[Turn canceled]"
	case agent.TurnPhaseFailed:
		if event.Detail != "" {
			return "[Turn failed: " + event.Detail + "]"
		}
		return "[Turn failed]"
	default:
		return ""
	}
}

func (m *OutputBoxCompModel) Update(msg tea.Msg) (OutputBoxCompModel, tea.Cmd) {
	if mouse, ok := msg.(tea.MouseMsg); ok && mouse.Action == tea.MouseActionPress && mouse.Button == tea.MouseButtonLeft {
		m.selectItemAtRow(m.Viewport.YOffset + mouse.Y)
		return *m, nil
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
			}
		}
		if key.Type == tea.KeyEnter {
			m.toggleSelectedItem()
			return *m, nil
		}
	}
	var cmd tea.Cmd
	m.Viewport, cmd = m.Viewport.Update(msg)
	return *m, cmd
}

func (m *OutputBoxCompModel) selectItemAtRow(row int) {
	for itemID, span := range m.ItemRows {
		if row < span.Start || row >= span.End {
			continue
		}
		selectable := false
		for _, item := range m.Transcript.Snapshot().Items {
			if string(item.ID) == itemID && (item.Kind == transcript.KindReasoning || item.Kind == transcript.KindToolInvocation) {
				selectable = true
				break
			}
		}
		if !selectable {
			return
		}
		if m.SelectedItemID == itemID {
			m.toggleSelectedItem()
			return
		}
		m.SelectedItemID = itemID
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureSelectedItemVisible()
		return
	}
}

func (m *OutputBoxCompModel) moveSelection(direction int) {
	var selectable []string
	for _, item := range m.Transcript.Snapshot().Items {
		if item.Kind == transcript.KindReasoning || item.Kind == transcript.KindToolInvocation {
			selectable = append(selectable, string(item.ID))
		}
	}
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

func (m *OutputBoxCompModel) toggleSelectedItem() {
	if m.SelectedItemID == "" {
		return
	}
	for _, item := range m.Transcript.Snapshot().Items {
		if string(item.ID) != m.SelectedItemID {
			continue
		}
		switch item.Kind {
		case transcript.KindReasoning:
			if m.CollapsedItems[m.SelectedItemID] {
				delete(m.CollapsedItems, m.SelectedItemID)
			} else {
				m.CollapsedItems[m.SelectedItemID] = true
			}
		case transcript.KindToolInvocation:
			m.ExpandedItems[m.SelectedItemID] = !m.ExpandedItems[m.SelectedItemID]
		default:
			return
		}
		m.refreshTranscript(m.Viewport.AtBottom(), m.Viewport.YOffset)
		m.ensureSelectedItemVisible()
		return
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
	title := panelTitle
	if m.Focused {
		title = title.Underline(true)
	}
	content := lipgloss.JoinVertical(lipgloss.Left, title.Render("OUTPUT"), outputTextStyle.Render(m.Viewport.View()))
	return panelStyle.Width(m.Width).Height(m.Height).Render(content)
}

var outputTextStyle = lipgloss.NewStyle().
	Foreground(lipgloss.AdaptiveColor{Light: "#334155", Dark: "#E2E8F0"})
