package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/provider"
)

// blockingModelDiscovery is a provider query that answers only when its context
// is canceled. It is how these tests ask whether a stopped dispatcher reaches a
// discovery that is still running, and whether its worker join can therefore
// complete without a UI and without a provider that answers.
type blockingModelDiscovery struct {
	started  chan struct{}
	canceled chan struct{}
	once     sync.Once
}

func newBlockingModelDiscovery() *blockingModelDiscovery {
	return &blockingModelDiscovery{started: make(chan struct{}), canceled: make(chan struct{})}
}

func (d *blockingModelDiscovery) DiscoverModels(ctx context.Context, _ provider.ProviderConfig) ([]string, error) {
	d.once.Do(func() { close(d.started) })
	select {
	case <-ctx.Done():
		// The provider answers the cancellation at once, but the worker that asked
		// still has its own wrap-up to finish. The join has to wait for that
		// wrap-up, not merely for the provider's answer.
		close(d.canceled)
		time.Sleep(200 * time.Millisecond)
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, errors.New("model discovery was never canceled")
	}
}

// finalizedSelectionRequest builds one reply to a model picker: enough metadata
// for the intake to treat it as a finalized selection, without a command loop
// that would ever handle it.
func finalizedSelectionRequest(requestID string) *Request {
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: requestID,
	}).Marshal()
	if err != nil {
		panic(err)
	}
	return &Request{
		Kind: RequestKindCommand, ID: requestID,
		Command: &UserCommand{Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: "option"}},
	}
}

func TestDispatcherShutdownRejectsCommandIntake(t *testing.T) {
	a := newCommandTestAgent()
	if err := a.Send(&Request{Kind: RequestKindCommand, ID: "before-stop", Command: &UserCommand{Name: CommandCompact}}); err != nil {
		t.Fatalf("command intake before the stop request: %v", err)
	}
	if held := len(a.commands.chCommands); held != 1 {
		t.Fatalf("intake holds %d requests before the stop request, want the one accepted command", held)
	}
	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	for index := range commandIntakeCapacity + 1 {
		if err := a.Send(finalizedSelectionRequest("after-stop")); err == nil {
			t.Fatalf("finalized selection %d was accepted after the stop request", index)
		}
		if err := a.Send(&Request{Kind: RequestKindCommand, ID: "after-stop", Command: &UserCommand{Name: CommandCompact}}); err == nil {
			t.Fatalf("plain command %d was accepted after the stop request", index)
		}
	}
	if held := len(a.commands.chCommands); held != 0 {
		t.Fatalf("intake holds %d requests after the stop request, want the stop to retire what it rejected intake for", held)
	}
}

func TestDispatcherShutdownResolvesQueuedSelectionReservations(t *testing.T) {
	a := newCommandTestAgent()
	// No command loop runs here, so every reservation stays in the intake: this is
	// the shape a stop has to clean up after.
	requests := make([]*Request, 0, 4)
	for range cap(requests) {
		request := finalizedSelectionRequest("queued-selection")
		if err := a.Send(request); err != nil {
			t.Fatalf("queue a finalized selection: %v", err)
		}
		requests = append(requests, request)
	}
	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	for index, request := range requests {
		if request.modelSelectionToken == 0 {
			t.Fatalf("selection %d reserved no barrier", index)
		}
		if a.operations.resolveSelection(request.modelSelectionToken) {
			t.Fatalf("selection %d left its operation reservation held after shutdown", index)
		}
	}
	if held := len(a.commands.chCommands); held != 0 {
		t.Fatalf("intake still holds %d requests after shutdown", held)
	}
	idle := make(chan struct{})
	go func() {
		a.operations.awaitIdle()
		close(idle)
	}()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("shutdown left an operation waiter stranded")
	}
}

func TestDispatcherShutdownInvalidatesPendingSessionSelections(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "target")
	selection := fixture.list(t, "shutdown-list")
	// The stop is asked of the dispatcher, not of the whole agent: the hub stays
	// open, so the reply's own outcome is what this test can read.
	fixture.client.commands.requestStop()
	// The reply is delivered straight to the handler, as a command already inside
	// the loop would be. A continuation the stop invalidated must not resume or
	// delete anything.
	rejected := fixture.reply(t, selection, CommandUIResult{Cancelled: true})
	if rejected.Status != CommandStatusRejected || rejected.Code != "invalid_continuation" {
		t.Fatalf("continuation after shutdown = %+v, want rejection with invalid_continuation", rejected)
	}
	if _, err := fixture.store.Load(context.Background(), target.ID, fixture.directory); err != nil {
		t.Fatalf("shutdown removed the listed session: %v", err)
	}
}

