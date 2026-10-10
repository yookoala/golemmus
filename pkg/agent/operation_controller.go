package agent

import (
	"context"
	"errors"
	"sync"
)

// ErrOperationStopped reports that an operation could not be acquired because
// the agent has been asked to stop permanently.
var ErrOperationStopped = errors.New("agent operation is stopped")

// pendingModelSwitch is one model-install request the controller holds until an
// operation boundary can apply it.
type pendingModelSwitch struct {
	RequestID string
	Model     ModelInfo
}

// modelSwitchDisposition reports what the controller did with one model-install
// request. The agent emits the matching command event outside the controller
// lock, because publication is never allowed to run under it.
type modelSwitchDisposition int

const (
	// modelSwitchStopped means the install was refused because a permanent
	// stop has been requested.
	modelSwitchStopped modelSwitchDisposition = iota
	// modelSwitchQueued means the install is held as the newest pending
	// install behind an active operation; an install that was already held is
	// reported as superseded.
	modelSwitchQueued
	// modelSwitchStarted means the controller took the operation boundary for
	// the install and returned the handle that owns it.
	modelSwitchStarted
)

// OperationController is the single owner of one agent's operation exclusivity:
// the active-operation slot, the pending model-install slot, the
// model-selection barrier, and cancellation of the active operation. It is
// per-agent scheduling: there is no queue of agents, no time sharing, and no
// state shared between agents.
//
// The controller enforces these rules:
//
//   - At most one mutating operation is active for one agent at a time.
//   - acquire waits for the active operation, then the selection barrier, then
//     any pending model install before taking the slot; tryAcquire reports busy
//     under the same conditions.
//   - Model-install work runs through the injected executor, and event
//     publication runs in the agent, so no provider/database call or event
//     happens while the controller lock is held.
//   - A handle completes only the operation slot it acquired. A release of an
//     older handle never closes a newer operation's completion signal.
//   - A canceled wait returns an error and strands nothing: the barrier, the
//     pending install, and the active slot are all left as they were.
type OperationController struct {
	// root is the context every operation handle's owned context derives from.
	root context.Context

	// applySwitch installs one pending model switch. It is the agent's
	// provider/model work; the controller never calls it under its lock.
	applySwitch func(*pendingModelSwitch)

	mu sync.Mutex

	// stopped is closed once a permanent stop has been requested. It is the
	// stop-requested signal; awaitIdle is the cleanup-complete signal.
	stopped  chan struct{}
	stopOnce sync.Once

	// generation numbers each operation slot. A handle carries the generation
	// it acquired, which is what makes its completion single-use.
	generation uint64
	active     bool
	done       chan struct{}

	// activeCancel cancels the context owned by the active operation handle.
	// It is the only cancellation path into running work.
	activeCancel context.CancelFunc

	// pendingSwitch is the newest model-install request waiting for a boundary.
	pendingSwitch *pendingModelSwitch

	// selections is the set of in-flight model-selection reservations, keyed by
	// the token reserveSelection returned. selectionsResolved is closed when the
	// set becomes empty. Only this file mutates either value.
	selections         map[uint64]struct{}
	selectionsResolved chan struct{}
	nextSelectionToken uint64

	// idleWaiters are woken when cleanup completes: no active operation, no
	// pending install, and no in-flight selection.
	idleWaiters []chan struct{}
}

// newOperationController builds the scheduling owner for one agent. root is the
// context operation handles derive from, and applySwitch is the executor that
// installs a pending model switch outside the controller lock.
func newOperationController(root context.Context, applySwitch func(*pendingModelSwitch)) *OperationController {
	// invariant: NewAgent always supplies the agent's resolved root context and a
	// real executor; the root fallback only covers a controller built directly by
	// a test.
	if root == nil {
		root = context.Background()
	}
	return &OperationController{
		root:        root,
		applySwitch: applySwitch,
		stopped:     make(chan struct{}),
		selections:  make(map[uint64]struct{}),
	}
}

// isShuttingDown reports that a permanent stop has been requested. It says
// nothing about cleanup: use awaitIdle for that.
func (c *OperationController) isShuttingDown() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stoppedLocked()
}

func (c *OperationController) stoppedLocked() bool {
	select {
	case <-c.stopped:
		return true
	default:
		return false
	}
}

// requestStop asks the agent to stop permanently. It is idempotent, cancels the
// context of exactly the operation that is active at that moment, and makes
// every later acquire fail. It does not wait for cleanup.
func (c *OperationController) requestStop() {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		close(c.stopped)
		cancel := c.activeCancel
		c.notifyIdleLocked()
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
}

