package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const (
	// commandIntakeCapacity is how many parsed commands may wait for the command
	// loop before the intake reports busy. It is the capacity the agent's command
	// channel has always had.
	commandIntakeCapacity = 32

	// commandWorkerCapacity bounds how many model-discovery and
	// selection-validation workers one agent runs at once. A command that needs a
	// worker when all of them are busy is reported busy rather than queued.
	commandWorkerCapacity = 4
)

// modelSelectionState is the option set a model picker offers, carried opaquely
// in the continuation the UI replies to. The option IDs are opaque tokens: they
// name one target of one picker, and only that picker's continuation can use
// them.
type modelSelectionState struct {
	Targets []modelSelectionTarget `json:"targets"`
}

type modelSelectionTarget struct {
	OptionID string    `json:"option_id"`
	Model    ModelInfo `json:"model"`
	Disabled bool      `json:"disabled,omitempty"`
}

// modelSelectionCompletion is one finished selection waiting for its turn in
// request order. It is held in the dispatcher's completion map until every
// earlier order has been dispatched.
type modelSelectionCompletion struct {
	request *Request
	model   *ModelInfo
	status  CommandStatus
	code    string
	message string

	// suppressed marks one retired order that carries nothing: no install is
	// proposed and no command event is published. It is how a request that reserved
	// a dispatch order but will never complete still advances the in-order drain,
	// instead of leaving every later order buffered forever behind an order that
	// cannot arrive.
	suppressed bool
}

// sessionSelectionState is one pending session selection: the canonical
// directory it was listed from, the session IDs it actually offered, the action
// its reply is permitted to take next, and the opaque token that makes its
// continuation single-use.
type sessionSelectionState struct {
	Directory       string
	SessionIDs      map[string]struct{}
	PermittedAction string
	Token           string
}

// commandEventSink is the dispatcher's whole view of event delivery: publish one
// event that belongs to no active turn, and bind one command operation's turn
// attribution to the hub. Agent supplies both from its emitter. The dispatcher
// holds no hub, no subscriber state, and no Agent pointer, and it cannot reach
// anything else through this seam.
type commandEventSink interface {
	emitStandaloneEvent(event *Event)
	operationEmitter(turnID string) EventEmitter
}

// sessionRestoreCapability is the dispatcher's whole view of conversation
// restoration: prepare one restore under an operation boundary the caller has
// already taken, and return the acknowledged prepare/commit/abort handoff the UI
// installs. Agent supplies it today through its own restore preparation; the
// session runtime of child 016 replaces that local adapter with a service.
type sessionRestoreCapability interface {
	prepareSessionRestore(id string, operation *OperationHandle) (*SessionRestoreHandoff, error)
}

// commandDispatcherDeps are the typed services one dispatcher runs on. Each is a
// resolved value the agent was composed with, supplied at composition rather
// than read back through the agent.
type commandDispatcherDeps struct {
	// operations is the agent's operation controller. The dispatcher reserves and
	// resolves selection barriers and proposes model installs through it, and
	// never mutates its scheduling state directly.
	operations *OperationController

	// models answers every model query and installs one model. The dispatcher
	// reads the configuration snapshot and the committed identity from it and
	// never holds model state of its own.
	models *ModelController

	// compactions runs one compaction on the request the compact handler builds.
	compactions *CompactionService

	// history is the conversation a compact run works on and commits through.
	history CompactionHistory

	// monitorPolicy reports the definition-policy timings a compaction monitor
	// runs on. Agent supplies a reader of its definition; the dispatcher reads the
	// timings and no other part of the definition.
	monitorPolicy func() TurnMonitorOptions

	// sessions and directory are the storage port and the canonical directory the
	// session handlers list, load, and delete through. The directory is injected:
	// the dispatcher has no working directory of its own and never resolves one.
	sessions  session.Store
	directory string

	// restore prepares one conversation restore for the resume action.
	restore sessionRestoreCapability

	// events publishes the dispatcher's command, selection, model-state, and
	// session events.
	events commandEventSink

	// root is the context provider queries derive from. The dispatcher cancels a
	// derived context when it stops, so a stop reaches a discovery or a validation
	// that is still asking a provider.
	root context.Context

	logger *slog.Logger
}

