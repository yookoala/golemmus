package hub

// This file implements the instruction queue owned by a Runtime: an ordered,
// persisted list of user instructions with the lifecycle from decision 012
// (docs/decisions/012-queue-state-machine.md) and modelled in
// docs/specs/QueueStateMachine.tla. The queue sits outside the conversation
// timeline: queued items are never checkpoints and only enter history when
// sent as an instruction.
//
// Concurrency: the queue is guarded by its own mutex so mutations stay
// lock-free with respect to the projector and journal. Mutation methods take
// the lock, apply the transition, release it, and only then fire the
// registered notifier with a value snapshot — the notifier runs outside
// queueMu so its callback (hub: broadcast + session save) can call back into
// the queue (EncodeQueueState re-locks queueMu) without self-deadlock.

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/wire"
)

// MaxAutoAttempts is the auto-advance cap: an item may be auto-sent at most
// twice; the third attempt parks it in pending_user for a human decision
// (decision 012 "Auto-advance cap", QueueStateMachine.tla ActionPark).
const MaxAutoAttempts = 2

// Queue is the instruction queue: ordered items with a lifecycle state, a
// session-level pause flag (default paused, decision 012), and per-item
// auto-attempt counters. Mutations are serialised on mu.
type Queue struct {
	mu       sync.Mutex
	items    []QueueItem
	paused   bool
	nextID   int
	version  uint64
	notifier func(wire.QueueUpdateResult)

	// lastUpdate caches the most recent notification payload so RPC handlers
	// can return the state their mutation produced without recomputing it
	// outside the lock.
	lastUpdate wire.QueueUpdateResult
}

// NewQueue builds an empty queue. Per decision 012 the pause flag defaults to
// paused so a hub restart never silently unpauses a queue.
func NewQueue() *Queue {
	return &Queue{paused: true}
}

// Version returns a monotonic counter incremented on every queue mutation.
func (q *Queue) Version() uint64 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.version
}

// QueueItem is one queued instruction with its lifecycle state.
type QueueItem struct {
	ID         string         `json:"id"`
	Text       string         `json:"text"`
	State      wire.ItemState `json:"state"`
	AutoCount  int            `json:"auto_count"`
	AuthorID   string         `json:"author_id,omitempty"`
	AuthorName string         `json:"author_name,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`

	// DoingSince is set when the item entered Doing and cleared when it
	// leaves, so the TUI can show elapsed doing time (decision 012 known gap).
	DoingSince time.Time `json:"doing_since,omitempty"`

	// SentMessageID/SentTurnID bind the instruction to the history entry and
	// turn it was sent with, so rewind can demote/revert it (decision 012
	// "Rewind undo").
	SentMessageID string `json:"sent_message_id,omitempty"`
	SentTurnID    string `json:"sent_turn_id,omitempty"`
}

// view snapshots an item into its wire DTO.
func (item *QueueItem) view() wire.QueueItemView {
	return wire.QueueItemView{
		ID:         item.ID,
		Text:       item.Text,
		State:      item.State,
		AutoCount:  item.AutoCount,
		AuthorID:   item.AuthorID,
		AuthorName: item.AuthorName,
		CreatedAt:  item.CreatedAt,
		UpdatedAt:  item.UpdatedAt,
		DoingSince: item.DoingSince,
	}
}

// List returns a copy of every item in queue order (discarded items included,
// in place, in discard order).
func (q *Queue) List() []wire.QueueItemView {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.viewsLocked()
}

func (q *Queue) viewsLocked() []wire.QueueItemView {
	views := make([]wire.QueueItemView, 0, len(q.items))
	for i := range q.items {
		views = append(views, q.items[i].view())
	}
	return views
}

// Paused reports the session-level auto-advance pause flag.
func (q *Queue) Paused() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.paused
}

// Add appends a new todo item and returns its id. Empty text is rejected.
func (q *Queue) Add(text string) (string, error) {
	return q.AddWithAuthor(text, "", "")
}

