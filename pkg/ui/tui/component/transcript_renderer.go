package component

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const (
	widgetColorPrompt        = "#5EEAD4"
	widgetColorThinking      = "#94A3B8"
	widgetColorTool          = "#60A5FA"
	widgetColorSubagentSetup = "#E2E8F0"
	widgetColorNotice        = "#64748B"
	widgetColorAssistant     = "#5EEAD4"
	widgetColorRewindTarget  = "#F59E0B"

	widgetColorPromptDim        = "#2B6B63"
	widgetColorThinkingDim      = "#475569"
	widgetColorToolDim          = "#2E4D78"
	widgetColorSubagentSetupDim = "#64748B"
	widgetColorNoticeDim        = "#64748B"
	widgetColorAssistantDim     = "#2B6B63"
	widgetColorRewindTargetDim  = "#925E07"

	focusLineTintBg     = "#161E2E"
	userFocusLineTintBg = "#1B283D"

	statusColorSuccess = "#22C55E"
	statusColorFailure = "#EF4444"
	statusColorWarning = "#F59E0B"
	statusColorNeutral = "#94A3B8"
)

type RowSpan struct {
	Start int
	End   int
}

// MouseHitRegion maps a clickable horizontal span on a rendered transcript row
// to an inline widget action.
type MouseHitRegion struct {
	Row    int
	StartX int
	EndX   int // exclusive
	ItemID string
	Action string
}

type RenderedTranscript struct {
	Content         string
	ItemRows        map[string]RowSpan
	RowOwners       []string
	TitleRows       map[string]int
	HitRegions      []MouseHitRegion
	CapturableItems map[string]bool
}

type transcriptRenderCache struct {
	items  map[transcript.ItemID]transcriptRenderCacheEntry
	groups map[string]transcriptGroupRenderCacheEntry
}

// TranscriptRenderCache is an opaque render cache that callers (such as
// BasicStateModel's active-tail renderer) can persist across frames so
// unchanged transcript items and tool groups skip Markdown/ANSI re-rendering.
type TranscriptRenderCache = transcriptRenderCache

// NewTranscriptRenderCache allocates an empty persistent TranscriptRenderCache.
func NewTranscriptRenderCache() *TranscriptRenderCache {
	return &TranscriptRenderCache{}
}

type transcriptGroupRenderCacheEntry struct {
	key           string
	lines         []string
	rowCount      int
	headerRows    int
	isExpanded    bool
	childSpans    []groupChildSpan
	subfieldSpans []groupChildSpan
	hitRegions    []MouseHitRegion
	actionBars    []actionBarSpec
}

type groupChildSpan struct {
	itemID   string
	start    int
	end      int
	expanded bool
}

type transcriptRenderCacheKey struct {
	kind                transcript.Kind
	state               transcript.State
	stateful            bool
	text                string
	runner              string
	pauseState          agent.PauseState
	model               string
	provider            string
	authorName          string
	tool                bool
	callID              string
	name                string
	arguments           string
	intent              string
	result              string
	error               string
	bashState           string
	bashBackground      bool
	subagentSetup       string
	reasoningElapsedSec int
	reasoningFinished   bool
	width               int
	capturedTableIndex  int
	focusedTableIndex   int
	highlighted         bool
	expanded            bool
	collapsed           bool
	streamingSpinner    bool
	userStartedAtSec    int64
	inlineBashKey       string
	inlineTableKey      string
	subagentInfoKey     string
	subfieldKey         string
	displayKey          string
}

type transcriptRenderCacheEntry struct {
	key              transcriptRenderCacheKey
	lines            []string
	visible          bool
	rowCount         int
	isExpanded       bool
	isUserSurface    bool
	userAccentWidth  int
	edgeColor        string
	dimEdgeColor     string
	hasUnfocusedBar  bool
	hasLine0Bar      bool
	line0Collapsible bool
	useStreamSpin    bool
	spinnerText      string
	tableSpans       []MarkdownTableSpan
	subfieldSpans    []SubfieldSpan
	hitRegions       []MouseHitRegion
	actionBars       []actionBarSpec
}

type transcriptRenderOptions struct {
	runner               string
	liveStatus           string
	pauseState           agent.PauseState
	highlightItemID      string
	showStreamingSpinner bool
	groupTools           bool
	bashStates           map[string]BashWidgetStatus
	liveBashData         map[string]BashModalData
	inlineBash           map[string]*InlineBashState
	inlineTables         map[string]*InlineTableState
	subagentInfos        map[string]SubagentWidgetInfo
	canTerminateBash     bool
	now                  time.Time
	focusedRow           int
	showFocus            bool
	focusedTableID       string
	frozen               bool
	headerBanner         string
}

// RenderFrozenTranscriptItem renders a single transcript item for immutable
// scrollback output (frozen mode: background-started work that has not yet
// ended renders with the non-solid-circle ◌ icon rather than a live spinner).
func RenderFrozenTranscriptItem(item transcript.Item, width int, bashStates map[string]BashWidgetStatus, subagentInfos map[string]SubagentWidgetInfo) string {
	if item.ID == "" {
		item.ID = "frozen-item"
	}
	if item.TurnID == "" {
		item.TurnID = "frozen-turn"
	}
	if item.State == "" {
		item.State = transcript.StateSucceeded
	}
	if item.GenerationID == "" && (item.Kind == transcript.KindToolInvocation || item.Kind == transcript.KindAssistantText || item.Kind == transcript.KindReasoning) {
		item.GenerationID = "frozen-gen"
	}
	snap := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns:   []transcript.Turn{{ID: item.TurnID, State: item.State}},
		Items:   []transcript.Item{item},
	}
	if item.GenerationID != "" {
		snap.Generations = []transcript.Generation{{ID: item.GenerationID, TurnID: item.TurnID, State: item.State}}
	}
	rendered, err := renderTranscriptWithOptions(snap, width, "", nil, nil, nil, transcriptRenderOptions{
		bashStates:    bashStates,
		subagentInfos: subagentInfos,
		frozen:        true,
	})
	if err != nil {
		return ""
	}
	return rendered.Content
}

// FrozenScrollbackBlock represents one finalized (immutable) transcript block
// ready to be emitted once to the terminal's native main scrollback buffer.
type FrozenScrollbackBlock struct {
	Key      string
	Content  string
	Expanded bool
}

func isFinalizedItemExpanded(item transcript.Item, trimmedContent string, reasoningCollapsed bool) bool {
	if strings.Contains(trimmedContent, "\n") {
		return true
	}
	switch item.Kind {
	case transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindSubagentSetup:
		return true
	case transcript.KindReasoning:
		return !reasoningCollapsed
	default:
		return false
	}
}

// ActiveTailStartsExpanded reports whether the first unfinalized block in
// snapshot (the start of the active tail) is an expanded widget/group.
func ActiveTailStartsExpanded(
	snapshot transcript.Snapshot,
	receiving bool,
	reasoningCollapsed bool,
	bashStates map[string]BashWidgetStatus,
	subagentInfos map[string]SubagentWidgetInfo,
) bool {
	if len(snapshot.Items) == 0 {
		return false
	}
	blocks := groupTranscriptItems(snapshot.Items)
	finalizedCount := countFinalizedMainBufferBlocks(blocks, receiving, bashStates, subagentInfos)
	if finalizedCount >= len(blocks) {
		return false
	}
	first := blocks[finalizedCount]
	if first.Group != nil {
		return toolGroupIsExpandedWithBash(*first.Group, nil, bashStates)
	}
	if first.Item != nil {
		switch first.Item.Kind {
		case transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindSubagentSetup:
			return true
		case transcript.KindReasoning:
			return !reasoningCollapsed
		case transcript.KindToolInvocation:
			return false
		default:
			return strings.Contains(first.Item.Text, "\n")
		}
	}
	return false
}

func countFinalizedMainBufferBlocks(
	blocks []transcriptRenderBlock,
	receiving bool,
	bashStates map[string]BashWidgetStatus,
	subagentInfos map[string]SubagentWidgetInfo,
) int {
	finalizedCount := 0
	for idx, block := range blocks {
		if block.Group != nil {
			// A tool group at the very end of an actively receiving turn may
			// still accumulate additional consecutive tool calls.
			if receiving && idx == len(blocks)-1 {
				break
			}
			allDone := true
			for _, child := range block.Group.Items {
				if !isTranscriptItemFinalizedForMainBuffer(child, bashStates, subagentInfos) {
					allDone = false
					break
				}
			}
			if !allDone {
				break
			}
			finalizedCount++
		} else if block.Item != nil {
			// A trailing single tool call during an actively receiving turn may
			// merge into a multi-tool group if another tool of the same category
			// follows; keep it in the active tail until closed.
			if receiving && idx == len(blocks)-1 && block.Item.Kind == transcript.KindToolInvocation {
				break
			}
			if !isTranscriptItemFinalizedForMainBuffer(*block.Item, bashStates, subagentInfos) {
				break
			}
			finalizedCount++
		}
	}
	return finalizedCount
}

func isTranscriptItemFinalizedForMainBuffer(item transcript.Item, bashStates map[string]BashWidgetStatus, subagentInfos map[string]SubagentWidgetInfo) bool {
	switch item.Kind {
	case transcript.KindUserMessage, transcript.KindSubagentSetup:
		return true
	case transcript.KindNotice:
		return item.State != transcript.StateRunning
	case transcript.KindAssistantText, transcript.KindReasoning:
		return item.State != transcript.StateRunning && item.State != transcript.StateStreaming
	case transcript.KindToolInvocation:
		if item.State != transcript.StateRunning && item.State != transcript.StateStreaming {
			return true
		}
		if item.Tool != nil && item.Tool.Name == "bash" {
			if st := effectiveBashStatus(item, bashStates); st != nil && st.Background {
				return true
			}
		}
		if item.Tool != nil && isSubagentSpawnTool(item.Tool.Name) {
			if _, info := resolveSpawnSubagentInfo(item, subagentInfos); info != nil && info.Background {
				return true
			}
		}
		return false
	default:
		return item.State != transcript.StateRunning && item.State != transcript.StateStreaming
	}
}

