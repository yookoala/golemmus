package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestOperationController() (*OperationController, chan *pendingModelSwitch) {
	applied := make(chan *pendingModelSwitch, 8)
	return newOperationController(context.Background(), func(pending *pendingModelSwitch) {
		applied <- pending
	}), applied
}

func mustAcquireTestOperation(t *testing.T, controller *OperationController) *OperationHandle {
	t.Helper()
	handle, ok := controller.tryAcquire()
	if !ok {
		t.Fatal("operation boundary was not free")
	}
	return handle
}

// awaitTestIdle waits for the controller's cleanup-complete signal and reports
// a stall as a failure instead of leaving the test hanging.
func awaitTestIdle(t *testing.T, controller *OperationController, message string) {
	t.Helper()
	idle := make(chan struct{})
	go func() {
		controller.awaitIdle()
		close(idle)
	}()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal(message)
	}
}

// assertNotReady waits a short negative window and fails if something that must
// stay blocked becomes ready. The window asserts a persistent invariant rather
// than measuring a duration: a heavily loaded machine can only reduce the
// sensitivity of the check, it cannot make it fail on its own.
func assertNotReady[T any](t *testing.T, ready <-chan T, message string) {
	t.Helper()
	select {
	case unexpected := <-ready:
		t.Fatalf("%s: %v", message, unexpected)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestOperationCompletionWaitsForInFlightSelection(t *testing.T) {
	// Turn-versus-selection, turn first: the turn completes while a model
	// selection is still being validated, so its handle keeps the boundary
	// closed until that selection is resolved or rejected.
	controller, _ := newTestOperationController()
	turn := mustAcquireTestOperation(t, controller)
	token := controller.reserveSelection()
	finished := make(chan struct{})
	go func() {
		turn.finish()
		close(finished)
	}()
	assertNotReady(t, finished, "the operation boundary closed while a model selection was in flight")
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a new operation started while the completing turn held the selection barrier")
	}
	controller.resolveSelection(token)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("the completing turn did not release the boundary after the selection resolved")
	}
	awaitTestIdle(t, controller, "the turn/selection interleaving left the controller busy")
}

func TestShutdownCleanupDoesNotWaitForAnUnreachableSelectionReservation(t *testing.T) {
	// A reservation whose request never reached the command loop can never be
	// processed once the agent is stopping, so it must not keep the join path
	// waiting: cleanup-complete is about operations, not abandoned intake.
	controller, _ := newTestOperationController()
	token := controller.reserveSelection()
	idle := make(chan struct{})
	go func() {
		controller.awaitIdle()
		close(idle)
	}()
	assertNotReady(t, idle, "cleanup completed while a selection reservation was reachable")
	controller.requestStop()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("cleanup waited for a reservation that the stop request made unreachable")
	}
	// The abandoned reservation may still be resolved by a late worker; it must
	// stay exactly-once and must not re-close the barrier.
	if !controller.resolveSelection(token) {
		t.Fatal("the abandoned reservation resolve was refused")
	}
	if controller.resolveSelection(token) {
		t.Fatal("a replayed reservation resolve was accepted")
	}
}

func TestOperationControllerExcludesMutatingOperations(t *testing.T) {
	controller, _ := newTestOperationController()
	first := mustAcquireTestOperation(t, controller)
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a second operation acquired the boundary while one was active")
	}
	blocked := make(chan error, 1)
	go func() {
		handle, err := controller.acquire(context.Background())
		if err == nil {
			handle.finish()
		}
		blocked <- err
	}()
	assertNotReady(t, blocked, "a second operation waited into an active boundary")
	first.finish()
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatalf("the waiting operation did not start after the boundary closed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the waiting operation never started")
	}
	awaitTestIdle(t, controller, "the waiting operation left the controller busy")
}