func TestDispatcherShutdownCancelsDiscoveryAndJoinsWorkers(t *testing.T) {
	// catalogTestConfig's provider-b has no hardcoded model list, so a listing is
	// the one thing that reaches the discovery seam, and this provider only answers
	// by being canceled.
	discovery := newBlockingModelDiscovery()
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	runReturned := make(chan struct{})
	go func() {
		a.Run()
		close(runReturned)
	}()
	if err := a.Send(&Request{Kind: RequestKindCommand, ID: "blocking-discovery", Command: &UserCommand{Name: CommandModel}}); err != nil {
		t.Fatalf("send the listing command: %v", err)
	}
	select {
	case <-discovery.started:
	case <-time.After(time.Second):
		t.Fatal("model discovery did not start")
	}
	if workers := len(a.commands.commandWorkers); workers != 1 {
		t.Fatalf("command workers running = %d, want the one blocked listing", workers)
	}
	if err := a.Exit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-discovery.canceled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel the model discovery still in progress")
	}
	// Run reports cleanup-complete only after the dispatcher joins the worker that
	// ran the listing, so this is the join path being verified without a UI.
	select {
	case <-runReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not join the command worker after the stop request")
	}
	if workers := len(a.commands.commandWorkers); workers != 0 {
		t.Fatalf("Run reported cleanup-complete while %d command workers it started were still running", workers)
	}
	for {
		extra := receiveQuietly(t, events)
		if extra == nil {
			break
		}
		if extra.Kind == EventKindCommand || extra.Kind == EventKindSelection {
			t.Fatalf("a canceled discovery still published an event: %+v", extra)
		}
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a1" {
		t.Fatalf("canceled discovery changed active state: %+v", state)
	}
}

// TestDispatcherSelectionOrderSurvivesOutOfOrderDiscovery pins that completion
// order is the order the requests were accepted, not the order the providers
// answered: the second selection's provider answers first, and the first
// selection's install is still the one proposed and completed first.
func TestDispatcherSelectionOrderSurvivesOutOfOrderDiscovery(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var once sync.Once
	discovery := &fakeModelDiscovery{
		models: map[string][]string{"catalog-type-b": {"model-b1", "model-b2"}},
		onCall: func(_ provider.ProviderConfig, callIndex int) {
			if callIndex != 0 {
				return
			}
			once.Do(func() { close(firstStarted) })
			select {
			case <-releaseFirst:
			case <-time.After(3 * time.Second):
			}
		},
	}
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindModelState })

	// The first selection is held in its validation while the second one is
	// accepted and validated quickly: provider-a answers from its hardcoded list,
	// so the second listing does not wait for the blocked provider.
	firstContinuation := modelPickerContinuation(t, "first-selection", ModelInfo{ProviderKey: "provider-b", ID: "model-b1"})
	secondContinuation := modelPickerContinuation(t, "second-selection", ModelInfo{ProviderKey: "provider-a", ID: "model-a2"})
	a.commands.start()
	if err := a.Send(finalizedSelectionFrom("first-selection", firstContinuation, "option")); err != nil {
		t.Fatalf("send the first selection: %v", err)
	}
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("the first selection's validation did not start")
	}
	if err := a.Send(finalizedSelectionFrom("second-selection", secondContinuation, "option")); err != nil {
		t.Fatalf("send the second selection: %v", err)
	}
	// The second selection finished first and published nothing: its completion is
	// buffered behind the order the first selection reserved at intake.
	if early := receiveQuietly(t, events); early != nil {
		t.Fatalf("a later selection overtook the one it was accepted after: %+v", early)
	}
	close(releaseFirst)
	for _, requestID := range []string{"first-selection", "second-selection"} {
		receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindCommand && event.Command != nil &&
				event.Command.RequestID == requestID && event.Command.Status == CommandStatusSucceeded
		})
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a2" {
		t.Fatalf("out-of-order discovery decided the installed model: %+v", state)
	}
}