// AddWithAuthor appends a new todo item with optional author attribution.
func (q *Queue) AddWithAuthor(text, authorID, authorName string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("queue add: instruction text cannot be empty")
	}
	q.mu.Lock()
	now := time.Now()
	item := QueueItem{
		ID:         fmt.Sprintf("q-%d", q.nextID),
		Text:       text,
		State:      wire.ItemStateTodo,
		AuthorID:   authorID,
		AuthorName: authorName,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	q.nextID++
	q.items = append(q.items, item)
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return item.ID, nil
}

// Edit rewrites the text of a non-terminal item. Done and discarded items
// are immutable; doing and pending_user items stay editable so the user can
// refine a live instruction.
func (q *Queue) Edit(id, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("queue edit: instruction text cannot be empty")
	}
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q not found", id)
	}
	item := &q.items[idx]
	switch item.State {
	case wire.ItemStateDone, wire.ItemStateDiscarded:
		q.mu.Unlock()
		return fmt.Errorf("queue edit: item %q is %s and can no longer be edited", id, item.State)
	}
	item.Text = text
	item.UpdatedAt = time.Now()
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return nil
}

// Remove discards an item (the terminal sink; decision 012: only /queue writes
// Discarded). Discarding is always allowed, including from Doing — the
// documented "discard and stop is not expressible" gap leaves the hook to
// auto-advance to the next todo afterwards.
func (q *Queue) Remove(id string) error {
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q not found", id)
	}
	item := &q.items[idx]
	item.State = wire.ItemStateDiscarded
	item.DoingSince = time.Time{}
	item.UpdatedAt = time.Now()
	q.version++
	// Discarding a doing item leaves no doing item: intentional per the TLA
	// spec (doingItem stays stale; the next hook boundary repairs it).
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return nil
}

// Reorder moves the item with the given ID to index To over the full item
// list. Out-of-range targets clamp to the queue; the move semantics are the
// standard list move (removing first, then inserting).
func (q *Queue) Reorder(id string, to int) error {
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q not found", id)
	}
	if to < 0 {
		to = 0
	}
	if to > len(q.items)-1 {
		to = len(q.items) - 1
	}
	// Remove the item first, then reinsert at the target index. A non-crossing
	// move lands the item at index To itself; a crossing move lands at To-1
	// because removal shifts the items after it left by one (standard list
	// move semantics).
	item := q.items[idx]
	rest := append([]QueueItem(nil), q.items[:idx]...)
	rest = append(rest, q.items[idx+1:]...)
	moved := append([]QueueItem(nil), rest[:to]...)
	moved = append(moved, item)
	moved = append(moved, rest[to:]...)
	now := time.Now()
	for i := range moved {
		if moved[i].ID != q.items[i].ID {
			moved[i].UpdatedAt = now
		}
	}
	q.items = moved
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return nil
}

// SetPaused toggles the session-level auto-advance pause flag and reports its
// previous value. Pause suppresses only auto-advance; item states are
// untouched (decision 012).
func (q *Queue) SetPaused(paused bool) bool {
	q.mu.Lock()
	wasPaused := q.paused
	q.paused = paused
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return wasPaused
}

// MarkSending claims the item with the given ID for a manual send (the
// /queue Send button). It returns a copy of the claimed item; the item must
// be todo and no other item may already be doing (QueueStateMachine.tla
// SendOK).
func (q *Queue) MarkSending(id string, messageID, turnID string) (QueueItem, error) {
	q.mu.Lock()
	if doingIdx := q.doingIndexLocked(); doingIdx >= 0 {
		doingID := q.items[doingIdx].ID
		q.mu.Unlock()
		return QueueItem{}, fmt.Errorf("queue send: item %q is already doing", doingID)
	}
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return QueueItem{}, fmt.Errorf("queue item %q not found", id)
	}
	if q.items[idx].State != wire.ItemStateTodo {
		state := q.items[idx].State
		q.mu.Unlock()
		return QueueItem{}, fmt.Errorf("queue item %q is %s and cannot be sent", id, state)
	}
	q.claimLocked(idx, messageID, turnID)
	// TLA ActionSend resets the counter on any send; only auto-advance
	// bumps it (via MarkSendingAuto). Manual sends restart the budget.
	q.items[idx].AutoCount = 0
	q.version++
	claimed := q.items[idx]
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return claimed, nil
}

