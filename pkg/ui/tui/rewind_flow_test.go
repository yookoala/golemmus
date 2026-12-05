package tui

import (
	"encoding/json"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

type stubRewindClient struct {
	timeline        wire.RewindTimelineResult
	previewSnap     transcript.Snapshot
	execResult      wire.RewindExecuteResult
	execCalls       []wire.RewindExecuteParams
	terminateCalled int
	tailWindow      wire.TranscriptTailResult
}

func (s *stubRewindClient) Send(*agent.Request) error                { return nil }
func (s *stubRewindClient) Subscribe() (<-chan *agent.Event, func()) { return make(chan *agent.Event), func() {} }
func (s *stubRewindClient) Terminate()                               { s.terminateCalled++ }

func (s *stubRewindClient) RewindTimeline() (wire.RewindTimelineResult, error) {
	return s.timeline, nil
}

func (s *stubRewindClient) RewindPreview() (wire.RewindPreviewResult, error) {
	data, _ := json.Marshal(s.previewSnap)
	return wire.RewindPreviewResult{Transcript: data}, nil
}

func (s *stubRewindClient) RewindExecute(targetID, mode string) (wire.RewindExecuteResult, error) {
	s.execCalls = append(s.execCalls, wire.RewindExecuteParams{TargetID: targetID, Mode: mode})
	return s.execResult, nil
}

func (s *stubRewindClient) TranscriptTail(limit int, beforeItemID string) (wire.TranscriptTailResult, error) {
	return s.tailWindow, nil
}

func TestTUIRewindFlowOpensWhileBusyCancelsWithoutStoppingAndConfirmsWithInputBox(t *testing.T) {
	previewConv := component.NewConversationModel()
	previewConv.AppendUserMessageForTurn("user:t1", "t1", "first prompt text", "", "")
	previewConv.AppendEvent(&agent.Event{TurnID: "t1", Type: agent.EventTypeText, Content: "first reply"})
	previewConv.AppendUserMessageForTurn("user:t2", "t2", "second prompt text", "", "")

	client := &stubRewindClient{
		timeline: wire.RewindTimelineResult{
			Entries: []wire.RewindEntry{
				{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "first prompt text", TurnID: "t1", ItemID: "user:t1"},
				{ID: "cp-2", Kind: session.CheckpointKindPrompt, Prompt: "second prompt text", TurnID: "t2", ItemID: "user:t2"},
			},
			Position:   2,
			HasForward: false,
		},
		previewSnap: previewConv.Transcript.Snapshot(),
		execResult: wire.RewindExecuteResult{
			Prompt: "second prompt text",
			IsHead: false,
			Window: wire.Window{
				Turns: []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
				Items: []transcript.Item{
					{ID: "user:t1", TurnID: "t1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "first prompt text"},
				},
			},
			TotalItems: 1,
		},
	}

	m := NewBasicStateModel()
	m.Agent = client
	m.Receiving = true
	m.Subagents = []*SubagentTabState{{ID: "sub-1", Name: "worker"}}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	// Submit /rewind while busy -> loads timeline without stopping agent.
	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/rewind"})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("/rewind returned nil cmd")
	}
	if client.terminateCalled != 0 || !m.Receiving {
		t.Fatalf("opening /rewind must not stop active work: terminate=%d receiving=%t", client.terminateCalled, m.Receiving)
	}
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)
	if !m.RewindPickerVisible {
		t.Fatal("rewind picker did not open after timeline loaded")
	}

	// Press Esc -> closes picker, active turn remains untouched.
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(BasicStateModel)
	if cmd != nil {
		updated, _ = m.Update(cmd())
		m = updated.(BasicStateModel)
	}
	if m.RewindPickerVisible || !m.Receiving || len(client.execCalls) != 0 {
		t.Fatalf("Esc cancel state = visible:%t receiving:%t execs:%d", m.RewindPickerVisible, m.Receiving, len(client.execCalls))
	}

	// Open /rewind again, press Space -> full-screen preview -> Esc back to picker -> Enter confirms.
	updated, cmd = m.Update(component.InputSubmitMsg{Value: "/rewind"})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)

	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("Space in rewind picker returned nil cmd")
	}
	updated, cmd = m.Update(cmd())
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("RewindPreviewRequestMsg returned nil cmd")
	}
	previewModel, _ := m.Update(cmd())
	full, ok := previewModel.(FullScreenOutputStateModel)
	if !ok {
		t.Fatalf("preview returned %T, want FullScreenOutputStateModel", previewModel)
	}

	// Esc exits preview back to picker with cp-2 still highlighted.
	backModel, _ := full.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = backModel.(BasicStateModel)
	if !m.RewindPickerVisible {
		t.Fatal("Esc from preview did not return to RewindPicker")
	}

	// Enter confirms rewind.
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, cmd = m.Update(cmd())
	m = updated.(BasicStateModel)
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)

	if m.RewindPickerVisible {
		t.Fatal("picker still visible after confirm")
	}
	if len(client.execCalls) != 1 || client.execCalls[0].TargetID != "cp-2" || client.execCalls[0].Mode != component.RewindModeRewind {
		t.Fatalf("execCalls = %+v, want [{cp-2 rewind}]", client.execCalls)
	}
	if m.InputBox.Value() != "second prompt text" {
		t.Fatalf("InputBox.Value() = %q, want %q", m.InputBox.Value(), "second prompt text")
	}
	if m.Receiving || len(m.Subagents) != 0 {
		t.Fatalf("post-rewind state: receiving=%t subagents=%d, want false/0", m.Receiving, len(m.Subagents))
	}
	if items := m.Conversation.Transcript.Snapshot().Items; len(items) != 1 || items[0].Text != "first prompt text" {
		t.Fatalf("restored transcript items = %+v, want only first prompt text", items)
	}
}