// FlushFinalizedMainBufferBlocks renders only the newly finalized prefix blocks
// in snapshot that are not yet present in alreadyFlushed. Blocks whose key is
// already in alreadyFlushed are skipped without rendering, while a finished
// turn's "turn-end:<tid>" timestamp row is still emitted once when the turn
// reaches terminal state even if its last content block was already flushed.
func FlushFinalizedMainBufferBlocks(
	snapshot transcript.Snapshot,
	width int,
	receiving bool,
	reasoningCollapsed bool,
	bashStates map[string]BashWidgetStatus,
	subagentInfos map[string]SubagentWidgetInfo,
	alreadyFlushed map[string]bool,
	now time.Time,
) []FrozenScrollbackBlock {
	if width <= 0 || len(snapshot.Items) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	blocks := groupTranscriptItems(snapshot.Items)
	finalizedCount := countFinalizedMainBufferBlocks(blocks, receiving, bashStates, subagentInfos)
	if finalizedCount == 0 {
		return nil
	}

	var collapsedMap map[string]bool
	ensureCollapsedMap := func() map[string]bool {
		if !reasoningCollapsed || collapsedMap != nil {
			return collapsedMap
		}
		collapsedMap = make(map[string]bool)
		for _, item := range snapshot.Items {
			if item.Kind == transcript.KindReasoning {
				collapsedMap[string(item.ID)] = true
			}
		}
		return collapsedMap
	}

	turnByID := make(map[transcript.TurnID]transcript.Turn, len(snapshot.Turns))
	for _, turn := range snapshot.Turns {
		turnByID[turn.ID] = turn
	}
	lastVisibleBlockForTurn := make(map[transcript.TurnID]int, len(snapshot.Turns))
	for i, block := range blocks {
		if !isTranscriptBlockVisible(block) {
			continue
		}
		if tid := blockTurnID(block); tid != "" {
			lastVisibleBlockForTurn[tid] = i
		}
	}

	// Render each newly finalized block independently in frozen mode (wrap-safe,
	// ◌ for started-not-ended background widgets). Already-flushed blocks skip
	// rendering completely.
	finalized := make([]FrozenScrollbackBlock, 0, finalizedCount)
	for i := 0; i < finalizedCount; i++ {
		block := blocks[i]
		var blockKey string
		if block.Group != nil {
			blockKey = block.Group.ID
		} else if block.Item != nil {
			blockKey = string(block.Item.ID)
		}
		wasFlushed := blockKey != "" && alreadyFlushed[blockKey]
		emitted := wasFlushed
		if !wasFlushed {
			if block.Group != nil {
				groupSnap := subsetSnapshotForItems(snapshot, block.Group.Items)
				rendered, err := renderTranscriptWithOptions(groupSnap, width, "", nil, ensureCollapsedMap(), nil, transcriptRenderOptions{
					groupTools:    true,
					bashStates:    bashStates,
					subagentInfos: subagentInfos,
					now:           now,
					frozen:        true,
				})
				if err == nil && strings.TrimSpace(ansi.Strip(rendered.Content)) != "" {
					trimmed := strings.TrimPrefix(rendered.Content, "\n")
					finalized = append(finalized, FrozenScrollbackBlock{
						Key:      block.Group.ID,
						Content:  trimmed,
						Expanded: strings.Contains(trimmed, "\n") || toolGroupIsExpandedWithBash(*block.Group, nil, bashStates),
					})
					emitted = true
				}
			} else if block.Item != nil {
				itemSnap := subsetSnapshotForItems(snapshot, []transcript.Item{*block.Item})
				rendered, err := renderTranscriptWithOptions(itemSnap, width, "", nil, ensureCollapsedMap(), nil, transcriptRenderOptions{
					groupTools:    false,
					bashStates:    bashStates,
					subagentInfos: subagentInfos,
					now:           now,
					frozen:        true,
				})
				if err == nil && strings.TrimSpace(ansi.Strip(rendered.Content)) != "" {
					trimmed := strings.TrimPrefix(rendered.Content, "\n")
					finalized = append(finalized, FrozenScrollbackBlock{
						Key:      string(block.Item.ID),
						Content:  trimmed,
						Expanded: isFinalizedItemExpanded(*block.Item, trimmed, reasoningCollapsed),
					})
					emitted = true
				}
			}
		}
		if emitted {
			if tid := blockTurnID(block); tid != "" {
				turnEndKey := "turn-end:" + string(tid)
				if !alreadyFlushed[turnEndKey] {
					if lastIdx, ok := lastVisibleBlockForTurn[tid]; ok && i == lastIdx {
						if turn, ok := turnByID[tid]; ok && isTerminalTurnState(turn.State) && turn.FinishedAt != nil {
							finalized = append(finalized, FrozenScrollbackBlock{
								Key:      turnEndKey,
								Content:  renderTurnEndTimestampRow(*turn.FinishedAt, width, now),
								Expanded: false,
							})
						}
					}
				}
			}
		}
	}
	return finalized
}

