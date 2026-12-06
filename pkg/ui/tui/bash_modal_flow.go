package tui

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type bashTerminateResultMsg struct {
	jobID string
	err   error
}

func (g *GlobalState) canTerminateBash() bool {
	return g.SessionRole != "viewer"
}

func (g *GlobalState) terminateBashCmd(msg component.BashModalTerminateMsg) tea.Cmd {
	if !g.canTerminateBash() {
		return nil
	}
	client, ok := g.hubClient()
	if !ok {
		return func() tea.Msg {
			return bashTerminateResultMsg{jobID: msg.JobID, err: fmt.Errorf("hub client unavailable")}
		}
	}
	return func() tea.Msg {
		err := client.BashJobTerminate(msg.JobID, msg.CallID)
		return bashTerminateResultMsg{jobID: msg.JobID, err: err}
	}
}

func (m *BasicStateModel) openBashModal(msg component.OpenBashModalMsg) (BasicStateModel, tea.Cmd) {
	canTerminate := m.canTerminateBash()
	live := m.bashModalDataFor(msg.JobID, msg.CallID, canTerminate)

	var foundItem transcript.Item
	hasItem := false
	if m.OutputBox.Transcript != nil {
		for _, item := range m.OutputBox.Transcript.Snapshot().Items {
			if string(item.ID) == msg.ItemID || (item.Tool != nil && msg.CallID != "" && item.Tool.CallID == msg.CallID) {
				foundItem = item
				hasItem = true
				break
			}
		}
	}

	var data component.BashModalData
	if hasItem {
		data = component.ParseBashModalDataFromItem(foundItem, live, canTerminate)
	} else if live != nil {
		data = *live
	} else {
		return *m, nil
	}

	m.bashModalPrevFocus = m.Focus
	m.BashModal = component.NewBashModalModel(data, m.ViewWidth, m.ViewHeight)
	m.BashModalVisible = true
	m.Focus = FocusBashModal
	m.InputBox.Blur()
	return *m, nil
}

func (m *BasicStateModel) closeBashModal() (BasicStateModel, tea.Cmd) {
	m.BashModalVisible = false
	prev := m.bashModalPrevFocus
	if prev == FocusNone || prev == FocusBashModal {
		prev = FocusInputBox
	}
	m.Focus = prev
	if m.Focus == FocusInputBox {
		m.OutputBox.Focused = false
		return *m, m.InputBox.Focus()
	}
	m.OutputBox.Focused = m.Focus == FocusOutputBox
	return *m, nil
}

func (m *BasicStateModel) syncBashModalLive(updatedJobID string) {
	m.OutputBox.SetBashStates(m.bashWidgetStatuses())
	m.OutputBox.SetBashLiveData(m.bashLiveDataMap(m.canTerminateBash()), m.canTerminateBash())
	if !m.BashModalVisible {
		return
	}
	matchesJob := m.BashModal.Data.JobID != "" && m.BashModal.Data.JobID == updatedJobID
	matchesCall := m.BashModal.Data.CallID != "" && m.BashJobByCallID[m.BashModal.Data.CallID] == updatedJobID
	if !matchesJob && !matchesCall {
		return
	}
	if data := m.bashModalDataFor(updatedJobID, m.BashModal.Data.CallID, m.canTerminateBash()); data != nil {
		m.BashModal.ApplyUpdate(*data)
	}
}

func (m *BasicStateModel) terminateBashFromModal(msg component.BashModalTerminateMsg) (BasicStateModel, tea.Cmd) {
	return *m, m.terminateBashCmd(msg)
}
