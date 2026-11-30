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