// TestCompactCommandOutcomeIsCorrelatedWithItsRequest pins how the dispatcher
// consumes the compaction run's outcome: it is recorded through the agent logger
// against the command request that started the run, and it is not published as a
// second terminal report for a run that has already published exactly one.
func TestCompactCommandOutcomeIsCorrelatedWithItsRequest(t *testing.T) {
	for _, test := range []struct {
		name      string
		compactor *fixedConversationCompactor
		phase     TurnPhase
	}{
		{name: "compacted", compactor: &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior summary"}}, phase: TurnPhaseCompacted},
		{name: "failed", compactor: &fixedConversationCompactor{err: errors.New("compaction provider failed")}, phase: TurnPhaseFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := &bytes.Buffer{}
			a := newCommandTestAgent(
				WithConversationCompactor(test.compactor),
				WithLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
			)
			seedHistory(a, []llms.MessageContent{
				llms.TextParts(llms.ChatMessageTypeSystem, "system"),
				llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
				llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
				llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
			}, 3)
			events, unsubscribe := a.Subscribe()
			defer unsubscribe()
			a.commands.handleUserCommand(&Request{ID: "compact-" + test.name, Command: &UserCommand{Name: CommandCompact}})
			receiveEvent(t, events, func(event *Event) bool {
				return event.Kind == EventKindCommand && event.Command != nil &&
					event.Command.RequestID == "compact-"+test.name && event.Command.Status == CommandStatusAccepted
			})
			terminal := receiveEvent(t, events, func(event *Event) bool {
				return event.Kind == EventKindTurn && event.End
			})
			if terminal.Phase != test.phase {
				t.Fatalf("compaction terminal = %+v, want phase %s", terminal, test.phase)
			}
			// The handler reports the outcome before it releases the boundary it
			// took, so the boundary being free again is what says the report has
			// been made. Reading the log before that would race the report itself.
			idle := make(chan struct{})
			go func() {
				a.operations.awaitIdle()
				close(idle)
			}()
			select {
			case <-idle:
			case <-time.After(time.Second):
				t.Fatal("the compact command did not release its operation boundary")
			}
			if extra := receiveQuietly(t, events); extra != nil {
				t.Fatalf("the compaction outcome was published as a second terminal report: %+v", extra)
			}
			recorded := logs.String()
			if !strings.Contains(recorded, "request_id=compact-"+test.name) || !strings.Contains(recorded, "phase="+string(test.phase)) {
				t.Fatalf("the compaction outcome was not correlated with its command request in the agent log: %q", recorded)
			}
		})
	}
}

// TestDispatcherRetiresSelectionOrderRejectedAtIntake pins that a finalized
// selection whose enqueue failed still retires the dispatch order it reserved.
// Before the retirement the in-order drain waited forever for an order that would
// never arrive, and every later selection was buffered with no event and no install.
func TestDispatcherRetiresSelectionOrderRejectedAtIntake(t *testing.T) {
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(newCatalogTestDiscovery()))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindModelState })

	// Fill the intake with commands the loop will refuse, so the finalized
	// selection below cannot be enqueued at all.
	for index := range commandIntakeCapacity {
		if err := a.Send(&Request{Kind: RequestKindCommand, ID: fmt.Sprintf("intake-%d", index), Command: &UserCommand{Name: CommandName("noop")}}); err != nil {
			t.Fatalf("fill command intake at %d: %v", index, err)
		}
	}
	rejected := finalizedSelectionFrom("intake-rejected", modelPickerContinuation(t, "intake-rejected", ModelInfo{ProviderKey: "provider-b", ID: "model-b1"}), "option")
	if err := a.Send(rejected); err == nil {
		t.Fatal("a finalized selection was accepted into a full command intake")
	}
	if rejected.modelSelectionOrder == 0 {
		t.Fatal("a rejected finalized selection reserved no dispatch order")
	}
	a.commands.start()
	// The loop has to reach the end of the intake before the later selection can
	// even be enqueued.
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil &&
			event.Command.RequestID == fmt.Sprintf("intake-%d", commandIntakeCapacity-1)
	})
	if err := a.Send(finalizedSelectionFrom("after-retired-order", modelPickerContinuation(t, "after-retired-order", ModelInfo{ProviderKey: "provider-a", ID: "model-a2"}), "option")); err != nil {
		t.Fatalf("send the later selection: %v", err)
	}
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil &&
			event.Command.RequestID == "after-retired-order" && event.Command.Status == CommandStatusSucceeded
	})
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a2" {
		t.Fatalf("a retired order stranded the selection after it: %+v", state)
	}
}