// RenderActiveMainBufferTail renders only the live, unfinalized suffix
// (blocks[finalizedCount:]) of snapshot for BasicStateModel's height-capped
// View(). Already-finalized historical blocks are never iterated or rendered.
// When cache is non-nil, unchanged items within the active tail reuse cached
// renders.
func RenderActiveMainBufferTail(
	snapshot transcript.Snapshot,
	width int,
	receiving bool,
	reasoningCollapsed bool,
	bashStates map[string]BashWidgetStatus,
	subagentInfos map[string]SubagentWidgetInfo,
	runner string,
	now time.Time,
	cache *TranscriptRenderCache,
) string {
	if width <= 0 || len(snapshot.Items) == 0 {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	blocks := groupTranscriptItems(snapshot.Items)
	finalizedCount := countFinalizedMainBufferBlocks(blocks, receiving, bashStates, subagentInfos)
	if finalizedCount >= len(blocks) {
		return ""
	}
	var tailItems []transcript.Item
	for i := finalizedCount; i < len(blocks); i++ {
		if blocks[i].Group != nil {
			tailItems = append(tailItems, blocks[i].Group.Items...)
		} else if blocks[i].Item != nil {
			tailItems = append(tailItems, *blocks[i].Item)
		}
	}
	if len(tailItems) == 0 {
		return ""
	}
	var collapsedMap map[string]bool
	if reasoningCollapsed {
		for _, item := range tailItems {
			if item.Kind == transcript.KindReasoning {
				if collapsedMap == nil {
					collapsedMap = make(map[string]bool)
				}
				collapsedMap[string(item.ID)] = true
			}
		}
	}
	tailSnap := subsetSnapshotForItems(snapshot, tailItems)
	rendered, err := renderTranscriptWithOptions(tailSnap, width, "", nil, collapsedMap, cache, transcriptRenderOptions{
		runner:               runner,
		showStreamingSpinner: true,
		groupTools:           true,
		bashStates:           bashStates,
		subagentInfos:        subagentInfos,
		now:                  now,
		frozen:               false,
	})
	if err != nil {
		return ""
	}
	return rendered.Content
}

// PartitionTranscriptForMainBuffer splits snapshot into:
//   - finalized: immutable prefix blocks ready to flush once via tea.Println
//   - activeTail: rendered live suffix (streaming items, running foreground
//     tools, or still-open tool groups) for BasicStateModel's height-capped View().
func PartitionTranscriptForMainBuffer(
	snapshot transcript.Snapshot,
	width int,
	receiving bool,
	reasoningCollapsed bool,
	bashStates map[string]BashWidgetStatus,
	subagentInfos map[string]SubagentWidgetInfo,
	runner string,
	now time.Time,
) (finalized []FrozenScrollbackBlock, activeTail string) {
	if width <= 0 || len(snapshot.Items) == 0 {
		return nil, ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	finalized = FlushFinalizedMainBufferBlocks(
		snapshot,
		width,
		receiving,
		reasoningCollapsed,
		bashStates,
		subagentInfos,
		nil,
		now,
	)
	activeTail = RenderActiveMainBufferTail(
		snapshot,
		width,
		receiving,
		reasoningCollapsed,
		bashStates,
		subagentInfos,
		runner,
		now,
		nil,
	)
	return finalized, activeTail
}

func subsetSnapshotForItems(full transcript.Snapshot, items []transcript.Item) transcript.Snapshot {
	turnNeeded := make(map[transcript.TurnID]bool, len(items))
	genNeeded := make(map[transcript.GenerationID]bool, len(items))
	for _, it := range items {
		if it.TurnID != "" {
			turnNeeded[it.TurnID] = true
		}
		if it.GenerationID != "" {
			genNeeded[it.GenerationID] = true
		}
	}
	turns := make([]transcript.Turn, 0, len(turnNeeded))
	seenTurns := make(map[transcript.TurnID]bool, len(turnNeeded))
	for _, t := range full.Turns {
		if turnNeeded[t.ID] {
			turns = append(turns, t)
			seenTurns[t.ID] = true
		}
	}
	for tid := range turnNeeded {
		if !seenTurns[tid] {
			turns = append(turns, transcript.Turn{ID: tid, State: transcript.StateSucceeded})
		}
	}
	gens := make([]transcript.Generation, 0, len(genNeeded))
	seenGens := make(map[transcript.GenerationID]bool, len(genNeeded))
	for _, g := range full.Generations {
		if genNeeded[g.ID] {
			gens = append(gens, g)
			seenGens[g.ID] = true
		}
	}
	for _, it := range items {
		if it.GenerationID != "" && !seenGens[it.GenerationID] {
			gens = append(gens, transcript.Generation{ID: it.GenerationID, TurnID: it.TurnID, State: it.State})
			seenGens[it.GenerationID] = true
		}
	}
	return transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       turns,
		Generations: gens,
		Items:       items,
	}
}

func RenderTranscript(snapshot transcript.Snapshot, width int) (RenderedTranscript, error) {
	return renderTranscriptWithState(snapshot, width, "", nil, nil)
}

func renderTranscriptWithState(snapshot transcript.Snapshot, width int, capturedItemID string, expandedItems, collapsedItems map[string]bool) (RenderedTranscript, error) {
	return renderTranscriptWithCache(snapshot, width, capturedItemID, expandedItems, collapsedItems, nil)
}

func renderTranscriptWithCache(snapshot transcript.Snapshot, width int, capturedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache) (RenderedTranscript, error) {
	return renderTranscriptWithCacheAndRunner(snapshot, width, capturedItemID, expandedItems, collapsedItems, cache, "[runner]")
}

func renderTranscriptWithCacheAndRunner(snapshot transcript.Snapshot, width int, capturedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache, runner string) (RenderedTranscript, error) {
	return renderTranscriptWithOptions(snapshot, width, capturedItemID, expandedItems, collapsedItems, cache, transcriptRenderOptions{runner: runner})
}

func renderTranscriptWithOptions(snapshot transcript.Snapshot, width int, capturedItemID string, expandedItems, collapsedItems map[string]bool, cache *transcriptRenderCache, opts transcriptRenderOptions) (RenderedTranscript, error) {
	runner := opts.runner
	now := opts.now
	if now.IsZero() {
		now = time.Now()
	}
	if width <= 0 {
		return RenderedTranscript{}, fmt.Errorf("render width must be positive")
	}
	if err := snapshot.Validate(); err != nil {
		return RenderedTranscript{}, fmt.Errorf("validate transcript snapshot: %w", err)
	}

	var content strings.Builder
	itemRows := make(map[string]RowSpan)
	titleRows := make(map[string]int)
	capturableItems := make(map[string]bool)
	var rowOwners []string
	var hitRegions []MouseHitRegion
	row := 0
	hasHeaderBanner := false
	if opts.headerBanner != "" {
		banner := strings.TrimRight(opts.headerBanner, "\n")
		if banner != "" {
			hasHeaderBanner = true
			content.WriteString(banner)
			bannerLines := strings.Count(banner, "\n") + 1
			for i := 0; i < bannerLines; i++ {
				rowOwners = append(rowOwners, "")
			}
			row += bannerLines
		}
	}
	visibleItemCount := 0
	prevExpanded := false
	var streamingItemID transcript.ItemID
	if opts.showStreamingSpinner && strings.TrimSpace(opts.liveStatus) == "" {
		streamingItemID = latestVisibleStreamingItemID(snapshot.Items)
	}
	var blocks []transcriptRenderBlock
	if opts.groupTools {
		blocks = groupTranscriptItems(snapshot.Items)
	} else {
		blocks = make([]transcriptRenderBlock, len(snapshot.Items))
		for i := range snapshot.Items {
			blocks[i] = transcriptRenderBlock{Item: &snapshot.Items[i]}
		}
	}
	var turnByID map[transcript.TurnID]transcript.Turn
	var lastVisibleBlockForTurn map[transcript.TurnID]int
	if !opts.frozen {
		turnByID = make(map[transcript.TurnID]transcript.Turn, len(snapshot.Turns))
		for _, turn := range snapshot.Turns {
			turnByID[turn.ID] = turn
		}
		lastVisibleBlockForTurn = make(map[transcript.TurnID]int, len(snapshot.Turns))
		for i, block := range blocks {
			if !isTranscriptBlockVisible(block) {
				continue
			}
			if tid := blockTurnID(block); tid != "" {
				lastVisibleBlockForTurn[tid] = i
			}
		}
	}
	emitTurnEndTimestamp := func(blockIdx int, block transcriptRenderBlock) {
		if opts.frozen {
			return
		}
		tid := blockTurnID(block)
		if tid == "" {
			return
		}
		lastIdx, ok := lastVisibleBlockForTurn[tid]
		if !ok || blockIdx != lastIdx {
			return
		}
		turn, ok := turnByID[tid]
		if !ok || !isTerminalTurnState(turn.State) || turn.FinishedAt == nil {
			return
		}
		content.WriteString("\n")
		content.WriteString(renderTurnEndTimestampRow(*turn.FinishedAt, width, now))
		rowOwners = append(rowOwners, "")
		row++
	}
	for blockIdx, block := range blocks {
		if block.Group != nil {
			entry := renderToolGroupCached(*block.Group, width, expandedItems, cache, runner, opts)
			currExpanded := entry.isExpanded || entry.rowCount > 1
			if visibleItemCount > 0 {
				if prevExpanded || currExpanded {
					content.WriteString("\n\n")
					rowOwners = append(rowOwners, "")
					row++
				} else {
					content.WriteString("\n")
				}
			} else if hasHeaderBanner {
				content.WriteString("\n\n")
				rowOwners = append(rowOwners, "")
				row++
			} else {
				content.WriteString("\n")
				rowOwners = append(rowOwners, "")
				row++
			}
			start := row
			focusedLocal := -1
			if opts.showFocus && opts.focusedRow >= start && opts.focusedRow < start+entry.rowCount {
				focusedLocal = opts.focusedRow - start
			}
			var nestedSpans []nestedGutterSpan
			collapsibleRows := map[int]bool{0: true}
			for _, child := range entry.childSpans {
				collapsibleRows[child.start] = true
			}
			for _, sf := range entry.subfieldSpans {
				nestedSpans = append(nestedSpans, nestedGutterSpan{
					Start:    sf.start,
					End:      sf.end,
					Expanded: sf.expanded,
				})
				collapsibleRows[sf.start] = true
			}
			groupLines := applyFocusedActionBars(entry.lines, entry.actionBars, focusedLocal)
			content.WriteString(applyBlockGutter(groupLines, blockGutterOptions{
				width:           width,
				edgeColor:       widgetColorTool,
				dimEdgeColor:    widgetColorToolDim,
				hasUnfocusedBar: true,
				hasLine0Bar:     true,
				collapsibleRows: collapsibleRows,
				focusedLocal:    focusedLocal,
				nestedSpans:     nestedSpans,
			}))
			gutterOffset := 0
			if width >= 3 {
				gutterOffset = 2
			}
			for _, h := range entry.hitRegions {
				h.Row += start
				h.StartX += gutterOffset
				h.EndX += gutterOffset
				hitRegions = append(hitRegions, h)
			}
			for i := 0; i < entry.rowCount; i++ {
				owner := block.Group.ID
				for _, child := range entry.childSpans {
					if i >= child.start && i < child.end {
						owner = child.itemID
						break
					}
				}
				for _, sf := range entry.subfieldSpans {
					if i >= sf.start && i < sf.end {
						owner = sf.itemID
						break
					}
				}
				rowOwners = append(rowOwners, owner)
			}
			row += entry.rowCount
			itemRows[block.Group.ID] = RowSpan{Start: start, End: start + entry.headerRows}
			titleRows[block.Group.ID] = start
			for _, child := range entry.childSpans {
				itemRows[child.itemID] = RowSpan{Start: start + child.start, End: start + child.end}
				titleRows[child.itemID] = start + child.start
			}
			for _, sf := range entry.subfieldSpans {
				itemRows[sf.itemID] = RowSpan{Start: start + sf.start, End: start + sf.end}
				titleRows[sf.itemID] = start + sf.start
			}
			visibleItemCount++
			prevExpanded = currExpanded
			emitTurnEndTimestamp(blockIdx, block)
			continue
		}
		item := *block.Item
		itemID := string(item.ID)
		expanded, collapsed := expandedItems[itemID], collapsedItems[itemID]
		capturedTableIndex := -1
		if capItemID, idx, ok := ParseTableSubwidgetID(capturedItemID); ok && capItemID == itemID {
			capturedTableIndex = idx
		}
		focusedTableIndex := -1
		if focItemID, idx, ok := ParseTableSubwidgetID(opts.focusedTableID); ok && focItemID == itemID {
			focusedTableIndex = idx
		}
		streamingSpinner := streamingItemID != "" && item.ID == streamingItemID
		highlighted := opts.highlightItemID != "" && string(item.ID) == opts.highlightItemID
		bashStatus := effectiveBashStatus(item, opts.bashStates)
		var liveBash *BashModalData
		if item.Kind == transcript.KindToolInvocation && item.Tool != nil && item.Tool.Name == "bash" && opts.liveBashData != nil {
			if data, ok := opts.liveBashData[item.Tool.CallID]; ok {
				copyData := data
				liveBash = &copyData
			}
		}
		var bashState *InlineBashState
		if opts.inlineBash != nil {
			bashState = opts.inlineBash[itemID]
		}
		key := transcriptRenderCacheKeyFor(item, width, capturedTableIndex, focusedTableIndex, highlighted, expanded, collapsed, runner, streamingSpinner, bashStatus, now)
		key.pauseState = opts.pauseState
		if item.Kind == transcript.KindToolInvocation && item.Tool != nil && item.Tool.Name == "bash" && expanded {
			key.inlineBashKey = inlineBashCacheFragment(bashState, liveBash, opts.canTerminateBash)
		}
		var subagentInfo *SubagentWidgetInfo
		if item.Kind == transcript.KindToolInvocation && item.Tool != nil && isSubagentSpawnTool(item.Tool.Name) {
			if sid, info := resolveSpawnSubagentInfo(item, opts.subagentInfos); sid != "" {
				key.subagentInfoKey = sid + "|" + subagentInfoCacheFragment(info)
				if info != nil {
					copyInfo := *info
					subagentInfo = &copyInfo
					if !opts.frozen && (info.Status == "running" || info.Status == "waiting_for_subagent") {
						key.runner = runner
					}
				}
			}
			if expanded {
				key.subfieldKey = subfieldExpandedCacheFragment(itemID, expandedItems)
			}
		}
		if item.Kind == transcript.KindSubagentSetup && !collapsed {
			key.subfieldKey = subfieldExpandedCacheFragment(itemID, expandedItems)
		}
		if item.Kind == transcript.KindAssistantText || item.Kind == transcript.KindReasoning {
			key.inlineTableKey = inlineTableCacheFragment(itemID, opts.inlineTables)
		}
		entry, cached := transcriptRenderCacheEntry{}, false
		if cache != nil {
			entry, cached = cache.items[item.ID]
		}
		if !cached || entry.key != key {
			text, visible := renderTranscriptItemWithContext(item, expanded, collapsed, runner, bashStatus, subagentInfo, opts.pauseState, opts.frozen)
			if visible {
				edgeColor, hasUnfocusedBar := widgetBarColor(item.Kind, highlighted)
				dimEdgeColor := widgetBarDimColor(item.Kind, highlighted)
				hasLine0Bar := hasUnfocusedBar
				line0Collapsible := item.Kind != transcript.KindNotice
				gutterWidth := 0
				if width >= 3 {
					gutterWidth = 2
				}
				wrapWidth := max(1, width-gutterWidth)
				var lines []string
				var tableSpans []MarkdownTableSpan
				var subfieldSpans []SubfieldSpan
				var itemHits []MouseHitRegion
				var itemActionBars []actionBarSpec
				isUserSurface := false
				userAccentWidth := 0
				isExpanded := false
				useStreamSpin := false
				spinnerText := ""

				if item.Kind == transcript.KindUserMessage {
					if collapsed {
						lines = []string{renderCollapsedPromptRow(item, highlighted, wrapWidth, now)}
						isExpanded = false
					} else {
						// Unified with Focus Mode and frozen scrollback: the prompt
						// renders as a titled, full-width grey surface widget in every
						// view.
						var accentW int
						lines, accentW = renderUserMessageBodyRows(item, width, highlighted, now)
						isUserSurface = true
						userAccentWidth = accentW
						isExpanded = true
					}
				} else if item.Kind == transcript.KindAssistantText {
					if collapsed {
						lines = []string{renderCollapsedAssistantText(item, text, runner, now, wrapWidth)}
						hasUnfocusedBar = true
						hasLine0Bar = true
						isExpanded = false
					} else {
						wrapped, spans, hits := renderMarkdownWithTablesAndState(text, wrapWidth, lipgloss.NewStyle(), false, itemID, capturedTableIndex, focusedTableIndex, opts.inlineTables, true)
						lines = strings.Split(wrapped, "\n")
						tableSpans = spans
						itemHits = hits
						isExpanded = true
						if streamingSpinner {
							st, sw := normalizedSpinnerText(runner)
							if width >= sw+2 {
								useStreamSpin = true
								spinnerText = st
							}
						}
					}
				} else if item.Kind == transcript.KindReasoning {
					title := renderReasoningTitle(item, text, runner, now)
					if collapsed {
						lines = []string{truncateSingleLine(title, wrapWidth)}
						isExpanded = false
					} else {
						baseStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
						prefixWrapped := sealANSILines(ansi.Wrap(title, wrapWidth, " "))
						bodyWrapped, spans, hits := renderMarkdownWithTablesAndState(text, wrapWidth, baseStyle, true, itemID, capturedTableIndex, focusedTableIndex, opts.inlineTables, true)
						prefixRows := strings.Count(prefixWrapped, "\n") + 1
						for i := range spans {
							spans[i].Span.Start += prefixRows + 1
							spans[i].Span.End += prefixRows + 1
						}
						for i := range hits {
							hits[i].Row += prefixRows + 1
						}
						tableSpans = spans
						itemHits = hits
						lines = strings.Split(prefixWrapped+"\n\n"+bodyWrapped, "\n")
						isExpanded = true
					}
				} else if item.Kind == transcript.KindToolInvocation {
					if !expanded {
						lines = []string{truncateSingleLine(text, wrapWidth)}
						isExpanded = false
					} else if item.Tool != nil && item.Tool.Name == "bash" {
						var bar *actionBarSpec
						lines, itemHits, bar = renderInlineBashLines(item, runner, bashStatus, opts.pauseState, liveBash, opts.canTerminateBash, bashState, wrapWidth)
						if bar != nil {
							itemActionBars = append(itemActionBars, *bar)
						}
						isExpanded = true
					} else if item.Tool != nil && isSubagentSpawnTool(item.Tool.Name) {
						var bar *actionBarSpec
						lines, itemHits, subfieldSpans, bar = renderExpandedSpawnSubagentLines(item, runner, opts.pauseState, opts.subagentInfos, expandedItems, wrapWidth)
						if bar != nil {
							itemActionBars = append(itemActionBars, *bar)
						}
						isExpanded = true
					} else {
						lines = renderExpandedToolLines(item, runner, wrapWidth)
						isExpanded = true
					}
				} else if item.Kind == transcript.KindSubagentSetup {
					if collapsed {
						lines = []string{truncateSingleLine(text, wrapWidth)}
						isExpanded = false
					} else {
						lines, subfieldSpans = renderExpandedSubagentSetupLines(itemID, item.SubagentSetup, expandedItems, wrapWidth)
						isExpanded = true
					}
				} else if item.Kind == transcript.KindNotice {
					if collapsed {
						lines = []string{truncateSingleLine(text, wrapWidth)}
						isExpanded = false
						line0Collapsible = true
					} else {
						wrapped := sealANSILines(ansi.Wrap(text, wrapWidth, " "))
						lines = strings.Split(wrapped, "\n")
						isExpanded = len(lines) > 1
						line0Collapsible = len(lines) > 1
					}
				} else {
					wrapped := sealANSILines(ansi.Wrap(text, wrapWidth, " "))
					lines = strings.Split(wrapped, "\n")
					isExpanded = len(lines) > 1
					line0Collapsible = false
				}

				entry = transcriptRenderCacheEntry{
					key:              key,
					lines:            lines,
					visible:          true,
					rowCount:         len(lines),
					isExpanded:       isExpanded,
					isUserSurface:    isUserSurface,
					userAccentWidth:  userAccentWidth,
					edgeColor:        edgeColor,
					dimEdgeColor:     dimEdgeColor,
					hasUnfocusedBar:  hasUnfocusedBar,
					hasLine0Bar:      hasLine0Bar,
					line0Collapsible: line0Collapsible,
					useStreamSpin:    useStreamSpin,
					spinnerText:      spinnerText,
					tableSpans:       tableSpans,
					subfieldSpans:    subfieldSpans,
					hitRegions:       itemHits,
					actionBars:       itemActionBars,
				}
			} else {
				entry = transcriptRenderCacheEntry{key: key}
			}
			if cache != nil {
				if cache.items == nil {
					cache.items = make(map[transcript.ItemID]transcriptRenderCacheEntry)
				}
				cache.items[item.ID] = entry
			}
		}
		if !entry.visible {
			continue
		}
		currExpanded := entry.isExpanded || entry.rowCount > 1
		if visibleItemCount > 0 {
			if prevExpanded || currExpanded {
				content.WriteString("\n\n")
				rowOwners = append(rowOwners, "")
				row++
			} else {
				content.WriteString("\n")
			}
		} else if hasHeaderBanner {
			content.WriteString("\n\n")
			rowOwners = append(rowOwners, "")
			row++
		} else {
			content.WriteString("\n")
			rowOwners = append(rowOwners, "")
			row++
		}
		start := row
		focusedLocal := -1
		if opts.showFocus && opts.focusedRow >= start && opts.focusedRow < start+entry.rowCount {
			focusedLocal = opts.focusedRow - start
		}
		var capturedSpan RowSpan
		if capturedTableIndex >= 0 {
			for _, ts := range entry.tableSpans {
				if ts.Index == capturedTableIndex && ts.Overflow {
					capturedSpan = ts.Span
					break
				}
			}
		}
		var nestedSpans []nestedGutterSpan
		var collapsibleRows map[int]bool
		if entry.line0Collapsible {
			// If Line 0 is occupied by a capturable table, Line 0 enters table
			// capture rather than toggling the parent widget.
			line0IsCapturableTable := false
			for _, ts := range entry.tableSpans {
				if ts.Overflow && ts.Span.Start <= 0 && ts.Span.End > 0 {
					line0IsCapturableTable = true
					break
				}
			}
			if !line0IsCapturableTable {
				collapsibleRows = map[int]bool{0: true}
			}
		}
		for _, sf := range entry.subfieldSpans {
			nestedSpans = append(nestedSpans, nestedGutterSpan{
				Start:    sf.Span.Start,
				End:      sf.Span.End,
				Expanded: sf.Expanded,
			})
			if collapsibleRows == nil {
				collapsibleRows = make(map[int]bool)
			}
			collapsibleRows[sf.Span.Start] = true
		}
		itemLines := applyFocusedActionBars(entry.lines, entry.actionBars, focusedLocal)
		if entry.isUserSurface {
			content.WriteString(applyUserMessageGutter(itemLines, entry.userAccentWidth, entry.edgeColor, entry.dimEdgeColor, focusedLocal))
		} else {
			content.WriteString(applyBlockGutter(itemLines, blockGutterOptions{
				width:           width,
				edgeColor:       entry.edgeColor,
				dimEdgeColor:    entry.dimEdgeColor,
				hasUnfocusedBar: entry.hasUnfocusedBar,
				hasLine0Bar:     entry.hasLine0Bar,
				collapsibleRows: collapsibleRows,
				useStreamSpin:   entry.useStreamSpin,
				spinnerText:     entry.spinnerText,
				pauseState:      opts.pauseState,
				focusedLocal:    focusedLocal,
				capturedSpan:    capturedSpan,
				nestedSpans:     nestedSpans,
			}))
		}
		gutterOffset := 0
		if width >= 3 {
			gutterOffset = 2
		}
		for _, h := range entry.hitRegions {
			h.Row += start
			h.StartX += gutterOffset
			h.EndX += gutterOffset
			hitRegions = append(hitRegions, h)
		}
		for i := 0; i < entry.rowCount; i++ {
			owner := itemID
			for _, ts := range entry.tableSpans {
				if i >= ts.Span.Start && i < ts.Span.End {
					owner = TableSubwidgetID(itemID, ts.Index)
					break
				}
			}
			for _, sf := range entry.subfieldSpans {
				if i >= sf.Span.Start && i < sf.Span.End {
					owner = SubfieldSubwidgetID(itemID, sf.Field)
					break
				}
			}
			rowOwners = append(rowOwners, owner)
		}
		row += entry.rowCount
		itemRows[itemID] = RowSpan{Start: start, End: row}
		titleRows[itemID] = start
		for _, ts := range entry.tableSpans {
			tableID := TableSubwidgetID(itemID, ts.Index)
			itemRows[tableID] = RowSpan{
				Start: start + ts.Span.Start,
				End:   start + ts.Span.End,
			}
			titleRows[tableID] = start + ts.Span.Start
			if ts.Overflow {
				capturableItems[tableID] = true
			}
		}
		for _, sf := range entry.subfieldSpans {
			sfID := SubfieldSubwidgetID(itemID, sf.Field)
			itemRows[sfID] = RowSpan{
				Start: start + sf.Span.Start,
				End:   start + sf.Span.End,
			}
			titleRows[sfID] = start + sf.Span.Start
		}
		visibleItemCount++
		prevExpanded = currExpanded
		emitTurnEndTimestamp(blockIdx, block)
	}
	if statusBlock := renderLiveStatusBlock(opts.liveStatus, runner, opts.pauseState, width); statusBlock != "" {
		if visibleItemCount > 0 || hasHeaderBanner {
			content.WriteString("\n\n")
			rowOwners = append(rowOwners, "")
		} else {
			content.WriteString("\n")
			rowOwners = append(rowOwners, "")
		}
		content.WriteString(statusBlock)
		statusLines := strings.Count(statusBlock, "\n") + 1
		for i := 0; i < statusLines; i++ {
			rowOwners = append(rowOwners, "")
		}
	}
	return RenderedTranscript{
		Content:         content.String(),
		ItemRows:        itemRows,
		RowOwners:       rowOwners,
		TitleRows:       titleRows,
		HitRegions:      hitRegions,
		CapturableItems: capturableItems,
	}, nil
}

func renderStatusGlyph(glyph, color string) string {
	if lipgloss.ColorProfile() == termenv.Ascii {
		return glyph
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(glyph)
}

func renderStatusCircle(color string) string {
	return renderStatusGlyph("●", color)
}

func renderHollowStatusCircle(color string) string {
	return renderStatusGlyph("○", color)
}

func renderBackgroundStartedIcon() string {
	return renderStatusGlyph("◌", statusColorNeutral)
}

func neutralStatusColor(state transcript.State) string {
	switch state {
	case transcript.StateFailed, transcript.StateIncomplete:
		return statusColorFailure
	case transcript.StateCanceled:
		return statusColorWarning
	default:
		return statusColorNeutral
	}
}

var (
	pausingSpinnerStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning))
	pausedIconStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning))
)