// MarkSendingAuto claims the earliest todo item for auto-advance, enforcing
// the one-doing invariant (SendOK), the pause flag, and the auto-advance cap:
// with AutoCount at MaxAutoAttempts the item parks in pending_user instead of
// being sent (QueueStateMachine.tla ActionPark). It returns a copy of the
// claimed item.
func (q *Queue) MarkSendingAuto(messageID, turnID string) (QueueItem, error) {
	q.mu.Lock()
	if doingIdx := q.doingIndexLocked(); doingIdx >= 0 {
		doingID := q.items[doingIdx].ID
		q.mu.Unlock()
		return QueueItem{}, fmt.Errorf("queue auto-advance: item %q is already doing", doingID)
	}
	for i := range q.items {
		item := &q.items[i]
		if item.State != wire.ItemStateTodo {
			continue
		}
		if q.paused {
			q.mu.Unlock()
			return QueueItem{}, fmt.Errorf("queue is paused")
		}
		if item.AutoCount >= MaxAutoAttempts {
			itemID := item.ID
			item.State = wire.ItemStatePendingUser
			item.DoingSince = time.Time{}
			item.UpdatedAt = time.Now()
			q.version++
			result := q.snapshotLocked()
			q.lastUpdate = result
			q.mu.Unlock()
			q.notify(result)
			return QueueItem{}, fmt.Errorf("queue item %q exhausted %d auto attempts and needs a human decision", itemID, MaxAutoAttempts)
		}
		// Auto-advance claim: bump the counter AFTER claimLocked so the
		// in-flight attempt is counted (attempt 1 sets AutoCount to 1).
		q.claimLocked(i, messageID, turnID)
		q.items[i].AutoCount++
		q.version++
		claimed := q.items[i]
		result := q.snapshotLocked()
		q.lastUpdate = result
		q.mu.Unlock()
		q.notify(result)
		return claimed, nil
	}
	q.mu.Unlock()
	return QueueItem{}, fmt.Errorf("queue has no todo item to auto-advance")
}

// claimLocked transitions item i to Doing. Callers must hold q.mu and have
// already enforced the SendOK precondition (doingIndexLocked() < 0).
func (q *Queue) claimLocked(i int, messageID, turnID string) {
	item := &q.items[i]
	item.State = wire.ItemStateDoing
	item.DoingSince = time.Now()
	item.UpdatedAt = time.Now()
	item.SentMessageID = messageID
	item.SentTurnID = turnID
}

func (q *Queue) doingIndexLocked() int {
	for i := range q.items {
		if q.items[i].State == wire.ItemStateDoing {
			return i
		}
	}
	return -1
}

func (q *Queue) indexLocked(id string) int {
	for i := range q.items {
		if q.items[i].ID == id {
			return i
		}
	}
	return -1
}

// MarkPendingUser records the branch-out outcome "needs user input": the item
// leaves Doing. Per QueueStateMachine.tla ActionBranchOutPendingUser the
// auto-attempt counter is unchanged (a false promotion self-corrects: the
// reply flips the item to Doing and the next branch-out reports
// PendingUser again).
func (q *Queue) MarkPendingUser(id string) error {
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q not found", id)
	}
	item := &q.items[idx]
	if item.State != wire.ItemStateDoing {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q is %s and is not doing", id, item.State)
	}
	item.State = wire.ItemStatePendingUser
	item.DoingSince = time.Time{}
	item.UpdatedAt = time.Now()
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return nil
}