// TestDispatcherRetiresSelectionOrderRejectedByBusyDiscovery pins the same
// retirement for the two-argument form, which reserves its order at intake and is
// then reported busy: the busy report has to be the ordered one.
func TestDispatcherRetiresSelectionOrderRejectedByBusyDiscovery(t *testing.T) {
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(newCatalogTestDiscovery()))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindModelState })
	for range cap(a.commands.commandWorkers) {
		a.commands.commandWorkers <- struct{}{}
	}
	a.commands.handleUserCommand(&Request{ID: "two-arg-busy", Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-b", "model-b1"}}})
	busy := receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil && event.Command.RequestID == "two-arg-busy"
	})
	if busy.Command.Status != CommandStatusRejected || busy.Command.Code != "busy" {
		t.Fatalf("full discovery pool response = %+v, want rejection with busy", busy.Command)
	}
	for range cap(a.commands.commandWorkers) {
		<-a.commands.commandWorkers
	}
	a.commands.handleUserCommand(&Request{ID: "two-arg-after", Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-a", "model-a2"}}})
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil &&
			event.Command.RequestID == "two-arg-after" && event.Command.Status == CommandStatusSucceeded
	})
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a2" {
		t.Fatalf("a busy report stranded the selection after it: %+v", state)
	}
}

// TestDispatcherRetiredOrderDoesNotReorderLaterSelections pins that retiring an
// order does not weaken the ordering: the retired order dispatches nothing, the
// slow selection accepted after it still installs before the fast one accepted
// after that, and the fast one is still the model that ends up active.
func TestDispatcherRetiredOrderDoesNotReorderLaterSelections(t *testing.T) {
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var once sync.Once
	discovery := &fakeModelDiscovery{
		models: map[string][]string{"catalog-type-b": {"model-b1", "model-b2"}},
		onCall: func(_ provider.ProviderConfig, callIndex int) {
			if callIndex != 0 {
				return
			}
			once.Do(func() { close(slowStarted) })
			select {
			case <-releaseSlow:
			case <-time.After(3 * time.Second):
			}
		},
	}
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindModelState })

	for index := range commandIntakeCapacity {
		if err := a.Send(&Request{Kind: RequestKindCommand, ID: fmt.Sprintf("intake-%d", index), Command: &UserCommand{Name: CommandName("noop")}}); err != nil {
			t.Fatalf("fill command intake at %d: %v", index, err)
		}
	}
	if err := a.Send(finalizedSelectionFrom("retired-first", modelPickerContinuation(t, "retired-first", ModelInfo{ProviderKey: "provider-a", ID: "model-a1"}), "option")); err == nil {
		t.Fatal("a finalized selection was accepted into a full command intake")
	}
	a.commands.start()
	receiveEvent(t, events, func(event *Event) bool {
		return event.Kind == EventKindCommand && event.Command != nil &&
			event.Command.RequestID == fmt.Sprintf("intake-%d", commandIntakeCapacity-1)
	})
	if err := a.Send(finalizedSelectionFrom("slow-second", modelPickerContinuation(t, "slow-second", ModelInfo{ProviderKey: "provider-b", ID: "model-b1"}), "option")); err != nil {
		t.Fatalf("send the slow selection: %v", err)
	}
	select {
	case <-slowStarted:
	case <-time.After(time.Second):
		t.Fatal("the slow selection's validation did not start")
	}
	if err := a.Send(finalizedSelectionFrom("fast-third", modelPickerContinuation(t, "fast-third", ModelInfo{ProviderKey: "provider-a", ID: "model-a2"}), "option")); err != nil {
		t.Fatalf("send the fast selection: %v", err)
	}
	if early := receiveQuietlyFor(t, events, liveSelectionEvent("slow-second", "fast-third")); early != nil {
		t.Fatalf("a retired order let a later selection overtake the one accepted before it: %+v", early)
	}
	close(releaseSlow)
	for _, requestID := range []string{"slow-second", "fast-third"} {
		receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindCommand && event.Command != nil &&
				event.Command.RequestID == requestID && event.Command.Status == CommandStatusSucceeded
		})
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a2" {
		t.Fatalf("retiring an order changed which model was installed: %+v", state)
	}
}

