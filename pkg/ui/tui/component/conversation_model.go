package component

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

type ConversationModel struct {
	Transcript        *transcript.Transcript
	activeTurnID      string
	nextID            uint64
	turns             map[string]bool
	openTurns         map[string]bool
	generations       map[generationKey]bool
	textRuns          map[runKey]transcript.ItemID
	lastRunKind       map[runGroup]transcript.Kind
	toolItems         map[toolKey]transcript.ItemID
	legacyGenerations map[string]string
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

func NewConversationModel() *ConversationModel {
	return &ConversationModel{
		Transcript:        transcript.New(),
		turns:             make(map[string]bool),
		openTurns:         make(map[string]bool),
		generations:       make(map[generationKey]bool),
		textRuns:          make(map[runKey]transcript.ItemID),
		lastRunKind:       make(map[runGroup]transcript.Kind),
		toolItems:         make(map[toolKey]transcript.ItemID),
		legacyGenerations: make(map[string]string),
	}
}

func RestoreConversationModel(snapshot transcript.Snapshot) (*ConversationModel, error) {
	transcriptModel, err := transcript.Restore(snapshot)
	if err != nil {
		return nil, err
	}
	model := NewConversationModel()
	model.Transcript = transcriptModel
	for _, turn := range snapshot.Turns {
		model.turns[string(turn.ID)] = true
		model.openTurns[string(turn.ID)] = turn.State == transcript.StateRunning
		model.advanceID(string(turn.ID))
	}
	for _, generation := range snapshot.Generations {
		key := generationKey{turnID: string(generation.TurnID), generationID: string(generation.ID)}
		model.generations[key] = generation.State == transcript.StateRunning
		model.advanceID(string(generation.ID))
	}
	for _, item := range snapshot.Items {
		model.advanceID(string(item.ID))
		if item.Kind == transcript.KindToolInvocation && item.Tool != nil {
			model.toolItems[toolKey{turnID: string(item.TurnID), generationID: string(item.GenerationID), callID: item.Tool.CallID}] = item.ID
		}
		if item.Kind == transcript.KindAssistantText || item.Kind == transcript.KindReasoning {
			group := runGroup{turnID: string(item.TurnID), generationID: string(item.GenerationID)}
			model.textRuns[runKey{group: group, kind: item.Kind}] = item.ID
			model.lastRunKind[group] = item.Kind
		}
	}
	return model, nil
}

func (m *ConversationModel) advanceID(value string) {
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return
	}
	parsed, err := strconv.ParseUint(parts[1], 10, 64)
	if err == nil && parsed > m.nextID {
		m.nextID = parsed
	}
}

func (m *ConversationModel) BeginTurn(turnID string) error {
	if err := m.Transcript.StartTurn(transcript.TurnID(turnID)); err != nil {
		return err
	}
	m.turns[turnID] = true
	m.openTurns[turnID] = true
	m.activeTurnID = turnID
	return nil
}

func (m *ConversationModel) AppendUserMessage(text, model, provider string) {
	turnID := m.newID("turn")
	if err := m.AppendUserMessageForTurn(m.newID("user"), turnID, text, model, provider); err != nil {
		m.AppendError(err)
	}
}

func (m *ConversationModel) AppendUserMessageForTurn(itemID, turnID, text, model, provider string) error {
	if err := m.Transcript.AddUserMessage(transcript.ItemID(itemID), transcript.TurnID(turnID), text, model, provider); err != nil {
		return err
	}
	m.turns[turnID] = true
	m.openTurns[turnID] = true
	m.activeTurnID = turnID
	return nil
}

func (m *ConversationModel) AppendEvent(event *agent.Event) error {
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
	return nil
}

func (m *ConversationModel) AppendError(err error) {
	m.AppendErrorForTurn("", err)
}

func (m *ConversationModel) AppendErrorForTurn(turnID string, err error) {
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
}

func (m *ConversationModel) applyToolEvent(turnID, generationID string, call *agent.ToolCallEvent) error {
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

func (m *ConversationModel) applyVisibleEvent(turnID, generationID string, event *agent.Event) error {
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

func (m *ConversationModel) startGeneration(turnID, generationID string) error {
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

func (m *ConversationModel) ensureGeneration(turnID, generationID string) error {
	key := generationKey{turnID: turnID, generationID: generationID}
	if m.generations[key] {
		return nil
	}
	return m.startGeneration(turnID, generationID)
}

func (m *ConversationModel) newID(prefix string) string {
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