// MarkDone reports the branch-out outcome: a Doing item explicitly completed
// by the LLM via the queue_status tool.
func (q *Queue) MarkDone(id string) error {
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q not found", id)
	}
	item := &q.items[idx]
	if item.State != wire.ItemStateDoing {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q is %s and is not doing", id, item.State)
	}
	item.State = wire.ItemStateDone
	item.DoingSince = time.Time{}
	item.UpdatedAt = time.Now()
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return nil
}

// DemoteDoingToTodo returns the Doing item to todo, resetting its auto-attempt
// counter (QueueStateMachine.tla ActionCancelDemote / ActionRewindDemote).
// When messageID is non-empty the item must have been sent with that message
// ID. It reports whether an item was demoted; a no-op when nothing is Doing
// or the message ID matches no bound send.
func (q *Queue) DemoteDoingToTodo(messageID string) bool {
	return q.demoteDoingToTodo(messageID, true)
}

// DemoteDoingToTodoOnError returns the Doing item to todo after a send or turn
// error without resetting its auto-attempt counter, so repeated failures hit
// MaxAutoAttempts and park in pending_user (decision 012 "Auto-advance cap").
func (q *Queue) DemoteDoingToTodoOnError(messageID string) bool {
	return q.demoteDoingToTodo(messageID, false)
}

func (q *Queue) demoteDoingToTodo(messageID string, resetAutoCount bool) bool {
	q.mu.Lock()
	idx := q.doingIndexLocked()
	if idx < 0 {
		q.mu.Unlock()
		return false
	}
	if messageID != "" && q.items[idx].SentMessageID != messageID {
		q.mu.Unlock()
		return false
	}
	q.demoteLocked(idx, resetAutoCount)
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return true
}

// DemoteDoingItem demotes the doing item with the given id to todo, resetting
// its auto-attempt counter (the same ActionCancelDemote/ActionRewindDemote
// transition as DemoteDoingToTodo). It exists so callers that resolved the
// doing item by its turn binding — DoingItemBySentTurnID, used by the hook's
// cancel-demotion — demote exactly that item without depending on the
// message-id binding convention. A no-op when the item is not doing or no
// longer exists.
func (q *Queue) DemoteDoingItem(id string) bool {
	return q.demoteDoingItem(id, true)
}

// DemoteDoingItemOnError demotes the doing item with the given id to todo
// after a failed turn while preserving its AutoCount so the auto-advance cap
// can park repeatedly failing items in pending_user.
func (q *Queue) DemoteDoingItemOnError(id string) bool {
	return q.demoteDoingItem(id, false)
}

func (q *Queue) demoteDoingItem(id string, resetAutoCount bool) bool {
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 || q.items[idx].State != wire.ItemStateDoing {
		q.mu.Unlock()
		return false
	}
	q.demoteLocked(idx, resetAutoCount)
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return true
}

// demoteLocked returns item i to todo with its send binding cleared and its
// auto-attempt counter optionally reset. Callers hold q.mu.
func (q *Queue) demoteLocked(i int, resetAutoCount bool) {
	item := &q.items[i]
	item.State = wire.ItemStateTodo
	if resetAutoCount {
		item.AutoCount = 0
	}
	item.DoingSince = time.Time{}
	item.SentMessageID = ""
	item.SentTurnID = ""
	item.UpdatedAt = time.Now()
}

// ResetPendingUserOnReply implements the reply reset (decision 012 rule 2):
// when a user message is submitted while nothing is doing and an item is
// pending_user, the earliest such item returns to doing bound to that
// message. It returns the flipped item's copy, or a zero value when no
// pending_user item was awaiting a reply. A doing item is never flipped into
// a second doing (one-Doing invariant).
func (q *Queue) ResetPendingUserOnReply(messageID, turnID string) (QueueItem, bool) {
	q.mu.Lock()
	if q.doingIndexLocked() >= 0 {
		q.mu.Unlock()
		return QueueItem{}, false
	}
	for i := range q.items {
		if q.items[i].State != wire.ItemStatePendingUser {
			continue
		}
		q.claimLocked(i, messageID, turnID)
		q.version++
		flipped := q.items[i]
		result := q.snapshotLocked()
		q.lastUpdate = result
		q.mu.Unlock()
		q.notify(result)
		return flipped, true
	}
	q.mu.Unlock()
	return QueueItem{}, false
}

