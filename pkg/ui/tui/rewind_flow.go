package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// RewindClient is the optional hub RPC surface for /rewind and /fast-forward.
type RewindClient interface {
	RewindTimeline() (wire.RewindTimelineResult, error)
	RewindPreview() (wire.RewindPreviewResult, error)
	RewindExecute(targetID, mode string) (wire.RewindExecuteResult, error)
}

type hubTranscriptResetMsg wire.TranscriptResetParams

type rewindTimelineLoadedMsg struct {
	mode     string
	timeline wire.RewindTimelineResult
	err      error
}

type rewindPreviewLoadedMsg struct {
	entry   component.RewindPickerEntry
	preview wire.RewindPreviewResult
	err     error
}

type rewindExecutedMsg struct {
	mode   string
	result wire.RewindExecuteResult
	err    error
}

type viewerTranscriptResyncedMsg struct {
	tail wire.TranscriptTailResult
	err  error
}

func (m *BasicStateModel) rewindClient() RewindClient {
	if client, ok := m.Agent.(RewindClient); ok {
		return client
	}
	return nil
}

func (m *BasicStateModel) openRewindPicker(mode string) (BasicStateModel, tea.Cmd) {
	if m.SessionRole == "viewer" {
		m.OutputBox.AppendError(errors.New("rewind is only available to the session controller"))
		return *m, nil
	}
	client := m.rewindClient()
	if client == nil {
		m.OutputBox.AppendError(errors.New("rewind requires a hub session connection"))
		return *m, nil
	}
	return *m, func() tea.Msg {
		tl, err := client.RewindTimeline()
		return rewindTimelineLoadedMsg{mode: mode, timeline: tl, err: err}
	}
}

func (m *BasicStateModel) handleRewindTimelineLoaded(msg rewindTimelineLoadedMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		m.OutputBox.AppendError(fmt.Errorf("rewind unavailable: %w", msg.err))
		return *m, nil
	}
	entries := make([]component.RewindPickerEntry, len(msg.timeline.Entries))
	for i, e := range msg.timeline.Entries {
		entries[i] = component.RewindPickerEntry{
			ID:     e.ID,
			Kind:   e.Kind,
			Prompt: e.Prompt,
			TurnID: e.TurnID,
			ItemID: e.ItemID,
		}
	}
	picker := component.NewRewindPickerModel(msg.mode, entries, msg.timeline.Position, msg.timeline.HasForward)
	// Queued instructions ride in a separate section (plan §7): rendered but
	// never selectable — the cursor and confirm path skip them, so a queued
	// item can only enter the timeline by being sent.
	if len(msg.timeline.Queued) > 0 {
		queued := make([]component.RewindPickerEntry, len(msg.timeline.Queued))
		for i, q := range msg.timeline.Queued {
			queued[i] = component.RewindPickerEntry{
				ID:     q.ID,
				Kind:   wire.RewindEntryKindQueued,
				Prompt: q.Prompt,
				TurnID: q.TurnID,
				ItemID: q.ItemID,
			}
		}
		picker.SetQueued(queued)
	}
	if !picker.HasSelectable() {
		if msg.mode == component.RewindModeFastForward {
			m.OutputBox.AppendError(errors.New("nothing to fast-forward to"))
		} else {
			m.OutputBox.AppendError(errors.New("no earlier prompts available to rewind"))
		}
		return *m, nil
	}
	m.InspectPanelVisible = false
	m.ContextPanelVisible = false
	m.RenamePromptVisible = false
	picker.SetSize(m.ViewWidth, m.ViewHeight)
	m.RewindPicker = picker
	m.RewindPickerVisible = true
	m.Focus = FocusRewindPicker
	m.InputBox.Blur()
	return *m, m.enterAltScreenOverlayCmd()
}

func (m *BasicStateModel) closeRewindPicker() (BasicStateModel, tea.Cmd) {
	m.RewindPickerVisible = false
	m.Focus = FocusInputBox
	return *m, tea.Batch(m.exitAltScreenOverlayCmd(), m.InputBox.Focus())
}

func (m *BasicStateModel) handleRewindPreviewRequest(msg component.RewindPreviewRequestMsg) (BasicStateModel, tea.Cmd) {
	client := m.rewindClient()
	if client == nil {
		return *m, nil
	}
	entry := msg.Entry
	return *m, func() tea.Msg {
		preview, err := client.RewindPreview()
		return rewindPreviewLoadedMsg{entry: entry, preview: preview, err: err}
	}
}

func (m *BasicStateModel) handleRewindPreviewLoaded(msg rewindPreviewLoadedMsg) (tea.Model, tea.Cmd) {
	if !m.RewindPickerVisible {
		return *m, nil
	}
	if msg.err != nil {
		m.OutputBox.AppendError(fmt.Errorf("rewind preview failed: %w", msg.err))
		return *m, nil
	}
	var snap transcript.Snapshot
	if len(msg.preview.Transcript) > 0 {
		if err := json.Unmarshal(msg.preview.Transcript, &snap); err != nil {
			m.OutputBox.AppendError(fmt.Errorf("rewind preview decode failed: %w", err))
			return *m, nil
		}
	}
	previewConv, err := component.RestoreConversationModel(snap)
	if err != nil {
		m.OutputBox.AppendError(fmt.Errorf("rewind preview restore failed: %w", err))
		return *m, nil
	}
	targetItemID := resolveRewindTargetItemID(snap, msg.entry)
	return NewRewindPreviewFullScreenModel(m.GlobalState, previewConv, targetItemID, m.RewindPicker), enterFocusModeFromOverlayCmd(m.MouseMode)
}

