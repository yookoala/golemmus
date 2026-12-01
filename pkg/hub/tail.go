package hub

import (
	"encoding/json"
	"fmt"

	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// DefaultTailLimit is the attach-time transcript window: prepare_restore and
// restore_commit carry the newest this many items (plus their turn and
// generation context) instead of the full record.
const DefaultTailLimit = 500

// maxTailLimit bounds one transcript_tail page; deeper history is walked
// with before_item_id cursors.
const maxTailLimit = 500

// tailWindow is one page cut from a transcript snapshot.
type tailWindow struct {
	Window       wire.Window
	OldestItemID string
	HasMore      bool
	TotalItems   int
}

// windowFor cuts one page from a canonical snapshot. Items arrive in
// snapshot order; with beforeItemID the page ends exactly at that item
// (exclusive) and walks older. The carried window includes every turn and
// generation its items reference, so wire.SnapshotFromWindow(window) always
// validates as a standalone record.
func windowFor(snapshot transcript.Snapshot, limit int, beforeItemID string) (tailWindow, error) {
	if limit < 0 {
		return tailWindow{}, fmt.Errorf("transcript_tail limit cannot be negative")
	}
	if limit == 0 {
		limit = DefaultTailLimit
	}
	if limit > maxTailLimit {
		return tailWindow{}, fmt.Errorf("transcript_tail limit %d exceeds the %d item page maximum", limit, maxTailLimit)
	}
	items := snapshot.Items
	end := len(items)
	if beforeItemID != "" {
		found := -1
		for index, item := range items {
			if string(item.ID) == beforeItemID {
				found = index
				break
			}
		}
		if found < 0 {
			return tailWindow{}, fmt.Errorf("transcript_tail cursor %q is not an item of this transcript", beforeItemID)
		}
		end = found
	}
	start := end - limit
	if start < 0 {
		start = 0
	}
	page := items[start:end]

	referencedTurns := make(map[transcript.TurnID]struct{}, len(page))
	referencedGenerations := make(map[transcript.GenerationID]struct{}, len(page))
	for _, item := range page {
		referencedTurns[item.TurnID] = struct{}{}
		if item.GenerationID != "" {
			referencedGenerations[item.GenerationID] = struct{}{}
		}
	}
	window := tailWindow{
		Window: wire.Window{
			Items:       append([]transcript.Item(nil), page...),
			Turns:       make([]transcript.Turn, 0, len(referencedTurns)),
			Generations: make([]transcript.Generation, 0, len(referencedGenerations)),
		},
		HasMore:    start > 0,
		TotalItems: len(items),
	}
	if len(page) > 0 {
		window.OldestItemID = string(page[0].ID)
	}
	for _, turn := range snapshot.Turns {
		if _, ok := referencedTurns[turn.ID]; ok {
			window.Window.Turns = append(window.Window.Turns, turn)
		}
	}
	for _, generation := range snapshot.Generations {
		if _, ok := referencedGenerations[generation.ID]; ok {
			window.Window.Generations = append(window.Window.Generations, generation)
		}
	}
	return window, nil
}

// handleTranscriptTail serves one transcript page of the conversation the
// connection is attached to.
func (h *Hub) handleTranscriptTail(c *conn, request wire.Request) (any, string) {
	var params wire.TranscriptTailParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	runtime := c.attachedRuntime()
	if params.SessionID != "" && params.SessionID != runtime.SessionID() {
		return nil, fmt.Sprintf("transcript_tail session %q is not the hub conversation", params.SessionID)
	}
	runtime.projMu.Lock()
	snapshot := runtime.Projector.Snapshot()
	runtime.projMu.Unlock()
	page, err := windowFor(snapshot, params.Limit, params.BeforeItemID)
	if err != nil {
		return nil, err.Error()
	}
	return wire.TranscriptTailResult{
		Window:       page.Window,
		OldestItemID: page.OldestItemID,
		HasMore:      page.HasMore,
		TotalItems:   page.TotalItems,
	}, ""
}

// baselineWindow cuts the attach baseline (tail window plus bookkeeping) out
// of a full normalized transcript.
func baselineWindow(full transcript.Snapshot) (wire.Window, int, error) {
	page, err := windowFor(full, DefaultTailLimit, "")
	if err != nil {
		return wire.Window{}, 0, err
	}
	return page.Window, page.TotalItems, nil
}