// TestDispatcherRetiresSelectionOrderWhenNoWorkerRuns pins the stopped-dispatcher
// variant of the same invariant: a finalized selection the loop still handles after
// the stop retires the order it reserved instead of leaving the drain waiting for a
// completion that can never come.
func TestDispatcherRetiresSelectionOrderWhenNoWorkerRuns(t *testing.T) {
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(newCatalogTestDiscovery()))
	t.Cleanup(func() { _ = a.Exit() })
	a.commands.requestStop()
	// With every worker slot taken, the stopped arm is the only arm the intake can
	// pick, so this is that arm being exercised rather than a race between two.
	for range cap(a.commands.commandWorkers) {
		a.commands.commandWorkers <- struct{}{}
	}
	a.commands.handleUserCommand(finalizedSelectionFrom("stopped-selection", modelPickerContinuation(t, "stopped-selection", ModelInfo{ProviderKey: "provider-a", ID: "model-a2"}), "option"))
	if held := len(a.commands.modelSelectionResults); held != 0 {
		t.Fatalf("a stopped dispatcher left %d selection orders unretired", held)
	}
	if next := a.commands.nextModelSelectionOrder; next != 2 {
		t.Fatalf("next dispatch order = %d, want the retired order to have advanced the drain", next)
	}
}

// TestTwoArgumentModelSelectionReservesDispatchOrderAtIntake pins the two-argument
// form's order reservation: the selection sent first is the install proposed
// first, whatever order their provider queries answer in.
func TestTwoArgumentModelSelectionReservesDispatchOrderAtIntake(t *testing.T) {
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var once sync.Once
	discovery := &fakeModelDiscovery{
		models: map[string][]string{"catalog-type-b": {"model-b1", "model-b2"}},
		onCall: func(_ provider.ProviderConfig, callIndex int) {
			if callIndex != 0 {
				return
			}
			once.Do(func() { close(slowStarted) })
			select {
			case <-releaseSlow:
			case <-time.After(3 * time.Second):
			}
		},
	}
	a := NewAgent(WithAppConfig(catalogTestConfig()), WithModelDiscovery(discovery))
	t.Cleanup(func() { _ = a.Exit() })
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindModelState })

	a.commands.handleUserCommand(&Request{ID: "slow-direct", Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-b", "model-b1"}}})
	select {
	case <-slowStarted:
	case <-time.After(time.Second):
		t.Fatal("the first two-argument selection's discovery did not start")
	}
	a.commands.handleUserCommand(&Request{ID: "fast-direct", Command: &UserCommand{Name: CommandModel, Arguments: []string{"provider-a", "model-a2"}}})
	if early := receiveQuietlyFor(t, events, liveSelectionEvent("slow-direct", "fast-direct")); early != nil {
		t.Fatalf("a later two-argument selection overtook the one sent before it: %+v", early)
	}
	close(releaseSlow)
	for _, requestID := range []string{"slow-direct", "fast-direct"} {
		receiveEvent(t, events, func(event *Event) bool {
			return event.Kind == EventKindCommand && event.Command != nil &&
				event.Command.RequestID == requestID && event.Command.Status == CommandStatusSucceeded
		})
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-a" || state.ModelID != "model-a2" {
		t.Fatalf("out-of-order discovery decided the installed model: %+v", state)
	}
}

// TestDispatcherCompactAfterStopDoesNotTakeAFreshBoundary pins the compact handler's
// rule that a stopped agent takes no new operation boundary. The operation controller
// reports a stopping agent as available rather than busy, so without that rule a
// command still inside the loop when the stop arrives would be handed a boundary the
// cleanup join had already observed idle.
func TestDispatcherCompactAfterStopDoesNotTakeAFreshBoundary(t *testing.T) {
	compactor := &fixedConversationCompactor{result: CompactionResult{PriorContext: "prior summary"}}
	a := newCommandTestAgent(WithConversationCompactor(compactor))
	t.Cleanup(func() { _ = a.Exit() })
	seedHistory(a, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "older prompt"),
		llms.TextParts(llms.ChatMessageTypeAI, "older answer"),
		llms.TextParts(llms.ChatMessageTypeHuman, "latest prompt"),
	}, 3)
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	// The stop is asked of the dispatcher, not of the whole agent, so the hub stays
	// open and the command's own outcome is what this test reads.
	a.commands.requestStop()
	a.commands.handleUserCommand(&Request{ID: "compact-after-stop", Command: &UserCommand{Name: CommandCompact}})
	event := receiveEvent(t, events, func(event *Event) bool { return event.Kind == EventKindCommand })
	if event.Command.Status != CommandStatusCanceled || event.Command.Code != "shutdown" {
		t.Fatalf("post-stop compaction = %+v, want canceled with shutdown", event.Command)
	}
	if compactor.calls != 0 {
		t.Fatalf("a stopped agent ran %d compaction runs", compactor.calls)
	}
	if _, ok := a.tryAcquireOperation(); !ok {
		t.Fatal("the post-stop compaction left the operation boundary held")
	}
}