func resolveRewindTargetItemID(snap transcript.Snapshot, entry component.RewindPickerEntry) string {
	if entry.ItemID != "" {
		for _, it := range snap.Items {
			if string(it.ID) == entry.ItemID {
				return entry.ItemID
			}
		}
	}
	for _, it := range snap.Items {
		if it.Kind == transcript.KindUserMessage && it.Text == entry.Prompt {
			return string(it.ID)
		}
	}
	return entry.ItemID
}

func (m *BasicStateModel) handleRewindConfirm(msg component.RewindConfirmMsg) (BasicStateModel, tea.Cmd) {
	client := m.rewindClient()
	if client == nil {
		return m.closeRewindPicker()
	}
	targetID, mode := msg.TargetID, msg.Mode
	return *m, func() tea.Msg {
		res, err := client.RewindExecute(targetID, mode)
		return rewindExecutedMsg{mode: mode, result: res, err: err}
	}
}

func (m *BasicStateModel) handleRewindExecuted(msg rewindExecutedMsg) (BasicStateModel, tea.Cmd) {
	m.RewindPickerVisible = false
	if msg.err != nil {
		exitCmd := m.exitAltScreenOverlayCmd()
		m.OutputBox.AppendError(fmt.Errorf("rewind failed: %w", msg.err))
		m.Focus = FocusInputBox
		return *m, tea.Batch(exitCmd, m.InputBox.Focus())
	}
	conv, err := component.RestoreConversationModel(wire.SnapshotFromWindow(msg.result.Window))
	if err != nil {
		exitCmd := m.exitAltScreenOverlayCmd()
		m.OutputBox.AppendError(fmt.Errorf("rewind restore failed: %w", err))
		m.Focus = FocusInputBox
		return *m, tea.Batch(exitCmd, m.InputBox.Focus())
	}
	m.Conversation = conv
	m.Subagents = nil
	m.ActiveTabID = ""
	m.resetBackgroundNotices()
	m.RateTracker.Reset()
	m.HubSpeedStats = nil
	m.Receiving = false
	m.ActiveTurnID = ""
	m.CancelRequested = false
	m.TurnPhase = ""
	m.LatestToken = ""
	if m.tailPaging != nil {
		m.tailPaging.pages = []wire.Window{msg.result.Window}
		m.tailPaging.hasMore = msg.result.TotalItems > len(msg.result.Window.Items)
	}
	m.bindActiveConversation(true)
	m.syncViewedTab(time.Now())
	if msg.result.IsHead {
		m.SetInput("")
	} else {
		m.SetInput(msg.result.Prompt)
	}
	m.Focus = FocusInputBox
	m.PendingMainBufferClear = true
	m.FlushedBlockKeys = nil
	if exitCmd := m.exitAltScreenOverlayCmd(); exitCmd != nil {
		return *m, tea.Batch(exitCmd, m.InputBox.Focus())
	}
	return *m, tea.Batch(m.rewriteMainBufferCmd(), m.InputBox.Focus())
}

func (m *BasicStateModel) handleTranscriptReset(msg hubTranscriptResetMsg) (BasicStateModel, tea.Cmd) {
	tailer, ok := m.Agent.(interface {
		TranscriptTail(limit int, beforeItemID string) (wire.TranscriptTailResult, error)
	})
	if !ok {
		return *m, nil
	}
	return *m, func() tea.Msg {
		tail, err := tailer.TranscriptTail(tuiTailLimit, "")
		return viewerTranscriptResyncedMsg{tail: tail, err: err}
	}
}

func (m *BasicStateModel) handleViewerTranscriptResynced(msg viewerTranscriptResyncedMsg) (BasicStateModel, tea.Cmd) {
	if msg.err != nil {
		return *m, nil
	}
	conv, err := component.RestoreConversationModel(wire.SnapshotFromWindow(msg.tail.Window))
	if err != nil {
		return *m, nil
	}
	m.Conversation = conv
	m.Subagents = nil
	m.ActiveTabID = ""
	m.resetBackgroundNotices()
	m.RateTracker.Reset()
	m.HubSpeedStats = nil
	m.Receiving = false
	m.ActiveTurnID = ""
	m.CancelRequested = false
	if m.tailPaging != nil {
		m.tailPaging.pages = []wire.Window{msg.tail.Window}
		m.tailPaging.hasMore = msg.tail.HasMore
	}
	m.bindActiveConversation(true)
	m.syncViewedTab(time.Now())
	return *m, m.rewriteMainBufferCmd()
}