// CommandDispatcher is the single owner of one agent's command runtime: the
// bounded command intake, the bounded command workers, model-selection ordering
// and completion, session-selection correlation and opaque tokens, and the
// handlers that turn one parsed command into typed feature-service calls.
//
// The rules it enforces:
//
//   - Intake is bounded. Beyond its capacity it reports busy, and a finalized
//     model selection takes its operation reservation before it is enqueued and
//     resolves that reservation on every path that does not hand it to the loop.
//   - Selection completion order is request order, not worker or provider
//     completion order. Each accepted selection is buffered under the order it
//     reserved at intake, and dispatch drains orders in sequence under one
//     dispatch lock. Every order the intake reserves is retired exactly once, by
//     the path that stops owning the request: a completion, an ordered rejection,
//     or a retirement that dispatches nothing.
//   - Model installs are proposals to the operation controller. The dispatcher
//     never touches the controller's counters, and each disposition's event is
//     published outside the controller lock.
//   - Compact and session actions take the same operation boundary a turn takes,
//     or report busy. No command installs a model, mutates history, or writes a
//     session outside that boundary.
//   - Session continuations stay correlated, single-use, directory-bound,
//     offered-ID-bound, and action-bound, and current lease and eligibility are
//     rechecked at every action boundary.
//   - Shutdown rejects intake, cancels the context provider queries run on,
//     resolves every reservation the intake still holds, invalidates pending
//     continuations, and joins the workers the dispatcher started.
//
// It holds no Agent pointer, no concrete database, and no UI state. Command
// handling never writes the conversation history except through the compaction
// service's compare-and-replace.
type CommandDispatcher struct {
	operations    *OperationController
	models        *ModelController
	compactions   *CompactionService
	history       CompactionHistory
	monitorPolicy func() TurnMonitorOptions
	sessions      session.Store
	directory     string
	restore       sessionRestoreCapability
	events        commandEventSink
	root          context.Context
	logger        *slog.Logger

	// chCommands is the bounded intake the agent's request intake hands parsed
	// commands to. commandWorkers bounds the discovery and validation workers the
	// dispatcher starts; workers tracks them so shutdown can join them.
	chCommands     chan *Request
	commandWorkers chan struct{}
	workers        sync.WaitGroup

	// modelSelectionMu guards the order counter and the completion map.
	// modelSelectionDispatchMu serializes dispatch, so completions reach the
	// operation controller in request order. nextModelSelectionOrder is the next
	// order dispatch has not published yet.
	modelSelectionMu         sync.Mutex
	modelSelectionDispatchMu sync.Mutex
	modelSelectionOrder      uint64
	nextModelSelectionOrder  uint64
	modelSelectionResults    map[uint64]modelSelectionCompletion

	// sessionSelectionMu guards the pending session selections. A selection is
	// replaced as a whole, so an older continuation cannot be replayed against a
	// newer listing that reused its correlation.
	sessionSelectionMu       sync.Mutex
	pendingSessionSelections map[string]sessionSelectionState

	// done is the dispatcher's own stop signal: closing it ends the command loop,
	// rejects intake, and stops the workers. queryContext is the context provider
	// queries derive from, canceled by the same stop; root is the context a model
	// install runs on, which the stop does not cancel.
	done         chan struct{}
	stopOnce     sync.Once
	queryContext context.Context
	stopQuery    context.CancelFunc
}

