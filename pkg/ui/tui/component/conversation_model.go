package component

import (
	"github.com/yookoala/golemmus/pkg/event"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// ConversationModel is a thin compatibility wrapper around a
// transcript.TranscriptProjector. All semantic event assembly (active-turn
// tracking, generated IDs, open-turn/generation maps, text-run grouping,
// tool-call matching, legacy-generation mapping, and restore assembly) lives
// in the projector; this wrapper holds no reduction state of its own and only
// adapts the projector's UI-independent input facts and event API to the call
// sites that still use the component model. The Transcript field is the
// projector's transcript as a read handle for rendering and persistence
// consumers that call Snapshot and Subscribe directly; under the projector's
// single-writer contract only the projector's writer mutates it.
type ConversationModel struct {
	Projector  *transcript.TranscriptProjector
	Transcript *transcript.Transcript
}

func NewConversationModel() *ConversationModel {
	projector := transcript.NewTranscriptProjector()
	return &ConversationModel{Projector: projector, Transcript: projector.Transcript()}
}

func RestoreConversationModel(snapshot transcript.Snapshot) (*ConversationModel, error) {
	projector, err := transcript.RestoreTranscriptProjector(snapshot)
	if err != nil {
		return nil, err
	}
	return &ConversationModel{Projector: projector, Transcript: projector.Transcript()}, nil
}

func (m *ConversationModel) BeginTurn(turnID string) error {
	return m.Projector.BeginTurn(turnID)
}

func (m *ConversationModel) AppendUserMessage(text string) {
	if err := m.Projector.AppendInput(transcript.InputFact{Status: transcript.InputSubmitted, Text: text}); err != nil {
		m.AppendError(err)
	}
}

func (m *ConversationModel) AppendUserMessageForTurn(itemID, turnID, text string) error {
	return m.Projector.AppendInput(transcript.InputFact{Status: transcript.InputSubmitted, TurnID: turnID, ItemID: itemID, Text: text})
}

func (m *ConversationModel) AppendEvent(e *event.Event) error {
	return m.Projector.AppendEvent(e)
}

func (m *ConversationModel) AppendError(err error) {
	if err == nil {
		return
	}
	_ = m.Projector.AppendInput(transcript.InputFact{Status: transcript.InputRejected, Text: err.Error()})
}

func (m *ConversationModel) AppendErrorForTurn(turnID string, err error) {
	if err == nil {
		return
	}
	_ = m.Projector.AppendInput(transcript.InputFact{Status: transcript.InputRejected, TurnID: turnID, Text: err.Error()})
}