func TestOperationHandleOwnsAndCancelsItsContext(t *testing.T) {
	controller, _ := newTestOperationController()
	handle := mustAcquireTestOperation(t, controller)
	derived, cancelDerived := context.WithCancel(handle.Context())
	defer cancelDerived()
	if handle.Context().Err() != nil {
		t.Fatal("the owned context was canceled before the operation ran")
	}
	if derived.Err() != nil {
		t.Fatal("work could not derive from the owned context")
	}
	handle.finish()
	if handle.Context().Err() == nil {
		t.Fatal("finishing the operation did not cancel its owned context")
	}
	if derived.Err() == nil {
		t.Fatal("the operation's work was left running after its context")
	}
}

func TestOperationHandleCompletionIsSingleUse(t *testing.T) {
	controller, _ := newTestOperationController()
	handle := mustAcquireTestOperation(t, controller)
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			handle.finish()
		}()
	}
	workers.Wait()
	// Only the one operation existed, and it is now complete: a replayed
	// completion cannot consume or close a later slot.
	next := mustAcquireTestOperation(t, controller)
	handle.finish()
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a replayed completion finished an operation it did not acquire")
	}
	next.finish()
}

func TestStaleOperationReleaseCannotFinishANewerOperation(t *testing.T) {
	controller, _ := newTestOperationController()
	first := mustAcquireTestOperation(t, controller)
	// A duplicated owner for the same operation: it holds the same generation
	// and releases after a newer operation has already taken the slot.
	stale := *first
	first.finish()

	second := mustAcquireTestOperation(t, controller)
	stale.finish()
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a stale release completed a newer operation")
	}
	second.finish()
	if _, ok := controller.tryAcquire(); !ok {
		t.Fatal("the newer operation could not complete through its own handle")
	}
}

func TestOperationAcquireCanceledWhileWaitingStrandsNothing(t *testing.T) {
	controller, _ := newTestOperationController()
	active := mustAcquireTestOperation(t, controller)

	canceled, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := controller.acquire(canceled)
		waiter <- err
	}()
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("the active operation lost its boundary")
	}
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a canceled wait did not return")
	}

	// Nothing was stranded: the active owner still holds its own slot, and the
	// next acquire works once it completes.
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a canceled wait released the active operation")
	}
	active.finish()
	awaitTestIdle(t, controller, "canceled wait stranded the controller")
	mustAcquireTestOperation(t, controller).finish()
}

func TestSelectionBarrierBlocksAndOpensForReservations(t *testing.T) {
	controller, _ := newTestOperationController()
	first := controller.reserveSelection()
	second := controller.reserveSelection()
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("an operation started while model selections were in flight")
	}
	waiter := make(chan error, 1)
	go func() {
		handle, err := controller.acquire(context.Background())
		if err == nil {
			handle.finish()
		}
		waiter <- err
	}()
	if resolved := controller.resolveSelection(first); !resolved {
		t.Fatal("the first reservation resolve was refused")
	}
	assertNotReady(t, waiter, "the barrier opened while a reservation was still in flight")
	if resolved := controller.resolveSelection(second); !resolved {
		t.Fatal("the last reservation resolve was refused")
	}
	select {
	case err := <-waiter:
		if err != nil {
			t.Fatalf("acquire after the barrier opened: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the barrier stayed closed after every reservation resolved")
	}
}

func TestSelectionReservationResolveIsExactlyOnce(t *testing.T) {
	controller, _ := newTestOperationController()
	token := controller.reserveSelection()
	if !controller.resolveSelection(token) {
		t.Fatal("reservation resolve was refused")
	}
	if controller.resolveSelection(token) {
		t.Fatal("a replayed reservation resolve was accepted")
	}
	if controller.resolveSelection(0) {
		t.Fatal("resolving an unreserved token was accepted")
	}
	// A selection that failed or was rejected leaves the agent acquirable.
	mustAcquireTestOperation(t, controller).finish()
	awaitTestIdle(t, controller, "a resolved selection stranded the controller")
}

func TestSelectionBarrierCancellationStrandsNothing(t *testing.T) {
	controller, _ := newTestOperationController()
	token := controller.reserveSelection()
	canceled, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiter := make(chan error, 1)
	go func() {
		_, err := controller.acquire(canceled)
		waiter <- err
	}()
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("an operation started while a selection reservation was in flight")
	}
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled barrier wait error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a canceled barrier wait did not return")
	}
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a canceled wait opened the selection barrier")
	}
	controller.resolveSelection(token)
	awaitTestIdle(t, controller, "a resolved barrier stranded the controller")
	mustAcquireTestOperation(t, controller).finish()
}