// newCommandDispatcher builds the command owner for one agent. The operation
// controller, the model controller, the compaction service, and the event sink
// are required: a dispatcher missing one of them cannot schedule, install, or
// report. The session store, the canonical directory, and the restore capability
// are optional in the same way the agent's session feature is optional, and a
// session command reports them unavailable rather than guessing a directory.
func newCommandDispatcher(deps commandDispatcherDeps) *CommandDispatcher {
	if deps.operations == nil || deps.models == nil || deps.compactions == nil || deps.events == nil {
		panic("agent: newCommandDispatcher requires an operation controller, a model controller, a compaction service, and an event sink")
	}
	if deps.history == nil || deps.monitorPolicy == nil {
		panic("agent: newCommandDispatcher requires a history owner and a monitor policy reader")
	}
	root := deps.root
	if root == nil {
		root = context.Background()
	}
	queryContext, stopQuery := context.WithCancel(root)
	logger := deps.logger
	if logger == nil {
		logger = slog.Default()
	}
	monitorPolicy := deps.monitorPolicy
	if monitorPolicy == nil {
		monitorPolicy = DefaultTurnMonitorOptions
	}
	return &CommandDispatcher{
		operations:               deps.operations,
		models:                   deps.models,
		compactions:              deps.compactions,
		history:                  deps.history,
		monitorPolicy:            monitorPolicy,
		sessions:                 deps.sessions,
		directory:                deps.directory,
		restore:                  deps.restore,
		events:                   deps.events,
		root:                     root,
		logger:                   logger,
		chCommands:               make(chan *Request, commandIntakeCapacity),
		commandWorkers:           make(chan struct{}, commandWorkerCapacity),
		nextModelSelectionOrder:  1,
		modelSelectionResults:    make(map[uint64]modelSelectionCompletion),
		pendingSessionSelections: make(map[string]sessionSelectionState),
		done:                     make(chan struct{}),
		queryContext:             queryContext,
		stopQuery:                stopQuery,
	}
}

// start begins the command loop. The loop is registered in the join set before
// the goroutine runs, so a stop that arrives immediately cannot report cleanup
// while the loop it should have joined has not been counted yet.
func (d *CommandDispatcher) start() {
	d.workers.Add(1)
	go func() {
		defer d.workers.Done()
		d.runLoop()
	}()
}

// runLoop is the command loop body: take one command, dispatch it, until the
// dispatcher is stopped.
func (d *CommandDispatcher) runLoop() {
	for {
		select {
		case <-d.done:
			return
		case request := <-d.chCommands:
			d.handleUserCommand(request)
		}
	}
}

// send routes one parsed command into the intake. A finalized model selection is
// reserved before it is enqueued; every other command is enqueued as it is.
func (d *CommandDispatcher) send(request *Request) error {
	if request == nil {
		return fmt.Errorf("request cannot be nil")
	}
	if isFinalizedModelSelection(request) {
		return d.sendFinalizedModelSelection(request)
	}
	return d.enqueue(request)
}

// stopped reports that the dispatcher's stop has been requested. It is the
// non-blocking read of the same signal the command loop waits on, so intake and
// the loop agree on one condition.
func (d *CommandDispatcher) stopped() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// enqueue hands one request to the bounded intake. It reports the same conditions
// the agent's command intake has always reported: stopped, or full. The stop is
// asked before the send, so a stopped dispatcher rejects every request rather than
// racing a channel that still has room.
func (d *CommandDispatcher) enqueue(request *Request) error {
	if d.stopped() {
		return fmt.Errorf("agent is done")
	}
	select {
	case <-d.done:
		return fmt.Errorf("agent is done")
	case d.chCommands <- request:
		return nil
	default:
		return fmt.Errorf("agent command intake is busy")
	}
}

// isFinalizedModelSelection reports that a request is the reply to a model picker
// the dispatcher has already offered: it carries a continuation, a result, and
// that result is not a cancellation.
func isFinalizedModelSelection(request *Request) bool {
	if request == nil || request.Kind != RequestKindCommand || request.Command == nil || request.Command.Name != CommandModel {
		return false
	}
	command := request.Command
	return len(command.Continuation) != 0 && command.Result != nil && !command.Result.Cancelled
}

// sendFinalizedModelSelection reserves the selection barrier before the request
// reaches the command intake, so an accepted selection is applied before any
// later operation starts. The reservation is the controller's; the intake
// enqueue is not done under the controller lock, and a request that cannot be
// enqueued retires its own dispatch order and resolves its own reservation
// instead of stranding the agent behind a selection it never took.
func (d *CommandDispatcher) sendFinalizedModelSelection(request *Request) error {
	if d.operations.isShuttingDown() {
		return fmt.Errorf("agent is done")
	}
	request.modelSelectionOrder = d.reserveModelSelectionOrder()
	request.modelSelectionToken = d.operations.reserveSelection()
	if err := d.enqueue(request); err != nil {
		d.retireModelSelection(request)
		d.resolveModelSelection(request)
		return err
	}
	return nil
}

