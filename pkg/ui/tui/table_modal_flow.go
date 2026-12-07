package tui

import (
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