// RenderPauseAwareSpinner renders a normal spinner when active, a yellow
// spinner when pausing, and a static ⏸ icon when paused.
func RenderPauseAwareSpinner(runner string, pauseState agent.PauseState) string {
	switch pauseState {
	case agent.PauseStatePaused:
		if lipgloss.ColorProfile() == termenv.Ascii {
			return "⏸"
		}
		return pausedIconStyle.Render("⏸")
	case agent.PauseStatePausing:
		spinnerText, _ := normalizedSpinnerText(runner)
		if lipgloss.ColorProfile() == termenv.Ascii {
			return spinnerText
		}
		return pausingSpinnerStyle.Render(spinnerText)
	default:
		return renderSpinnerPrefix(runner)
	}
}

func renderSpinnerPrefix(runner string) string {
	spinnerText, _ := normalizedSpinnerText(runner)
	if lipgloss.ColorProfile() == termenv.Ascii {
		return spinnerText
	}
	return spinnerStyle.Render(spinnerText)
}

func widgetBarColor(kind transcript.Kind, highlighted bool) (color string, hasUnfocusedBar bool) {
	switch kind {
	case transcript.KindUserMessage:
		if highlighted {
			return widgetColorRewindTarget, true
		}
		return widgetColorPrompt, true
	case transcript.KindReasoning:
		return widgetColorThinking, true
	case transcript.KindToolInvocation:
		return widgetColorTool, true
	case transcript.KindSubagentSetup:
		return widgetColorSubagentSetup, true
	case transcript.KindNotice:
		return widgetColorNotice, true
	case transcript.KindAssistantText:
		return widgetColorAssistant, false
	default:
		return "", false
	}
}