// requestStop is the agent's permanent stop as the dispatcher runs it: it asks the
// operation controller to stop, cancels the context provider queries run on,
// invalidates every pending session continuation, and resolves every selection
// reservation the intake still holds, so a stop cannot leave a barrier or a
// continuation behind. It is idempotent, and it does not wait for the workers to
// end: awaitWorkers is the join path.
func (d *CommandDispatcher) requestStop() {
	d.stopOnce.Do(func() {
		close(d.done)
		d.stopQuery()
		d.operations.requestStop()
		d.invalidateSessionSelections()
		d.resolveQueuedSelections()
	})
}

// awaitWorkers joins every worker the dispatcher started: the command loop and
// the discovery and validation workers it scheduled. It needs no UI and no event
// consumer: it is the dispatcher's own completion signal.
//
// The compact and session-restore goroutines are not joined here. Each one holds
// an operation boundary from the moment its handler acquires the handle until the
// boundary is released, so the operation controller's idle join is what waits for
// them.
func (d *CommandDispatcher) awaitWorkers() {
	d.workers.Wait()
}

// resolveQueuedSelections retires the reservations of every request the intake
// still holds. Those requests are dropped by the stop, and a reservation left
// behind by a dropped request would otherwise be one the agent can no longer
// resolve through its own loop.
func (d *CommandDispatcher) resolveQueuedSelections() {
	for {
		select {
		case request := <-d.chCommands:
			d.resolveModelSelection(request)
		default:
			return
		}
	}
}

// workerOutcome reports why one command-worker request ended the way it did. The
// three outcomes are the three arms the intake has always had: a worker was
// started, every worker was busy, or the dispatcher has been stopped.
type workerOutcome int

const (
	workerRan workerOutcome = iota
	workerBusy
	workerStopped
)

// startWorker schedules work on one command worker. The worker holds its slot for
// the whole run and is counted in the dispatcher's join set. Only the command loop
// schedules workers, and the loop is itself registered in the join set before it
// can reach here, so this Add never races a Wait on an empty count.
func (d *CommandDispatcher) startWorker(work func()) workerOutcome {
	select {
	case <-d.done:
		return workerStopped
	case d.commandWorkers <- struct{}{}:
		d.workers.Add(1)
		go func() {
			defer func() {
				<-d.commandWorkers
				d.workers.Done()
			}()
			work()
		}()
		return workerRan
	default:
		return workerBusy
	}
}

// reserveModelSelectionOrder gives one selection request its place in dispatch
// order. Reservation order is intake order, which is what makes completion order
// independent of how fast a provider answers.
func (d *CommandDispatcher) reserveModelSelectionOrder() uint64 {
	d.modelSelectionMu.Lock()
	defer d.modelSelectionMu.Unlock()
	d.modelSelectionOrder++
	return d.modelSelectionOrder
}

// completeModelSelection records one finished selection and publishes every
// selection that has become dispatchable, in order.
func (d *CommandDispatcher) completeModelSelection(request *Request, model *ModelInfo, status CommandStatus, code, message string) {
	d.recordModelSelectionCompletion(modelSelectionCompletion{
		request: request,
		model:   model,
		status:  status,
		code:    code,
		message: message,
	})
}

// retireModelSelection retires one reserved dispatch order that will never carry a
// selection: the request was dropped by an intake that could not take it, its
// worker had already been stopped, or its listing stopped before it answered. The
// order is retired through the same in-order drain a completion uses, so it
// dispatches nothing and publishes nothing, but it cannot leave a later order
// waiting for an order that will never arrive.
//
// Every dispatch order the intake reserves is retired exactly once, by the path
// that stops owning the request.
func (d *CommandDispatcher) retireModelSelection(request *Request) {
	if request.modelSelectionOrder == 0 {
		return
	}
	d.recordModelSelectionCompletion(modelSelectionCompletion{request: request, suppressed: true})
}