// awaitIdle blocks until cleanup is complete: no active operation, no pending
// model install, and no reachable model-selection reservation. It is the internal
// join path that separates cleanup-complete from a stop request, and it is driven
// by the controller's own state rather than by a consumer draining events or
// commands.
//
// It joins only what holds the operation boundary. Discovery workers started by
// startModelDiscovery hold no boundary and are not joined here; joining the
// request, command, and discovery workers is child 014's dispatcher territory.
func (c *OperationController) awaitIdle() {
	c.mu.Lock()
	if c.idleLocked() {
		c.mu.Unlock()
		return
	}
	waiter := make(chan struct{})
	c.idleWaiters = append(c.idleWaiters, waiter)
	c.mu.Unlock()
	<-waiter
}

// idleLocked reports cleanup-complete. A selection reservation only blocks
// cleanup while the agent can still start the operation that would apply it:
// once a permanent stop has been requested no acquire can succeed, so a
// reservation left in the command intake can no longer strand anything and must
// not keep the join path waiting.
func (c *OperationController) idleLocked() bool {
	if c.active || c.pendingSwitch != nil {
		return false
	}
	return c.stoppedLocked() || len(c.selections) == 0
}

// notifyIdleLocked wakes every joiner once cleanup has completed.
func (c *OperationController) notifyIdleLocked() {
	if !c.idleLocked() {
		return
	}
	for _, waiter := range c.idleWaiters {
		close(waiter)
	}
	c.idleWaiters = nil
}