// RewindUndo applies the rewind rules (decision 012 rule 3, QueueStateMachine
// .tla ActionRewindDemote/ActionRewindRevertDone) for a single rewound turn id.
func (q *Queue) RewindUndo(rewoundTurnID string) bool {
	if rewoundTurnID == "" {
		return false
	}
	return q.RewindUndoTurns([]string{rewoundTurnID})
}

// RewindUndoTurns applies the rewind rules (decision 012 rule 3) across every
// turn id undone by a rewind: any Doing item bound to an undone turn is demoted
// to todo (with AutoCount reset), and any Done item bound to an undone turn
// reverts to todo. Called from rewind_execute with all prompt turns in
// entries[targetIdx:prevPosition].
func (q *Queue) RewindUndoTurns(rewoundTurnIDs []string) bool {
	turnSet := make(map[string]struct{}, len(rewoundTurnIDs))
	for _, id := range rewoundTurnIDs {
		if id != "" {
			turnSet[id] = struct{}{}
		}
	}
	if len(turnSet) == 0 {
		return false
	}
	q.mu.Lock()
	changed := false
	now := time.Now()
	for i := range q.items {
		item := &q.items[i]
		if _, ok := turnSet[item.SentTurnID]; !ok {
			continue
		}
		if item.State == wire.ItemStateDone || item.State == wire.ItemStateDoing {
			wasDoing := item.State == wire.ItemStateDoing
			item.State = wire.ItemStateTodo
			if wasDoing {
				item.AutoCount = 0
			}
			item.DoingSince = time.Time{}
			item.SentMessageID = ""
			item.SentTurnID = ""
			item.UpdatedAt = now
			changed = true
		}
	}
	if changed {
		q.version++
	}
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	if changed {
		q.notify(result)
	}
	return changed
}

// HasTodo reports whether a todo item exists.
func (q *Queue) HasTodo() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].State == wire.ItemStateTodo {
			return true
		}
	}
	return false
}

// DoingItem returns a copy of the one doing item, if any. The one-Doing
// invariant guarantees at most one, so the hook can branch out on it without
// reaching into the queue's internals.
func (q *Queue) DoingItem() (QueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	idx := q.doingIndexLocked()
	if idx < 0 {
		return QueueItem{}, false
	}
	return q.items[idx], true
}

// DoingItemBySentTurnID returns a copy of the doing item whose send is bound
// to the given turn id, if any. The hook's cancel-demotion and the hub's
// busy-state offer both key on this binding so a stale turn frame (a cancel
// for a turn that sent no queue item) never touches a newer doing item.
func (q *Queue) DoingItemBySentTurnID(turnID string) (QueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	idx := q.doingIndexLocked()
	if idx < 0 {
		return QueueItem{}, false
	}
	if q.items[idx].SentTurnID != turnID {
		return QueueItem{}, false
	}
	return q.items[idx], true
}

// FirstTodo returns a copy of the earliest todo item, or false when the queue
// has no todo. The auto-advance eligibility pre-check (auto-attempt cap,
// pause flag) uses it so the hook can emit the right notice without mutating
// the queue.
func (q *Queue) FirstTodo() (QueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].State == wire.ItemStateTodo {
			return q.items[i], true
		}
	}
	return QueueItem{}, false
}

// FirstPendingUser returns a copy of the earliest pending_user item, or false
// when the queue has none. The hook's reply reset keys on it.
func (q *Queue) FirstPendingUser() (QueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].State == wire.ItemStatePendingUser {
			return q.items[i], true
		}
	}
	return QueueItem{}, false
}

// ExhaustedTodo returns a copy of the earliest todo item that has exhausted
// its auto-attempt budget (QueueStateMachine.tla ActionPark precondition), or
// false when none does.
func (q *Queue) ExhaustedTodo() (QueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].State == wire.ItemStateTodo && q.items[i].AutoCount >= MaxAutoAttempts {
			return q.items[i], true
		}
	}
	return QueueItem{}, false
}