// recordModelSelectionCompletion stores one completion under the order its request
// reserved and dispatches every order that has become dispatchable. The dispatch
// lock is held for the whole drain, so a late completion for an earlier order
// cannot be overtaken and no install is proposed out of order.
func (d *CommandDispatcher) recordModelSelectionCompletion(completion modelSelectionCompletion) {
	request := completion.request
	if request.modelSelectionOrder == 0 {
		request.modelSelectionOrder = d.reserveModelSelectionOrder()
	}
	d.modelSelectionDispatchMu.Lock()
	defer d.modelSelectionDispatchMu.Unlock()
	d.modelSelectionMu.Lock()
	d.modelSelectionResults[request.modelSelectionOrder] = completion
	d.modelSelectionMu.Unlock()
	for {
		d.modelSelectionMu.Lock()
		next, exists := d.modelSelectionResults[d.nextModelSelectionOrder]
		if exists {
			delete(d.modelSelectionResults, d.nextModelSelectionOrder)
			d.nextModelSelectionOrder++
		}
		d.modelSelectionMu.Unlock()
		if !exists {
			return
		}
		switch {
		case next.suppressed:
			// A retired order advances the drain and reports nothing of its own:
			// the path that retired it has already reported, or dropped the request.
		case next.model == nil:
			d.emitCommandEvent(next.request, next.status, next.code, next.message)
		default:
			d.queueModelSwitch(next.request.ID, *next.model)
		}
	}
}

// resolveModelSelection retires the request's selection reservation exactly
// once. Replaying it, or resolving a request that never reserved, is a no-op.
func (d *CommandDispatcher) resolveModelSelection(request *Request) {
	d.operations.resolveSelection(request.modelSelectionToken)
}

// rejectModelSelection reports a selection the dispatcher will not apply. A
// request that reserved a dispatch order must still retire that order in sequence,
// so an ordered rejection goes through the completion drain; a request that never
// got an order reports itself.
func (d *CommandDispatcher) rejectModelSelection(request *Request, status CommandStatus, code, message string) {
	if request.modelSelectionOrder != 0 {
		d.completeModelSelection(request, nil, status, code, message)
		return
	}
	d.emitCommandEvent(request, status, code, message)
}

// queueModelSwitch hands one accepted model-install request to the operation
// controller. The controller decides exclusivity and supersession, and it starts
// an idle install itself; this function only publishes the outcome event for each
// disposition, which is why no controller lock is held here.
func (d *CommandDispatcher) queueModelSwitch(requestID string, model ModelInfo) {
	pending := &pendingModelSwitch{RequestID: requestID, Model: model}
	command := &UserCommand{Name: CommandModel}
	disposition, superseded := d.operations.queueModelSwitch(pending, func() {
		d.emitCommandEvent(&Request{ID: requestID, Command: command}, CommandStatusAccepted, "", "model change started")
	})
	switch disposition {
	case modelSwitchQueued:
		if superseded != nil {
			d.emitCommandEvent(&Request{ID: superseded.RequestID, Command: command}, CommandStatusSuperseded, "", "a newer model selection was received")
		}
		d.emitCommandEvent(&Request{ID: requestID, Command: command}, CommandStatusPending, "", "model change will apply after the current operation")
	case modelSwitchStarted:
		// The controller published the accepted outcome and owns the install
		// operation it started, including the handle that releases the boundary.
	case modelSwitchStopped:
		d.emitCommandEvent(&Request{ID: requestID, Command: command}, CommandStatusCanceled, "shutdown", "model switch canceled during shutdown")
	}
}