func widgetBarDimColor(kind transcript.Kind, highlighted bool) string {
	switch kind {
	case transcript.KindUserMessage:
		if highlighted {
			return widgetColorRewindTargetDim
		}
		return widgetColorPromptDim
	case transcript.KindReasoning:
		return widgetColorThinkingDim
	case transcript.KindToolInvocation:
		return widgetColorToolDim
	case transcript.KindSubagentSetup:
		return widgetColorSubagentSetupDim
	case transcript.KindNotice:
		return widgetColorNoticeDim
	case transcript.KindAssistantText:
		return widgetColorAssistantDim
	default:
		return ""
	}
}

func truncateSingleLine(s string, maxWidth int) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	if maxWidth <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= maxWidth {
		return s
	}
	ellipsis := "…"
	if lipgloss.ColorProfile() == termenv.Ascii {
		ellipsis = "..."
	}
	if maxWidth <= ansi.StringWidth(ellipsis) {
		return ansi.Truncate(s, maxWidth, "")
	}
	return ansi.Truncate(s, maxWidth, ellipsis)
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return strings.TrimSpace(text)
}

type nestedGutterSpan struct {
	Start    int
	End      int
	Expanded bool
}

func applyFocusedActionBars(lines []string, bars []actionBarSpec, focusedLocal int) []string {
	if focusedLocal < 0 || len(bars) == 0 {
		return lines
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	var out []string
	for _, bar := range bars {
		if bar.LocalRow == focusedLocal && bar.LocalRow >= 0 && bar.LocalRow < len(lines) {
			if out == nil {
				out = append([]string(nil), lines...)
			}
			out[bar.LocalRow], _ = renderActionBarButtons(bar, true, ascii)
		}
	}
	if out != nil {
		return out
	}
	return lines
}

type blockGutterOptions struct {
	width           int
	edgeColor       string
	dimEdgeColor    string
	hasUnfocusedBar bool
	hasLine0Bar     bool
	collapsibleRows map[int]bool
	useStreamSpin   bool
	spinnerText     string
	pauseState      agent.PauseState
	focusedLocal    int
	capturedSpan    RowSpan
	nestedSpans     []nestedGutterSpan
}

// applyRowBackgroundTint paints a subtle background tint across a rendered row
// (optionally padding with spaces to padWidth) while preserving foreground SGR
// styles and sealing the row with a clean ANSI reset so background never bleeds.
func applyRowBackgroundTint(text, bgColor string, padWidth int) string {
	if lipgloss.ColorProfile() == termenv.Ascii || bgColor == "" {
		return text
	}
	if padWidth > 0 {
		if w := ansi.StringWidth(text); w < padWidth {
			text += strings.Repeat(" ", padWidth-w)
		}
	}
	background := lipgloss.NewStyle().Background(lipgloss.Color(bgColor)).Render(" ")
	space := strings.IndexByte(background, ' ')
	if space <= 0 {
		return text
	}
	prefix, suffix := background[:space], background[space+1:]
	if prefix == "" {
		return text
	}
	var out strings.Builder
	out.Grow(len(text) + len(prefix)*4 + len(suffix))
	out.WriteString(prefix)
	segmentStart := 0
	reverseVideo := false
	for index := 0; index+1 < len(text); index++ {
		if text[index] != '\x1b' || text[index+1] != '[' {
			continue
		}
		end := strings.IndexByte(text[index+2:], 'm')
		if end < 0 {
			break
		}
		end += index + 2
		sequence := text[index : end+1]
		if segmentStart < index {
			out.WriteString(text[segmentStart:index])
		}
		out.WriteString(sequence)
		reverseVideo = reverseVideoAfterSGR(sequence, reverseVideo)
		if !reverseVideo {
			out.WriteString(prefix)
		}
		segmentStart = end + 1
		index = end
	}
	if segmentStart < len(text) {
		out.WriteString(text[segmentStart:])
	}
	out.WriteString(suffix)
	return out.String()
}

func applyBlockGutter(lines []string, opt blockGutterOptions) string {
	if opt.width < 3 {
		return strings.Join(lines, "\n")
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	dimColor := opt.dimEdgeColor
	if dimColor == "" {
		dimColor = opt.edgeColor
	}
	brightUnfocusedCell := " "
	if opt.hasLine0Bar && !ascii && opt.edgeColor != "" {
		brightUnfocusedCell = lipgloss.NewStyle().Foreground(lipgloss.Color(opt.edgeColor)).Render("▎")
	}
	dimUnfocusedCell := " "
	if opt.hasUnfocusedBar && !ascii && dimColor != "" {
		dimUnfocusedCell = lipgloss.NewStyle().Foreground(lipgloss.Color(dimColor)).Render("▎")
	}
	mediumCell := " "
	strongCell := " "
	focusedTintCell := " "
	if !ascii && opt.edgeColor != "" {
		style := lipgloss.NewStyle().Foreground(lipgloss.Color(opt.edgeColor))
		mediumCell = style.Render("▌")
		strongCell = style.Render("█")
		focusedTintCell = style.Background(lipgloss.Color(focusLineTintBg)).Render("▌")
	}
	spinCell := opt.spinnerText
	if opt.useStreamSpin {
		spinCell = RenderPauseAwareSpinner(opt.spinnerText, opt.pauseState)
	}
	const mutedNestedColor = "#64748B"
	out := make([]string, len(lines))
	for i, line := range lines {
		isFocused := i == opt.focusedLocal
		if ns, ok := findNestedGutterSpan(opt.nestedSpans, i); ok {
			if ascii {
				out[i] = "   " + line
				continue
			}
			isSubLine0 := i == ns.Start
			outerGlyph := "▎"
			bridgeBg := mutedNestedColor
			innerColor := mutedNestedColor
			innerGlyph := "▎"
			tintRow := false
			if isFocused {
				bridgeBg = opt.edgeColor
				innerColor = opt.edgeColor
				innerGlyph = "▌"
				tintRow = isSubLine0
			} else if ns.Expanded {
				if isSubLine0 {
					bridgeBg = opt.edgeColor
					innerColor = opt.edgeColor
				} else {
					bridgeBg = dimColor
					innerColor = dimColor
				}
			}
			col0 := lipgloss.NewStyle().Foreground(lipgloss.Color(dimColor)).Background(lipgloss.Color(bridgeBg)).Render(outerGlyph)
			if tintRow {
				col1 := lipgloss.NewStyle().Foreground(lipgloss.Color(innerColor)).Background(lipgloss.Color(focusLineTintBg)).Render(innerGlyph)
				tinted := applyRowBackgroundTint(" "+line, focusLineTintBg, max(0, opt.width-2))
				out[i] = col0 + col1 + tinted
			} else {
				col1 := lipgloss.NewStyle().Foreground(lipgloss.Color(innerColor)).Render(innerGlyph)
				out[i] = col0 + col1 + " " + line
			}
			continue
		}
		isCaptured := i >= opt.capturedSpan.Start && i < opt.capturedSpan.End
		if isCaptured {
			out[i] = strongCell + " " + line
		} else if isFocused {
			if opt.collapsibleRows[i] && !ascii && opt.edgeColor != "" {
				tinted := applyRowBackgroundTint(" "+line, focusLineTintBg, max(0, opt.width-1))
				out[i] = focusedTintCell + tinted
			} else {
				out[i] = mediumCell + " " + line
			}
		} else if i == 0 && opt.useStreamSpin {
			pad := max(1, 2-ansi.StringWidth(opt.spinnerText))
			out[i] = spinCell + strings.Repeat(" ", pad) + line
		} else if i == 0 && opt.hasLine0Bar {
			out[i] = brightUnfocusedCell + " " + line
		} else if i > 0 && opt.hasUnfocusedBar {
			out[i] = dimUnfocusedCell + " " + line
		} else {
			out[i] = "  " + line
		}
	}
	return strings.Join(out, "\n")
}

func findNestedGutterSpan(spans []nestedGutterSpan, row int) (nestedGutterSpan, bool) {
	for _, s := range spans {
		if row >= s.Start && row < s.End {
			return s, true
		}
	}
	return nestedGutterSpan{}, false
}

func applyUserMessageGutter(bodyRows []string, accentWidth int, accentColor, dimColor string, focusedLocal int) string {
	if accentWidth <= 0 {
		return strings.Join(bodyRows, "\n")
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	if dimColor == "" {
		dimColor = accentColor
	}
	unfocusedGlyph := "▎"
	mediumGlyph := "▌"
	if ascii {
		unfocusedGlyph = " "
		mediumGlyph = " "
	}
	brightEdgeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(accentColor)).Background(lipgloss.Color(inputBackground))
	dimEdgeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(dimColor)).Background(lipgloss.Color(inputBackground))
	focusedLine0EdgeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(accentColor)).Background(lipgloss.Color(userFocusLineTintBg))

	brightUnfocusedEdge := brightEdgeStyle.Render(unfocusedGlyph)
	dimUnfocusedEdge := dimEdgeStyle.Render(unfocusedGlyph)
	mediumEdge := brightEdgeStyle.Render(mediumGlyph)
	focusedLine0Edge := focusedLine0EdgeStyle.Render(mediumGlyph)

	out := make([]string, len(bodyRows))
	for i, body := range bodyRows {
		if i == focusedLocal {
			if i == 0 && !ascii {
				out[i] = focusedLine0Edge + applyRowBackgroundTint(body, userFocusLineTintBg, 0)
			} else {
				out[i] = mediumEdge + body
			}
		} else if i == 0 {
			out[i] = brightUnfocusedEdge + body
		} else {
			out[i] = dimUnfocusedEdge + body
		}
	}
	return strings.Join(out, "\n")
}