func TestOperationControllerAppliesPendingInstallBeforeNextOperation(t *testing.T) {
	controller, applied := newTestOperationController()
	active := mustAcquireTestOperation(t, controller)

	disposition, superseded := controller.queueModelSwitch(&pendingModelSwitch{RequestID: "first", Model: ModelInfo{ProviderKey: "provider-a", ID: "model-a"}}, nil)
	if disposition != modelSwitchQueued || superseded != nil {
		t.Fatalf("first queued install = %d, superseded %+v", disposition, superseded)
	}
	disposition, superseded = controller.queueModelSwitch(&pendingModelSwitch{RequestID: "second", Model: ModelInfo{ProviderKey: "provider-b", ID: "model-b"}}, nil)
	if disposition != modelSwitchQueued || superseded == nil || superseded.RequestID != "first" {
		t.Fatalf("newest install did not supersede the older one: %d, %+v", disposition, superseded)
	}
	assertNotReady(t, applied, "a pending install ran before the active operation completed")

	active.finish()
	select {
	case pending := <-applied:
		if pending.RequestID != "second" {
			t.Fatalf("the newest accepted install was not applied: %+v", pending)
		}
	case <-time.After(time.Second):
		t.Fatal("the pending install was not applied on completion")
	}
	awaitTestIdle(t, controller, "the controller stayed busy after applying the pending install")
}

func TestOperationControllerIdleInstallHoldsTheBoundary(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	controller := newOperationController(context.Background(), func(pending *pendingModelSwitch) {
		startedOnce.Do(func() { close(started) })
		<-release
	})
	disposition, superseded := controller.queueModelSwitch(&pendingModelSwitch{RequestID: "only", Model: ModelInfo{ProviderKey: "provider-a", ID: "model-a"}}, nil)
	if disposition != modelSwitchStarted || superseded != nil {
		t.Fatalf("idle install = %d, superseded %+v", disposition, superseded)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the controller did not start the idle install")
	}
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("an install operation did not hold the boundary while it ran")
	}
	close(release)
	awaitTestIdle(t, controller, "the install operation left the controller busy")
}

// TestIdleModelInstallLaunchIsOwnedByTheController pins the shape that makes a
// leaked install impossible: queueModelSwitch publishes the accepted outcome,
// starts the install, and releases the boundary it took, all without the caller
// holding a handle or launching anything.
func TestIdleModelInstallLaunchIsOwnedByTheController(t *testing.T) {
	var acceptedPublished atomic.Bool
	installObserved := make(chan bool, 1)
	applied := make(chan *pendingModelSwitch, 4)
	controller := newOperationController(context.Background(), func(pending *pendingModelSwitch) {
		// The install must not begin before the accepted outcome was published.
		installObserved <- acceptedPublished.Load()
		applied <- pending
	})
	disposition, superseded := controller.queueModelSwitch(&pendingModelSwitch{RequestID: "only", Model: ModelInfo{ProviderKey: "provider-a", ID: "model-a"}}, func() {
		// Publishing is not instantaneous, so the ordering guarantee must not
		// depend on the accepted callback being fast.
		time.Sleep(20 * time.Millisecond)
		acceptedPublished.Store(true)
	})
	if disposition != modelSwitchStarted || superseded != nil {
		t.Fatalf("idle install = %d, superseded %+v", disposition, superseded)
	}
	select {
	case observed := <-installObserved:
		if !observed {
			t.Fatal("the install started before the accepted outcome was published")
		}
	case <-time.After(time.Second):
		t.Fatal("the controller did not run the install it started")
	}
	select {
	case pending := <-applied:
		if pending.RequestID != "only" {
			t.Fatalf("the wrong install ran: %+v", pending)
		}
	case <-time.After(time.Second):
		t.Fatal("the controller did not run the install it started")
	}
	awaitTestIdle(t, controller, "the install the controller started never released the boundary")
}