// TestDispatcherSessionResumeAfterStopDoesNotTakeAFreshBoundary pins the same rule on
// the resume arm, which takes the boundary the same way a turn and a compaction do.
func TestDispatcherSessionResumeAfterStopDoesNotTakeAFreshBoundary(t *testing.T) {
	fixture := newSessionCommandFixture(t)
	target := fixture.create(t, fixture.directory, "target")
	fixture.client.commands.requestStop()
	// The listing is still handled after the stop, so the reply reaches the resume
	// arm exactly as a reply already inside the command loop would.
	selection := fixture.list(t, "resume-after-stop")
	result := fixture.reply(t, selection, CommandUIResult{OptionID: target.ID, Action: "resume"})
	if result.Status != CommandStatusCanceled || result.Code != "shutdown" {
		t.Fatalf("post-stop resume = %+v, want canceled with shutdown", result)
	}
	if _, ok := fixture.client.tryAcquireOperation(); !ok {
		t.Fatal("the post-stop resume left the operation boundary held")
	}
}

// liveSelectionEvent matches the command events of the named selection requests.
func liveSelectionEvent(requestIDs ...string) func(*Event) bool {
	wanted := make(map[string]struct{}, len(requestIDs))
	for _, requestID := range requestIDs {
		wanted[requestID] = struct{}{}
	}
	return func(event *Event) bool {
		return event != nil && event.Kind == EventKindCommand && event.Command != nil && func() bool {
			_, ok := wanted[event.Command.RequestID]
			return ok
		}()
	}
}

// receiveQuietlyFor returns the first event matching a predicate inside a quiet
// window, ignoring events the predicate does not care about, or nil when nothing
// matching arrives.
func receiveQuietlyFor(t *testing.T, events <-chan *Event, match func(*Event) bool) *Event {
	t.Helper()
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case event := <-events:
			if match(event) {
				return event
			}
		case <-timer.C:
			return nil
		}
	}
}

// modelPickerContinuation encodes a one-option picker state the dispatcher can
// validate a reply against.
func modelPickerContinuation(t *testing.T, correlation string, target ModelInfo) json.RawMessage {
	t.Helper()
	state, err := json.Marshal(modelSelectionState{Targets: []modelSelectionTarget{{OptionID: "option", Model: target}}})
	if err != nil {
		t.Fatalf("encode picker state: %v", err)
	}
	continuation, err := (CommandContinuation{
		Version: CommandContinuationVersion, Command: CommandModel, Correlation: correlation, State: state,
	}).Marshal()
	if err != nil {
		t.Fatalf("encode picker continuation: %v", err)
	}
	return continuation
}

func finalizedSelectionFrom(requestID string, continuation json.RawMessage, optionID string) *Request {
	return &Request{
		Kind: RequestKindCommand, ID: requestID,
		Command: &UserCommand{Name: CommandModel, Continuation: continuation, Result: &CommandUIResult{OptionID: optionID}},
	}
}