func normalizedSpinnerText(runner string) (string, int) {
	spinnerText := strings.TrimSpace(ansi.Strip(runner))
	if spinnerText == "" {
		spinnerText = "⠋"
	}
	return spinnerText, ansi.StringWidth(spinnerText)
}

func isReasoningStreaming(item transcript.Item) bool {
	return item.Kind == transcript.KindReasoning && item.State == transcript.StateStreaming && item.FinishedAt == nil
}

// shortcut: UTF-8 byte/4 estimate; upgrade if providers emit per-chunk reasoning token usage
func estimateReasoningTokens(text string) int {
	if text == "" {
		return 0
	}
	return max(1, (len(text)+3)/4)
}

func formatCompactTokenEstimate(tokens int) string {
	if tokens <= 1 {
		return "~1 token"
	}
	if tokens < 1000 {
		return fmt.Sprintf("~%d tokens", tokens)
	}
	k := strings.TrimSuffix(fmt.Sprintf("%.1f", float64(tokens)/1000.0), ".0")
	return fmt.Sprintf("~%sk tokens", k)
}

func formatReasoningDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "<1s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return fmt.Sprintf("%dm %ds", int(d/time.Minute), int((d%time.Minute)/time.Second))
}

func reasoningDuration(item transcript.Item, now time.Time) (time.Duration, bool) {
	if item.StartedAt == nil {
		return 0, false
	}
	end := now
	if item.FinishedAt != nil {
		end = *item.FinishedAt
	}
	d := end.Sub(*item.StartedAt)
	if d < 0 {
		d = 0
	}
	return d, true
}

func renderCollapsedAssistantText(item transcript.Item, rawText, runner string, now time.Time, wrapWidth int) string {
	streaming := item.State == transcript.StateStreaming
	var parts []string
	if d, ok := reasoningDuration(item, now); ok {
		parts = append(parts, formatReasoningDuration(d))
	}
	if tokens := estimateReasoningTokens(rawText); tokens > 0 {
		parts = append(parts, formatCompactTokenEstimate(tokens))
	}
	meta := ""
	if len(parts) > 0 {
		meta = " (" + strings.Join(parts, ", ") + ")"
	}
	preview := strings.Join(strings.Fields(rawText), " ")
	titleStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))
	metaStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	ascii := lipgloss.ColorProfile() == termenv.Ascii

	var prefix string
	label := "Said"
	if streaming {
		prefix = renderSpinnerPrefix(runner) + " "
		label = "Saying"
	} else {
		prefix = renderStatusCircle(neutralStatusColor(item.State)) + " "
	}
	if !ascii {
		label = titleStyle.Render(label)
		if meta != "" {
			meta = metaStyle.Render(meta)
		}
	}
	head := prefix + label + meta + ": "
	if preview == "" {
		return truncateSingleLine(strings.TrimSuffix(head, ": "), wrapWidth)
	}
	return truncateSingleLine(head+preview, wrapWidth)
}

func renderReasoningTitle(item transcript.Item, rawText, runner string, now time.Time) string {
	active := isReasoningStreaming(item)
	label := "Thought"
	if active {
		label = "Thinking..."
	}
	var parts []string
	if d, ok := reasoningDuration(item, now); ok {
		parts = append(parts, formatReasoningDuration(d))
	}
	if tokens := estimateReasoningTokens(rawText); tokens > 0 {
		parts = append(parts, formatCompactTokenEstimate(tokens))
	}
	statusPrefix := ""
	if !active {
		switch item.State {
		case transcript.StateCanceled:
			statusPrefix = "canceled"
		case transcript.StateFailed:
			statusPrefix = "failed"
		case transcript.StateIncomplete:
			statusPrefix = "incomplete"
		}
	}
	meta := ""
	if statusPrefix != "" && len(parts) > 0 {
		meta = fmt.Sprintf(" (%s · %s)", statusPrefix, strings.Join(parts, ", "))
	} else if statusPrefix != "" {
		meta = fmt.Sprintf(" (%s)", statusPrefix)
	} else if len(parts) > 0 {
		meta = fmt.Sprintf(" (%s)", strings.Join(parts, ", "))
	}
	var indicator string
	if active {
		indicator = renderSpinnerPrefix(runner)
	} else {
		indicator = renderHollowStatusCircle(neutralStatusColor(item.State))
	}
	titleStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E8F0"))
	metaStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	if meta == "" {
		return indicator + " " + titleStyle.Render(label)
	}
	return indicator + " " + titleStyle.Render(label) + metaStyle.Render(meta)
}

func latestVisibleStreamingItemID(items []transcript.Item) transcript.ItemID {
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		if !transcriptItemVisible(item) {
			continue
		}
		if item.Kind == transcript.KindReasoning {
			if isReasoningStreaming(item) {
				return item.ID
			}
			return ""
		}
		if item.Kind == transcript.KindAssistantText && item.State == transcript.StateStreaming {
			return item.ID
		}
		return ""
	}
	return ""
}

func transcriptItemVisible(item transcript.Item) bool {
	switch item.Kind {
	case transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindReasoning:
		return safeTranscriptText(item.Text) != ""
	case transcript.KindToolInvocation:
		return item.Tool != nil
	case transcript.KindNotice:
		return strings.TrimSpace(safeTranscriptText(item.Text)) != ""
	case transcript.KindSubagentSetup:
		return item.SubagentSetup != nil
	default:
		return false
	}
}

func renderLiveStatusBlock(status, runner string, pauseState agent.PauseState, width int) string {
	text := strings.TrimSpace(safeTranscriptText(status))
	if text == "" || width <= 0 {
		return ""
	}
	statusStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	spinnerText, spinnerWidth := normalizedSpinnerText(runner)
	if pauseState == agent.PauseStatePaused {
		spinnerText = "⏸"
		spinnerWidth = ansi.StringWidth(spinnerText)
	}
	hasPrefix := width >= spinnerWidth+2
	wrapWidth := width
	if hasPrefix {
		wrapWidth = width - spinnerWidth - 1
	}
	wrapped := sealANSILines(ansi.Wrap(statusStyle.Render(text), max(1, wrapWidth), " "))
	if !hasPrefix {
		return wrapped
	}
	prefix := RenderPauseAwareSpinner(spinnerText, pauseState)
	indent := strings.Repeat(" ", spinnerWidth+1)
	lines := strings.Split(wrapped, "\n")
	for index := range lines {
		if index == 0 {
			lines[index] = prefix + " " + lines[index]
		} else {
			lines[index] = indent + lines[index]
		}
	}
	return strings.Join(lines, "\n")
}

func effectiveBashStatus(item transcript.Item, bashStates map[string]BashWidgetStatus) *BashWidgetStatus {
	if item.Kind != transcript.KindToolInvocation || item.Tool == nil || item.Tool.Name != "bash" {
		return nil
	}
	if bashStates != nil {
		if st, ok := bashStates[item.Tool.CallID]; ok {
			copySt := st
			return &copySt
		}
	}
	if item.Tool.BashState != "" {
		return &BashWidgetStatus{
			JobID:    item.Tool.BashJobID,
			State:    item.Tool.BashState,
			ExitCode: item.Tool.BashExitCode,
		}
	}
	return nil
}

func transcriptRenderCacheKeyFor(item transcript.Item, width int, capturedTableIndex, focusedTableIndex int, highlighted, expanded, collapsed bool, runner string, streamingSpinner bool, bashStatus *BashWidgetStatus, now time.Time) transcriptRenderCacheKey {
	key := transcriptRenderCacheKey{
		kind: item.Kind, state: item.State, stateful: item.Stateful, text: item.Text, width: width,
		capturedTableIndex: capturedTableIndex, focusedTableIndex: focusedTableIndex, highlighted: highlighted, expanded: expanded, collapsed: collapsed, streamingSpinner: streamingSpinner,
		reasoningElapsedSec: -1,
	}
	if item.Kind == transcript.KindReasoning {
		key.reasoningFinished = !isReasoningStreaming(item)
		if isReasoningStreaming(item) {
			key.runner = runner
		}
		if d, ok := reasoningDuration(item, now); ok {
			key.reasoningElapsedSec = int(d / time.Second)
		}
	}
	if item.Kind == transcript.KindAssistantText && collapsed {
		if item.State == transcript.StateStreaming {
			key.runner = runner
		}
		if d, ok := reasoningDuration(item, now); ok {
			key.reasoningElapsedSec = int(d / time.Second)
		}
	}
	if item.Kind == transcript.KindUserMessage {
		key.model = item.Model
		key.provider = item.Provider
		key.authorName = item.AuthorName
		if item.StartedAt != nil {
			key.userStartedAtSec = item.StartedAt.Unix()
		}
	}
	if streamingSpinner {
		key.runner = runner
	}
	if item.Kind == transcript.KindNotice && item.Stateful && item.State == transcript.StateRunning {
		key.runner = runner
	}
	if item.Tool != nil {
		key.tool = true
		key.callID = item.Tool.CallID
		key.name = item.Tool.Name
		key.arguments = item.Tool.Arguments
		key.intent = item.Tool.Intent
		key.result = item.Tool.Result
		key.error = item.Tool.Error
		key.displayKey = toolDisplayCacheFingerprint(item.Tool.Display)
		if bashStatus != nil {
			key.bashState = bashStatus.State
			key.bashBackground = bashStatus.Background
		}
		if item.State == transcript.StateRunning || (bashStatus != nil && bashStatus.State == "running") {
			key.runner = runner
		}
	}
	if item.SubagentSetup != nil {
		key.subagentSetup = subagentSetupCacheKey(item.SubagentSetup)
	}
	return key
}

const PromptTimeColor = "#4B5563"

// FormatPromptTimeLabel renders a relative timestamp for prompt widgets,
// turn-end timestamps, and the live status bar clock:
// "HH:MM" for today, "Yesterday, HH:MM" for yesterday, "N days ago, HH:MM"
// within ten days, and "YYYY-MM-DD, HH:MM" for older dates. All arithmetic is
// on local-time calendar days.
func FormatPromptTimeLabel(at time.Time, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	atDay := localDayKey(at)
	nowDay := localDayKey(now)
	switch {
	case atDay.Equal(nowDay):
		return at.Local().Format("15:04")
	case atDay.AddDate(0, 0, 1).Equal(nowDay):
		return "Yesterday, " + at.Local().Format("15:04")
	case nowDay.Sub(atDay) > 24*time.Hour && nowDay.Sub(atDay) <= 10*24*time.Hour:
		return fmt.Sprintf("%d days ago, ", int(nowDay.Sub(atDay)/(24*time.Hour))) + at.Local().Format("15:04")
	default:
		return at.Local().Format("2006-01-02, 15:04")
	}
}