// ParkTodo parks the todo item with the given ID in pending_user without
// sending it (QueueStateMachine.tla ActionPark): it failed repeatedly under
// auto-advance and needs a human decision. The counter is left as is.
func (q *Queue) ParkTodo(id string) error {
	q.mu.Lock()
	idx := q.indexLocked(id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q not found", id)
	}
	item := &q.items[idx]
	if item.State != wire.ItemStateTodo {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q is %s and cannot be parked", id, item.State)
	}
	if item.AutoCount < MaxAutoAttempts {
		q.mu.Unlock()
		return fmt.Errorf("queue item %q has not exhausted its auto attempts", id)
	}
	item.State = wire.ItemStatePendingUser
	item.DoingSince = time.Time{}
	item.UpdatedAt = time.Now()
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	q.notify(result)
	return nil
}

// HasDoing reports whether an item is currently doing.
func (q *Queue) HasDoing() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.doingIndexLocked() >= 0
}

// HasLiveItems reports whether the queue contains at least one non-discarded
// item. Used during session close cleanup so a session holding queued work is
// not treated as empty and deleted.
func (q *Queue) HasLiveItems() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].State != wire.ItemStateDiscarded {
			return true
		}
	}
	return false
}

// RestoreFrom replaces this queue's items, pause flag, and ID sequence in
// place under q.mu from other, preserving the Queue pointer so existing
// collaborators (such as the runtime's turn-end hook) stay attached without
// races. It returns the resulting snapshot for the caller to broadcast once
// restore installation finishes.
func (q *Queue) RestoreFrom(other *Queue) wire.QueueUpdateResult {
	var items []QueueItem
	paused := true
	nextID := 0
	if other != nil {
		other.mu.Lock()
		paused = other.paused
		nextID = other.nextID
		if len(other.items) > 0 {
			items = make([]QueueItem, len(other.items))
			copy(items, other.items)
		}
		other.mu.Unlock()
	}
	q.mu.Lock()
	q.items = items
	q.paused = paused
	q.nextID = nextID
	q.version++
	result := q.snapshotLocked()
	q.lastUpdate = result
	q.mu.Unlock()
	return result
}

// queueDataHasLiveItems reports whether a persisted queue JSON payload
// contains at least one non-discarded item.
func queueDataHasLiveItems(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var persisted queuePersisted
	if err := json.Unmarshal(data, &persisted); err != nil {
		return false
	}
	for _, item := range persisted.Items {
		if wire.ItemState(item.State) != wire.ItemStateDiscarded {
			return true
		}
	}
	return false
}

// SetNotifier registers the callback fired after every mutation with a value
// snapshot of the queue (used by the hub to broadcast queue_update). The
// callback runs after queueMu is released, so it may call back into Queue
// methods (e.g. the hub's persistence path encodes the queue for the session
// save) without deadlocking.
func (q *Queue) SetNotifier(notify func(wire.QueueUpdateResult)) {
	q.mu.Lock()
	q.notifier = notify
	q.mu.Unlock()
}

// notify invokes the registered notifier, if any. Called with q.mu released.
func (q *Queue) notify(result wire.QueueUpdateResult) {
	q.mu.Lock()
	notifier := q.notifier
	q.mu.Unlock()
	if notifier == nil {
		return
	}
	notifier(result)
}

// snapshotLocked builds the value snapshot mutations notify with and cache as
// the latest state. Callers hold q.mu.
func (q *Queue) snapshotLocked() wire.QueueUpdateResult {
	return wire.QueueUpdateResult{Paused: q.paused, Items: q.viewsLocked()}
}

// LastUpdate returns the state produced by the most recent mutation (or the
// initial state when nothing has changed yet).
func (q *Queue) LastUpdate() wire.QueueUpdateResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lastUpdate.Items == nil {
		q.lastUpdate = wire.QueueUpdateResult{Paused: q.paused, Items: q.viewsLocked()}
	}
	return q.lastUpdate
}