func TestModelInstallExecutorRunsOutsideControllerLocks(t *testing.T) {
	applied := make(chan error, 1)
	var controller *OperationController
	controller = newOperationController(context.Background(), func(*pendingModelSwitch) {
		// Re-entering the controller from the install executor must not block:
		// no controller lock is held while provider or model work runs.
		if controller.isShuttingDown() {
			applied <- errors.New("the controller reported shutdown during a healthy install")
			return
		}
		if _, ok := controller.tryAcquire(); ok {
			applied <- errors.New("the install operation released its own boundary")
			return
		}
		close(applied)
	})
	disposition, _ := controller.queueModelSwitch(&pendingModelSwitch{RequestID: "install", Model: ModelInfo{ID: "model-a"}}, func() {
		if _, ok := controller.tryAcquire(); ok {
			applied <- errors.New("the accepted callback ran without the install boundary")
		}
	})
	if disposition != modelSwitchStarted {
		t.Fatalf("install disposition = %d, want started", disposition)
	}
	select {
	case err := <-applied:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the install executor blocked, indicating a held controller lock")
	}
	awaitTestIdle(t, controller, "the install executor left the controller busy")
}

func TestOperationCancellationTargetsTheActiveOperation(t *testing.T) {
	controller, _ := newTestOperationController()
	if controller.cancelActive() {
		t.Fatal("cancellation reported an operation that did not exist")
	}
	handle := mustAcquireTestOperation(t, controller)
	if !controller.cancelActive() {
		t.Fatal("the active operation was not canceled")
	}
	select {
	case <-handle.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("the active operation's owned context was not canceled")
	}
	// Cancellation is not completion: the owner still has to finish.
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("cancellation released the operation boundary")
	}
	handle.finish()
	if controller.cancelActive() {
		t.Fatal("cancellation reported a completed operation")
	}
}

func TestOperationControllerShutdownIsDistinctFromCleanup(t *testing.T) {
	controller, _ := newTestOperationController()
	active := mustAcquireTestOperation(t, controller)
	waiter := make(chan error, 1)
	go func() {
		_, err := controller.acquire(context.Background())
		waiter <- err
	}()

	controller.requestStop()
	controller.requestStop()

	select {
	case <-active.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("the stop request did not cancel the active operation")
	}
	if !controller.isShuttingDown() {
		t.Fatal("the stop request was not recorded")
	}
	select {
	case err := <-waiter:
		if !errors.Is(err, ErrOperationStopped) {
			t.Fatalf("waiting acquire error = %v, want %v", err, ErrOperationStopped)
		}
	case <-time.After(time.Second):
		t.Fatal("a waiting acquire did not observe the stop request")
	}
	if _, err := controller.acquire(context.Background()); !errors.Is(err, ErrOperationStopped) {
		t.Fatalf("acquire after stop = %v, want %v", err, ErrOperationStopped)
	}
	if _, ok := controller.tryAcquire(); ok {
		t.Fatal("a new operation took the boundary while the active operation still owned it")
	}

	// Stop-requested is not cleanup-complete: the active operation still owns
	// its slot until it finishes, and no event or command consumer is involved.
	idle := make(chan struct{})
	go func() {
		controller.awaitIdle()
		close(idle)
	}()
	assertNotReady(t, idle, "cleanup completed while an operation was still active")
	active.finish()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not complete after the active operation finished")
	}
	// A stopped controller is not a busy one: shutdown paths can still complete
	// a boundary of their own, and completing it releases the controller.
	postStop, ok := controller.tryAcquire()
	if !ok {
		t.Fatal("a stopped controller reported busy")
	}
	postStop.finish()
	awaitTestIdle(t, controller, "the post-stop boundary was not released")
}

func TestOperationControllerWaitsForInFlightSelectionBeforeCleanup(t *testing.T) {
	controller, _ := newTestOperationController()
	token := controller.reserveSelection()
	idle := make(chan struct{})
	go func() {
		controller.awaitIdle()
		close(idle)
	}()
	assertNotReady(t, idle, "cleanup completed while a selection was in flight")
	controller.resolveSelection(token)
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not complete after the selection resolved")
	}
}