// acquire waits for the operation boundary and returns the handle that owns it.
// It blocks: it waits out the active operation, then the selection barrier, then
// any pending model install, applying each pending install through the executor
// outside the controller lock. It returns ErrOperationStopped when the agent is
// stopping, or ctx's error when the wait is canceled; a canceled wait leaves the
// controller exactly as it was.
func (c *OperationController) acquire(ctx context.Context) (*OperationHandle, error) {
	// invariant: callers pass a live context; nil falls back to the controller's
	// root rather than inventing an uncancellable operation.
	if ctx == nil {
		ctx = c.root
	}
	for {
		c.mu.Lock()
		if c.stoppedLocked() {
			c.mu.Unlock()
			return nil, ErrOperationStopped
		}
		if c.active {
			done := c.done
			c.mu.Unlock()
			// invariant: active is true only while done is non-nil, so this arm is
			// a broken controller, not a stop. It is reported as stopped because a
			// corrupt slot can no longer hand the boundary to anyone.
			if done == nil {
				return nil, ErrOperationStopped
			}
			select {
			case <-done:
				continue
			case <-c.stopped:
				return nil, ErrOperationStopped
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if len(c.selections) != 0 {
			resolved := c.selectionsResolved
			c.mu.Unlock()
			select {
			case <-resolved:
				continue
			case <-c.stopped:
				return nil, ErrOperationStopped
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// invariant: pendingSwitch != nil implies active is true, because
		// queueModelSwitch only parks an install behind an operation it made take
		// the boundary, and complete applies or discards it before releasing that
		// boundary. So this arm is not reachable through the current callers. It
		// stays as the state machine's own guarantee: a pending install is never
		// carried past a boundary acquisition, which is what keeps a new operation
		// from starting on a model a selection already replaced.
		if c.pendingSwitch != nil {
			pending := c.pendingSwitch
			c.pendingSwitch = nil
			install := c.startLocked()
			c.mu.Unlock()
			c.applySwitch(pending)
			install.finish()
			continue
		}
		handle := c.startLocked()
		c.mu.Unlock()
		return handle, nil
	}
}

// tryAcquire takes the operation boundary only when it is free. It reports busy
// under exactly the conditions acquire waits on: an active operation, a held
// model install, or an in-flight model selection.
func (c *OperationController) tryAcquire() (*OperationHandle, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active || c.pendingSwitch != nil || len(c.selections) != 0 {
		return nil, false
	}
	return c.startLocked(), true
}

// startLocked claims the operation slot for one new operation and returns its
// handle. The caller must hold c.mu.
func (c *OperationController) startLocked() *OperationHandle {
	c.generation++
	c.active = true
	c.done = make(chan struct{})
	owned, cancel := context.WithCancel(c.root)
	c.activeCancel = cancel
	return &OperationHandle{controller: c, generation: c.generation, ctx: owned, cancel: cancel}
}

// cancelActive cancels exactly one active operation through its handle's owned
// context. It reports whether there was an operation to cancel.
func (c *OperationController) cancelActive() bool {
	c.mu.Lock()
	cancel := c.activeCancel
	c.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// reserveSelection marks one model-selection request as in flight and returns
// its reservation token. While any reservation is in flight the controller is
// not acquirable: an accepted selection must be applied before the next
// operation starts. The caller resolves the token exactly once.
func (c *OperationController) reserveSelection() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.selections) == 0 {
		c.selectionsResolved = make(chan struct{})
	}
	c.nextSelectionToken++
	token := c.nextSelectionToken
	c.selections[token] = struct{}{}
	return token
}

// resolveSelection retires one reservation. Replaying a token, or resolving
// token 0, is a no-op, so a selection that failed or was rejected cannot strand
// the agent. When the last reservation is retired the barrier opens and idle
// joiners are woken.
func (c *OperationController) resolveSelection(token uint64) bool {
	if token == 0 {
		return false
	}
	c.mu.Lock()
	if _, held := c.selections[token]; !held {
		c.mu.Unlock()
		return false
	}
	delete(c.selections, token)
	if len(c.selections) == 0 {
		close(c.selectionsResolved)
		c.selectionsResolved = nil
	}
	c.notifyIdleLocked()
	c.mu.Unlock()
	return true
}

// queueModelSwitch records one model-install request and, when the agent is
// idle, starts the install operation itself: it publishes the accepted outcome
// through onAccepted, then runs the install executor in its own goroutine and
// completes the handle it created. A caller cannot take the install boundary and
// then fail to run or release it, because it never receives that handle.
//
// onAccepted is invoked after the controller lock is released, so event
// publication and provider work never happen under it, and it runs before the
// install executor, so the accepted outcome is published before the install's
// own result events. invariant: callers pass a non-nil onAccepted; the guard
// below only covers a controller built directly by a test. The return values are
// the disposition and the install this one superseded, if any.
//
// invariant: pendingSwitch != nil implies active is true. An install is parked
// only behind an operation that already holds the boundary, and complete drains
// or discards it before releasing that boundary.
func (c *OperationController) queueModelSwitch(pending *pendingModelSwitch, onAccepted func()) (modelSwitchDisposition, *pendingModelSwitch) {
	c.mu.Lock()
	if c.stoppedLocked() {
		c.mu.Unlock()
		return modelSwitchStopped, nil
	}
	if c.active {
		previous := c.pendingSwitch
		c.pendingSwitch = pending
		c.mu.Unlock()
		return modelSwitchQueued, previous
	}
	handle := c.startLocked()
	c.mu.Unlock()
	if onAccepted != nil {
		onAccepted()
	}
	go c.runInstall(pending, handle)
	return modelSwitchStarted, nil
}

// runInstall applies one install the controller started: it runs the executor
// outside the controller lock and then completes the handle the controller
// created, so the install holds the operation boundary for its whole duration.
func (c *OperationController) runInstall(pending *pendingModelSwitch, handle *OperationHandle) {
	c.applySwitch(pending)
	handle.finish()
}

// complete closes the operation slot the handle acquired. It is exactly-once for
// that slot: once the generation the handle carries is no longer the active
// slot, the release is a no-op, so a late or duplicated release cannot finish a
// newer operation.
//
// It is not a cheap release: before closing, it applies any model install queued
// against this operation and waits out any selection barrier, so the operation
// boundary is held until the agent is genuinely idle.
//
// invariant: pendingSwitch != nil implies active is true, which is why the
// install arm below runs while this slot is still the active one.
func (c *OperationController) complete(handle *OperationHandle) {
	for {
		c.mu.Lock()
		if !c.active || c.generation != handle.generation {
			c.mu.Unlock()
			handle.cancel()
			return
		}
		if c.stoppedLocked() {
			c.pendingSwitch = nil
			c.active = false
			done := c.done
			c.done = nil
			c.activeCancel = nil
			c.notifyIdleLocked()
			c.mu.Unlock()
			if done != nil {
				close(done)
			}
			handle.cancel()
			return
		}
		if c.pendingSwitch != nil {
			pending := c.pendingSwitch
			c.pendingSwitch = nil
			c.mu.Unlock()
			c.applySwitch(pending)
			continue
		}
		if len(c.selections) != 0 {
			resolved := c.selectionsResolved
			c.mu.Unlock()
			select {
			case <-resolved:
				continue
			case <-c.stopped:
				continue
			}
		}
		c.active = false
		done := c.done
		c.done = nil
		c.activeCancel = nil
		c.notifyIdleLocked()
		c.mu.Unlock()
		if done != nil {
			close(done)
		}
		handle.cancel()
		return
	}
}

// OperationHandle is one acquired operation: the owned context the operation's
// work runs on, the cancellation path Terminate uses, and the single-use
// completion of the slot it acquired.
type OperationHandle struct {
	controller *OperationController
	generation uint64
	ctx        context.Context
	cancel     context.CancelFunc
}

// Context returns the context owned by this operation. It derives from the
// agent's root context and is canceled when the operation completes, when
// Terminate cancels the active operation, and when the agent stops.
func (h *OperationHandle) Context() context.Context {
	return h.ctx
}

// Generation reports the controller slot this handle owns. It is stable for the
// handle's lifetime and is what makes completion single-use.
func (h *OperationHandle) Generation() uint64 {
	return h.generation
}

// finish completes this handle's operation and cancels its owned context. It is
// exactly-once for the slot it acquired: a repeated finish, and a finish of a
// handle whose slot an earlier completion already closed, complete nothing and
// cannot touch a newer operation.
//
// It is not a cheap release: finish may apply a queued model install and wait out
// the selection barrier before returning, so callers must not treat it as a
// non-blocking handoff or run it while holding a lock another worker needs.
func (h *OperationHandle) finish() {
	h.controller.complete(h)
}