func renderTurnEndTimestampRow(at time.Time, width int, now time.Time) string {
	label := FormatPromptTimeLabel(at, now)
	if width > 0 && ansi.StringWidth(label) > width {
		label = truncateSingleLine(label, width)
	}
	styled := lipgloss.NewStyle().Foreground(lipgloss.Color(PromptTimeColor)).Render(label)
	pad := max(0, width-ansi.StringWidth(label))
	return strings.Repeat(" ", pad) + styled
}

func isTerminalTurnState(state transcript.State) bool {
	return state == transcript.StateSucceeded ||
		state == transcript.StateFailed ||
		state == transcript.StateCanceled ||
		state == transcript.StateIncomplete
}

func blockTurnID(block transcriptRenderBlock) transcript.TurnID {
	if block.Group != nil && len(block.Group.Items) > 0 {
		return block.Group.Items[len(block.Group.Items)-1].TurnID
	}
	if block.Item != nil {
		return block.Item.TurnID
	}
	return ""
}

func isTranscriptBlockVisible(block transcriptRenderBlock) bool {
	if block.Group != nil {
		return len(block.Group.Items) > 0
	}
	if block.Item == nil {
		return false
	}
	switch block.Item.Kind {
	case transcript.KindUserMessage, transcript.KindAssistantText, transcript.KindReasoning:
		return safeTranscriptText(block.Item.Text) != ""
	case transcript.KindToolInvocation:
		return block.Item.Tool != nil
	case transcript.KindNotice:
		return strings.TrimSpace(safeTranscriptText(block.Item.Text)) != ""
	case transcript.KindSubagentSetup:
		return block.Item.SubagentSetup != nil
	default:
		return false
	}
}

func localDayKey(at time.Time) time.Time {
	local := at.Local()
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
}

// promptTitleSegment builds the left-hand part of the prompt title:
// "Prompt" plus a grey parenthesised model spec. The segment is styled but
// not truncated; callers truncate against the available width.
func promptTitleSegment(item transcript.Item) string {
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(inputForeground)).Render("Prompt")
	var spec []string
	if item.AuthorName != "" && item.AuthorName != "local" {
		spec = append(spec, item.AuthorName)
	}
	if item.Model != "" {
		spec = append(spec, item.Model)
	}
	if item.Provider != "" {
		spec = append(spec, item.Provider)
	}
	if len(spec) == 0 {
		return title
	}
	return title + lipgloss.NewStyle().Foreground(lipgloss.Color(inputPlaceholder)).Render(" ("+strings.Join(spec, " · ")+")")
}

// renderPromptTitleRow renders "Prompt (model · provider)        date" with
// the timestamp right-aligned to width; the title wins when space is tight.
func renderPromptTitleRow(item transcript.Item, width int, now time.Time) string {
	left := promptTitleSegment(item)
	leftWidth := ansi.StringWidth(left)
	if item.StartedAt == nil {
		return truncateSingleLine(left, width)
	}
	label := FormatPromptTimeLabel(*item.StartedAt, now)
	dateWidth := ansi.StringWidth(label)
	if leftWidth+1+dateWidth <= width {
		dateStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(PromptTimeColor))
		return left + " " + dateStyle.Render(strings.Repeat(" ", width-leftWidth-1-dateWidth)+label)
	}
	return truncateSingleLine(left, width)
}

// renderCollapsedPromptRow renders the compact one-liner for a collapsed
// prompt: "Prompt: <grey preview…>  <dark grey date>" where the preview is
// whitespace-collapsed and truncated with an ellipsis.
func renderCollapsedPromptRow(item transcript.Item, highlighted bool, width int, now time.Time) string {
	prefix := ""
	prefixWidth := 0
	if highlighted {
		prefix = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(widgetColorRewindTarget)).Render("▶ REWIND TARGET") + " "
		prefixWidth = ansi.StringWidth(prefix)
	}
	preview := strings.Join(strings.Fields(safeTranscriptText(item.Text)), " ")
	label := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render("Prompt: ")
	labelWidth := ansi.StringWidth(label)
	avail := max(0, width-prefixWidth)
	dateLabel := ""
	dateWidth := 0
	if item.StartedAt != nil {
		dateLabel = FormatPromptTimeLabel(*item.StartedAt, now)
		dateWidth = ansi.StringWidth(dateLabel)
	}
	previewAvail := avail - labelWidth
	if dateLabel != "" {
		if avail < labelWidth+dateWidth+1 {
			dateLabel = ""
			dateWidth = 0
		} else {
			previewAvail = avail - labelWidth - 1 - dateWidth
		}
	}
	previewAvail = max(0, previewAvail)
	previewText := preview
	if previewAvail < ansi.StringWidth(preview) {
		previewText = ansi.Truncate(preview, previewAvail, "…")
	}
	body := label + lipgloss.NewStyle().Foreground(lipgloss.Color(inputPlaceholder)).Render(previewText)
	if dateLabel != "" {
		gap := avail - labelWidth - ansi.StringWidth(previewText) - dateWidth
		dateStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(PromptTimeColor))
		body += strings.Repeat(" ", max(0, gap)) + dateStyle.Render(dateLabel)
	}
	return truncateSingleLine(prefix+body, width)
}

func renderUserMessageBodyRows(item transcript.Item, width int, highlighted bool, now time.Time) ([]string, int) {
	// The prompt widget matches the standard block-widget gutter: a 1-column
	// edge cell plus a single space of breathing room before content, so text
	// starts at the same column as reasoning/tool/notice rows. The full-width
	// grey surface is preserved so the prompt still reads as a card.
	contentWidth := max(1, width-2)
	accentWidth := 1
	if width < 2 {
		accentWidth = 0
		contentWidth = max(1, width)
	}
	text := sealANSILines(ansi.Wrap(safeTranscriptText(item.Text), contentWidth, " "))
	textRows := strings.Split(text, "\n")
	rows := make([]string, 0, len(textRows)+4)
	if highlighted {
		banner := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(widgetColorRewindTarget)).Render("▶ REWIND TARGET")
		rows = append(rows, banner, "")
	}
	rows = append(rows, renderPromptTitleRow(item, contentWidth, now), "")
	rows = append(rows, textRows...)
	rows = append(rows, "")
	// The edge glyph occupies 1 cell (when present), so the grey surface fills
	// the remaining width-1 cells to keep every row full terminal width.
	surfaceWidth := max(1, width-accentWidth)
	for index := range rows {
		rows[index] = userMessageSurfaceBody(surfaceWidth, contentWidth, rows[index])
	}
	return rows, accentWidth
}

func userMessageSurfaceBody(surfaceWidth, contentWidth int, content string) string {
	content = ansi.Truncate(content, contentWidth, "")
	// Leading space matches the standard block-widget gutter (edge glyph +
	// space) and lives inside the grey surface so the card stays continuous.
	// Only emitted when there is an edge cell to offset (width >= 2).
	lead := " "
	leadWidth := 1
	if surfaceWidth <= 1 {
		lead = ""
		leadWidth = 0
	}
	var row strings.Builder
	styledContent := lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render(lead + content)
	row.WriteString(inputSurface(styledContent + strings.Repeat(" ", max(0, surfaceWidth-leadWidth-ansi.StringWidth(content)))))
	return row.String()
}

func renderTranscriptItem(item transcript.Item, expanded, collapsed bool, runner string) (string, bool) {
	return renderTranscriptItemWithBash(item, expanded, collapsed, runner, nil)
}

func renderTranscriptItemWithBash(item transcript.Item, expanded, collapsed bool, runner string, bashStatus *BashWidgetStatus) (string, bool) {
	return renderTranscriptItemWithContext(item, expanded, collapsed, runner, bashStatus, nil, "", false)
}

func renderTranscriptItemWithContext(item transcript.Item, expanded, collapsed bool, runner string, bashStatus *BashWidgetStatus, subagentInfo *SubagentWidgetInfo, sessionPause agent.PauseState, frozen bool) (string, bool) {
	switch item.Kind {
	case transcript.KindUserMessage:
		text := safeTranscriptText(item.Text)
		return text, text != ""
	case transcript.KindAssistantText:
		text := safeTranscriptText(item.Text)
		return text, text != ""
	case transcript.KindReasoning:
		text := safeTranscriptText(item.Text)
		if text == "" {
			return "", false
		}
		return text, true
	case transcript.KindToolInvocation:
		if item.Tool == nil {
			return "", false
		}
		if item.Tool.Name == "bash" {
			return renderCompactBashItem(item, runner, bashStatus, sessionPause, frozen), true
		}
		if isSubagentSpawnTool(item.Tool.Name) {
			summary := renderCompactSpawnSubagentItem(item, runner, subagentInfo, sessionPause, frozen)
			if expanded {
				lines := []string{summary, "Arguments:", safeTranscriptText(item.Tool.Arguments)}
				if item.Tool.Result != "" {
					lines = append(lines, "Result:", safeTranscriptText(item.Tool.Result))
				}
				if item.Tool.Error != "" {
					lines = append(lines, "Error:", safeTranscriptText(item.Tool.Error))
				}
				return strings.Join(lines, "\n"), true
			}
			return summary, true
		}
		summary := toolSummary(item, runner)
		if expanded {
			lines := []string{summary, "Arguments:", safeTranscriptText(item.Tool.Arguments)}
			if item.Tool.Result != "" {
				lines = append(lines, "Result:", safeTranscriptText(item.Tool.Result))
			}
			if item.Tool.Error != "" {
				lines = append(lines, "Error:", safeTranscriptText(item.Tool.Error))
			}
			return strings.Join(lines, "\n"), true
		}
		return summary, true
	case transcript.KindNotice:
		text := safeTranscriptText(item.Text)
		if strings.TrimSpace(text) == "" {
			return "", false
		}
		if item.Stateful {
			return renderStatefulNotice(text, item.State, runner), true
		}
		rendered := renderPlainNotice(text, item.State)
		if item.TargetItemID != "" {
			rendered += " " + lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Render("↗")
		}
		return rendered, true
	case transcript.KindSubagentSetup:
		if item.SubagentSetup == nil {
			return "", false
		}
		return renderSubagentSetupItem(item.SubagentSetup, collapsed), true
	default:
		return "", false
	}
}

func subagentSetupCacheKey(info *transcript.SubagentSetupInfo) string {
	if info == nil {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%t\x00%s",
		info.SessionID,
		info.ProfileName,
		info.ProfileDescription,
		info.TaskDescription,
		info.Prompt,
		info.ProviderKey,
		info.ProviderName,
		info.ModelID,
		info.ContextSize,
		strings.Join(info.AllowedTools, ","),
		strings.Join(info.Permissions, ","),
		info.Background,
		info.ExecutorID,
	)
}