// --- Persistence -----------------------------------------------------------

// queuePersisted is the compact on-disk encoding of the queue (stored as the
// ConversationSession.Queue column next to the timeline checkpoints).
type queuePersisted struct {
	Paused bool    `json:"paused"`
	NextID int     `json:"next_id"`
	Items  []itemP `json:"items"`
}

type itemP struct {
	ID          string `json:"id"`
	Text        string `json:"text"`
	State       string `json:"state"`
	AutoCount   int    `json:"auto_count"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	DoingSince  string `json:"doing_since,omitempty"`
	SentMessage string `json:"sent_message_id,omitempty"`
	SentTurn    string `json:"sent_turn_id,omitempty"`
}

// EncodeQueueState serialises the queue for persistence (pause flag included,
// so a hub restart cannot silently unpause a paused queue — decision 012).
func (q *Queue) EncodeQueueState() ([]byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	data := queuePersisted{Paused: q.paused, NextID: q.nextID}
	for i := range q.items {
		item := &q.items[i]
		data.Items = append(data.Items, itemP{
			ID:          item.ID,
			Text:        item.Text,
			State:       string(item.State),
			AutoCount:   item.AutoCount,
			CreatedAt:   formatTimeRFC(item.CreatedAt),
			UpdatedAt:   formatTimeRFC(item.UpdatedAt),
			DoingSince:  formatTimeRFC(item.DoingSince),
			SentMessage: item.SentMessageID,
			SentTurn:    item.SentTurnID,
		})
	}
	return json.Marshal(data)
}

func formatTimeRFC(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

func parseTimeRFC(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// DecodeQueueState rebuilds a queue from its persisted encoding. A nil or
// empty payload yields a fresh empty (paused) queue. Corrupt timestamps fall
// back to zero values rather than failing the restore. A payload that violates
// the one-Doing invariant (several stale Doing items, e.g. written before
// claimLocked's repair landed) is repaired at decode: the first Doing item
// stays doing, every other one is demoted to todo.
func DecodeQueueState(data []byte) (*Queue, error) {
	if len(data) == 0 {
		return NewQueue(), nil
	}
	var persisted queuePersisted
	if err := json.Unmarshal(data, &persisted); err != nil {
		return nil, fmt.Errorf("decode queue state: %w", err)
	}
	q := &Queue{paused: persisted.Paused, nextID: persisted.NextID}
	sawDoing := false
	for _, p := range persisted.Items {
		state := wire.ItemState(p.State)
		switch state {
		case wire.ItemStateTodo, wire.ItemStateDoing, wire.ItemStatePendingUser, wire.ItemStateDone, wire.ItemStateDiscarded:
		default:
			return nil, fmt.Errorf("decode queue state: unknown item state %q", p.State)
		}
		if state == wire.ItemStateDoing {
			if sawDoing {
				// Stale extra doing item: demote to todo (claim semantics)
				// instead of restoring a broken invariant.
				q.items = append(q.items, QueueItem{
					ID:            p.ID,
					Text:          p.Text,
					State:         wire.ItemStateTodo,
					AutoCount:     p.AutoCount,
					CreatedAt:     parseTimeRFC(p.CreatedAt),
					UpdatedAt:     parseTimeRFC(p.UpdatedAt),
					DoingSince:    time.Time{},
					SentMessageID: p.SentMessage,
					SentTurnID:    p.SentTurn,
				})
				continue
			}
			sawDoing = true
		}
		q.items = append(q.items, QueueItem{
			ID:            p.ID,
			Text:          p.Text,
			State:         state,
			AutoCount:     p.AutoCount,
			CreatedAt:     parseTimeRFC(p.CreatedAt),
			UpdatedAt:     parseTimeRFC(p.UpdatedAt),
			DoingSince:    parseTimeRFC(p.DoingSince),
			SentMessageID: p.SentMessage,
			SentTurnID:    p.SentTurn,
		})
	}
	return q, nil
}