// applyModelSwitch is the operation controller's install executor: it runs one
// model installation through the model controller, which owns the active provider
// and model state. The controller commits only after its provider and preference
// work succeeds, so the succeeded outcome published here follows an actual
// commit, and a failed install leaves the previously committed model active.
//
// It is the dispatcher's because it is the completion half of the selection
// dispatch the dispatcher owns, and because its only dependencies are the model
// controller and the command event sink. It runs outside every dispatcher and
// controller lock, which is what keeps an install from nesting locks with the
// selection drain that proposed it.
func (d *CommandDispatcher) applyModelSwitch(pending *pendingModelSwitch) {
	// The install runs on the agent's root context, as it always has: the
	// operation boundary the controller gave it is what serializes and stops an
	// install, and the controller's own stop path discards a pending install
	// instead of running it.
	err := d.models.switchActiveModel(d.root, pending.Model.ProviderKey, pending.Model.ID)
	state := d.models.publicState()
	d.events.emitStandaloneEvent(&Event{Kind: EventKindModelState, ModelState: &state})
	if err != nil {
		d.emitCommandEvent(&Request{ID: pending.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusFailed, "switch_failed", err.Error())
		return
	}
	d.emitCommandEvent(&Request{ID: pending.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusSucceeded, "", "model switched")
}

// modelQuery builds the catalog for one model query and returns the context and
// active-model identity that query runs on. The context is the dispatcher's
// query context, so a stop reaches a provider query that is still running.
func (d *CommandDispatcher) modelQuery() (*ModelCatalog, context.Context, model.Ref) {
	catalog, active := d.models.query()
	return catalog, d.queryContext, active
}

// storeSessionSelection parks one pending session selection under its
// correlation.
func (d *CommandDispatcher) storeSessionSelection(correlation string, state sessionSelectionState) {
	d.sessionSelectionMu.Lock()
	d.pendingSessionSelections[correlation] = state
	d.sessionSelectionMu.Unlock()
}

// replaceSessionSelections retires every pending session selection and parks one
// new listing. A UI that keeps an older continuation after a newer listing
// therefore finds its own selection gone, not a stale one to act on.
func (d *CommandDispatcher) replaceSessionSelections(correlation string, state sessionSelectionState) {
	d.sessionSelectionMu.Lock()
	clear(d.pendingSessionSelections)
	d.pendingSessionSelections[correlation] = state
	d.sessionSelectionMu.Unlock()
}

// takeSessionSelection retires one pending selection and returns it, only when
// the correlation still holds a selection and its token matches. The take is the
// single-use boundary: a replayed continuation finds nothing pending.
func (d *CommandDispatcher) takeSessionSelection(correlation, token string) (sessionSelectionState, bool) {
	d.sessionSelectionMu.Lock()
	defer d.sessionSelectionMu.Unlock()
	state, ok := d.pendingSessionSelections[correlation]
	if !ok || state.Token != token {
		return sessionSelectionState{}, false
	}
	delete(d.pendingSessionSelections, correlation)
	return state, ok
}

// invalidateSessionSelections retires every pending session continuation. After
// a stop there is no operation boundary a continuation could act on, so a late
// reply is reported as no longer pending rather than resumed.
func (d *CommandDispatcher) invalidateSessionSelections() {
	d.sessionSelectionMu.Lock()
	clear(d.pendingSessionSelections)
	d.sessionSelectionMu.Unlock()
}

// emitCommandEvent publishes one command's status through the dispatcher's
// standalone seam. Command events belong to no active turn: their correlation is
// the request ID they carry.
func (d *CommandDispatcher) emitCommandEvent(request *Request, status CommandStatus, code, message string) {
	if request == nil {
		request = &Request{}
	}
	name := CommandName("")
	if request.Command != nil {
		name = request.Command.Name
	}
	d.events.emitStandaloneEvent(&Event{
		Kind: EventKindCommand,
		Type: EventTypeOperation,
		Command: &CommandEvent{
			RequestID: request.ID,
			Name:      name,
			Status:    status,
			Code:      code,
			Message:   message,
		},
	})
}

// emitSelection publishes one selection the dispatcher has offered.
func (d *CommandDispatcher) emitSelection(selection *SelectionRequest) {
	d.events.emitStandaloneEvent(&Event{Kind: EventKindSelection, Selection: selection})
}

// ValidateSession reports whether a listed session may be offered or acted
// on: its snapshot version must match, it must not hold a live lease, and
// its history and transcript must decode and normalize cleanly. Corrupt or
// live sessions stay disabled in listings.
func ValidateSession(value session.Session, now time.Time) error {
	if value.Version != session.Version {
		return fmt.Errorf("incompatible session version")
	}
	if value.Lease != "" && value.LeaseExpiresAt != nil && value.LeaseExpiresAt.After(now) {
		return fmt.Errorf("active session")
	}
	if _, _, err := DecodeHistory(value.History); err != nil {
		return fmt.Errorf("corrupt session history")
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(value.Transcript, &snapshot); err != nil {
		return fmt.Errorf("corrupt session transcript")
	}
	if _, err := transcript.NormalizeInterrupted(snapshot); err != nil {
		return fmt.Errorf("corrupt session transcript")
	}
	return nil
}