func formatContextSize(tokens int) string {
	if tokens <= 0 {
		return ""
	}
	if tokens >= 1000000 && tokens%1000000 == 0 {
		return fmt.Sprintf("%dM", tokens/1000000)
	}
	if tokens >= 1000 && tokens%1000 == 0 {
		return fmt.Sprintf("%dk", tokens/1000)
	}
	if tokens >= 1000 {
		return fmt.Sprintf("%.1fk", float64(tokens)/1000.0)
	}
	return fmt.Sprintf("%d", tokens)
}

func renderSubagentSetupItem(info *transcript.SubagentSetupInfo, collapsed bool) string {
	if info == nil {
		return ""
	}
	headerStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#E2E8F0"))
	valueStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	indicator := renderStatusCircle(statusColorNeutral)

	if collapsed {
		preview := strings.Join(strings.Fields(safeTranscriptText(info.Prompt)), " ")
		if preview == "" {
			preview = strings.TrimSpace(safeTranscriptText(info.TaskDescription))
		}
		if preview == "" {
			preview = strings.TrimSpace(safeTranscriptText(info.ProfileName))
		}
		if preview == "" {
			return indicator + " " + headerStyle.Render("Subagent")
		}
		return indicator + " " + headerStyle.Render("Subagent") + " " + valueStyle.Render(preview)
	}
	lines, _ := renderExpandedSubagentSetupLines("", info, nil, 80)
	return strings.Join(lines, "\n")
}

func renderCompactBashItem(item transcript.Item, runner string, bashStatus *BashWidgetStatus, sessionPause agent.PauseState, frozen bool) string {
	intent := safeTranscriptText(item.Tool.Intent)
	if strings.TrimSpace(intent) == "" {
		intent = "Run bash command"
	}
	if bashStatus != nil {
		switch bashStatus.State {
		case "running":
			badge := ""
			if bashStatus.Background {
				badge = " [bg running]"
			}
			if frozen && bashStatus.Background {
				return renderBackgroundStartedIcon() + " " + intent + badge
			}
			effPause := bashStatus.PauseState
			if effPause == "" {
				effPause = sessionPause
			}
			return RenderPauseAwareSpinner(runner, effPause) + " " + intent + badge
		case "succeeded":
			return renderStatusCircle(statusColorSuccess) + " " + intent
		case "terminated":
			return renderStatusCircle(statusColorWarning) + " " + intent + " (terminated)"
		case "canceled":
			return renderStatusCircle(statusColorWarning) + " " + intent + " (canceled)"
		case "incomplete":
			return renderStatusCircle(statusColorFailure) + " " + intent + " (incomplete)"
		case "failed":
			suffix := ""
			if bashStatus.ExitCode != nil {
				suffix = fmt.Sprintf(" (exit %d)", *bashStatus.ExitCode)
			}
			return renderStatusCircle(statusColorFailure) + " " + intent + suffix
		}
	}
	if frozen && item.Tool.BashState == "running" {
		return renderBackgroundStartedIcon() + " " + intent + " [bg running]"
	}
	return toolSummary(item, runner)
}

func renderCompactSpawnSubagentItem(item transcript.Item, runner string, info *SubagentWidgetInfo, sessionPause agent.PauseState, frozen bool) string {
	intent := safeTranscriptText(item.Tool.Intent)
	if strings.TrimSpace(intent) == "" {
		intent = "Use tool subagent_spawn"
	}
	if info != nil {
		switch info.Status {
		case "running", "waiting_for_subagent":
			badge := ""
			if info.Background {
				badge = " [bg running]"
			}
			if frozen && info.Background {
				return renderBackgroundStartedIcon() + " " + intent + badge
			}
			effPause := info.PauseState
			if effPause == "" {
				effPause = sessionPause
			}
			return RenderPauseAwareSpinner(runner, effPause) + " " + intent + badge
		case "succeeded":
			return renderStatusCircle(statusColorSuccess) + " " + intent
		case "canceled":
			return renderStatusCircle(statusColorWarning) + " " + intent + " (canceled)"
		case "failed", "incomplete":
			return renderStatusCircle(statusColorFailure) + " " + intent + " (" + info.Status + ")"
		}
	}
	return toolSummary(item, runner)
}

func transcriptEdge(item transcript.Item, selected bool) (string, string) {
	return transcriptEdgeWithBash(item, selected, nil)
}

func transcriptEdgeWithBash(item transcript.Item, selected bool, bashStatus *BashWidgetStatus) (string, string) {
	color, hasBar := widgetBarColor(item.Kind, false)
	if selected {
		if color == "" {
			color = widgetColorAssistant
		}
		return color, "▌"
	}
	if !hasBar || color == "" {
		return "", ""
	}
	return color, "▎"
}

type plainNoticeSpec struct {
	edgeColor   string
	statusColor string
	ansiColor   string
}

func cleanNoticeText(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.Contains(trimmed, "\n") && hasSingleOuterBrackets(trimmed) {
		if inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1]); inner != "" {
			return inner
		}
	}
	return text
}

func hasSingleOuterBrackets(text string) bool {
	if len(text) < 2 || text[0] != '[' || text[len(text)-1] != ']' {
		return false
	}
	depth := 0
	for index := 0; index < len(text); index++ {
		switch text[index] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 && index != len(text)-1 {
				return false
			}
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func plainNoticeSpecFor(text string, state transcript.State) plainNoticeSpec {
	cleaned := strings.TrimSpace(cleanNoticeText(text))
	switch {
	case state == transcript.StateFailed || state == transcript.StateIncomplete:
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorFailure, ansiColor: "\x1b[31m"}
	case state == transcript.StateCanceled:
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorWarning, ansiColor: "\x1b[93m"}
	case strings.HasPrefix(cleaned, "Provider unavailable:"),
		strings.HasPrefix(cleaned, "Error:"),
		strings.HasPrefix(cleaned, "Turn failed"),
		strings.HasPrefix(cleaned, "Compaction failed"):
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorFailure, ansiColor: "\x1b[31m"}
	case strings.HasPrefix(cleaned, "Turn canceled"),
		strings.HasPrefix(cleaned, "Compaction canceled"):
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorWarning, ansiColor: "\x1b[93m"}
	case strings.HasPrefix(cleaned, "Auto-compaction skipped"),
		strings.HasPrefix(cleaned, "Warning:"):
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorWarning, ansiColor: "\x1b[93m"}
	case cleaned == "Conversation compacted":
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorSuccess, ansiColor: "\x1b[32m"}
	default:
		return plainNoticeSpec{edgeColor: widgetColorNotice, statusColor: statusColorNeutral, ansiColor: "\x1b[38;5;245m"}
	}
}

func renderPlainNotice(text string, state transcript.State) string {
	cleaned := cleanNoticeText(text)
	spec := plainNoticeSpecFor(text, state)
	return renderStatusCircle(spec.statusColor) + " " + spec.ansiColor + cleaned + "\x1b[0m"
}

func renderStatefulNotice(text string, state transcript.State, runner string) string {
	header, rest, hasRest := strings.Cut(text, "\n")
	switch state {
	case transcript.StateRunning:
		out := renderSpinnerPrefix(runner) + " " + header
		if hasRest {
			out += "\n" + rest
		}
		return out
	case transcript.StateSucceeded:
		out := renderStatusCircle(statusColorSuccess) + " " + header
		if hasRest {
			out += "\n" + rest
		}
		return out
	case transcript.StateCanceled:
		out := renderStatusCircle(statusColorWarning) + " " + header
		if hasRest {
			out += "\n" + rest
		}
		return out
	default:
		return renderStatusCircle(statusColorFailure) + " " + text
	}
}

func toolSummary(item transcript.Item, runner string) string {
	if summary, ok := renderRichToolSummary(item, runner); ok {
		return summary
	}
	intent := safeTranscriptText(item.Tool.Intent)
	if strings.TrimSpace(intent) == "" {
		name := safeTranscriptText(item.Tool.Name)
		if name == "" {
			intent = "Use tool"
		} else {
			intent = "Use tool " + name
		}
	}
	switch item.State {
	case transcript.StateRunning:
		return renderSpinnerPrefix(runner) + " " + intent
	case transcript.StateSucceeded:
		return renderStatusCircle(statusColorSuccess) + " " + intent
	case transcript.StateFailed:
		message := renderStatusCircle(statusColorFailure) + " " + intent
		if item.Tool.Error != "" {
			message += ": " + safeTranscriptText(item.Tool.Error)
		}
		return message
	case transcript.StateCanceled:
		return renderStatusCircle(statusColorWarning) + " " + intent + " (canceled)"
	case transcript.StateIncomplete:
		return renderStatusCircle(statusColorFailure) + " " + intent + " (incomplete)"
	default:
		return renderStatusCircle(statusColorNeutral) + " " + intent
	}
}

func safeTranscriptText(text string) string {
	text = ansi.Strip(text)
	var safe strings.Builder
	for _, character := range text {
		if unicode.IsControl(character) && character != '\n' {
			continue
		}
		safe.WriteRune(character)
	}
	return safe.String()
}

func sealANSILines(wrapped string) string {
	if !strings.Contains(wrapped, "\x1b[") || !strings.Contains(wrapped, "\n") {
		return wrapped
	}
	lines := strings.Split(wrapped, "\n")
	active := ""
	for index, line := range lines {
		lineStartActive := active
		active = advanceANSIState(active, line)
		if ansi.Strip(line) == "" {
			lines[index] = ""
			continue
		}
		if lineStartActive != "" && !strings.HasPrefix(line, "\x1b[0m") && !strings.HasPrefix(line, "\x1b[m") && !strings.HasPrefix(line, lineStartActive) {
			line = lineStartActive + line
		}
		if active != "" && !strings.HasSuffix(line, "\x1b[0m") && !strings.HasSuffix(line, "\x1b[m") {
			line += "\x1b[0m"
		}
		lines[index] = line
	}
	return strings.Join(lines, "\n")
}

func advanceANSIState(active, line string) string {
	for index := 0; index < len(line); {
		escapeIndex := strings.Index(line[index:], "\x1b[")
		if escapeIndex < 0 {
			break
		}
		start := index + escapeIndex
		end := start + 2
		for end < len(line) && ((line[end] >= '0' && line[end] <= '9') || line[end] == ';') {
			end++
		}
		if end < len(line) && line[end] == 'm' {
			seq := line[start : end+1]
			if seq == "\x1b[0m" || seq == "\x1b[m" {
				active = ""
			} else {
				active += seq
			}
			index = end + 1
			continue
		}
		index = start + 2
	}
	return active
}
