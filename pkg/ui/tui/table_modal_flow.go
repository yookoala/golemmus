package tui

import (
	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func extractTableModalData(tr *transcript.Transcript, msg component.OpenTableModalMsg) (component.TableModalData, bool) {
	if tr == nil {
		return component.TableModalData{}, false
	}
	for _, item := range tr.Snapshot().Items {
		if string(item.ID) != msg.ItemID {
			continue
		}
		if item.Kind != transcript.KindAssistantText && item.Kind != transcript.KindReasoning {
			return component.TableModalData{}, false
		}
		tbl, ok := component.ExtractMarkdownTable(item.Text, msg.TableIndex)
		if !ok {
			return component.TableModalData{}, false
		}
		return component.TableModalData{
			ItemID:     msg.ItemID,
			TableIndex: msg.TableIndex,
			Reasoning:  item.Kind == transcript.KindReasoning,
			Table:      tbl,
		}, true
	}
	return component.TableModalData{}, false
}

func (m *BasicStateModel) openTableModal(msg component.OpenTableModalMsg) (BasicStateModel, tea.Cmd) {
	data, ok := extractTableModalData(m.OutputBox.Transcript, msg)
	if !ok {
		return *m, nil
	}
	m.tableModalPrevFocus = m.Focus
	m.TableModal = component.NewTableModalModel(data, m.ViewWidth, m.ViewHeight)
	m.TableModalVisible = true
	m.Focus = FocusTableModal
	m.InputBox.Blur()
	return *m, nil
}

func (m *BasicStateModel) closeTableModal() (BasicStateModel, tea.Cmd) {
	m.TableModalVisible = false
	prev := m.tableModalPrevFocus
	if prev == FocusNone || prev == FocusTableModal {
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

func (m *BasicStateModel) syncTableModalLive() {
	if !m.TableModalVisible || m.OutputBox.Transcript == nil {
		return
	}
	data, ok := extractTableModalData(m.OutputBox.Transcript, component.OpenTableModalMsg{
		ItemID:     m.TableModal.Data.ItemID,
		TableIndex: m.TableModal.Data.TableIndex,
		Reasoning:  m.TableModal.Data.Reasoning,
	})
	if ok {
		m.TableModal.ApplyUpdate(data.Table)
	}
}
