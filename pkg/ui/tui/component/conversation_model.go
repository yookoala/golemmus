package component

import (
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
)

// ConversationModel is the TUI-facing wrapper over projector.Projector. The
// entire transcript reducer lives in the projector; this wrapper only keeps
// the stable exported API and the Transcript handle used by rendering and
// persistence observers.
type ConversationModel struct {
	*projector.Projector
	Transcript *transcript.Transcript
}

func NewConversationModel() *ConversationModel {
	model := projector.New()
	return &ConversationModel{Projector: model, Transcript: model.Transcript()}
}

func RestoreConversationModel(snapshot transcript.Snapshot) (*ConversationModel, error) {
	model, err := projector.Restore(snapshot)
	if err != nil {
		return nil, err
	}
	return &ConversationModel{Projector: model, Transcript: model.Transcript()}, nil
}

// AppendEvent delegates to projector.Projector.Apply.
func (m *ConversationModel) AppendEvent(event *agent.Event) error {
	return m.Projector.Apply(event)
}

// StartStatefulNotice delegates to projector.Projector.StartStatefulNotice.
func (m *ConversationModel) StartStatefulNotice(text string) transcript.ItemID {
	return m.Projector.StartStatefulNotice(text)
}

// UpdateStatefulNotice delegates to projector.Projector.UpdateStatefulNotice.
func (m *ConversationModel) UpdateStatefulNotice(itemID transcript.ItemID, text string, state transcript.State) {
	m.Projector.UpdateStatefulNotice(itemID, text, state)
}

// CloseStatefulNotice delegates to projector.Projector.CloseStatefulNotice.
func (m *ConversationModel) CloseStatefulNotice(itemID transcript.ItemID) {
	m.Projector.CloseStatefulNotice(itemID)
}

// AppendNoticeWithTarget delegates to projector.Projector.AppendNoticeWithTarget.
func (m *ConversationModel) AppendNoticeWithTarget(text string, state transcript.State, targetItemID transcript.ItemID) transcript.ItemID {
	if m == nil || m.Projector == nil {
		return ""
	}
	return m.Projector.AppendNoticeWithTarget(text, state, targetItemID)
}

// EnsureSubagentSetup delegates to projector.Projector.EnsureSubagentSetup.
func (m *ConversationModel) EnsureSubagentSetup(setup *agent.SubagentSetup) {
	if m == nil || m.Projector == nil {
		return
	}
	m.Projector.EnsureSubagentSetup(setup)
}