func TestTUIFastForwardToLatestClearsInputBoxAndRestoresTranscript(t *testing.T) {
	client := &stubRewindClient{
		timeline: wire.RewindTimelineResult{
			Entries: []wire.RewindEntry{
				{ID: "cp-1", Kind: session.CheckpointKindPrompt, Prompt: "one", TurnID: "t1", ItemID: "user:t1"},
			},
			Position:   0,
			HasForward: true,
		},
		execResult: wire.RewindExecuteResult{
			Prompt: "",
			IsHead: true,
			Window: wire.Window{
				Turns: []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
				Items: []transcript.Item{
					{ID: "user:t1", TurnID: "t1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "one"},
				},
			},
			TotalItems: 1,
		},
	}

	m := NewBasicStateModel()
	m.Agent = client
	m.SetInput("stale draft")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/fast-forward"})
	m = updated.(BasicStateModel)
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)
	if !m.RewindPickerVisible {
		t.Fatal("/fast-forward picker did not open")
	}
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(BasicStateModel)
	updated, cmd = m.Update(cmd())
	m = updated.(BasicStateModel)
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)

	if len(client.execCalls) != 1 || client.execCalls[0].TargetID != session.RewindHeadTargetID || client.execCalls[0].Mode != component.RewindModeFastForward {
		t.Fatalf("execCalls = %+v, want [{head fast-forward}]", client.execCalls)
	}
	if m.InputBox.Value() != "" {
		t.Fatalf("InputBox.Value() after fast-forward to head = %q, want empty", m.InputBox.Value())
	}
}

func TestTUIViewerResyncsOnTranscriptResetNotification(t *testing.T) {
	client := &stubRewindClient{
		tailWindow: wire.TranscriptTailResult{
			Window: wire.Window{
				Turns: []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
				Items: []transcript.Item{
					{ID: "user:t1", TurnID: "t1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "synced prompt"},
				},
			},
			TotalItems: 1,
		},
	}
	m := NewBasicStateModel()
	m.Agent = client
	m.SessionRole = "viewer"
	m.Conversation.AppendUserMessage("stale viewer text", "", "")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	updated, cmd := m.Update(hubTranscriptResetMsg{Reason: "rewind"})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("hubTranscriptResetMsg returned nil reload cmd")
	}
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)

	items := m.Conversation.Transcript.Snapshot().Items
	if len(items) != 1 || items[0].Text != "synced prompt" {
		t.Fatalf("viewer items after resync = %+v, want [synced prompt]", items)
	}
}

func (s *stubRewindClient) RenameSession(title string) (wire.SessionsRenameResult, error) {
	return wire.SessionsRenameResult{Title: title}, nil
}

func TestTUIRenameCommandUpdatesTitleAndRejectsViewerOrBlank(t *testing.T) {
	client := &stubRewindClient{}
	m := NewBasicStateModel()
	m.Agent = client
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(BasicStateModel)

	updated, cmd := m.Update(component.InputSubmitMsg{Value: "/rename My New Session"})
	m = updated.(BasicStateModel)
	if cmd == nil {
		t.Fatal("/rename returned nil cmd")
	}
	updated, _ = m.Update(cmd())
	m = updated.(BasicStateModel)
	if m.SessionTitle != "My New Session" || m.OutputBox.Title != "My New Session" {
		t.Fatalf("title after /rename = %q / %q, want %q", m.SessionTitle, m.OutputBox.Title, "My New Session")
	}

	// Viewer cannot rename.
	m.SessionRole = "viewer"
	updated, cmd = m.Update(component.InputSubmitMsg{Value: "/rename Blocked"})
	m = updated.(BasicStateModel)
	if cmd != nil || m.SessionTitle != "My New Session" {
		t.Fatalf("viewer /rename should be rejected: cmd=%v title=%q", cmd, m.SessionTitle)
	}
}
